// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
)

const (
	sessionTime = 8 * time.Hour
	// loginTime is how long a user may take to log in on GitHub.
	loginTime = 10 * time.Minute

	callbackPath = "/auth/callback"
)

// cookieContent is what logbox stores in the browser. A session cookie has the
// Login; a login cookie has the UUID and the Verifier.
type cookieContent struct {
	Expires time.Time `json:"expires"`
	Login   string    `json:"login,omitempty"`
	// UUID is the upload to return to after the login.
	UUID string `json:"uuid,omitempty"`
	// Verifier is the PKCE code verifier.
	Verifier string `json:"verifier,omitempty"`
}

func (s *Server) sessionCookie() string { return s.cookiePrefix + "logbox-session" }

// loginCookie returns the name of the cookie for one login. Each login has its
// own cookie, so that logins in several tabs don't interfere.
func (s *Server) loginCookie(state string) string { return s.cookiePrefix + "logbox-login-" + state }

func (s *Server) setCookie(w http.ResponseWriter, name string, content cookieContent, lifetime time.Duration) error {
	content.Expires = s.now().Add(lifetime)
	data, err := json.Marshal(content)
	if err != nil {
		return err
	}
	value := base64.RawURLEncoding.EncodeToString(data)
	value += "." + base64.RawURLEncoding.EncodeToString(s.cookieMAC(name, value))
	s.writeCookie(w, name, value, int(lifetime.Seconds()))
	return nil
}

func (s *Server) deleteCookie(w http.ResponseWriter, name string) { s.writeCookie(w, name, "", -1) }

func (s *Server) writeCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   s.cookiePrefix != "",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// readCookie returns the content of a cookie, or false if it is missing, expired
// or not from setCookie.
func (s *Server) readCookie(r *http.Request, name string) (cookieContent, bool) {
	var content cookieContent
	cookie, err := r.Cookie(name)
	if err != nil {
		return content, false
	}
	value, encodedMAC, _ := strings.Cut(cookie.Value, ".")
	mac, err := base64.RawURLEncoding.DecodeString(encodedMAC)
	if err != nil || !hmac.Equal(mac, s.cookieMAC(name, value)) {
		return content, false
	}
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || json.Unmarshal(data, &content) != nil {
		return content, false
	}
	return content, s.now().Before(content.Expires)
}

// cookieMAC returns the signature of a cookie. It covers the name too. Otherwise
// a session cookie could be used as a login cookie, or the cookie of one login
// for another.
func (s *Server) cookieMAC(name, value string) []byte {
	mac := hmac.New(sha256.New, s.cfg.CookieKey)
	mac.Write([]byte(name + "=" + value))
	return mac.Sum(nil)
}

// authenticate returns the login name of the client's GitHub user. If it can't,
// it answers the request itself and returns false. A client that didn't send an
// Authorization header is then redirected to GitHub's login page.
//
// A token from the client counts as a failed login at first. If it is valid,
// authenticate also returns the window with that count. The caller then passes the
// window to giveBack, unless the user turns out to be outside the team.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, id string) (string, *window, bool) {
	if header := r.Header.Get("Authorization"); header != "" {
		scheme, token, _ := strings.Cut(header, " ")
		if !strings.EqualFold(scheme, "Bearer") || token == "" {
			refuseToken(w)
			return "", nil, false
		}
		attempt, ok := s.countLogin(w, r)
		if !ok {
			return "", nil, false
		}
		login, err := s.github.CheckToken(context.WithoutCancel(r.Context()), token)
		switch {
		case errors.Is(err, github.ErrInvalidToken):
			refuseToken(w)
		case err != nil:
			s.failedLogins.giveBack(attempt)
			s.log.Error("can't check a token", "uuid", id, "error", err)
			http.Error(w, "can't check your token with GitHub, try again later", http.StatusBadGateway)
		}
		return login, attempt, err == nil
	}

	if session, ok := s.readCookie(r, s.sessionCookie()); ok {
		return session.Login, nil, true
	}

	state, verifier := rand.Text(), rand.Text()+rand.Text() // PKCE needs at least 43 characters
	if err := s.setCookie(w, s.loginCookie(state), cookieContent{UUID: id, Verifier: verifier}, loginTime); err != nil {
		s.log.Error("can't create a cookie", "error", err)
		http.Error(w, "internal error, try again later", http.StatusInternalServerError)
		return "", nil, false
	}
	http.Redirect(w, r, s.github.AuthorizeURL(s.cfg.PublicURL+callbackPath, state, verifier), http.StatusFound)
	return "", nil, false
}

func refuseToken(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "not a valid bearer token, use a user token from logbox's own GitHub App", http.StatusUnauthorized)
}

// countLogin counts a login as failed, or refuses the request and returns false if
// the client has had too many failed logins. Call it before asking GitHub, because
// parallel requests could otherwise exceed the limit. If GitHub then doesn't refuse
// the login, pass the window to giveBack.
//
// The request to GitHub must continue if the client disconnects. Otherwise the
// caller wouldn't learn that the login failed, and would give the window back.
func (s *Server) countLogin(w http.ResponseWriter, r *http.Request) (*window, bool) {
	attempt, wait := s.failedLogins.allow(clientAddr(r, s.cfg.TrustedProxies))
	if wait > 0 {
		refuseTooMany(w, wait, "too many failed logins from your address, open the link to the upload again in an hour")
		return nil, false
	}
	return attempt, true
}

// callback completes a login. GitHub redirects the browser to it.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	cookieName := s.loginCookie(query.Get("state"))
	pending, ok := s.readCookie(r, cookieName)
	if !ok {
		http.Error(w, "this login is unknown or too old, open the link to the upload again", http.StatusBadRequest)
		return
	}
	s.deleteCookie(w, cookieName)
	code := query.Get("code")
	if code == "" {
		http.Error(w, "GitHub login was cancelled or refused, open the link to the upload to try again", http.StatusForbidden)
		return
	}
	attempt, ok := s.countLogin(w, r)
	if !ok {
		return
	}
	login, err := s.github.Login(context.WithoutCancel(r.Context()), code, s.cfg.PublicURL+callbackPath, pending.Verifier)
	if !errors.Is(err, github.ErrLoginRefused) {
		s.failedLogins.giveBack(attempt)
	}
	if err == nil {
		err = s.setCookie(w, s.sessionCookie(), cookieContent{Login: login}, sessionTime)
	}
	if err != nil {
		s.log.Error("login failed", "error", err)
		http.Error(w, "GitHub login failed, open the link to the upload to try again", http.StatusBadGateway)
		return
	}
	// The UUID was valid when authenticate signed it.
	http.Redirect(w, r, s.cfg.PublicURL+"/"+pending.UUID, http.StatusFound)
}

// clientID tells the command-line client which GitHub App to use for the login.
func (s *Server) clientID(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"client_id": s.github.ClientID()})
}

// validUUID accepts only the form that upload returns.
func validUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}
