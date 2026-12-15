package store

import (
	"strings"
	"testing"
)

// Migration 000030 as the runner will execute it: four statements,
// each adding one column to oidc_config and safe to replay. What
// ClickHouse makes of them is checked by the integration test
// (oidc_access_migration_integration_test.go); this catches a comment
// or a stray semicolon breaking the file apart, without a database.
func TestOIDCAccessMigration_Statements(t *testing.T) {
	body, err := migrationsFS.ReadFile("migrations/000030_oidc_access.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	stmts := splitStatements(string(body))
	want := []string{
		"allowed_domains Array(String) DEFAULT []",
		"default_scope LowCardinality(String) DEFAULT 'read'",
		"admin_emails Array(String) DEFAULT []",
		"require_email_verified UInt8 DEFAULT 1",
	}
	if len(stmts) != len(want) {
		t.Fatalf("statements = %d, want %d:\n%s", len(stmts), len(want), strings.Join(stmts, "\n---\n"))
	}
	for i, stmt := range stmts {
		flat := strings.Join(strings.Fields(stmt), " ")
		if !strings.HasPrefix(flat, "ALTER TABLE oidc_config ADD COLUMN IF NOT EXISTS ") {
			t.Errorf("statement %d is not an idempotent ADD COLUMN on oidc_config: %q", i, flat)
		}
		if !strings.HasSuffix(flat, want[i]) {
			t.Errorf("statement %d = %q, want it to end with %q", i, flat, want[i])
		}
	}
}
