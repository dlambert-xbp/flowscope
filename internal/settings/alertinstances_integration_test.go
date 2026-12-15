//go:build integration

// Integration test for the rule-instance store's class column against
// a real ClickHouse. alert_rule_instances is a ReplacingMergeTree, so
// every write is the whole row: a write that left class out would put
// the instance back on its template's default, and what it has fired
// would move between Alerts and Flows → Anomalies without anyone
// asking. This drives every writer and checks class survives it.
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

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// newestInstanceVersion reads the class and writer of an instance's
// newest version, tombstones included: what store.SQLAnomalyOwner goes
// by, and what Get hides once the instance is deleted.
func newestInstanceVersion(ctx context.Context, t *testing.T, conn driver.Conn, id string) (class, updatedBy string) {
	t.Helper()
	const q = `SELECT class, updated_by FROM alert_rule_instances FINAL WHERE instance_id = ?`
	if err := conn.QueryRow(ctx, q, id).Scan(&class, &updatedBy); err != nil {
		t.Fatalf("newest version of %s: %v", id, err)
	}
	return class, updatedBy
}

func TestAlertInstances_ClassSurvivesEveryWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")
	instances := settings.New(h.Conn, nil).AlertInstances

	// Row versions are told apart by a time bound to the whole second,
	// so each write waits for the next one.
	nextSecond := func() { time.Sleep(1100 * time.Millisecond) }

	// Created as an anomaly on a template that is an alert by default.
	made, err := instances.Create(ctx, settings.AlertRuleInstance{
		TemplateID: "heavy_talker",
		Name:       "Backup window",
		Enabled:    true,
		Severity:   "warning",
		Class:      "anomaly",
	}, "alice")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if made.Class != "anomaly" {
		t.Errorf("Create returned class %q, want anomaly", made.Class)
	}
	got, err := instances.Get(ctx, made.InstanceID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Class != "anomaly" || got.TemplateID != "heavy_talker" || got.Name != "Backup window" || got.UpdatedBy != "alice" {
		t.Errorf("Get = class %q template %q name %q by %q; want anomaly, heavy_talker, Backup window, alice",
			got.Class, got.TemplateID, got.Name, got.UpdatedBy)
	}
	listClass := func(list []settings.AlertRuleInstance, id string) (string, bool) {
		for _, in := range list {
			if in.InstanceID == id {
				return in.Class, true
			}
		}
		return "", false
	}
	all, err := instances.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if class, ok := listClass(all, made.InstanceID); !ok || class != "anomaly" {
		t.Errorf("List: class %q (listed %v), want anomaly", class, ok)
	}
	byTemplate, err := instances.ListByTemplate(ctx, "heavy_talker")
	if err != nil {
		t.Fatalf("ListByTemplate: %v", err)
	}
	if class, ok := listClass(byTemplate, made.InstanceID); !ok || class != "anomaly" {
		t.Errorf("ListByTemplate: class %q (listed %v), want anomaly", class, ok)
	}

	// An edit of something else, sent with the row as read, keeps it.
	nextSecond()
	edit := *got
	edit.Name = "Backup window (nightly)"
	if _, err := instances.Update(ctx, edit, "bob"); err != nil {
		t.Fatalf("Update (rename): %v", err)
	}
	got, err = instances.Get(ctx, made.InstanceID)
	if err != nil {
		t.Fatalf("Get after rename: %v", err)
	}
	if got.Class != "anomaly" || got.Name != "Backup window (nightly)" {
		t.Errorf("after rename: class %q name %q; want anomaly, Backup window (nightly)", got.Class, got.Name)
	}

	// An empty class is a choice too: back to the template's default.
	nextSecond()
	edit = *got
	edit.Class = ""
	if _, err := instances.Update(ctx, edit, "bob"); err != nil {
		t.Fatalf("Update (class cleared): %v", err)
	}
	if got, err = instances.Get(ctx, made.InstanceID); err != nil {
		t.Fatalf("Get after clearing: %v", err)
	}
	if got.Class != "" {
		t.Fatalf("after clearing: class %q, want empty", got.Class)
	}

	// A class that is none of the three is refused and nothing is
	// written.
	edit = *got
	edit.Class = "notice"
	if _, err := instances.Update(ctx, edit, "bob"); err == nil {
		t.Error("Update with class notice: no error")
	}
	if _, err := instances.Create(ctx, settings.AlertRuleInstance{
		TemplateID: "heavy_talker", Name: "Refused", Class: "notice",
	}, "bob"); err == nil {
		t.Error("Create with class notice: no error")
	}
	if got, err = instances.Get(ctx, made.InstanceID); err != nil {
		t.Fatalf("Get after a refused class: %v", err)
	}
	if got.Class != "" {
		t.Fatalf("after a refused class: class %q, want empty", got.Class)
	}
	if all, err = instances.List(ctx); err != nil || len(all) != 1 {
		t.Fatalf("List after a refused create: %d instances, %v; want 1, nil", len(all), err)
	}

	// Deleted while an anomaly: the tombstone is the newest version,
	// and it still says anomaly, so what the instance fired stays
	// under Flows → Anomalies.
	nextSecond()
	edit = *got
	edit.Class = "anomaly"
	if _, err := instances.Update(ctx, edit, "bob"); err != nil {
		t.Fatalf("Update (anomaly again): %v", err)
	}
	nextSecond()
	if err := instances.Delete(ctx, made.InstanceID, "bob"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := instances.Get(ctx, made.InstanceID); !errors.Is(err, settings.ErrNotFound) {
		t.Errorf("Get after Delete = %v; want ErrNotFound", err)
	}
	if class, by := newestInstanceVersion(ctx, t, h.Conn, made.InstanceID); class != "anomaly" || by != "__deleted__" {
		t.Errorf("newest version after Delete: class %q by %q; want anomaly, __deleted__", class, by)
	}

	// A seed is written without a class, and the legacy rule editor's
	// write (EnsureSeed, then Update of the row it returned) keeps the
	// class an operator has since chosen for it.
	seed, err := instances.EnsureSeed(ctx, "heavy_talker", "Default · heavy_talker", map[string]any{}, "warning")
	if err != nil {
		t.Fatalf("EnsureSeed: %v", err)
	}
	if seed.Class != "" || !seed.IsSeed {
		t.Errorf("new seed: class %q is_seed %v; want empty, true", seed.Class, seed.IsSeed)
	}
	nextSecond()
	edit = *seed
	edit.Class = "anomaly"
	if _, err := instances.Update(ctx, edit, "alice"); err != nil {
		t.Fatalf("Update (seed to anomaly): %v", err)
	}
	nextSecond()
	seed, err = instances.EnsureSeed(ctx, "heavy_talker", "Default · heavy_talker", map[string]any{}, "critical")
	if err != nil {
		t.Fatalf("EnsureSeed of an existing seed: %v", err)
	}
	if seed.Class != "anomaly" {
		t.Fatalf("EnsureSeed of an existing seed: class %q, want anomaly", seed.Class)
	}
	seed.Severity = "critical"
	if _, err := instances.Update(ctx, *seed, "alice"); err != nil {
		t.Fatalf("Update (seed severity): %v", err)
	}
	got, err = instances.Get(ctx, seed.InstanceID)
	if err != nil {
		t.Fatalf("Get seed: %v", err)
	}
	if got.Class != "anomaly" || got.Severity != "critical" || !got.IsSeed {
		t.Errorf("seed after the legacy editor's write: class %q severity %q is_seed %v; want anomaly, critical, true",
			got.Class, got.Severity, got.IsSeed)
	}
}
