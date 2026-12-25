// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// maxFilename is in bytes. Together with the UUID, a name stays below the usual
// limit of 255.
const maxFilename = 200

var errStalled = errors.New("the server stopped responding")

// Get downloads the upload behind a link, saves it at the path in output, and
// prints that path. If output is empty, the file goes in the current directory,
// under a name that starts with the UUID. If output is "-", Get writes the
// content to stdout instead, and doesn't save or print anything else.
func (c *Client) Get(ctx context.Context, link, output string) error {
	server, id, err := parseLink(link)
	if err != nil {
		return err
	}
	creds, err := c.credentials(ctx, server)
	if err != nil {
		return err
	}
	resp, err := c.open(ctx, server, id, creds.AccessToken)
	if refusal, ok := errors.AsType[*statusError](err); ok && refusal.status == http.StatusUnauthorized {
		return needLogin(server, "the server no longer accepts your login")
	} else if err != nil && !ok {
		return fmt.Errorf("can't download from %s (%w); try again later", server, err)
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	digest, ok := parseDigest(resp.Header.Get("Repr-Digest"))
	if !ok {
		return errors.New("the server didn't send a SHA-256 checksum, so logbox can't check the file and did not save it; ask the server's operator for help")
	}
	if output == "-" {
		if err := copyVerified(c.stdout, resp.Body, digest); err != nil {
			return fmt.Errorf("the data on stdout is incomplete or damaged (%w), so don't use it; try again", err)
		}
		return nil
	}
	if output == "" {
		output = localName(id, resp.Header.Get("Content-Disposition"))
	}
	if err := save(output, resp.Body, digest); err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.stdout, output)
	return err
}

// open requests an upload. It returns a statusError unless the status is 200.
func (c *Client) open(ctx context.Context, server, id, token string) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/"+id, nil)
	if err != nil {
		cancel(nil)
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	stall := time.AfterFunc(stallTimeout, func() { cancel(errStalled) })
	resp, err := c.http.Do(req)
	stall.Stop()
	if err != nil {
		if context.Cause(ctx) == errStalled {
			err = errStalled
		}
		cancel(nil)
		return nil, err
	}
	resp.Body = &downloadBody{resp.Body, ctx, cancel, stall}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, newStatusError(resp)
	}
	return resp, nil
}

// downloadBody is a response body that fails if the server stops sending.
type downloadBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  *time.Timer // runs only during a Read
}

func (b *downloadBody) Read(p []byte) (int, error) {
	b.stall.Reset(stallTimeout)
	n, err := b.ReadCloser.Read(p)
	b.stall.Stop()
	if err != nil && err != io.EOF && context.Cause(b.ctx) == errStalled {
		err = errStalled
	}
	return n, err
}

func (b *downloadBody) Close() error {
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// statusError is a response from the server that doesn't have the upload.
type statusError struct {
	status  int
	message string
}

func newStatusError(resp *http.Response) *statusError {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &statusError{resp.StatusCode, "the server sent a redirect, and logbox doesn't follow it, because that could send your token to another server; ask the server's operator for help"}
	}
	// The message is only a hint, so an incomplete one is fine.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxMessage))
	message := printable(strings.TrimSpace(string(body)), ' ')
	if message == "" {
		message = "the server didn't give a reason; try again later"
	}
	return &statusError{resp.StatusCode, message}
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s (status %d)", e.message, e.status)
}

// parseDigest returns the SHA-256 from a Repr-Digest header (RFC 9530), which
// can have several digests.
func parseDigest(header string) ([]byte, bool) {
	for member := range strings.SplitSeq(header, ",") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(member), "sha-256=:"); ok {
			digest, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(value, ":"))
			return digest, err == nil && len(digest) == sha256.Size
		}
	}
	return nil, false
}

// localName returns the filename for an upload. The original name comes from an
// anonymous stranger. The UUID in front keeps the file from getting a name with
// a special meaning, such as .envrc or Makefile.
func localName(id, disposition string) string {
	_, params, _ := mime.ParseMediaType(disposition)
	name := params["filename"]
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"|?*`, r) { // not allowed on Windows
			return '_'
		}
		return r
	}, printable(name, '_'))
	// Keep the end of a long name, because it has the file type.
	for len(name) > maxFilename {
		_, size := utf8.DecodeRuneInString(name)
		name = name[size:]
	}
	name = strings.TrimRight(name, ". ") // Windows drops these
	if name == "" {
		return id
	}
	return id + "-" + name
}

// save writes body to a new file at path. If the content is incomplete or doesn't
// match the digest, it doesn't create that file.
func save(path string, body io.Reader, digest []byte) error {
	exists := fmt.Errorf("%s already exists, and logbox doesn't overwrite files; move it away, or choose another path with --output", path)
	if _, err := os.Lstat(path); err == nil {
		return exists
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".logbox-*.tmp")
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err // without the temporary name
	}
	if err != nil {
		return fmt.Errorf("can't create %s (%w); choose another path with --output", path, err)
	}
	defer func() { _ = os.Remove(temp.Name()) }() // fails after the rename
	defer func() { _ = temp.Close() }()
	if err := copyVerified(temp, body, digest); err != nil {
		return fmt.Errorf("the download failed (%w), so logbox did not save the file; try again", err)
	}
	if err := temp.Close(); err != nil {
		return err
	}

	// A rename replaces an existing file. So first create an empty file, which
	// fails if the name is taken, and then replace that.
	placeholder, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return exists
	}
	if err != nil {
		return err
	}
	_ = placeholder.Close()
	if err := os.Rename(temp.Name(), path); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// copyVerified fails if the content is incomplete or doesn't match the digest.
// It doesn't have to compare the size, because reading the body fails if it is
// shorter than its Content-Length.
func copyVerified(w io.Writer, body io.Reader, digest []byte) error {
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, hash), body); err != nil {
		return err
	}
	if !bytes.Equal(hash.Sum(nil), digest) {
		return errors.New("the SHA-256 checksum doesn't match")
	}
	return nil
}
