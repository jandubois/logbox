// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package retention deletes uploads according to the GitHub issues that mention
// them.
package retention

import (
	"slices"
	"strings"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
)

// These are the reasons for a deletion. They appear in the log and, except for
// reasonIncomplete, in the deletion record. Members see them after "This upload
// was deleted on ..., because". They are in the past tense, because the issues
// may have changed since then.
const (
	reasonLabel        = "all issues that mentioned it had the label for deletion"
	reasonClosed       = "all issues that mentioned it had been closed for a long time"
	reasonUnreferenced = "no issue or pull request in the watched GitHub repos mentioned it"
	reasonInterrupted  = "an earlier deletion removed its data but didn't finish"
	reasonIncomplete   = "the upload was never finished"
)

// Rules say when to delete an upload.
type Rules struct {
	// PruneLabel on an issue requests the deletion of all uploads mentioned in
	// the issue. If other issues without the label mention an upload too, only
	// those decide.
	PruneLabel string
	// KeepLabel on an issue prevents the deletion of all uploads mentioned in the
	// issue, whatever PruneLabel and the other issues say.
	KeepLabel string
	// ClosedLimit is how long to keep an upload after the last issue that
	// mentions it was closed. Issues with PruneLabel don't count.
	ClosedLimit time.Duration
	// UnreferencedLimit is how long to keep an upload that isn't mentioned in any
	// issue. All other uploads stay at least as long, unless PruneLabel applies.
	UnreferencedLimit time.Duration
}

// decide returns the reason for deleting an upload, and the issue that decided it.
// If the upload has to stay, the reason is empty, and the issue is one that keeps
// it. The issue is nil if the upload isn't mentioned in any.
func (r Rules) decide(now, uploadedAt time.Time, mentions []github.Issue) (string, *github.Issue) {
	if len(mentions) == 0 {
		if now.Sub(uploadedAt) > r.UnreferencedLimit {
			return reasonUnreferenced, nil
		}
		return "", nil
	}
	if i := slices.IndexFunc(mentions, r.keeps); i >= 0 {
		return "", &mentions[i]
	}
	// Anyone can copy a link into an issue that has PruneLabel. So the label only
	// means that its own issue doesn't keep the upload. Other issues still can.
	others := slices.DeleteFunc(slices.Clone(mentions), r.prunes)
	if len(others) == 0 {
		return reasonLabel, &mentions[0]
	}
	if i := slices.IndexFunc(others, func(issue github.Issue) bool { return issue.Open }); i >= 0 {
		return "", &others[i]
	}
	latest := slices.MaxFunc(others, func(a, b github.Issue) int { return a.ClosedAt.Compare(b.ClosedAt) })
	// Someone may add logs to an issue that was closed long ago. Such an upload
	// stays for at least UnreferencedLimit.
	if now.Sub(latest.ClosedAt) > r.ClosedLimit && now.Sub(uploadedAt) > r.UnreferencedLimit {
		return reasonClosed, &latest
	}
	return "", &latest
}

// prunes returns whether an issue has the PruneLabel.
func (r Rules) prunes(issue github.Issue) bool { return hasLabel(issue, r.PruneLabel) }

// keeps returns whether an issue has the KeepLabel.
func (r Rules) keeps(issue github.Issue) bool { return hasLabel(issue, r.KeepLabel) }

func hasLabel(issue github.Issue, name string) bool {
	return slices.ContainsFunc(issue.Labels, func(label string) bool {
		// GitHub doesn't distinguish label names by case either.
		return strings.EqualFold(label, name)
	})
}
