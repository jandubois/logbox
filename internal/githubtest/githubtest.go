// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Package githubtest is a stand-in for GitHub that checks the requests it gets.
package githubtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	Org          = "acme"
	Team         = "log-readers"
	ClientID     = "Iv1.8a61f9b3a7aba766"
	ClientSecret = "test-client-secret"
)

// The successful responses are based on the examples in GitHub's documentation,
// without most of the fields that logbox ignores. respond replaces the names in
// braces with values.
const (
	installationJSON = `{"id":1,"account":{"login":"{org}","id":1,"type":"Organization"},"repository_selection":"all","app_id":1,"client_id":"{client}","target_type":"Organization","permissions":{"checks":"write","metadata":"read","contents":"read"},"suspended_at":null}`
	tokenJSON        = `{"token":"{token}","expires_at":"{expires}","permissions":{"issues":"write","contents":"read"},"repository_selection":"selected"}`
	teamJSON         = `{"id":1,"url":"https://api.github.com/teams/1","name":"Justice League","slug":"{team}","description":"A great team.","privacy":"closed","permission":"admin","members_count":3}`
	membershipJSON   = `{"url":"https://api.github.com/teams/1/memberships/{login}","role":"maintainer","state":"{state}"}`
	checkJSON        = `{"id":1,"url":"https://api.github.com/authorizations/1","scopes":["public_repo","user"],"token":"{token}","app":{"url":"https://example.com","name":"my github app","client_id":"{client}"},"expires_at":"2011-09-08T17:26:27Z","user":{"login":"{login}","id":1,"type":"User","site_admin":false}}`
	userJSON         = `{"login":"{login}","id":1,"type":"User","site_admin":false,"name":"monalisa octocat"}`
	accessTokenJSON  = `{"access_token":"{token}","expires_in":28800,"refresh_token":"{refresh}","refresh_token_expires_in":15897600,"scope":"","token_type":"bearer"}`
	issueJSON        = `{"id":1,"url":"https://api.github.com/repos/{repo}/issues/{number}","html_url":"https://github.com/{repo}/issues/{number}","number":{number},"state":"{state}","title":"Found a bug","user":{"login":"octocat","id":1,"type":"User","site_admin":false},"labels":[{labels}],"locked":true,"active_lock_reason":"too heated","comments":0,"pull_request":{"url":"https://api.github.com/repos/{repo}/pulls/{number}"},"closed_at":{closed},"created_at":"2011-04-22T13:33:48Z","updated_at":"{updated}","author_association":"COLLABORATOR","body":{body}}`
	labelJSON        = `{"id":208045946,"url":"https://api.github.com/repos/{repo}/labels/{label}","name":"{label}","description":"Something isn't working","color":"f29513","default":true}`
	commentJSON      = `{"id":1,"url":"https://api.github.com/repos/{repo}/issues/comments/1","html_url":"https://github.com/{repo}/issues/{number}#issuecomment-1","user":{"login":"octocat","id":1,"type":"User","site_admin":false},"created_at":"2011-04-14T16:00:49Z","updated_at":"{updated}","issue_url":"https://api.github.com/repos/{repo}/issues/{number}","author_association":"COLLABORATOR","body":{body}}`
	deviceJSON       = `{"device_code":"{code}","user_code":"WDJB-MJHT","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`
	badCodeJSON      = `{"error":"bad_verification_code","error_description":"The code passed is incorrect or expired.","error_uri":"/apps/managing-oauth-apps/troubleshooting-oauth-app-access-token-request-errors/#bad-verification-code"}`
)

// The documentation has only the names of these errors, and says that slow_down
// comes with the new interval. The form is that of badCodeJSON.
const (
	loginErrorJSON = `{"error":"{error}","error_description":"See the documentation.","error_uri":"https://docs.github.com"}`
	slowDownJSON   = `{"error":"slow_down","error_description":"Too many requests.","error_uri":"https://docs.github.com","interval":{interval}}`
)

// userTokenTime is how long a user token from a login is valid.
const userTokenTime = 8 * time.Hour

// Issue is an issue in the stand-in. It is open if ClosedAt is zero.
type Issue struct {
	Number   int
	ClosedAt time.Time
	Labels   []string
	Body     string
	// UpdatedAt is also the update time of the issue's comments. If it is zero,
	// the lists use the time of the request.
	UpdatedAt time.Time
	Comments  []string
	// Unlisted hides the issue from the list, but not its comments.
	Unlisted bool
	// Missing is the status of the response when a client asks for the issue by
	// its number, for example 404. If it is zero, the response has the issue.
	Missing int
}

// Repo is a watched repo in the stand-in.
type Repo struct {
	Name   string // owner/repo
	Labels []string
	Issues []Issue
}

// Server stands in for both api.github.com and github.com.
type Server struct {
	URL string
	Key *rsa.PrivateKey

	t    *testing.T
	stop func()

	mu       sync.Mutex
	now      func() time.Time
	user     string
	members  map[string]string    // membership state by login
	tokens   map[string]string    // login by user token
	foreign  map[string]string    // the same for tokens of other apps
	expiries map[string]time.Time // of user tokens that expire
	refresh  map[string]string    // user token by refresh token
	device   *device              // the last login with the device flow
	answers  []string             // see SetDeviceAnswers
	userNow  func() time.Time
	codes    map[string]url.Values
	issued   []string // every token, and the codes that were exchanged for one
	current  string   // installation token
	expiry   time.Time
	requests map[string]int
	repos    []Repo
	pageSize int
	replace  func(w http.ResponseWriter, r *http.Request) bool
}

// device is a login with the device flow.
type device struct {
	code     string
	interval time.Duration
	lastPoll time.Time
}

// Start runs the server until the test ends.
func Start(t *testing.T) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Key:      key,
		t:        t,
		now:      time.Now,
		members:  map[string]string{},
		tokens:   map[string]string{},
		foreign:  map[string]string{},
		expiries: map[string]time.Time{},
		refresh:  map[string]string{},
		userNow:  time.Now,
		codes:    map[string]url.Values{},
		requests: map[string]int{},
		pageSize: 100,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/"+Org+"/installation", s.api(s.installation))
	mux.HandleFunc("POST /app/installations/1/access_tokens", s.api(s.installationToken))
	mux.HandleFunc("GET /orgs/"+Org+"/teams/"+Team+"/memberships/{login}", s.api(s.membership))
	mux.HandleFunc("GET /orgs/"+Org+"/teams/{team}", s.api(s.team))
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues", s.api(s.list))
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/comments", s.api(s.list))
	mux.HandleFunc("GET /repositories/{id}/issues", s.api(s.list))
	mux.HandleFunc("GET /repositories/{id}/issues/comments", s.api(s.list))
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", s.api(s.getIssue))
	mux.HandleFunc("GET /repos/{owner}/{repo}/labels/{label}", s.api(s.getLabel))
	mux.HandleFunc("POST /applications/"+ClientID+"/token", s.api(s.checkToken))
	mux.HandleFunc("GET /user", s.api(s.getUser))
	mux.HandleFunc("GET /login/oauth/authorize", s.count(s.authorize))
	mux.HandleFunc("POST /login/oauth/access_token", s.count(s.accessToken))
	mux.HandleFunc("POST /login/device/code", s.count(s.deviceCode))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
		notFound(w)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.URL, s.stop = srv.URL, srv.Close
	return s
}

// Stop makes GitHub unreachable.
func (s *Server) Stop() { s.stop() }

// SetClock replaces the clock for checking app tokens and for the expiry of
// installation tokens.
func (s *Server) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// SetUserClock replaces the clock for the device flow and for the expiry of user
// tokens.
func (s *Server) SetUserClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userNow = now
}

// SetDeviceAnswers sets the errors that a login with the device flow gets, one
// for each poll. After them, the user from SetUser is logged in.
func (s *Server) SetDeviceAnswers(errors ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = errors
}

// RevokeUserTokens invalidates all user tokens and refresh tokens.
func (s *Server) RevokeUserTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.tokens)
	clear(s.refresh)
}

// SetUser says who is logged in to GitHub in the browser. If
// login is empty, the user declines to authorize the app.
func (s *Server) SetUser(login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user = login
}

// SetMembership sets a user's state in the team; an empty state removes the
// user.
func (s *Server) SetMembership(login, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.members[login] = state
}

// SetRepos replaces the repos and their issues.
func (s *Server) SetRepos(repos ...Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos = repos
}

// SetPageSize makes the pages of a list shorter than the client has asked for.
func (s *Server) SetPageSize(size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageSize = size
}

// Replace sets a function that can answer REST requests instead of the server.
// The function returns true if it has answered the request. Nil removes it.
func (s *Server) Replace(handler func(w http.ResponseWriter, r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replace = handler
}

// NewToken returns a user token from our app or from another one.
func (s *Server) NewToken(login string, ours bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.issue("ghu_")
	if ours {
		s.tokens[token] = login
	} else {
		s.foreign[token] = login
	}
	return token
}

// RevokeInstallationToken invalidates the current token before its expiry.
func (s *Server) RevokeInstallationToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = ""
}

// Requests returns how many requests the server got for an endpoint, given as
// the last element of its path, or as "memberships".
func (s *Server) Requests(endpoint string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[endpoint]
}

// Secrets returns the client secret and all codes and tokens from this server.
// None of them may appear in a log.
func (s *Server) Secrets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(slices.Collect(maps.Keys(s.codes)), append(s.issued, ClientSecret)...)
}

// issue returns a new secret. The caller holds the lock.
func (s *Server) issue(prefix string) string {
	secret := prefix + rand.Text()
	s.issued = append(s.issued, secret)
	return secret
}

// count wraps a handler to count its requests and to hold the lock.
func (s *Server) count(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		endpoint := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if r.PathValue("login") != "" {
			endpoint = "memberships"
		}
		s.requests[endpoint]++
		handler(w, r)
	}
}

// api also checks the headers that GitHub recommends for its REST API.
func (s *Server) api(handler http.HandlerFunc) http.HandlerFunc {
	return s.count(func(w http.ResponseWriter, r *http.Request) {
		for header, want := range map[string]string{
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": "2026-03-10",
			"User-Agent":           "logbox",
		} {
			if got := r.Header.Get(header); got != want {
				s.t.Errorf("%s: got %s %q, want %q", r.URL.Path, header, got, want)
			}
		}
		if s.replace != nil && s.replace(w, r) {
			return
		}
		handler(w, r)
	})
}

func (s *Server) installation(w http.ResponseWriter, r *http.Request) {
	if s.checkJWT(w, r) {
		respond(w, http.StatusOK, installationJSON, "org", Org, "client", ClientID)
	}
}

func (s *Server) installationToken(w http.ResponseWriter, r *http.Request) {
	if s.checkJWT(w, r) {
		s.current = s.issue("ghs_")
		s.expiry = s.now().Add(time.Hour)
		respond(w, http.StatusCreated, tokenJSON, "token", s.current, "expires", s.expiry.UTC().Format(time.RFC3339))
	}
}

// checkJWT verifies the signature and claims of the app's token.
func (s *Server) checkJWT(w http.ResponseWriter, r *http.Request) bool {
	problem := func() string {
		parts := strings.Split(bearer(r), ".")
		if len(parts) != 3 {
			return "not a JWT"
		}
		var decoded [3][]byte
		for i, part := range parts {
			var err error
			if decoded[i], err = base64.RawURLEncoding.DecodeString(part); err != nil {
				return err.Error()
			}
		}
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&s.Key.PublicKey, crypto.SHA256, sum[:], decoded[2]); err != nil {
			return err.Error()
		}
		var header struct{ Alg string }
		var claims struct {
			Iss      string
			Iat, Exp int64
		}
		if json.Unmarshal(decoded[0], &header) != nil || json.Unmarshal(decoded[1], &claims) != nil {
			return "invalid JSON"
		}
		now := s.now().Unix()
		if header.Alg != "RS256" || claims.Iss != ClientID || claims.Iat > now-30 ||
			claims.Exp <= now || claims.Exp > now+600 {
			return "wrong header or claims: " + string(decoded[0]) + string(decoded[1])
		}
		return ""
	}()
	if problem != "" {
		s.t.Errorf("%s: bad app token: %s", r.URL.Path, problem)
		unauthorized(w)
	}
	return problem == ""
}

func (s *Server) checkInstallationToken(w http.ResponseWriter, r *http.Request) bool {
	token := bearer(r)
	valid := token != "" && token == s.current && s.now().Before(s.expiry)
	if !valid {
		unauthorized(w)
	}
	return valid
}

func (s *Server) team(w http.ResponseWriter, r *http.Request) {
	if !s.checkInstallationToken(w, r) {
		return
	}
	if r.PathValue("team") != Team {
		notFound(w)
		return
	}
	respond(w, http.StatusOK, teamJSON, "team", Team)
}

func (s *Server) membership(w http.ResponseWriter, r *http.Request) {
	if !s.checkInstallationToken(w, r) {
		return
	}
	login := r.PathValue("login")
	if state := s.members[login]; state != "" {
		respond(w, http.StatusOK, membershipJSON, "login", login, "state", state)
		return
	}
	notFound(w)
}

// repo returns the repo from the request's path. GitHub's links to other pages
// have an ID instead of the name.
func (s *Server) repo(w http.ResponseWriter, r *http.Request) *Repo {
	if !s.checkInstallationToken(w, r) {
		return nil
	}
	for i := range s.repos {
		if s.repos[i].Name == r.PathValue("owner")+"/"+r.PathValue("repo") || strconv.Itoa(i) == r.PathValue("id") {
			return &s.repos[i]
		}
	}
	notFound(w)
	return nil
}

// list returns a page of issues or comments.
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	repo := s.repo(w, r)
	if repo == nil {
		return
	}
	comments := strings.HasSuffix(r.URL.Path, "/comments")
	query := r.URL.Query()
	page := 1
	if query.Has("page") {
		page, _ = strconv.Atoi(query.Get("page"))
	}
	since, err := time.Parse("2006-01-02T15:04:05Z", query.Get("since"))
	want := url.Values{"since": query["since"], "sort": {"created"}, "direction": {"asc"}, "per_page": {"100"}}
	if !comments {
		want.Set("state", "all")
	}
	if query.Has("page") {
		want["page"] = query["page"]
	}
	if err != nil || query.Encode() != want.Encode() {
		s.t.Errorf("%s: got query %q, want %q", r.URL.Path, query.Encode(), want.Encode())
	}

	var items []string
	for _, issue := range repo.Issues {
		if issue.UpdatedAt.IsZero() {
			issue.UpdatedAt = s.now()
		}
		if !issue.UpdatedAt.After(since) {
			continue
		}
		if comments {
			for _, comment := range issue.Comments {
				items = append(items, fill(commentJSON, "repo", repo.Name, "number", strconv.Itoa(issue.Number),
					"updated", issue.UpdatedAt.UTC().Format(time.RFC3339), "body", quote(comment)))
			}
		} else if !issue.Unlisted {
			items = append(items, issue.json(repo.Name))
		}
	}
	start, end := min((page-1)*s.pageSize, len(items)), min(page*s.pageSize, len(items))
	if end < len(items) {
		path := "/repositories/" + strconv.Itoa(slices.IndexFunc(s.repos, func(other Repo) bool { return other.Name == repo.Name })) + "/issues"
		if comments {
			path += "/comments"
		}
		link := func(page int, rel string) string {
			query.Set("page", strconv.Itoa(page))
			return "<" + s.URL + path + "?" + query.Encode() + `>; rel="` + rel + `"`
		}
		w.Header().Set("Link", link(1, "first")+", "+link(page+1, "next")+", "+link((len(items)-1)/s.pageSize+1, "last"))
	}
	respond(w, http.StatusOK, "["+strings.Join(items[start:end], ",")+"]")
}

func (s *Server) getIssue(w http.ResponseWriter, r *http.Request) {
	repo := s.repo(w, r)
	if repo == nil {
		return
	}
	for _, issue := range repo.Issues {
		if strconv.Itoa(issue.Number) != r.PathValue("number") {
			continue
		}
		if issue.Missing != 0 {
			respond(w, issue.Missing, `{"message":"missing"}`)
			return
		}
		respond(w, http.StatusOK, issue.json(repo.Name))
		return
	}
	notFound(w)
}

func (i Issue) json(repo string) string {
	state, closed := "open", "null"
	if !i.ClosedAt.IsZero() {
		state, closed = "closed", quote(i.ClosedAt.UTC().Format(time.RFC3339))
	}
	var labels []string
	for _, label := range i.Labels {
		labels = append(labels, fill(labelJSON, "repo", repo, "label", label))
	}
	return fill(issueJSON, "repo", repo, "number", strconv.Itoa(i.Number), "state", state, "closed", closed,
		"updated", i.UpdatedAt.UTC().Format(time.RFC3339), "labels", strings.Join(labels, ","), "body", quote(i.Body))
}

func (s *Server) getLabel(w http.ResponseWriter, r *http.Request) {
	repo := s.repo(w, r)
	if repo == nil {
		return
	}
	if !slices.Contains(repo.Labels, r.PathValue("label")) {
		notFound(w)
		return
	}
	respond(w, http.StatusOK, labelJSON, "repo", repo.Name, "label", r.PathValue("label"))
}

func (s *Server) checkToken(w http.ResponseWriter, r *http.Request) {
	if id, secret, _ := r.BasicAuth(); id != ClientID || secret != ClientSecret {
		s.t.Errorf("wrong basic authentication for user %q", id)
		unauthorized(w)
		return
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.t.Error(err)
	}
	expiry, expires := s.expiries[body.AccessToken]
	if login := s.tokens[body.AccessToken]; login != "" && (!expires || s.userNow().Before(expiry)) {
		respond(w, http.StatusOK, checkJSON, "token", body.AccessToken, "client", ClientID, "login", login)
		return
	}
	notFound(w)
}

// getUser accepts every user token, whichever app it is from, as GitHub does.
func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	login := s.tokens[bearer(r)] + s.foreign[bearer(r)]
	if login == "" {
		unauthorized(w)
		return
	}
	respond(w, http.StatusOK, userJSON, "login", login)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("client_id") != ClientID || query.Get("code_challenge_method") != "S256" ||
		len(query.Get("code_challenge")) != 43 || len(query.Get("state")) < 22 {
		s.t.Errorf("bad authorization request %q", r.URL.RawQuery)
	}
	answer := url.Values{"state": {query.Get("state")}}
	if s.user == "" {
		answer.Set("error", "access_denied")
		answer.Set("error_description", "The user has denied your application access.")
	} else {
		code := rand.Text()
		s.codes[code] = query
		answer.Set("code", code)
	}
	http.Redirect(w, r, query.Get("redirect_uri")+"?"+answer.Encode(), http.StatusFound)
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		s.t.Errorf("URL contains parameters: %q", r.URL.RawQuery)
	}
	if got := r.Header.Get("Accept"); got != "application/json" {
		s.t.Errorf("got Accept %q", got)
	}
	switch r.PostFormValue("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		s.pollDevice(w, r)
		return
	case "refresh_token":
		s.refreshToken(w, r)
		return
	}
	if r.PostFormValue("client_id") != ClientID || r.PostFormValue("client_secret") != ClientSecret {
		s.t.Error("wrong client credentials in the code exchange")
	}
	code := r.PostFormValue("code")
	request := s.codes[code]
	if request == nil {
		respond(w, http.StatusOK, badCodeJSON)
		return
	}
	delete(s.codes, code) // GitHub accepts a code only once
	s.issued = append(s.issued, code)
	challenge := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(challenge[:]) != request.Get("code_challenge") {
		s.t.Error("the PKCE verifier doesn't match the challenge")
	}
	if got, want := r.PostFormValue("redirect_uri"), request.Get("redirect_uri"); got != want {
		s.t.Errorf("got redirect_uri %q, want %q", got, want)
	}
	s.newUserToken(w, s.user)
}

// newUserToken sends a new pair of tokens.
func (s *Server) newUserToken(w http.ResponseWriter, login string) {
	token, refresh := s.issue("ghu_"), s.issue("ghr_")
	s.tokens[token] = login
	s.expiries[token] = s.userNow().Add(userTokenTime)
	s.refresh[refresh] = token
	respond(w, http.StatusOK, accessTokenJSON, "token", token, "refresh", refresh)
}

func (s *Server) deviceCode(w http.ResponseWriter, r *http.Request) {
	s.checkPublicForm(r, "client_id")
	s.device = &device{code: s.issue(""), interval: 5 * time.Second, lastPoll: s.userNow()}
	respond(w, http.StatusOK, deviceJSON, "code", s.device.code)
}

// pollDevice answers a client that waits for the user to enter the code.
func (s *Server) pollDevice(w http.ResponseWriter, r *http.Request) {
	s.checkPublicForm(r, "client_id", "device_code", "grant_type")
	if s.device == nil || r.PostFormValue("device_code") != s.device.code {
		s.t.Error("poll with an unknown device code")
		respond(w, http.StatusOK, loginErrorJSON, "error", "incorrect_device_code")
		return
	}
	now := s.userNow()
	if since := now.Sub(s.device.lastPoll); since < s.device.interval {
		s.t.Errorf("poll after %v, but the interval is %v", since, s.device.interval)
	}
	s.device.lastPoll = now
	if len(s.answers) == 0 {
		s.device = nil // GitHub accepts a device code only once
		s.newUserToken(w, s.user)
		return
	}
	answer := s.answers[0]
	s.answers = s.answers[1:]
	if answer == "slow_down" {
		s.device.interval += 5 * time.Second
		respond(w, http.StatusOK, slowDownJSON, "interval", strconv.Itoa(int(s.device.interval.Seconds())))
		return
	}
	respond(w, http.StatusOK, loginErrorJSON, "error", answer)
}

// refreshToken replaces a pair of tokens with a new one.
func (s *Server) refreshToken(w http.ResponseWriter, r *http.Request) {
	s.checkPublicForm(r, "client_id", "grant_type", "refresh_token")
	refresh := r.PostFormValue("refresh_token")
	token := s.refresh[refresh]
	if token == "" {
		respond(w, http.StatusOK, loginErrorJSON, "error", "bad_refresh_token")
		return
	}
	login := s.tokens[token]
	delete(s.refresh, refresh)
	delete(s.tokens, token)
	s.newUserToken(w, login)
}

// checkPublicForm checks a request from a client that doesn't have the client
// secret. The form must have exactly the given fields, which have to be sorted.
func (s *Server) checkPublicForm(r *http.Request, fields ...string) {
	id := r.PostFormValue("client_id") // also parses the form
	got := slices.Sorted(maps.Keys(r.PostForm))
	if id != ClientID || !slices.Equal(got, fields) || r.URL.RawQuery != "" || r.Header.Get("Accept") != "application/json" {
		s.t.Errorf("%s: got client ID %q, form fields %q, query %q and Accept %q, want %q, %q, no query and application/json",
			r.URL.Path, id, got, r.URL.RawQuery, r.Header.Get("Accept"), ClientID, fields)
	}
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

// quote returns text as a JSON string.
func quote(text string) string {
	quoted, _ := json.Marshal(text) // can't fail for a string
	return string(quoted)
}

// fill replaces each name in braces with the value that follows it in
// replacements.
func fill(template string, replacements ...string) string {
	for pair := range slices.Chunk(replacements, 2) {
		template = strings.ReplaceAll(template, "{"+pair[0]+"}", pair[1])
	}
	return template
}

// respond sends template after filling it.
func respond(w http.ResponseWriter, status int, template string, replacements ...string) {
	template = fill(template, replacements...)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, template)
}

// notFound and unauthorized send errors. GitHub's documentation gives only the
// status codes for them, so the bodies don't come from there.
func notFound(w http.ResponseWriter) {
	respond(w, http.StatusNotFound, `{"message":"Not Found","status":"404"}`)
}

func unauthorized(w http.ResponseWriter) {
	respond(w, http.StatusUnauthorized, `{"message":"Bad credentials","status":"401"}`)
}
