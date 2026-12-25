// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package github talks to GitHub as a GitHub App. It logs users in, checks their
// team membership, and reads issues.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiVersion = "2026-03-10"
	// requestTimeout limits each request, including the response body.
	requestTimeout = 10 * time.Second
	maxResponse    = 1 << 20
	// listTimeout and maxListResponse apply to pages of issues or comments
	// instead. A page can have 100 bodies of 65,536 characters, and JSON can
	// escape a character such as < to six bytes.
	listTimeout     = time.Minute
	maxListResponse = 64 << 20
	// tokenMargin is how long before its expiry an installation token is
	// replaced.
	tokenMargin = 5 * time.Minute
)

// ErrInvalidToken means that a user token is invalid, or that GitHub didn't
// issue it to our app.
var ErrInvalidToken = errors.New("invalid user token")

// ErrLoginRefused means that the login code is wrong or expired.
var ErrLoginRefused = errors.New("GitHub refused the login code")

// Config identifies the GitHub App and the team.
type Config struct {
	// Org is the organization that has the team and has installed the app.
	Org string
	// Team is the team's slug.
	Team         string
	ClientID     string
	ClientSecret string
	PrivateKey   *rsa.PrivateKey
	// APIURL and LoginURL default to GitHub's own addresses. Tests replace them.
	APIURL   string
	LoginURL string
}

// Client sends requests to GitHub.
type Client struct {
	cfg   Config
	http  *http.Client
	lists *http.Client // for pages of issues or comments
	now   func() time.Time

	mu          sync.Mutex // also held while requesting a new token
	token       string     // installation token
	tokenExpiry time.Time
}

// New returns a Client without contacting GitHub.
func New(cfg Config) *Client {
	if cfg.APIURL == "" {
		cfg.APIURL = "https://api.github.com"
	}
	if cfg.LoginURL == "" {
		cfg.LoginURL = "https://github.com"
	}
	// Following a redirect could send a secret to another host.
	noRedirects := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		cfg:   cfg,
		http:  &http.Client{Timeout: requestTimeout, CheckRedirect: noRedirects},
		lists: &http.Client{Timeout: listTimeout, CheckRedirect: noRedirects},
		now:   time.Now,
	}
}

// ParsePrivateKey reads an RSA key in PEM format, either PKCS #1 or PKCS #8.
func ParsePrivateKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("not a PEM file")
	}
	if block.Type == "RSA PRIVATE KEY" {
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA key")
	}
	return rsaKey, nil
}

// ClientID returns the client ID of the GitHub App. It isn't secret.
func (c *Client) ClientID() string { return c.cfg.ClientID }

// AuthorizeURL returns the address of the login page. After the login, GitHub
// redirects the browser to redirectURI with a code and the state.
func (c *Client) AuthorizeURL(redirectURI, state, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	return c.cfg.LoginURL + "/login/oauth/authorize?" + url.Values{
		"client_id":             {c.cfg.ClientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}.Encode()
}

// Login returns the login name of the user for whom GitHub issued the code. It
// needs the same redirectURI and verifier as AuthorizeURL.
func (c *Client) Login(ctx context.Context, code, redirectURI, verifier string) (string, error) {
	// The parameters go in the body, because net/http puts the URL in its errors.
	form := url.Values{
		"client_id":     {c.cfg.ClientID},
		"client_secret": {c.cfg.ClientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.LoginURL+"/login/oauth/access_token", strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := c.do(req, http.StatusOK, &token); err != nil {
		return "", err
	}
	// GitHub reports errors such as a bad code with status 200.
	if token.Error == "bad_verification_code" {
		return "", ErrLoginRefused
	}
	// Other errors, such as a wrong client secret, aren't the user's fault.
	if token.Error != "" {
		return "", fmt.Errorf("GitHub can't complete the login: %q", token.Error)
	}
	if token.AccessToken == "" {
		return "", errors.New("GitHub's response doesn't have a token")
	}

	var user user
	err = c.api(ctx, http.MethodGet, "/user", bearer(token.AccessToken), nil, http.StatusOK, &user)
	if err != nil {
		return "", err
	}
	return user.name()
}

// CheckToken returns the login name of the user to whom a token belongs. It
// returns ErrInvalidToken if GitHub says that the token is invalid or wasn't
// issued to our app, and another error if it can't find out.
func (c *Client) CheckToken(ctx context.Context, token string) (string, error) {
	body, err := json.Marshal(map[string]string{"access_token": token})
	if err != nil {
		return "", err
	}
	var check struct {
		User user `json:"user"`
	}
	auth := func(r *http.Request) { r.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret) }
	path := "/applications/" + url.PathEscape(c.cfg.ClientID) + "/token"
	err = c.api(ctx, http.MethodPost, path, auth, body, http.StatusOK, &check)
	if hasStatus(err, http.StatusNotFound) {
		return "", ErrInvalidToken
	}
	if err != nil {
		return "", err
	}
	return check.User.name()
}

// CheckTeam returns an error if the app can't read the team.
func (c *Client) CheckTeam(ctx context.Context) error {
	var team struct{}
	return c.installationAPI(ctx, c.teamPath(), &team)
}

// IsMember returns whether the user is an active member of the team. Someone who
// hasn't accepted the invitation yet is not.
func (c *Client) IsMember(ctx context.Context, login string) (bool, error) {
	var membership struct {
		State string `json:"state"`
	}
	err := c.installationAPI(ctx, c.teamPath()+"/memberships/"+url.PathEscape(login), &membership)
	if hasStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return membership.State == "active", nil
}

func (c *Client) teamPath() string {
	return "/orgs/" + url.PathEscape(c.cfg.Org) + "/teams/" + url.PathEscape(c.cfg.Team)
}

// installationAPI reads from the REST API with an installation token.
func (c *Client) installationAPI(ctx context.Context, path string, result any) error {
	return c.withInstallationToken(ctx, func(auth func(*http.Request)) error {
		return c.api(ctx, http.MethodGet, path, auth, nil, http.StatusOK, result)
	})
}

// withInstallationToken calls send with an installation token, and forgets the
// token if GitHub rejects it.
func (c *Client) withInstallationToken(ctx context.Context, send func(auth func(*http.Request)) error) error {
	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	err = send(bearer(token))
	if hasStatus(err, http.StatusUnauthorized) {
		c.forgetToken(token)
	}
	return err
}

// installationToken returns a token for the app's installation in the
// organization.
func (c *Client) installationToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Before(c.tokenExpiry.Add(-tokenMargin)) {
		return c.token, nil
	}

	jwt, err := c.jwt()
	if err != nil {
		return "", err
	}
	var installation struct {
		ID int64 `json:"id"`
	}
	path := "/orgs/" + url.PathEscape(c.cfg.Org) + "/installation"
	if err := c.api(ctx, http.MethodGet, path, bearer(jwt), nil, http.StatusOK, &installation); err != nil {
		return "", err
	}
	var token struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path = "/app/installations/" + strconv.FormatInt(installation.ID, 10) + "/access_tokens"
	if err := c.api(ctx, http.MethodPost, path, bearer(jwt), nil, http.StatusCreated, &token); err != nil {
		return "", err
	}
	c.token, c.tokenExpiry = token.Token, token.ExpiresAt
	return c.token, nil
}

// forgetToken makes the next request use a new installation token, for example
// after someone has reinstalled the app.
func (c *Client) forgetToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.tokenExpiry = time.Time{}
	}
}

// jwt returns a token that authenticates the app itself.
func (c *Client) jwt() (string, error) {
	now := c.now()
	claims, err := json.Marshal(map[string]any{
		"iss": c.cfg.ClientID,
		// GitHub recommends an iat one minute in the past, in case its clock is
		// behind ours. It rejects an exp more than 10 minutes in the future.
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) +
		"." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(nil, c.cfg.PrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign app token: %w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// user is the part of GitHub's user object that we need.
type user struct {
	Login string `json:"login"`
}

func (u user) name() (string, error) {
	if u.Login == "" {
		return "", errors.New("GitHub's response doesn't have a login name")
	}
	return u.Login, nil
}

func bearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

// api sends a request to the REST API.
func (c *Client) api(ctx context.Context, method, path string, auth func(*http.Request), body []byte, want int, result any) error {
	req, err := apiRequest(ctx, method, c.cfg.APIURL+path, auth, body)
	if err != nil {
		return err
	}
	return c.do(req, want, result)
}

func apiRequest(ctx context.Context, method, url string, auth func(*http.Request), body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	auth(req)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	return req, nil
}

// do sends a request and decodes the response, which must have the status want.
// Its errors contain the URL, so the URL must not contain a secret.
func (c *Client) do(req *http.Request, want int, result any) error {
	_, err := send(c.http, req, want, maxResponse, func(body *json.Decoder) error { return body.Decode(result) })
	return err
}

// send is like do, but it calls decode with at most limit bytes of the response
// body, and also returns the headers.
func send(client *http.Client, req *http.Request, want int, limit int64, decode func(*json.Decoder) error) (http.Header, error) {
	req.Header.Set("User-Agent", "logbox")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body := json.NewDecoder(io.LimitReader(resp.Body, limit))
	if resp.StatusCode != want {
		err := &statusError{request: req.Method + " " + req.URL.Path, status: resp.StatusCode}
		// The message is only a hint, and the body may not be JSON.
		_ = body.Decode(err)
		return nil, err
	}
	if err := decode(body); err != nil {
		return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
	}
	return resp.Header, nil
}

// statusError is an unexpected response from GitHub.
type statusError struct {
	request string
	status  int
	Message string `json:"message"`
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: status %d, message %q", e.request, e.status, e.Message)
}

func hasStatus(err error, status int) bool {
	e, ok := errors.AsType[*statusError](err)
	return ok && e.status == status
}
