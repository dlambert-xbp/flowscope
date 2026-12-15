package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// fakeTokens is a tiny in-memory APITokensStore for middleware
// tests. Only Verify and CountActive are exercised; the rest of the
// methods return "not implemented" errors so a slip in the middleware
// that calls into them gets caught.
//
// activeCount controls what CountActive returns. countErr forces
// CountActive to surface an error so the fail-closed branch can be
// tested. When the test wants the historical "store provisioned but
// empty" shape, leave activeCount at zero and countErr nil.
type fakeTokens struct {
	plain       string
	scope       string
	id          uuid.UUID
	used        int
	activeCount int
	countErr    error
	countCalls  int
}

func (f *fakeTokens) List(context.Context) ([]settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeTokens) Get(context.Context, string) (*settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeTokens) Create(context.Context, string, string, string) (*settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeTokens) Revoke(context.Context, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeTokens) Verify(_ context.Context, plaintext string) (*settings.APIToken, error) {
	if plaintext != f.plain {
		return nil, settings.ErrNotFound
	}
	return &settings.APIToken{
		ID:    f.id,
		Name:  "test",
		Scope: f.scope,
	}, nil
}
func (f *fakeTokens) MarkUsed(context.Context, string) error {
	f.used++
	return nil
}
func (f *fakeTokens) CountActive(context.Context) (int, error) {
	f.countCalls++
	if f.countErr != nil {
		return 0, f.countErr
	}
	return f.activeCount, nil
}

func okHandler(t *testing.T, wantSubject string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := SubjectFrom(r.Context())
		if s.Source != wantSubject {
			t.Errorf("subject source = %q, want %q", s.Source, wantSubject)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func req(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, "/api/settings/general/foo", nil)
	if token != "" {
		r.Header.Set("X-Auth-Token", token)
	}
	return r
}

func TestNoAuthConfiguredFallsThrough(t *testing.T) {
	cfg := Config{Mode: ModeOpen}
	mw := cfg.RequireWrite()(okHandler(t, "unauth-bypass"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestSharedTokenAccepts(t *testing.T) {
	cfg := Config{SharedToken: "shared-secret"}
	mw := cfg.RequireWrite()(okHandler(t, "shared"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("shared-secret"))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestSharedTokenWrongValueRejects(t *testing.T) {
	cfg := Config{SharedToken: "shared-secret"}
	mw := cfg.RequireWrite()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("nope"))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestPerTokenWriteAccepts(t *testing.T) {
	tk := &fakeTokens{plain: "fls_real", scope: "write", id: uuid.New(), activeCount: 1}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireWrite()(okHandler(t, "token"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("fls_real"))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if tk.used != 1 {
		t.Errorf("MarkUsed not invoked")
	}
}

func TestReadScopeRejectedFromWriteRoute(t *testing.T) {
	tk := &fakeTokens{plain: "fls_readonly", scope: "read", id: uuid.New(), activeCount: 1}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireWrite()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for read scope on write route")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("fls_readonly"))
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestWriteScopeRejectedFromAdminRoute(t *testing.T) {
	tk := &fakeTokens{plain: "fls_writer", scope: "write", id: uuid.New(), activeCount: 1}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireAdmin()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for write scope on admin route")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("fls_writer"))
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestAdminTokenSatisfiesWriteAndAdmin(t *testing.T) {
	tk := &fakeTokens{plain: "fls_admin", scope: "admin", id: uuid.New(), activeCount: 1}
	cfg := Config{Tokens: tk}
	for _, label := range []struct {
		name string
		mw   func(http.Handler) http.Handler
	}{
		{"write", cfg.RequireWrite()},
		{"admin", cfg.RequireAdmin()},
	} {
		w := httptest.NewRecorder()
		label.mw(okHandler(t, "token")).ServeHTTP(w, req("fls_admin"))
		if w.Code != http.StatusNoContent {
			t.Errorf("%s route: status = %d, want 204", label.name, w.Code)
		}
	}
}

func TestBearerHeaderAlsoAccepted(t *testing.T) {
	cfg := Config{SharedToken: "shared"}
	mw := cfg.RequireWrite()(okHandler(t, "shared"))
	r := httptest.NewRequest(http.MethodPut, "/api/settings/x", nil)
	r.Header.Set("Authorization", "Bearer shared")
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestMissingTokenRejectedWhenAuthConfigured(t *testing.T) {
	cfg := Config{SharedToken: "x"}
	mw := cfg.RequireWrite()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// readReq builds a GET request the way a /api/* read handler would
// see it. The read-route tests below mirror the write-route tests but
// against RequireRead.
func readReq(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
	if token != "" {
		r.Header.Set("X-Auth-Token", token)
	}
	return r
}

func TestRequireReadNoAuthFallsThrough(t *testing.T) {
	cfg := Config{Mode: ModeOpen}
	mw := cfg.RequireRead()(okHandler(t, "unauth-bypass"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestRequireReadSharedTokenAccepts(t *testing.T) {
	cfg := Config{SharedToken: "shared-secret"}
	mw := cfg.RequireRead()(okHandler(t, "shared"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq("shared-secret"))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestRequireReadMissingTokenRejects401(t *testing.T) {
	cfg := Config{SharedToken: "shared-secret"}
	mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRequireReadWrongTokenRejects401(t *testing.T) {
	cfg := Config{SharedToken: "shared-secret"}
	mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq("nope"))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

/* ----------------------------- SessionSource ----------------------------- */

// fakeSession is a tiny SessionSource for middleware tests. It returns
// what the test sets up (subject + err) regardless of request shape.
type fakeSession struct {
	sub Subject
	err error
}

func (f *fakeSession) Verify(_ *http.Request) (Subject, error) {
	return f.sub, f.err
}

func TestSessionAcceptedAndPreemptsToken(t *testing.T) {
	// Configure all three; the session path must win.
	sess := &fakeSession{sub: Subject{Source: "session", Actor: "alice@example.com", Scope: "admin", Email: "alice@example.com"}}
	tk := &fakeTokens{plain: "fls_real", scope: "write", id: uuid.New()}
	cfg := Config{SharedToken: "shared", Tokens: tk, Sessions: sess}
	mw := cfg.RequireWrite()(okHandler(t, "session"))
	w := httptest.NewRecorder()
	// No token attached — session source still wins because it's
	// checked first and returns a valid subject.
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if tk.used != 0 {
		t.Errorf("token path was consulted (used=%d) but session should have won", tk.used)
	}
}

func TestSessionExpiredReturns401WithWWWAuthenticateOIDC(t *testing.T) {
	sess := &fakeSession{err: ErrSessionExpired}
	cfg := Config{SharedToken: "shared", Sessions: sess}
	mw := cfg.RequireWrite()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for expired session")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), "oidc") {
		t.Errorf("WWW-Authenticate = %q, want oidc", w.Header().Get("WWW-Authenticate"))
	}
}

func TestSessionInvalidFallsThroughToSharedToken(t *testing.T) {
	sess := &fakeSession{err: ErrSessionInvalid}
	cfg := Config{SharedToken: "shared", Sessions: sess}
	mw := cfg.RequireWrite()(okHandler(t, "shared"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req("shared"))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

func TestSessionInsufficientScopeReturns403(t *testing.T) {
	sess := &fakeSession{sub: Subject{Source: "session", Actor: "bob", Scope: "read"}}
	cfg := Config{Sessions: sess, SharedToken: "anything"}
	mw := cfg.RequireAdmin()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for read scope on admin route")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

// A read or write SSO session must not shadow an admin credential sent
// with the same request: the admin token is the break-glass path when
// the SSO settings give the operator less than admin.
func TestLowScopeSessionDefersToSufficientToken(t *testing.T) {
	sess := func(scope string) *fakeSession {
		return &fakeSession{sub: Subject{Source: "session", Actor: "bob@example.com", Scope: scope, Email: "bob@example.com"}}
	}

	t.Run("admin API token on an admin route", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_admin", scope: "admin", id: uuid.New(), activeCount: 1}
		cfg := Config{Tokens: tk, Sessions: sess("read")}
		w := httptest.NewRecorder()
		cfg.RequireAdmin()(okHandler(t, "token")).ServeHTTP(w, req("fls_admin"))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
		if tk.used != 1 {
			t.Errorf("MarkUsed calls = %d, want 1", tk.used)
		}
	})

	t.Run("shared token on an admin route", func(t *testing.T) {
		cfg := Config{SharedToken: "shared", Sessions: sess("write")}
		w := httptest.NewRecorder()
		cfg.RequireAdmin()(okHandler(t, "shared")).ServeHTTP(w, req("shared"))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
	})

	t.Run("write token on a write route, read session", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_write", scope: "write", id: uuid.New(), activeCount: 1}
		cfg := Config{Tokens: tk, Sessions: sess("read")}
		w := httptest.NewRecorder()
		cfg.RequireWrite()(okHandler(t, "token")).ServeHTTP(w, req("fls_write"))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
	})

	refused := func(t *testing.T, cfg Config, token string) {
		t.Helper()
		mw := cfg.RequireAdmin()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("handler should not be called")
		}))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, req(token))
		if w.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", w.Code)
		}
	}

	t.Run("token whose scope is also too low stays 403", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_write", scope: "write", id: uuid.New(), activeCount: 1}
		refused(t, Config{Tokens: tk, Sessions: sess("read")}, "fls_write")
		if tk.used != 0 {
			t.Errorf("an insufficient token was marked used (%d)", tk.used)
		}
	})

	t.Run("wrong token stays 403", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_admin", scope: "admin", id: uuid.New(), activeCount: 1}
		refused(t, Config{SharedToken: "shared", Tokens: tk, Sessions: sess("read")}, "nope")
	})

	t.Run("no token stays 403", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_admin", scope: "admin", id: uuid.New(), activeCount: 1}
		refused(t, Config{SharedToken: "shared", Tokens: tk, Sessions: sess("read")}, "")
	})

	// Open mode with nothing else configured: the low-scope session
	// must not fall into the unauthenticated bypass.
	t.Run("open mode never bypasses a low-scope session", func(t *testing.T) {
		refused(t, Config{Mode: ModeOpen, Sessions: sess("read")}, "")
		refused(t, Config{Mode: ModeOpen, Sessions: sess("read")}, "anything")
	})

	// A session that is sufficient still wins: the token is not read.
	t.Run("sufficient session is not replaced by the token", func(t *testing.T) {
		tk := &fakeTokens{plain: "fls_admin", scope: "admin", id: uuid.New(), activeCount: 1}
		cfg := Config{Tokens: tk, Sessions: sess("admin")}
		w := httptest.NewRecorder()
		cfg.RequireAdmin()(okHandler(t, "session")).ServeHTTP(w, req("fls_admin"))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
		if tk.used != 0 {
			t.Errorf("token path was consulted (used=%d)", tk.used)
		}
	})
}

/* ----------------------------- Read group with sessions ----------------------------- */

// All three scopes (read / write / admin) must satisfy a read route —
// the scope ladder is admin > write > read.
func TestRequireReadAcceptsAllScopes(t *testing.T) {
	for _, scope := range []string{"read", "write", "admin"} {
		t.Run(scope, func(t *testing.T) {
			tk := &fakeTokens{plain: "fls_" + scope, scope: scope, id: uuid.New(), activeCount: 1}
			cfg := Config{Tokens: tk}
			mw := cfg.RequireRead()(okHandler(t, "token"))
			w := httptest.NewRecorder()
			mw.ServeHTTP(w, readReq("fls_"+scope))
			if w.Code != http.StatusNoContent {
				t.Errorf("scope=%s: status = %d, want 204", scope, w.Code)
			}
		})
	}
}

/* ------------------ zero-rows bypass behaviour (the fix) ------------------ */

// When SharedToken is empty AND the api_tokens store has zero active
// rows, the middleware MUST let requests through with the bypass
// subject — that's the zero-config dev / bootstrap UX. Pre-fix, this
// failed: c.Tokens != nil was sufficient to disable bypass, so a
// fresh install with no shared token and no minted tokens returned
// 401 on every request.
func TestBypassFiresWhenTokensStoreIsEmpty(t *testing.T) {
	tk := &fakeTokens{activeCount: 0}
	cfg := Config{Mode: ModeOpen, Tokens: tk}
	mw := cfg.RequireRead()(okHandler(t, "unauth-bypass"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if tk.countCalls == 0 {
		t.Errorf("CountActive should have been consulted on the bypass branch")
	}
}

// Once an operator mints a token (activeCount > 0), the gate becomes
// strict: a request with no header must get 401, not the bypass.
func TestBypassDoesNotFireWhenTokensExist(t *testing.T) {
	tk := &fakeTokens{activeCount: 1}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called when tokens exist and no header was sent")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if got := w.Body.String(); !strings.Contains(got, "missing X-Auth-Token") {
		t.Errorf("body = %q, want it to mention missing X-Auth-Token", got)
	}
}

// Wrong header with a non-empty store: still 401, but the "invalid"
// branch — distinct from "missing" — so the operator can tell the
// difference.
func TestWrongTokenWithPopulatedStoreReturnsInvalid(t *testing.T) {
	tk := &fakeTokens{plain: "fls_real", scope: "read", id: uuid.New(), activeCount: 1}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for a bad token")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq("fls_wrong"))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if got := w.Body.String(); !strings.Contains(got, "invalid X-Auth-Token") {
		t.Errorf("body = %q, want it to mention invalid X-Auth-Token", got)
	}
}

// SharedToken set + store empty + correct shared header → accepted as
// "shared". The bypass branch must NOT short-circuit ahead of the
// shared-token check (it's predicated on SharedToken == "").
func TestSharedTokenStillUsedWhenStoreEmpty(t *testing.T) {
	tk := &fakeTokens{activeCount: 0}
	cfg := Config{SharedToken: "sh-secret", Tokens: tk}
	mw := cfg.RequireRead()(okHandler(t, "shared"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq("sh-secret"))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if tk.countCalls != 0 {
		t.Errorf("CountActive must not be called when SharedToken is set; called %d times", tk.countCalls)
	}
}

// Fail-closed: if CountActive errors, the bypass MUST NOT fire. A
// missing X-Auth-Token is rejected, the audit log is left to record
// the failure (we don't open the door on a transient DB outage).
func TestBypassFailsClosedOnCountError(t *testing.T) {
	tk := &fakeTokens{countErr: errors.New("clickhouse: connection refused")}
	cfg := Config{Tokens: tk}
	mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called when CountActive errors")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 (fail-closed)", w.Code)
	}
}

// Tokens==nil (e.g. api booted in a mode where the store isn't wired)
// must continue to fire the bypass alongside SharedToken=="". This
// preserves the historical behaviour and the existing
// TestNoAuthConfiguredFallsThrough case explicitly with the new code
// path going through bypassActive.
func TestBypassFiresWhenTokensStoreIsNil(t *testing.T) {
	cfg := Config{Mode: ModeOpen} // no token, no store
	mw := cfg.RequireRead()(okHandler(t, "unauth-bypass"))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, readReq(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

/* ------------- OIDC configured closes the unauth bypass ------------- */

// When OIDC sessions are configured, auth IS configured: a request with
// no (or an invalid) session cookie and no token must be rejected even
// if no shared token or API token exists. Pre-fix, it fell through to
// the bypass and was granted admin.
func TestBypassDoesNotFireWhenSessionsConfigured(t *testing.T) {
	for _, sessErr := range []error{ErrSessionInvalid, errors.New("no cookie")} {
		tk := &fakeTokens{activeCount: 0}
		cfg := Config{Tokens: tk, Sessions: &fakeSession{err: sessErr}}
		mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler must not run: OIDC configured, no credential presented")
		}))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, readReq(""))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("sessErr=%v: status = %d, want 401", sessErr, w.Code)
		}
	}
}

// Same with a nil token store (the other shape bypassActive accepts).
func TestBypassDoesNotFireWhenSessionsConfiguredNilStore(t *testing.T) {
	cfg := Config{Sessions: &fakeSession{err: ErrSessionInvalid}}
	mw := cfg.RequireAdmin()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not run")
	}))
	w := httptest.NewRecorder()
	mw.ServeHTTP(w, req(""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// Shared-token comparison must still reject a value that shares a
// prefix with, or is a prefix of, the real token.
func TestSharedTokenPrefixRejected(t *testing.T) {
	cfg := Config{SharedToken: "s3cret-token"}
	for _, bad := range []string{"s3cret", "s3cret-token-x", "S3CRET-TOKEN"} {
		mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("handler must not run for %q", bad)
		}))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, readReq(bad))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("token %q: status = %d, want 401", bad, w.Code)
		}
	}
}

/* --------------------- auth mode: open | required --------------------- */

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{
		"":           ModeRequired, // unset = fail closed
		"required":   ModeRequired,
		"open":       ModeOpen,
		" open ":     ModeOpen,
		"required\n": ModeRequired,
	} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q, nil", in, got, err, want)
		}
	}
	for _, bad := range []string{"Open", "REQUIRED", "off", "none", "true", "0", "opn"} {
		if got, err := ParseMode(bad); err == nil {
			t.Errorf("ParseMode(%q) = %q, nil; want an error", bad, got)
		}
	}
}

// The zero Mode must behave as required: a Config built without a Mode
// (a test, a future caller) fails closed.
func TestZeroModeIsRequired(t *testing.T) {
	if got := (Config{}).EffectiveMode(); got != ModeRequired {
		t.Fatalf("EffectiveMode() of zero Config = %q, want %q", got, ModeRequired)
	}
	if (Config{}).Open(context.Background()) {
		t.Fatal("zero Config must not be open")
	}
}

// Required mode with no credential source at all: every scope gets 401
// with or without a (necessarily invalid) token, the handler never
// runs, and nothing is counted as a bypass.
func TestRequiredModeNeverBypasses(t *testing.T) {
	shapes := map[string]Config{
		"zero mode, nil store":   {},
		"required, nil store":    {Mode: ModeRequired},
		"required, empty store":  {Mode: ModeRequired, Tokens: &fakeTokens{activeCount: 0}},
		"required, store errors": {Mode: ModeRequired, Tokens: &fakeTokens{countErr: errors.New("clickhouse down")}},
	}
	for name, cfg := range shapes {
		for scope, wrap := range map[string]func() func(http.Handler) http.Handler{
			"read": cfg.RequireRead, "write": cfg.RequireWrite, "admin": cfg.RequireAdmin,
		} {
			for _, token := range []string{"", "guess"} {
				before := testutil.ToFloat64(obs.APIUnauthRequestsTotal)
				mw := wrap()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("%s/%s: handler must not run in required mode", name, scope)
				}))
				w := httptest.NewRecorder()
				mw.ServeHTTP(w, readReq(token))
				if w.Code != http.StatusUnauthorized {
					t.Errorf("%s/%s token=%q: status = %d, want 401", name, scope, token, w.Code)
				}
				if got := testutil.ToFloat64(obs.APIUnauthRequestsTotal) - before; got != 0 {
					t.Errorf("%s/%s: bypass counter moved by %v in required mode", name, scope, got)
				}
			}
		}
	}
}

// Required mode still accepts every real credential.
func TestRequiredModeAcceptsCredentials(t *testing.T) {
	cfg := Config{Mode: ModeRequired, SharedToken: "shared-secret"}
	w := httptest.NewRecorder()
	cfg.RequireAdmin()(okHandler(t, "shared")).ServeHTTP(w, req("shared-secret"))
	if w.Code != http.StatusNoContent {
		t.Errorf("shared token: status = %d, want 204", w.Code)
	}

	tk := &fakeTokens{plain: "fls_x", scope: "read", id: uuid.New(), activeCount: 1}
	cfg = Config{Mode: ModeRequired, Tokens: tk}
	w = httptest.NewRecorder()
	cfg.RequireRead()(okHandler(t, "token")).ServeHTTP(w, readReq("fls_x"))
	if w.Code != http.StatusNoContent {
		t.Errorf("api token: status = %d, want 204", w.Code)
	}

	cfg = Config{Mode: ModeRequired, Sessions: &fakeSession{sub: Subject{Source: "session", Actor: "alice", Scope: "admin"}}}
	w = httptest.NewRecorder()
	cfg.RequireRead()(okHandler(t, "session")).ServeHTTP(w, readReq(""))
	if w.Code != http.StatusNoContent {
		t.Errorf("session: status = %d, want 204", w.Code)
	}
}

// Open mode counts every request it lets through, and only those.
func TestOpenModeCountsBypassedRequests(t *testing.T) {
	cfg := Config{Mode: ModeOpen, Tokens: &fakeTokens{activeCount: 0}}
	before := testutil.ToFloat64(obs.APIUnauthRequestsTotal)
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		cfg.RequireRead()(okHandler(t, "unauth-bypass")).ServeHTTP(w, readReq(""))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
	}
	if got := testutil.ToFloat64(obs.APIUnauthRequestsTotal) - before; got != 3 {
		t.Errorf("bypass counter moved by %v, want 3", got)
	}

	// Open mode with a credential configured is as strict as required:
	// no bypass, nothing counted.
	strict := map[string]Config{
		"shared token":  {Mode: ModeOpen, SharedToken: "shared-secret"},
		"active token":  {Mode: ModeOpen, Tokens: &fakeTokens{activeCount: 1}},
		"sessions":      {Mode: ModeOpen, Sessions: &fakeSession{err: ErrSessionInvalid}},
		"store failure": {Mode: ModeOpen, Tokens: &fakeTokens{countErr: errors.New("clickhouse down")}},
	}
	for name, cfg := range strict {
		before := testutil.ToFloat64(obs.APIUnauthRequestsTotal)
		if cfg.Open(context.Background()) {
			t.Errorf("%s: Open() = true, want false", name)
		}
		mw := cfg.RequireRead()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("%s: handler must not run", name)
		}))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, readReq(""))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, w.Code)
		}
		if got := testutil.ToFloat64(obs.APIUnauthRequestsTotal) - before; got != 0 {
			t.Errorf("%s: bypass counter moved by %v", name, got)
		}
	}
}

func TestValidateStartup(t *testing.T) {
	countErr := errors.New("clickhouse down")
	cases := []struct {
		name    string
		cfg     Config
		wantErr error // nil = must start
	}{
		{"open, nothing configured", Config{Mode: ModeOpen}, nil},
		{"open, store errors", Config{Mode: ModeOpen, Tokens: &fakeTokens{countErr: countErr}}, nil},
		{"required, nothing configured", Config{Mode: ModeRequired}, ErrNoCredentialSource},
		{"zero mode, nothing configured", Config{}, ErrNoCredentialSource},
		{"required, empty token store", Config{Mode: ModeRequired, Tokens: &fakeTokens{activeCount: 0}}, ErrNoCredentialSource},
		{"required, shared token", Config{Mode: ModeRequired, SharedToken: "s"}, nil},
		{"required, shared token, store errors", Config{Mode: ModeRequired, SharedToken: "s", Tokens: &fakeTokens{countErr: countErr}}, nil},
		{"required, sessions", Config{Mode: ModeRequired, Sessions: &fakeSession{err: ErrSessionInvalid}}, nil},
		{"required, active api token", Config{Mode: ModeRequired, Tokens: &fakeTokens{activeCount: 2}}, nil},
		{"required, store errors", Config{Mode: ModeRequired, Tokens: &fakeTokens{countErr: countErr}}, countErr},
	}
	for _, tc := range cases {
		err := tc.cfg.ValidateStartup(context.Background())
		if tc.wantErr == nil {
			if err != nil {
				t.Errorf("%s: ValidateStartup = %v, want nil", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: ValidateStartup = %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}
