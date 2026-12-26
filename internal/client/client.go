// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package client logs in to a logbox server and downloads uploads from it.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/zalando/go-keyring"
)

const (
	// keychainService is the name of logbox's entries in the OS keychain. Each
	// server has its own entry, with the server's address as the user name.
	keychainService = "logbox"
	// requestTimeout limits each request except downloads.
	requestTimeout = 30 * time.Second
	// stallTimeout is how long a download may go without receiving anything.
	stallTimeout = time.Minute
	// maxMessage limits how much of an error response is read.
	maxMessage = 1024
	// tokenMargin is how long before its expiry a token is no longer used, so
	// that it doesn't expire on the way to the server.
	tokenMargin = time.Minute
)

// Client talks to logbox servers and to GitHub on behalf of a user.
type Client struct {
	http   *http.Client
	github string
	stdout io.Writer
	stderr io.Writer
	now    func() time.Time
	wait   func(ctx context.Context, d time.Duration) error
}

// New returns a Client. The Client writes only results to stdout, and messages
// for the user to stderr.
func New(stdout, stderr io.Writer) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// By default, the transport asks for a compressed response. But the checksum
	// is for the file as stored.
	transport.DisableCompression = true
	return &Client{
		http: &http.Client{
			Transport: transport,
			// Following a redirect could send a token to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		github: "https://github.com",
		stdout: stdout,
		stderr: stderr,
		now:    time.Now,
		wait:   wait,
	}
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// credentials is what the keychain has for one server.
type credentials struct {
	ClientID     string `json:"client_id"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// ExpiresAt is zero if the access token doesn't expire.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func (c *Client) valid(creds credentials) bool {
	return creds.ExpiresAt.IsZero() || c.now().Before(creds.ExpiresAt.Add(-tokenMargin))
}

// loadCredentials returns keyring.ErrNotFound if the user hasn't logged in to
// the server.
func loadCredentials(server string) (credentials, error) {
	var creds credentials
	data, err := keyring.Get(keychainService, server)
	if errors.Is(err, keyring.ErrNotFound) {
		return creds, err
	}
	if err != nil {
		return creds, keychainError(err)
	}
	if json.Unmarshal([]byte(data), &creds) != nil {
		return creds, needLogin(server, "the login in the OS keychain is damaged")
	}
	return creds, nil
}

func storeCredentials(server string, creds credentials) error {
	data, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	if err := keyring.Set(keychainService, server, string(data)); err != nil {
		return keychainError(err)
	}
	return nil
}

func keychainError(err error) error {
	return fmt.Errorf("can't use the OS keychain (%w); logbox keeps logins only there, so make sure that a keychain is available and unlocked (on Linux, a Secret Service such as GNOME Keyring)", err)
}

// needLogin returns an error that says how to log in again.
func needLogin(server, problem string) error {
	return fmt.Errorf("%s; run `logbox login %s`, which needs a person with a browser, then try again", problem, server)
}

var hostPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// serverAddress returns the scheme, host and port of a URL in the one form that
// is used for keychain entries and requests. The result is safe to show in a
// terminal and as part of a shell command.
func serverAddress(u *url.URL) (string, error) {
	host := strings.ToLower(u.Hostname())
	addr, err := netip.ParseAddr(host)
	if err == nil {
		host = addr.String()
	}
	if (err != nil && !hostPattern.MatchString(host)) || addr.Zone() != "" {
		return "", errors.New("missing or invalid host name in the URL; write an international name in its ASCII form (xn--...)")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || (host != "localhost" && !addr.IsLoopback())) {
		return "", errors.New("the URL must start with https://, because logbox sends a token to the server; http:// works only for localhost and loopback addresses")
	}
	port := u.Port()
	if port == "" || port == map[string]string{"http": "80", "https": "443"}[u.Scheme] {
		if addr.Is6() {
			host = "[" + host + "]"
		}
		return u.Scheme + "://" + host, nil
	}
	return u.Scheme + "://" + net.JoinHostPort(host, port), nil
}

// parseServer checks the URL of a server and returns its address.
func parseServer(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || strings.Trim(u.Path, "/") != "" || strings.ContainsAny(raw, "?#") {
		return "", errors.New("the server URL must have the form https://<host>, without a user name, path or query")
	}
	return serverAddress(u)
}

// parseLink splits a link to an upload into the server's address and the UUID.
func parseLink(link string) (server, id string, err error) {
	u, err := url.Parse(link)
	if err == nil && u.User == nil && !strings.ContainsAny(link, "?#") {
		id = strings.TrimPrefix(u.EscapedPath(), "/")
		if parsed, err := uuid.Parse(id); err == nil && parsed.String() == id {
			server, err = serverAddress(u)
			return server, id, err
		}
	}
	return "", "", errors.New("the link, or --server and the UUID together, must have the form https://<host>/<uuid>, without a user name or query, and the UUID must be complete and in lower case")
}

// Printable replaces control characters, and others that a terminal wouldn't
// show, such as those that change the direction of text.
func Printable(s string, replacement rune) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return replacement
	}, s)
}
