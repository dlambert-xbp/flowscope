//go:build integration

// Integration tests for the flow export (OpenFlowsExport, ExportFlows,
// CountFlowsExport) and the Investigate query it shares with
// QueryFlowsList.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestExportFlows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)
	insertObserved(ctx, t, h.Conn, t0, t0.Add(time.Second), t0.Add(2*time.Second), t0.Add(3*time.Second))
	tr := store.AbsoluteRange(t0.Add(-time.Minute), t0.Add(time.Minute))
	f := store.FlowFilter{Exporter: "192.0.2.1"}

	collect := func(limit int, dir store.FlowsListDir) []time.Time {
		t.Helper()
		var got []time.Time
		err := store.ExportFlows(ctx, h.Conn, tr, store.FlowsListSortObserved, dir, f, limit,
			func(rf store.RecentFlow) error {
				if rf.Exporter != "192.0.2.1" || rf.SrcAddr != "198.51.100.1" || rf.DstAddr != "203.0.113.1" {
					t.Errorf("row addresses = %s %s %s", rf.Exporter, rf.SrcAddr, rf.DstAddr)
				}
				got = append(got, rf.Observed.UTC())
				return nil
			})
		if err != nil {
			t.Fatalf("ExportFlows: %v", err)
		}
		return got
	}

	t.Run("every row, in order", func(t *testing.T) {
		got := collect(0, store.FlowsListDirAsc)
		if len(got) != 4 || !got[0].Equal(t0) || !got[3].Equal(t0.Add(3*time.Second)) {
			t.Errorf("rows = %v, want the 4 rows oldest first", got)
		}
	})
	t.Run("a limit stops the export there", func(t *testing.T) {
		got := collect(3, store.FlowsListDirDesc)
		if len(got) != 3 || !got[0].Equal(t0.Add(3*time.Second)) {
			t.Errorf("rows = %v, want the newest 3", got)
		}
	})
	t.Run("the count is the rows an export holds", func(t *testing.T) {
		n, err := store.CountFlowsExport(ctx, h.Conn, tr, f)
		if err != nil || n != 4 {
			t.Errorf("count = %d, err = %v; want 4", n, err)
		}
		n, err = store.CountFlowsExport(ctx, h.Conn, tr, store.FlowFilter{Exporter: "192.0.2.99"})
		if err != nil || n != 0 {
			t.Errorf("count for an exporter with no flows = %d, err = %v; want 0", n, err)
		}
		if _, err := store.CountFlowsExport(ctx, h.Conn, tr, store.FlowFilter{Exporter: "not-an-ip"}); err == nil {
			t.Error("count with a bad filter returned no error")
		}
	})
	t.Run("closing an open export early stops it", func(t *testing.T) {
		e, err := store.OpenFlowsExport(ctx, h.Conn, tr, store.FlowsListSortObserved, store.FlowsListDirAsc, f, 0)
		if err != nil {
			t.Fatalf("OpenFlowsExport: %v", err)
		}
		rf, ok, err := e.Next()
		if err != nil || !ok || !rf.Observed.UTC().Equal(t0) {
			t.Errorf("first row = %+v, ok = %v, err = %v; want the oldest row", rf, ok, err)
		}
		e.Close()
		// The connection it held is free again.
		if n, err := store.CountFlowsExport(ctx, h.Conn, tr, f); err != nil || n != 4 {
			t.Errorf("after Close: count = %d, err = %v; want 4", n, err)
		}
	})
	t.Run("a bad filter fails before the query", func(t *testing.T) {
		if _, err := store.OpenFlowsExport(ctx, h.Conn, tr, store.FlowsListSortObserved, store.FlowsListDirAsc, store.FlowFilter{Exporter: "not-an-ip"}, 0); err == nil {
			t.Error("OpenFlowsExport with a bad filter returned no error")
		}
	})
	t.Run("an error from fn stops the export", func(t *testing.T) {
		stop := errors.New("disk full")
		calls := 0
		err := store.ExportFlows(ctx, h.Conn, tr, store.FlowsListSortObserved, store.FlowsListDirAsc, f, 0,
			func(store.RecentFlow) error {
				calls++
				return stop
			})
		if !errors.Is(err, stop) || calls != 1 {
			t.Errorf("err = %v after %d calls, want the fn error after 1", err, calls)
		}
	})
	t.Run("the paged list reads the same rows", func(t *testing.T) {
		page, err := store.QueryFlowsList(ctx, h.Conn, tr, 2, 1, store.FlowsListSortObserved, store.FlowsListDirAsc, f)
		if err != nil {
			t.Fatalf("QueryFlowsList: %v", err)
		}
		if len(page) != 2 || !page[0].Observed.UTC().Equal(t0.Add(time.Second)) || page[0].Exporter != "192.0.2.1" {
			t.Errorf("page = %+v, want rows 2 and 3", page)
		}
	})
}

// An export's sort may spill to ClickHouse's disk, but only up to a
// cap: past it the query fails instead of filling the volume flows are
// stored on. Shrunk here so four rows spill and exceed it.
func TestExportFlows_SpillIsCapped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)
	insertObserved(ctx, t, h.Conn, t0, t0.Add(time.Second), t0.Add(2*time.Second), t0.Add(3*time.Second))
	tr := store.AbsoluteRange(t0.Add(-time.Minute), t0.Add(time.Minute))
	f := store.FlowFilter{Exporter: "192.0.2.1"}
	export := func() (int, error) {
		n := 0
		err := store.ExportFlows(ctx, h.Conn, tr, store.FlowsListSortObserved, store.FlowsListDirAsc, f, 0,
			func(store.RecentFlow) error {
				n++
				return nil
			})
		return n, err
	}

	// Spilling alone changes nothing about the rows.
	t.Cleanup(store.SetFlowsExportSettingForTest("max_bytes_before_external_sort", int64(1)))
	if n, err := export(); err != nil || n != 4 {
		t.Fatalf("export with a spilled sort: %d rows, err = %v; want 4", n, err)
	}
	// With no room to spill into, the query fails.
	t.Cleanup(store.SetFlowsExportSettingForTest("max_temporary_data_on_disk_size_for_query", int64(1)))
	if n, err := export(); err == nil {
		t.Fatalf("export past the spill cap returned %d rows and no error", n)
	}
	// The connection is usable afterwards.
	if n, err := store.CountFlowsExport(ctx, h.Conn, tr, f); err != nil || n != 4 {
		t.Errorf("after the failed export: count = %d, err = %v; want 4", n, err)
	}
}
