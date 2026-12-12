package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDreamIDCallback(t *testing.T) {
	for _, tc := range []struct {
		name, profile     string
		mismatch, allowed bool
	}{{"owner", "7", false, true}, {"other account", "8", false, false}, {"wrong state", "7", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			exchanged := 0
			p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/sso/token":
					exchanged++
					w.Write([]byte("{\"access_token\":\"test\",\"token_type\":\"Bearer\"}"))
				case "/api/sso/user":
					w.Write([]byte("{\"id\":" + tc.profile + "}"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer p.Close()
			a := &dreamIDAuth{secret: strings.Repeat("x", 32), adminID: 7, provider: p.URL, client: p.Client(), pending: map[string]dreamIDPending{}, sessions: map[string]time.Time{}}
			s := &Server{dreamID: a}
			start := httptest.NewRecorder()
			s.handleDreamIDStart(start, httptest.NewRequest("GET", dreamIDOrigin+"/auth/dreamid", nil))
			loc, _ := url.Parse(start.Header().Get("Location"))
			state := loc.Query().Get("state")
			if loc.Query().Get("code_challenge_method") != "S256" || loc.Query().Get("redirect_uri") != dreamIDCallback {
				t.Fatal("missing PKCE or fixed callback")
			}
			cookie := start.Result().Cookies()[0]
			if !cookie.Secure || !cookie.HttpOnly {
				t.Fatal("unsafe cookie")
			}
			if tc.mismatch {
				state = strings.Repeat("z", 43)
			}
			cb := httptest.NewRequest("GET", dreamIDCallback+"?code=test&state="+state, nil)
			cb.AddCookie(cookie)
			out := httptest.NewRecorder()
			s.handleDreamIDCallback(out, cb)
			var session *http.Cookie
			for _, c := range out.Result().Cookies() {
				if c.Name == dreamIDSessionCookie && c.MaxAge > 0 {
					session = c
				}
			}
			if (session != nil) != tc.allowed {
				t.Fatal("incorrect authorization")
			}
			if tc.mismatch && exchanged != 0 {
				t.Fatal("state mismatch reached token endpoint")
			}
			if session != nil {
				req := httptest.NewRequest("POST", dreamIDOrigin+"/", nil)
				req.AddCookie(session)
				if a.authorized(req) {
					t.Fatal("accepted missing origin")
				}
				req.Header.Set("Origin", dreamIDOrigin)
				if !a.authorized(req) {
					t.Fatal("valid session rejected")
				}
				a.logout(httptest.NewRecorder(), req)
				if a.authorized(req) {
					t.Fatal("logout did not revoke session")
				}
			}
			if !tc.mismatch {
				before := exchanged
				s.handleDreamIDCallback(httptest.NewRecorder(), cb)
				if exchanged != before {
					t.Fatal("state reused")
				}
			}
		})
	}
}
