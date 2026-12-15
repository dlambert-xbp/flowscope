//go:build integration

// Integration test for the OIDC settings store against a real
// ClickHouse: the sign-in policy columns of migration 000030 round-trip
// through Set and Get, and a row saved before them reads as blocked.
//
// Run with:
//
//	go test -tags=integration ./internal/settings/...
package settings_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestOIDCStore_SignInPolicyRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	store := settings.New(h.Conn, nil).OIDC

	// Never saved: disabled, nobody allowed, read, verified required.
	fresh, err := store.Get(ctx)
	if err != nil {
		t.Fatalf("get with no row: %v", err)
	}
	if fresh.Enabled || fresh.SignInBlocked || len(fresh.AllowedDomains) != 0 || fresh.DefaultScope != "read" ||
		fresh.RequireEmailVerified == nil || !*fresh.RequireEmailVerified {
		t.Errorf("config with no row = %+v", fresh)
	}

	// A row saved by an api older than migration 000030: enabled, and
	// nothing about who may sign in. It reads as blocked.
	integration.MustExec(ctx, t, h.Conn, `
INSERT INTO oidc_config
   (id, enabled, issuer, client_id, client_secret_ct, redirect_uri, scopes, updated_at, updated_by)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"singleton", uint8(1), "https://idp.example.com", "client-1", "",
		"https://flowscope.example.com/auth/callback", "openid email profile",
		time.Now().UTC().Add(-time.Minute), "before")
	old, err := store.Get(ctx)
	if err != nil {
		t.Fatalf("get old row: %v", err)
	}
	if !old.Enabled || !old.SignInBlocked {
		t.Errorf("old enabled row: enabled=%v sign_in_blocked=%v, want true / true", old.Enabled, old.SignInBlocked)
	}
	if old.AllowedDomains == nil || len(old.AllowedDomains) != 0 || old.AdminEmails == nil || len(old.AdminEmails) != 0 {
		t.Errorf("old row lists = %v / %v, want empty and non-nil", old.AllowedDomains, old.AdminEmails)
	}
	if old.DefaultScope != "read" || old.RequireEmailVerified == nil || !*old.RequireEmailVerified {
		t.Errorf("old row scope=%q verified=%v, want read / true", old.DefaultScope, old.RequireEmailVerified)
	}

	// Saving it enabled without a domain is refused and stores nothing.
	err = store.Set(ctx, settings.OIDCConfig{
		Enabled: true, Issuer: "https://idp.example.com", ClientID: "client-1",
		RedirectURI: "https://flowscope.example.com/auth/callback",
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "allowed_domains") {
		t.Fatalf("enabled with no domains: err = %v, want a refusal naming allowed_domains", err)
	}
	if again, _ := store.Get(ctx); again == nil || again.UpdatedBy != "before" {
		t.Errorf("a refused save changed the row: %+v", again)
	}

	// A full save round-trips in its stored form.
	off := false
	if err := store.Set(ctx, settings.OIDCConfig{
		Enabled: true, Issuer: "https://idp.example.com", ClientID: "client-1",
		RedirectURI:          "https://flowscope.example.com/auth/callback",
		AllowedDomains:       []string{" Example.COM", "@example.org", "example.com"},
		DefaultScope:         "write",
		AdminEmails:          []string{"Root@Example.com", "o'brien@example.org"},
		RequireEmailVerified: &off,
	}, "test"); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := store.Get(ctx)
	if err != nil {
		t.Fatalf("get saved: %v", err)
	}
	if want := []string{"example.com", "example.org"}; !reflect.DeepEqual(got.AllowedDomains, want) {
		t.Errorf("allowed_domains = %v, want %v", got.AllowedDomains, want)
	}
	// The apostrophe checks the driver's quoting of array elements.
	if want := []string{"root@example.com", "o'brien@example.org"}; !reflect.DeepEqual(got.AdminEmails, want) {
		t.Errorf("admin_emails = %v, want %v", got.AdminEmails, want)
	}
	if got.DefaultScope != "write" {
		t.Errorf("default_scope = %q, want write", got.DefaultScope)
	}
	if got.RequireEmailVerified == nil || *got.RequireEmailVerified {
		t.Errorf("require_email_verified = %v, want the saved false", got.RequireEmailVerified)
	}
	if !got.Enabled || got.SignInBlocked {
		t.Errorf("enabled=%v sign_in_blocked=%v, want true / false", got.Enabled, got.SignInBlocked)
	}

	// Disabling with every list emptied is a valid save, and is not
	// "blocked": there is no sign-in to block.
	time.Sleep(5 * time.Millisecond) // a later updated_at than the save above
	if err := store.Set(ctx, settings.OIDCConfig{Enabled: false}, "test"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	offCfg, err := store.Get(ctx)
	if err != nil {
		t.Fatalf("get disabled: %v", err)
	}
	if offCfg.Enabled || offCfg.SignInBlocked || len(offCfg.AllowedDomains) != 0 {
		t.Errorf("disabled config = %+v", offCfg)
	}
	if offCfg.RequireEmailVerified == nil || !*offCfg.RequireEmailVerified {
		t.Errorf("require_email_verified after a save that omitted it = %v, want true", offCfg.RequireEmailVerified)
	}
}
