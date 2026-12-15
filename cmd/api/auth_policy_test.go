package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/oidc"
	"github.com/dlambert-xbp/flowscope/internal/sessionsign"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/ssopolicy"
)

// The sign-in policy at /auth/login and /auth/callback: who gets a
// session, with which scope, and what a refused login leaves behind.
// The identity provider is replaced by stubProvider (authDeps.
// newProvider); reading the claims out of a real signed ID token is
// covered in internal/oidc, and the decision itself in
// internal/ssopolicy.

// fakeOIDCStore is an in-memory settings.OIDCStore.
type fakeOIDCStore struct {
	mu  sync.Mutex // guards cfg
	cfg settings.OIDCConfig
}

func (s *fakeOIDCStore) Get(context.Context) (*settings.OIDCConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg
	return &c, nil
}

func (s *fakeOIDCStore) Set(_ context.Context, c settings.OIDCConfig, _ string) error {
	if err := settings.NormalizeOIDC(&c); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	return nil
}

// stubProvider stands in for the identity provider: Exchange returns
// the claims a verified ID token would have carried.
type stubProvider struct {
	claims       *oidc.Claims
	err          error
	exchanges    int
	gotCode      string
	gotVerifier  string
	loginURLBase string
}

func (p *stubProvider) LoginURL(state, _ string) string {
	return p.loginURLBase + "?state=" + state
}

func (p *stubProvider) Exchange(_ context.Context, code, verifier string) (*oidc.Claims, error) {
	p.exchanges++
	p.gotCode, p.gotVerifier = code, verifier
	if p.err != nil {
		return nil, p.err
	}
	return p.claims, nil
}

type policyRig struct {
	h      *handlers
	signer *sessionsign.Signer
	store  *fakeOIDCStore
	prov   *stubProvider
	// built counts how often the handlers asked for a provider.
	built int
}

func enabledOIDC(mut func(*settings.OIDCConfig)) settings.OIDCConfig {
	verified := true
	c := settings.OIDCConfig{
		Enabled:              true,
		Issuer:               "https://idp.example.com",
		ClientID:             "client-1",
		RedirectURI:          "https://flowscope.example.com/auth/callback",
		Scopes:               "openid email profile",
		AllowedDomains:       []string{"example.com"},
		DefaultScope:         "read",
		AdminEmails:          []string{"root@example.com"},
		RequireEmailVerified: &verified,
	}
	if mut != nil {
		mut(&c)
	}
	return c
}

func newPolicyRig(t *testing.T, cfg settings.OIDCConfig, claims *oidc.Claims) *policyRig {
	t.Helper()
	s, err := sessionsign.New("0123456789abcdef-pad-pad-pad-pad")
	if err != nil {
		t.Fatalf("sessionsign.New: %v", err)
	}
	rig := &policyRig{
		signer: s,
		store:  &fakeOIDCStore{cfg: cfg},
		prov:   &stubProvider{claims: claims, loginURLBase: "https://idp.example.com/authorize"},
	}
	rig.h = &handlers{auth: authDeps{
		signer: s,
		store:  rig.store,
		newProvider: func(context.Context, *oidcRuntimeConfig) (oidcProvider, error) {
			rig.built++
			return rig.prov, nil
		},
	}}
	return rig
}

// callback runs /auth/callback as the provider's redirect back would:
// matching state in the query and in the cookie.
func (rig *policyRig) callback(extraCookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/auth/callback?code=the-code&state=the-state", nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: "the-state.the-verifier"})
	for _, c := range extraCookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	rig.h.authCallback(w, r)
	return w
}

// setCookies returns the cookies of the given name the response sets.
func setCookies(w *httptest.ResponseRecorder, name string) []*http.Cookie {
	var out []*http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

// mintedSession returns the session the response set, or nil when it
// set none (a cookie that only clears the session does not count).
func mintedSession(t *testing.T, rig *policyRig, w *httptest.ResponseRecorder) *sessionsign.Payload {
	t.Helper()
	for _, c := range setCookies(w, sessionCookieName) {
		if c.Value == "" {
			continue
		}
		p, err := rig.signer.Verify(c.Value)
		if err != nil {
			t.Fatalf("response set a session cookie that does not verify: %v", err)
		}
		return &p
	}
	return nil
}

func cleared(cs []*http.Cookie) bool {
	for _, c := range cs {
		if c.Value == "" && c.MaxAge < 0 {
			return true
		}
	}
	return false
}

// captureLogs routes slog to a buffer for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func rejectedCount(reason ssopolicy.Reason) float64 {
	return testutil.ToFloat64(obs.AuthOIDCRejectedTotal.WithLabelValues(string(reason)))
}

func totalRejected() float64 {
	var n float64
	for _, r := range ssopolicy.Reasons {
		n += rejectedCount(r)
	}
	return n
}

func TestAuthCallback_AllowedLoginGetsThePolicyScope(t *testing.T) {
	cases := []struct {
		name      string
		cfg       settings.OIDCConfig
		claims    oidc.Claims
		wantScope string
	}{
		{"default scope read", enabledOIDC(nil),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true}, "read"},
		{"default scope write", enabledOIDC(func(c *settings.OIDCConfig) { c.DefaultScope = "write" }),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true}, "write"},
		{"default scope admin", enabledOIDC(func(c *settings.OIDCConfig) { c.DefaultScope = "admin" }),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true}, "admin"},
		{"admin email over default read", enabledOIDC(nil),
			oidc.Claims{Sub: "u-2", Email: "Root@Example.com", EmailVerified: true}, "admin"},
		{"google workspace account with allowed hd", enabledOIDC(nil),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true, HD: "example.com"}, "read"},
		{"a stored scope that is not a scope gives read", enabledOIDC(func(c *settings.OIDCConfig) { c.DefaultScope = "" }),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true}, "read"},
		{"unverified email when the config does not require it",
			enabledOIDC(func(c *settings.OIDCConfig) { off := false; c.RequireEmailVerified = &off }),
			oidc.Claims{Sub: "u-1", Email: "alice@example.com"}, "read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims := c.claims
			rig := newPolicyRig(t, c.cfg, &claims)
			before := totalRejected()

			w := rig.callback()

			if w.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302; body=%s", w.Code, w.Body.String())
			}
			if loc := w.Header().Get("Location"); loc != "/" {
				t.Errorf("Location = %q, want /", loc)
			}
			p := mintedSession(t, rig, w)
			if p == nil {
				t.Fatalf("no session cookie set; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
			}
			if p.Scope != c.wantScope {
				t.Errorf("session scope = %q, want %q", p.Scope, c.wantScope)
			}
			if p.Subject != c.claims.Sub || p.Email != c.claims.Email {
				t.Errorf("session = %+v, want sub %q email %q", p, c.claims.Sub, c.claims.Email)
			}
			if !cleared(setCookies(w, stateCookieName)) {
				t.Errorf("state cookie not cleared; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
			}
			if rig.prov.gotCode != "the-code" || rig.prov.gotVerifier != "the-verifier" {
				t.Errorf("exchange got code %q verifier %q", rig.prov.gotCode, rig.prov.gotVerifier)
			}
			if got := totalRejected() - before; got != 0 {
				t.Errorf("an allowed login counted %v rejections", got)
			}
		})
	}
}

func TestAuthCallback_RejectedLogin(t *testing.T) {
	cases := []struct {
		name       string
		cfg        settings.OIDCConfig
		claims     oidc.Claims
		reason     ssopolicy.Reason
		wantDomain string
		// noExchange: refused before the auth-code is spent.
		noExchange bool
	}{
		{name: "no email", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", EmailVerified: true},
			reason: ssopolicy.ReasonNoEmail},
		{name: "email with two @", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "mallory@example.net@example.com", EmailVerified: true},
			reason: ssopolicy.ReasonNoEmail},
		{name: "email_verified absent or false", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "alice@example.com"},
			reason: ssopolicy.ReasonEmailUnverified, wantDomain: "example.com"},
		{name: "unverified admin email", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "root@example.com"},
			reason: ssopolicy.ReasonEmailUnverified, wantDomain: "example.com"},
		{name: "domain not allowed", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "mallory@example.net", EmailVerified: true},
			reason: ssopolicy.ReasonDomainNotAllowed, wantDomain: "example.net"},
		{name: "subdomain of the allowed domain", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "mallory@sub.example.com", EmailVerified: true},
			reason: ssopolicy.ReasonDomainNotAllowed, wantDomain: "sub.example.com"},
		{name: "default scope admin does not widen who gets in",
			cfg:    enabledOIDC(func(c *settings.OIDCConfig) { c.DefaultScope = "admin" }),
			claims: oidc.Claims{Sub: "u-9", Email: "mallory@example.net", EmailVerified: true},
			reason: ssopolicy.ReasonDomainNotAllowed, wantDomain: "example.net"},
		{name: "hd not allowed", cfg: enabledOIDC(nil),
			claims: oidc.Claims{Sub: "u-9", Email: "alice@example.com", EmailVerified: true, HD: "example.net"},
			reason: ssopolicy.ReasonHDNotAllowed, wantDomain: "example.com"},
		{name: "enabled with no allowed domains",
			cfg: enabledOIDC(func(c *settings.OIDCConfig) {
				c.AllowedDomains = nil
				c.AdminEmails = nil
			}),
			claims: oidc.Claims{Sub: "u-9", Email: "alice@example.com", EmailVerified: true},
			reason: ssopolicy.ReasonNoAllowedDomains, noExchange: true},
	}
	covered := map[ssopolicy.Reason]bool{}
	for _, c := range cases {
		covered[c.reason] = true
		t.Run(c.name, func(t *testing.T) {
			claims := c.claims
			rig := newPolicyRig(t, c.cfg, &claims)
			logs := captureLogs(t)
			before := map[ssopolicy.Reason]float64{}
			for _, r := range ssopolicy.Reasons {
				before[r] = rejectedCount(r)
			}
			// An older, still valid admin session in the same browser.
			old := rig.signer.Sign(sessionsign.Payload{
				ID: "old", Subject: "u-9", Email: "old@example.com", Scope: "admin",
				Expires: time.Now().Add(time.Hour),
			})

			w := rig.callback(&http.Cookie{Name: sessionCookieName, Value: old})

			if w.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302; body=%s", w.Code, w.Body.String())
			}
			if loc, want := w.Header().Get("Location"), "/?auth_error="+string(c.reason); loc != want {
				t.Errorf("Location = %q, want %q", loc, want)
			}
			if p := mintedSession(t, rig, w); p != nil {
				t.Errorf("a rejected login was given a session: %+v", p)
			}
			if !cleared(setCookies(w, sessionCookieName)) {
				t.Errorf("the older session cookie was not cleared; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
			}
			if !cleared(setCookies(w, stateCookieName)) {
				t.Errorf("state cookie not cleared; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
			}
			if c.noExchange && rig.prov.exchanges != 0 {
				t.Errorf("the auth-code was exchanged %d times, want 0", rig.prov.exchanges)
			}

			// Counted once, under its own reason only.
			for _, r := range ssopolicy.Reasons {
				want := 0.0
				if r == c.reason {
					want = 1
				}
				if got := rejectedCount(r) - before[r]; got != want {
					t.Errorf("flowscope_auth_oidc_rejected_total{reason=%q} moved by %v, want %v", r, got, want)
				}
			}

			// Logged once at WARN with the reason and the domain, and
			// without the address.
			var warns []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				if line == "" {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("log line is not JSON: %q", line)
				}
				if rec["level"] == "WARN" {
					warns = append(warns, rec)
				}
			}
			if len(warns) != 1 {
				t.Fatalf("WARN lines = %d, want 1; log:\n%s", len(warns), logs.String())
			}
			if warns[0]["reason"] != string(c.reason) {
				t.Errorf("logged reason = %v, want %q", warns[0]["reason"], c.reason)
			}
			if warns[0]["domain"] != c.wantDomain {
				t.Errorf("logged domain = %v, want %q", warns[0]["domain"], c.wantDomain)
			}
			if c.claims.Email != "" && strings.Contains(logs.String(), c.claims.Email) {
				t.Errorf("the log carries the full email address:\n%s", logs.String())
			}
			if strings.Contains(logs.String(), "session minted") {
				t.Errorf("the log says a session was minted:\n%s", logs.String())
			}
		})
	}
	for _, r := range ssopolicy.Reasons {
		if !covered[r] {
			t.Errorf("no callback case is rejected with %q", r)
		}
	}
}

// The redirect of a rejected login is built from the fixed reason
// codes only: nothing the browser sent can reach the Location header.
func TestAuthCallback_RejectionRedirectIgnoresRequestInput(t *testing.T) {
	rig := newPolicyRig(t, enabledOIDC(nil), &oidc.Claims{Sub: "u-9", Email: "mallory@example.net", EmailVerified: true})
	r := httptest.NewRequest("GET",
		"/auth/callback?code=the-code&state=the-state&auth_error=%2F%2Fevil.example.net&next=https%3A%2F%2Fevil.example.net&return_to=%2F%2Fevil.example.net", nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: "the-state.the-verifier"})
	r.Header.Set("Referer", "https://evil.example.net/")
	r.Header.Set("X-Forwarded-Host", "evil.example.net")
	w := httptest.NewRecorder()
	rig.h.authCallback(w, r)
	if loc := w.Header().Get("Location"); loc != "/?auth_error=domain_not_allowed" {
		t.Fatalf("Location = %q, want the fixed relative redirect", loc)
	}
}

func TestAuthErrorCodeIsAClosedSet(t *testing.T) {
	for _, r := range ssopolicy.Reasons {
		if got := authErrorCode(r); got != string(r) {
			t.Errorf("authErrorCode(%q) = %q", r, got)
		}
	}
	for _, r := range []ssopolicy.Reason{"", "x&y=1", "//evil.example.net", "domain_not_allowed&x"} {
		if got := authErrorCode(r); got != "rejected" {
			t.Errorf("authErrorCode(%q) = %q, want rejected", r, got)
		}
	}
}

// Failures before the policy is consulted are unchanged: no session,
// and the policy counter does not move.
func TestAuthCallback_ExchangeFailureIsNotAPolicyRejection(t *testing.T) {
	rig := newPolicyRig(t, enabledOIDC(nil), nil)
	rig.prov.err = errors.New("boom")
	before := totalRejected()
	w := rig.callback()
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if p := mintedSession(t, rig, w); p != nil {
		t.Errorf("session minted after a failed exchange: %+v", p)
	}
	if got := totalRejected() - before; got != 0 {
		t.Errorf("policy counter moved by %v", got)
	}
}

func TestAuthCallback_StateMismatchStillRefused(t *testing.T) {
	rig := newPolicyRig(t, enabledOIDC(nil), &oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true})
	r := httptest.NewRequest("GET", "/auth/callback?code=the-code&state=other", nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: "the-state.the-verifier"})
	w := httptest.NewRecorder()
	rig.h.authCallback(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if rig.prov.exchanges != 0 || mintedSession(t, rig, w) != nil {
		t.Errorf("state mismatch reached the exchange or minted a session")
	}
}

// /auth/login with OIDC enabled and no allowed domain: refused without
// going to the provider. A session that is still valid survives; a
// stale cookie is cleared so the SPA does not bounce back to
// /auth/login.
func TestAuthLogin_BlockedUntilADomainIsAllowed(t *testing.T) {
	blocked := enabledOIDC(func(c *settings.OIDCConfig) {
		c.AllowedDomains = []string{}
		c.AdminEmails = nil
	})

	t.Run("no session", func(t *testing.T) {
		rig := newPolicyRig(t, blocked, nil)
		logs := captureLogs(t)
		before := rejectedCount(ssopolicy.ReasonNoAllowedDomains)
		w := httptest.NewRecorder()
		rig.h.authLogin(w, httptest.NewRequest("GET", "/auth/login", nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/?auth_error=no_allowed_domains" {
			t.Fatalf("status %d Location %q, want 302 to /?auth_error=no_allowed_domains", w.Code, w.Header().Get("Location"))
		}
		if rig.built != 0 {
			t.Errorf("the provider was contacted %d times, want 0", rig.built)
		}
		if got := rejectedCount(ssopolicy.ReasonNoAllowedDomains) - before; got != 1 {
			t.Errorf("counter moved by %v, want 1", got)
		}
		if n := strings.Count(logs.String(), `"level":"WARN"`); n != 1 {
			t.Errorf("WARN lines = %d, want 1:\n%s", n, logs.String())
		}
		for _, c := range setCookies(w, stateCookieName) {
			if c.Value != "" {
				t.Errorf("a state cookie was set for a login that cannot proceed")
			}
		}
	})

	t.Run("valid session is kept", func(t *testing.T) {
		rig := newPolicyRig(t, blocked, nil)
		r := httptest.NewRequest("GET", "/auth/login", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: rig.signer.Sign(sessionsign.Payload{
			ID: "s", Subject: "u", Scope: "admin", Expires: time.Now().Add(time.Hour)})})
		w := httptest.NewRecorder()
		rig.h.authLogin(w, r)
		if w.Header().Get("Location") != "/?auth_error=no_allowed_domains" {
			t.Fatalf("Location = %q", w.Header().Get("Location"))
		}
		if len(setCookies(w, sessionCookieName)) != 0 {
			t.Errorf("a valid session was touched; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
		}
	})

	t.Run("expired session cookie is cleared", func(t *testing.T) {
		rig := newPolicyRig(t, blocked, nil)
		r := httptest.NewRequest("GET", "/auth/login", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: rig.signer.Sign(sessionsign.Payload{
			ID: "s", Subject: "u", Scope: "admin", Expires: time.Now().Add(-time.Minute)})})
		w := httptest.NewRecorder()
		rig.h.authLogin(w, r)
		if !cleared(setCookies(w, sessionCookieName)) {
			t.Errorf("stale session cookie not cleared; Set-Cookie=%v", w.Header().Values("Set-Cookie"))
		}
	})
}

func TestAuthLogin_RedirectsToProviderWhenADomainIsAllowed(t *testing.T) {
	rig := newPolicyRig(t, enabledOIDC(nil), nil)
	before := totalRejected()
	w := httptest.NewRecorder()
	rig.h.authLogin(w, httptest.NewRequest("GET", "/auth/login", nil))
	if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "https://idp.example.com/authorize?state=") {
		t.Fatalf("status %d Location %q, want a redirect to the provider", w.Code, w.Header().Get("Location"))
	}
	if got := totalRejected() - before; got != 0 {
		t.Errorf("policy counter moved by %v", got)
	}
}

// A session keeps the scope it was issued with. Sessions are verified
// from the signed cookie alone (no lookup per request), so tightening
// the policy does not reach a session that already exists: it lasts
// until it expires (24 h) or FLOWSCOPE_SESSION_KEY_REF is rotated. This
// test pins that documented behaviour; if sessions become revocable it
// should fail and be rewritten.
func TestSessionIssuedBeforeAPolicyChangeKeepsItsScope(t *testing.T) {
	rig := newPolicyRig(t,
		enabledOIDC(func(c *settings.OIDCConfig) { c.DefaultScope = "admin" }),
		&oidc.Claims{Sub: "u-1", Email: "alice@example.com", EmailVerified: true})
	first := mintedSession(t, rig, rig.callback())
	if first == nil || first.Scope != "admin" {
		t.Fatalf("first login: %+v, want an admin session", first)
	}
	firstCookie := rig.signer.Sign(*first)

	// The admin tightens every setting: another domain only, scope
	// read, no admin emails.
	if err := rig.store.Set(context.Background(), enabledOIDC(func(c *settings.OIDCConfig) {
		c.AllowedDomains = []string{"example.org"}
		c.DefaultScope = "read"
		c.AdminEmails = nil
	}), "test"); err != nil {
		t.Fatalf("save tightened policy: %v", err)
	}

	// The old cookie still authenticates, as admin.
	adp := &sessionAdapter{signer: rig.signer, cookieName: sessionCookieName}
	r := httptest.NewRequest("GET", "/api/summary", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: firstCookie})
	sub, err := adp.Verify(r)
	if err != nil || sub.Scope != "admin" {
		t.Fatalf("old session after the change: %+v, %v; documented behaviour is that it stays valid as admin", sub, err)
	}

	// The same person signing in again is refused, and that clears
	// the old cookie from their browser.
	w := rig.callback(&http.Cookie{Name: sessionCookieName, Value: firstCookie})
	if loc := w.Header().Get("Location"); loc != "/?auth_error=domain_not_allowed" {
		t.Fatalf("second login Location = %q", loc)
	}
	if !cleared(setCookies(w, sessionCookieName)) {
		t.Errorf("second login did not clear the old session cookie")
	}
}

// PUT /api/settings/oidc: validation answers 400 with a message that
// names the field, and a saved config comes back in its stored form.
func TestPutOIDC_Validation(t *testing.T) {
	newH := func() (*handlers, *fakeOIDCStore) {
		st := &fakeOIDCStore{}
		return &handlers{settings: settingsDeps{store: &settings.Store{OIDC: st}}}, st
	}
	put := func(h *handlers, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.putOIDC(w, httptest.NewRequest("PUT", "/api/settings/oidc", strings.NewReader(body)))
		return w
	}
	const conn = `"issuer":"https://idp.example.com","client_id":"c","redirect_uri":"https://flowscope.example.com/auth/callback"`

	refused := []struct{ name, body, want string }{
		{"enabled without domains", `{"enabled":true,` + conn + `}`, "allowed_domains: add at least one"},
		{"enabled with an empty list", `{"enabled":true,` + conn + `,"allowed_domains":[]}`, "allowed_domains: add at least one"},
		{"invalid domain", `{"enabled":true,` + conn + `,"allowed_domains":["exa mple.com"]}`, "allowed_domains:"},
		{"unknown scope", `{"enabled":true,` + conn + `,"allowed_domains":["example.com"],"default_scope":"owner"}`, "default_scope:"},
		{"admin email outside the domains", `{"enabled":true,` + conn + `,"allowed_domains":["example.com"],"admin_emails":["root@example.net"]}`, "admin_emails:"},
	}
	for _, c := range refused {
		t.Run("400 "+c.name, func(t *testing.T) {
			h, st := newH()
			w := put(h, c.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !strings.Contains(body["error"], c.want) {
				t.Errorf("body = %s, want an error containing %q", w.Body.String(), c.want)
			}
			if st.cfg.Enabled {
				t.Errorf("a refused config was stored: %+v", st.cfg)
			}
		})
	}

	t.Run("200 answers with the stored form", func(t *testing.T) {
		h, st := newH()
		w := put(h, `{"enabled":true,`+conn+`,"client_secret":"s3cret",
			"allowed_domains":[" Example.COM","@example.org","example.com"],
			"admin_emails":["Root@Example.com"],"sign_in_blocked":true}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var got settings.OIDCConfig
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if want := []string{"example.com", "example.org"}; !reflect.DeepEqual(got.AllowedDomains, want) {
			t.Errorf("allowed_domains = %v, want %v", got.AllowedDomains, want)
		}
		if want := []string{"root@example.com"}; !reflect.DeepEqual(got.AdminEmails, want) {
			t.Errorf("admin_emails = %v, want %v", got.AdminEmails, want)
		}
		if got.DefaultScope != "read" {
			t.Errorf("default_scope = %q, want read when omitted", got.DefaultScope)
		}
		if got.RequireEmailVerified == nil || !*got.RequireEmailVerified {
			t.Errorf("require_email_verified = %v, want true when omitted", got.RequireEmailVerified)
		}
		if got.SignInBlocked {
			t.Errorf("sign_in_blocked echoed from the request")
		}
		if strings.Contains(w.Body.String(), "s3cret") {
			t.Errorf("the answer carries the client secret: %s", w.Body.String())
		}
		if !reflect.DeepEqual(st.cfg.AllowedDomains, got.AllowedDomains) {
			t.Errorf("stored %v, answered %v", st.cfg.AllowedDomains, got.AllowedDomains)
		}
	})
}
