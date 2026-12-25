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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rancher-sandbox/logbox/internal/github"
	"github.com/rancher-sandbox/logbox/internal/githubtest"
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
