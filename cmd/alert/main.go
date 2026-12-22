// Command alert runs the FlowScope alert engine. It evaluates the
// built-in rule set on a ticker and writes alert state transitions to
// the alert_events table. The api service reads from that table to
// serve /api/alerts and writes operator acks and closes to it; this
// binary reads it back only to restore state on a new leadership term
// and to honor operator closes.
//
// In the same process the webhook dispatcher polls alert_events for
// opened, escalated and closed transitions and fans out to enabled
// webhook_endpoints (Slack / Teams / PagerDuty / HTTP). Co-locating
// the dispatcher with the engine keeps the deploy footprint at one
// binary.
//
// Both loops run inside a ClickHouse-backed leader lease
// (internal/leaderlease). Followers stay idle until they win the
// lease; loss of lease cancels the leader's child context so engine
// + dispatcher stop gracefully. Operators can therefore set
// alert.replicas > 1 in the Helm chart for HA without dupe-firing.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	// The zone database, embedded: top_talker_baseline_anomaly judges
	// days and hours in the site's timezone (Settings → General), and
	// which names that can be must not depend on the image having
	// /usr/share/zoneinfo.
	_ "time/tzdata"

	"github.com/dlambert-xbp/flowscope/internal/alerteng"
	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/leaderlease"
	"github.com/dlambert-xbp/flowscope/internal/notifier"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/secrets"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/snmpx"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

func main() {
	if err := run(); err != nil {
		slog.Error("alert exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parseLogLevel(os.Getenv("FLOWSCOPE_LOG_LEVEL"))}))
	slog.SetDefault(logger)

	chDSN := envOr("FLOWSCOPE_CLICKHOUSE_DSN", "")
	if chDSN == "" {
		return errors.New("FLOWSCOPE_CLICKHOUSE_DSN is required")
	}
	tickStr := envOr("FLOWSCOPE_ALERT_TICK", "10s")
	tick, err := time.ParseDuration(tickStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_ALERT_TICK %q: %w", tickStr, err)
	}
	stabilityStr := envOr("FLOWSCOPE_ALERT_STABILITY", "60s")
	stability, err := time.ParseDuration(stabilityStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_ALERT_STABILITY %q: %w", stabilityStr, err)
	}
	// The snmp service's default walk interval, read with the same
	// default and rules as cmd/snmp: device_unreachable waits three
	// walk intervals for a device whose SNMP binding sets none. A value
	// that is not positive is 60 s, as snmpx.NewScheduler makes it.
	snmpIntervalStr := envOr("FLOWSCOPE_SNMP_INTERVAL", "15m")
	snmpInterval, err := time.ParseDuration(snmpIntervalStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_SNMP_INTERVAL %q: %w", snmpIntervalStr, err)
	}
	if snmpInterval <= 0 {
		snmpInterval = 60 * time.Second
	}
	metricsAddr := envOr("FLOWSCOPE_METRICS_ADDR", ":9101")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	conn, err := store.Open(ctx, chDSN)
	if err != nil {
		return fmt.Errorf("clickhouse open: %w", err)
	}
	defer conn.Close()

	if err := store.Migrate(ctx, conn); err != nil {
		return fmt.Errorf("clickhouse migrate: %w", err)
	}

	go func() {
		if err := obs.ServeMetrics(ctx, metricsAddr); err != nil {
			slog.Error("metrics server exited", "err", err)
		}
	}()

	settingsStore := settings.New(conn, nil)
	registry := alerteng.BuildTemplateRegistry().WithSNMPWalkInterval(snmpInterval)
	rules, version, err := alerteng.LoadInstanceRules(ctx, settingsStore.AlertInstances, registry)
	if err != nil {
		slog.Warn("alert: initial instance load failed, using defaults", "err", err)
		rules = alerteng.DefaultRules()
		version = time.Time{}
	}
	slog.Info("alert engine starting",
		"rules", len(rules),
		"tick", tick.String(),
		"stability", stability.String(),
		"snmp_interval", snmpInterval.String(),
		"metrics", metricsAddr,
		"settings_version", version,
	)

	engine := alerteng.New(conn, rules, tick).
		WithInstanceSource(settingsStore.AlertInstances, registry, version).
		WithStabilityWindow(stability)

	// Webhook dispatcher runs alongside the engine. It is independent
	// — the engine writes events; the dispatcher reads them and fans
	// out. Both share the same ClickHouse connection. Master key
	// resolution is delegated to internal/secrets
	// (FLOWSCOPE_SNMP_KEY_REF preferred, legacy FLOWSCOPE_SNMP_KEY as
	// a deprecation-warned fallback). When the master is unset the
	// dispatcher logs a warning and skips endpoints that store
	// secrets, since secret_ct can't be decrypted without the master.
	mk, err := secrets.ResolveSNMPMaster(ctx)
	if err != nil {
		return fmt.Errorf("snmp master key: %w", err)
	}
	var crypter *snmpx.Crypter
	if mk != "" {
		c, err := snmpx.NewCrypter(mk)
		if err != nil {
			return fmt.Errorf("snmp crypter: %w", err)
		}
		crypter = c
		slog.Info("alert: webhook secret decryption enabled",
			"master_fp", secrets.Fingerprint(mk),
		)
	} else {
		slog.Warn("FLOWSCOPE_SNMP_KEY_REF / FLOWSCOPE_SNMP_KEY not set — webhook dispatcher will skip endpoints with secrets (PagerDuty / authenticated HTTP)")
	}

	dispTickStr := envOr("FLOWSCOPE_NOTIFIER_TICK", "5s")
	dispTick, err := time.ParseDuration(dispTickStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_NOTIFIER_TICK %q: %w", dispTickStr, err)
	}
	auditW := audit.NewClickHouseWriter(conn)
	disp := notifier.New(conn, crypter, auditW).WithTick(dispTick)

	// Leader election (P0 #5). Two replicas would dupe-fire BOTH the
	// engine and the dispatcher; a ClickHouse-backed lease ensures
	// exactly one replica runs the loops at any moment. Tunables
	// expose TTL + renew cadence so operators can balance failover
	// latency against ClickHouse write traffic.
	leaseTTLStr := envOr("FLOWSCOPE_ALERT_LEASE_TTL", "30s")
	leaseTTL, err := time.ParseDuration(leaseTTLStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_ALERT_LEASE_TTL %q: %w", leaseTTLStr, err)
	}
	leaseRenewStr := envOr("FLOWSCOPE_ALERT_LEASE_RENEW", "10s")
	leaseRenew, err := time.ParseDuration(leaseRenewStr)
	if err != nil {
		return fmt.Errorf("invalid FLOWSCOPE_ALERT_LEASE_RENEW %q: %w", leaseRenewStr, err)
	}
	lease := leaderlease.New(leaderlease.FromConn(conn), leaderlease.Config{
		Name:          "alert",
		TTL:           leaseTTL,
		RenewInterval: leaseRenew,
	})
	slog.Info("alert: leader-lease configured",
		"name", lease.Name(),
		"holder", lease.Holder(),
		"ttl", leaseTTL.String(),
		"renew", leaseRenew.String(),
	)

	onBecomeLeader := func(leaderCtx context.Context) error {
		slog.Info("alert: became leader — starting engine + dispatcher")
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := disp.Run(leaderCtx); err != nil {
				slog.Error("notifier: dispatcher exited with error", "err", err)
			}
		}()
		engineErr := engine.Run(leaderCtx)
		wg.Wait()
		// engine.Run / disp.Run return nil on ctx cancellation. Surface
		// only real errors — the periodic "lease lost, cancel child"
		// path is not an error.
		if engineErr != nil && leaderCtx.Err() == nil {
			return engineErr
		}
		return nil
	}

	return lease.Run(ctx, onBecomeLeader)
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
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
