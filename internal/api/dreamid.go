package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	dreamIDProvider      = "https://id.swag.best"
	dreamIDClient        = "swagcore"
	dreamIDOrigin        = "https://core.swag.best"
	dreamIDCallback      = dreamIDOrigin + "/auth/dreamid/callback"
	dreamIDStateCookie   = "__Host-swagcore-sso-state"
	dreamIDSessionCookie = "__Host-swagcore-sso"
	dreamIDStateTTL      = 10 * time.Minute
	dreamIDSessionTTL    = 12 * time.Hour
)

type dreamIDPending struct {
	verifier string
	expires  time.Time
}
type dreamIDAuth struct {
	secret   string
	adminID  int64
	provider string
	client   *http.Client
	mu       sync.Mutex
	pending  map[string]dreamIDPending
	sessions map[string]time.Time
}

func newDreamIDAuth() *dreamIDAuth {
	id, err := strconv.ParseInt(os.Getenv("DREAMID_ADMIN_USER_ID"), 10, 64)
	secret := os.Getenv("DREAMID_CLIENT_SECRET")
	if err != nil || id <= 0 || len(secret) < 32 {
		return nil
	}
	return &dreamIDAuth{secret: secret, adminID: id, provider: dreamIDProvider, client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, pending: map[string]dreamIDPending{}, sessions: map[string]time.Time{}}
}
func dreamIDRandom() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func dreamIDCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: age})
}
func dreamIDHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}
func (a *dreamIDAuth) prune(now time.Time) {
	for k, p := range a.pending {
		if !now.Before(p.expires) {
			delete(a.pending, k)
		}
	}
	for k, t := range a.sessions {
		if !now.Before(t) {
			delete(a.sessions, k)
		}
	}
}
func (s *Server) handleDreamIDStart(w http.ResponseWriter, r *http.Request) {
	dreamIDHeaders(w)
	a := s.dreamID
	if a == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", 405)
		return
	}
	state, e1 := dreamIDRandom()
	verifier, e2 := dreamIDRandom()
	if e1 != nil || e2 != nil {
		http.Error(w, "SSO unavailable", 503)
		return
	}
	a.mu.Lock()
	a.prune(time.Now())
	if len(a.pending) >= 1024 {
		a.mu.Unlock()
		http.Error(w, "SSO busy", 503)
		return
	}
	a.pending[state] = dreamIDPending{verifier, time.Now().Add(dreamIDStateTTL)}
	a.mu.Unlock()
	dreamIDCookie(w, dreamIDStateCookie, state, int(dreamIDStateTTL.Seconds()))
	hash := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {dreamIDClient}, "redirect_uri": {dreamIDCallback}, "state": {state}, "response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}}
	http.Redirect(w, r, a.provider+"/sso?"+q.Encode(), http.StatusSeeOther)
}
func (s *Server) handleDreamIDCallback(w http.ResponseWriter, r *http.Request) {
	dreamIDHeaders(w)
	a := s.dreamID
	if a == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", 405)
		return
	}
	fail := func() { http.Redirect(w, r, "/login?err=sso", http.StatusSeeOther) }
	state, code := r.URL.Query().Get("state"), r.URL.Query().Get("code")
	c, err := r.Cookie(dreamIDStateCookie)
	dreamIDCookie(w, dreamIDStateCookie, "", -1)
	if err != nil || len(state) != 43 || !subtleConstEq(c.Value, state) {
		fail()
		return
	}
	a.mu.Lock()
	p, ok := a.pending[state]
	delete(a.pending, state)
	a.mu.Unlock()
	if !ok || !time.Now().Before(p.expires) || code == "" || len(code) > 1024 || r.URL.Query().Get("error") != "" {
		fail()
		return
	}
	id, err := a.exchange(r, code, p.verifier)
	if err != nil || id != a.adminID {
		fail()
		return
	}
	session, err := dreamIDRandom()
	if err != nil {
		fail()
		return
	}
	a.mu.Lock()
	a.prune(time.Now())
	if old, e := r.Cookie(dreamIDSessionCookie); e == nil {
		delete(a.sessions, old.Value)
	}
	if len(a.sessions) >= 128 {
		a.mu.Unlock()
		fail()
		return
	}
	a.sessions[session] = time.Now().Add(dreamIDSessionTTL)
	a.mu.Unlock()
	dreamIDCookie(w, dreamIDSessionCookie, session, int(dreamIDSessionTTL.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
func (a *dreamIDAuth) exchange(r *http.Request, code, verifier string) (int64, error) {
	body, err := json.Marshal(map[string]string{"grant_type": "authorization_code", "code": code, "client_id": dreamIDClient, "client_secret": a.secret, "redirect_uri": dreamIDCallback, "code_verifier": verifier})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, a.provider+"/api/sso/token", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err = a.readJSON(req, &tok); err != nil || tok.AccessToken == "" || tok.TokenType != "Bearer" {
		return 0, errors.New("invalid token response")
	}
	req, err = http.NewRequestWithContext(r.Context(), http.MethodGet, a.provider+"/api/sso/user", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	var user struct {
		ID int64 `json:"id"`
	}
	if err = a.readJSON(req, &user); err != nil || user.ID <= 0 {
		return 0, errors.New("invalid profile")
	}
	return user.ID, nil
}
func (a *dreamIDAuth) readJSON(req *http.Request, dst any) error {
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("DreamID rejected request")
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(b) > 65536 {
		return errors.New("invalid response size")
	}
	return json.Unmarshal(b, dst)
}
func (a *dreamIDAuth) authorized(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if r.Header.Get("Origin") != dreamIDOrigin {
			return false
		}
	}
	c, err := r.Cookie(dreamIDSessionCookie)
	if err != nil || len(c.Value) != 43 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[c.Value]
	if !ok {
		return false
	}
	if !time.Now().Before(exp) {
		delete(a.sessions, c.Value)
		return false
	}
	return true
}
func (a *dreamIDAuth) logout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if c, e := r.Cookie(dreamIDSessionCookie); e == nil {
		delete(a.sessions, c.Value)
	}
	if c, e := r.Cookie(dreamIDStateCookie); e == nil {
		delete(a.pending, c.Value)
	}
	a.mu.Unlock()
	dreamIDCookie(w, dreamIDSessionCookie, "", -1)
	dreamIDCookie(w, dreamIDStateCookie, "", -1)
}
