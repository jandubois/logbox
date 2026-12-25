// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"time"
)

//go:embed page
var pageFiles embed.FS

var pageTemplate = template.Must(template.ParseFS(pageFiles, "page/index.html"))

const pagePolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// page serves the upload page.
func (s *Server) page(w http.ResponseWriter, _ *http.Request) {
	setPageHeaders(w, "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", pagePolicy)
	// This fails only if the client is gone.
	_ = pageTemplate.Execute(w, map[string]any{
		"TeamName":         s.cfg.TeamName,
		"PublicURL":        s.cfg.PublicURL,
		"MaxBytes":         s.cfg.MaxFileSize,
		"MaxMiB":           s.cfg.MaxFileSize >> 20,
		"KeepClosed":       formatDuration(s.cfg.KeepClosed),
		"KeepUnreferenced": formatDuration(s.cfg.KeepUnreferenced),
	})
}

// pageFile returns a handler for the upload page's style sheet or script.
func pageFile(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setPageHeaders(w, contentType)
		http.ServeFileFS(w, r, pageFiles, "page/"+name)
	}
}

func setPageHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
}

// formatDuration returns d in days, hours or minutes, such as "7 days" or
// "36 hours". It picks the largest unit that gives a whole number. A time with
// seconds looks like "1m30s".
func formatDuration(d time.Duration) string {
	for _, unit := range []struct {
		size time.Duration
		name string
	}{{24 * time.Hour, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}} {
		switch {
		case d == unit.size:
			return "1 " + unit.name
		case d%unit.size == 0:
			return fmt.Sprintf("%d %ss", d/unit.size, unit.name)
		}
	}
	return d.String()
}
