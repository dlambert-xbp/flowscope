//go:build integration

// Integration test for the exporter allowlist store against a real
// ClickHouse: enabled_changed_at (migration 000023) is set when a row
// is added or its enabled flag flips, and carried forward on any other
// edit.
//
// Run with:
//
//	go test -tags=integration ./internal/settings/...
package settings_test

import (
	"context"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// TestAllowlistUpsert_EnabledChangedAt walks one row through a series
// of saves. Upsert binds its times to the whole second, so the saves are
// more than a second apart for each to get its own updated_at.
func TestAllowlistUpsert_EnabledChangedAt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	allow := settings.New(h.Conn, nil).Allowlist

	const exporter = "192.0.2.10"
	entry := settings.ExporterEntry{Exporter: exporter, Label: "edge", Enabled: true}
	var prev *settings.ExporterEntry
	save := func(step string) *settings.ExporterEntry {
		t.Helper()
		if prev != nil {
			time.Sleep(1100 * time.Millisecond)
		}
		if err := allow.Upsert(ctx, entry, "test"); err != nil {
			t.Fatalf("%s: upsert: %v", step, err)
		}
		got, err := allow.Get(ctx, exporter)
		if err != nil {
			t.Fatalf("%s: get: %v", step, err)
		}
		if prev != nil && !got.UpdatedAt.After(prev.UpdatedAt) {
			t.Fatalf("%s: updated_at = %s, want after the previous save's %s", step, got.UpdatedAt, prev.UpdatedAt)
		}
		prev = got
		return got
	}
	// moved fails unless the save stamped enabled_changed_at with its
	// own time.
	moved := func(step string, got *settings.ExporterEntry) {
		t.Helper()
		if !got.EnabledChangedAt.Equal(got.UpdatedAt) {
			t.Errorf("%s: enabled_changed_at = %s, want the save's time %s", step, got.EnabledChangedAt, got.UpdatedAt)
		}
	}
	// kept fails unless enabled_changed_at is still want.
	kept := func(step string, got *settings.ExporterEntry, want time.Time) {
		t.Helper()
		if !got.EnabledChangedAt.Equal(want) {
			t.Errorf("%s: enabled_changed_at = %s, want it kept at %s", step, got.EnabledChangedAt, want)
		}
	}

	before := time.Now().UTC().Add(-2 * time.Second)
	added := save("add")
	if after := time.Now().UTC().Add(time.Second); added.UpdatedAt.Before(before) || added.UpdatedAt.After(after) {
		t.Fatalf("add: updated_at = %s, want between %s and %s", added.UpdatedAt, before, after)
	}
	moved("add", added)

	entry.Label = "edge-1"
	kept("label edit", save("label edit"), added.EnabledChangedAt)
	entry.Notes = "rack 4"
	kept("notes edit", save("notes edit"), added.EnabledChangedAt)

	entry.Enabled = false
	muted := save("mute")
	moved("mute", muted)
	entry.Notes = "RMA"
	kept("notes edit while muted", save("notes edit while muted"), muted.EnabledChangedAt)

	entry.Enabled = true
	moved("unmute", save("unmute"))
}
