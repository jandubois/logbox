// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"uuid"

	"github.com/zalando/go-keyring"
)

const (
	defaultInterval = 5 // seconds between polls, if GitHub doesn't say
	slowDown        = 5 // seconds that GitHub adds after polling too fast

	// refreshChecks is the number of times to look for a login from another
	// process, one second apart. The other process needs that time to get
	// GitHub's answer and to store it.
	refreshChecks = 5
)

var errRefreshRefused = errors.New("GitHub refused the refresh token")

// Login logs the user in to a server and stores the login in the OS keychain.
func (c *Client) Login(ctx context.Context, serverURL string) error {
	server, err := parseServer(serverURL)
	if err != nil {
		return err
	}
	// Find out that there is no keychain before the user enters a code.
	if _, err := keyring.Get(keychainService, server); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return keychainError(err)
	}
	clientID, err := c.clientID(ctx, server)
	if err != nil {
		return fmt.Errorf("%s doesn't seem to be a working logbox server (%w); check the URL", server, err)
	}
	creds, err := c.deviceLogin(ctx, clientID)
	if err != nil {
		return err
	}

	// The server checks the token and the team before it looks for the upload,
	// so "not found" means that this login can download.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, checkErr := c.open(ctx, server, uuid.Nil().String(), creds.AccessToken)
	if checkErr == nil {
		_ = resp.Body.Close()
		checkErr = errors.New("unexpected answer to a test request")
	}
	refusal, _ := errors.AsType[*statusError](checkErr)
	if refusal != nil && refusal.status == http.StatusUnauthorized {
		return fmt.Errorf("the server refused the new login (%w), so logbox did not store it; ask the server's operator for help", checkErr)
	}
	if err := storeCredentials(server, creds); err != nil {
		return err
	}
	if refusal == nil || refusal.status != http.StatusNotFound {
		return fmt.Errorf("stored the login for %s, but a test download failed (%w); once that is resolved, logbox get works without another login", server, checkErr)
	}
	_, _ = fmt.Fprintf(c.stderr, "Stored the login for %s in the OS keychain.\n", server)
	return nil
}

// clientID asks the server for the client ID of its GitHub App.
func (c *Client) clientID(ctx context.Context, server string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/auth/client-id", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", newStatusError(resp)
	}
	var app struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMessage)).Decode(&app); err != nil || app.ClientID == "" {
		return "", errors.New("its response doesn't have a client ID")
	}
	return app.ClientID, nil
}

// deviceLogin runs GitHub's device flow.
func (c *Client) deviceLogin(ctx context.Context, clientID string) (credentials, error) {
	device, err := c.askGitHub(ctx, "/login/device/code", url.Values{"client_id": {clientID}})
	if err == nil && device.Error == "" && device.DeviceCode == "" {
		err = errors.New("GitHub's response doesn't have a code")
	}
	if err != nil {
		return credentials{}, fmt.Errorf("can't log in with GitHub (%w); try again later", err)
	}
	if device.Error != "" {
		return credentials{}, fmt.Errorf("GitHub can't start the login (%q); ask the server's operator to check the GitHub App and its device flow setting", device.Error)
	}
	_, _ = fmt.Fprintf(c.stderr, "Open %s in a browser and enter the code %s\nWaiting for GitHub...\n",
		Printable(device.VerificationURI, '?'), Printable(device.UserCode, '?'))

	interval := device.Interval
	if interval <= 0 {
		interval = defaultInterval
	}
	for {
		if err := c.wait(ctx, time.Duration(interval)*time.Second); err != nil {
			return credentials{}, err
		}
		answer, err := c.askGitHub(ctx, "/login/oauth/access_token", url.Values{
			"client_id":   {clientID},
			"device_code": {device.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		})
		if err != nil {
			return credentials{}, fmt.Errorf("can't log in with GitHub (%w); try again later", err)
		}
		switch answer.Error {
		case "":
			return c.newCredentials(clientID, answer)
		case "authorization_pending":
		case "slow_down":
			interval = max(interval+slowDown, answer.Interval)
		case "expired_token":
			return credentials{}, errors.New("the code has expired; run the command again to get a new one")
		case "access_denied":
			return credentials{}, errors.New("the login was cancelled on GitHub; run the command again to start over")
		default:
			return credentials{}, fmt.Errorf("GitHub can't complete the login (%q); try again, or ask the server's operator for help", answer.Error)
		}
	}
}

// credentials returns a valid login for the server. If the user hasn't logged in
// to the server, it fails without contacting anyone.
func (c *Client) credentials(ctx context.Context, server string) (credentials, error) {
	old, err := loadCredentials(server)
	if errors.Is(err, keyring.ErrNotFound) {
		return old, fmt.Errorf("not logged in to %s, so logbox did not contact it. "+
			"Links in public issues can come from strangers, and a login gives your GitHub token to the server. "+
			"Run `logbox login %s` only if you trust this server", server, server)
	}
	if err != nil || c.valid(old) {
		return old, err
	}

	// GitHub accepts a refresh token only once. So ignore an interrupt here. If it
	// came after GitHub's answer, but before the new token is stored, the user
	// would have to log in again.
	creds, err := c.refresh(context.WithoutCancel(ctx), old)
	if err == nil {
		if err := storeCredentials(server, creds); err != nil {
			return creds, needLogin(server, err.Error())
		}
		return creds, nil
	}
	if !errors.Is(err, errRefreshRefused) {
		return creds, fmt.Errorf("can't refresh the login (%w); try again later", err)
	}
	// Another process may have just used the same refresh token, and may be about
	// to store the new login.
	for i := range refreshChecks {
		if i > 0 {
			if err := c.wait(ctx, time.Second); err != nil {
				return creds, err
			}
		}
		if creds, err = loadCredentials(server); err == nil && c.valid(creds) {
			return creds, nil
		}
	}
	return creds, needLogin(server, "the login for this server has expired or was revoked")
}

func (c *Client) refresh(ctx context.Context, old credentials) (credentials, error) {
	answer, err := c.askGitHub(ctx, "/login/oauth/access_token", url.Values{
		"client_id":     {old.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {old.RefreshToken},
	})
	if err != nil {
		return credentials{}, err
	}
	if answer.Error != "" {
		return credentials{}, fmt.Errorf("%w (%q)", errRefreshRefused, answer.Error)
	}
	return c.newCredentials(old.ClientID, answer)
}

func (c *Client) newCredentials(clientID string, answer githubAnswer) (credentials, error) {
	if answer.AccessToken == "" {
		return credentials{}, errors.New("GitHub's response doesn't have a token")
	}
	creds := credentials{ClientID: clientID, AccessToken: answer.AccessToken, RefreshToken: answer.RefreshToken}
	if answer.ExpiresIn > 0 {
		creds.ExpiresAt = c.now().Add(time.Duration(answer.ExpiresIn) * time.Second).UTC()
	}
	return creds, nil
}

// githubAnswer has the fields of all responses in the device flow.
type githubAnswer struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Interval        int    `json:"interval"` // seconds
	AccessToken     string `json:"access_token"`
	ExpiresIn       int    `json:"expires_in"` // seconds
	RefreshToken    string `json:"refresh_token"`
	Error           string `json:"error"`
}

// askGitHub sends a login request. The caller has to check the answer's Error,
// which GitHub sends with status 200.
func (c *Client) askGitHub(ctx context.Context, path string, form url.Values) (githubAnswer, error) {
	var answer githubAnswer
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// The parameters go in the body, because net/http puts the URL in its errors.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.github+path, strings.NewReader(form.Encode()))
	if err != nil {
		return answer, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "logbox")
	resp, err := c.http.Do(req)
	if err != nil {
		return answer, err
	}
	defer func() { _ = resp.Body.Close() }()
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer)
	if resp.StatusCode != http.StatusOK && answer.Error == "" {
		return answer, fmt.Errorf("GitHub answered %s with status %d", path, resp.StatusCode)
	}
	if err != nil {
		return answer, fmt.Errorf("can't read GitHub's answer (%w)", err)
	}
	return answer, nil
}
