// Package authz provides the X-Auth-Token middleware that gates
// settings write endpoints. Three parallel auth modes are accepted:
//
//   - Session cookie (Phase 2): HMAC-SHA256 signed cookie minted by
//     the OIDC callback handler (see cmd/api/auth.go and
//     internal/sessionsign). Highest priority — checked first when a
//     SessionSource is wired in Config. Expired cookies return 401
//     with WWW-Authenticate: oidc so the UI can auto-redirect.
//
//   - Shared token (legacy / Phase 1): a single value sourced from
//     FLOWSCOPE_AUTH_TOKEN, applied uniformly. Useful for bootstrap
//     and for environments that don't have a per-user identity yet.
//
//   - Per-token API tokens: minted via /api/settings/tokens, hashed
//     in ClickHouse, with scope (read | write | admin). Authorised
//     handlers receive token metadata via Subject(ctx) so the audit
//     log can record who acted.
//
// Any of the three counts as authenticated. What happens to a request
// that carries no valid credential is decided by Config.Mode:
//
//   - ModeRequired (the default, and the zero value): 401. There is no
//     bypass, and cmd/api refuses to start when no credential source
//     exists at all (see Config.ValidateStartup).
//
//   - ModeOpen (FLOWSCOPE_AUTH_MODE=open, an explicit opt-in): while
//     no credential source is configured the middleware permits all
//     requests, stamps subject="unauth-bypass" so audit rows make the
//     gap visible, and counts each one in
//     flowscope_api_unauth_requests_total. As soon as a shared token,
//     an active API token or OIDC sessions exist, the gate is as
//     strict as in ModeRequired.
package authz

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// Mode says what the middleware does with a request that carries no
// valid credential. The zero value behaves as ModeRequired, so a
// Config built without a Mode fails closed.
type Mode string

const (
	// ModeRequired rejects every request without a valid credential.
	ModeRequired Mode = "required"
	// ModeOpen lets requests through while no credential source is
	// configured (the unauth-bypass). Opt-in only.
	ModeOpen Mode = "open"
)

// ParseMode maps the FLOWSCOPE_AUTH_MODE value to a Mode. An empty
// (unset) value is ModeRequired. Anything other than "open" or
// "required" is an error, so a typo stops the api at startup instead
// of silently choosing a mode.
func ParseMode(s string) (Mode, error) {
	switch strings.TrimSpace(s) {
	case "", string(ModeRequired):
		return ModeRequired, nil
	case string(ModeOpen):
		return ModeOpen, nil
	}
	return "", fmt.Errorf("authz: unknown auth mode %q (want %q or %q)", s, ModeOpen, ModeRequired)
}

// ErrNoCredentialSource is returned by Config.ValidateStartup in
// ModeRequired when nothing could ever authenticate a request.
var ErrNoCredentialSource = errors.New("authz: auth mode is \"required\" but no credential source is configured")

// Subject carries the authenticated identity into request handlers.
// Source is "shared" for the legacy single-token path, "token" for
// the per-token path, "session" for the Phase 2 OIDC signed-cookie
// path, and "unauth-bypass" when no auth is configured.
type Subject struct {
	Source  string
	Actor   string
	Scope   string
	TokenID string
	// Email is populated for session subjects so audit rows can
	// record both the IdP sub claim (Actor) and the human-readable
	// email when present. Per-token / shared paths leave it empty.
	Email string
}

type ctxKey struct{}

// WithSubject attaches s to ctx — primarily used by tests.
func WithSubject(ctx context.Context, s Subject) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// SubjectFrom returns the Subject attached by the middleware (or the
// zero value if no middleware ran). The zero value is treated as
// "anonymous" by audit-recording code.
func SubjectFrom(ctx context.Context) Subject {
	v, _ := ctx.Value(ctxKey{}).(Subject)
	return v
}

// SessionSource verifies a signed session cookie on a request. nil
// disables session auth entirely — the legacy shared/per-token paths
// still work. Returning ErrSessionExpired (vs. ErrSessionInvalid)
// lets the middleware respond 401 with WWW-Authenticate: oidc so the
// UI can auto-redirect to /auth/login.
//
// The interface stays in this package (not internal/oidc) so authz
// doesn't take a dependency on the OIDC implementation — cmd/api
// wires a small adapter that implements this interface using the
// sessionsign.Signer.
type SessionSource interface {
	Verify(r *http.Request) (Subject, error)
}

// ErrSessionExpired is returned by SessionSource.Verify when the
// cookie is well-formed and well-signed but past its expiry. The
// middleware translates this to 401 + WWW-Authenticate: oidc.
var ErrSessionExpired = errors.New("authz: session expired")

// ErrSessionInvalid is returned by SessionSource.Verify when the
// cookie is absent, malformed, or fails the signature check. The
// middleware falls through to shared/per-token/bypass on this error,
// preserving backward compatibility when OIDC is configured but a
// given request authenticates via a different mechanism (curl with
// X-Auth-Token, ansible scripts, etc.).
var ErrSessionInvalid = errors.New("authz: session invalid")

// Config carries the credentials the middleware checks against.
// Any field may be unset; Tokens may be nil (e.g. when the crypter /
// DB is unavailable on api boot); Sessions may be nil (OIDC not
// configured).
type Config struct {
	// Mode decides what happens to a request without a valid
	// credential. Zero value = ModeRequired (no bypass).
	Mode        Mode
	SharedToken string
	Tokens      settings.APITokensStore
	// Sessions is the optional OIDC session-cookie verifier. When set
	// it is checked FIRST on every gated request. nil disables session
	// auth — shared/per-token paths still work. A valid session with
	// too low a scope for the route defers to a token sent with the
	// request that is sufficient by itself.
	Sessions SessionSource
}

// RequireRead returns middleware that gates a handler behind any valid
// token — read, write, or admin scope all pass. It is the right wrap
// for /api/* GET endpoints (and the alert ack/close POSTs, which the
// product treats as read-tier mutations because they don't change
// auth or configuration state). The unauth-bypass behaviour is
// identical to RequireWrite / RequireAdmin: only in ModeOpen, and only
// while neither SharedToken nor an active API token nor Sessions is
// configured, the middleware lets requests through and stamps
// Subject.Source = "unauth-bypass" so audit rows make the gap visible.
// In ModeRequired such a request gets 401.
func (c Config) RequireRead() func(http.Handler) http.Handler {
	return c.requireScope("read")
}

// RequireWrite returns middleware that allows the request through
// when at least one credential matches a write-or-admin grant. It is
// suitable for PUT / POST / DELETE on /api/settings/*. GET handlers
// should wrap with RequireRead, not this.
func (c Config) RequireWrite() func(http.Handler) http.Handler {
	return c.requireScope("write")
}

// RequireAdmin gates handlers that mutate auth state itself
// (creating / revoking API tokens, OIDC config). Same as RequireWrite
// but with the higher scope.
func (c Config) RequireAdmin() func(http.Handler) http.Handler {
	return c.requireScope("admin")
}

func (c Config) requireScope(min string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Session cookie first — highest priority when OIDC is
			// configured. Three outcomes:
			//
			//   1. valid session → stamp Subject, proceed (after scope
			//      check). A session whose scope is too low for the
			//      route does not hide a token sent with the same
			//      request: if that token alone would be let through,
			//      it is (see tokenGrant); otherwise 403.
			//   2. expired       → 401 + WWW-Authenticate: oidc so the
			//      UI can auto-redirect
			//   3. invalid/absent → fall through to the legacy paths;
			//      lets curl users keep working with X-Auth-Token
			//      while OIDC is the primary path for humans
			if c.Sessions != nil {
				sub, err := c.Sessions.Verify(r)
				if err == nil {
					if !scopeAtLeast(sub.Scope, min) {
						// A read or write SSO session must not shadow
						// an admin token in the same browser: that
						// token is the break-glass path when the SSO
						// settings give the operator too little.
						if tsub, ok := c.tokenGrant(r.Context(), readToken(r), min); ok {
							next.ServeHTTP(w, r.WithContext(WithSubject(r.Context(), tsub)))
							return
						}
						slog.Info("session scope insufficient",
							"subject", sub.Actor,
							"have", sub.Scope,
							"need", min,
							"path", r.URL.Path,
						)
						http.Error(w, "session scope insufficient", http.StatusForbidden)
						return
					}
					next.ServeHTTP(w, r.WithContext(WithSubject(r.Context(), sub)))
					return
				}
				if errors.Is(err, ErrSessionExpired) {
					slog.Info("session expired", "path", r.URL.Path)
					w.Header().Set("WWW-Authenticate", `oidc realm="flowscope"`)
					http.Error(w, "session expired", http.StatusUnauthorized)
					return
				}
				// ErrSessionInvalid (and anything else) → fall through.
			}

			plain := readToken(r)

			// Open mode with no auth configured at all — let it
			// through with a stamped Subject so audit rows record the
			// gap, and count it. In ModeRequired (and for the zero
			// Mode) this branch never runs: the request falls through
			// to the 401s below.
			//
			// "No auth" means: no shared token AND no active rows
			// in api_tokens. c.Tokens is always non-nil in
			// production (it's a store handle assigned at boot
			// from settings.New(...)), so a nil-only check was the
			// original bug — the bypass never fired on a fresh
			// install. We probe the store directly so a freshly
			// minted token flips the gate to strict on the next
			// request.
			//
			// Fail-closed semantics: if CountActive errors we log
			// and treat the store as non-empty. That keeps the
			// gate strict (callers will get a 401 missing/invalid
			// header) rather than opening the door on a transient
			// DB blip. Per CLAUDE.md §"No silent failures".
			if c.Open(r.Context()) {
				obs.APIUnauthRequestsTotal.Inc()
				ctx := WithSubject(r.Context(), Subject{
					Source: "unauth-bypass",
					Actor:  "anonymous",
					Scope:  "admin", // bypass scope is permissive by design
				})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			if plain == "" {
				http.Error(w, "missing X-Auth-Token", http.StatusUnauthorized)
				return
			}

			// Shared token first — fastest path, no DB hit. Constant-
			// time compare so response timing doesn't leak the token.
			if c.SharedToken != "" &&
				subtle.ConstantTimeCompare([]byte(plain), []byte(c.SharedToken)) == 1 {
				ctx := WithSubject(r.Context(), Subject{
					Source: "shared",
					Actor:  "shared",
					Scope:  "admin",
				})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			if c.Tokens != nil {
				tok, err := c.Tokens.Verify(r.Context(), plain)
				if err == nil && tok != nil {
					if !scopeAtLeast(tok.Scope, min) {
						http.Error(w, "token scope insufficient", http.StatusForbidden)
						return
					}
					_ = c.Tokens.MarkUsed(r.Context(), tok.ID.String())
					ctx := WithSubject(r.Context(), Subject{
						Source:  "token",
						Actor:   tok.Name,
						Scope:   tok.Scope,
						TokenID: tok.ID.String(),
					})
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				if err != nil && !errors.Is(err, settings.ErrNotFound) {
					http.Error(w, "auth error", http.StatusInternalServerError)
					return
				}
			}

			http.Error(w, "invalid X-Auth-Token", http.StatusUnauthorized)
		})
	}
}

// tokenGrant reports whether plain, on its own, authenticates a
// request for a route that needs min: the shared token, or an active
// API token whose scope is at least min. It is the same two checks,
// in the same order, that requireScope applies to a request without a
// session, and it is used only when a valid session's scope is too low
// for the route. It can therefore only let through a request that
// would also pass without the session cookie, and it never takes the
// open-mode bypass. A store error counts as no grant (the caller
// answers 403).
func (c Config) tokenGrant(ctx context.Context, plain string, min string) (Subject, bool) {
	if plain == "" {
		return Subject{}, false
	}
	if c.SharedToken != "" &&
		subtle.ConstantTimeCompare([]byte(plain), []byte(c.SharedToken)) == 1 {
		return Subject{Source: "shared", Actor: "shared", Scope: "admin"}, true
	}
	if c.Tokens == nil {
		return Subject{}, false
	}
	tok, err := c.Tokens.Verify(ctx, plain)
	if err != nil || tok == nil || !scopeAtLeast(tok.Scope, min) {
		return Subject{}, false
	}
	_ = c.Tokens.MarkUsed(ctx, tok.ID.String())
	return Subject{
		Source:  "token",
		Actor:   tok.Name,
		Scope:   tok.Scope,
		TokenID: tok.ID.String(),
	}, true
}

// readToken extracts a token from the canonical X-Auth-Token header,
// the Authorization: Bearer header, or a token query parameter (last
// resort, useful for browser-only tools that can't set headers).
func readToken(r *http.Request) string {
	if t := r.Header.Get("X-Auth-Token"); t != "" {
		return strings.TrimSpace(t)
	}
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(a, "Bearer "))
	}
	return strings.TrimSpace(r.URL.Query().Get("auth_token"))
}

// scopeAtLeast returns true if have grants what min requires.
// Order: admin > write > read.
func scopeAtLeast(have, min string) bool {
	rank := map[string]int{"read": 1, "write": 2, "admin": 3}
	return rank[have] >= rank[min]
}

// EffectiveMode returns the Mode the middleware acts on: ModeOpen only
// when it was set explicitly, ModeRequired otherwise (including the
// zero value).
func (c Config) EffectiveMode() Mode {
	if c.Mode == ModeOpen {
		return ModeOpen
	}
	return ModeRequired
}

// Open reports whether a request without a credential is let through
// right now: the mode is ModeOpen AND no credential source is
// configured. It is what the middleware consults on every request, and
// what /api/config/effective reports as auth_open so the SPA can show
// that the API is unauthenticated.
func (c Config) Open(ctx context.Context) bool {
	return c.Mode == ModeOpen && c.SharedToken == "" && c.bypassActive(ctx)
}

// ValidateStartup is called once by cmd/api before it serves traffic.
// In ModeOpen it always passes. In ModeRequired it returns
// ErrNoCredentialSource when nothing could authenticate a request,
// i.e. when all three hold:
//
//   - SharedToken is empty (no FLOWSCOPE_AUTH_TOKEN_REF / FLOWSCOPE_AUTH_TOKEN),
//   - Sessions is nil (no FLOWSCOPE_SESSION_KEY_REF / FLOWSCOPE_SESSION_KEY,
//     so OIDC login is off), and
//   - the API token store is nil or holds no active token.
//
// Such an api would answer 401 to everything and could not be
// bootstrapped (minting a token needs an admin credential), so it is
// better to stop with a clear error. If the token store cannot be
// read the count error is returned: the api cannot tell whether a
// credential exists, and the orchestrator restarts it.
//
// A session key counts as a source even though OIDC itself is enabled
// in Settings: the middleware already treats a wired Sessions as
// "auth is configured" (see bypassActive).
func (c Config) ValidateStartup(ctx context.Context) error {
	if c.EffectiveMode() == ModeOpen {
		return nil
	}
	if c.SharedToken != "" || c.Sessions != nil {
		return nil
	}
	if c.Tokens == nil {
		return ErrNoCredentialSource
	}
	n, err := c.Tokens.CountActive(ctx)
	if err != nil {
		return fmt.Errorf("authz: count active api tokens: %w", err)
	}
	if n == 0 {
		return ErrNoCredentialSource
	}
	return nil
}

// bypassActive reports whether the "no auth configured" fallback
// should fire. It is only consulted in ModeOpen on the SharedToken==""
// branch, so the DB hit is paid only on dev / bootstrap stacks. A nil Tokens
// store is treated as "no per-token mode wired" and counts as empty.
// A non-nil store is queried for its active-row count; an error from
// the store is logged and treated as "non-empty" so the gate fails
// closed rather than opening on a transient outage.
func (c Config) bypassActive(ctx context.Context) bool {
	// OIDC session auth configured means auth IS configured: a missing
	// or invalid cookie must be rejected, not waved through as admin.
	// Bootstrap such a deployment with FLOWSCOPE_AUTH_TOKEN or a minted
	// API token before relying on OIDC login.
	if c.Sessions != nil {
		return false
	}
	if c.Tokens == nil {
		return true
	}
	n, err := c.Tokens.CountActive(ctx)
	if err != nil {
		slog.Warn("authz: api_tokens CountActive failed; treating store as non-empty (fail-closed)",
			"err", err,
		)
		return false
	}
	return n == 0
}
