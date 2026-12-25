// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNoIssue means that an issue doesn't exist or was moved to another repo.
var ErrNoIssue = errors.New("issue not found")

// Issue is an issue or a pull request.
type Issue struct {
	Repo     string // owner/repo
	Number   int
	Open     bool
	ClosedAt time.Time // zero if the issue is open
	Labels   []string
	Body     string
}

// String returns owner/repo#number.
func (i Issue) String() string { return i.Repo + "#" + strconv.Itoa(i.Number) }

// Comment is a comment on an issue or a pull request.
type Comment struct {
	Issue int
	Body  string
}

// ListIssues calls visit for each issue and pull request of a repo that was
// updated after since. If it returns an error, visit may have missed some.
func (c *Client) ListIssues(ctx context.Context, repo string, since time.Time, visit func(Issue)) error {
	return list(ctx, c, "/repos/"+repo+"/issues", url.Values{"state": {"all"}}, since, func(item issueJSON) error {
		issue, err := item.issue(repo)
		if err == nil {
			visit(issue)
		}
		return err
	})
}

// ListComments is like ListIssues, but for the comments on issues and pull
// requests. It doesn't include the reviews of a pull request or their comments.
func (c *Client) ListComments(ctx context.Context, repo string, since time.Time, visit func(Comment)) error {
	type commentJSON struct {
		IssueURL string `json:"issue_url"`
		Body     string `json:"body"`
	}
	return list(ctx, c, "/repos/"+repo+"/issues/comments", url.Values{}, since, func(item commentJSON) error {
		number, err := strconv.Atoi(item.IssueURL[strings.LastIndex(item.IssueURL, "/")+1:])
		if err != nil {
			return fmt.Errorf("comment has the invalid issue URL %q", item.IssueURL)
		}
		visit(Comment{Issue: number, Body: item.Body})
		return nil
	})
}

// Issue returns one issue or pull request, or ErrNoIssue.
func (c *Client) Issue(ctx context.Context, repo string, number int) (Issue, error) {
	var item issueJSON
	err := c.installationAPI(ctx, "/repos/"+repo+"/issues/"+strconv.Itoa(number), &item)
	if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusGone) || hasStatus(err, http.StatusMovedPermanently) {
		return Issue{}, ErrNoIssue
	}
	if err != nil {
		return Issue{}, err
	}
	return item.issue(repo)
}

// HasLabel returns whether the repo has a label. The answer is also false if the
// app can't read the repo.
func (c *Client) HasLabel(ctx context.Context, repo, name string) (bool, error) {
	var label struct{}
	err := c.installationAPI(ctx, "/repos/"+repo+"/labels/"+url.PathEscape(name), &label)
	if hasStatus(err, http.StatusNotFound) {
		return false, nil
	}
	return err == nil, err
}

type issueJSON struct {
	Number   int        `json:"number"`
	State    string     `json:"state"`
	ClosedAt *time.Time `json:"closed_at"`
	Labels   []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Body string `json:"body"`
}

// issue refuses incomplete data, because it could lead to a wrong deletion.
func (j issueJSON) issue(repo string) (Issue, error) {
	issue := Issue{Repo: repo, Number: j.Number, Open: j.State == "open", Body: j.Body}
	if !issue.Open {
		if j.State != "closed" || j.ClosedAt == nil {
			return Issue{}, fmt.Errorf("GitHub sent incomplete data for issue %d with state %q", j.Number, j.State)
		}
		issue.ClosedAt = *j.ClosedAt
	}
	for _, label := range j.Labels {
		issue.Labels = append(issue.Labels, label.Name)
	}
	return issue, nil
}

// list reads all pages of a list, oldest items first, so that new items don't
// move the others to another page. It decodes one item at a time, because a page
// can be large.
func list[T any](ctx context.Context, c *Client, path string, query url.Values, since time.Time, visit func(T) error) error {
	query.Set("since", since.UTC().Format(time.RFC3339))
	query.Set("sort", "created")
	query.Set("direction", "asc")
	query.Set("per_page", "100")
	for next := c.cfg.APIURL + path + "?" + query.Encode(); next != ""; {
		var header http.Header
		err := c.withInstallationToken(ctx, func(auth func(*http.Request)) error {
			req, err := apiRequest(ctx, http.MethodGet, next, auth, nil)
			if err != nil {
				return err
			}
			header, err = send(c.lists, req, http.StatusOK, maxListResponse, func(body *json.Decoder) error {
				return decodeArray(body, visit)
			})
			return err
		})
		if err != nil {
			return err
		}
		if next, err = c.nextPage(header); err != nil {
			return err
		}
	}
	return nil
}

// decodeArray calls visit for each element. A body that ends before the closing
// bracket is an error.
func decodeArray[T any](body *json.Decoder, visit func(T) error) error {
	start, err := body.Token()
	if err != nil {
		return err
	}
	if start != json.Delim('[') {
		return errors.New("response is not a list")
	}
	for body.More() {
		var item T
		if err := body.Decode(&item); err != nil {
			return err
		}
		if err := visit(item); err != nil {
			return err
		}
	}
	// Depending on the implementation of encoding/json, More can also return false
	// when the body ends early. Then the closing bracket is missing.
	_, err = body.Token()
	return err
}

var (
	linkPattern = regexp.MustCompile(`<([^>]*)>([^<]*)`)
	nextPattern = regexp.MustCompile(`(?i)\brel="?next\b`)
)

// nextPage returns the URL of the next page from a Link header, or an empty
// string after the last page. It refuses other hosts, because the request
// contains our token.
func (c *Client) nextPage(header http.Header) (string, error) {
	for _, link := range linkPattern.FindAllStringSubmatch(strings.Join(header.Values("Link"), ","), -1) {
		if !nextPattern.MatchString(link[2]) {
			continue
		}
		api, err := url.Parse(c.cfg.APIURL)
		if err != nil {
			return "", err
		}
		next, err := url.Parse(link[1])
		if err != nil {
			return "", err
		}
		if next.Scheme != api.Scheme || next.Host != api.Host {
			return "", fmt.Errorf("the link to the next page points to %s://%s", next.Scheme, next.Host)
		}
		return next.String(), nil
	}
	return "", nil
}
