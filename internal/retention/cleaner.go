// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package retention

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const (
	// clockMargin allows for a difference between GitHub's clock and logbox's.
	clockMargin = time.Hour
	// incompleteLimit is much longer than store.PutTimeout, so nothing that is
	// older can belong to a running upload.
	incompleteLimit = 24 * time.Hour
	// listTimeout is for an S3 server that stops answering.
	listTimeout = time.Minute
	// deleteTimeout limits one deletion. Shutdown waits for it, and Kubernetes
	// by default kills a Pod 30 seconds after asking it to stop.
	deleteTimeout = 20 * time.Second
)

// Config holds the cleaner's settings.
type Config struct {
	Rules
	// Repos are the watched repos, as owner/repo.
	Repos    []string
	Interval time.Duration
	// DryRun logs deletions without doing them.
	DryRun bool
}

// Cleaner deletes uploads from the store.
type Cleaner struct {
	cfg    Config
	store  *store.Store
	github *github.Client
	log    *slog.Logger
	now    func() time.Time

	// due has the uploads that were due for deletion in the previous pass, with
	// the reason for each. It leaves out interrupted deletions, and it is empty
	// after a failed pass.
	due map[string]string
}

// New returns a Cleaner for the uploads in st.
func New(cfg Config, st *store.Store, gh *github.Client, log *slog.Logger) *Cleaner {
	return &Cleaner{cfg: cfg, store: st, github: gh, log: log, now: time.Now}
}

// Run cleans up immediately and then again at each interval, until ctx is
// cancelled. It finishes a deletion in progress before it returns.
func (c *Cleaner) Run(ctx context.Context) {
	loop(ctx, c.cfg.Interval, c.pass)
}

func loop(ctx context.Context, interval time.Duration, pass func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		pass(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// summary counts what a pass did, or would do in a dry run.
type summary struct {
	uploads    int // before the pass
	deleted    int
	incomplete int // incomplete uploads removed
	waiting    int // deletions waiting for the next pass to confirm them
	failed     int
}

func (c *Cleaner) pass(ctx context.Context) {
	var sum summary
	previous := c.due
	c.due = nil

	// Incomplete uploads don't depend on GitHub, so they come first.
	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	multipart, err := c.store.ListMultipart(listCtx)
	cancel()
	c.logFailure(ctx, "can't list unfinished multipart uploads", err)
	listCtx, cancel = context.WithTimeout(ctx, listTimeout)
	uploads, incomplete, err := c.store.List(listCtx)
	cancel()
	c.logFailure(ctx, "can't list the uploads", err)
	sum.uploads = len(uploads)
	for _, item := range slices.Concat(multipart, incomplete) {
		if c.now().Sub(item.StoredAt) > incompleteLimit {
			c.remove(ctx, item.ID, reasonIncomplete, nil, &sum.incomplete, &sum.failed, func(ctx context.Context) error {
				return c.store.DeleteIncomplete(ctx, item)
			})
		}
	}

	if len(uploads) > 0 {
		mentions, err := c.mentions(ctx, uploads)
		if err == nil {
			c.apply(ctx, uploads, mentions, previous, &sum)
		}
		c.logFailure(ctx, "can't read the issues, so this pass doesn't delete any complete uploads", err)
	}
	if ctx.Err() != nil {
		return
	}
	c.log.Info("cleanup pass finished", "uploads", sum.uploads, "deleted", sum.deleted, "incomplete", sum.incomplete,
		"waiting", sum.waiting, "failed", sum.failed, "dry_run", c.cfg.DryRun)
}

// apply deletes the uploads that are due.
func (c *Cleaner) apply(ctx context.Context, uploads []store.Upload, mentions map[string][]github.Issue, previous map[string]string, sum *summary) {
	c.due = map[string]string{}
	now := c.now()
	for _, upload := range uploads {
		reason, issue := c.cfg.decide(now, upload.UploadedAt, mentions[upload.ID])
		switch {
		case upload.Interrupted:
			// The data is gone, so finish the deletion even if the upload could
			// stay now.
			if reason == "" {
				reason = reasonInterrupted
			}
		case reason == "":
			if i := slices.IndexFunc(mentions[upload.ID], c.cfg.prunes); i >= 0 {
				// Otherwise the team would believe that the upload is gone.
				c.log.Warn("upload stays despite the prune label, because another issue or the keep label prevents the deletion",
					"uuid", upload.ID, "prune_issue", mentions[upload.ID][i].String(), "blocking_issue", issue.String(), "keep_label", c.cfg.keeps(*issue))
			}
			continue
		default:
			// Items can move between pages during a scan, so this pass may have
			// missed a mention. The next one has to come to the same result.
			c.due[upload.ID] = reason
			if previous[upload.ID] != reason {
				sum.waiting++
				continue
			}
		}
		c.remove(ctx, upload.ID, reason, issue, &sum.deleted, &sum.failed, func(ctx context.Context) error {
			return c.store.Delete(ctx, upload.ID, store.Deletion{DeletedAt: now.UTC(), Reason: reason})
		})
	}
}

// remove deletes and logs one upload, and adds to one of the counters. It doesn't
// do anything after a shutdown.
func (c *Cleaner) remove(ctx context.Context, id, reason string, issue *github.Issue, removed, failed *int, del func(context.Context) error) {
	if ctx.Err() != nil {
		return
	}
	log := c.log.With("uuid", id, "reason", reason)
	if issue != nil {
		log = log.With("issue", issue.String())
	}
	if c.cfg.DryRun {
		log.Info("dry run, would delete upload")
		*removed++
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()
	if err := del(ctx); err != nil {
		log.Error("can't delete upload", "error", err)
		*failed++
		return
	}
	log.Info("upload deleted")
	*removed++
}

// logFailure logs err, unless it is nil or a shutdown may have caused it.
func (c *Cleaner) logFailure(ctx context.Context, message string, err error) {
	if err != nil && ctx.Err() == nil {
		c.log.Error(message, "error", err)
	}
}

// uuidPattern also accepts capital letters, because people may have typed the
// UUID.
var uuidPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// mentions returns the issues that mention each upload, in their body or in a
// comment.
func (c *Cleaner) mentions(ctx context.Context, uploads []store.Upload) (map[string][]github.Issue, error) {
	live := map[string]bool{}
	for _, upload := range uploads {
		live[upload.ID] = true
	}
	oldest := slices.MinFunc(uploads, func(a, b store.Upload) int { return a.UploadedAt.Compare(b.UploadedAt) })
	// Older items can't mention any of the uploads.
	since := oldest.UploadedAt.Add(-clockMargin)

	mentions := map[string][]github.Issue{}
	for _, repo := range c.cfg.Repos {
		issues := map[int]github.Issue{}
		found := map[int]map[string]bool{} // UUIDs by issue number
		search := func(number int, body string) {
			for _, match := range uuidPattern.FindAllString(body, -1) {
				if id := strings.ToLower(match); live[id] {
					if found[number] == nil {
						found[number] = map[string]bool{}
					}
					found[number][id] = true
				}
			}
		}
		addIssue := func(issue github.Issue) {
			search(issue.Number, issue.Body)
			issue.Body = "" // saves memory
			issues[issue.Number] = issue
		}
		if err := c.github.ListIssues(ctx, repo, since, addIssue); err != nil {
			return nil, err
		}
		err := c.github.ListComments(ctx, repo, since, func(comment github.Comment) { search(comment.Issue, comment.Body) })
		if err != nil {
			return nil, err
		}
		for _, number := range slices.Sorted(maps.Keys(found)) {
			if _, ok := issues[number]; !ok {
				issue, err := c.github.Issue(ctx, repo, number)
				if errors.Is(err, github.ErrNoIssue) {
					continue
				}
				if err != nil {
					return nil, err
				}
				addIssue(issue)
			}
			for id := range found[number] {
				mentions[id] = append(mentions[id], issues[number])
			}
		}
	}
	return mentions, nil
}
