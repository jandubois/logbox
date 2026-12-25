// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"net/http"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPage(t *testing.T) {
	f := newFixtureWith(t, nil, "http://127.0.0.1:1", publicURL)
	resp, body := f.get(t, "/")
	checkStatus(t, resp, http.StatusOK)
	for _, want := range []string{
		"<h1>Send logs to the R&amp;D team</h1>",
		`data-max-bytes="20971520"`,
		"Up to 20 MiB.",
		"after 7 days, unless",
		"delete it 90 days after",
		"logs.zip " + publicURL + "/<",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page doesn't contain %q:\n%s", want, body)
		}
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" {
		t.Errorf("got Content-Security-Policy %q", got)
	}

	// Read the paths from the page, so that a wrong reference fails the test.
	types := map[string]string{"/": "text/html; charset=utf-8"}
	for _, match := range regexp.MustCompile(`(?:href|src)="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		types[match[1]] = map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8"}[path.Ext(match[1])]
	}
	if len(types) != 3 {
		t.Errorf("got files %v, want the page, a style sheet and a script", types)
	}
	for file, want := range types {
		resp, _ := f.get(t, file)
		checkStatus(t, resp, http.StatusOK)
		for name, want := range map[string]string{"Content-Type": want, "X-Content-Type-Options": "nosniff", "Cache-Control": "no-cache"} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s: got %s %q, want %q", file, name, got, want)
			}
		}
	}

	resp, _ = f.get(t, "/"+unknownID)
	checkStatus(t, resp, http.StatusFound) // to the login
	// The server refuses this size before it contacts S3.
	resp, _ = f.put(t, "/page.js", 20*mib+1, strings.NewReader(""), "")
	checkStatus(t, resp, http.StatusRequestEntityTooLarge)
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		168 * time.Hour:  "7 days",
		24 * time.Hour:   "1 day",
		36 * time.Hour:   "36 hours",
		time.Hour:        "1 hour",
		90 * time.Minute: "90 minutes",
		5 * time.Minute:  "5 minutes",
		time.Minute:      "1 minute",
		90 * time.Second: "1m30s",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("%v: got %q, want %q", d, got, want)
		}
	}
}
