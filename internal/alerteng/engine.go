// Package alerteng implements the FlowScope alert engine.
//
// The engine evaluates a small, opinionated set of built-in Rules on
// a ticker. Each Rule is a pure function over ClickHouse: it queries
// the data plane and returns the set of currently-violating
// (scope, group_key) tuples. The engine diffs that against the last
// known open set and writes one append-only row to alert_events for
// each transition (opened, heartbeat, closed).
//
// Per VISION.md §6 — JSON rules, no DSL, no YAML inheritance, alert
// hygiene is a feature. Auto-close (rules clearing themselves when
// the condition recovers) is built in; webhook / email / syslog
// channels arrive in a follow-up slice.
package alerteng

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Severity values. Stable strings — reused as Prometheus labels and
// in the JSON contract.
const (
	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"
)

// Alert state values.
const (
	StateOpened       = "opened"
	StateHeartbeat    = "heartbeat"
	StateClosed       = "closed"
	StateAcknowledged = "acknowledged"
)

// Violation is what a Rule returns: one row per current breach. The
// engine builds (rule_id, scope, group_key) keys from these values.
type Violation struct {
	Scope    string
	GroupKey string
	Title    string
	Body     string
	Severity string
	Labels   map[string]string
}

// Rule is a single alert rule. Implementations should be cheap and
// run in a few hundred ms — the engine evaluates the full set on
// every tick.
type Rule interface {
	ID() string
	Severity() string
	Runbook() string
	Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error)
}

// IntervalRule is implemented by rules too expensive to evaluate on
// every tick (e.g. a 7-day baseline scan). The engine evaluates such a
// rule at most once per MinInterval; on the ticks in between its open
// alerts are held exactly as for a failed evaluation — no heartbeat,
// no auto-close — because the engine has no new information about it.
// A return value <= 0 means "every tick".
type IntervalRule interface {
	MinInterval() time.Duration
}

// minIntervalOf returns r's MinInterval, or 0 when r doesn't declare one.
func minIntervalOf(r Rule) time.Duration {
	if ir, ok := r.(IntervalRule); ok {
		return ir.MinInterval()
	}
	return 0
}

// StampedRule is implemented by rules whose definition can change while
// the engine runs (InstanceRule). The stamp changes whenever the
// definition does.
type StampedRule interface {
	DefinitionStamp() string
}

// definitionOf returns r's definition stamp, or "" for rules that never
// change at runtime.
func definitionOf(r Rule) string {
	if sr, ok := r.(StampedRule); ok {
		return sr.DefinitionStamp()
	}
	return ""
}

// rulesFingerprint identifies a loaded rule set: one entry per rule, its
// definition stamp (or ID), sorted. Any add, edit, disable or delete of
// an instance changes it.
func rulesFingerprint(rules []Rule) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		if s := definitionOf(r); s != "" {
			parts = append(parts, s)
		} else {
			parts = append(parts, r.ID())
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

// evalMark is when an IntervalRule last ran and which definition ran.
type evalMark struct {
	at  time.Time
	def string
}

// Engine evaluates Rules on a tick and writes alert_events rows.
type Engine struct {
	conn            driver.Conn
	tick            time.Duration
	refreshTick     time.Duration
	stabilityWindow time.Duration
	src             RuleSettingsSource         // legacy override source; nil ok
	instanceSrc     InstanceSettingsSource     // new instance-aware source; preferred when set
	registry        TemplateRegistry           // built-in templates keyed by id

	mu      sync.Mutex
	rules   []Rule    // guarded by mu
	version time.Time // max(updated_at) at the time `rules` was last loaded
	// fingerprint is rulesFingerprint(rules) for the instance source;
	// refresh swaps the rules only when it changes. Guarded by mu.
	fingerprint string
	open        map[string]openAlert // guarded by mu; key = instance_id|scope|group_key (or rule_id| when no instance)
	// lastEval records when each IntervalRule (keyed by keyOwner) was
	// last evaluated, successful or not, and which definition ran.
	// Guarded by mu. Lazily created.
	lastEval map[string]evalMark
}

type openAlert struct {
	severity   string
	openedAt   time.Time
	lastActive time.Time
	clearedAt  time.Time // zero while violating; set to now() on first clear tick
}

// New returns an Engine ready to Run. tick controls evaluation
// cadence; production setting is 5–10 seconds.
//
// src is optional. When non-nil the engine reloads rules from
// alert_rule_settings every refreshTick (default 60s) and swaps the
// in-flight rule slice when a newer max(updated_at) is observed —
// edits in the Settings UI propagate without a process restart.
func New(conn driver.Conn, rules []Rule, tick time.Duration) *Engine {
	if tick <= 0 {
		tick = 10 * time.Second
	}
	return &Engine{
		conn:            conn,
		rules:           rules,
		tick:            tick,
		refreshTick:     60 * time.Second,
		stabilityWindow: 60 * time.Second,
		open:            make(map[string]openAlert),
	}
}

// WithStabilityWindow sets the dwell time the condition must stay
// cleared before the engine fires a close event. 0 closes immediately
// on the first clear tick (legacy behavior). Production rules
// typically want 60s to absorb flapping.
func (e *Engine) WithStabilityWindow(d time.Duration) *Engine {
	if d < 0 {
		d = 0
	}
	e.stabilityWindow = d
	return e
}

// WithSettingsSource wires a live-edit source for rule overrides.
// Calling this before Run captures the initial version stamp so the
// next refresh tick only fires when an operator has actually changed
// something.
//
// Deprecated: use WithInstanceSource. Kept so callers that haven't
// migrated still get refresh-tick behavior on the legacy table.
func (e *Engine) WithSettingsSource(src RuleSettingsSource, version time.Time) *Engine {
	e.src = src
	e.version = version
	return e
}

// WithInstanceSource wires the instance-based settings source. When
// set, the refresh tick reloads from alert_rule_instances instead of
// alert_rule_settings, and the engine writes instance_id on every
// alert_events row.
func (e *Engine) WithInstanceSource(src InstanceSettingsSource, registry TemplateRegistry, version time.Time) *Engine {
	e.instanceSrc = src
	e.registry = registry
	if registry == nil {
		e.registry = BuildTemplateRegistry()
	}
	e.version = version
	e.fingerprint = rulesFingerprint(e.rules)
	return e
}

// Run blocks until ctx is cancelled. On the first tick it reconciles
// open state from the existing ledger so a restart doesn't dupe
// already-open alerts.
//
// Run may be called again on the same Engine after a previous Run
// returned (cmd/alert re-runs it on every leadership term). Open state
// is rebuilt from the ledger each time: anything held in memory from a
// previous term is stale, since another replica may have opened or
// closed alerts while this one was a follower.
func (e *Engine) Run(ctx context.Context) error {
	e.mu.Lock()
	e.open = make(map[string]openAlert)
	e.lastEval = make(map[string]evalMark) // new term: evaluate every rule on the first tick
	err := e.bootstrapOpenState(ctx)
	e.mu.Unlock()
	if err != nil {
		slog.Warn("alerteng: bootstrap open state failed", "err", err)
	}
	// A replica that wins the lease may have been a follower since
	// before an operator disabled, deleted or edited an instance, and
	// its rules are the set it loaded then. Load the current set before
	// the first tick so a new term never fires stale rules while it
	// waits for the first refresh tick.
	e.refreshRules(ctx)
	t := time.NewTicker(e.tick)
	defer t.Stop()

	var refreshC <-chan time.Time
	if e.src != nil || e.instanceSrc != nil {
		rt := time.NewTicker(e.refreshTick)
		defer rt.Stop()
		refreshC = rt.C
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			e.evaluate(ctx)
		case <-refreshC:
			e.refreshRules(ctx)
		}
	}
}

// refreshRules reloads from the active settings source and swaps the
// active rule slice when it changed: for the instance source, when the
// set of instance definitions differs (rulesFingerprint); for the legacy
// source, when max(updated_at) has advanced. Called on the refresh
// ticker; cheap when nothing has changed.
//
// When both an instance source and a legacy source are wired, the
// instance source wins — the legacy source is read only for callers
// that never migrated to instances (deprecated).
func (e *Engine) refreshRules(ctx context.Context) {
	var (
		rules   []Rule
		version time.Time
		err     error
	)
	switch {
	case e.instanceSrc != nil:
		registry := e.registry
		if registry == nil {
			registry = BuildTemplateRegistry()
		}
		rules, version, err = LoadInstanceRules(ctx, e.instanceSrc, registry)
	case e.src != nil:
		rules, version, err = LoadRules(ctx, e.src)
	default:
		return
	}
	if err != nil {
		slog.Warn("alerteng: refresh load failed", "err", err)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.instanceSrc != nil {
		// max(updated_at) over the enabled rows can't see an instance
		// being disabled or deleted: the row just leaves the set and the
		// max doesn't move. Compare the loaded set itself.
		fp := rulesFingerprint(rules)
		if fp == e.fingerprint {
			return
		}
		e.fingerprint = fp
	} else if !version.After(e.version) {
		return
	}
	e.rules = rules
	e.version = version
	slog.Info("alerteng: rules reloaded", "rules", len(rules), "version", version)
}

// evaluate runs every Rule once and reconciles open state.
//
// Open-alert keying uses (instance_id, scope, group_key) when the
// rule is an InstanceRule, falling back to (rule_id, scope, group_key)
// for legacy rules. The two key spaces never collide because the
// instance form uses instance_id (always 'inst_<uuid>' or
// 'seed_<template_id>') and the legacy form uses the bare template_id.
func (e *Engine) evaluate(ctx context.Context) {
	now := time.Now().UTC()
	e.mu.Lock()
	defer e.mu.Unlock()

	currentlyViolating := make(map[string]bool, len(e.open))
	// failedOwners holds the key owners whose rule errored this tick.
	// A failed evaluation says nothing about whether the condition
	// cleared, so their open alerts must be held, not auto-closed —
	// otherwise a ClickHouse slowdown closes (and later re-opens and
	// re-notifies) every open alert.
	//
	// Rules skipped this tick because of their MinInterval go in the
	// same map: the engine learned nothing new about them either.
	failedOwners := make(map[string]bool)
	if e.lastEval == nil {
		e.lastEval = make(map[string]evalMark)
	}

	for _, r := range e.rules {
		if iv := minIntervalOf(r); iv > 0 {
			owner := keyOwner(r)
			def := definitionOf(r)
			// The interval throttles re-running the same query; an
			// edited definition is due at once so the operator's change
			// takes effect on the next tick, not up to iv later.
			if last, ok := e.lastEval[owner]; ok && last.def == def && now.Sub(last.at) < iv {
				failedOwners[owner] = true
				continue
			}
			// Recorded before evaluating so a rule that keeps failing
			// (e.g. timing out) is also rate-limited, not retried
			// every tick.
			e.lastEval[owner] = evalMark{at: now, def: def}
		}
		violations, err := r.Evaluate(ctx, e.conn)
		if err != nil {
			slog.Warn("alerteng: rule failed", "rule", r.ID(), "err", err)
			obs.AlertRuleEvalFailuresTotal.WithLabelValues(r.ID()).Inc()
			failedOwners[keyOwner(r)] = true
			continue
		}
		instanceID := instanceIDOf(r)
		for _, v := range violations {
			key := alertKey(keyOwner(r), v.Scope, v.GroupKey)
			currentlyViolating[key] = true

			if existing, ok := e.open[key]; ok {
				// Heartbeat — already open. clearedAt resets to zero so
				// a brief clear tick followed by a re-fire doesn't count
				// against the stability window.
				e.open[key] = openAlert{
					severity:   existing.severity,
					openedAt:   existing.openedAt,
					lastActive: now,
				}
				e.write(ctx, alertRow{
					ts: now, ruleID: r.ID(), instanceID: instanceID,
					severity: existing.severity, state: StateHeartbeat,
					scope: v.Scope, groupKey: v.GroupKey, title: v.Title, body: v.Body, runbook: r.Runbook(),
					labels: v.Labels,
				})
			} else {
				severity := v.Severity
				if severity == "" {
					severity = r.Severity()
				}
				e.open[key] = openAlert{severity: severity, openedAt: now, lastActive: now}
				e.write(ctx, alertRow{
					ts: now, ruleID: r.ID(), instanceID: instanceID,
					severity: severity, state: StateOpened,
					scope: v.Scope, groupKey: v.GroupKey, title: v.Title, body: v.Body, runbook: r.Runbook(),
					labels: v.Labels,
				})
				slog.Info("alerteng: opened",
					"rule", r.ID(), "instance", instanceID, "severity", severity,
					"scope", v.Scope, "title", v.Title,
				)
			}
		}
	}

	// Close anything that was open last tick but isn't now — except
	// require stabilityWindow of continuous clearance before firing
	// the close event so a single missed eval tick doesn't dupe-fire
	// open/close on a flapping condition.
	for key, oa := range e.open {
		if currentlyViolating[key] {
			continue
		}
		if owner, _, _ := splitAlertKey(key); failedOwners[owner] {
			continue // rule errored this tick: state unknown, hold
		}
		if oa.clearedAt.IsZero() {
			oa.clearedAt = now
			e.open[key] = oa
		}
		if now.Sub(oa.clearedAt) < e.stabilityWindow {
			continue
		}
		owner, scope, groupKey := splitAlertKey(key)
		// Recover a usable rule_id for the close row. If the owner is
		// an instance_id ('inst_…' or 'seed_<template>'), the
		// template_id is recoverable from the seed prefix; otherwise
		// the owner already IS the rule_id.
		ruleID, instanceID := ruleAndInstanceFromOwner(owner)
		e.write(ctx, alertRow{
			ts: now, ruleID: ruleID, instanceID: instanceID,
			severity: oa.severity, state: StateClosed,
			scope: scope, groupKey: groupKey,
			title: "auto-closed: condition cleared",
			body:  "condition cleared at evaluation tick",
		})
		slog.Info("alerteng: closed", "rule", ruleID, "instance", instanceID, "scope", scope, "stable_for", now.Sub(oa.clearedAt))
		delete(e.open, key)
	}
}

// instanceIDOf returns the instance_id for an InstanceRule, or "" for
// legacy rules. Used to populate the alert_events.instance_id column.
func instanceIDOf(r Rule) string {
	if ir, ok := r.(InstanceRule); ok {
		return ir.InstanceID()
	}
	return ""
}

// keyOwner returns the value used as the first segment of an alert
// key — instance_id when present, rule_id otherwise. Keeps legacy
// behavior intact for tests + degraded-mode deployments.
func keyOwner(r Rule) string {
	if ir, ok := r.(InstanceRule); ok {
		return ir.InstanceID()
	}
	return r.ID()
}

// ruleAndInstanceFromOwner reverses keyOwner. Recognizes the seed-id
// form so close events for seed instances carry both the rule_id and
// the instance_id.
func ruleAndInstanceFromOwner(owner string) (ruleID, instanceID string) {
	switch {
	case strings.HasPrefix(owner, "seed_"):
		return owner[len("seed_"):], owner
	case strings.HasPrefix(owner, "inst_"):
		// We don't carry the template_id in the legacy alertKey shape
		// for operator-created instances; closing rows leave rule_id
		// blank rather than misattribute. The api lookups join on
		// instance_id where it matters.
		return "", owner
	default:
		return owner, ""
	}
}

// bootstrapOpenState reconciles the in-memory open set from the
// existing event ledger so a restart doesn't re-open alerts that
// were already open and doesn't close ones that should remain open.
//
// Open-alert bridge for the instance migration: pre-instance rows
// carry instance_id = '' on the new column (or the column is
// freshly-added and defaults to ''). Those rows are reattributed to
// the seed instance for their rule_id (instance_id = 'seed_' + rule_id)
// before being placed in the in-memory open map. Net effect: a
// post-migration restart heartbeats existing alerts under the new
// keying instead of dupe-firing close + re-open events.
func (e *Engine) bootstrapOpenState(ctx context.Context) error {
	const q = `
SELECT
    rule_id,
    instance_id,
    scope,
    group_key,
    argMax(severity, ts) AS severity,
    min(ts) AS opened_at,
    max(ts) AS last_active_at,
    argMax(state, ts) AS state
FROM alert_events
WHERE ts >= now() - INTERVAL 7 DAY
GROUP BY rule_id, instance_id, scope, group_key`
	rows, err := e.conn.Query(ctx, q)
	if err != nil {
		return fmt.Errorf("alerteng: bootstrap query: %w", err)
	}
	defer rows.Close()
	loaded := 0
	bridged := 0
	for rows.Next() {
		var (
			ruleID, instanceID, scope, groupKey, severity, state string
			openedAt, lastActiveAt                               time.Time
		)
		if err := rows.Scan(&ruleID, &instanceID, &scope, &groupKey, &severity, &openedAt, &lastActiveAt, &state); err != nil {
			return err
		}
		if state == StateClosed {
			continue
		}
		// Bridge legacy events to the seed instance for their rule_id.
		owner := instanceID
		if owner == "" && ruleID != "" {
			owner = "seed_" + ruleID
			bridged++
		} else if owner == "" {
			continue // unattributable — skip
		}
		e.open[alertKey(owner, scope, groupKey)] = openAlert{
			severity: severity, openedAt: openedAt, lastActive: lastActiveAt,
		}
		loaded++
	}
	if loaded > 0 {
		slog.Info("alerteng: bootstrap restored open alerts", "count", loaded, "bridged_pre_instance", bridged)
	}
	return rows.Err()
}

// alertRow is what the engine writes to alert_events.
type alertRow struct {
	ts                                                 time.Time
	ruleID, instanceID, severity, state, scope, groupKey string
	title, body, runbook                               string
	actor                                              string
	labels                                             map[string]string
}

func (e *Engine) write(ctx context.Context, r alertRow) {
	if r.actor == "" {
		r.actor = "engine"
	}
	if r.labels == nil {
		r.labels = map[string]string{}
	}
	if err := e.conn.AsyncInsert(ctx,
		`INSERT INTO alert_events
		   (ts, rule_id, instance_id, severity, state, scope, group_key, title, body, runbook, actor, labels)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		false,
		r.ts, r.ruleID, r.instanceID, r.severity, r.state, r.scope, r.groupKey,
		r.title, r.body, r.runbook, r.actor, r.labels,
	); err != nil {
		slog.Warn("alerteng: write failed", "rule", r.ruleID, "instance", r.instanceID, "err", err)
	}
}

func alertKey(ruleID, scope, groupKey string) string {
	return ruleID + "\x1f" + scope + "\x1f" + groupKey
}

func splitAlertKey(k string) (ruleID, scope, groupKey string) {
	parts := strings.SplitN(k, "\x1f", 3)
	if len(parts) != 3 {
		return k, "", ""
	}
	return parts[0], parts[1], parts[2]
}
