// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const (
	publicURL = "https://logs.example.com"
	unknownID = "00000000-0000-4000-8000-000000000000"
)

// fixture is a logbox server with its own GitHub and S3 servers. "octocat" is
// logged in to GitHub and an active team member.
type fixture struct {
	*testServer
	gh        *githubtest.Server
	client    *github.Client
	s3        *s3test.Server
	publicURL string
	skew      atomic.Int64 // what advance has added to the server's clock

	mu      sync.Mutex
	private []string // what must not appear in the log
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s3 := s3test.Start(t)
	return newFixtureWith(t, s3, s3.Endpoint, publicURL)
}

func newFixtureWith(t *testing.T, s3 *s3test.Server, endpoint, publicURL string) *fixture {
	t.Helper()
	f := &fixture{gh: githubtest.Start(t), s3: s3, publicURL: publicURL}
	f.gh.SetUser("octocat")
	f.gh.SetMembership("octocat", "active")
	f.client = github.New(github.Config{
		Org:          githubtest.Org,
		Team:         githubtest.Team,
		ClientID:     githubtest.ClientID,
		ClientSecret: githubtest.ClientSecret,
		PrivateKey:   f.gh.Key,
		APIURL:       f.gh.URL,
		LoginURL:     f.gh.URL,
	})
	key := strings.Repeat("cookie-key", 4)
	f.private = []string{key, "secret-name", "127.0.0.1:", "192.0.2."}
	f.testServer = startWithGitHub(t, endpoint, Config{
		PublicURL:        publicURL,
		CookieKey:        []byte(key),
		TrustedProxies:   loopback,
		TeamName:         "R&D",
		KeepClosed:       90 * 24 * time.Hour,
		KeepUnreferenced: 7 * 24 * time.Hour,
	}, f.client,
		func() time.Time { return time.Now().Add(time.Duration(f.skew.Load())) })
	t.Cleanup(func() {
		f.stop()
		// GitHub's and S3's own addresses may appear in errors.
		logs := strings.NewReplacer(strings.TrimPrefix(f.gh.URL, "http://"), "", strings.TrimPrefix(endpoint, "http://"), "").Replace(f.logs.String())
		for _, private := range append(f.gh.Secrets(), f.private...) {
			if strings.Contains(logs, private) {
				t.Errorf("log contains %q:\n%s", private, logs)
			}
		}
	})
	return f
}

func (f *fixture) advance(d time.Duration) { f.skew.Add(int64(d)) }

// upload stores content and returns the UUID. It also empties the log.
func (f *fixture) upload(t *testing.T, filename string, content []byte) string {
	t.Helper()
	resp, body := f.put(t, "/"+url.PathEscape(filename), int64(len(content)), bytes.NewReader(content), "")
	checkStatus(t, resp, http.StatusCreated)
	f.logs.check(t, "INFO upload finished")
	f.logs.reset()
	return strings.TrimSpace(strings.TrimPrefix(body, f.publicURL+"/"))
}

// browser is a client with cookies. It reaches the server under its public URL.
type browser struct {
	*http.Client
	f       *fixture
	visited []string // path of each request to logbox
	cookies []*http.Cookie
}

func (f *fixture) newBrowser(t *testing.T) *browser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{f: f}
	b.Client = &http.Client{Jar: jar, Transport: b}
	return b
}

// RoundTrip stands in for the proxy that handles TLS.
func (b *browser) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host != b.f.publicURL {
		return http.DefaultTransport.RoundTrip(req)
	}
	b.visited = append(b.visited, req.URL.Path)
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", b.f.address
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	for _, cookie := range resp.Cookies() {
		b.cookies = append(b.cookies, cookie)
		if cookie.Value != "" {
			b.f.private = append(b.f.private, cookie.Value)
		}
	}
	return resp, nil
}

// open follows all redirects and returns the response with its body read.
func (b *browser) open(t *testing.T, target string) (*http.Response, string) {
	t.Helper()
	resp, err := b.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// startLogin opens an upload and logs in on GitHub, but stops before the
// callback and returns its URL.
func (b *browser) startLogin(t *testing.T, id string) *url.URL {
	t.Helper()
	b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == callbackPath {
			return http.ErrUseLastResponse
		}
		return nil
	}
	defer func() { b.CheckRedirect = nil }()
	resp, _ := b.open(t, b.f.publicURL+"/"+id)
	callback, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	return callback
}

// get downloads an upload without following redirects or keeping cookies. The
// headers have the form "Name: value".
func (f *fixture) get(t *testing.T, path string, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+f.address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, header := range headers {
		name, value, _ := strings.Cut(header, ": ")
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// bearerHeader returns the header for a user with a token from our app.
func (f *fixture) bearerHeader(login string) string {
	return "Authorization: Bearer " + f.gh.NewToken(login, true)
}

func TestBrowserDownload(t *testing.T) {
	s3 := s3test.Start(t)
	for public, test := range map[string]struct{ prefix, hsts string }{
		publicURL:               {"__Host-", "max-age=31536000"},
		"http://localhost:8080": {"", ""},
	} {
		t.Run(public, func(t *testing.T) {
			prefix := test.prefix
			f := newFixtureWith(t, s3, s3.Endpoint, public)
			id := f.upload(t, "secret-name", []byte("hello"))
			b := f.newBrowser(t)
			resp, body := b.open(t, public+"/"+id)
			checkStatus(t, resp, http.StatusOK)
			if body != "hello" {
				t.Errorf("got body %q", body)
			}
			for name, want := range map[string]string{
				"Content-Length":            "5",
				"Content-Type":              "application/octet-stream",
				"Content-Disposition":       "attachment; filename*=UTF-8''secret-name",
				"X-Content-Type-Options":    "nosniff",
				"Repr-Digest":               "sha-256=:LPJNul+wow4m6DsqxbninhsWHlwfp0JecwQzYpOLmCQ=:",
				"Cache-Control":             "no-store",
				"Strict-Transport-Security": test.hsts,
			} {
				if got := resp.Header.Get(name); got != want {
					t.Errorf("got %s %q, want %q", name, got, want)
				}
			}
			if got, want := fmt.Sprint(b.visited), fmt.Sprint([]string{"/" + id, callbackPath, "/" + id}); got != want {
				t.Errorf("visited %s, want %s", got, want)
			}

			var cookies []string
			for _, c := range b.cookies {
				name, _, _ := strings.Cut(strings.TrimPrefix(c.Name, prefix+"logbox-"), "-")
				cookies = append(cookies, fmt.Sprint(name, c.MaxAge))
				if !strings.HasPrefix(c.Name, prefix+"logbox-") || c.Path != "/" || c.Domain != "" || !c.HttpOnly ||
					c.SameSite != http.SameSiteLaxMode || c.Secure != (prefix != "") {
					t.Errorf("wrong cookie attributes: %+v", c)
				}
			}
			if got := fmt.Sprint(cookies); got != "[login600 login-1 session28800]" {
				t.Errorf("got cookies %s", got)
			}

			var entry map[string]any
			if err := json.Unmarshal([]byte(f.logs.String()), &entry); err != nil {
				t.Fatal(err)
			}
			delete(entry, "time")
			if len(entry) != 5 || entry["level"] != "INFO" || entry["msg"] != "download finished" ||
				entry["uuid"] != id || entry["login"] != "octocat" || entry["size"] != 5.0 {
				t.Errorf("got log entry %v", entry)
			}

			// The session makes another login unnecessary, until it expires.
			f.advance(sessionTime - time.Minute)
			b.open(t, public+"/"+id)
			if got := f.gh.Requests("authorize"); got != 1 {
				t.Errorf("got %d logins with a valid session, want 1", got)
			}
			f.advance(2 * time.Minute)
			b.open(t, public+"/"+id)
			if got := f.gh.Requests("authorize"); got != 2 {
				t.Errorf("got %d logins after the session expired, want 2", got)
			}
		})
	}
}

func TestLoginInTwoTabs(t *testing.T) {
	f := newFixture(t)
	b := f.newBrowser(t)
	first, second := f.upload(t, "a", []byte("first")), f.upload(t, "b", []byte("second"))
	firstCallback, secondCallback := b.startLogin(t, first), b.startLogin(t, second)
	if _, body := b.open(t, secondCallback.String()); body != "second" {
		t.Errorf("second tab: got %q", body)
	}
	if _, body := b.open(t, firstCallback.String()); body != "first" {
		t.Errorf("first tab: got %q", body)
	}
}

func TestInvalidState(t *testing.T) {
	f := newFixture(t)
	for name, test := range map[string]struct {
		change func(query url.Values)
		// other uses the callback URL in another browser, which has started
		// its own login.
		other bool
		wait  time.Duration
	}{
		"wrong":         {change: func(q url.Values) { q.Set("state", strings.Repeat("A", 26)) }},
		"missing":       {change: func(q url.Values) { q.Del("state") }},
		"other browser": {other: true},
		"expired":       {wait: loginTime},
	} {
		t.Run(name, func(t *testing.T) {
			b := f.newBrowser(t)
			callback := b.startLogin(t, unknownID)
			if test.change != nil {
				query := callback.Query()
				test.change(query)
				callback.RawQuery = query.Encode()
			}
			if test.other {
				b = f.newBrowser(t)
				b.startLogin(t, unknownID)
			}
			f.advance(test.wait)
			b.visited = nil
			resp, body := b.open(t, callback.String())
			checkStatus(t, resp, http.StatusBadRequest)
			if !strings.Contains(body, "unknown or too old") || len(b.visited) != 1 {
				t.Errorf("got body %q after visiting %q", body, b.visited)
			}
		})
	}
	if got := f.gh.Requests("access_token"); got != 0 {
		t.Errorf("exchanged %d codes, want 0", got)
	}
	f.logs.check(t)
}

func TestLoginFails(t *testing.T) {
	f := newFixture(t)
	for name, test := range map[string]struct {
		user   string
		code   string
		status int
		logs   []string
	}{
		"declined": {"", "", http.StatusForbidden, nil},
		"bad code": {"octocat", "bad-code", http.StatusBadGateway, []string{"ERROR login failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			f.gh.SetUser(test.user)
			f.logs.reset()
			b := f.newBrowser(t)
			callback := b.startLogin(t, unknownID)
			if test.code != "" {
				query := callback.Query()
				query.Set("code", test.code)
				callback.RawQuery = query.Encode()
				f.private = append(f.private, test.code)
			}
			b.visited = nil
			resp, body := b.open(t, callback.String())
			checkStatus(t, resp, test.status)
			if !strings.Contains(body, "GitHub login") || len(b.visited) != 1 {
				t.Errorf("got body %q after visiting %q", body, b.visited)
			}
			f.logs.check(t, test.logs...)
			// The failed login can't be repeated.
			resp, _ = b.open(t, callback.String())
			checkStatus(t, resp, http.StatusBadRequest)
		})
	}
}

func TestForgedCookies(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	b := f.newBrowser(t)
	callback := b.startLogin(t, id)
	login := b.cookies[0]
	b.open(t, callback.String())
	session := b.cookies[len(b.cookies)-1]

	resp, _ := f.get(t, "/"+id, "Cookie: "+session.Name+"="+session.Value)
	checkStatus(t, resp, http.StatusOK)

	content, mac, _ := strings.Cut(session.Value, ".")
	decoded, err := base64.RawURLEncoding.DecodeString(content)
	if err != nil {
		t.Fatal(err)
	}
	tampered := base64.RawURLEncoding.EncodeToString(bytes.Replace(decoded, []byte("octocat"), []byte("hubot"), 1))
	f.gh.SetMembership("hubot", "active")
	for name, value := range map[string]string{
		"tampered":     tampered + "." + mac,
		"no MAC":       content,
		"login cookie": login.Value,
	} {
		t.Run(name+" as session", func(t *testing.T) {
			resp, _ := f.get(t, "/"+id, "Cookie: "+session.Name+"="+value)
			checkStatus(t, resp, http.StatusFound)
			if location := resp.Header.Get("Location"); !strings.HasPrefix(location, f.gh.URL+"/login/oauth/authorize?") {
				t.Errorf("got Location %q", location)
			}
		})
	}
	t.Run("session as login cookie", func(t *testing.T) {
		resp, _ := f.get(t, callbackPath+"?code=x&state=y", "Cookie: "+strings.Replace(session.Name, "session", "login-y", 1)+"="+session.Value)
		checkStatus(t, resp, http.StatusBadRequest)
	})
}

func TestTeamCheck(t *testing.T) {
	f := newFixture(t)
	f.gh.SetMembership("invited", "pending")
	id := f.upload(t, "file", []byte("hello"))
	for name, test := range map[string]struct {
		login, id string
		status    int
		logs      string
	}{
		"member":                     {"octocat", id, http.StatusOK, "INFO download finished"},
		"non-member":                 {"outsider", id, http.StatusForbidden, "WARN download refused"},
		"pending member":             {"invited", id, http.StatusForbidden, "WARN download refused"},
		"member, unknown upload":     {"octocat", unknownID, http.StatusNotFound, "WARN download refused"},
		"non-member, unknown upload": {"outsider", unknownID, http.StatusForbidden, "WARN download refused"},
		"login with special letters": {"a?b/..", id, http.StatusForbidden, "WARN download refused"},
	} {
		t.Run(name, func(t *testing.T) {
			f.logs.reset()
			resp, _ := f.get(t, "/"+test.id, f.bearerHeader(test.login))
			checkStatus(t, resp, test.status)
			f.logs.check(t, test.logs)
		})
	}
}

func TestDeletedUpload(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "secret-name", []byte("hello"))
	st, err := store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: f.s3.Endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	deletion := store.Deletion{DeletedAt: time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC), Reason: "of a test"}
	if err := st.Delete(t.Context(), id, deletion); err != nil {
		t.Fatal(err)
	}
	resp, body := f.get(t, "/"+id, f.bearerHeader("octocat"))
	checkStatus(t, resp, http.StatusGone)
	if want := "This upload was deleted on December 24, 2026, because of a test.\n"; body != want {
		t.Errorf("got body %q, want %q", body, want)
	}

	// An outsider gets the same answer as for an unknown upload.
	resp, body = f.get(t, "/"+id, f.bearerHeader("outsider"))
	checkStatus(t, resp, http.StatusForbidden)
	if _, unknown := f.get(t, "/"+unknownID, f.bearerHeader("outsider")); body != unknown {
		t.Errorf("got body %q for a deleted upload and %q for an unknown one", body, unknown)
	}
	f.logs.check(t, "WARN download refused", "WARN download refused", "WARN download refused")
}

func TestRemovedMember(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	b := f.newBrowser(t)
	resp, _ := b.open(t, publicURL+"/"+id)
	checkStatus(t, resp, http.StatusOK)
	f.gh.SetMembership("octocat", "")
	resp, _ = b.open(t, publicURL+"/"+id)
	checkStatus(t, resp, http.StatusForbidden)
}

func TestWrongAccount(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	b := f.newBrowser(t)
	f.gh.SetUser("outsider")
	resp, _ := b.open(t, publicURL+"/"+id)
	checkStatus(t, resp, http.StatusForbidden)
	f.gh.SetUser("octocat")
	resp, _ = b.open(t, publicURL+"/"+id)
	checkStatus(t, resp, http.StatusOK)
}

func TestNonMemberIsRemembered(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	header := f.bearerHeader("outsider")
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			resp, _ := f.get(t, "/"+id, header)
			checkStatus(t, resp, http.StatusForbidden)
		})
	}
	wg.Wait()
	if got := f.gh.Requests("memberships"); got != 1 {
		t.Errorf("got %d team checks for a non-member, want 1", got)
	}
	f.gh.SetMembership("outsider", "active")
	f.advance(nonMemberTime)
	for want := 2; want <= 3; want++ {
		resp, _ := f.get(t, "/"+id, header)
		checkStatus(t, resp, http.StatusOK)
		if got := f.gh.Requests("memberships"); got != want {
			t.Errorf("got %d team checks, want %d", got, want)
		}
	}
}

func TestMemoryForNonMembersIsBounded(t *testing.T) {
	f := newFixture(t)
	m := newMembers(f.client, time.Now)
	m.maxLogins = 2
	for _, login := range []string{"a", "b", "c", "d", "e"} {
		if member, err := m.contains(t.Context(), login); err != nil || member {
			t.Errorf("contains(%q) = %v, %v", login, member, err)
		}
		if len(m.logins) > 2 {
			t.Errorf("remembers %d logins, want at most 2", len(m.logins))
		}
	}
}

func TestBadBearerToken(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	for name, header := range map[string]string{
		"from another app": "Bearer " + f.gh.NewToken("octocat", false),
		"unknown":          "Bearer nonsense",
		"empty":            "Bearer",
		"other scheme":     "Basic b2N0b2NhdDp4",
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := f.get(t, "/"+id, "Authorization: "+header)
			checkStatus(t, resp, http.StatusUnauthorized)
			if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("got WWW-Authenticate %q", got)
			}
		})
	}
	f.logs.check(t)
}

func TestFailedLoginLimit(t *testing.T) {
	f := newFixture(t)
	resp, _ := f.get(t, "/"+unknownID)
	location, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	callback := callbackPath + "?code=bad-code&state=" + location.Query().Get("state")
	loginCookie := "Cookie: " + resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value

	const attacker, other = "X-Forwarded-For: 192.0.2.1", "X-Forwarded-For: 192.0.2.2"
	badToken := "Authorization: Bearer nonsense"
	outsider := f.bearerHeader("outsider")
	member := f.bearerHeader("octocat")
	badCode := func(client string) *http.Response {
		resp, _ := f.get(t, callback, loginCookie, client)
		return resp
	}
	withToken := func(token, client string) *http.Response {
		resp, _ := f.get(t, "/"+unknownID, token, client)
		return resp
	}

	for range maxFailedLogins / 3 {
		// These two don't count.
		checkStatus(t, withToken(member, attacker), http.StatusNotFound)
		checkStatus(t, withToken("Authorization: Basic x", attacker), http.StatusUnauthorized)
		checkStatus(t, withToken(outsider, attacker), http.StatusForbidden)
		checkStatus(t, withToken(badToken, attacker), http.StatusUnauthorized)
		checkStatus(t, badCode(attacker), http.StatusBadGateway)
	}
	checks, exchanges := f.gh.Requests("token"), f.gh.Requests("access_token")
	for _, resp := range []*http.Response{withToken(member, attacker), badCode(attacker)} {
		checkStatus(t, resp, http.StatusTooManyRequests)
		if wait, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || wait < 3500 || wait > 3600 {
			t.Errorf("got Retry-After %q, want about an hour", resp.Header.Get("Retry-After"))
		}
	}
	if f.gh.Requests("token") != checks || f.gh.Requests("access_token") != exchanges {
		t.Error("contacted GitHub for a client over the limit")
	}

	checkStatus(t, withToken(badToken, other), http.StatusUnauthorized)
	checkStatus(t, badCode(other), http.StatusBadGateway)
	f.gh.Stop()
	for range maxFailedLogins {
		checkStatus(t, withToken(badToken, other), http.StatusBadGateway)
		checkStatus(t, badCode(other), http.StatusBadGateway)
	}
}

func TestParallelBadTokens(t *testing.T) {
	// These requests fail before the server contacts S3.
	s3test.SetEnv(t)
	f := newFixtureWith(t, nil, "http://127.0.0.1:1", publicURL)
	resume := make(chan struct{})
	f.gh.Replace(func(http.ResponseWriter, *http.Request) bool {
		<-resume
		return false
	})
	statuses := make(chan int)
	for range maxFailedLogins + 1 {
		go func() {
			resp, _ := f.get(t, "/"+unknownID, "Authorization: Bearer nonsense")
			statuses <- resp.StatusCode
		}()
	}
	// GitHub hasn't answered yet, so this is the request above the limit.
	if status := <-statuses; status != http.StatusTooManyRequests {
		t.Errorf("got status %d, want 429", status)
	}
	close(resume)
	for range maxFailedLogins {
		if status := <-statuses; status != http.StatusUnauthorized {
			t.Errorf("got status %d, want 401", status)
		}
	}
}

// The clients of these requests have already disconnected.
func TestDisconnectedClients(t *testing.T) {
	s3test.SetEnv(t)
	f := newFixtureWith(t, nil, "http://127.0.0.1:1", publicURL)
	s := New(Config{PublicURL: publicURL}, nil, f.client, slog.New(slog.DiscardHandler))
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	send := func(handler http.HandlerFunc, target, header, value string) *http.Response {
		r := httptest.NewRequestWithContext(gone, http.MethodGet, target, nil)
		r.SetPathValue("uuid", unknownID)
		r.Header.Set(header, value)
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result()
	}

	login := send(s.download, "/"+unknownID, "", "")
	location, err := login.Location()
	if err != nil {
		t.Fatal(err)
	}
	cookie := login.Cookies()[0]
	for range maxFailedLogins / 2 {
		send(s.download, "/"+unknownID, "Authorization", "Bearer nonsense")
		send(s.callback, callbackPath+"?code=bad-code&state="+location.Query().Get("state"), "Cookie", cookie.Name+"="+cookie.Value)
	}
	checkStatus(t, send(s.download, "/"+unknownID, "Authorization", "Bearer nonsense"), http.StatusTooManyRequests)
	if tokens, codes := f.gh.Requests("token"), f.gh.Requests("access_token"); tokens != maxFailedLogins/2 || codes != maxFailedLogins/2 {
		t.Errorf("GitHub checked %d tokens and %d codes, want %d of each", tokens, codes, maxFailedLogins/2)
	}

	for range 2 {
		if member, err := s.members.contains(gone, "outsider"); err != nil || member {
			t.Errorf("contains() = %v, %v", member, err)
		}
	}
	if got := f.gh.Requests("memberships"); got != 1 {
		t.Errorf("got %d team checks for a non-member, want 1", got)
	}
}

func TestInvalidUUID(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/x", "/urn:uuid:" + unknownID, "/%7B" + unknownID + "%7D", "/" + strings.Repeat("A", 32), "/%2Fexample.com"} {
		resp, _ := f.get(t, path)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: got status %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestGitHubDown(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	b := f.newBrowser(t)
	b.open(t, publicURL+"/"+id)
	other := f.newBrowser(t)
	callback := other.startLogin(t, id)
	header := f.bearerHeader("octocat")
	f.logs.reset()
	f.gh.Stop()

	resp, _ := b.open(t, publicURL+"/"+id)
	checkStatus(t, resp, http.StatusBadGateway)
	resp, _ = f.get(t, "/"+id, header)
	checkStatus(t, resp, http.StatusBadGateway)
	resp, _ = other.open(t, callback.String())
	checkStatus(t, resp, http.StatusBadGateway)
	f.logs.check(t, "ERROR download failed", "ERROR can't check a token", "ERROR login failed")
}

func TestFilenames(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"my logs.tar.gz", `a"b';c=d*%41+&,.txt`, "日志 ü😀.log"} {
		id := f.upload(t, name, nil)
		resp, _ := f.get(t, "/"+id, f.bearerHeader("octocat"))
		checkStatus(t, resp, http.StatusOK)
		disposition, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || params["filename"] != name {
			t.Errorf("got %q for %q: %v", resp.Header.Get("Content-Disposition"), name, err)
		}
		f.logs.reset()
	}
}

func TestHead(t *testing.T) {
	f := newFixture(t)
	id := f.upload(t, "file", []byte("hello"))
	req, err := http.NewRequest(http.MethodHead, "http://"+f.address+"/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", strings.TrimPrefix(f.bearerHeader("octocat"), "Authorization: "))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	checkStatus(t, resp, http.StatusOK)
	if resp.ContentLength != 5 {
		t.Errorf("got Content-Length %d, want 5", resp.ContentLength)
	}
	f.logs.check(t)
}

func TestStorageFailsDuringDownload(t *testing.T) {
	s3 := s3test.Start(t)
	target, err := url.Parse(s3.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct{ size, sent int64 }{
		"small file": {5, 2},
		"large file": {10 * mib, 5 * mib},
	} {
		t.Run(name, func(t *testing.T) {
			// The proxy cuts off the data after some bytes.
			proxy := httptest.NewServer(&httputil.ReverseProxy{
				Rewrite: func(r *httputil.ProxyRequest) {
					r.SetURL(target)
					r.Out.Host = r.In.Host // the request's signature covers the Host header
				},
				ModifyResponse: func(resp *http.Response) error {
					if resp.Request.Method == http.MethodGet && strings.HasSuffix(resp.Request.URL.Path, "/data") {
						resp.Body = struct {
							io.Reader
							io.Closer
						}{io.MultiReader(io.LimitReader(resp.Body, test.sent), brokenReader{}), resp.Body}
					}
					return nil
				},
				FlushInterval: -1,
				ErrorLog:      log.New(io.Discard, "", 0),
			})
			defer proxy.Close()
			f := newFixtureWith(t, s3, proxy.URL, publicURL)
			id := f.upload(t, "secret-name", make([]byte, test.size))

			req, err := http.NewRequest(http.MethodGet, "http://"+f.address+"/"+id, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", strings.TrimPrefix(f.bearerHeader("octocat"), "Authorization: "))
			var received int64
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				received, err = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if err == nil || received > test.sent {
				t.Errorf("got %d bytes and error %v, want a broken transfer", received, err)
			}
			f.logs.check(t, "ERROR download failed")
		})
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("broken") }

func TestDownloadCutOff(t *testing.T) {
	s3 := s3test.Start(t)
	for name, test := range map[string]struct {
		cutOff func(f *fixture, conn net.Conn)
		logs   []string
	}{
		"client disconnects": {
			func(_ *fixture, conn net.Conn) { _ = conn.Close() },
			[]string{"WARN download cut off"},
		},
		"shutdown": {
			func(f *fixture, _ net.Conn) { f.stop() },
			[]string{"WARN cutting off transfers that didn't finish before shutdown", "WARN download cut off"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureWith(t, s3, s3.Endpoint, publicURL)
			id := f.upload(t, "secret-name", make([]byte, 20*mib))
			conn, err := net.Dial("tcp", f.address)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_, _ = io.WriteString(conn, "GET /"+id+" HTTP/1.1\r\nHost: x\r\n"+f.bearerHeader("octocat")+"\r\n\r\n")
			if _, err := io.ReadFull(conn, make([]byte, mib)); err != nil {
				t.Fatal(err)
			}
			test.cutOff(f, conn)
			waitFor(t, "the log entry", func() bool { return strings.Contains(f.logs.String(), "cut off") })
			f.logs.check(t, test.logs...)
		})
	}
}

func TestSlowDownloads(t *testing.T) {
	const interval = stallTimeout - time.Second
	const block = 32 << 10 // the buffer size of io.Copy
	for name, test := range map[string]struct {
		clientReads   int // blocks
		storageStalls bool
		want          error
		after         time.Duration
	}{
		"slow client and storage": {10, false, nil, 20 * interval},
		"stalled client":          {5, false, errClientGone, 10*interval + interval + stallTimeout},
		"stalled storage":         {10, true, errStorageStalled, 20*interval + stallTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &logBuffer{}
				result := make(chan error, 1)
				srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Length", fmt.Sprint(11*block))
					w.(http.Flusher).Flush() // the client reads the header at once
					begin := time.Now()
					body, ctx := newDownloadWriter(w, r)
					defer body.stop()
					for range 10 {
						time.Sleep(interval) // S3 is slow, too
						if err := ctx.Err(); err != nil {
							t.Errorf("cancelled the S3 request after %v", time.Since(begin))
						}
						if _, err := body.Write(make([]byte, block)); err != nil {
							result <- err
							break
						}
					}
					if test.storageStalls {
						<-ctx.Done()
						result <- context.Cause(ctx)
					}
					if got := time.Since(begin); got != test.after {
						t.Errorf("download ended after %v, want %v", got, test.after)
					}
					close(result)
				}), slog.New(slog.NewJSONHandler(logs, nil)))
				client, conn := net.Pipe()
				listener := make(pipeListener, 1)
				listener <- conn
				go func() { _ = srv.Serve(listener) }()

				_, _ = io.WriteString(client, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
				reader := bufio.NewReaderSize(client, 1)
				for line := ""; line != "\r\n"; {
					line, _ = reader.ReadString('\n')
				}
				for range test.clientReads {
					// Wait for the server's next write.
					_, _ = reader.ReadByte()
					time.Sleep(interval)
					_, _ = io.CopyN(io.Discard, reader, block-1)
				}
				if err := <-result; err != test.want {
					t.Errorf("got %v, want %v", err, test.want)
				}
				_ = client.Close()
				close(listener)
				time.Sleep(time.Second) // net/http delays closing the connection
				logs.check(t)
			})
		})
	}
}
