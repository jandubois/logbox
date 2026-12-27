// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package retention

import (
	"testing"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
)

func TestDecide(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	rules := Rules{PruneLabel: "logbox/prune", KeepLabel: "logbox/keep", ClosedLimit: 90 * day, UnreferencedLimit: 7 * day}
	open := func(number int, labels ...string) github.Issue {
		return github.Issue{Repo: "acme/one", Number: number, Open: true, Labels: labels}
	}
	closed := func(number int, age time.Duration, labels ...string) github.Issue {
		return github.Issue{Repo: "acme/one", Number: number, ClosedAt: now.Add(-age), Labels: labels}
	}
	for name, test := range map[string]struct {
		age      time.Duration
		mentions []github.Issue
		reason   string
		issue    string // that requests the deletion or prevents it
	}{
		"prune on an open issue":        {0, []github.Issue{open(1, "bug", "logbox/prune")}, reasonLabel, "acme/one#1"},
		"prune with other capitals":     {0, []github.Issue{open(1, "Logbox/Prune")}, reasonLabel, "acme/one#1"},
		"similar to prune":              {day, []github.Issue{open(1, "logbox/prune-later")}, "", "acme/one#1"},
		"prune on all issues":           {0, []github.Issue{open(1, "logbox/prune"), closed(2, 0, "logbox/prune")}, reasonLabel, "acme/one#1"},
		"prune next to open":            {1000 * day, []github.Issue{closed(1, 900*day, "logbox/prune"), open(2)}, "", "acme/one#2"},
		"prune next to recently closed": {1000 * day, []github.Issue{open(1, "logbox/prune"), closed(2, 89*day)}, "", "acme/one#2"},
		"prune next to closed":          {1000 * day, []github.Issue{open(1, "logbox/prune"), closed(2, 91*day)}, reasonClosed, "acme/one#2"},
		"keep, closed long ago":         {1000 * day, []github.Issue{closed(1, 900*day, "logbox/keep")}, "", "acme/one#1"},
		"keep next to prune":            {1000 * day, []github.Issue{open(1, "logbox/prune"), closed(2, 900*day, "logbox/keep")}, "", "acme/one#2"},
		"keep and prune on one issue":   {1000 * day, []github.Issue{open(1, "logbox/prune", "logbox/keep")}, "", "acme/one#1"},
		"keep with other capitals":      {1000 * day, []github.Issue{closed(1, 900*day, "Logbox/Keep")}, "", "acme/one#1"},
		"keep next to later closed":     {1000 * day, []github.Issue{closed(1, 900*day, "logbox/keep"), closed(2, 800*day)}, "", "acme/one#1"},
		"similar to keep":               {1000 * day, []github.Issue{closed(1, 900*day, "logbox/keep-not")}, reasonClosed, "acme/one#1"},
		"open":                          {1000 * day, []github.Issue{open(1)}, "", "acme/one#1"},
		"closed next to open":           {1000 * day, []github.Issue{closed(1, 900*day), open(2)}, "", "acme/one#2"},
		"closed, at the limit":          {1000 * day, []github.Issue{closed(1, 90*day)}, "", "acme/one#1"},
		"closed, over the limit":        {1000 * day, []github.Issue{closed(1, 90*day+time.Second)}, reasonClosed, "acme/one#1"},
		"only one over the limit":       {1000 * day, []github.Issue{closed(1, 91*day), closed(2, 89*day)}, "", "acme/one#2"},
		"latest closed decides":         {1000 * day, []github.Issue{closed(1, 99*day), closed(2, 91*day), closed(3, 95*day)}, reasonClosed, "acme/one#2"},
		// Someone may add logs to an issue that was closed long ago.
		"new upload, closed issue": {7 * day, []github.Issue{closed(1, 900*day)}, "", "acme/one#1"},
		"no issue, at the limit":   {7 * day, nil, "", ""},
		"no issue, over the limit": {7*day + time.Second, nil, reasonUnreferenced, ""},
	} {
		t.Run(name, func(t *testing.T) {
			reason, issue := rules.decide(now, now.Add(-test.age), test.mentions)
			got := ""
			if issue != nil {
				got = issue.String()
			}
			if reason != test.reason || got != test.issue {
				t.Errorf("got %q because of issue %q, want %q because of %q", reason, got, test.reason, test.issue)
			}
		})
	}
}
