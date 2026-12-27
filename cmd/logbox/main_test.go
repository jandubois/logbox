// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/retention"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

func TestCheckTeam(t *testing.T) {
	gh := githubtest.Start(t)
	check := func(team, apiURL, level, wantError string) {
		t.Helper()
		var logs bytes.Buffer
		client := github.New(github.Config{Org: githubtest.Org, Team: team, ClientID: githubtest.ClientID, PrivateKey: gh.Key, APIURL: apiURL})
		checkTeam(t.Context(), client, "acme/"+team, slog.New(slog.NewJSONHandler(&logs, nil)))
		var entry struct{ Level, Team, Error string }
		if err := json.Unmarshal(logs.Bytes(), &entry); err != nil { // also fails if there are two lines
			t.Fatal(err)
		}
		if entry.Level != level || entry.Team != "acme/"+team || !strings.Contains(entry.Error, wantError) {
			t.Errorf("team %s: got log entry %s", team, &logs)
		}
	}
	check(githubtest.Team, gh.URL, "INFO", "")
	check("wrong", gh.URL, "ERROR", "status 404")
	check(githubtest.Team, "http://127.0.0.1:1", "ERROR", "refused")
}

func TestCheckLabels(t *testing.T) {
	gh := githubtest.Start(t)
	gh.SetRepos(githubtest.Repo{Name: "acme/one", Labels: []string{"prune logs/now"}}, githubtest.Repo{Name: "acme/two", Labels: []string{"keep"}})
	cfg := retention.Config{Repos: []string{"acme/one", "acme/two"}, Rules: retention.Rules{PruneLabel: "prune logs/now", KeepLabel: "keep"}}
	check := func(apiURL string, want ...string) {
		t.Helper()
		var logs bytes.Buffer
		client := github.New(github.Config{Org: githubtest.Org, ClientID: githubtest.ClientID, PrivateKey: gh.Key, APIURL: apiURL})
		checkLabels(t.Context(), client, cfg, slog.New(slog.NewJSONHandler(&logs, nil)))
		checkLog(t, logs.String(), want...)
	}
	check(gh.URL, "ERROR acme/one can't find the keep label, so nobody can use it", "ERROR acme/two can't find the prune label, so logbox ignores requests")
	check("http://127.0.0.1:1", "ERROR acme/one can't check", "ERROR acme/one can't check", "ERROR acme/two can't check", "ERROR acme/two can't check")
}

func TestCheckVersioning(t *testing.T) {
	s3 := s3test.Start(t)
	check := func(endpoint string, want ...string) {
		t.Helper()
		st, err := store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: endpoint, PathStyle: true})
		if err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		checkVersioning(t.Context(), st, slog.New(slog.NewJSONHandler(&logs, nil)))
		checkLog(t, logs.String(), want...)
	}
	check(s3.Endpoint)
	for _, status := range []types.BucketVersioningStatus{types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended} {
		s3.SetVersioning(t, status)
		check(s3.Endpoint, "WARN  the bucket has or had versioning")
	}
	refuse := func(*http.Request) bool { return true }
	check(s3.Proxy(t, refuse, nil), "ERROR  can't check whether the bucket has versioning")
}

// checkLog compares the start of each log entry, given as its level, repo and
// message.
func checkLog(t *testing.T, logs string, want ...string) {
	t.Helper()
	lines := slices.Collect(strings.Lines(logs))
	if len(lines) != len(want) {
		t.Fatalf("got %d log entries, want %d:\n%s", len(lines), len(want), logs)
	}
	for i, line := range lines {
		var entry struct{ Level, Repo, Msg string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if got := entry.Level + " " + entry.Repo + " " + entry.Msg; !strings.HasPrefix(got, want[i]) {
			t.Errorf("got log entry %q, want %q", got, want[i])
		}
	}
}

func TestParseRepos(t *testing.T) {
	if got, err := parseRepos("acme/one, acme/.github"); err != nil || !slices.Equal(got, []string{"acme/one", "acme/.github"}) {
		t.Errorf("got %q, %v", got, err)
	}
	for _, value := range []string{"", "acme", "acme/one,", "acme/one/two", "acme/..", "acme/one?x", "https://github.com/acme/one"} {
		if got, err := parseRepos(value); err == nil {
			t.Errorf("%q: got %q, want an error", value, got)
		}
	}
}

func TestSecretFiles(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	cookieKey := strings.Repeat("c", 32)
	for name, test := range map[string]struct {
		privateKey, clientSecret, cookieKey string
		want                                string
	}{
		"valid":               {privateKey, "client-secret\n", cookieKey, ""},
		"bad private key":     {"private-secret", "client-secret", cookieKey, "-github-private-key-file"},
		"empty client secret": {privateKey, "\n", cookieKey, "-github-client-secret-file"},
		"short cookie key":    {privateKey, "client-secret", cookieKey[1:], "-cookie-key-file"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range map[string]string{"private": test.privateKey, "client": test.clientSecret, "cookie": test.cookieKey} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var cfg github.Config
			got, err := readSecrets(&cfg, filepath.Join(dir, "private"), filepath.Join(dir, "client"), filepath.Join(dir, "cookie"))
			if test.want == "" {
				if err != nil || !key.Equal(cfg.PrivateKey) || cfg.ClientSecret != "client-secret" || string(got) != cookieKey {
					t.Errorf("readSecrets() failed or returned wrong values: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got error %v, want one about %s", err, test.want)
			}
			for _, secret := range []string{"private-secret", "client-secret", "ccc"} {
				if strings.Contains(strings.ReplaceAll(err.Error(), test.want, ""), secret) {
					t.Errorf("error contains a secret: %v", err)
				}
			}
		})
	}
}
