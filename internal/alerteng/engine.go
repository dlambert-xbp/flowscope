// Package alerteng implements the FlowScope alert engine.
//
// The engine evaluates a small, opinionated set of built-in Rules on
// a ticker. Each Rule is a pure function over ClickHouse: it queries
// the data plane and returns the set of currently-violating
// (scope, group_key) tuples. The engine diffs that against the last
// known open set and appends rows to alert_events: 'opened' when a key
// starts violating, 'closed' once it has stayed clear for the stability
// window, and, while it stays open, a 'heartbeat' at most every
// heartbeatEvery as evidence the condition still holds.
//
// A severity change on an open alert is written at once. The first rise
// above the severity the episode opened at is an 'escalated' row, which
// is notified; every other change is a heartbeat with the new severity,
// which is not. The close carries the episode's peak severity and the
// severities it was notified at (store.LabelNotifiedSeverities).
//
// An alert's state comes from its transition rows (opened, acknowledged,
// closed; see store.AlertStateCTE). Heartbeats and escalated rows never
// change it, so an operator's ack sticks until the engine closes the
// alert (an escalation is still notified). An
// operator's manual close is honored: the engine writes nothing more
// for that alert while its condition holds, and once it has cleared, a
// new violation opens a new episode (and a new notification).
//
// All of a tick's rows go to ClickHouse in one synchronous batch. The
// engine's in-memory state moves only once the batch has landed, so a
// failed write is counted (flowscope_alert_write_failures_total) and
// retried on the next tick rather than lost.
//
// Per VISION.md §6 — JSON rules, no DSL, no YAML inheritance, alert
// hygiene is a feature. Auto-close (rules clearing themselves when
// the condition recovers) is built in; notification channels live in
// internal/notifier.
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
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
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
	// StateEscalated is written when an open alert's severity first
	// rises above the severity it opened at, and only then in an episode
	// (see evaluate). It carries the new severity and is notified. Later
	// severity changes in the episode are heartbeats, not notified.
	StateEscalated = "escalated"
)

// severityRank orders severities: info < warning < critical. An unknown
// severity ranks below all three.
func severityRank(s string) int {
	switch s {
	case SeverityInfo:
		return 1
	case SeverityWarning:
		return 2
	case SeverityCritical:
		return 3
	}
	return 0
}

// higherSeverity returns the higher of a and b (a when they rank equal).
func higherSeverity(a, b string) string {
	if severityRank(b) > severityRank(a) {
		return b
	}
	return a
}

// Violation is what a Rule returns: one row per current breach. The
// engine builds (owner, scope, group_key) keys from these values.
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

// heartbeatEvery is how often the engine writes a heartbeat row for an
// alert that stays open. Heartbeats only show the condition still
// holds (the detail timeline, last_active_at); state comes from
// transitions, so writing one every tick would only grow the ledger.
const heartbeatEvery = 5 * time.Minute

// ledgerTimeout bounds each ledger read and write the engine makes, so
// a stuck ClickHouse cannot hold the engine's lock forever.
const ledgerTimeout = 30 * time.Second

// insertAlertEvents is the batch insert for every row the engine
// writes. A batch keeps ts to the millisecond; a bound Exec would
// truncate it to the second.
const insertAlertEvents = `INSERT INTO alert_events
	(ts, rule_id, instance_id, severity, state, scope, group_key, title, body, runbook, actor, labels)`

// Engine evaluates Rules on a tick and writes alert_events rows.
type Engine struct {
	conn            driver.Conn
	tick            time.Duration
	refreshTick     time.Duration
	stabilityWindow time.Duration
	src             RuleSettingsSource     // legacy override source; nil ok
	instanceSrc     InstanceSettingsSource // new instance-aware source; preferred when set
	registry        TemplateRegistry       // built-in templates keyed by id
	now             func() time.Time       // clock; time.Now outside tests

	mu      sync.Mutex
	rules   []Rule    // guarded by mu
	version time.Time // max(updated_at) at the time `rules` was last loaded
	// fingerprint is rulesFingerprint(rules) for the instance source;
	// refresh swaps the rules only when it changes. Guarded by mu.
	fingerprint string
	// open holds the alerts the engine has opened and not yet closed,
	// keyed by alertKey(owner, scope, group_key). Guarded by mu.
	open map[string]openAlert
	// suppressed holds the alerts an operator closed while their
	// condition still held. The engine writes nothing for them until
	// the condition has stayed clear for the stability window, then
	// forgets them. Same keys as open; a key is never in both. Guarded
	// by mu.
	suppressed map[string]suppression
	// bootstrapped is whether open and suppressed have been rebuilt from
	// the ledger this term. Until they have, evaluate retries the
	// rebuild and evaluates nothing: without it the engine would re-open
	// (and notify again) every alert that is already open, undoing acks,
	// and re-open alerts an operator closed. Guarded by mu.
	bootstrapped bool
	// lastEval records when each IntervalRule (keyed by keyOwner) was
	// last evaluated, successful or not, and which definition ran.
	// Guarded by mu. Lazily created.
	lastEval map[string]evalMark
}

// openAlert is one alert the engine has open.
type openAlert struct {
	ruleID     string // template id, written on every row (close rows included)
	instanceID string // instance_id written on its rows; '' for legacy rules
	severity   string // current severity: the newest engine row's
	// openSeverity is the severity of the episode's opened row, escalated
	// the severity of its escalated row ("" while it has none: there is
	// at most one per episode), and peak the highest severity the episode
	// has had. The close row carries peak and the severities that were
	// notified (closeSeverity, closeLabels). Bootstrap restores them from
	// the ledger (restoreEpisodeSeverities).
	openSeverity string
	escalated    string
	peak         string
	openedAt     time.Time
	lastActive   time.Time // last tick the condition was seen violating
	// lastWritten is the ts of the newest opened, escalated or heartbeat row that
	// landed; the next heartbeat is due heartbeatEvery after it.
	lastWritten time.Time
	clearedAt   time.Time // zero while violating; set to now() on first clear tick
}

// suppression is an alert an operator closed while it was violating.
type suppression struct {
	ruleID    string
	clearedAt time.Time // zero while violating; set on the first clear tick
	// provisional marks a suppression bootstrap reloaded from the
	// ledger. The ledger can't tell whether it ended in an earlier term
	// (ending one writes nothing), so it ends at once on the first
	// evaluation that finds the condition clear; seen violating first,
	// it is the live one and becomes an ordinary suppression.
	provisional bool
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
		now:             time.Now,
		open:            make(map[string]openAlert),
		suppressed:      make(map[string]suppression),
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
	e.startTerm(ctx)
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

// startTerm resets everything held in memory from a previous term and
// rebuilds open and suppressed state from the ledger. When the rebuild
// fails, evaluate retries it before evaluating anything.
func (e *Engine) startTerm(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.open = make(map[string]openAlert)
	e.suppressed = make(map[string]suppression)
	e.lastEval = make(map[string]evalMark) // new term: evaluate every rule on the first tick
	e.bootstrapped = false
	e.bootstrap(ctx)
}

// bootstrap rebuilds open and suppressed state from the ledger and
// records whether it succeeded. Callers hold e.mu.
func (e *Engine) bootstrap(ctx context.Context) {
	if err := e.bootstrapOpenState(ctx); err != nil {
		obs.AlertBootstrapFailuresTotal.Inc()
		slog.Warn("alerteng: bootstrap open state failed; evaluation waits for it", "err", err)
		return
	}
	e.bootstrapped = true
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

// pendingWrite is one row of a tick's batch and the in-memory change
// that becomes true once the row has landed.
//
// row.ts is left zero: flush stamps every row of the batch with the
// time it is written and passes that time to commit.
type pendingWrite struct {
	row    alertRow
	commit func(ts time.Time)
}

// severityChange is the row written as soon as an open alert's severity
// changes. It is an escalated row, which is notified, when the new
// severity is above both the current one and the one the episode opened
// at and the episode has not escalated yet; any other change (a second
// rise, a fall, a rise back to where it opened) is a heartbeat carrying
// the new severity, which updates the Alerts tab without a notification.
// The change is applied to memory once the row lands.
func (e *Engine) severityChange(key string, existing openAlert, severity, ruleID, instanceID, runbook string, v Violation) pendingWrite {
	state := StateHeartbeat
	if existing.escalated == "" &&
		severityRank(severity) > severityRank(existing.severity) &&
		severityRank(severity) > severityRank(existing.openSeverity) {
		state = StateEscalated
	}
	from := existing.severity
	return pendingWrite{
		row: alertRow{
			ruleID: ruleID, instanceID: instanceID,
			severity: severity, state: state,
			scope: v.Scope, groupKey: v.GroupKey, title: v.Title, body: v.Body, runbook: runbook,
			labels: v.Labels,
		},
		commit: func(ts time.Time) {
			oa, ok := e.open[key]
			if !ok {
				return
			}
			oa.severity = severity
			oa.peak = higherSeverity(oa.peak, severity)
			if state == StateEscalated {
				oa.escalated = severity
			}
			oa.lastWritten = ts
			e.open[key] = oa
			slog.Info("alerteng: severity changed",
				"rule", oa.ruleID, "instance", oa.instanceID, "scope", v.Scope,
				"from", from, "to", severity, "notified", state == StateEscalated)
		},
	}
}

// closeSeverity is the severity of an engine close row: the episode's
// peak, or its current severity when the peak is unknown.
func (oa openAlert) closeSeverity() string {
	return higherSeverity(oa.severity, oa.peak)
}

// closeLabels are the labels of an engine close row: the severities the
// episode was notified at (store.LabelNotifiedSeverities), or none when
// the open severity is unknown, so the dispatcher routes by the row's
// severity as it does an operator's close.
func (oa openAlert) closeLabels() map[string]string {
	if oa.openSeverity == "" {
		return nil
	}
	notified := oa.openSeverity
	if oa.escalated != "" && oa.escalated != oa.openSeverity {
		notified += "," + oa.escalated
	}
	return map[string]string{store.LabelNotifiedSeverities: notified}
}

// evaluate runs every Rule once and reconciles open state.
//
// Alerts are keyed by (owner, scope, group_key), owner being the
// instance_id of an InstanceRule ('inst_<uuid>' or 'seed_<template>')
// and seed_<rule_id> for a legacy rule — the same owner
// store.AlertStateCTE gives the rows a legacy rule writes with
// an empty instance_id.
//
// The tick's rows are written in one batch at the end; opens, closes
// and heartbeat stamps are applied to memory only if it lands.
func (e *Engine) evaluate(ctx context.Context) {
	now := e.now().UTC()
	e.mu.Lock()
	defer e.mu.Unlock()

	// Nothing is evaluated until this term's state has been rebuilt
	// from the ledger (see bootstrapped).
	if !e.bootstrapped {
		e.bootstrap(ctx)
		if !e.bootstrapped {
			return
		}
	}

	// Operator closes first, so this tick writes nothing more for an
	// alert closed by hand since the last one: no heartbeat, and no
	// auto-close (a second RESOLVED). Without them the engine cannot
	// tell, so it waits.
	if err := e.applyOperatorCloses(ctx); err != nil {
		slog.Warn("alerteng: read operator closes failed; skipping tick", "err", err)
		obs.AlertOperatorReadFailuresTotal.Inc()
		return
	}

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
	var writes []pendingWrite
	opening := make(map[string]bool) // keys with an opened row in this tick's batch

	for _, r := range e.rules {
		owner := keyOwner(r)
		if iv := minIntervalOf(r); iv > 0 {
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
			failedOwners[owner] = true
			continue
		}
		instanceID := instanceIDOf(r)
		ruleID := r.ID()
		for _, v := range violations {
			key := alertKey(owner, v.Scope, v.GroupKey)
			currentlyViolating[key] = true

			if s, ok := e.suppressed[key]; ok {
				// Closed by an operator and still violating: say
				// nothing until it clears. A suppression bootstrap
				// reloaded is the live one once seen violating.
				s.clearedAt = time.Time{}
				s.provisional = false
				e.suppressed[key] = s
				continue
			}
			if existing, ok := e.open[key]; ok {
				// Already open. clearedAt resets to zero so a brief
				// clear tick followed by a re-fire doesn't count
				// against the stability window.
				existing.lastActive = now
				existing.clearedAt = time.Time{}
				e.open[key] = existing
				severity := v.Severity
				if severity == "" {
					severity = r.Severity()
				}
				if severity != existing.severity {
					writes = append(writes, e.severityChange(key, existing, severity, ruleID, instanceID, r.Runbook(), v))
					continue
				}
				if now.Sub(existing.lastWritten) < heartbeatEvery {
					continue
				}
				writes = append(writes, pendingWrite{
					row: alertRow{
						ruleID: ruleID, instanceID: instanceID,
						severity: existing.severity, state: StateHeartbeat,
						scope: v.Scope, groupKey: v.GroupKey, title: v.Title, body: v.Body, runbook: r.Runbook(),
						labels: v.Labels,
					},
					commit: func(ts time.Time) {
						if oa, ok := e.open[key]; ok {
							oa.lastWritten = ts
							e.open[key] = oa
						}
					},
				})
				continue
			}
			if opening[key] {
				continue // the rule returned the key twice
			}
			opening[key] = true
			severity := v.Severity
			if severity == "" {
				severity = r.Severity()
			}
			oa := openAlert{
				ruleID: ruleID, instanceID: instanceID, severity: severity,
				openSeverity: severity, peak: severity,
				lastActive: now, // openedAt and lastWritten: the row's ts, set on commit
			}
			scope, title := v.Scope, v.Title
			writes = append(writes, pendingWrite{
				row: alertRow{
					ruleID: ruleID, instanceID: instanceID,
					severity: severity, state: StateOpened,
					scope: v.Scope, groupKey: v.GroupKey, title: v.Title, body: v.Body, runbook: r.Runbook(),
					labels: v.Labels,
				},
				commit: func(ts time.Time) {
					oa.openedAt, oa.lastWritten = ts, ts
					e.open[key] = oa
					slog.Info("alerteng: opened",
						"rule", oa.ruleID, "instance", oa.instanceID, "severity", oa.severity,
						"scope", scope, "title", title,
					)
				},
			})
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
		owner, scope, groupKey := splitAlertKey(key)
		if failedOwners[owner] {
			continue // rule errored this tick: state unknown, hold
		}
		if oa.clearedAt.IsZero() {
			oa.clearedAt = now
			e.open[key] = oa
		}
		if now.Sub(oa.clearedAt) < e.stabilityWindow {
			continue
		}
		stableFor := now.Sub(oa.clearedAt)
		writes = append(writes, pendingWrite{
			row: alertRow{
				ruleID: oa.ruleID, instanceID: oa.instanceID,
				severity: oa.closeSeverity(), state: StateClosed,
				scope: scope, groupKey: groupKey,
				title:  "auto-closed: condition cleared",
				body:   "condition cleared at evaluation tick",
				labels: oa.closeLabels(),
			},
			commit: func(time.Time) {
				delete(e.open, key)
				slog.Info("alerteng: closed", "rule", oa.ruleID, "instance", oa.instanceID, "scope", scope, "stable_for", stableFor)
			},
		})
	}

	// An alert an operator closed is forgotten, silently, once its
	// condition has stayed clear for the stability window. A violation
	// after that opens a new episode. A provisional suppression
	// (reloaded by bootstrap) ends on the first clear evaluation: it may
	// have ended in an earlier term, and holding it for the window would
	// swallow a new incident that starts meanwhile (for an IntervalRule
	// the window spans a whole MinInterval).
	for key, s := range e.suppressed {
		if currentlyViolating[key] {
			continue
		}
		owner, scope, _ := splitAlertKey(key)
		if failedOwners[owner] {
			continue
		}
		if s.provisional {
			delete(e.suppressed, key)
			slog.Info("alerteng: reloaded manual close found clear; ended", "rule", s.ruleID, "instance", owner, "scope", scope)
			continue
		}
		if s.clearedAt.IsZero() {
			s.clearedAt = now
			e.suppressed[key] = s
		}
		if now.Sub(s.clearedAt) < e.stabilityWindow {
			continue
		}
		delete(e.suppressed, key)
		slog.Info("alerteng: manually closed alert cleared", "rule", s.ruleID, "instance", owner, "scope", scope)
	}

	e.flush(ctx, writes)
}

// flush writes the tick's rows in one batch and, once it has landed,
// applies their in-memory changes. A failed batch changes nothing, so
// the next tick writes the same opens and closes again (a heartbeat is
// simply due again).
//
// Every row is stamped with the time the batch is written, not the
// tick's start: evaluating every rule can take seconds, and the
// dispatcher's cursor may pass a row stamped that far back (it re-reads
// only the cursor's own second). The stamp is truncated to the
// millisecond the ledger keeps, so openedAt in memory equals the
// opened row's ts.
func (e *Engine) flush(ctx context.Context, writes []pendingWrite) {
	if len(writes) == 0 {
		return
	}
	ts := e.now().UTC().Truncate(time.Millisecond)
	rows := make([]alertRow, len(writes))
	for i, w := range writes {
		rows[i] = w.row
		rows[i].ts = ts
	}
	if err := e.writeRows(ctx, rows); err != nil {
		obs.AlertWriteFailuresTotal.Inc()
		slog.Warn("alerteng: write failed; retrying next tick", "rows", len(rows), "err", err)
		return
	}
	for _, w := range writes {
		w.commit(ts)
	}
}

// writeRows inserts rows into alert_events in one synchronous batch.
func (e *Engine) writeRows(ctx context.Context, rows []alertRow) error {
	ctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	batch, err := e.conn.PrepareBatch(ctx, insertAlertEvents)
	if err != nil {
		return fmt.Errorf("alerteng: prepare alert_events batch: %w", err)
	}
	for _, r := range rows {
		if r.actor == "" {
			r.actor = "engine"
		}
		if r.labels == nil {
			r.labels = map[string]string{}
		}
		if err := batch.Append(
			r.ts, r.ruleID, r.instanceID, r.severity, r.state, r.scope, r.groupKey,
			r.title, r.body, r.runbook, r.actor, r.labels,
		); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("alerteng: append alert_events row: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("alerteng: send alert_events batch: %w", err)
	}
	return nil
}

// operatorClosesQuery reads the closes operators made (POST
// /api/alerts/{id}/close) from a point in time on, owner bridged the
// same way as store.AlertStateCTE. Acks need no engine action: they
// change only the state the api shows, and the engine's heartbeats
// never override them. The bound is epoch milliseconds, since a bound
// time.Time is truncated to the second.
const operatorClosesQuery = `
SELECT ` + store.AlertOwnerExpr + `, scope, group_key, ts
FROM alert_events
WHERE state = 'closed'
  AND actor != 'engine'
  AND ts >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')
ORDER BY ts ASC`

// applyOperatorCloses moves each open alert an operator closed during
// its current episode from open to suppressed.
//
// It reads every operator close since the oldest open episode began,
// not from a cursor: the store writes a close strictly after the opened
// row of the episode it answers, so this bound needs no allowance for a
// clock that disagrees with the engine's, or for an insert that lands
// late. A close older than an alert's openedAt answers an earlier
// episode and is ignored; a close already applied finds its key gone
// from open, so reading it again is harmless. Callers hold e.mu.
func (e *Engine) applyOperatorCloses(ctx context.Context) error {
	if len(e.open) == 0 {
		return nil
	}
	var from time.Time
	for _, oa := range e.open {
		if from.IsZero() || oa.openedAt.Before(from) {
			from = oa.openedAt
		}
	}
	qctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	rows, err := e.conn.Query(qctx, operatorClosesQuery, from.UnixMilli())
	if err != nil {
		return fmt.Errorf("alerteng: read operator closes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type opClose struct {
		key string
		ts  time.Time
	}
	var closes []opClose
	for rows.Next() {
		var (
			owner, scope, groupKey string
			ts                     time.Time
		)
		if err := rows.Scan(&owner, &scope, &groupKey, &ts); err != nil {
			return fmt.Errorf("alerteng: scan operator close: %w", err)
		}
		closes = append(closes, opClose{key: alertKey(owner, scope, groupKey), ts: ts.UTC()})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("alerteng: read operator closes: %w", err)
	}

	if e.suppressed == nil {
		e.suppressed = make(map[string]suppression)
	}
	for _, c := range closes {
		oa, ok := e.open[c.key]
		if !ok || c.ts.Before(oa.openedAt) {
			continue
		}
		delete(e.open, c.key)
		e.suppressed[c.key] = suppression{ruleID: oa.ruleID}
		owner, scope, _ := splitAlertKey(c.key)
		slog.Info("alerteng: closed by an operator; quiet until the condition clears",
			"rule", oa.ruleID, "instance", owner, "scope", scope)
	}
	return nil
}

// instanceIDOf returns the instance_id for an InstanceRule, or "" for
// legacy rules. Used to populate the alert_events.instance_id column.
func instanceIDOf(r Rule) string {
	if ir, ok := r.(InstanceRule); ok {
		return ir.InstanceID()
	}
	return ""
}

// keyOwner returns the first segment of an alert key: the instance_id
// of an InstanceRule, else the seed instance id of the rule
// (seed_<rule_id>). A legacy rule writes an empty instance_id, and the ledger
// (store.AlertStateCTE) attributes those rows to the seed instance, so
// the engine keys them the same way and its bootstrap and the operator
// closes it reads line up with what it evaluates.
func keyOwner(r Rule) string {
	if ir, ok := r.(InstanceRule); ok {
		return ir.InstanceID()
	}
	return settings.SeedInstanceID(r.ID())
}

// bootstrapOpenState rebuilds the in-memory state from the ledger, so a
// restart neither re-opens alerts that are already open nor drops ones
// that should stay open. It reads store.AlertStateCTE, the same state
// the api shows:
//
//   - opened or acknowledged alerts go into e.open (heartbeats resume
//     heartbeatEvery after the newest row);
//   - alerts whose newest transition is an operator's close go into
//     e.suppressed, provisionally: the ledger can't tell a suppression
//     that ended in an earlier term from a live one, so it ends on the
//     first evaluation that finds the condition clear, and holds only
//     when the condition still violates then. If the condition cleared
//     and fired again while no leader ran, that one re-fire is swallowed
//     too, until it clears;
//   - alerts the engine closed are done.
//
// Rows written before instances existed (empty instance_id) belong to the
// seed instance of their rule, merged by time with that instance's own
// rows: a legacy ack followed by the seed's engine close reads as
// closed and is not reloaded. Keys made only of operator rows are not
// alerts (AlertStateCTE), so they are never loaded.
//
// e.open and e.suppressed are replaced only when the whole read
// succeeds; on an error they are left empty. Callers hold e.mu.
func (e *Engine) bootstrapOpenState(ctx context.Context) error {
	const q = "WITH " + store.AlertStateCTE + `
SELECT owner, scope, group_key, rule_id, state, severity, opened_at, last_active_at
FROM alert_state
WHERE state IN ('opened', 'acknowledged') OR (state = 'closed' AND actor != 'engine')`
	e.open = make(map[string]openAlert)
	e.suppressed = make(map[string]suppression)
	qctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	rows, err := e.conn.Query(qctx, q)
	if err != nil {
		return fmt.Errorf("alerteng: bootstrap query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	open := make(map[string]openAlert)
	suppressed := make(map[string]suppression)
	for rows.Next() {
		var (
			owner, scope, groupKey, ruleID, state, severity string
			openedAt, lastActiveAt                          time.Time
		)
		if err := rows.Scan(&owner, &scope, &groupKey, &ruleID, &state, &severity, &openedAt, &lastActiveAt); err != nil {
			return fmt.Errorf("alerteng: bootstrap scan: %w", err)
		}
		if ruleID == "" && settings.IsSeedID(owner) {
			ruleID = strings.TrimPrefix(owner, "seed_")
		}
		key := alertKey(owner, scope, groupKey)
		if state == StateClosed {
			suppressed[key] = suppression{ruleID: ruleID, provisional: true}
			continue
		}
		open[key] = openAlert{
			ruleID: ruleID, instanceID: owner, severity: severity,
			openedAt: openedAt.UTC(), lastActive: lastActiveAt.UTC(), lastWritten: lastActiveAt.UTC(),
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("alerteng: bootstrap read: %w", err)
	}
	if err := e.restoreEpisodeSeverities(ctx, open); err != nil {
		return err
	}
	e.open, e.suppressed = open, suppressed
	if len(open) > 0 || len(suppressed) > 0 {
		slog.Info("alerteng: bootstrap restored alerts", "open", len(open), "closed_by_operator", len(suppressed))
	}
	return nil
}

// episodeSeveritiesQuery reads, per key, the severities of the current
// episode from the raw ledger: the severity of its newest opened row,
// the severity of the first escalated row since then (empty when none),
// and every severity an engine row has carried since then. The bound is
// the oldest open alert's openedAt, as epoch milliseconds.
const episodeSeveritiesQuery = `
SELECT b_owner, scope, group_key, b_open_sev,
       tupleElement(arraySort(arrayFilter(x -> tupleElement(x, 1) >= b_open_ts, b_escs))[1], 2) AS b_escalated,
       arrayDistinct(arrayMap(x -> tupleElement(x, 2), arrayFilter(x -> tupleElement(x, 1) >= b_open_ts, b_sevs))) AS b_seen
FROM (
    SELECT
        ` + store.AlertOwnerExpr + `                                  AS b_owner,
        scope,
        group_key,
        maxIf(ts, state = 'opened')                                  AS b_open_ts,
        argMaxIf(toString(severity), ts, state = 'opened')           AS b_open_sev,
        groupArrayIf((ts, toString(severity)), state = 'escalated')  AS b_escs,
        groupArray((ts, toString(severity)))                         AS b_sevs
    FROM alert_events
    WHERE ts >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')
      AND actor = 'engine'
      AND state IN ('opened', 'escalated', 'heartbeat')
    GROUP BY b_owner, scope, group_key
)`

// restoreEpisodeSeverities fills openSeverity, escalated and peak of the
// alerts in open from the raw ledger (not the aggregate, which does not
// keep them), so a new leader neither notifies an escalation the last
// one already did nor routes the close differently. An alert the read
// finds nothing for keeps openSeverity and escalated empty: it can then
// escalate once more, and its close is routed by its severity. Callers
// hold e.mu.
func (e *Engine) restoreEpisodeSeverities(ctx context.Context, open map[string]openAlert) error {
	if len(open) == 0 {
		return nil
	}
	var from time.Time
	for _, oa := range open {
		if from.IsZero() || oa.openedAt.Before(from) {
			from = oa.openedAt
		}
	}
	qctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	rows, err := e.conn.Query(qctx, episodeSeveritiesQuery, from.UnixMilli())
	if err != nil {
		return fmt.Errorf("alerteng: bootstrap episode severities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			owner, scope, groupKey, openSev, escalated string
			seen                                       []string
		)
		if err := rows.Scan(&owner, &scope, &groupKey, &openSev, &escalated, &seen); err != nil {
			return fmt.Errorf("alerteng: bootstrap episode severities scan: %w", err)
		}
		key := alertKey(owner, scope, groupKey)
		oa, ok := open[key]
		if !ok {
			continue
		}
		oa.openSeverity, oa.escalated = openSev, escalated
		oa.peak = oa.severity
		for _, s := range seen {
			oa.peak = higherSeverity(oa.peak, s)
		}
		open[key] = oa
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("alerteng: bootstrap episode severities read: %w", err)
	}
	return nil
}

// alertRow is what the engine writes to alert_events.
type alertRow struct {
	ts                                                   time.Time
	ruleID, instanceID, severity, state, scope, groupKey string
	title, body, runbook                                 string
	actor                                                string
	labels                                               map[string]string
}

func alertKey(owner, scope, groupKey string) string {
	return owner + "\x1f" + scope + "\x1f" + groupKey
}

func splitAlertKey(k string) (owner, scope, groupKey string) {
	parts := strings.SplitN(k, "\x1f", 3)
	if len(parts) != 3 {
		return k, "", ""
	}
	return parts[0], parts[1], parts[2]
}
