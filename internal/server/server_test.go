// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const mib = 1 << 20

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// logBuffer collects JSON log lines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// check compares the log with want, which has the level and message of each
// entry, as in "INFO upload finished".
func (b *logBuffer) check(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for line := range strings.Lines(b.String()) {
		var entry struct{ Level, Msg string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		got = append(got, entry.Level+" "+entry.Msg)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got log messages %q, want %q in:\n%s", got, want, b)
	}
}

// testServer is a running logbox server.
type testServer struct {
	address string
	logs    *logBuffer
	// stop shuts the server down and waits for it.
	stop func()
}

// start runs a server with cfg and with defaults for the limits that cfg
// doesn't set.
func start(t *testing.T, endpoint string, cfg Config) *testServer {
	t.Helper()
	return startWithGitHub(t, endpoint, cfg, nil, time.Now)
}

func startWithGitHub(t *testing.T, endpoint string, cfg Config, gh *github.Client, now func() time.Time) *testServer {
	t.Helper()
	if cfg.PublicURL == "" {
		cfg.PublicURL = "https://logs.example.com"
	}
	if cfg.MaxFileSize == 0 {
		cfg.MaxFileSize = 20 * mib
	}
	if cfg.MaxTotalSize == 0 {
		cfg.MaxTotalSize = 1000 * mib
	}
	if cfg.UploadsPerHour == 0 {
		cfg.UploadsPerHour = 100
	}
	st, err := store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	s := New(cfg, st, gh, slog.New(slog.NewJSONHandler(logs, nil)))
	s.grace = 0
	s.now, s.members.now = now, now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return &testServer{listener.Addr().String(), logs, stop}
}

// put uploads body and returns the response with its body read. A size of -1
// makes the request chunked.
func (s *testServer) put(t *testing.T, path string, size int64, body io.Reader, forwardedFor string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, "http://"+s.address+path, io.NopCloser(body))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = size
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	// Like curl, wait for the server's go-ahead, so that an early refusal can't
	// interrupt the sending of the body.
	req.Header.Set("Expect", "100-continue")
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, ExpectContinueTimeout: time.Minute}}
	resp, err := client.Do(req)
	if err != nil {
		t.Error(err)
		return &http.Response{}, ""
	}
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
	}
	return resp, string(content)
}

func checkStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Errorf("got status %d, want %d", resp.StatusCode, want)
	}
}

func TestUpload(t *testing.T) {
	s3 := s3test.Start(t)
	s := start(t, s3.Endpoint, Config{})
	resp, body := s.put(t, "/C:%5Clogs%2Fmy%20logs.tar.gz", 5, strings.NewReader("hello"), "")
	checkStatus(t, resp, http.StatusCreated)
	if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("got content type %q", got)
	}
	match := regexp.MustCompile(`^https://logs\.example\.com/([0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})\n$`).FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("got body %q", body)
	}
	if got := s3.Get(t, "uploads/"+match[1]+"/data"); string(got) != "hello" {
		t.Errorf("got data %q", got)
	}
	var info store.Info
	if err := json.Unmarshal(s3.Get(t, "uploads/"+match[1]+"/info.json"), &info); err != nil {
		t.Fatal(err)
	}
	if info.Filename != "my logs.tar.gz" {
		t.Errorf("got filename %q", info.Filename)
	}

	var entry map[string]any
	if err := json.Unmarshal([]byte(s.logs.String()), &entry); err != nil {
		t.Fatal(err)
	}
	delete(entry, "time")
	if len(entry) != 4 || entry["level"] != "INFO" || entry["msg"] != "upload finished" ||
		entry["uuid"] != match[1] || entry["size"] != 5.0 {
		t.Errorf("got log entry %v", entry)
	}
}

func TestInvalidFilename(t *testing.T) {
	// These requests must fail before the server contacts S3.
	s3test.SetEnv(t)
	s := start(t, "http://127.0.0.1:1", Config{})
	for name, path := range map[string]string{
		"empty":             "/",
		"trailing slash":    "/logs/",
		"parent directory":  "/logs%2F..",
		"control character": "/a%0Ab",
		"bidi control":      "/logs%E2%80%AEzg.exe",
		"too long":          "/" + strings.Repeat("a", 256),
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := s.put(t, path, 1, strings.NewReader("x"), "")
			checkStatus(t, resp, http.StatusBadRequest)
		})
	}
	s.logs.check(t)
}

func TestFileSizeLimit(t *testing.T) {
	s3 := s3test.Start(t)
	const limit = 10 * mib
	for name, test := range map[string]struct {
		size    int
		chunked bool
		status  int
		logs    []string
	}{
		"at the limit":            {limit, false, http.StatusCreated, []string{"INFO upload finished"}},
		"at the limit, chunked":   {limit, true, http.StatusCreated, []string{"INFO upload finished"}},
		"over the limit":          {limit + 1, false, http.StatusRequestEntityTooLarge, nil},
		"over the limit, chunked": {limit + 1, true, http.StatusRequestEntityTooLarge, []string{"WARN upload refused"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := start(t, s3.Endpoint, Config{MaxFileSize: limit})
			before := len(s3.List(t))
			size := int64(test.size)
			if test.chunked {
				size = -1
			}
			resp, _ := s.put(t, "/file", size, bytes.NewReader(make([]byte, test.size)), "")
			checkStatus(t, resp, test.status)
			if after := s3.List(t); test.status != http.StatusCreated && len(after) != before {
				t.Errorf("left something behind: %q", after)
			}
			s.logs.check(t, test.logs...)
		})
	}
}

// startPartialUpload sends the first 10 of 20 MiB and returns once a multipart
// upload is in progress.
func startPartialUpload(t *testing.T, s *testServer, s3 *s3test.Server) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", s.address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	header := "PUT /secret-name HTTP/1.1\r\nHost: x\r\nContent-Length: " + strconv.Itoa(20*mib) + "\r\n\r\n"
	if _, err := conn.Write(append([]byte(header), make([]byte, 10*mib)...)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the multipart upload", func() bool { return len(s3.List(t)) == 1 })
	return conn
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// heldUpload is an upload that waits for its only byte.
type heldUpload struct {
	conn   net.Conn
	reader *bufio.Reader
}

// holdUpload starts an upload, and returns once the server has started to read the
// body.
func holdUpload(t *testing.T, s *testServer, forwardedFor string) *heldUpload {
	t.Helper()
	conn, err := net.Dial("tcp", s.address)
	if err != nil {
		t.Fatal(err)
	}
	// This also keeps the connection reachable. Otherwise the garbage collector
	// could close it, which would end the upload.
	t.Cleanup(func() { _ = conn.Close() })
	_, _ = io.WriteString(conn, "PUT /file HTTP/1.1\r\nHost: x\r\nX-Forwarded-For: "+forwardedFor+"\r\nContent-Length: 1\r\nExpect: 100-continue\r\n\r\n")
	u := &heldUpload{conn, bufio.NewReader(conn)}
	u.expect(t, "100")
	return u
}

func (u *heldUpload) expect(t *testing.T, want string) {
	t.Helper()
	if line, err := u.reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 "+want) {
		t.Fatalf("got %q, %v, want status %s", line, err, want)
	}
}

func (u *heldUpload) finish(t *testing.T) {
	t.Helper()
	_, _ = io.WriteString(u.conn, "x")
	_, _ = u.reader.ReadString('\n') // the empty line after the first status
	u.expect(t, "201")
}

func TestSimultaneousUploads(t *testing.T) {
	s3 := s3test.Start(t)
	for name, test := range map[string]struct {
		limit   int
		perHour int
		client  func(i int) string // address of upload i
		status  int
		body    string
	}{
		"all clients": {maxUploads, 2, func(i int) string { return "192.0.2." + strconv.Itoa(i) }, http.StatusServiceUnavailable,
			"too many uploads in progress, try again later\n"},
		"one client": {maxClientUploads, maxClientUploads + 1, func(int) string { return "192.0.2.0" }, http.StatusTooManyRequests,
			"too many uploads in progress from your address, try again later\n"},
	} {
		t.Run(name, func(t *testing.T) {
			// perHour doesn't leave room for the refused upload, so the last one
			// succeeds only if the refused one didn't count.
			s := start(t, s3.Endpoint, Config{UploadsPerHour: test.perHour, TrustedProxies: loopback})
			var last *heldUpload
			for i := range test.limit {
				last = holdUpload(t, s, test.client(i))
			}
			next := test.client(0)
			resp, body := s.put(t, "/refused", 1, strings.NewReader("x"), next)
			checkStatus(t, resp, test.status)
			if got := resp.Header.Get("Retry-After"); got != "60" || body != test.body {
				t.Errorf("got Retry-After %q and body %q", got, body)
			}
			if test.limit < maxUploads {
				resp, _ = s.put(t, "/other-client", 1, strings.NewReader("x"), "192.0.2.1")
				checkStatus(t, resp, http.StatusCreated)
			}
			last.finish(t)
			resp, _ = s.put(t, "/slot-is-free", 1, strings.NewReader("x"), next)
			checkStatus(t, resp, http.StatusCreated)
		})
	}
}

// The timeout for an upload's listing doesn't include the wait for the listings of
// other uploads.
func TestReserveAfterWaiting(t *testing.T) {
	s3 := s3test.Start(t)
	st, err := store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: s3.Endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{MaxTotalSize: 1}, st, nil, nil)
	s.sizeTimeout = time.Second
	s.mu.Lock()
	time.AfterFunc(s.sizeTimeout+100*time.Millisecond, s.mu.Unlock)
	if ok, err := s.reserve(t.Context(), 1); err != nil || !ok {
		t.Errorf("reserve() = %v, %v", ok, err)
	}
}

func TestAnswerDoesNotWaitForListing(t *testing.T) {
	s3 := s3test.Start(t)
	var listings atomic.Int32
	resume := make(chan struct{})
	endpoint := s3.Proxy(t, func(r *http.Request) bool {
		if r.URL.Query().Has("list-type") && listings.Add(1) == 2 {
			<-resume
		}
		return false
	}, nil)
	s := start(t, endpoint, Config{})
	first := holdUpload(t, s, "")
	second := make(chan struct{})
	go func() {
		defer close(second)
		resp, _ := s.put(t, "/second", 1, strings.NewReader("x"), "")
		checkStatus(t, resp, http.StatusCreated)
	}()
	waitFor(t, "the second listing", func() bool { return listings.Load() == 2 })
	_ = first.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer func() { <-second }()
	defer close(resume)
	first.finish(t)
}

func TestHeaderSizeLimit(t *testing.T) {
	s3test.SetEnv(t)
	s := start(t, "http://127.0.0.1:1", Config{})
	req, err := http.NewRequest(http.MethodGet, "http://"+s.address+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Large", strings.Repeat("x", 40<<10))
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	checkStatus(t, resp, http.StatusRequestHeaderFieldsTooLarge)
}

func TestDisconnect(t *testing.T) {
	s3 := s3test.Start(t)
	s := start(t, s3.Endpoint, Config{})
	conn := startPartialUpload(t, s, s3)
	_ = conn.Close()
	waitFor(t, "the log entry", func() bool { return s.logs.String() != "" })
	s.logs.check(t, "WARN upload cut off")
	if logs := s.logs.String(); strings.Contains(logs, "secret-name") || strings.Contains(logs, conn.LocalAddr().String()) {
		t.Errorf("log contains the filename or the client address:\n%s", logs)
	}
	if keys := s3.List(t); len(keys) > 0 {
		t.Errorf("left behind: %q", keys)
	}
}

func TestShutdownCleansUp(t *testing.T) {
	s3 := s3test.Start(t)
	s := start(t, s3.Endpoint, Config{})
	startPartialUpload(t, s, s3)
	s.stop()
	s.logs.check(t, "WARN cutting off transfers that didn't finish before shutdown", "WARN upload cut off")
	if keys := s3.List(t); len(keys) > 0 {
		t.Errorf("left behind: %q", keys)
	}
}

func TestTotalSizeLimit(t *testing.T) {
	s3 := s3test.Start(t)
	const accepted, refused = 3, 3
	s := start(t, s3.Endpoint, Config{MaxFileSize: 4 * mib, MaxTotalSize: accepted * (mib + store.MaxInfoSize), TrustedProxies: loopback})

	// The bodies stay blocked until the server has refused the uploads that
	// don't fit, so all of them are in progress at the same time.
	gate := make(gateReader)
	statuses := make(chan int)
	for i := range accepted + refused {
		go func() {
			resp, _ := s.put(t, "/file", mib, io.MultiReader(gate, bytes.NewReader(make([]byte, mib))), "192.0.2."+strconv.Itoa(i))
			statuses <- resp.StatusCode
		}()
	}
	for range refused {
		if status := <-statuses; status != http.StatusInsufficientStorage {
			t.Errorf("got status %d, want 507", status)
		}
	}
	close(gate)
	for range accepted {
		if status := <-statuses; status != http.StatusCreated {
			t.Errorf("got status %d, want 201", status)
		}
	}

	resp, _ := s.put(t, "/stored-files-count", mib, bytes.NewReader(make([]byte, mib)), "")
	checkStatus(t, resp, http.StatusInsufficientStorage)
	full := "ERROR upload refused, because the storage is full"
	s.logs.check(t, slices.Concat(slices.Repeat([]string{full}, refused), slices.Repeat([]string{"INFO upload finished"}, accepted), []string{full})...)
}

// gateReader is an empty reader that blocks until the channel is closed.
type gateReader chan struct{}

func (c gateReader) Read([]byte) (int, error) {
	<-c
	return 0, io.EOF
}

func TestUnknownLengthReservesMaximum(t *testing.T) {
	s3 := s3test.Start(t)
	s := start(t, s3.Endpoint, Config{MaxFileSize: 2 * mib, MaxTotalSize: 2 * mib})
	resp, _ := s.put(t, "/chunked", -1, strings.NewReader("x"), "")
	checkStatus(t, resp, http.StatusInsufficientStorage)
	resp, _ = s.put(t, "/known", 1, strings.NewReader("x"), "")
	checkStatus(t, resp, http.StatusCreated)
}

func TestRateLimit(t *testing.T) {
	s3 := s3test.Start(t)
	for name, test := range map[string]struct {
		trusted []netip.Prefix
		second  int
	}{
		"untrusted peer": {nil, http.StatusTooManyRequests},
		"trusted peer":   {loopback, http.StatusCreated},
	} {
		t.Run(name, func(t *testing.T) {
			s := start(t, s3.Endpoint, Config{UploadsPerHour: 1, TrustedProxies: test.trusted})
			resp, _ := s.put(t, "/a", 1, strings.NewReader("x"), "192.0.2.1")
			checkStatus(t, resp, http.StatusCreated)
			resp, _ = s.put(t, "/b", 1, strings.NewReader("x"), "192.0.2.2")
			checkStatus(t, resp, test.second)
			resp, _ = s.put(t, "/c", 1, strings.NewReader("x"), "192.0.2.1")
			checkStatus(t, resp, http.StatusTooManyRequests)
			if wait, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || wait < 3500 || wait > 3600 {
				t.Errorf("got Retry-After %q, want about an hour", resp.Header.Get("Retry-After"))
			}
		})
	}
}

func TestStorageDown(t *testing.T) {
	s3test.SetEnv(t)
	s := start(t, "http://127.0.0.1:1", Config{})
	resp, err := http.Get("http://" + s.address + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	checkStatus(t, resp, http.StatusOK)

	resp, body := s.put(t, "/file", 1, strings.NewReader("x"), "")
	checkStatus(t, resp, http.StatusInternalServerError)
	if body != "storage error\n" {
		t.Errorf("got body %q", body)
	}
	s.logs.check(t, "ERROR can't determine the stored size")
}

// pipeListener accepts a single in-memory connection. The fake clock of synctest
// doesn't advance while a goroutine waits for a real network connection.
type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	conn, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}
func (l pipeListener) Close() error   { return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestSlowUploads(t *testing.T) {
	const interval = stallTimeout - time.Second
	for name, test := range map[string]struct {
		size, sent int
		want       error
		after      time.Duration
	}{
		"slow client":     {60, 60, nil, 60 * interval},
		"stalled client":  {60, 30, errCutOff, 30*interval + stallTimeout},
		"too slow client": {100, 100, errCutOff, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &logBuffer{}
				result := make(chan error, 1)
				srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					begin := time.Now()
					_, err := io.Copy(io.Discard, newUploadBody(w, r, mib))
					if got := time.Since(begin); got != test.after {
						t.Errorf("upload ended after %v, want %v", got, test.after)
					}
					if err == nil {
						// S3 may need longer than stallTimeout to finish.
						time.Sleep(2 * stallTimeout)
						err = r.Context().Err()
					}
					result <- err
				}), slog.New(slog.NewJSONHandler(logs, nil)))
				client, conn := net.Pipe()
				listener := make(pipeListener, 1)
				listener <- conn
				go func() { _ = srv.Serve(listener) }()
				go func() { _, _ = io.Copy(io.Discard, client) }()

				_, _ = io.WriteString(client, "PUT / HTTP/1.1\r\nHost: x\r\nContent-Length: "+strconv.Itoa(test.size)+"\r\n\r\n")
				for range test.sent {
					time.Sleep(interval)
					if _, err := client.Write([]byte("x")); err != nil {
						break // the server cut off the upload
					}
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
