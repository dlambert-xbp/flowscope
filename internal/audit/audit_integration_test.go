//go:build integration

// Integration test for the audit ledger: an event written through the
// ClickHouse writer can be read back through the reader.
//
// Run with:
//
//	go test -tags=integration ./internal/audit/...
package audit_test

import (
	"context"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestClickHouseWriter_RecordsAndListsEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE audit_events")

	w := audit.NewClickHouseWriter(h.Conn)
	r := audit.NewClickHouseReader(h.Conn)

	cases := []struct {
		name   string
		srcIP  string
		wantIP string
	}{
		{"IPv4 client", "192.0.2.10", "192.0.2.10"},
		{"IPv6 client", "2001:db8::10", "2001:db8::10"},
		{"no address", "", "::"},
		{"unparseable address", "not-an-ip", "::"},
	}
	before := time.Now().UTC().Add(-time.Second)
	for _, c := range cases {
		if err := w.Record(ctx, audit.Event{
			Actor:     "tester",
			Action:    audit.ActionDelete,
			Resource:  audit.ResourceDevice,
			Target:    c.name,
			Before:    map[string]any{"exporter": "198.51.100.1"},
			RequestID: "req-" + c.name,
			SourceIP:  c.srcIP,
		}); err != nil {
			t.Fatalf("%s: Record: %v", c.name, err)
		}
	}

	got, err := r.List(ctx, audit.ListQuery{Resource: audit.ResourceDevice})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(cases) {
		t.Fatalf("listed %d events, want %d: %+v", len(got), len(cases), got)
	}
	byTarget := map[string]audit.LedgerEntry{}
	for _, e := range got {
		byTarget[e.Target] = e
	}
	for _, c := range cases {
		e, ok := byTarget[c.name]
		if !ok {
			t.Errorf("%s: no event listed", c.name)
			continue
		}
		if e.SourceIP != c.wantIP {
			t.Errorf("%s: source_ip = %q, want %q", c.name, e.SourceIP, c.wantIP)
		}
		if e.Actor != "tester" || e.Action != string(audit.ActionDelete) || e.RequestID != "req-"+c.name {
			t.Errorf("%s: event = %+v", c.name, e)
		}
		if e.Before != `{"exporter":"198.51.100.1"}` {
			t.Errorf("%s: before_json = %q", c.name, e.Before)
		}
		if e.Timestamp.Before(before) || e.Timestamp.After(time.Now().UTC().Add(time.Second)) {
			t.Errorf("%s: ts = %v, want about now", c.name, e.Timestamp)
		}
	}
}
