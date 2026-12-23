//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// Saving a retention setting sets the TTL of the tables it drives in
// the same request, without waiting for the rewrite of the data
// already stored: with merges (and so mutations) stopped on flows, the
// PUT still answers, the TTL is in force, and GET
// /api/settings/retention reports the rewrite as applying until merges
// resume. A value out of range is refused and changes nothing.
func TestRetentionSettingAppliesTTL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)
	conn := ch.Conn

	h := &handlers{conn: conn}
	h.settings.store = settings.New(conn, nil)
	h.settings.audit = audit.NewClickHouseWriter(conn)
	r := chi.NewRouter()
	r.Put("/api/settings/general/{name}", h.putGeneralSetting)
	r.Get("/api/settings/retention", h.retentionState)

	put := func(name, value string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/settings/general/"+name,
			bytes.NewBufferString(`{"value":`+value+`}`)))
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	state := func() store.RetentionState {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/retention", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET retention = %d: %s", rec.Code, rec.Body.String())
		}
		var s store.RetentionState
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("decode retention state: %v", err)
		}
		return s
	}
	table := func(s store.RetentionState, name string) store.RetentionTableState {
		t.Helper()
		for _, st := range s.Settings {
			for _, tb := range st.Tables {
				if tb.Table == name {
					return tb
				}
			}
		}
		t.Fatalf("table %s not in retention state", name)
		return store.RetentionTableState{}
	}
	ttl := func(name string) int {
		t.Helper()
		n, known, err := store.CurrentTTLDays(ctx, conn, name)
		if err != nil || !known {
			t.Fatalf("TTL of %s = %d, %v, %v", name, n, known, err)
		}
		return n
	}

	// Every setting and the tables it drives are listed, with the
	// migration's TTL and nothing stored yet.
	s := state()
	if len(s.Settings) != 3 || s.MinDays != 1 || s.MaxDays != 3650 {
		t.Fatalf("retention state = %+v", s)
	}
	before := ttl("flows")
	if got := table(s, "flows"); !got.TTLKnown || got.TTLDays != before || got.Applying {
		t.Fatalf("flows before = %+v, want TTL %d, not applying", got, before)
	}
	if got := table(s, "iface_counter_rollup_1m"); !got.TTLKnown || got.TTLDays != ttl("iface_counter_rollup_1m") {
		t.Fatalf("rollup before = %+v", got)
	}

	// Out of range or not a whole number: refused, TTL unchanged.
	for _, bad := range []string{`0`, `3651`, `8.5`, `"30"`, `null`} {
		if code, _ := put("flow_retention_days", bad); code != http.StatusBadRequest {
			t.Fatalf("PUT flow_retention_days %s = %d, want 400", bad, code)
		}
	}
	if got := ttl("flows"); got != before {
		t.Fatalf("a refused value changed the flows TTL to %d", got)
	}

	// One row, so the rewrite has a part to work on; merges stopped, so
	// it cannot finish.
	integration.MustExec(ctx, t, conn, `INSERT INTO flows (observed, exporter, src_addr, dst_addr)
SELECT now64(3), toIPv6('192.0.2.1'), toIPv6('198.51.100.1'), toIPv6('203.0.113.1')`)
	integration.MustExec(ctx, t, conn, `SYSTEM STOP MERGES flows`)
	t.Cleanup(func() { _ = conn.Exec(context.Background(), `SYSTEM START MERGES flows`) })

	want := before + 3
	start := time.Now()
	code, body := put("flow_retention_days", strconv.Itoa(want))
	if code != http.StatusOK {
		t.Fatalf("PUT flow_retention_days %d = %d: %v", want, code, body)
	}
	if took := time.Since(start); took > retentionApplyTimeout {
		t.Fatalf("PUT took %s", took)
	}
	applied, _ := body["applied"].([]any)
	if len(applied) != 1 {
		t.Fatalf("applied = %v, want one table", body["applied"])
	}
	if a, _ := applied[0].(map[string]any); a["table"] != "flows" || a["rewriting"] != true ||
		a["days"] != float64(want) || a["before_days"] != float64(before) {
		t.Fatalf("applied[0] = %v", applied[0])
	}
	if got := ttl("flows"); got != want {
		t.Fatalf("flows TTL after PUT = %d, want %d", got, want)
	}
	s = state()
	if got := table(s, "flows"); got.TTLDays != want || !got.Applying || got.Rows != 1 || got.Oldest == nil {
		t.Fatalf("flows after PUT = %+v, want TTL %d, applying, one row", got, want)
	}
	for _, st := range s.Settings {
		if st.Setting == "flow_retention_days" && (st.Days != want || !st.Stored) {
			t.Fatalf("flow setting = %+v, want %d stored", st, want)
		}
	}

	// The change is in the audit ledger, as cmd/init writes it.
	var audits uint64
	if err := conn.QueryRow(ctx,
		`SELECT count() FROM audit_events WHERE resource = 'retention' AND target = 'flows'`,
	).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("retention audit rows for flows = %d, %v; want 1", audits, err)
	}

	// Saving the same value again sets the same TTL and queues no
	// second rewrite.
	if code, body := put("flow_retention_days", strconv.Itoa(want)); code != http.StatusOK {
		t.Fatalf("second PUT = %d: %v", code, body)
	} else if a := body["applied"].([]any)[0].(map[string]any); a["rewriting"] != false {
		t.Fatalf("unchanged retention queued a rewrite: %v", a)
	}

	// Once merges resume the rewrite finishes.
	integration.MustExec(ctx, t, conn, `SYSTEM START MERGES flows`)
	deadline := time.Now().Add(time.Minute)
	for table(state(), "flows").Applying {
		if time.Now().After(deadline) {
			t.Fatal("flows still applying a minute after merges resumed")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// The counter setting drives the samples and their rollup.
	cwant := ttl("iface_counter_samples") + 1
	if code, body := put("counter_retention_days", strconv.Itoa(cwant)); code != http.StatusOK {
		t.Fatalf("PUT counter_retention_days = %d: %v", code, body)
	}
	for _, name := range []string{"iface_counter_samples", "iface_counter_rollup_1m"} {
		if got := ttl(name); got != cwant {
			t.Fatalf("%s TTL = %d, want %d", name, got, cwant)
		}
	}
}
