// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

func TestClientAddr(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	for name, test := range map[string]struct {
		peer      string
		forwarded []string
		want      string
	}{
		"direct":                    {"192.0.2.1:1234", nil, "192.0.2.1/32"},
		"untrusted peer":            {"192.0.2.1:1234", []string{"198.51.100.1"}, "192.0.2.1/32"},
		"trusted peer":              {"10.0.0.1:1234", []string{"198.51.100.1"}, "198.51.100.1/32"},
		"trusted IPv6 peer":         {"[fd00::1]:1234", []string{"198.51.100.1"}, "198.51.100.1/32"},
		"IPv4-mapped peer":          {"[::ffff:10.0.0.1]:1234", []string{"198.51.100.1"}, "198.51.100.1/32"},
		"client forges an entry":    {"10.0.0.1:1234", []string{"203.0.113.9, 198.51.100.1"}, "198.51.100.1/32"},
		"two proxies":               {"10.0.0.1:1234", []string{"203.0.113.9, 198.51.100.1, 10.0.0.2"}, "198.51.100.1/32"},
		"two headers":               {"10.0.0.1:1234", []string{"203.0.113.9", "198.51.100.1"}, "198.51.100.1/32"},
		"trusted peer, no header":   {"10.0.0.1:1234", nil, "10.0.0.1/32"},
		"trusted peer, bad address": {"10.0.0.1:1234", []string{"198.51.100.1, unknown"}, "10.0.0.1/32"},
		"IPv6":                      {"[2001:db8:1:2:3:4:5:6]:1234", nil, "2001:db8:1:2::/64"},
		"forwarded IPv6":            {"10.0.0.1:1234", []string{"2001:db8:1:2:3:4:5:6"}, "2001:db8:1:2::/64"},
	} {
		t.Run(name, func(t *testing.T) {
			r := &http.Request{RemoteAddr: test.peer, Header: http.Header{"X-Forwarded-For": test.forwarded}}
			if got := clientAddr(r, trusted).String(); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}

func TestRateLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32"), netip.MustParsePrefix("192.0.2.3/32")
		l := newRateLimiter(2)
		l.maxClients = 2
		check := func(step string, client netip.Prefix, want time.Duration) *window {
			t.Helper()
			w, got := l.allow(client)
			if got != want {
				t.Errorf("%s: got a wait of %v, want %v", step, got, want)
			}
			return w
		}
		check("first upload", a, 0)
		time.Sleep(20 * time.Minute)
		check("second upload", a, 0)
		check("third upload", a, 40*time.Minute)
		check("another client", b, 0)
		time.Sleep(40 * time.Minute)
		check("after an hour", a, 0)
		check("within b's hour", b, 0)
		check("above b's limit", b, 20*time.Minute)
		check("a client above maxClients", c, 0)
		if len(l.clients) != 2 || len(l.order) != 2 {
			t.Errorf("got %d clients in the map and %d in the list, want 2", len(l.clients), len(l.order))
		}
		old := check("forgotten client", b, 0)
		l.giveBack(check("second upload of b", b, 0))
		check("after giving one back", b, 0)
		check("above b's limit again", b, time.Hour)
		time.Sleep(time.Hour)
		check("b's new hour", b, 0)
		l.giveBack(old)
		check("second upload in the new hour", b, 0)
		check("above the limit in the new hour", b, time.Hour)
	})
}
