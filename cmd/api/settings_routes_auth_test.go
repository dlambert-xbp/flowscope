package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// scopedTokens is an APITokensStore with one token per scope. Only
// Verify / MarkUsed / CountActive are reachable from the middleware.
type scopedTokens struct{ byPlain map[string]string }

func (s *scopedTokens) List(context.Context) ([]settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (s *scopedTokens) Get(context.Context, string) (*settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (s *scopedTokens) Create(context.Context, string, string, string) (*settings.APIToken, error) {
	return nil, errors.New("not implemented")
}
func (s *scopedTokens) Revoke(context.Context, string, string) error {
	return errors.New("not implemented")
}
func (s *scopedTokens) Verify(_ context.Context, plain string) (*settings.APIToken, error) {
	scope, ok := s.byPlain[plain]
	if !ok {
		return nil, settings.ErrNotFound
	}
	return &settings.APIToken{ID: uuid.New(), Name: scope, Scope: scope}, nil
}
func (s *scopedTokens) MarkUsed(context.Context, string) error  { return nil }
func (s *scopedTokens) CountActive(context.Context) (int, error) { return len(s.byPlain), nil }

// TestSettingsRoutesAuthTiers drives the REAL mountSettingsRoutes
// wiring. Only rejection paths are asserted: the handlers struct is
// zero-valued, so a handler that runs would panic — which is itself a
// test failure, proving the gate let the request through.
func TestSettingsRoutesAuthTiers(t *testing.T) {
	store := &scopedTokens{byPlain: map[string]string{
		"tok-read":  "read",
		"tok-write": "write",
	}}
	r := chi.NewRouter()
	mountSettingsRoutes(r, authz.Config{Tokens: store}, &handlers{})

	type tc struct {
		method, path string
		minScope     string // read | write | admin
	}
	routes := []tc{
		{"GET", "/api/settings/general", "read"},
		{"GET", "/api/settings/exporters/allowlist", "read"},
		{"GET", "/api/settings/alert-rules", "read"},
		{"GET", "/api/settings/advanced", "read"},
		{"GET", "/api/settings/retention", "read"},
		{"GET", "/api/settings/integrations/webhooks", "write"},
		{"GET", "/api/settings/tokens", "admin"},
		{"GET", "/api/settings/audit", "admin"},
		{"GET", "/api/settings/oidc", "admin"},
		{"PUT", "/api/settings/oidc", "admin"},
		{"POST", "/api/settings/tokens", "admin"},
		{"DELETE", "/api/settings/tokens/abc", "admin"},
		{"PUT", "/api/settings/integrations/webhooks/abc", "write"},
		{"PUT", "/api/settings/general/foo", "write"},
	}
	rank := map[string]int{"read": 1, "write": 2, "admin": 3}

	for _, c := range routes {
		// Anonymous → 401 on every settings route.
		t.Run("anon "+c.method+" "+c.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
		// Under-scoped token → 403.
		for _, have := range []string{"read", "write"} {
			if rank[have] >= rank[c.minScope] {
				continue
			}
			t.Run(have+" "+c.method+" "+c.path, func(t *testing.T) {
				req := httptest.NewRequest(c.method, c.path, nil)
				req.Header.Set("X-Auth-Token", "tok-"+have)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403", rec.Code)
				}
			})
		}
	}
}
