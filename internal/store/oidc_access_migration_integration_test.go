//go:build integration

// Integration test for migration 000030: oidc_config grows
// allowed_domains, default_scope, admin_emails and
// require_email_verified.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

const oidcAccessMigration = "000030_oidc_access.sql"

// TestOIDCAccess_Migration: the four columns exist with the types and
// defaults the api relies on; a row saved before the migration (and a
// row an older api saves after it, which names only the old columns)
// reads as "nobody allowed, scope read, verified email required";
// replaying the migration changes nothing; and a row that names the
// new columns reads back what was written.
func TestOIDCAccess_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	t0 := time.Now().UTC().Truncate(time.Millisecond)
	// The insert of an api older than the migration: enabled, and no
	// word about who may sign in.
	const oldInsert = `
INSERT INTO oidc_config
   (id, enabled, issuer, client_id, client_secret_ct, redirect_uri, scopes, updated_at, updated_by)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	integration.MustExec(ctx, t, conn, oldInsert,
		"singleton", uint8(1), "https://idp.example.com", "client-1", "",
		"https://flowscope.example.com/auth/callback", "openid email profile", t0.Add(-time.Minute), "before")

	rerunMigration(ctx, t, conn, oidcAccessMigration)
	rerunMigration(ctx, t, conn, oidcAccessMigration)

	wantCols := map[string][2]string{
		"allowed_domains":        {"Array(String)", "[]"},
		"default_scope":          {"LowCardinality(String)", "'read'"},
		"admin_emails":           {"Array(String)", "[]"},
		"require_email_verified": {"UInt8", "1"},
	}
	for name, want := range wantCols {
		var colType, defaultExpr string
		if err := conn.QueryRow(ctx, `SELECT type, default_expression FROM system.columns
			WHERE database = currentDatabase() AND table = 'oidc_config' AND name = ?`, name).Scan(&colType, &defaultExpr); err != nil {
			t.Fatalf("read system.columns for oidc_config.%s: %v", name, err)
		}
		if colType != want[0] || defaultExpr != want[1] {
			t.Errorf("oidc_config.%s is %s DEFAULT %q, want %s DEFAULT %q", name, colType, defaultExpr, want[0], want[1])
		}
	}

	type row struct {
		n        uint64
		enabled  uint8
		domains  []string
		scope    string
		admins   []string
		verified uint8
		by       string
	}
	read := func(step string) row {
		t.Helper()
		var r row
		if err := conn.QueryRow(ctx, `SELECT count() FROM oidc_config FINAL`).Scan(&r.n); err != nil {
			t.Fatalf("%s: count oidc_config: %v", step, err)
		}
		if err := conn.QueryRow(ctx, `
SELECT enabled, allowed_domains, default_scope, admin_emails, require_email_verified, updated_by
FROM oidc_config FINAL WHERE id = 'singleton'`).Scan(&r.enabled, &r.domains, &r.scope, &r.admins, &r.verified, &r.by); err != nil {
			t.Fatalf("%s: read oidc_config: %v", step, err)
		}
		return r
	}
	closed := func(step string, r row, by string) {
		t.Helper()
		if r.n != 1 || r.by != by {
			t.Fatalf("%s: rows=%d updated_by=%q, want the one row saved by %q", step, r.n, r.by, by)
		}
		if r.enabled != 1 {
			t.Errorf("%s: enabled = %d, want the saved 1", step, r.enabled)
		}
		if len(r.domains) != 0 || len(r.admins) != 0 || r.scope != "read" || r.verified != 1 {
			t.Errorf("%s: domains=%v scope=%q admins=%v verified=%d, want none / read / none / 1",
				step, r.domains, r.scope, r.admins, r.verified)
		}
	}
	closed("row from before the migration", read("before"), "before")

	// A save that names the new columns.
	integration.MustExec(ctx, t, conn, `
INSERT INTO oidc_config
   (id, enabled, issuer, client_id, client_secret_ct, redirect_uri, scopes, updated_at, updated_by,
    allowed_domains, default_scope, admin_emails, require_email_verified)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"singleton", uint8(1), "https://idp.example.com", "client-1", "",
		"https://flowscope.example.com/auth/callback", "openid email profile", t0, "new",
		[]string{"example.com", "example.org"}, "write", []string{"root@example.com"}, uint8(0))
	got := read("new save")
	if got.n != 1 || got.by != "new" {
		t.Fatalf("new save: rows=%d updated_by=%q, want the one row saved by \"new\"", got.n, got.by)
	}
	if len(got.domains) != 2 || got.domains[0] != "example.com" || got.domains[1] != "example.org" ||
		got.scope != "write" || len(got.admins) != 1 || got.admins[0] != "root@example.com" || got.verified != 0 {
		t.Errorf("new save reads domains=%v scope=%q admins=%v verified=%d", got.domains, got.scope, got.admins, got.verified)
	}

	// An older api saving afterwards replaces the whole row, so the
	// new settings fall back to their defaults: closed, never wider.
	integration.MustExec(ctx, t, conn, oldInsert,
		"singleton", uint8(1), "https://idp.example.com", "client-1", "",
		"https://flowscope.example.com/auth/callback", "openid email profile", t0.Add(time.Minute), "old-api")
	closed("save by an older api after the migration", read("old api"), "old-api")
}
