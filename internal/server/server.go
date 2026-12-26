// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package server is logbox's HTTP interface.
package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"uuid"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const (
	// stallTimeout is how long a client or S3 may go without making progress.
	stallTimeout = time.Minute
	// uploadTimeout limits the whole upload, however steadily the client sends.
	// The rest of store.PutTimeout is for S3 to finish.
	uploadTimeout = store.PutTimeout - 10*time.Minute
	// maxUploads limits the simultaneous uploads, because each one needs memory
	// for several parts.
	maxUploads = 32
	// maxClientUploads is the part of maxUploads for one client address.
	// Otherwise one person with slow uploads could keep everyone else out.
	maxClientUploads = 4
	// sizeTimeout limits the bucket listing, because other uploads wait for it.
	sizeTimeout = 30 * time.Second
	// shutdownGrace leaves 10 seconds for cleanup, because Kubernetes kills a
	// Pod 30 seconds after asking it to stop, unless the Pod sets another time.
	shutdownGrace = 20 * time.Second

	maxFilename = 255
	// maxFailedLogins is per hour and client address. GitHub limits how many
	// requests we can send, and people outside the team must not use them all up.
	maxFailedLogins = 30
)

// Config holds the server's settings.
type Config struct {
	// PublicURL is the base URL for links to uploads, without a trailing slash.
	PublicURL string
	// TeamName is the display name of the GitHub team, for the upload page.
	TeamName string
	// CookieKey signs the cookies.
	CookieKey      []byte
	MaxFileSize    int64
	MaxTotalSize   int64
	UploadsPerHour int
	// TrustedProxies are the peers whose X-Forwarded-For header counts.
	TrustedProxies []netip.Prefix
	// KeepClosed and KeepUnreferenced are the cleanup's retention times. The
	// server only shows them on the upload page.
	KeepClosed       time.Duration
	KeepUnreferenced time.Duration
}

// Server accepts uploads and lets team members download them.
type Server struct {
	cfg          Config
	store        *store.Store
	github       *github.Client
	members      *members
	log          *slog.Logger
	limiter      *rateLimiter // for uploads
	failedLogins *rateLimiter
	cookiePrefix string // not empty if cookies need HTTPS
	now          func() time.Time
	grace        time.Duration
	sizeTimeout  time.Duration
	transfers    sync.WaitGroup // uploads and downloads
	slots        chan struct{}  // holds one element per upload in progress
	clientSlots  clientSlots

	mu       sync.Mutex
	reserved int64 // bytes set aside for uploads in progress
}

// New returns a Server that keeps its uploads in st.
func New(cfg Config, st *store.Store, gh *github.Client, log *slog.Logger) *Server {
	cookiePrefix := ""
	if strings.HasPrefix(cfg.PublicURL, "https:") {
		cookiePrefix = "__Host-"
	}
	return &Server{
		cfg:          cfg,
		store:        st,
		github:       gh,
		members:      newMembers(gh, time.Now),
		log:          log,
		limiter:      newRateLimiter(cfg.UploadsPerHour),
		failedLogins: newRateLimiter(maxFailedLogins),
		cookiePrefix: cookiePrefix,
		now:          time.Now,
		grace:        shutdownGrace,
		sizeTimeout:  sizeTimeout,
		slots:        make(chan struct{}, maxUploads),
		clientSlots:  clientSlots{used: map[netip.Prefix]int{}},
	}
}

// Serve handles requests until ctx is cancelled. It then gives transfers
// in progress some time to finish, cuts off the rest, and waits for their
// cleanup.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /page.css", pageFile("page.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /page.js", pageFile("page.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("PUT /{filename...}", s.upload)
	mux.HandleFunc("GET /{uuid}", s.download)
	mux.HandleFunc("GET "+callbackPath, s.callback)
	mux.HandleFunc("GET /auth/client-id", s.clientID)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	srv := newHTTPServer(s.requireHTTPS(mux), s.log)

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.grace)
	defer cancel()
	if err := srv.Shutdown(graceCtx); err != nil {
		s.log.Warn("cutting off transfers that didn't finish before shutdown")
		_ = srv.Close()
	}
	s.transfers.Wait()
	return nil
}

// requireHTTPS makes browsers use only HTTPS from now on, if the public URL does.
func (s *Server) requireHTTPS(handler http.Handler) http.Handler {
	if !strings.HasPrefix(s.cfg.PublicURL, "https:") {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000") // a year
		handler.ServeHTTP(w, r)
	})
}

func newHTTPServer(handler http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler: handler,
		// ReadTimeout covers the whole request, and also idle connections.
		// uploadBody extends it while data arrives.
		ReadTimeout: stallTimeout,
		// A client can send a large header and then wait, and the header stays in
		// memory for that time. The default limit is 1 MiB.
		MaxHeaderBytes: 32 << 10,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	s.transfers.Add(1)
	defer s.transfers.Done()

	filename, ok := cleanFilename(r.PathValue("filename"))
	if !ok {
		http.Error(w, "missing or invalid filename", http.StatusBadRequest)
		return
	}
	if r.ContentLength > s.cfg.MaxFileSize {
		s.refuseTooLarge(w)
		return
	}
	// These checks come before the rate limiter, which would count a refused
	// upload.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many uploads in progress, try again later", http.StatusServiceUnavailable)
		return
	}
	client := clientAddr(r, s.cfg.TrustedProxies)
	if !s.clientSlots.take(client) {
		refuseTooMany(w, time.Minute, "too many uploads in progress from your address, try again later")
		return
	}
	defer s.clientSlots.free(client)
	if _, wait := s.limiter.allow(client); wait > 0 {
		refuseTooMany(w, wait, "too many uploads from your address, try again later")
		return
	}

	size := r.ContentLength
	if size < 0 {
		size = s.cfg.MaxFileSize
	}
	size += store.MaxInfoSize
	ok, err := s.reserve(r.Context(), size)
	if err != nil {
		s.log.Error("can't determine the stored size", "error", err)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if !ok {
		s.log.Error("upload refused, because the storage is full", "limit", s.cfg.MaxTotalSize)
		http.Error(w, "storage is full", http.StatusInsufficientStorage)
		return
	}
	// The client gets its answer when this function returns, so don't wait here
	// for the listings of other uploads.
	defer func() { go s.release(size) }()

	id := uuid.NewV4().String()
	info, err := s.store.Put(r.Context(), id, filename, newUploadBody(w, r, s.cfg.MaxFileSize))
	switch {
	case err == nil:
		s.log.Info("upload finished", "uuid", id, "size", info.Size)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, s.cfg.PublicURL+"/"+id+"\n")
	case errors.Is(err, errTooLarge):
		s.log.Warn("upload refused", "uuid", id, "error", err)
		s.refuseTooLarge(w)
	case errors.Is(err, errCutOff), r.Context().Err() != nil:
		s.log.Warn("upload cut off", "uuid", id, "error", err)
		http.Error(w, "upload is incomplete, because the client stopped sending or took too long", http.StatusBadRequest)
	default:
		s.log.Error("upload failed", "uuid", id, "error", err)
		http.Error(w, "storage error", http.StatusInternalServerError)
	}
}

func refuseTooMany(w http.ResponseWriter, wait time.Duration, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	http.Error(w, message, http.StatusTooManyRequests)
}

func (s *Server) refuseTooLarge(w http.ResponseWriter) {
	http.Error(w, "file is larger than "+strconv.FormatInt(s.cfg.MaxFileSize, 10)+" bytes",
		http.StatusRequestEntityTooLarge)
}

// reserve sets size bytes aside if the total size limit allows it.
func (s *Server) reserve(ctx context.Context, size int64) (bool, error) {
	// Hold the lock during the listing. Otherwise an upload could finish after
	// the listing has missed it and then release its reservation, so neither
	// stored nor s.reserved would include its size.
	s.mu.Lock()
	defer s.mu.Unlock()
	// Start the timeout only now, so that it doesn't include the wait for the
	// listings of other uploads.
	ctx, cancel := context.WithTimeout(ctx, s.sizeTimeout)
	defer cancel()
	stored, err := s.store.Size(ctx)
	if err != nil {
		return false, err
	}
	if stored+s.reserved+size > s.cfg.MaxTotalSize {
		return false, nil
	}
	s.reserved += size
	return true, nil
}

// release gives back what reserve has set aside. It waits for a listing in
// progress, because that may have missed the upload.
func (s *Server) release(size int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= size
}

// cleanFilename returns the last element of path and whether it is usable as a
// filename. Windows clients may send backslashes.
func cleanFilename(path string) (string, bool) {
	name := path[strings.LastIndexAny(path, `/\`)+1:]
	switch {
	case name == "", name == ".", name == "..", len(name) > maxFilename:
		return "", false
	}
	return name, !strings.ContainsFunc(name, func(r rune) bool {
		// Bidi_Control characters can make a file appear to have another
		// extension.
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
	})
}

// These replace the errors from net/http, because its read errors contain the
// client address, and upload logs the error.
var (
	errTooLarge = errors.New("file is too large")
	errCutOff   = errors.New("client stopped sending or took too long")
)

// uploadBody reads a request body for as long as the client keeps sending, but
// not past its deadline.
type uploadBody struct {
	r        io.Reader
	conn     *http.ResponseController
	deadline time.Time
}

func newUploadBody(w http.ResponseWriter, r *http.Request, maxSize int64) *uploadBody {
	return &uploadBody{
		r:        http.MaxBytesReader(w, r.Body, maxSize),
		conn:     http.NewResponseController(w),
		deadline: time.Now().Add(uploadTimeout),
	}
}

func (b *uploadBody) Read(p []byte) (int, error) {
	deadline := time.Now().Add(stallTimeout)
	if deadline.After(b.deadline) {
		deadline = b.deadline
	}
	if err := b.conn.SetReadDeadline(deadline); err != nil {
		return 0, errCutOff
	}
	n, err := b.r.Read(p)
	if err == nil || err == io.EOF {
		return n, err
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return n, errTooLarge
	}
	return n, errCutOff
}
