//go:build integration

// Integration tests for ExportFlows and the Investigate query it shares
// with QueryFlowsList.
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

	collect := func(maxRows int, dir store.FlowsListDir) ([]time.Time, bool) {
		t.Helper()
		var got []time.Time
		truncated, err := store.ExportFlows(ctx, h.Conn, tr, store.FlowsListSortObserved, dir, f, maxRows,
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
		return got, truncated
	}

	t.Run("every row, in order", func(t *testing.T) {
		got, truncated := collect(0, store.FlowsListDirAsc)
		if len(got) != 4 || truncated || !got[0].Equal(t0) || !got[3].Equal(t0.Add(3*time.Second)) {
			t.Errorf("rows = %v truncated = %v, want the 4 rows oldest first", got, truncated)
		}
	})
	t.Run("the cap truncates and says so", func(t *testing.T) {
		got, truncated := collect(3, store.FlowsListDirDesc)
		if len(got) != 3 || !truncated || !got[0].Equal(t0.Add(3*time.Second)) {
			t.Errorf("rows = %v truncated = %v, want the newest 3 and truncated", got, truncated)
		}
	})
	t.Run("exactly the cap is not truncated", func(t *testing.T) {
		if got, truncated := collect(4, store.FlowsListDirDesc); len(got) != 4 || truncated {
			t.Errorf("rows = %d truncated = %v, want 4 and not truncated", len(got), truncated)
		}
	})
	t.Run("an error from fn stops the export", func(t *testing.T) {
		stop := errors.New("disk full")
		calls := 0
		_, err := store.ExportFlows(ctx, h.Conn, tr, store.FlowsListSortObserved, store.FlowsListDirAsc, f, 0,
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
