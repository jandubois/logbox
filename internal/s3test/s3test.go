// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package s3test runs versitygw as the S3 server for tests.
package s3test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	// Bucket is the name of the bucket that Start creates.
	Bucket = "logbox-test"

	accessKey = "test"
	secretKey = "test-secret"
	region    = "us-east-1"
)

// Server is a running versitygw.
type Server struct {
	Endpoint string
	client   *s3.Client
}

// SetEnv points the SDK's default configuration at the test credentials and
// away from the user's own.
func SetEnv(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", region)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
}

// Start runs versitygw with an empty bucket until the test ends.
func Start(t *testing.T) *Server {
	t.Helper()
	SetEnv(t)
	// Tests run in internal/<package>.
	binary, err := filepath.Abs("../../bin/versitygw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(binary); err != nil {
		if binary, err = exec.LookPath("versitygw"); err != nil {
			t.Fatal("versitygw is neither in ./bin nor in PATH; run `make versitygw`")
		}
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()

	// The shell stops versitygw when the shell's stdin closes. That happens
	// even if the test process dies before it can run its cleanup.
	cmd := exec.Command("/bin/sh", "-c", `"$0" "$@" & read -r _; kill $!; wait`,
		binary, "--quiet", "--port", address, "posix", "--versioning-dir", t.TempDir(), t.TempDir())
	cmd.Env = []string{"ROOT_ACCESS_KEY=" + accessKey, "ROOT_SECRET_KEY=" + secretKey, "VGW_REGION=" + region}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("versitygw output:\n%s", output.String())
		}
	})

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("versitygw doesn't accept connections: %v", err)
		}
	}

	s := &Server{Endpoint: "http://" + address}
	s.client = s3.New(s3.Options{
		BaseEndpoint: &s.Endpoint,
		UsePathStyle: true,
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})
	if _, err := s.client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(Bucket)}); err != nil {
		t.Fatal(err)
	}
	return s
}

// Get returns the content of an object.
func (s *Server) Get(t *testing.T, key string) []byte {
	t.Helper()
	object, err := s.client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(Bucket), Key: &key})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Body.Close() }()
	content, err := io.ReadAll(object.Body)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// Put stores an object.
func (s *Server) Put(t *testing.T, key, content string) {
	t.Helper()
	_, err := s.client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(Bucket), Key: &key, Body: strings.NewReader(content)})
	if err != nil {
		t.Fatal(err)
	}
}

// StartMultipart starts a multipart upload and doesn't finish it.
func (s *Server) StartMultipart(t *testing.T, key string) {
	t.Helper()
	_, err := s.client.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: aws.String(Bucket), Key: &key})
	if err != nil {
		t.Fatal(err)
	}
}

// SetVersioning changes the bucket's versioning to Enabled or Suspended.
func (s *Server) SetVersioning(t *testing.T, status types.BucketVersioningStatus) {
	t.Helper()
	_, err := s.client.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(Bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Proxy returns the URL of a proxy in front of the server. It answers with status
// 403 if refuse returns true for the request, and edits the responses if edit
// isn't nil.
func (s *Server) Proxy(t *testing.T, refuse func(*http.Request) bool, edit func(*http.Response) error) string {
	t.Helper()
	target, err := url.Parse(s.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host // the request's signature covers the Host header
		},
		ModifyResponse: edit,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Delete removes an object.
func (s *Server) Delete(t *testing.T, key string) {
	t.Helper()
	_, err := s.client.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(Bucket), Key: &key})
	if err != nil {
		t.Fatal(err)
	}
}

// List returns the keys of all objects, and those of unfinished multipart
// uploads with the prefix "multipart:".
func (s *Server) List(t *testing.T) []string {
	t.Helper()
	objects, err := s.client.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(Bucket)})
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := s.client.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: aws.String(Bucket)})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, object := range objects.Contents {
		keys = append(keys, *object.Key)
	}
	for _, upload := range uploads.Uploads {
		keys = append(keys, "multipart:"+*upload.Key)
	}
	return keys
}
