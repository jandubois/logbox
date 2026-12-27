// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/githubtest"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/s3test"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const day = 24 * time.Hour

// fixture is a Cleaner with its own GitHub and S3 servers. The page size of
// GitHub's lists is 2.
type fixture struct {
	*Cleaner
	gh   *githubtest.Server
	s3   *s3test.Server
	logs bytes.Buffer
	skew time.Duration // added to the Cleaner's clock

	// These see the traffic to S3, as in s3test.Server.Proxy.
	refuse func(*http.Request) bool
	edit   func(*http.Response) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{gh: githubtest.Start(t), s3: s3test.Start(t)}
	f.gh.SetPageSize(2)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one"}, githubtest.Repo{Name: "acme/two"})
	endpoint := f.s3.Proxy(t,
		func(r *http.Request) bool { return f.refuse != nil && f.refuse(r) },
		func(r *http.Response) error {
			if f.edit == nil {
				return nil
			}
			return f.edit(r)
		})
	st, err := store.New(t.Context(), store.Config{Bucket: s3test.Bucket, Endpoint: endpoint, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	client := github.New(github.Config{Org: githubtest.Org, ClientID: githubtest.ClientID, PrivateKey: f.gh.Key, APIURL: f.gh.URL})
	f.Cleaner = New(Config{
		Rules:    Rules{PruneLabel: "logbox/prune", KeepLabel: "logbox/keep", ClosedLimit: 90 * day, UnreferencedLimit: 7 * day},
		Repos:    []string{"acme/one", "acme/two"},
		Interval: time.Minute,
	}, st, client, slog.New(slog.NewJSONHandler(&f.logs, nil)))
	f.now = func() time.Time { return time.Now().Add(f.skew) }
	return f
}

// id returns the UUID of test upload n. The tests use numbers for the uploads,
// because they are easier to read than UUIDs.
func id(n int) string { return fmt.Sprintf("abcdef%02d-0000-4000-8000-000000000000", n) }

func (f *fixture) upload(t *testing.T, numbers ...int) {
	t.Helper()
	for _, n := range numbers {
		if _, err := f.store.Put(t.Context(), id(n), "secret-name", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
}

// check runs a pass and compares its log. An entry of want is "deleted 1: reason
// (issue)", with "would delete" or "failed" for the other outcomes, or a level
// and message. The last one is the summary with the counters that aren't zero.
func (f *fixture) check(t *testing.T, want ...string) {
	t.Helper()
	f.logs.Reset()
	f.pass(t.Context())
	logs := f.logs.String()
	var got []string
	for line := range strings.Lines(logs) {
		var entry struct{ Level, Msg, UUID, Reason, Issue string }
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatal(err)
		}
		outcome := map[string]string{
			"INFO upload deleted":               "deleted",
			"INFO dry run, would delete upload": "would delete",
			"ERROR can't delete upload":         "failed",
		}[entry.Level+" "+entry.Msg]
		switch {
		case outcome != "":
			var n int
			_, _ = fmt.Sscanf(entry.UUID, "abcdef%02d", &n)
			text := fmt.Sprintf("%s %d: %s", outcome, n, entry.Reason)
			if entry.Issue != "" {
				text += " (" + entry.Issue + ")"
			}
			got = append(got, text)
		case entry.Msg == "cleanup pass finished":
			text := "summary"
			for _, name := range []string{"uploads", "deleted", "incomplete", "waiting", "failed"} {
				if fields[name] != 0.0 {
					text += fmt.Sprintf(" %s=%v", name, fields[name])
				}
			}
			got = append(got, text)
		default:
			got = append(got, entry.Level+" "+entry.Msg)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("got log\n%s\nwant\n%s\nin:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), logs)
	}
	if strings.Contains(logs, "secret-name") {
		t.Errorf("log contains a filename:\n%s", logs)
	}
}

// checkUploads compares the objects of all uploads, and also finds deletion
// records that belong to a stored upload.
func (f *fixture) checkUploads(t *testing.T, numbers ...int) {
	t.Helper()
	var want, got []string
	for _, n := range numbers {
		want = append(want, "uploads/"+id(n)+"/data", "uploads/"+id(n)+"/info.json")
	}
	for _, key := range f.s3.List(t) {
		upload, deleted := strings.CutPrefix(key, "deleted/")
		if !deleted || slices.Contains(want, "uploads/"+strings.TrimSuffix(upload, ".json")+"/data") {
			got = append(got, key)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("got objects %q, want %q", got, want)
	}
}

const githubFailed = "ERROR can't read the issues, so this pass doesn't delete any complete uploads"

func TestMentions(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: "logs: " + id(1) + "."},
		{Number: 2, Comments: []string{"none", "also none", id(2)}},
		{Number: 3, Body: strings.ToUpper(id(3))},
		{Number: 4, Body: "[log](https://logs.example.com/" + id(4) + ") and an unknown one, " + id(99)},
		{Number: 5, Body: id(5)}, // on the last of three pages
		{Number: 6, Body: "from the body " + id(7), Comments: []string{id(6)}, Unlisted: true},
		{Number: 7, Comments: []string{id(8)}, Unlisted: true, Missing: http.StatusNotFound},
		{Number: 10, Comments: []string{id(12)}, Unlisted: true, Missing: http.StatusMovedPermanently},
		// GitHub's clock may be behind logbox's.
		{Number: 8, Body: id(9), UpdatedAt: time.Now().Add(-50 * time.Minute)},
		{Number: 9, Body: id(10), UpdatedAt: time.Now().Add(-70 * time.Minute)},
	}}, githubtest.Repo{Name: "acme/two", Issues: []githubtest.Issue{{Number: 1, Body: id(11)}}})
	f.skew = 8 * day
	f.check(t, "summary uploads=12 waiting=3")
	f.checkUploads(t, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)
	f.check(t,
		"deleted 8: "+reasonUnreferenced,
		"deleted 10: "+reasonUnreferenced,
		"deleted 12: "+reasonUnreferenced,
		"summary uploads=12 deleted=3")
	f.checkUploads(t, 1, 2, 3, 4, 5, 6, 7, 9, 11)
}

// Copying the bucket gives all files a new modification time.
func TestCopiedBucket(t *testing.T) {
	f := newFixture(t)
	f.s3.Put(t, "uploads/"+id(1)+"/data", "x")
	f.s3.Put(t, "uploads/"+id(1)+"/info.json", `{"uploaded_at":"`+time.Now().Add(-30*day).Format(time.RFC3339)+`"}`)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: id(1), UpdatedAt: time.Now().Add(-29 * day)},
	}}, githubtest.Repo{Name: "acme/two"})
	f.skew = 8 * day
	f.check(t, "summary uploads=1")
}

func TestPruneLabel(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2, 3)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: id(3)},
		{Number: 2, Body: id(1), Comments: []string{id(2)}, Labels: []string{"bug", "Logbox/Prune"}, ClosedAt: time.Now()},
	}}, githubtest.Repo{Name: "acme/two"})
	f.check(t, "summary uploads=3 waiting=2")
	before := time.Now()
	f.check(t,
		"deleted 1: "+reasonLabel+" (acme/one#2)",
		"deleted 2: "+reasonLabel+" (acme/one#2)",
		"summary uploads=3 deleted=2")
	f.checkUploads(t, 3)
	record, err := f.store.Deletion(t.Context(), id(1))
	if err != nil || record.Reason != reasonLabel || record.DeletedAt.Before(before) || record.DeletedAt.After(time.Now()) {
		t.Errorf("got record %+v, %v", record, err)
	}
	f.check(t, "summary uploads=1")
}

// A stranger copies the link from someone else's issue into a comment on an issue
// that has the prune label.
func TestPruneLabelOnOnlyOneIssue(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: id(1)},
		{Number: 2, Comments: []string{id(1)}, Labels: []string{"logbox/prune"}},
	}}, githubtest.Repo{Name: "acme/two"})
	for range 2 {
		f.checkBlockedPrune(t, `"prune_issue":"acme/one#2","blocking_issue":"acme/one#1","keep_label":false`)
	}
}

func TestKeepBlocksPrune(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1)
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: id(1), Labels: []string{"logbox/prune", "logbox/keep"}},
	}}, githubtest.Repo{Name: "acme/two"})
	for range 2 {
		f.checkBlockedPrune(t, `"prune_issue":"acme/one#1","blocking_issue":"acme/one#1","keep_label":true`)
	}
}

// checkBlockedPrune runs a pass that has to keep upload 1 and log a warning with
// these fields.
func (f *fixture) checkBlockedPrune(t *testing.T, fields string) {
	t.Helper()
	f.check(t, "WARN upload stays despite the prune label, because another issue or the keep label prevents the deletion", "summary uploads=1")
	if want := `"uuid":"` + id(1) + `",` + fields; !strings.Contains(f.logs.String(), want) {
		t.Errorf("want a warning with %s, got:\n%s", want, &f.logs)
	}
	f.checkUploads(t, 1)
}

func TestTwoPasses(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2)
	set := func(body string, closedAt time.Time) {
		f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
			{Number: 1, Body: body},
			{Number: 2, Body: id(2), ClosedAt: closedAt},
		}}, githubtest.Repo{Name: "acme/two"})
	}
	f.skew = 91 * day
	set(id(1), time.Time{})
	f.check(t, "summary uploads=2")
	set("edited out", time.Now())
	f.check(t, "summary uploads=2 waiting=2")
	// A pass that finds the mention again starts over.
	set(id(1), time.Time{})
	f.check(t, "summary uploads=2")
	set("edited out", time.Now())
	f.check(t, "summary uploads=2 waiting=2")
	// So does a pass that fails.
	f.gh.Replace(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	f.check(t, githubFailed, "summary uploads=2")
	f.gh.Replace(nil)
	f.check(t, "summary uploads=2 waiting=2")
	f.checkUploads(t, 1, 2)
	f.check(t,
		"deleted 1: "+reasonUnreferenced,
		"deleted 2: "+reasonClosed+" (acme/one#2)",
		"summary uploads=2 deleted=2")
	f.checkUploads(t)
}

// Each failure happens on the last page of the last repo, after the pass has
// already found an upload whose issue has the prune label.
func TestNothingIsDeletedAfterAnError(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1)
	f.gh.SetRepos(
		githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{{Number: 1, Body: id(1), Labels: []string{"logbox/prune"}}}},
		githubtest.Repo{Name: "acme/two", Issues: []githubtest.Issue{{Number: 1, Comments: []string{"1", "2", "3"}}}})
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("sent a request to another host: %s", r.URL)
	}))
	defer other.Close()

	const comment = `{"issue_url":"https://api.github.com/repos/acme/two/issues/1","body":"3"}`
	for name, test := range map[string]struct {
		status int
		header string
		body   string
		want   string
	}{
		"server error":                {502, "", "", "status 502"},
		"rate limit":                  {403, "", `{"message":"API rate limit exceeded"}`, "status 403"},
		"renamed repo":                {301, "Location: " + other.URL, "", "status 301"},
		"cut off inside a comment":    {200, "", "[" + comment[:20], "GET /repositories/1/issues/comments: "},
		"cut off between comments":    {200, "", "[" + comment, "GET /repositories/1/issues/comments: "},
		"empty":                       {200, "", "", "EOF"},
		"not a list":                  {200, "", "{}", "not a list"},
		"comment without an issue":    {200, "", `[{"body":"3"}]`, "invalid issue URL"},
		"next page on another host":   {200, "Link: <" + other.URL + `/page>; rel="next"`, "[]", "the link to the next page points to " + other.URL},
		"next page on another scheme": {200, "Link: <" + strings.Replace(f.gh.URL, "http:", "https:", 1) + `/page>; rel="next"`, "[]", "the link to the next page"},
	} {
		t.Run(name, func(t *testing.T) {
			failed := false
			f.gh.Replace(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/repositories/1/issues/comments" || r.URL.Query().Get("page") != "2" {
					return false
				}
				failed = true
				if name, value, ok := strings.Cut(test.header, ": "); ok {
					w.Header().Set(name, value)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
				return true
			})
			f.check(t, githubFailed, "summary uploads=1")
			if !failed || !strings.Contains(f.logs.String(), test.want) {
				t.Errorf("want an error with %q, got:\n%s", test.want, &f.logs)
			}
			f.checkUploads(t, 1)
		})
	}
	f.gh.Replace(nil)

	f.gh.RevokeInstallationToken()
	f.check(t, githubFailed, "summary uploads=1")
	f.check(t, "summary uploads=1 waiting=1")
	f.check(t, "deleted 1: "+reasonLabel+" (acme/one#1)", "summary uploads=1 deleted=1")
}

func TestLargePage(t *testing.T) {
	f := newFixture(t)
	f.gh.SetPageSize(100)
	f.upload(t, 1)
	issues := make([]githubtest.Issue, 100)
	body := strings.Repeat("\U0001F600", 30_000)
	for i := range issues {
		issues[i] = githubtest.Issue{Number: i + 1, Body: body} // 12 MB in total
	}
	issues[99].Body += id(1)
	issues[99].Labels = []string{"logbox/prune"}
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: issues}, githubtest.Repo{Name: "acme/two"})
	f.check(t, "summary uploads=1 waiting=1")
	f.check(t, "deleted 1: "+reasonLabel+" (acme/one#100)", "summary uploads=1 deleted=1")
}

// labelled mentions the uploads in an issue that requests their deletion.
func (f *fixture) labelled(numbers ...int) {
	var body string
	for _, n := range numbers {
		body += id(n) + "\n"
	}
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one", Issues: []githubtest.Issue{
		{Number: 1, Body: body, Labels: []string{"logbox/prune"}},
	}}, githubtest.Repo{Name: "acme/two"})
}

func TestInterruptedDeletion(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2, 3)
	f.labelled(1, 2, 3)
	f.refuse = func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, id(1)+"/data") ||
			r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/deleted/"+id(2)+".json") ||
			r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, id(3)+"/info.json")
	}
	f.check(t, "summary uploads=3 waiting=3")
	failed := " " + reasonLabel + " (acme/one#1)"
	f.check(t, "failed 1:"+failed, "failed 2:"+failed, "failed 3:"+failed, "summary uploads=3 failed=3")
	if got, want := f.s3.List(t), []string{
		"deleted/" + id(3) + ".json",
		"uploads/" + id(1) + "/data", "uploads/" + id(1) + "/info.json",
		"uploads/" + id(2) + "/info.json",
		"uploads/" + id(3) + "/info.json",
	}; !slices.Equal(got, want) {
		t.Errorf("got objects %q, want %q", got, want)
	}

	// Someone deletes the issue. That can save only the first upload, because the
	// data of the others is gone.
	f.refuse = nil
	f.gh.SetRepos(githubtest.Repo{Name: "acme/one"}, githubtest.Repo{Name: "acme/two"})
	f.check(t, "deleted 2: "+reasonInterrupted, "deleted 3: "+reasonInterrupted, "summary uploads=3 deleted=2")
	f.checkUploads(t, 1)
	if record, err := f.store.Deletion(t.Context(), id(3)); err != nil || record.Reason != reasonLabel {
		t.Errorf("got record %+v, %v, want the original one", record, err)
	}
}

func TestOneFailingDeletion(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2, 3)
	f.labelled(1, 2, 3)
	f.refuse = func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, id(2))
	}
	reason := reasonLabel + " (acme/one#1)"
	f.check(t, "summary uploads=3 waiting=3")
	f.check(t, "deleted 1: "+reason, "failed 2: "+reason, "deleted 3: "+reason, "summary uploads=3 deleted=2 failed=1")
	f.checkUploads(t, 2)
	f.refuse = nil
	f.check(t, "deleted 2: "+reason, "summary uploads=1 deleted=1")
	f.checkUploads(t)
}

// The listing misses the data of an upload that finishes while it runs.
func TestUploadFinishesDuringListing(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1)
	f.edit = func(resp *http.Response) error {
		if !resp.Request.URL.Query().Has("list-type") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		edited := bytes.Replace(body, []byte("/data<"), []byte("/dat_<"), 1)
		if bytes.Equal(edited, body) {
			t.Error("the listing doesn't have the data")
		}
		resp.Body = io.NopCloser(bytes.NewReader(edited))
		return nil
	}
	f.check(t, "summary uploads=1")
	f.checkUploads(t, 1)
}

func TestDryRun(t *testing.T) {
	f := newFixture(t)
	f.cfg.DryRun = true
	f.upload(t, 1, 2)
	f.labelled(1)
	f.s3.Put(t, "uploads/"+id(3)+"/data", "x")
	f.s3.StartMultipart(t, "uploads/"+id(4)+"/data")
	before := f.s3.List(t)
	f.skew = 8 * day
	incomplete := []string{"would delete 4: " + reasonIncomplete, "would delete 3: " + reasonIncomplete}
	f.check(t, append(incomplete, "summary uploads=2 incomplete=2 waiting=2")...)
	f.check(t, append(incomplete, "would delete 1: "+reasonLabel+" (acme/one#1)", "would delete 2: "+reasonUnreferenced, "summary uploads=2 deleted=2 incomplete=2")...)
	if after := f.s3.List(t); !slices.Equal(after, before) {
		t.Errorf("got objects %q, want %q", after, before)
	}
}

func TestIncompleteUploads(t *testing.T) {
	f := newFixture(t)
	f.s3.Put(t, "uploads/"+id(1)+"/data", "x")
	f.s3.StartMultipart(t, "uploads/"+id(2)+"/data")
	// These could still be running.
	for _, f.skew = range []time.Duration{store.PutTimeout, day - time.Minute} {
		f.check(t, "summary")
	}
	if got := f.gh.Requests("access_tokens"); got != 0 {
		t.Errorf("got %d token requests without an upload, want 0", got)
	}

	// Incomplete uploads are deleted even if GitHub is down.
	f.upload(t, 3)
	f.gh.Stop()
	f.skew = day + time.Minute
	f.check(t, "deleted 2: "+reasonIncomplete, "deleted 1: "+reasonIncomplete, githubFailed, "summary uploads=1 incomplete=2")
	f.checkUploads(t, 3)
}

func TestStorageDown(t *testing.T) {
	f := newFixture(t)
	f.refuse = func(*http.Request) bool { return true }
	f.check(t, "ERROR can't list unfinished multipart uploads", "ERROR can't list the uploads", "summary")
}

func TestShutdownFinishesOneDeletion(t *testing.T) {
	f := newFixture(t)
	f.upload(t, 1, 2)
	f.labelled(1, 2)
	f.check(t, "summary uploads=2 waiting=2")
	f.logs.Reset()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.refuse = func(r *http.Request) bool {
		if r.Method == http.MethodDelete {
			cancel()
		}
		return false
	}
	f.Run(ctx) // returns because of the cancellation
	f.checkUploads(t, 2)
	if got := strings.Count(f.logs.String(), "\n"); got != 1 {
		t.Errorf("want only the log entry for one deletion, got:\n%s", &f.logs)
	}
}

func TestLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var got []time.Duration
		loop(ctx, 15*time.Minute, func(context.Context) {
			got = append(got, time.Since(start))
			switch len(got) {
			case 2:
				time.Sleep(20 * time.Minute) // still running at the tick after 30 minutes
			case 4:
				cancel()
			}
		})
		if want := []time.Duration{0, 15 * time.Minute, 35 * time.Minute, 45 * time.Minute}; !slices.Equal(got, want) {
			t.Errorf("passes started at %v, want %v", got, want)
		}
	})
}
