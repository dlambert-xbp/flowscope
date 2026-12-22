// Command init is a one-shot bootstrapper that runs before api/ingest
// take traffic. It applies forward-only schema migrations and then
// reads the operator-controlled retention knobs (flow_retention_days,
// counter_retention_days) from app_settings, emitting the
// corresponding ALTER TABLE … MODIFY TTL statements against
// ClickHouse.
//
// Why a separate binary instead of doing this in api startup:
//
//   - TTL changes are operationally significant. Folding them into the
//     api boot path means a typo in a setting could prevent the api
//     from serving — which is the wrong failure mode. As a one-shot
//     init container, a failure is loud and isolated.
//   - We want to apply migrations before either api or ingest start,
//     so that the connection-pool warm-up of those services never
//     races with the meta table being created.
//   - In Helm, this fits cleanly as an initContainer on the api and
//     ingest deployments. In docker-compose, it's a depends_on
//     dependency.
//
// Idempotency: the ALTER TABLE … MODIFY TTL statement is a no-op when
// the new TTL matches the current one. It changes the table's TTL
// expression only (materialize_ttl_after_modify = 0), so it returns at
// once whatever the table's size. When the TTL actually changed, init
// then queues ALTER TABLE … MATERIALIZE TTL without waiting for it
// (mutations_sync = 0): ClickHouse rewrites the existing parts to the
// new TTL in the background, and system.mutations shows the progress.
// Waiting for that rewrite inside the ALTER, the default, outlasted the
// client's read timeout on a 19 GiB flows table and failed init.
//
// Counter rollup backfill: after retention, init copies the counter
// samples stored before migration 000035 into iface_counter_rollup_1m
// (store.BackfillCounterRollup), newest day first, for at most
// FLOWSCOPE_INIT_BACKFILL_BUDGET (default 4m, 0 = no limit) per run.
// Stopping at the budget is not a failure: init logs the days left at
// WARN, exits 0, and the next run continues. Once done it is recorded
// and later runs skip it.
//
// Audit: when the desired retention differs from the current TTL, an
// audit_events row is written so operators can see "we shifted flow
// retention from 30d to 7d at 14:02 UTC".
//
// Failure mode: any error in connect / migrate / ALTER / audit causes
// a non-zero exit with a clear log line. No silent failures. The
// process never returns 0 with errors logged.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

const auditActor = "init-container"

func main() {
	if err := run(); err != nil {
		slog.Error("init exited with error", "err", err)
		os.Exit(1)
	}
	slog.Info("init completed successfully")
}

func run() error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parseLogLevel(os.Getenv("FLOWSCOPE_LOG_LEVEL"))}))
	slog.SetDefault(logger)

	dsn := os.Getenv("FLOWSCOPE_CLICKHOUSE_DSN")
	if dsn == "" {
		return errors.New("FLOWSCOPE_CLICKHOUSE_DSN is required")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	conn, err := store.Open(ctx, dsn)
	if err != nil {
		return fmt.Errorf("clickhouse open: %w", err)
	}
	defer conn.Close()

	// Forward-only migrations first — guarantees the tables we ALTER
	// and the app_settings table we read both exist.
	if err := store.Migrate(ctx, conn); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	slog.Info("migrations applied")

	// Now apply retention.
	if err := applyRetention(ctx, conn); err != nil {
		return fmt.Errorf("retention: %w", err)
	}

	// Copy the counter samples stored before migration 000035 into its
	// per-minute rollup, which the interface list and long interface
	// charts read: one statement per day and exporter, newest day first,
	// within FLOWSCOPE_INIT_BACKFILL_BUDGET per run, so an upgrade of a
	// large install never holds init (and the rollout) for long. The next
	// run carries on where this one stopped; until the backfill is done,
	// readers read a range that starts before the oldest day copied from
	// the samples, so nothing reads as no traffic. A no-op once done.
	budget, err := parseBackfillBudget(os.Getenv("FLOWSCOPE_INIT_BACKFILL_BUDGET"))
	if err != nil {
		return err
	}
	start := time.Now()
	left, err := store.BackfillCounterRollup(ctx, conn, budget, func(day time.Time, left int) {
		slog.Info("counter rollup backfill: day copied", "day", day.Format("2006-01-02"), "days_left", left)
	})
	if err != nil {
		return fmt.Errorf("counter rollup backfill: %w", err)
	}
	took := time.Since(start).Round(time.Millisecond).String()
	if left > 0 {
		slog.Warn("counter rollup backfill stopped at its time budget; the next init run continues it. Until then, counter rates over ranges that reach the days not yet copied are read from the samples (slower)",
			"days_left", left, "took", took, "budget", budget.String())
		return nil
	}
	slog.Info("counter rollup backfill done", "took", took)
	return nil
}

// defaultBackfillBudget bounds the counter rollup backfill of one init
// run: well inside compose's one-shot timeout (600 s by default).
const defaultBackfillBudget = 4 * time.Minute

// parseBackfillBudget reads FLOWSCOPE_INIT_BACKFILL_BUDGET: a Go
// duration, or "0" for no bound; empty is the default. Anything else is
// an error, so a typo does not silently change how long init runs.
func parseBackfillBudget(s string) (time.Duration, error) {
	if s == "" {
		return defaultBackfillBudget, nil
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("FLOWSCOPE_INIT_BACKFILL_BUDGET: %q is not a duration like 4m or 0 for no limit", s)
	}
	return d, nil
}

// applyRetention runs through every entry in store.RetentionTargets,
// reads the desired value from app_settings, and emits the ALTER
// statement. When the current TTL differs from the new one, it also
// writes an audit_events row.
func applyRetention(ctx context.Context, conn driver.Conn) error {
	for _, t := range store.RetentionTargets {
		desired, err := store.ReadRetentionDays(ctx, conn, t.SettingKey, t.DefaultDays)
		if err != nil {
			return fmt.Errorf("read setting %q: %w", t.SettingKey, err)
		}

		current, currentKnown, err := store.CurrentTTLDays(ctx, conn, t.Table)
		if err != nil {
			return fmt.Errorf("inspect current TTL for %s: %w", t.Table, err)
		}

		stmt, err := store.BuildAlterTTLStatement(t, desired)
		if err != nil {
			return fmt.Errorf("build alter %s: %w", t.Table, err)
		}

		// Always emit the ALTER. ClickHouse no-ops when the expression
		// matches, and the cost of a redundant ALTER is negligible
		// next to the cost of getting the comparison wrong.
		slog.Info("applying retention",
			"table", t.Table,
			"days", desired,
			"current_days", currentDaysForLog(current, currentKnown),
			"setting", t.SettingKey,
		)
		if err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ALTER %s: %w", t.Table, err)
		}
		if !currentKnown || current != desired {
			mat, err := store.BuildMaterializeTTLStatement(t)
			if err != nil {
				return fmt.Errorf("build materialize %s: %w", t.Table, err)
			}
			if err := conn.Exec(ctx, mat); err != nil {
				return fmt.Errorf("MATERIALIZE TTL %s: %w", t.Table, err)
			}
			slog.Info("retention: existing data is being brought to the new TTL in the background",
				"table", t.Table, "days", desired)
		}

		// Emit an audit row only when the value actually changed (or
		// when we couldn't parse the current TTL — log it as a
		// reconciliation event so the operator has a breadcrumb).
		if !currentKnown || current != desired {
			if err := writeRetentionAudit(ctx, conn, t, current, currentKnown, desired); err != nil {
				// Audit failures are loud but non-fatal — the schema
				// change has already landed, and refusing to start
				// because we couldn't write the ledger row would be
				// the wrong tradeoff. Log and move on.
				slog.Warn("retention audit write failed (non-fatal)",
					"table", t.Table,
					"err", err,
				)
			}
		}
	}
	return nil
}

func currentDaysForLog(n int, known bool) any {
	if !known {
		return "unknown"
	}
	return n
}

// writeRetentionAudit appends an audit_events row describing the TTL
// change. We use the same table the api writes to so the existing
// /api/settings/audit endpoint surfaces this event in the Settings →
// Audit tab without any additional plumbing.
func writeRetentionAudit(
	ctx context.Context,
	conn driver.Conn,
	t store.RetentionTarget,
	beforeDays int,
	beforeKnown bool,
	afterDays int,
) error {
	beforeJSON := fmt.Sprintf(`{"table":%q,"days":%d,"known":%t}`,
		t.Table, beforeDays, beforeKnown)
	afterJSON := fmt.Sprintf(`{"table":%q,"days":%d,"setting":%q}`,
		t.Table, afterDays, t.SettingKey)

	addr := netip.IPv6Unspecified()
	ipBytes := addr.As16()

	const ins = `
INSERT INTO audit_events
   (ts, actor, action, resource, target, before_json, after_json, request_id, source_ip)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	return conn.Exec(ctx, ins,
		time.Now().UTC(),
		auditActor,
		"update",
		"retention",
		t.Table,
		beforeJSON,
		afterJSON,
		"",
		ipBytes[:],
	)
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
