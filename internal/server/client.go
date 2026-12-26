// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxClients limits the memory that the rate limiter can use.
const maxClients = 100_000

// clientAddr returns the network that identifies the client: its IPv4 address,
// or the /64 of its IPv6 address, since one client usually controls all of it.
func clientAddr(r *http.Request, trusted []netip.Prefix) netip.Prefix {
	// net/http sets RemoteAddr to the peer's address and port.
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	addr := peer.Addr().Unmap()

	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	// Each proxy appends the address of its own peer, so an entry counts only
	// if every hop to its right is trusted.
	for _, hop := range slices.Backward(hops) {
		if !slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(addr) }) {
			break
		}
		next, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			break
		}
		addr = next.Unmap().WithZone("")
	}

	bits := 32
	if addr.Is6() {
		bits = 64
	}
	network, _ := addr.Prefix(bits)
	return network
}

// clientSlots limits the simultaneous uploads of each client.
type clientSlots struct {
	mu   sync.Mutex
	used map[netip.Prefix]int // only clients with an upload in progress
}

// take returns false if the client already has maxClientUploads slots.
func (c *clientSlots) take(client netip.Prefix) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used[client] >= maxClientUploads {
		return false
	}
	c.used[client]++
	return true
}

func (c *clientSlots) free(client netip.Prefix) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used[client]--; c.used[client] == 0 {
		delete(c.used, client)
	}
}

// rateLimiter allows each client a number of uploads or failed logins per hour.
// The hour starts with the client's first one.
type rateLimiter struct {
	limit      int
	maxClients int

	mu      sync.Mutex
	clients map[netip.Prefix]*window
	// order lists the clients by the start of their window.
	order []netip.Prefix
}

type window struct {
	start time.Time
	count int
}

func newRateLimiter(limit int) *rateLimiter {
	return &rateLimiter{limit: limit, maxClients: maxClients, clients: map[netip.Prefix]*window{}}
}

// wait returns how long the client has to wait, without counting anything.
func (l *rateLimiter) wait(client netip.Prefix) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.clients[client]
	if w == nil || w.count < l.limit {
		return 0
	}
	return max(0, time.Until(w.start.Add(time.Hour)))
}

// allow counts an attempt and returns 0, or returns how long the client has to
// wait.
func (l *rateLimiter) allow(client netip.Prefix) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for len(l.order) > 0 && now.Sub(l.clients[l.order[0]].start) >= time.Hour {
		l.forgetOldest()
	}

	w := l.clients[client]
	if w == nil {
		// Someone with this many addresses can evade the limit anyway, so
		// forgetting a client is better than refusing new ones.
		if len(l.order) >= l.maxClients {
			l.forgetOldest()
		}
		w = &window{start: now}
		l.clients[client] = w
		l.order = append(l.order, client)
	}
	if w.count >= l.limit {
		return w.start.Add(time.Hour).Sub(now)
	}
	w.count++
	return 0
}

func (l *rateLimiter) forgetOldest() {
	delete(l.clients, l.order[0])
	l.order = l.order[1:]
}
