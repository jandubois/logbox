// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// deletedPrefix is outside prefix, so that listing the uploads doesn't include
// the deletion records.
const deletedPrefix = "deleted/"

// maxInfoReads is how many info.json files List reads at the same time.
const maxInfoReads = 16

// Upload is a stored upload in a listing.
type Upload struct {
	ID         string
	UploadedAt time.Time
	// Interrupted means that a deletion has removed the data but not finished.
	Interrupted bool
}

// Incomplete is what remains of an upload after a crash or a failed cleanup, or
// part of an upload that is still running.
type Incomplete struct {
	ID       string
	StoredAt time.Time

	multipartID string // empty for data without info.json
}

// Deletion is the record that remains of a deleted upload.
type Deletion struct {
	DeletedAt time.Time `json:"deleted_at"`
	// Reason completes the sentence "This upload was deleted on ..., because ...".
	Reason string `json:"reason"`
}

// List returns all uploads with an info.json, and all data without one.
func (s *Store) List(ctx context.Context) ([]Upload, []Incomplete, error) {
	stored := map[string]time.Time{} // by id
	var ids []string                 // of the uploads with an info.json
	err := s.eachObject(ctx, func(object types.Object) {
		id, file, _ := strings.Cut(strings.TrimPrefix(aws.ToString(object.Key), prefix), "/")
		switch file {
		case "data":
			stored[id] = aws.ToTime(object.LastModified)
		case "info.json":
			ids = append(ids, id)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	times, err := s.readUploadTimes(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var uploads []Upload
	for _, id := range ids {
		_, hasData := stored[id]
		delete(stored, id)
		uploadedAt, ok := times[id]
		if !ok {
			continue // info.json has disappeared since the listing
		}
		upload := Upload{ID: id, UploadedAt: uploadedAt}
		if hasData {
			uploads = append(uploads, upload)
			continue
		}
		// An upload that finished during the listing also looks like this, so ask
		// again.
		_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: aws.String(dataKey(id))})
		if _, ok := errors.AsType[*types.NotFound](err); ok {
			upload.Interrupted = true
		} else if err != nil {
			return nil, nil, fmt.Errorf("look for %s: %w", dataKey(id), err)
		}
		uploads = append(uploads, upload)
	}
	var incomplete []Incomplete
	for id, storedAt := range stored {
		incomplete = append(incomplete, Incomplete{ID: id, StoredAt: storedAt})
	}
	return uploads, incomplete, nil
}

// readUploadTimes returns the upload times of the given uploads. It leaves out
// those without an info.json. S3's own time isn't usable, because copying the
// bucket changes it.
//
// It keeps the times in memory, even after an error, so that the next call reads
// only what is missing.
func (s *Store) readUploadTimes(ctx context.Context, ids []string) (map[string]time.Time, error) {
	s.mu.Lock()
	known := s.uploadTimes
	s.uploadTimes = make(map[string]time.Time, len(ids)) // forgets deleted uploads
	var missing []string
	for _, id := range ids {
		if uploadedAt, ok := known[id]; ok {
			s.uploadTimes[id] = uploadedAt
		} else {
			missing = append(missing, id)
		}
	}
	s.mu.Unlock()

	slots := make(chan struct{}, maxInfoReads)
	failures := make(chan error, len(missing))
	var wg sync.WaitGroup
	for _, id := range missing {
		slots <- struct{}{}
		if len(failures) > 0 {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			info, err := s.info(ctx, id)
			if errors.Is(err, ErrNotFound) {
				return
			}
			if err != nil {
				failures <- err
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.uploadTimes[id] = info.UploadedAt
		})
	}
	wg.Wait()
	close(failures)
	if err := <-failures; err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.uploadTimes), nil
}

// ListMultipart returns the unfinished multipart uploads.
func (s *Store) ListMultipart(ctx context.Context) ([]Incomplete, error) {
	var incomplete []Incomplete
	pages := s3.NewListMultipartUploadsPaginator(s.client, &s3.ListMultipartUploadsInput{
		Bucket: &s.bucket,
		Prefix: aws.String(prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list multipart uploads: %w", err)
		}
		for _, upload := range page.Uploads {
			id, _, _ := strings.Cut(strings.TrimPrefix(aws.ToString(upload.Key), prefix), "/")
			incomplete = append(incomplete, Incomplete{id, aws.ToTime(upload.Initiated), aws.ToString(upload.UploadId)})
		}
	}
	return incomplete, nil
}

// Delete removes an upload and leaves a record. After an error it can be called
// again. info.json has to go last, because List finds the upload by it.
func (s *Store) Delete(ctx context.Context, id string, deletion Deletion) error {
	if err := s.deleteObject(ctx, dataKey(id)); err != nil {
		return err
	}
	// An interrupted deletion may have left a record. Its date and reason are the
	// right ones.
	_, err := s.Deletion(ctx, id)
	if errors.Is(err, ErrNotFound) {
		err = s.putDeletion(ctx, id, deletion)
	}
	if err != nil {
		return err
	}
	return s.deleteObject(ctx, infoKey(id))
}

func (s *Store) putDeletion(ctx context.Context, id string, deletion Deletion) error {
	content, err := json.Marshal(deletion)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         aws.String(deletedKey(id)),
		Body:        bytes.NewReader(content),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", deletedKey(id), err)
	}
	return nil
}

// Deletion returns the record of a deleted upload, or ErrNotFound.
func (s *Store) Deletion(ctx context.Context, id string) (Deletion, error) {
	object, err := s.open(ctx, deletedKey(id))
	if err != nil {
		return Deletion{}, err
	}
	defer func() { _ = object.Close() }()
	var deletion Deletion
	if err := json.NewDecoder(object).Decode(&deletion); err != nil {
		return Deletion{}, fmt.Errorf("read %s: %w", deletedKey(id), err)
	}
	return deletion, nil
}

// DeleteIncomplete removes what List or ListMultipart has found.
func (s *Store) DeleteIncomplete(ctx context.Context, incomplete Incomplete) error {
	key := dataKey(incomplete.ID)
	if incomplete.multipartID == "" {
		return s.deleteObject(ctx, key)
	}
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   &s.bucket,
		Key:      &key,
		UploadId: &incomplete.multipartID,
	})
	if err != nil {
		return fmt.Errorf("abort multipart upload of %s: %w", key, err)
	}
	return nil
}

// deleteObject succeeds if the object doesn't exist.
func (s *Store) deleteObject(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("delete %s: %w", key, err)
	}
	return nil
}

// KeepsOldVersions returns whether the bucket can have old versions of deleted
// files. That is also the case after someone has suspended its versioning.
func (s *Store) KeepsOldVersions(ctx context.Context) (bool, error) {
	versioning, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: &s.bucket})
	if err != nil {
		return false, err
	}
	return versioning.Status != "", nil
}

func deletedKey(id string) string { return deletedPrefix + id + ".json" }
