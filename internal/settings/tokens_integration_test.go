//go:build integration

// Integration test for the API token store against a real ClickHouse:
// a minted token is accepted, a revoked or unknown one is not. Before
// this test existed nothing ran Verify against a real row, and no
// minted token was ever accepted (see tokenExpired).
//
// Run with:
//
//	go test -tags=integration ./internal/settings/...
package settings_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestAPITokens_MintVerifyRevoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	tokens := settings.New(h.Conn, nil).APITokens

	if n, err := tokens.CountActive(ctx); err != nil || n != 0 {
		t.Fatalf("CountActive before minting = %d, %v; want 0, nil", n, err)
	}
	minted, err := tokens.Create(ctx, "e2e", "admin", "test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if minted.Plaintext == "" {
		t.Fatal("Create returned no plaintext")
	}
	if n, err := tokens.CountActive(ctx); err != nil || n != 1 {
		t.Fatalf("CountActive after minting = %d, %v; want 1, nil", n, err)
	}

	// The token just minted, which has no expiry, gets in.
	got, err := tokens.Verify(ctx, minted.Plaintext)
	if err != nil {
		t.Fatalf("Verify(minted token): %v; want it accepted", err)
	}
	if got.ID != minted.ID || got.Scope != "admin" || got.Name != "e2e" {
		t.Errorf("Verify = id %s scope %q name %q; want id %s scope admin name e2e", got.ID, got.Scope, got.Name, minted.ID)
	}
	// Marking it used writes a new row version; it still gets in.
	if err := tokens.MarkUsed(ctx, minted.ID.String()); err != nil {
		t.Fatalf("MarkUsed: %v", err)
	}
	if _, err := tokens.Verify(ctx, minted.Plaintext); err != nil {
		t.Fatalf("Verify after MarkUsed: %v", err)
	}

	// Same prefix, different secret: refused.
	wrong := minted.Plaintext[:len(minted.Plaintext)-4] + "AAAA"
	if wrong == minted.Plaintext {
		wrong = minted.Plaintext[:len(minted.Plaintext)-4] + "BBBB"
	}
	if _, err := tokens.Verify(ctx, wrong); !errors.Is(err, settings.ErrNotFound) {
		t.Errorf("Verify(wrong secret) = %v; want ErrNotFound", err)
	}
	if _, err := tokens.Verify(ctx, "not-a-token"); !errors.Is(err, settings.ErrNotFound) {
		t.Errorf("Verify(not a token) = %v; want ErrNotFound", err)
	}

	// Revoked: refused, and no longer counted. Row versions are told
	// apart by a time bound to the whole second.
	time.Sleep(1100 * time.Millisecond)
	if err := tokens.Revoke(ctx, minted.ID.String(), "test"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := tokens.Verify(ctx, minted.Plaintext); !errors.Is(err, settings.ErrNotFound) {
		t.Errorf("Verify(revoked token) = %v; want ErrNotFound", err)
	}
	if n, err := tokens.CountActive(ctx); err != nil || n != 0 {
		t.Fatalf("CountActive after revoking = %d, %v; want 0, nil", n, err)
	}
}
