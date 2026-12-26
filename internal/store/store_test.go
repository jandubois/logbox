// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
)

func newStore(t *testing.T, s3 *s3test.Server) *Store {
	t.Helper()
	st, err := New(t.Context(), Config{Bucket: s3test.Bucket, Endpoint: s3.Endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestPut(t *testing.T) {
	s3 := s3test.Start(t)
	st := newStore(t, s3)
	var wantTotal int64
	for name, size := range map[string]int{
		"empty":       0,
		"single part": 1000,
		"three parts": 2*partSize + 1000,
	} {
		t.Run(name, func(t *testing.T) {
			id := strings.ReplaceAll(name, " ", "-")
			data := bytes.Repeat([]byte("0123456789abcdef!"), size/17+1)[:size]
			// The worst case for the length of info.json.
			filename := strings.Repeat("<", 255)
			info, err := st.Put(t.Context(), id, filename, bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(s3.Get(t, "uploads/"+id+"/data"), data) {
				t.Error("stored data differs from the upload")
			}
			gotInfo, reader, err := st.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()
			if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, data) || gotInfo != info {
				t.Errorf("Get() returned %+v and %d bytes, %v", gotInfo, len(got), err)
			}
			infoJSON := s3.Get(t, "uploads/"+id+"/info.json")
			if len(infoJSON) > MaxInfoSize {
				t.Errorf("info.json has %d bytes, more than MaxInfoSize", len(infoJSON))
			}
			var stored Info
			if err := json.Unmarshal(infoJSON, &stored); err != nil {
				t.Fatal(err)
			}
			if stored != info {
				t.Errorf("info.json has %+v, Put returned %+v", stored, info)
			}
			if age := time.Since(stored.UploadedAt); age < 0 || age > time.Minute {
				t.Errorf("wrong upload time %v", stored.UploadedAt)
			}
			sum := sha256.Sum256(data)
			want := Info{filename, int64(size), hex.EncodeToString(sum[:]), stored.UploadedAt}
			if stored != want {
				t.Errorf("got %+v, want %+v", stored, want)
			}

			wantTotal += int64(size + len(infoJSON))
			if total, err := st.Size(t.Context()); err != nil || total != wantTotal {
				t.Errorf("Size() = %d, %v, want %d", total, err, wantTotal)
			}
		})
	}
	if keys := s3.List(t); len(keys) != 6 {
		t.Errorf("want only data and info.json for each upload, got %q", keys)
	}
}

func TestGetIncomplete(t *testing.T) {
	s3 := s3test.Start(t)
	st := newStore(t, s3)
	for _, missing := range []string{"data", "info.json"} {
		if _, err := st.Put(t.Context(), missing, "name", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		s3.Delete(t, "uploads/"+missing+"/"+missing)
		if _, _, err := st.Get(t.Context(), missing); err != ErrNotFound {
			t.Errorf("without %s: got error %v, want ErrNotFound", missing, err)
		}
	}
}

func TestListReadsUploadTimes(t *testing.T) {
	s3 := s3test.Start(t)
	var broken, vanishing string
	var mu sync.Mutex
	var reads []string
	st := newStore(t, &s3test.Server{Endpoint: s3.Proxy(t, func(r *http.Request) bool {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"+s3test.Bucket+"/uploads/"), "/info.json")
		if !ok || r.Method != http.MethodGet {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		reads = append(reads, id)
		if id == vanishing {
			s3.Delete(t, "uploads/"+id+"/info.json")
		}
		return id == broken
	}, nil)})
	// put stores an upload from the first day of a month in 2020.
	put := func(id string, month time.Month) {
		s3.Put(t, "uploads/"+id+"/data", "x")
		info, err := json.Marshal(Info{UploadedAt: time.Date(2020, month, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		s3.Put(t, "uploads/"+id+"/info.json", string(info))
	}
	// check calls List and compares the IDs and months of the uploads. It also
	// compares for which uploads List has read info.json.
	check := func(wantUploads, wantReads string) {
		t.Helper()
		reads = nil
		uploads, incomplete, err := st.List(t.Context())
		if err != nil || len(incomplete) > 0 {
			t.Errorf("got incomplete uploads %v, error %v", incomplete, err)
		}
		var got []string
		for _, upload := range uploads {
			got = append(got, upload.ID+" "+upload.UploadedAt.Format("Jan"))
		}
		if got := strings.Join(got, ", "); got != wantUploads {
			t.Errorf("got uploads %q, want %q", got, wantUploads)
		}
		slices.Sort(reads)
		if got := strings.Join(reads, " "); got != wantReads {
			t.Errorf("read the times of %q, want %q", got, wantReads)
		}
	}

	put("a", time.January)
	put("b", time.February)
	put("c", time.March)
	broken = "c"
	if _, _, err := st.List(t.Context()); err == nil || !strings.Contains(err.Error(), "uploads/c/info.json") {
		t.Errorf("got error %v, want one about c", err)
	}
	broken = ""
	check("a Jan, b Feb, c Mar", "c")
	check("a Jan, b Feb, c Mar", "")

	put("d", time.April)
	vanishing = "d"
	check("a Jan, b Feb, c Mar", "d")

	s3.Delete(t, "uploads/a/data")
	s3.Delete(t, "uploads/a/info.json")
	s3.Delete(t, "uploads/d/data")
	check("b Feb, c Mar", "")
	put("a", time.May)
	check("a May, b Feb, c Mar", "a")
}

func TestPutTimeout(t *testing.T) {
	s3test.SetEnv(t)
	// The kernel completes connections to this listener, but the test never
	// accepts or answers them.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	st := newStore(t, &s3test.Server{Endpoint: "http://" + listener.Addr().String()})
	st.putTimeout = 50 * time.Millisecond
	st.cleanupTimeout = 50 * time.Millisecond
	_, err = st.Put(t.Context(), "id", "name", strings.NewReader("x"))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "store data") {
		t.Errorf("got error %v, want a timeout while storing data", err)
	}
}

// readerFunc is a reader without data that calls the function instead. Behind the
// data in an io.MultiReader, it runs the function once Put has read the data.
type readerFunc func() error

func (f readerFunc) Read([]byte) (int, error) { return 0, f() }

func TestPutFailureLeavesNothing(t *testing.T) {
	s3 := s3test.Start(t)
	st := newStore(t, s3)
	errBroken := errors.New("broken")
	for name, test := range map[string]struct {
		cancel  bool
		readErr error
		want    error
	}{
		"reader fails":            {false, errBroken, errBroken},
		"cancelled while reading": {true, nil, context.Canceled},
		"cancelled after reading": {true, io.EOF, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end := readerFunc(func() error {
				if keys := s3.List(t); !slices.Equal(keys, []string{"multipart:uploads/id/data"}) {
					t.Errorf("want a multipart upload in progress, got %q", keys)
				}
				if test.cancel {
					cancel()
				}
				return test.readErr
			})
			data := bytes.NewReader(make([]byte, 2*partSize+1000))
			if _, err := st.Put(ctx, "id", "name", io.MultiReader(data, end)); !errors.Is(err, test.want) {
				t.Errorf("got error %v, want %v", err, test.want)
			}
			if keys := s3.List(t); len(keys) > 0 {
				t.Errorf("left behind: %q", keys)
			}
		})
	}
}
