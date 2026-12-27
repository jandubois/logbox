// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package main

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
)

// TestServe runs the whole server. Its settings differ from the defaults, because
// the test otherwise couldn't tell whether serve uses the flags.
func TestServe(t *testing.T) {
	const (
		unreferenced = "00000000-0000-4000-8000-000000000001"
		closedLong   = "00000000-0000-4000-8000-000000000002"
		closedShort  = "00000000-0000-4000-8000-000000000003"
		open         = "00000000-0000-4000-8000-000000000004"
		pruned       = "00000000-0000-4000-8000-000000000005"
		kept         = "00000000-0000-4000-8000-000000000006"
	)
	s3, gh := s3test.Start(t), githubtest.Start(t)
	now := time.Now()
	for id, age := range map[string]time.Duration{
		unreferenced: 36 * time.Hour,
		closedLong:   96 * time.Hour,
		closedShort:  96 * time.Hour,
		open:         96 * time.Hour,
		pruned:       time.Hour,      // only the prune label can delete it
		kept:         96 * time.Hour, // only the keep label can save it
	} {
		s3.Put(t, "uploads/"+id+"/data", "x")
		s3.Put(t, "uploads/"+id+"/info.json", `{"uploaded_at":"`+now.Add(-age).Format(time.RFC3339)+`"}`)
	}
	// setIssues replaces all issues. Its parameters are for the issue that mentions
	// the live upload. The test uploads that one to the server later.
	setIssues := func(live string, liveLabels ...string) {
		gh.SetRepos(githubtest.Repo{Name: "acme/one", Labels: []string{"purge", "archive"}, Issues: []githubtest.Issue{
			{Number: 1, Body: closedLong, ClosedAt: now.Add(-72 * time.Hour)},
			{Number: 2, Body: closedShort, ClosedAt: now.Add(-36 * time.Hour)},
			{Number: 3, Body: live, Labels: liveLabels},
		}}, githubtest.Repo{Name: "acme/two", Labels: []string{"purge", "archive"}, Issues: []githubtest.Issue{
			{Number: 1, Body: open},
			{Number: 2, Body: pruned, Labels: []string{"purge"}},
			{Number: 3, Body: kept, Labels: []string{"archive"}, ClosedAt: now.Add(-72 * time.Hour)},
		}})
	}
	setIssues("")
	browsers := map[string]*http.Client{}
	for _, login := range []string{"octocat", "hubot"} {
		gh.SetMembership(login, "active")
		jar, _ := cookiejar.New(nil) // can't fail without options
		browsers[login] = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	}

	dir := t.TempDir()
	key := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(gh.Key)})
	for file, content := range map[string]string{"private": string(key), "client": githubtest.ClientSecret, "cookie": strings.Repeat("c", 32)} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The public URL needs the port before the server starts.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	publicURL := "http://" + address

	cmd, stdout, stderr := logbox(t, "", "serve", "-listen", address, "-public-url", publicURL, "-team-name", "Acme support",
		"-bucket", s3test.Bucket, "-s3-endpoint", s3.Endpoint, "-s3-path-style", "-max-file-mib", "1",
		"-github-team", githubtest.Org+"/"+githubtest.Team, "-github-repos", "acme/one,acme/two", "-github-client-id", githubtest.ClientID,
		"-github-private-key-file", filepath.Join(dir, "private"), "-github-client-secret-file", filepath.Join(dir, "client"),
		"-cookie-key-file", filepath.Join(dir, "cookie"),
		"-prune-label", "purge", "-keep-label", "archive", "-keep-closed", "48h", "-keep-unreferenced", "24h", "-cleanup-interval", "100ms")
	cmd.Env = append(cmd.Env, githubEnv+"="+gh.URL)
	if _, err := cmd.StdinPipe(); err != nil { // stays open until the process ends
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Wait() // can't hang, because the end of the test's context kills the process
		if t.Failed() {
			t.Logf("logbox output:\n%s%s", stdout, stderr)
		}
	})

	// request uses the browser of a GitHub user. It follows redirects, so it also
	// logs in.
	request := func(login, method, url, content string, wantStatus int) string {
		t.Helper()
		gh.SetUser(login)
		req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := browsers[login].Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != wantStatus {
			t.Fatalf("%s %s: got status %d, body %q and error %v, want status %d", method, url, resp.StatusCode, body, err, wantStatus)
		}
		return string(body)
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timeout while waiting for %s; the bucket has %q", what, s3.List(t))
			}
		}
	}
	// left returns whether these uploads are the only ones in the bucket.
	left := func(ids ...string) bool {
		var want []string
		for _, id := range ids {
			want = append(want, "uploads/"+id+"/data", "uploads/"+id+"/info.json")
		}
		got := slices.DeleteFunc(s3.List(t), func(key string) bool { return strings.HasPrefix(key, "deleted/") })
		slices.Sort(want)
		return slices.Equal(got, want)
	}

	waitFor("the server to start", func() bool {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	page := request("octocat", http.MethodGet, publicURL, "", http.StatusOK)
	for _, want := range []string{"the Acme support team", "Up to 1 MiB", "after 1 day,", "delete it 2 days after"} {
		if !strings.Contains(page, want) {
			t.Errorf("the upload page doesn't contain %q:\n%s", want, page)
		}
	}

	link := strings.TrimSpace(request("octocat", http.MethodPut, publicURL+"/app.log", "hello", http.StatusCreated))
	live := strings.TrimPrefix(link, publicURL+"/")
	setIssues(live)
	waitFor("the first deletions", func() bool { return left(closedShort, open, kept, live) })
	if got := request("octocat", http.MethodGet, link, "", http.StatusOK); got != "hello" {
		t.Errorf("downloaded %q, want %q", got, "hello")
	}
	gh.SetMembership("octocat", "")
	request("octocat", http.MethodGet, link, "", http.StatusForbidden)

	setIssues(live, "purge")
	waitFor("the deletion of the live upload", func() bool { return left(closedShort, open, kept) })
	request("hubot", http.MethodGet, link, "", http.StatusGone)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	defer time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() }).Stop()
	if err := cmd.Wait(); err != nil || stderr.Len() > 0 {
		t.Errorf("got %v and stderr %q, want status 0 and empty stderr", err, stderr)
	}
	if !left(closedShort, open, kept) {
		t.Errorf("the bucket has %q, want only the uploads %s, %s and %s", s3.List(t), closedShort, open, kept)
	}
	var problems strings.Builder
	for line := range strings.Lines(stdout.String()) {
		if !strings.Contains(line, `"level":"INFO"`) {
			problems.WriteString(line)
		}
	}
	checkLog(t, problems.String(), "WARN  download refused", "WARN  download refused") // status 403 and 410
}
