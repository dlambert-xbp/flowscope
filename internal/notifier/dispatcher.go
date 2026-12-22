package notifier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/snmpx"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Constants for delivery status values written to webhook_deliveries.
const (
	statusQueued = "queued"
	statusSent   = "sent"
	statusFailed = "failed"
	statusTest   = "test"
)

// Defaults. Override via Dispatcher fields before calling Run.
const (
	defaultTick           = 5 * time.Second
	defaultBatchLimit     = 200
	defaultRescueWindow   = 5 * time.Minute
	defaultMaxAttempts    = 3
	defaultPostTimeout    = 8 * time.Second
	defaultInitialBackoff = 1 * time.Second

	// defaultLedgerChunk caps how many signatures one webhook_deliveries
	// lookup names. clickhouse-go writes each one into the query text,
	// about 70 bytes apiece, and ClickHouse refuses a query longer than
	// max_query_size (256 KiB by default).
	defaultLedgerChunk = 1000

	// defaultMaxInFlight caps the deliveries one tick runs at once. A
	// batch always ends on a whole second, so a second the engine filled
	// with thousands of events comes as one batch, and its deliveries go
	// out this many at a time. The cap is above an ordinary batch of 200
	// events, so one slow endpoint holds a tick up no longer than before.
	defaultMaxInFlight = 256

	// defaultLedgerWriters caps the delivery-ledger and audit inserts
	// running at once. The engine and the leader lease share the
	// dispatcher's ClickHouse pool (16 connections), and a query that
	// waits longer than DialTimeout (5 s) for a connection fails; this
	// leaves them half the pool however many deliveries are in flight.
	defaultLedgerWriters = 8

	// ledgerWriteTimeout bounds one ledger or audit insert, the wait for
	// a writer slot included.
	ledgerWriteTimeout = 10 * time.Second
)

// HTTPClient is the subset of *http.Client the dispatcher uses. The
// indirection lets tests inject a fake without depending on the
// httptest package from production code.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Dispatcher is the long-lived webhook fan-out loop. One per
// cmd/alert replica; constructed once and started via Run.
type Dispatcher struct {
	conn           driver.Conn
	crypter        *snmpx.Crypter
	audit          audit.Writer
	http           HTTPClient
	tick           time.Duration
	limit          int
	rescue         time.Duration
	maxAttempts    int
	postTimeout    time.Duration
	initialBackoff time.Duration

	// nowFn lets tests inject a fixed clock. Production keeps it as
	// time.Now and the field is package-private so callers can't
	// override accidentally.
	nowFn func() time.Time

	// ledgerChunk overrides defaultLedgerChunk when above zero; tests
	// lower it to cover a lookup split across several queries.
	ledgerChunk int

	// maxInFlight overrides defaultMaxInFlight when above zero; tests
	// lower it.
	maxInFlight int

	// writers holds a slot for each ledger or audit insert running, so
	// no more than its capacity run at once (see defaultLedgerWriters).
	// It is set before the dispatcher runs and never replaced, so it
	// needs no lock. nil, as in a Dispatcher built by hand, means no
	// limit.
	writers chan struct{}
}

// New returns a Dispatcher ready to Run. crypter is required (matches
// the Engine — without it secret_ct can't be opened so we'd post
// nothing useful). audit may be a no-op writer in degraded mode.
func New(conn driver.Conn, crypter *snmpx.Crypter, auditW audit.Writer) *Dispatcher {
	return &Dispatcher{
		conn:           conn,
		crypter:        crypter,
		audit:          auditW,
		http:           &http.Client{Timeout: defaultPostTimeout},
		tick:           defaultTick,
		limit:          defaultBatchLimit,
		rescue:         defaultRescueWindow,
		maxAttempts:    defaultMaxAttempts,
		postTimeout:    defaultPostTimeout,
		initialBackoff: defaultInitialBackoff,
		nowFn:          func() time.Time { return time.Now().UTC() },
		writers:        make(chan struct{}, defaultLedgerWriters),
	}
}

// WithHTTPClient overrides the http client. Tests inject httptest
// servers' clients; production keeps the default.
func (d *Dispatcher) WithHTTPClient(c HTTPClient) *Dispatcher {
	d.http = c
	return d
}

// WithTick overrides the poll cadence. Production stays at 5s; tests
// drive a faster tick.
func (d *Dispatcher) WithTick(t time.Duration) *Dispatcher {
	if t > 0 {
		d.tick = t
	}
	return d
}

// WithMaxAttempts overrides the retry cap.
func (d *Dispatcher) WithMaxAttempts(n int) *Dispatcher {
	if n > 0 {
		d.maxAttempts = n
	}
	return d
}

// WithInitialBackoff overrides the first retry delay. Backoffs double
// from this value (1s → 2s → 4s by default).
func (d *Dispatcher) WithInitialBackoff(t time.Duration) *Dispatcher {
	if t >= 0 {
		d.initialBackoff = t
	}
	return d
}

// Run blocks until ctx is cancelled, polling alert_events on the
// configured tick. Returns nil on clean shutdown.
func (d *Dispatcher) Run(ctx context.Context) error {
	slog.Info("notifier: dispatcher starting",
		"tick", d.tick.String(),
		"max_attempts", d.maxAttempts,
		"rescue_window", d.rescue.String(),
	)
	t := time.NewTicker(d.tick)
	defer t.Stop()

	// Fire once immediately so a freshly-restarted dispatcher catches
	// up without waiting a full tick.
	d.dispatchOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			d.dispatchOnce(ctx)
		}
	}
}

// dispatchOnce reads the cursor, pulls the next batch of opened,
// escalated and closed events, fans out to each enabled webhook
// endpoint (see deliverAll and Routes), and advances the cursor once
// the batch has been handed out.
// Idempotency lives in webhook_deliveries — a crash mid-batch means the
// next dispatchOnce sees the same events but skips (signature, endpoint)
// tuples already marked 'sent'.
//
// A ClickHouse error ends the tick early with the cursor where it was,
// so the next tick reads the same events again. Each one is counted in
// flowscope_webhook_dispatcher_errors_total by stage.
func (d *Dispatcher) dispatchOnce(ctx context.Context) {
	// Shutdown or a lost lease leaves nothing to do. Run can still get
	// here then: when a tick overruns the ticker, the next tick and the
	// cancellation are both ready, and select picks either.
	if ctx.Err() != nil {
		return
	}

	cur, err := d.loadCursor(ctx)
	if err != nil {
		stageFailed(ctx, "cursor_load", "notifier: load cursor failed", err)
		return
	}

	b, err := d.fetchBatch(ctx, cur.LastTS, d.limit)
	if err != nil {
		stageFailed(ctx, "events", "notifier: fetch events failed", err)
		return
	}
	events := b.events
	if len(events) == 0 {
		// Nothing to send, but the batch may still have read past the
		// cursor: transitions of anomalies are read over and left out
		// (fetchBatch). Move the cursor past them, or the same ones
		// would be read on every tick and, once limit of them stood in
		// a row, no alert after them would ever be reached.
		d.advanceCursor(ctx, cur, b)
		return
	}

	endpoints, err := d.fetchEndpoints(ctx)
	if err != nil {
		stageFailed(ctx, "endpoints", "notifier: fetch endpoints failed", err)
		return
	}

	// Without endpoints there's nothing to do — but still advance the
	// cursor so we don't re-scan the same events forever.
	if len(endpoints) == 0 {
		d.advanceCursor(ctx, cur, b)
		return
	}

	// Idempotency: pre-load sent (signature, endpoint) tuples for the
	// candidate event signatures so a crash-resume doesn't double-fire.
	sigs := make([]string, 0, len(events))
	for _, ev := range events {
		sigs = append(sigs, ev.Signature)
	}
	alreadySent, err := d.alreadySent(ctx, sigs)
	if err != nil {
		// Without the ledger there is no telling which of these events
		// went out already, and every batch reads the cursor's second
		// again, which can hold a whole burst of them. Posting them all
		// again would flood every channel, so wait for the next tick:
		// the cursor has not moved, so nothing is lost.
		stageFailed(ctx, "ledger", "notifier: load delivery ledger failed; retrying next tick", err)
		return
	}

	dispatched := d.deliverAll(ctx, events, endpoints, alreadySent)
	if dispatched > 0 {
		slog.Info("notifier: tick complete", "events", len(events), "dispatched", dispatched)
	}
	d.advanceCursor(ctx, cur, b)
}

// stageFailed counts and logs a ClickHouse error that ended the tick at
// stage. An error that comes of the tick being cancelled (shutdown, a
// lost lease) says nothing about ClickHouse, so it is not counted.
func stageFailed(ctx context.Context, stage, msg string, err error) {
	if ctx.Err() != nil {
		slog.Debug(msg, "err", err, "stage", stage)
		return
	}
	obs.WebhookDispatcherErrorsTotal.WithLabelValues(stage).Inc()
	slog.Warn(msg, "err", err)
}

// deliverAll posts each event to each endpoint that takes its severity
// and has no 'sent' row for it in sent, running at most maxInFlight
// (defaultMaxInFlight) deliveries at once, oldest event first. It
// returns how many it started. Once ctx is cancelled it starts no more,
// and it returns when those running have finished.
func (d *Dispatcher) deliverAll(ctx context.Context, events []Event, endpoints []Endpoint, sent map[string]bool) int {
	limit := d.maxInFlight
	if limit <= 0 {
		limit = defaultMaxInFlight
	}
	slots := make(chan struct{}, limit)
	var wg sync.WaitGroup
	started := 0
	defer wg.Wait()
	for _, ev := range events {
		for _, ep := range endpoints {
			if !Routes(ep, ev) || sent[ev.Signature+"|"+ep.ID] {
				continue
			}
			// Check first: with a slot free and ctx done, select would
			// pick either.
			if ctx.Err() != nil {
				return started
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return started
			}
			started++
			wg.Add(1)
			go func() {
				defer func() {
					<-slots
					wg.Done()
				}()
				d.deliverWithRetry(ctx, ep, ev)
			}()
		}
	}
	return started
}

// deliverWithRetry sends one event to one endpoint with exponential
// backoff. Each attempt writes a webhook_deliveries row, except one cut
// short by the tick being cancelled. On permanent failure (maxAttempts
// exhausted) an audit_events row is also written.
func (d *Dispatcher) deliverWithRetry(ctx context.Context, ep Endpoint, ev Event) {
	body, contentType, err := FormatBody(ep, ev)
	if err != nil {
		// Formatter / config errors don't get retried — they will fail
		// the same way next tick.
		d.recordDelivery(ctx, ep, ev, 1, statusFailed, 0, err.Error(), 0)
		d.recordAuditFailure(ctx, ep, ev, err)
		obs.WebhookDispatchFailuresTotal.WithLabelValues(ep.Kind, "format").Inc()
		return
	}

	backoff := d.initialBackoff
	for attempt := 1; attempt <= d.maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return
		}
		start := d.nowFn()
		status, postErr := d.post(ctx, ep, body, contentType)
		dur := uint32(d.nowFn().Sub(start) / time.Millisecond)

		if postErr == nil && status >= 200 && status < 300 {
			d.recordDelivery(ctx, ep, ev, uint8(attempt), statusSent, status, "", dur)
			obs.WebhookDispatchTotal.WithLabelValues(ep.Kind, "ok").Inc()
			return
		}
		// The tick was cancelled (shutdown, a lost lease) during the post.
		// That is no verdict on the endpoint, so it is not recorded or
		// counted as a failed attempt; the event stays unsent, and the
		// next leader posts it.
		if ctx.Err() != nil {
			return
		}

		errStr := ""
		if postErr != nil {
			errStr = postErr.Error()
		} else {
			errStr = fmt.Sprintf("http %d", status)
		}
		d.recordDelivery(ctx, ep, ev, uint8(attempt), statusFailed, status, errStr, dur)
		obs.WebhookDispatchRetriesTotal.WithLabelValues(ep.Kind).Inc()

		// 4xx (except 408 / 429) is a client error — don't retry, they
		// will just fail the same way next attempt. 5xx and network
		// errors retry up to the cap.
		if postErr == nil && status >= 400 && status < 500 && status != 408 && status != 429 {
			obs.WebhookDispatchFailuresTotal.WithLabelValues(ep.Kind, "client_error").Inc()
			d.recordAuditFailure(ctx, ep, ev, fmt.Errorf("permanent %d: %s", status, errStr))
			return
		}

		if attempt == d.maxAttempts {
			obs.WebhookDispatchFailuresTotal.WithLabelValues(ep.Kind, "exhausted").Inc()
			d.recordAuditFailure(ctx, ep, ev, fmt.Errorf("retries exhausted: %s", errStr))
			return
		}

		// Sleep, but bail early on ctx cancel.
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// post executes one HTTP attempt and returns (status, error). A nil
// error with a 2xx status is success; any other combination is a
// candidate for retry.
func (d *Dispatcher) post(ctx context.Context, ep Endpoint, body []byte, contentType string) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, d.postTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ep.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "FlowScope-Notifier/1.0")
	for k, v := range ep.Headers {
		// Skip our own headers — operators shouldn't be overriding
		// Content-Type by mistake.
		if strings.EqualFold(k, "Content-Type") || strings.EqualFold(k, "User-Agent") {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drain so the underlying connection can be reused.
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// SignatureFor returns the dispatcher-stable signature for an alert
// event. Exposed for the /webhooks/{id}/test handler so the test
// alert can be marked with a distinct, traceable hash.
func SignatureFor(ts time.Time, ruleID, scope, groupKey, state string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d|%s|%s|%s|%s", ts.UTC().UnixNano(), ruleID, scope, groupKey, state)
	return hex.EncodeToString(h.Sum(nil))
}

// --------------------------------------------------------------- I/O

type cursor struct {
	LastTS    time.Time
	LastEvent string
	UpdatedAt time.Time
}

func (d *Dispatcher) loadCursor(ctx context.Context) (cursor, error) {
	const q = `
SELECT last_ts, last_event, updated_at
FROM webhook_dispatcher_state FINAL
WHERE id = 'singleton'`
	var c cursor
	err := d.conn.QueryRow(ctx, q).Scan(&c.LastTS, &c.LastEvent, &c.UpdatedAt)
	if err != nil {
		// No row yet — fall back to "5 minutes ago" so a freshly-
		// installed cluster doesn't replay the entire alert ledger on
		// first start.
		if errors.Is(err, errNoRows) || err.Error() == "sql: no rows in result set" {
			return cursor{LastTS: d.nowFn().Add(-d.rescue)}, nil
		}
		return cursor{}, err
	}
	return c, nil
}

// errNoRows is a sentinel matched by string compare against the
// ClickHouse driver's no-rows error.
var errNoRows = errors.New("sql: no rows in result set")

func (d *Dispatcher) saveCursor(ctx context.Context, c cursor) error {
	const ins = `
INSERT INTO webhook_dispatcher_state (id, last_ts, last_event, updated_at)
VALUES ('singleton', ?, ?, ?)`
	return d.conn.Exec(ctx, ins, c.LastTS, c.LastEvent, d.nowFn())
}

// advanceCursor moves the cursor to the newest second the batch read.
// The next batch reads that second again (see fetchBatch), so rows of
// it that land late are still sent; webhook_deliveries dedupes the
// rest. A batch that found nothing past the cursor's own second leaves
// the cursor alone, and so does a tick cut short by shutdown or a lost
// lease: its unsent events must be read again.
func (d *Dispatcher) advanceCursor(ctx context.Context, from cursor, b batch) {
	if ctx.Err() != nil || !b.through.After(from.LastTS) {
		return
	}
	next := cursor{LastTS: b.through}
	if n := len(b.events); n > 0 {
		next.LastEvent = b.events[n-1].Signature
	}
	if err := d.saveCursor(ctx, next); err != nil {
		stageFailed(ctx, "cursor_save", "notifier: save cursor failed", err)
	}
}

// batch is one tick's work: every opened, escalated or closed event
// of an alert from the start of the cursor's second to the end of the
// second through, oldest first. through counts anomalies' events too,
// which events leaves out, so events can be empty with through past
// the cursor.
type batch struct {
	events  []Event
	through time.Time
}

// fetchBatch reads the events from the start of the cursor's second up
// to the second of the limit-th event after that second (or of the
// newest, when there are fewer), all of that second included.
//
// A batch ends on a whole second because events cannot be told apart
// any closer than that: the engine stamps every row of one evaluation
// with the same ts, and clickhouse-go binds a time.Time argument to
// the second, so the cursor is stored to the second too. A batch that
// ended partway through a second would have to start that second
// again, and a second holding more than limit events would then return
// the same events on every tick while all newer ones waited behind it.
//
// The cursor's own second is read again on purpose: a row can land
// after a newer one was read. The engine and the api write
// independently, and an insert still in flight when the last batch was
// read can carry an earlier ts than the newest row that batch saw. The
// engine stamps its rows just before it sends them, so its rows trail
// by at most the batch's round-trip, but they can still land after a
// newer api row; one that trails by more than the re-read second is not
// sent.
//
// Anomalies do not notify: a transition whose owner is an anomaly
// right now (store.SQLAnomalyOwner, the same definition that keeps it
// out of the alert list) is left out of the batch. That is how the
// product is meant to work, not a failure, so nothing counts it. Such
// rows still take part in choosing through, so the cursor moves past
// them like any other row. The class is the one in force when the row
// is read: a rule moved to anomaly while one of its alerts is open
// sends no close for it.
func (d *Dispatcher) fetchBatch(ctx context.Context, cur time.Time, limit int) (batch, error) {
	from := cur.UTC().Truncate(time.Second)
	after := from.Add(time.Second)

	// The last of the next limit events after the cursor's second. An
	// empty set gives 1970, which leaves through at from.
	const lastQ = `
SELECT max(ts)
FROM (
    SELECT ts
    FROM alert_events
    WHERE ts >= ? AND state IN ('opened', 'escalated', 'closed')
    ORDER BY ts ASC
    LIMIT ?
)`
	var last time.Time
	if err := d.conn.QueryRow(ctx, lastQ, after, uint64(limit)).Scan(&last); err != nil {
		return batch{}, err
	}
	through := from
	if !last.Before(after) {
		through = last.UTC().Truncate(time.Second)
	}

	q := `
SELECT ts, rule_id, severity, state, scope, group_key, title, body, runbook, labels
FROM alert_events
WHERE ts >= ? AND ts < ? AND state IN ('opened', 'escalated', 'closed')
  AND NOT ` + store.SQLAnomalyOwner(store.AlertOwnerExpr, "rule_id") + `
ORDER BY ts ASC`
	rows, err := d.conn.Query(ctx, q, from, through.Add(time.Second))
	if err != nil {
		return batch{}, err
	}
	defer rows.Close()
	out := make([]Event, 0, 16)
	for rows.Next() {
		var ev Event
		if err := rows.Scan(
			&ev.Timestamp, &ev.RuleID, &ev.Severity, &ev.State,
			&ev.Scope, &ev.GroupKey, &ev.Title, &ev.Body, &ev.Runbook, &ev.Labels,
		); err != nil {
			return batch{}, err
		}
		ev.Signature = SignatureFor(ev.Timestamp, ev.RuleID, ev.Scope, ev.GroupKey, ev.State)
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return batch{}, err
	}
	return batch{events: out, through: through}, nil
}

// fetchEndpoints returns the enabled webhook_endpoints rows with
// secret_ct decrypted in-place. Endpoints whose secret won't decrypt
// are logged + skipped (audit + counter) so one bad row can't block
// the rest of the fan-out.
func (d *Dispatcher) fetchEndpoints(ctx context.Context) ([]Endpoint, error) {
	const q = `
SELECT id, name, kind, url, secret_ct, header_template_json, severity_filter
FROM webhook_endpoints FINAL
WHERE enabled = 1`
	rows, err := d.conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Endpoint, 0, 4)
	for rows.Next() {
		var (
			id            uuid.UUID
			ep            Endpoint
			secretCT      string
			headerJSON    string
			severityField string
		)
		if err := rows.Scan(&id, &ep.Name, &ep.Kind, &ep.URL, &secretCT, &headerJSON, &severityField); err != nil {
			return nil, err
		}
		ep.ID = id.String()
		if secretCT != "" {
			if d.crypter == nil {
				obs.WebhookDispatchFailuresTotal.WithLabelValues(ep.Kind, "no_crypter").Inc()
				slog.Warn("notifier: endpoint has secret but FLOWSCOPE_SNMP_KEY not set, skipping", "id", ep.ID, "name", ep.Name)
				continue
			}
			pt, err := d.crypter.Decrypt(secretCT)
			if err != nil {
				obs.WebhookDispatchFailuresTotal.WithLabelValues(ep.Kind, "decrypt").Inc()
				slog.Warn("notifier: endpoint secret decrypt failed, skipping", "id", ep.ID, "name", ep.Name, "err", err)
				continue
			}
			ep.Secret = pt
		}
		if headerJSON != "" && headerJSON != "{}" {
			_ = json.Unmarshal([]byte(headerJSON), &ep.Headers)
		}
		if severityField != "" {
			ep.SeverityFilter = strings.Split(severityField, ",")
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// alreadySent returns the (signature, endpoint) pairs webhook_deliveries
// holds a 'sent' row for, keyed signature+"|"+endpoint ID. It asks for
// at most ledgerChunk signatures per query (see defaultLedgerChunk): a
// batch that reads a busy second can hold thousands.
func (d *Dispatcher) alreadySent(ctx context.Context, signatures []string) (map[string]bool, error) {
	chunk := d.ledgerChunk
	if chunk <= 0 {
		chunk = defaultLedgerChunk
	}
	out := make(map[string]bool, len(signatures))
	for len(signatures) > 0 {
		n := min(chunk, len(signatures))
		if err := d.readSent(ctx, signatures[:n], out); err != nil {
			return nil, err
		}
		signatures = signatures[n:]
	}
	return out, nil
}

// readSent adds to into the 'sent' pairs of one chunk of signatures.
func (d *Dispatcher) readSent(ctx context.Context, signatures []string, into map[string]bool) error {
	const q = `
SELECT signature, endpoint_id
FROM webhook_deliveries
WHERE signature IN (?) AND status = 'sent'`
	rows, err := d.conn.Query(ctx, q, signatures)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sig string
		var endpointID uuid.UUID
		if err := rows.Scan(&sig, &endpointID); err != nil {
			return err
		}
		into[sig+"|"+endpointID.String()] = true
	}
	return rows.Err()
}

func (d *Dispatcher) recordDelivery(
	ctx context.Context,
	ep Endpoint,
	ev Event,
	attempt uint8,
	status string,
	httpStatus int,
	errStr string,
	durMS uint32,
) {
	if d.conn == nil {
		return
	}
	endpointUUID, _ := uuid.Parse(ep.ID)
	const ins = `
INSERT INTO webhook_deliveries
   (ts, signature, endpoint_id, attempt, status, http_status, error, duration_ms, event_ts, rule_id, severity)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	err := d.write(ctx, func(wctx context.Context) error {
		return d.conn.Exec(wctx, ins,
			d.nowFn(), ev.Signature, endpointUUID, attempt, status,
			uint16(httpStatus), truncate(errStr, 4096), durMS,
			ev.Timestamp, ev.RuleID, ev.Severity,
		)
	})
	if err != nil {
		// A 'sent' row lost here is an event a later tick that reads it
		// again posts a second time.
		obs.WebhookDispatcherErrorsTotal.WithLabelValues("ledger_write").Inc()
		slog.Warn("notifier: record delivery failed", "err", err, "endpoint", ep.Name, "status", status)
	}
}

// write runs one ledger or audit insert once a writer slot is free (see
// defaultLedgerWriters). It runs on a context of its own, bounded by
// ledgerWriteTimeout, rather than on ctx: what it records has already
// happened, and a post that went out must be recorded even when the
// tick is cancelled just after it, or the next leader posts it again.
func (d *Dispatcher) write(ctx context.Context, insert func(context.Context) error) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	if d.writers != nil {
		select {
		case d.writers <- struct{}{}:
			defer func() { <-d.writers }()
		case <-wctx.Done():
			return wctx.Err()
		}
	}
	return insert(wctx)
}

// recordAuditFailure writes an audit_events row when a webhook
// dispatch fails permanently — either a 4xx response, a formatter
// error, or maxAttempts exhausted. Surfacing this in the audit ledger
// is the "no silent failures" guarantee from CLAUDE.md.
func (d *Dispatcher) recordAuditFailure(ctx context.Context, ep Endpoint, ev Event, cause error) {
	if d.audit == nil {
		return
	}
	_ = d.write(ctx, func(wctx context.Context) error {
		return d.audit.Record(wctx, audit.Event{
			Actor:    "notifier",
			Action:   audit.ActionUpdate,
			Resource: audit.ResourceWebhook,
			Target:   ep.ID,
			After: map[string]any{
				"webhook_name":   ep.Name,
				"webhook_kind":   ep.Kind,
				"event_rule":     ev.RuleID,
				"event_scope":    ev.Scope,
				"event_state":    ev.State,
				"event_severity": ev.Severity,
				"signature":      ev.Signature,
				"error":          cause.Error(),
			},
		})
	})
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// Routes reports whether ev goes to ep. An opened or escalated event
// goes where its severity passes the filter. A close goes to the
// endpoints that were notified in its episode: those whose filter passes
// any severity in its store.LabelNotifiedSeverities label, so a RESOLVED
// reaches the endpoint that got the OPEN even though the close carries
// the episode's peak severity. A close without the label is routed by
// its severity.
func Routes(ep Endpoint, ev Event) bool {
	if ev.State == "closed" {
		if notified, ok := ev.Labels[store.LabelNotifiedSeverities]; ok && notified != "" {
			for _, s := range strings.Split(notified, ",") {
				if ep.SeverityAllowed(strings.TrimSpace(s)) {
					return true
				}
			}
			return false
		}
	}
	return ep.SeverityAllowed(ev.Severity)
}
