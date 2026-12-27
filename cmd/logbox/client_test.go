// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/zalando/go-keyring"
)

// serverEnv makes the test binary act as logbox, with a login for the given
// server in a keychain that exists only in memory.
const serverEnv = "LOGBOX_TEST_SERVER"

// githubEnv is the URL of the stand-in for GitHub. If it is set, the process ends
// when its stdin closes, so that it can't outlive a test that crashes.
const githubEnv = "LOGBOX_TEST_GITHUB"

func TestMain(m *testing.M) {
	keyring.MockInit() // never use the real keychain
	server, ok := os.LookupEnv(serverEnv)
	if !ok {
		os.Exit(m.Run())
	}
	if err := keyring.Set("logbox", server, `{"access_token":"ghu_test"}`); err != nil {
		panic(err)
	}
	if githubURL = os.Getenv(githubEnv); githubURL != "" {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(1)
		}()
	}
	main()
}

// logbox returns a command that runs logbox in an empty directory.
func logbox(t *testing.T, server string, args ...string) (cmd *exec.Cmd, stdout, stderr *bytes.Buffer) {
	t.Helper()
	cmd = exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Dir = t.TempDir()
	// By default, the race detector delays each exit by a second.
	cmd.Env = append(os.Environ(), serverEnv+"="+server, "GORACE=atexit_sleep_ms=0")
	stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd, stdout, stderr
}

const testID = "00000000-0000-4000-8000-000000000000"

func TestCommandLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+testID || r.Header.Get("Authorization") != "Bearer ghu_test" {
			t.Errorf("got a request for %s with Authorization %q, want /%s with the test token", r.URL.Path, r.Header.Get("Authorization"), testID)
		}
		digest := sha256.Sum256([]byte("hello"))
		w.Header().Set("Repr-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(digest[:])+":")
		_, _ = io.WriteString(w, "hello")
	}))
	defer srv.Close()
	for args, want := range map[string]struct {
		status int
		stdout string // how it starts
		stderr string // part of it
	}{
		"--help":                            {0, "Use logbox to ", ""},
		"-h":                                {0, "Use logbox to ", ""},
		"get --help":                        {0, "Use logbox get ", ""},
		"get link -h":                       {0, "Use logbox get ", ""},
		"login --help":                      {0, "Use logbox login ", ""},
		"serve -h":                          {0, "Use logbox serve ", ""},
		"":                                  {2, "", "missing command"},
		"put":                               {2, "", `unknown command "put"`},
		"get":                               {2, "", "needs one argument"},
		"get a b":                           {2, "", "needs one argument"},
		"login":                             {2, "", "needs one argument"},
		"serve extra":                       {2, "", "unexpected argument \"extra\"; see logbox serve --help"},
		"get --wrong x":                     {2, "", "-wrong; see logbox get --help"},
		"get --\x1b[2J x":                   {2, "", "-?[2J; see logbox get --help"},
		"login http://logs.example.com":     {1, "", "must start with https://"},
		"get https://example.com/" + testID: {1, "", "not logged in to https://example.com,"},
		"get " + srv.URL + "/" + testID:     {0, testID + "\n", ""},
		"get " + srv.URL + "/" + testID + " --output -":                                                    {0, "hello", ""},
		"get --server " + srv.URL + "/ --output file " + testID:                                            {0, "file\n", ""},
		"get " + srv.URL + "/" + testID + " --output missing/file":                                         {1, "", "can't create missing/file (no such file or directory)"},
		"serve -bucket b -public-url http://x -github-team a/b -github-repos a/b":                          {1, "", "-team-name is required"},
		"serve -bucket b -public-url http://x -github-team a/b -github-repos a/b -prune-label=":            {1, "", "-prune-label and -keep-label must not be empty"},
		"serve -bucket b -public-url http://x -github-team a/b -github-repos a/b -keep-label=":             {1, "", "-prune-label and -keep-label must not be empty"},
		"serve -bucket b -public-url http://x -github-team a/b -github-repos a/b -keep-label Logbox/Prune": {1, "", "-prune-label and -keep-label must be different"},
	} {
		t.Run(args, func(t *testing.T) {
			cmd, stdout, stderr := logbox(t, srv.URL, strings.Fields(args)...)
			if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want.status {
				t.Errorf("got %v, want status %d", err, want.status)
			}
			if !strings.HasPrefix(stdout.String(), want.stdout) || (want.stdout == "") != (stdout.Len() == 0) {
				t.Errorf("got stdout %q, want %q", stdout, want.stdout)
			}
			if !strings.Contains(stderr.String(), want.stderr) || (want.stderr == "") != (stderr.Len() == 0) {
				t.Errorf("got stderr %q, want %q", stderr, want.stderr)
			}
		})
	}
}

func TestInterruptedDownload(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			started := make(chan *exec.Cmd, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cmd := <-started
				w.Header().Set("Repr-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))+":")
				// Keep sending until the client has created its file.
				for files := 0; files == 0 && r.Context().Err() == nil; files = countFiles(t, cmd.Dir) {
					_, _ = io.WriteString(w, "data")
					_ = http.NewResponseController(w).Flush()
				}
				if err := cmd.Process.Signal(sig); err != nil {
					t.Error(err)
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			cmd, stdout, stderr := logbox(t, srv.URL, "get", srv.URL+"/"+testID)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			started <- cmd
			err := cmd.Wait()
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.Sys().(syscall.WaitStatus).Signal() != sig {
				t.Errorf("got %v, want the process to end with signal %v", err, sig)
			}
			if stdout.Len() > 0 || stderr.Len() > 0 {
				t.Errorf("got stdout %q and stderr %q, want both empty", stdout, stderr)
			}
			if got := countFiles(t, cmd.Dir); got != 0 {
				t.Errorf("left %d files behind", got)
			}
		})
	}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Error(err)
	}
	return len(entries)
}
