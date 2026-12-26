// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"context"
	"sync"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
)

const (
	// memberTimeout limits a team check, including the wait for another check
	// of the same user.
	memberTimeout = 20 * time.Second
	// nonMemberTime is how long to remember that a user is not a member.
	nonMemberTime = time.Minute
	// maxLogins is how many users to keep in memory.
	maxLogins = 10_000
)

// members checks the team membership of users. Anyone with a GitHub account can
// log in, so it limits the GitHub requests that a non-member can cause.
type members struct {
	github    *github.Client
	now       func() time.Time
	maxLogins int

	mu     sync.Mutex
	logins map[string]*memberCheck
}

type memberCheck struct {
	// mu is held during the check, so that simultaneous downloads by a
	// non-member cause only one request.
	mu             sync.Mutex
	nonMemberUntil time.Time
}

func newMembers(gh *github.Client, now func() time.Time) *members {
	return &members{github: gh, now: now, maxLogins: maxLogins, logins: map[string]*memberCheck{}}
}

// contains asks GitHub whether the user is a member, unless GitHub has just said
// no.
func (m *members) contains(ctx context.Context, login string) (bool, error) {
	// Get the result even if the client disconnects. Otherwise a non-member could
	// avoid being remembered.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), memberTimeout)
	defer cancel()

	m.mu.Lock()
	check := m.logins[login]
	if check == nil {
		// Forgetting everyone costs only a few extra requests.
		if len(m.logins) >= m.maxLogins {
			clear(m.logins)
		}
		check = &memberCheck{}
		m.logins[login] = check
	}
	m.mu.Unlock()

	check.mu.Lock()
	defer check.mu.Unlock()
	if m.now().Before(check.nonMemberUntil) {
		return false, nil
	}
	member, err := m.github.IsMember(ctx, login)
	if err != nil {
		return false, err
	}
	if !member {
		check.nonMemberUntil = m.now().Add(nonMemberTime)
	}
	return member, nil
}
