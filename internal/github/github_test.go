// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package github

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
)

func newClient(gh *githubtest.Server) *Client {
	return New(Config{
		Org:          githubtest.Org,
		Team:         githubtest.Team,
		ClientID:     githubtest.ClientID,
		ClientSecret: githubtest.ClientSecret,
		PrivateKey:   gh.Key,
		APIURL:       gh.URL,
		LoginURL:     gh.URL,
	})
}

func TestInstallationTokenIsCached(t *testing.T) {
	gh := githubtest.Start(t)
	c := newClient(gh)
	now := time.Now()
	clock := func() time.Time { return now }
	c.now = clock
	gh.SetClock(clock)
	gh.SetMembership("octocat", "active")

	check := func(when string, wantTokens int) {
		t.Helper()
		if member, err := c.IsMember(t.Context(), "octocat"); err != nil || !member {
			t.Errorf("%s: IsMember() = %v, %v", when, member, err)
		}
		if got := gh.Requests("access_tokens"); got != wantTokens {
			t.Errorf("%s: got %d installation tokens, want %d", when, got, wantTokens)
		}
	}
	check("at first", 1)
	now = now.Add(time.Hour - tokenMargin - 2*time.Second) // expires_at has whole seconds
	check("before the margin", 1)
	now = now.Add(2 * time.Second)
	check("in the margin", 2)

	gh.RevokeInstallationToken()
	if _, err := c.IsMember(t.Context(), "octocat"); !hasStatus(err, http.StatusUnauthorized) {
		t.Errorf("revoked token: got error %v, want status 401", err)
	}
	check("after a revoked token", 3)
}

func TestUnexpectedResponses(t *testing.T) {
	key := githubtest.Start(t).Key
	for name, test := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"rate limit":  {http.StatusForbidden, `{"message":"API rate limit exceeded"}`, "status 403, message \"API rate limit exceeded\""},
		"redirect":    {http.StatusTemporaryRedirect, "", "status 307"},
		"not JSON":    {http.StatusOK, "<html>", "invalid character"},
		"empty reply": {http.StatusOK, "{}", "GitHub"},
		// The user must not get the blame for our wrong client secret.
		"wrong client secret": {http.StatusOK, `{"error":"incorrect_client_credentials"}`, "GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer srv.Close()
			c := New(Config{ClientSecret: "secret-1", PrivateKey: key, APIURL: srv.URL, LoginURL: srv.URL})
			_, checkErr := c.CheckToken(t.Context(), "secret-2")
			_, loginErr := c.Login(t.Context(), "secret-3", "", "secret-4")
			for call, err := range map[string]error{"CheckToken": checkErr, "Login": loginErr} {
				if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "secret-") {
					t.Errorf("%s: got error %v, want one with %q and without secrets", call, err, test.want)
				}
			}
			if errors.Is(loginErr, ErrLoginRefused) {
				t.Errorf("got error %v, which blames the login code", loginErr)
			}
			if requests != 2 {
				t.Errorf("got %d requests, want 2", requests)
			}
		})
	}
}

// Data that is missing from an issue must not look like a reason to delete.
func TestIncompleteIssue(t *testing.T) {
	gh := githubtest.Start(t)
	c := newClient(gh)
	for name, body := range map[string]string{
		"closed without a time": `{"number":1,"state":"closed","closed_at":null}`,
		"without a state":       `{"number":1}`,
		"null":                  `null`,
	} {
		t.Run(name, func(t *testing.T) {
			gh.Replace(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasPrefix(r.URL.Path, "/repos/") {
					return false
				}
				if strings.HasSuffix(r.URL.Path, "/issues") {
					body = "[" + body + "]"
				}
				_, _ = w.Write([]byte(body))
				return true
			})
			_, issueErr := c.Issue(t.Context(), "acme/one", 1)
			listErr := c.ListIssues(t.Context(), "acme/one", time.Now(), func(issue Issue) { t.Errorf("got issue %+v", issue) })
			for call, err := range map[string]error{"Issue": issueErr, "ListIssues": listErr} {
				if err == nil || !strings.Contains(err.Error(), "incomplete") {
					t.Errorf("%s: got error %v, want one with \"incomplete\"", call, err)
				}
			}
		})
	}
}

func TestParsePrivateKey(t *testing.T) {
	key := githubtest.Start(t).Key
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		block pem.Block
		ok    bool
	}{
		"PKCS #1":     {pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}, true},
		"PKCS #8":     {pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}, true},
		"not RSA":     {pem.Block{Type: "PRIVATE KEY", Bytes: ec}, false},
		"broken":      {pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}, false},
		"certificate": {pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParsePrivateKey(pem.EncodeToMemory(&test.block))
			if (err == nil) != test.ok || test.ok && !got.Equal(key) {
				t.Errorf("got key %v, error %v", got != nil, err)
			}
		})
	}
	if _, err := ParsePrivateKey([]byte("no PEM")); err == nil {
		t.Error("accepted a file without PEM data")
	}
}
