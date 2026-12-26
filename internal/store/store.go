// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package store keeps uploads in an S3 bucket.
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// MaxInfoSize is an upper bound for the size of info.json, given a filename
// of at most 255 bytes. JSON can escape each of them to six bytes.
const MaxInfoSize = 2048

// PutTimeout is how long one Put may take to store an upload, including the time
// spent waiting for the body. Cleaning up after a failure takes extra time.
const PutTimeout = 70 * time.Minute

const (
	prefix         = "uploads/"
	partSize       = 5 << 20 // the minimum in S3
	cleanupTimeout = 30 * time.Second
)

// ErrNotFound means that there is no complete upload with the given id, or no
// deletion record when the caller asked for that.
var ErrNotFound = errors.New("upload not found")

// Config says where the bucket is. Region and credentials come from the SDK's
// default chain.
type Config struct {
	Bucket string
	// Endpoint is the URL of an S3-compatible server; empty means AWS.
	Endpoint string
	// PathStyle puts the bucket name in the URL path instead of the host name.
	PathStyle bool
}

// Info is the content of info.json.
type Info struct {
	Filename   string    `json:"filename"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	UploadedAt time.Time `json:"uploaded_at"`
}

// Store keeps uploads in one bucket.
type Store struct {
	bucket   string
	client   *s3.Client
	uploader *transfermanager.Client

	putTimeout     time.Duration
	cleanupTimeout time.Duration

	mu          sync.Mutex
	uploadTimes map[string]time.Time // by id, from info.json
}

// New returns a Store without contacting S3.
func New(ctx context.Context, cfg Config) (*Store, error) {
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.PathStyle
		// The SDK doesn't validate the checksum of a file that was stored in
		// parts, and would log that for each download.
		o.DisableLogOutputChecksumValidationSkipped = true
	})
	uploader := transfermanager.New(client, func(o *transfermanager.Options) {
		o.PartSizeBytes = partSize
		o.MultipartUploadThreshold = partSize
		// Sending one part at a time keeps only about three parts per upload
		// in memory.
		o.Concurrency = 1
		o.FailTimeout = cleanupTimeout
	})
	return &Store{
		bucket:         cfg.Bucket,
		client:         client,
		uploader:       uploader,
		putTimeout:     PutTimeout,
		cleanupTimeout: cleanupTimeout,
		uploadTimes:    map[string]time.Time{},
	}, nil
}

// Put stores body and its Info as the upload with the given id. If Put fails, it
// removes everything that it stored, or its error says why it couldn't.
func (s *Store) Put(ctx context.Context, id, filename string, body io.Reader) (Info, error) {
	info, err := s.put(ctx, id, filename, body)
	if err == nil {
		return info, nil
	}
	// A write that reported an error may still have stored its object.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cleanupTimeout)
	defer cancel()
	for _, key := range []string{infoKey(id), dataKey(id)} {
		_, delErr := s.client.DeleteObject(cleanupCtx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
		if delErr != nil {
			err = errors.Join(err, fmt.Errorf("clean up %s: %w", key, delErr))
		}
	}
	return Info{}, err
}

func (s *Store) put(ctx context.Context, id, filename string, body io.Reader) (Info, error) {
	// If we cancelled the request that starts a multipart upload, S3 might
	// start it anyway, and we couldn't abort it without knowing its ID. So the
	// S3 requests ignore the cancellation of ctx, and hashingReader stops the
	// upload by returning an error instead. The timeout is for an S3 server
	// that stops answering.
	s3ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.putTimeout)
	defer cancel()
	r := &hashingReader{ctx: ctx, r: body, hash: sha256.New()}
	_, err := s.uploader.UploadObject(s3ctx, &transfermanager.UploadObjectInput{
		Bucket: &s.bucket,
		Key:    aws.String(dataKey(id)),
		Body:   r,
	})
	if err != nil {
		return Info{}, fmt.Errorf("store data: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}

	info := Info{
		Filename:   filename,
		Size:       r.size,
		SHA256:     hex.EncodeToString(r.hash.Sum(nil)),
		UploadedAt: time.Now().UTC(),
	}
	content, err := json.Marshal(info)
	if err != nil {
		return Info{}, err
	}
	// info.json marks the upload as complete, so it has to come last.
	_, err = s.client.PutObject(s3ctx, &s3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         aws.String(infoKey(id)),
		Body:        bytes.NewReader(content),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return Info{}, fmt.Errorf("store info.json: %w", err)
	}
	return info, nil
}

// Get opens an upload. The caller must close the returned data. Cancelling ctx
// also stops the reading of the data.
func (s *Store) Get(ctx context.Context, id string) (Info, io.ReadCloser, error) {
	info, err := s.info(ctx, id)
	if err != nil {
		return Info{}, nil, err
	}
	data, err := s.open(ctx, dataKey(id))
	if err != nil {
		return Info{}, nil, err
	}
	return info, data, nil
}

func (s *Store) info(ctx context.Context, id string) (Info, error) {
	object, err := s.open(ctx, infoKey(id))
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = object.Close() }()
	var info Info
	if err := json.NewDecoder(object).Decode(&info); err != nil {
		return Info{}, fmt.Errorf("read %s: %w", infoKey(id), err)
	}
	return info, nil
}

func (s *Store) open(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", key, err)
	}
	return object.Body, nil
}

// Size returns the total size of all stored uploads in bytes. It doesn't count
// unfinished multipart uploads.
func (s *Store) Size(ctx context.Context) (int64, error) {
	var total int64
	err := s.eachObject(ctx, func(object types.Object) { total += aws.ToInt64(object.Size) })
	return total, err
}

// eachObject calls visit for each object that belongs to an upload.
func (s *Store) eachObject(ctx context.Context, visit func(types.Object)) error {
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: &s.bucket,
		Prefix: aws.String(prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list uploads: %w", err)
		}
		for _, object := range page.Contents {
			visit(object)
		}
	}
	return nil
}

func dataKey(id string) string { return prefix + id + "/data" }
func infoKey(id string) string { return prefix + id + "/info.json" }

// hashingReader hashes and counts what passes through it, and fails once ctx
// is cancelled.
type hashingReader struct {
	ctx  context.Context
	r    io.Reader
	hash hash.Hash
	size int64
}

func (h *hashingReader) Read(p []byte) (int, error) {
	if err := h.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := h.r.Read(p)
	h.hash.Write(p[:n])
	h.size += int64(n)
	return n, err
}
