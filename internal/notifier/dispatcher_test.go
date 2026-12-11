package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// newTestDispatcher returns a dispatcher with no ClickHouse connection
// and tight retry timings suitable for unit tests. Use for tests that
// exercise post / deliverWithRetry / SendTest in isolation.
func newTestDispatcher() *Dispatcher {
	return &Dispatcher{
		http:           http.DefaultClient,
		tick:           defaultTick,
		limit:          defaultBatchLimit,
		rescue:         defaultRescueWindow,
		maxAttempts:    3,
		postTimeout:    2 * time.Second,
		initialBackoff: 1 * time.Millisecond,
		nowFn:          func() time.Time { return time.Now().UTC() },
	}
}

func TestDispatcher_DeliverWithRetry_Success(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("hits = %d, want 1 (no retry on 2xx)", got)
	}
}

func TestDispatcher_DeliverWithRetry_RetryThenSuccess(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Errorf("hits = %d, want 3 (two retries then success)", got)
	}
}

func TestDispatcher_DeliverWithRetry_ExhaustsOn5xx(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Errorf("hits = %d, want 3 (maxAttempts)", got)
	}
}

func TestDispatcher_DeliverWithRetry_NoRetryOn4xx(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("hits = %d, want 1 (4xx is permanent)", got)
	}
}

func TestDispatcher_DeliverWithRetry_Retry429(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n < 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Errorf("hits = %d, want 2 (429 retries once then succeeds)", got)
	}
}

func TestDispatcher_SendTest_SuccessRecordsCounter(t *testing.T) {
	var (
		hits int32
		body []byte
		ct   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		ct = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusNoContent)
		_ = body
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "slack", URL: srv.URL}
	res, err := d.SendTest(context.Background(), ep)
	if err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if !res.OK {
		t.Errorf("res.OK = false; want true")
	}
	if res.HTTPStatus != http.StatusNoContent {
		t.Errorf("HTTPStatus = %d, want %d", res.HTTPStatus, http.StatusNoContent)
	}
	if ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestDispatcher_SendTest_SkippedByFilter(t *testing.T) {
	d := newTestDispatcher()
	ep := Endpoint{
		ID:             "00000000-0000-0000-0000-000000000001",
		Kind:           "slack",
		URL:            "http://unused",
		SeverityFilter: []string{"critical"},
	}
	res, err := d.SendTest(context.Background(), ep)
	if err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if !res.Skipped {
		t.Errorf("res.Skipped = false; want true (filter excludes info)")
	}
}

func TestDispatcher_SendTest_PropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	res, err := d.SendTest(context.Background(), ep)
	if err == nil {
		t.Fatalf("expected error on 401")
	}
	if res.OK {
		t.Errorf("res.OK true on 401")
	}
	if res.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("HTTPStatus = %d, want 401", res.HTTPStatus)
	}
}

func TestDispatcher_PostHonorsCustomHeaders(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{
		ID:      "00000000-0000-0000-0000-000000000001",
		Kind:    "http",
		URL:     srv.URL,
		Headers: map[string]string{"Authorization": "Bearer s3cret"},
	}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if gotAuth != "Bearer s3cret" {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer s3cret")
	}
}

func TestDispatcher_PostCannotOverrideContentType(t *testing.T) {
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()

	ep := Endpoint{
		ID:      "00000000-0000-0000-0000-000000000001",
		Kind:    "http",
		URL:     srv.URL,
		Headers: map[string]string{"Content-Type": "text/plain"},
	}
	d.deliverWithRetry(context.Background(), ep, sampleEvent())
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (must not be overridable)", gotCT)
	}
}

func TestDispatcher_DeliverWithRetry_RespectsContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := newTestDispatcher()
	d.http = srv.Client()
	d.initialBackoff = 50 * time.Millisecond
	d.maxAttempts = 5

	ep := Endpoint{ID: "00000000-0000-0000-0000-000000000001", Kind: "http", URL: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	d.deliverWithRetry(ctx, ep, sampleEvent())
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("deliverWithRetry blocked %v after ctx cancel, want fast return", elapsed)
	}
}

// ledgerConn answers the delivery-ledger lookup from sent and records
// how many signatures each query named. Only Query is implemented.
type ledgerConn struct {
	driver.Conn
	sent  map[string]string // signature → endpoint ID with a 'sent' row
	asked []int
}

func (c *ledgerConn) Query(_ context.Context, _ string, args ...any) (driver.Rows, error) {
	sigs := args[0].([]string)
	c.asked = append(c.asked, len(sigs))
	r := &pairRows{}
	for _, s := range sigs {
		if ep, ok := c.sent[s]; ok {
			r.pairs = append(r.pairs, [2]string{s, ep})
		}
	}
	return r, nil
}

// pairRows serves (signature, endpoint_id) rows.
type pairRows struct {
	driver.Rows
	pairs [][2]string
	next  int
}

func (r *pairRows) Next() bool {
	r.next++
	return r.next <= len(r.pairs)
}

func (r *pairRows) Scan(dest ...any) error {
	p := r.pairs[r.next-1]
	id, err := uuid.Parse(p[1])
	if err != nil {
		return err
	}
	*dest[0].(*string) = p[0]
	*dest[1].(*uuid.UUID) = id
	return nil
}

func (r *pairRows) Close() error { return nil }
func (r *pairRows) Err() error   { return nil }

// A batch that reads a busy second can name thousands of signatures,
// more than fit in one query, so the ledger is read in chunks and the
// answers merged.
func TestDispatcher_AlreadySent_AsksInChunks(t *testing.T) {
	const ep = "00000000-0000-0000-0000-0000000000aa"
	conn := &ledgerConn{sent: map[string]string{}}
	sigs := make([]string, 2500)
	for i := range sigs {
		sigs[i] = fmt.Sprintf("sig-%04d", i)
		if i%600 == 0 { // 0, 600, 1200, 1800, 2400: some in every chunk
			conn.sent[sigs[i]] = ep
		}
	}
	d := newTestDispatcher()
	d.conn = conn

	got, err := d.alreadySent(context.Background(), sigs)
	if err != nil {
		t.Fatalf("alreadySent: %v", err)
	}
	if want := []int{1000, 1000, 500}; !slices.Equal(conn.asked, want) {
		t.Errorf("signatures per query = %v, want %v", conn.asked, want)
	}
	if len(got) != len(conn.sent) {
		t.Errorf("found %d sent pairs, want %d", len(got), len(conn.sent))
	}
	for sig := range conn.sent {
		if !got[sig+"|"+ep] {
			t.Errorf("%s not reported as sent", sig)
		}
	}

	conn.asked = nil
	d.ledgerChunk = 7
	if _, err := d.alreadySent(context.Background(), sigs[:20]); err != nil {
		t.Fatalf("alreadySent: %v", err)
	}
	if want := []int{7, 7, 6}; !slices.Equal(conn.asked, want) {
		t.Errorf("with a chunk of 7, signatures per query = %v, want %v", conn.asked, want)
	}

	conn.asked = nil
	got, err = d.alreadySent(context.Background(), nil)
	if err != nil || len(got) != 0 || len(conn.asked) != 0 {
		t.Errorf("no signatures: got %v, err %v, %d queries; want nothing asked", got, err, len(conn.asked))
	}
}

// gauge tracks how many of something are running at once and the most
// there have been.
type gauge struct {
	mu        sync.Mutex
	now, most int
}

func (g *gauge) enter() {
	g.mu.Lock()
	g.now++
	g.most = max(g.most, g.now)
	g.mu.Unlock()
}

func (g *gauge) leave() {
	g.mu.Lock()
	g.now--
	g.mu.Unlock()
}

func (g *gauge) peak() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.most
}

// slowEndpoints is an HTTPClient for kind "http" endpoints. It answers
// 204 after wait and records each event posted, keyed by endpoint URL
// and signature, and how many posts were open at once.
type slowEndpoints struct {
	wait  time.Duration
	open  gauge
	mu    sync.Mutex
	posts map[string]int
}

func (c *slowEndpoints) Do(req *http.Request) (*http.Response, error) {
	var ev Event
	if err := json.NewDecoder(req.Body).Decode(&ev); err != nil {
		return nil, err
	}
	c.open.enter()
	defer c.open.leave()
	c.mu.Lock()
	c.posts[req.URL.String()+" "+ev.Signature]++
	c.mu.Unlock()
	time.Sleep(c.wait)
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

// A batch holds every event of its last second, thousands when one
// evaluation opened them all, so its deliveries go out a few at a time
// rather than all at once.
func TestDispatcher_DeliverAll_CapsDeliveriesInFlight(t *testing.T) {
	c := &slowEndpoints{wait: 30 * time.Millisecond, posts: map[string]int{}}
	d := newTestDispatcher()
	d.http = c
	d.maxInFlight = 3

	eps := []Endpoint{
		{ID: "00000000-0000-0000-0000-0000000000a1", Kind: "http", URL: "http://a.invalid/hook"},
		{ID: "00000000-0000-0000-0000-0000000000a2", Kind: "http", URL: "http://b.invalid/hook"},
		// sampleEvent is critical, which this endpoint does not take.
		{ID: "00000000-0000-0000-0000-0000000000a3", Kind: "http", URL: "http://c.invalid/hook", SeverityFilter: []string{"warning"}},
	}
	events := make([]Event, 10)
	for i := range events {
		ev := sampleEvent()
		ev.Scope = fmt.Sprintf("exporter=10.0.0.%d", i)
		ev.Signature = SignatureFor(ev.Timestamp, ev.RuleID, ev.Scope, ev.GroupKey, ev.State)
		events[i] = ev
	}
	sent := map[string]bool{events[0].Signature + "|" + eps[0].ID: true}

	want := map[string]int{}
	for _, ev := range events {
		for _, ep := range eps[:2] {
			if !sent[ev.Signature+"|"+ep.ID] {
				want[ep.URL+" "+ev.Signature] = 1
			}
		}
	}

	started := d.deliverAll(context.Background(), events, eps, sent)
	if started != len(want) {
		t.Errorf("started %d deliveries, want %d", started, len(want))
	}
	if !maps.Equal(c.posts, want) {
		t.Errorf("posted %v, want each of %v once", c.posts, want)
	}
	if got := c.open.peak(); got != d.maxInFlight {
		t.Errorf("at most %d posts open at once, want %d", got, d.maxInFlight)
	}
}

// Once the tick is cancelled, deliverAll starts nothing more.
func TestDispatcher_DeliverAll_StopsWhenCancelled(t *testing.T) {
	c := &slowEndpoints{posts: map[string]int{}}
	d := newTestDispatcher()
	d.http = c
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ep := Endpoint{ID: "00000000-0000-0000-0000-0000000000a1", Kind: "http", URL: "http://a.invalid/hook"}
	if n := d.deliverAll(ctx, []Event{sampleEvent()}, []Endpoint{ep}, nil); n != 0 || len(c.posts) != 0 {
		t.Errorf("cancelled tick started %d deliveries and posted %d, want none", n, len(c.posts))
	}
}

// ledgerWrites is a driver.Conn that takes delivery-ledger inserts. It
// records the status of each (the fifth argument) and how many ran at
// once, and like ClickHouse it refuses an insert whose context is done.
type ledgerWrites struct {
	driver.Conn
	wait     time.Duration
	open     gauge
	mu       sync.Mutex
	statuses []string
}

func (c *ledgerWrites) Exec(ctx context.Context, _ string, args ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.open.enter()
	defer c.open.leave()
	time.Sleep(c.wait)
	c.mu.Lock()
	c.statuses = append(c.statuses, args[4].(string))
	c.mu.Unlock()
	return nil
}

func (c *ledgerWrites) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.statuses)
}

// However many deliveries are in flight, only a few ledger inserts run
// at once, so the engine and the lease keep most of the shared pool.
func TestDispatcher_RecordDelivery_CapsLedgerWriters(t *testing.T) {
	conn := &ledgerWrites{wait: 10 * time.Millisecond}
	d := newTestDispatcher()
	d.conn = conn
	d.writers = make(chan struct{}, 2)
	ep := Endpoint{ID: "00000000-0000-0000-0000-0000000000a1", Kind: "http", Name: "a"}

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.recordDelivery(context.Background(), ep, sampleEvent(), 1, statusSent, 204, "", 1)
		}()
	}
	wg.Wait()
	if got := len(conn.recorded()); got != 12 {
		t.Errorf("recorded %d deliveries, want 12", got)
	}
	if got := conn.open.peak(); got != 2 {
		t.Errorf("at most %d ledger inserts ran at once, want 2", got)
	}
}

// answer is an HTTPClient that answers every post with one status.
type answer int

func (a answer) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(a), Body: http.NoBody}, nil
}

// cancelAfterPost is an HTTPClient that cancels the tick once the post
// has been answered: the post went out, then shutdown came.
type cancelAfterPost struct {
	inner  HTTPClient
	cancel context.CancelFunc
}

func (c cancelAfterPost) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.inner.Do(req)
	c.cancel()
	return resp, err
}

// A post that went out is recorded as sent even when the tick is
// cancelled straight after it. Otherwise the next leader posts it again.
func TestDispatcher_SentIsRecordedWhenTheTickIsCancelled(t *testing.T) {
	conn := &ledgerWrites{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newTestDispatcher()
	d.conn = conn
	d.http = cancelAfterPost{answer(http.StatusNoContent), cancel}

	ep := Endpoint{ID: "00000000-0000-0000-0000-0000000000a1", Kind: "http", Name: "a"}
	d.deliverWithRetry(ctx, ep, sampleEvent())
	if ctx.Err() == nil {
		t.Fatal("the tick was not cancelled")
	}
	if got := conn.recorded(); !slices.Equal(got, []string{statusSent}) {
		t.Errorf("ledger got %v, want one %q row", got, statusSent)
	}
}

// cancelDuringPost is an HTTPClient whose post is cut short by the
// tick being cancelled.
type cancelDuringPost struct{ cancel context.CancelFunc }

func (c cancelDuringPost) Do(req *http.Request) (*http.Response, error) {
	c.cancel()
	return nil, req.Context().Err()
}

// A post cut short by shutdown or a lost lease says nothing about the
// endpoint: it is not recorded, retried or counted as a failure.
func TestDispatcher_CancelledPostIsNoFailure(t *testing.T) {
	conn := &ledgerWrites{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newTestDispatcher()
	d.conn = conn
	d.http = cancelDuringPost{cancel}
	d.maxAttempts = 1

	retries := obs.WebhookDispatchRetriesTotal.WithLabelValues("http")
	exhausted := obs.WebhookDispatchFailuresTotal.WithLabelValues("http", "exhausted")
	r0, e0 := testutil.ToFloat64(retries), testutil.ToFloat64(exhausted)

	ep := Endpoint{ID: "00000000-0000-0000-0000-0000000000a1", Kind: "http", Name: "a"}
	d.deliverWithRetry(ctx, ep, sampleEvent())
	if got := conn.recorded(); len(got) != 0 {
		t.Errorf("ledger got %v, want nothing recorded", got)
	}
	if got := testutil.ToFloat64(retries) - r0; got != 0 {
		t.Errorf("retries counted = %v, want 0", got)
	}
	if got := testutil.ToFloat64(exhausted) - e0; got != 0 {
		t.Errorf("exhausted deliveries counted = %v, want 0", got)
	}
}

// noQueries is a driver.Conn that fails the test if it is used.
type noQueries struct {
	driver.Conn
	t *testing.T
}

func (c noQueries) QueryRow(context.Context, string, ...any) driver.Row {
	c.t.Error("QueryRow on a cancelled tick")
	return errRow{}
}

func (c noQueries) Query(context.Context, string, ...any) (driver.Rows, error) {
	c.t.Error("Query on a cancelled tick")
	return nil, context.Canceled
}

func (c noQueries) Exec(context.Context, string, ...any) error {
	c.t.Error("Exec on a cancelled tick")
	return context.Canceled
}

// errRow is a driver.Row whose Scan fails.
type errRow struct{}

func (errRow) Err() error           { return context.Canceled }
func (errRow) Scan(...any) error    { return context.Canceled }
func (errRow) ScanStruct(any) error { return context.Canceled }

var dispatcherStages = []string{"cursor_load", "events", "endpoints", "ledger", "cursor_save", "ledger_write"}

func stageCounts() map[string]float64 {
	out := map[string]float64{}
	for _, s := range dispatcherStages {
		out[s] = testutil.ToFloat64(obs.WebhookDispatcherErrorsTotal.WithLabelValues(s))
	}
	return out
}

// Run can start a tick after shutdown or a lost lease: when a tick
// overruns the ticker, the next tick and the cancellation are both
// ready. That tick does nothing and counts nothing.
func TestDispatcher_CancelledTickDoesNothing(t *testing.T) {
	d := newTestDispatcher()
	d.conn = noQueries{t: t}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := stageCounts()
	d.dispatchOnce(ctx)
	if after := stageCounts(); !maps.Equal(after, before) {
		t.Errorf("error counts went from %v to %v, want no change", before, after)
	}
}

// A ClickHouse error ends the tick and is counted; an error that comes
// of the tick being cancelled is not.
func TestDispatcher_StageFailed_CountsOnlyLiveTicks(t *testing.T) {
	c := obs.WebhookDispatcherErrorsTotal.WithLabelValues("endpoints")
	before := testutil.ToFloat64(c)

	stageFailed(context.Background(), "endpoints", "fetch endpoints failed", errors.New("connection reset"))
	if got := testutil.ToFloat64(c) - before; got != 1 {
		t.Errorf("a ClickHouse error counted %v times, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stageFailed(ctx, "endpoints", "fetch endpoints failed", context.Canceled)
	if got := testutil.ToFloat64(c) - before; got != 1 {
		t.Errorf("after a cancelled tick the count rose by %v, want 1 (from the live error only)", got)
	}
}

// A tick cut short leaves the cursor where it was, so the next tick
// reads the batch's unsent events again. That must not depend on the
// driver refusing a cancelled context: the cursor is not even written.
func TestDispatcher_AdvanceCursor_CancelledTickLeavesCursor(t *testing.T) {
	d := newTestDispatcher()
	d.conn = noQueries{t: t}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	from := cursor{LastTS: time.Date(2026, 5, 11, 14, 30, 0, 0, time.UTC)}
	d.advanceCursor(ctx, from, batch{through: from.LastTS.Add(5 * time.Second)})
}
