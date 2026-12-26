// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/server"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const unknownID = "00000000-0000-4000-8000-000000000000"

func TestMain(m *testing.M) {
	keyring.MockInit() // never use the real keychain
	os.Exit(m.Run())
}

// fixture is a logbox server behind a proxy, and a client in an empty directory.
// "octocat" confirms each login and is a team member.
type fixture struct {
	*Client
	gh    *githubtest.Server
	store *store.Store
	url   string // of the proxy
	id    string // of an upload with the name "app.log" and the content "hello"

	contacts atomic.Int64 // connections and requests to the proxy
	skew     atomic.Int64 // how far the clock is ahead
	edit     func(*http.Response)
	stdout   bytes.Buffer
	stderr   bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	keyring.MockInit()
	f := &fixture{gh: githubtest.Start(t)}
	f.gh.SetUser("octocat")
	f.gh.SetMembership("octocat", "active")
	var err error
	f.store, err = store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: s3test.Start(t).Endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{
		PublicURL:      "https://logs.example.com",
		CookieKey:      make([]byte, 32),
		MaxFileSize:    1 << 20,
		MaxTotalSize:   1 << 30,
		UploadsPerHour: 100,
	}, f.store, github.New(github.Config{
		Org:          githubtest.Org,
		Team:         githubtest.Team,
		ClientID:     githubtest.ClientID,
		ClientSecret: githubtest.ClientSecret,
		PrivateKey:   f.gh.Key,
		APIURL:       f.gh.URL,
		LoginURL:     f.gh.URL,
	}), slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	proxy := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: listener.Addr().String()})
		},
		ModifyResponse: func(resp *http.Response) error {
			if f.edit != nil {
				f.edit(resp)
			}
			return nil
		},
		ErrorLog: log.New(io.Discard, "", 0),
	})
	countContacts(proxy, &f.contacts)
	f.url = proxy.URL

	f.Client = New(&f.stdout, &f.stderr)
	f.github = f.gh.URL
	f.now = func() time.Time { return time.Now().Add(time.Duration(f.skew.Load())) }
	f.wait = func(_ context.Context, d time.Duration) error {
		f.skew.Add(int64(d))
		return nil
	}
	f.gh.SetUserClock(f.now)
	f.id = f.upload(t, "app.log", "hello")
	t.Chdir(t.TempDir())
	t.Cleanup(func() {
		f.http.CloseIdleConnections()
		f.checkOutput(t, f.stdout.String()+f.stderr.String())
	})
	return f
}

// countContacts starts srv and counts its connections and requests.
func countContacts(srv *httptest.Server, contacts *atomic.Int64) {
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew || state == http.StateActive {
			contacts.Add(1)
		}
	}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // it would report TLS requests to this plain HTTP server
	srv.Start()
}

func (f *fixture) upload(t *testing.T, name, content string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, f.url+"/"+name, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: status %d, %v", resp.StatusCode, err)
	}
	return strings.TrimSpace(string(body[strings.LastIndex(string(body), "/")+1:]))
}

func (f *fixture) login(t *testing.T) {
	t.Helper()
	if err := f.Login(t.Context(), f.url); err != nil {
		t.Fatal(err)
	}
}

// checkOutput fails if text has a token, or a character that a terminal could
// interpret.
func (f *fixture) checkOutput(t *testing.T, text string) {
	t.Helper()
	for _, secret := range f.gh.Secrets() {
		if strings.Contains(text, secret) {
			t.Errorf("output contains a secret: %q", text)
		}
	}
	if clean := Printable(text, '?'); clean != strings.ReplaceAll(text, "\n", "?") {
		t.Errorf("output contains control characters: %q", text)
	}
}

// checkError checks that err contains all of want.
func (f *fixture) checkError(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil, want an error with %q", want)
	}
	f.checkOutput(t, err.Error())
	for _, part := range want {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("got error %q, want one with %q", err, part)
		}
	}
}

// checkFiles compares the names in the current directory.
func checkFiles(t *testing.T, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got files %q, want %q", got, want)
	}
}

func checkContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s: got content %q, %v, want %q", path, got, err, want)
	}
}

func TestLoginAndDownload(t *testing.T) {
	f := newFixture(t)
	f.gh.SetDeviceAnswers("authorization_pending", "slow_down", "authorization_pending")
	// A server's address has only one form, however the user writes it.
	server := strings.Replace(f.url, "127.0.0.1", "localhost", 1)
	if err := f.Login(t.Context(), strings.Replace(server, "http://localhost", "HTTP://LocalHost", 1)+"/"); err != nil {
		t.Fatal(err)
	}
	// The stand-in also checks each interval.
	if got := time.Duration(f.skew.Load()); got != (5+5+10+10)*time.Second {
		t.Errorf("waited %v for the login, want 30s", got)
	}
	want := "Open https://github.com/login/device in a browser and enter the code WDJB-MJHT\nWaiting for GitHub...\n" +
		"Stored the login for " + server + " in the OS keychain.\n"
	if got := f.stderr.String(); got != want || f.stdout.Len() > 0 {
		t.Errorf("got messages %q and output %q, want messages %q", got, &f.stdout, want)
	}
	f.stderr.Reset()

	saved := f.id + "-app.log"
	for _, test := range []struct{ link, output, want string }{
		{server + "/" + f.id, "", saved + "\n"},
		{strings.Replace(server, "localhost", "LOCALHOST", 1) + "/" + f.id, "other", "other\n"},
		{server + "/" + f.id, "-", "hello"},
	} {
		f.stdout.Reset()
		if err := f.Get(t.Context(), test.link, test.output); err != nil {
			t.Fatal(err)
		}
		if got := f.stdout.String(); got != test.want || f.stderr.Len() > 0 {
			t.Errorf("--output %q: got output %q and messages %q, want output %q", test.output, got, &f.stderr, test.want)
		}
	}
	checkFiles(t, saved, "other")
	checkContent(t, saved, "hello")
	checkContent(t, "other", "hello")
}

func TestLoginFails(t *testing.T) {
	f := newFixture(t)
	for name, test := range map[string]struct {
		answer string
		edit   func(*http.Response)
		want   string
	}{
		"denied":       {"access_denied", nil, "cancelled on GitHub"},
		"expired":      {"expired_token", nil, "code has expired"},
		"other error":  {"device_flow_disabled", nil, "device_flow_disabled"},
		"wrong server": {"", func(resp *http.Response) { resp.StatusCode = http.StatusNotFound }, "doesn't seem to be a working logbox server"},
		"token is refused": {"", func(resp *http.Response) {
			if strings.HasPrefix(resp.Request.URL.Path, "/0000") {
				resp.StatusCode = http.StatusUnauthorized
			}
		}, "did not store it"},
	} {
		t.Run(name, func(t *testing.T) {
			f.edit = test.edit
			f.gh.SetDeviceAnswers()
			if test.answer != "" {
				f.gh.SetDeviceAnswers(test.answer)
			}
			f.checkError(t, f.Login(t.Context(), f.url), test.want)
			if _, err := keyring.Get(keychainService, f.url); err != keyring.ErrNotFound {
				t.Errorf("got %v from the keychain, want ErrNotFound", err)
			}
		})
	}

	t.Run("not a member", func(t *testing.T) {
		f.edit = nil
		f.gh.SetDeviceAnswers()
		f.gh.SetMembership("octocat", "")
		f.checkError(t, f.Login(t.Context(), f.url), "stored the login", "only members of the configured GitHub team")
	})
	t.Run("no keychain", func(t *testing.T) {
		keyring.MockInitWithError(errors.New("no such service"))
		f.contacts.Store(0)
		f.checkError(t, f.Login(t.Context(), f.url), "keychain", "no such service")
		f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, ""), "keychain", "no such service")
		if got := f.contacts.Load(); got != 0 {
			t.Errorf("contacted the server %d times", got)
		}
	})
	checkFiles(t)
}

func TestExpiredLogin(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.skew.Add(int64(8 * time.Hour))
	before := f.gh.Requests("access_token")
	for _, output := range []string{"a", "b"} {
		if err := f.Get(t.Context(), f.url+"/"+f.id, output); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.gh.Requests("access_token") - before; got != 1 {
		t.Errorf("got %d refreshes for two downloads, want 1", got)
	}

	f.gh.RevokeUserTokens()
	f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, ""), "no longer accepts", "`logbox login "+f.url+"`")
	f.skew.Add(int64(8 * time.Hour))
	f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, ""), "expired or was revoked", "`logbox login "+f.url+"`")

	f.gh.Stop()
	f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, ""), "try again later")
	checkFiles(t, "a", "b")
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestSimultaneousRefresh starts a second download after GitHub has accepted the
// refresh token of the first, but before the first has stored the new one.
func TestSimultaneousRefresh(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.skew.Add(int64(8 * time.Hour))

	firstDone, secondWaits, secondDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	release := sync.OnceFunc(func() { close(secondWaits) })
	second := *f.Client
	second.stdout = io.Discard
	second.wait = func(context.Context, time.Duration) error {
		release()
		<-firstDone
		return nil
	}
	first := *f.Client
	first.http = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := f.http.Transport.RoundTrip(req)
		if strings.HasSuffix(req.URL.Path, "/access_token") {
			go func() {
				secondDone <- second.Get(t.Context(), f.url+"/"+f.id, "second")
				release() // in case it failed without waiting
			}()
			<-secondWaits
		}
		return resp, err
	})}
	err := first.Get(t.Context(), f.url+"/"+f.id, "first")
	close(firstDone)
	if err := errors.Join(err, <-secondDone); err != nil {
		t.Error(err)
	}
	checkFiles(t, "first", "second")
}

func TestUnknownServer(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	var otherContacts atomic.Int64
	other := httptest.NewUnstartedServer(http.NotFoundHandler())
	countContacts(other, &otherContacts)
	defer other.Close()

	host := strings.TrimPrefix(f.url, "http://")
	const unknown, malformed = "not logged in to ", "must have the form"
	for name, test := range map[string]struct{ link, want string }{
		"other port":    {other.URL, unknown + other.URL + ","},
		"other scheme":  {"https://" + host, unknown + "https://" + host + ","},
		"other host":    {strings.Replace(f.url, "127.0.0.1", "localhost", 1), unknown + "http://localhost:"},
		"known as user": {f.url + "@" + strings.TrimPrefix(other.URL, "http://"), malformed},
		"user":          {"http://octocat@" + host, malformed},
		"password":      {"http://octocat:x@" + host, malformed},
		"path":          {f.url + "/x", malformed},
		"empty path":    {f.url + "/", malformed},
		"backslash":     {f.url + `\@example.com`, malformed},
		"shell command": {"https://$(id)", "invalid host name"},
		"no encryption": {"http://logs.example.com", "https://"},
	} {
		t.Run(name, func(t *testing.T) {
			f.contacts.Store(0)
			f.checkError(t, f.Get(t.Context(), test.link+"/"+f.id, ""), test.want)
			if got := f.contacts.Load() + otherContacts.Load(); got != 0 {
				t.Errorf("contacted a server %d times", got)
			}
		})
	}
	for _, suffix := range []string{"", "?x", "#x", "/", "%20"} {
		f.contacts.Store(0)
		link := f.url + "/" + strings.ToUpper(f.id)
		if suffix != "" {
			link = f.url + "/" + f.id + suffix
		}
		f.checkError(t, f.Get(t.Context(), link, ""), malformed)
		if got := f.contacts.Load(); got != 0 {
			t.Errorf("%q: contacted the server %d times", link, got)
		}
	}
	checkFiles(t)
}

func TestParseServer(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Logs.Example.com:443/": "https://logs.example.com",
		"https://logs.example.com:8443": "https://logs.example.com:8443",
		"https://logs.example.com:80":   "https://logs.example.com:80",
		"http://localhost:80":           "http://localhost",
		"http://[0:0::1]:8080":          "http://[::1]:8080",
		"https://[2001:DB8::1]:443":     "https://[2001:db8::1]",
		"http://logs.example.com":       "",
		"http://localhost.example.com":  "",
		"http://192.0.2.1":              "",
		"https://user@logs.example.com": "",
		"https://logs.example.com/path": "",
		"https://logs.example.com?":     "",
		"https://lögs.example.com":      "",
		"https://:443":                  "",
		"ftp://localhost":               "",
		"logs.example.com":              "",
	} {
		if got, err := parseServer(raw); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: got %q, %v, want %q", raw, got, err, want)
		}
	}
}

func TestRedirect(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	var otherContacts atomic.Int64
	other := httptest.NewUnstartedServer(http.NotFoundHandler())
	countContacts(other, &otherContacts)
	defer other.Close()
	f.edit = func(resp *http.Response) {
		resp.StatusCode = http.StatusTemporaryRedirect
		resp.Header.Set("Location", other.URL+"/"+f.id)
	}
	f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, ""), "redirect")
	f.checkError(t, f.Login(t.Context(), f.url), "redirect")
	if got := otherContacts.Load(); got != 0 {
		t.Errorf("contacted the other host %d times", got)
	}
	checkFiles(t)
}

func TestBadDownload(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	for name, test := range map[string]struct {
		edit func(*http.Response)
		want string
	}{
		"damaged":   {func(resp *http.Response) { resp.Body = io.NopCloser(strings.NewReader("hellO")) }, "checksum doesn't match"},
		"truncated": {func(resp *http.Response) { resp.Body = io.NopCloser(io.LimitReader(resp.Body, 3)) }, "unexpected EOF"},
		"truncated without a size": {func(resp *http.Response) {
			resp.Header.Del("Content-Length")
			resp.Body = io.NopCloser(io.LimitReader(resp.Body, 3))
		}, "checksum doesn't match"},
		"no digest":    {func(resp *http.Response) { resp.Header.Del("Repr-Digest") }, "didn't send a SHA-256"},
		"other digest": {func(resp *http.Response) { resp.Header.Set("Repr-Digest", "sha-512=:AAAA:") }, "didn't send a SHA-256"},
		"short digest": {func(resp *http.Response) { resp.Header.Set("Repr-Digest", "sha-256=:AAAA:") }, "didn't send a SHA-256"},
	} {
		t.Run(name, func(t *testing.T) {
			f.edit = test.edit
			for _, output := range []string{"", "-"} {
				f.stdout.Reset()
				f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, output), test.want)
				if output == "" && f.stdout.Len() > 0 {
					t.Errorf("printed %q", &f.stdout)
				}
			}
			checkFiles(t)
		})
	}
}

func TestExistingFile(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	name := f.id + "-app.log"
	create := func() {
		if err := os.WriteFile(name, []byte("mine"), 0o600); err != nil {
			t.Error(err)
		}
	}
	check := func(when string) {
		t.Helper()
		for _, output := range []string{"", name} {
			f.checkError(t, f.Get(t.Context(), f.url+"/"+f.id, output), name+" already exists", "--output")
			checkContent(t, name, "mine")
			checkFiles(t, name)
			if when == "during" {
				_ = os.Remove(name)
			}
		}
	}
	create()
	check("before")
	_ = os.Remove(name)

	transport := f.http.Transport
	f.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil {
			resp.Body = &hookedBody{resp.Body, create}
		}
		return resp, err
	})
	check("during")
}

// hookedBody calls hook before each Read.
type hookedBody struct {
	io.ReadCloser
	hook func()
}

func (b *hookedBody) Read(p []byte) (int, error) {
	b.hook()
	return b.ReadCloser.Read(p)
}

func TestServerMessages(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	link := f.url + "/" + f.id

	f.checkError(t, f.Get(t.Context(), f.url+"/"+unknownID, ""), "unknown upload", "404")

	f.edit = func(resp *http.Response) {
		resp.StatusCode = http.StatusBadGateway
		resp.Header.Del("Content-Length")
		resp.Body = io.NopCloser(strings.NewReader("bad\x1b]0;title\x07\r\n\u009b\u202egateway" + strings.Repeat("x", 5000) + "end"))
	}
	err := f.Get(t.Context(), link, "")
	f.checkError(t, err, "bad ]0;title", "gatewayxxx", "502")
	if len(err.Error()) > maxMessage+100 {
		t.Errorf("got an error with %d bytes, want at most %d", len(err.Error()), maxMessage+100)
	}
	f.edit = func(resp *http.Response) {
		resp.StatusCode = http.StatusBadGateway
		resp.Header.Del("Content-Length")
		resp.Body = http.NoBody
	}
	f.checkError(t, f.Get(t.Context(), link, ""), "didn't give a reason", "502")
	f.edit = nil

	if err := f.store.Delete(t.Context(), f.id, store.Deletion{DeletedAt: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), Reason: "of a test"}); err != nil {
		t.Fatal(err)
	}
	f.checkError(t, f.Get(t.Context(), link, ""), "deleted on December 24, 2026, because of a test", "410")

	f.gh.SetMembership("octocat", "")
	f.checkError(t, f.Get(t.Context(), link, ""), "only members of the configured GitHub team", "403")

	for range 30 {
		resp, err := f.open(t.Context(), f.url, f.id, "nonsense")
		if err == nil {
			_ = resp.Body.Close()
			t.Fatal("the server accepted a bad token")
		}
	}
	f.checkError(t, f.Get(t.Context(), link, ""), "too many failed logins", "429")
	checkFiles(t)
}

func TestHostileFilename(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.edit = func(resp *http.Response) {
		resp.Header.Set("Content-Disposition", "attachment; filename*=UTF-8''..%2F..%2Fa%1B%5B2J%3A.log")
	}
	if err := f.Get(t.Context(), f.url+"/"+f.id, ""); err != nil {
		t.Fatal(err)
	}
	checkFiles(t, f.id+"-a_[2J_.log")
}

func TestLocalName(t *testing.T) {
	for name, want := range map[string]string{
		"my logs.tar.gz":                       "-my logs.tar.gz",
		"日志 ü😀.log":                            "-日志 ü😀.log",
		".envrc":                               "-.envrc",
		"../../etc/passwd":                     "-passwd",
		`C:\Windows\a.dll`:                     "-a.dll",
		"dir/":                                 "",
		"..":                                   "",
		"":                                     "",
		"a\x00b\x1b[2J\r\n\x7f":                "-a_b_[2J___",
		"gnp.\u202eexe":                        "-gnp._exe",
		`a<b>c:d"e|f?g*h`:                      "-a_b_c_d_e_f_g_h",
		"file. . ":                             "-file",
		"a\xffb":                               "-a\ufffdb",
		strings.Repeat("x", 300) + ".tar.gz":   "-" + strings.Repeat("x", 193) + ".tar.gz",
		"x" + strings.Repeat("é", 150) + ".gz": "-" + strings.Repeat("é", 98) + ".gz",
	} {
		disposition := "attachment; filename*=UTF-8''" + strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
		if got := localName(unknownID, disposition); got != unknownID+want {
			t.Errorf("%q: got %q, want %q", name, got, unknownID+want)
		}
	}
	for _, disposition := range []string{"", "attachment", "nonsense;;;", `attachment; filename="a`} {
		if got := localName(unknownID, disposition); got != unknownID {
			t.Errorf("%s: got %q, want only the UUID", disposition, got)
		}
	}
}

func TestStalledServer(t *testing.T) {
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(make([]byte, 32)) + ":"
	for name, headers := range map[string]bool{"before the headers": false, "during the download": true} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				keyring.MockInit()
				const server = "https://logs.example.com"
				if err := storeCredentials(server, credentials{AccessToken: "x"}); err != nil {
					t.Fatal(err)
				}
				c := New(io.Discard, io.Discard)
				c.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
					if !headers {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					body, w := io.Pipe()
					go func() {
						for range 3 {
							time.Sleep(stallTimeout - time.Second) // slow, but not stalled
							_, _ = io.WriteString(w, "data")
						}
						<-req.Context().Done()
						_ = w.CloseWithError(req.Context().Err())
					}()
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Repr-Digest": {digest}}, Body: body}, nil
				})
				start := time.Now()
				err := c.Get(t.Context(), server+"/"+unknownID, "")
				want := stallTimeout
				if headers {
					want += 3 * (stallTimeout - time.Second)
				}
				if got := time.Since(start); !errors.Is(err, errStalled) || got != want {
					t.Errorf("got %v after %v, want %v after %v", err, got, errStalled, want)
				}
			})
			checkFiles(t)
		})
	}
}
