package notifier

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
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
