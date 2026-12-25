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
	accessTokenJSON  = `{"access_token":"{token}","expires_in":28800,"refresh_token":"ghr_test","refresh_token_expires_in":15897600,"scope":"","token_type":"bearer"}`
	badCodeJSON      = `{"error":"bad_verification_code","error_description":"The code passed is incorrect or expired.","error_uri":"/apps/managing-oauth-apps/troubleshooting-oauth-app-access-token-request-errors/#bad-verification-code"}`
)

// Server stands in for both api.github.com and github.com.
type Server struct {
	URL string
	Key *rsa.PrivateKey

	t    *testing.T
	stop func()

	mu       sync.Mutex
	now      func() time.Time
	user     string
	members  map[string]string // membership state by login
	tokens   map[string]string // login by user token
	foreign  map[string]string // the same for tokens of other apps
	codes    map[string]url.Values
	issued   []string // every token, and the codes that were exchanged for one
	current  string   // installation token
	expiry   time.Time
	requests map[string]int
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
		codes:    map[string]url.Values{},
		requests: map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/"+Org+"/installation", s.api(s.installation))
	mux.HandleFunc("POST /app/installations/1/access_tokens", s.api(s.installationToken))
	mux.HandleFunc("GET /orgs/"+Org+"/teams/"+Team+"/memberships/{login}", s.api(s.membership))
	mux.HandleFunc("GET /orgs/"+Org+"/teams/{team}", s.api(s.team))
	mux.HandleFunc("POST /applications/"+ClientID+"/token", s.api(s.checkToken))
	mux.HandleFunc("GET /user", s.api(s.getUser))
	mux.HandleFunc("GET /login/oauth/authorize", s.count(s.authorize))
	mux.HandleFunc("POST /login/oauth/access_token", s.count(s.accessToken))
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
	if login := s.tokens[body.AccessToken]; login != "" {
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
	token := s.issue("ghu_")
	s.tokens[token] = s.user
	respond(w, http.StatusOK, accessTokenJSON, "token", token)
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

// respond sends template after replacing each name in braces with the value
// that follows it in replacements.
func respond(w http.ResponseWriter, status int, template string, replacements ...string) {
	for pair := range slices.Chunk(replacements, 2) {
		template = strings.ReplaceAll(template, "{"+pair[0]+"}", pair[1])
	}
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
