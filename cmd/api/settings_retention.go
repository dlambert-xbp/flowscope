package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Saving a retention setting sets the TTL of the tables it drives
// (store.RetentionTargets) in the same request, through
// store.ApplyRetention, the code cmd/init runs: an ALTER that changes
// the TTL expression only, then, when the TTL changed, MATERIALIZE TTL
// queued without waiting. Neither rewrites data inside the request;
// ClickHouse drops the rows past the new TTL in the background and
// GET /api/settings/retention shows it running.
//
// The response waits for those statements, bounded by
// retentionApplyTimeout, so it can say per table whether the TTL is in
// force: each is metadata only and normally answers in milliseconds,
// and a PUT that answered before knowing would leave a failure to be
// found later. The work runs on a context detached from the client's,
// so a browser that gives up does not cancel an ALTER half way through
// the tables; ClickHouse itself gives up waiting for a table lock after
// retentionLockAcquireSeconds, so a statement does not stay queued on
// the server after the request has answered.
const (
	retentionApplyTimeout       = 20 * time.Second
	retentionLockAcquireSeconds = 15
)

// retentionFailure is one table whose TTL could not be set.
type retentionFailure struct {
	Table string `json:"table"`
	Error string `json:"error"`
}

// applyRetentionSetting answers a saved retention setting: it applies
// the stored value to every table the setting drives and answers 200
// with what was applied, or 500 naming each table that failed. The
// setting stays saved either way: saving again retries, and cmd/init
// applies it on its next run. Each failure is logged and counted in
// flowscope_retention_apply_failures_total{table}.
func (h *handlers) applyRetentionSetting(w http.ResponseWriter, r *http.Request, v settings.AppSettingValue) {
	applied, failed := h.applyRetention(r, v.Name)
	if applied == nil {
		applied = []store.RetentionApplied{}
	}
	body := map[string]any{"name": v.Name, "value": v.Value, "applied": applied}
	if len(failed) == 0 {
		writeJSON(w, http.StatusOK, body)
		return
	}
	parts := make([]string, 0, len(failed))
	for _, f := range failed {
		parts = append(parts, f.Table+": "+f.Error)
	}
	body["failed"] = failed
	body["error"] = fmt.Sprintf("%s was saved, but its TTL could not be set on %s; save again to retry",
		v.Name, strings.Join(parts, "; "))
	writeJSON(w, http.StatusInternalServerError, body)
}

// applyRetention sets the TTL of the setting's tables to the setting's
// stored value. h.retentionMu makes the read of the stored value and
// the ALTERs one step, so two saves of the same setting at once leave
// the TTL at the value stored last (within this replica; a difference
// left by two replicas shows in GET /api/settings/retention).
func (h *handlers) applyRetention(r *http.Request, setting string) ([]store.RetentionApplied, []retentionFailure) {
	targets := store.RetentionTargetsFor(setting)
	fail := func(table string, err error) retentionFailure {
		obs.RetentionApplyFailuresTotal.WithLabelValues(table).Inc()
		slog.Error("retention: could not set table TTL",
			"setting", setting, "table", table, "err", err)
		return retentionFailure{Table: table, Error: err.Error()}
	}
	if h.conn == nil {
		var failed []retentionFailure
		for _, t := range targets {
			failed = append(failed, fail(t.Table, fmt.Errorf("no ClickHouse connection")))
		}
		return nil, failed
	}

	h.retentionMu.Lock()
	defer h.retentionMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), retentionApplyTimeout)
	defer cancel()
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"lock_acquire_timeout": retentionLockAcquireSeconds,
	}))

	days, err := store.ReadRetentionDays(ctx, h.conn, setting, targets[0].DefaultDays)
	if err != nil {
		var failed []retentionFailure
		for _, t := range targets {
			failed = append(failed, fail(t.Table, err))
		}
		return nil, failed
	}

	var (
		applied []store.RetentionApplied
		failed  []retentionFailure
	)
	for _, t := range targets {
		res, err := store.ApplyRetention(ctx, h.conn, t, days)
		if err != nil {
			failed = append(failed, fail(t.Table, err))
			continue
		}
		applied = append(applied, res)
		if res.Changed() {
			slog.Info("retention: table TTL set",
				"setting", setting, "table", t.Table, "days", days,
				"previous_days", res.BeforeDays, "previous_known", res.BeforeKnown,
				"rewriting", res.Rewriting)
			// Same shape as the row cmd/init writes for the same change.
			h.recordAuditCtx(ctx, r, audit.ActionUpdate, audit.ResourceRetention, t.Table,
				map[string]any{"table": t.Table, "days": res.BeforeDays, "known": res.BeforeKnown},
				map[string]any{"table": t.Table, "days": days, "setting": setting})
		}
	}
	return applied, failed
}

// retentionState returns each retention setting with, for every table
// it drives, the TTL in force, whether a TTL rewrite is still running,
// and the table's size and oldest data (store.QueryRetentionState).
// Settings → General shows it beside the inputs.
//
//	GET /api/settings/retention
func (h *handlers) retentionState(w http.ResponseWriter, r *http.Request) {
	if h.conn == nil {
		writeError(w, http.StatusServiceUnavailable, "ClickHouse unavailable")
		return
	}
	s, err := store.QueryRetentionState(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s)
}
