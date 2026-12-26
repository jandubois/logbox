// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	s.transfers.Add(1)
	defer s.transfers.Done()

	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("uuid")
	if !validUUID(id) {
		http.Error(w, "unknown upload, check that the link is complete", http.StatusNotFound)
		return
	}
	login, attempt, ok := s.authenticate(w, r, id)
	if !ok {
		return
	}
	log := s.log.With("uuid", id, "login", login)

	// This comes before the lookup, so that non-members can't learn which
	// uploads exist.
	member, err := s.members.contains(r.Context(), login)
	// The token of a non-member counts as a failed login, because every use of it
	// causes a request to GitHub.
	if attempt != nil && (member || err != nil) {
		s.failedLogins.giveBack(attempt)
	}
	if err != nil {
		logFailure(log, r, err)
		http.Error(w, "can't check your team membership with GitHub, try again later", http.StatusBadGateway)
		return
	}
	if !member {
		log.Warn("download refused", "reason", "not a team member")
		if attempt == nil {
			// Let the user log in again, perhaps with another GitHub account.
			s.deleteCookie(w, s.sessionCookie())
		}
		http.Error(w, "only members of the configured GitHub team can download uploads. If you just joined it, try again in a minute.", http.StatusForbidden)
		return
	}

	body, ctx := newDownloadWriter(w, r)
	defer body.stop()
	info, data, err := s.store.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		var deletion store.Deletion
		if deletion, err = s.store.Deletion(ctx, id); err == nil {
			log.Warn("download refused", "reason", "deleted upload")
			http.Error(w, "This upload was deleted on "+deletion.DeletedAt.UTC().Format("January 2, 2006")+", because "+deletion.Reason+".", http.StatusGone)
			return
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		log.Warn("download refused", "reason", "unknown upload")
		http.Error(w, "unknown upload, check that the link is complete", http.StatusNotFound)
		return
	}
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		logFailure(log, r, err)
		http.Error(w, "storage error, try again later", http.StatusInternalServerError)
		return
	}
	defer func() { _ = data.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	// Send only filename*, because browsers decode the plain filename parameter
	// in different ways.
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+
		strings.ReplaceAll(url.QueryEscape(info.Filename), "+", "%20"))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if digest, err := hex.DecodeString(info.SHA256); err == nil {
		w.Header().Set("Repr-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(digest)+":")
	}
	if r.Method == http.MethodHead {
		return
	}
	sent, err := io.Copy(body, data)
	if err == nil && sent != info.Size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		log.Info("download finished", "size", sent)
		return
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	logFailure(log, r, err)
	// Close the connection, so that the client can see that data is missing.
	panic(http.ErrAbortHandler)
}

func logFailure(log *slog.Logger, r *http.Request, err error) {
	if errors.Is(err, errClientGone) || r.Context().Err() != nil {
		log.Warn("download cut off", "error", errClientGone)
		return
	}
	log.Error("download failed", "error", err)
}

var (
	// errClientGone replaces the errors from net/http, because they contain the
	// client address.
	errClientGone     = errors.New("connection to the client was closed or stalled")
	errStorageStalled = errors.New("S3 stopped sending")
)

// downloadWriter sends a response body for as long as both the client and S3
// make progress.
type downloadWriter struct {
	w       io.Writer
	conn    *http.ResponseController
	storage *time.Timer // cancels the S3 requests; stopped during a Write
	stop    func()
}

// newDownloadWriter also returns the context for the S3 requests.
func newDownloadWriter(w http.ResponseWriter, r *http.Request) (*downloadWriter, context.Context) {
	ctx, cancel := context.WithCancelCause(r.Context())
	storage := time.AfterFunc(stallTimeout, func() { cancel(errStorageStalled) })
	stop := func() {
		storage.Stop()
		cancel(nil)
	}
	return &downloadWriter{w, http.NewResponseController(w), storage, stop}, ctx
}

func (d *downloadWriter) Write(p []byte) (int, error) {
	d.storage.Stop()
	defer d.storage.Reset(stallTimeout)
	if err := d.conn.SetWriteDeadline(time.Now().Add(stallTimeout)); err != nil {
		return 0, errClientGone
	}
	n, err := d.w.Write(p)
	if err != nil {
		return n, errClientGone
	}
	return n, nil
}
