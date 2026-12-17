package obs

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// The Overview's ingest panel reads these keys from /health/ingest; a
// rename here would blank the new loss tiles without any test failing.
func TestServeHealth_ExposesLossCounters(t *testing.T) {
	ListenerUp.WithLabelValues("test_health").Set(1)
	UDPSocketDrops.WithLabelValues("test_health").Add(3)
	UDPRcvBufBytes.WithLabelValues("test_health").Set(2 << 20)
	UDPRxQueueBytes.WithLabelValues("test_health").Set(512)
	BatchRowsDropped.WithLabelValues("test_health_table", "buffer_full").Add(5)
	BatchFlushesTotal.WithLabelValues("test_health_table", "error").Add(2)
	BatchRowsTotal.WithLabelValues("test_health_table").Add(100)
	BatchBufferedRows.WithLabelValues("test_health_table").Set(42)

	rec := httptest.NewRecorder()
	ServeHealth().ServeHTTP(rec, httptest.NewRequest("GET", "/health/ingest", nil))
	var got struct {
		ListenerUp       map[string]float64 `json:"listener_up"`
		UDPSocketDrops   map[string]uint64  `json:"udp_socket_drops_total"`
		UDPRxQueue       map[string]float64 `json:"udp_rx_queue_bytes"`
		UDPRcvBuf        map[string]float64 `json:"udp_rcvbuf_bytes"`
		BatchRows        map[string]uint64  `json:"batch_rows_total"`
		BatchRowsDropped []IngestPair       `json:"batch_rows_dropped_total"`
		BatchFlushes     []IngestPair       `json:"batch_flushes_total"`
		BatchBuffered    map[string]float64 `json:"batch_buffered_rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if got.ListenerUp["test_health"] != 1 {
		t.Errorf("listener_up = %v", got.ListenerUp)
	}
	if got.UDPSocketDrops["test_health"] < 3 {
		t.Errorf("udp_socket_drops_total = %v", got.UDPSocketDrops)
	}
	if got.UDPRcvBuf["test_health"] != 2<<20 || got.UDPRxQueue["test_health"] != 512 {
		t.Errorf("rcvbuf = %v, rx queue = %v", got.UDPRcvBuf, got.UDPRxQueue)
	}
	if got.BatchRows["test_health_table"] < 100 || got.BatchBuffered["test_health_table"] != 42 {
		t.Errorf("batch rows = %v, buffered = %v", got.BatchRows, got.BatchBuffered)
	}
	if !hasPair(got.BatchRowsDropped, "test_health_table", "buffer_full", 5) {
		t.Errorf("batch_rows_dropped_total = %+v", got.BatchRowsDropped)
	}
	if !hasPair(got.BatchFlushes, "test_health_table", "error", 2) {
		t.Errorf("batch_flushes_total = %+v", got.BatchFlushes)
	}
}

// The Overview's syslog block reads these keys. The two by-reason maps
// must be objects even when nothing was ever malformed or dropped, so
// the UI can tell "none" from "an ingest that does not report syslog".
func TestServeHealth_ExposesSyslogCounters(t *testing.T) {
	read := func() (map[string]json.RawMessage, IngestSyslog) {
		t.Helper()
		rec := httptest.NewRecorder()
		ServeHealth().ServeHTTP(rec, httptest.NewRequest("GET", "/health/ingest", nil))
		var top map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
			t.Fatalf("decode: %v\n%s", err, rec.Body.String())
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(top["syslog"], &keys); err != nil {
			t.Fatalf("syslog block missing or not an object: %s", rec.Body.String())
		}
		var s IngestSyslog
		if err := json.Unmarshal(top["syslog"], &s); err != nil {
			t.Fatalf("decode syslog: %v", err)
		}
		return keys, s
	}
	keys, before := read()
	for _, k := range []string{"received_total", "parsed_total", "malformed_total", "dropped_total", "truncated_total"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("syslog.%s missing", k)
		}
	}
	for _, k := range []string{"malformed_total", "dropped_total"} {
		if raw := string(keys[k]); len(raw) == 0 || raw[0] != '{' {
			t.Errorf("syslog.%s = %s, want a JSON object (never null)", k, raw)
		}
	}

	SyslogReceived.Add(10)
	SyslogParsed.Add(4)
	SyslogMalformed.WithLabelValues("no_pri").Add(1)
	SyslogDropped.WithLabelValues("rate_limited").Add(3)
	SyslogDropped.WithLabelValues("ignored").Add(2)
	SyslogTruncated.Add(1)

	_, after := read()
	if got := after.Received - before.Received; got != 10 {
		t.Errorf("received_total rose by %d, want 10", got)
	}
	if got := after.Parsed - before.Parsed; got != 4 {
		t.Errorf("parsed_total rose by %d, want 4", got)
	}
	if got := after.Malformed["no_pri"] - before.Malformed["no_pri"]; got != 1 {
		t.Errorf("malformed_total.no_pri rose by %d, want 1", got)
	}
	if got := after.Dropped["rate_limited"] - before.Dropped["rate_limited"]; got != 3 {
		t.Errorf("dropped_total.rate_limited rose by %d, want 3", got)
	}
	if got := after.Dropped["ignored"] - before.Dropped["ignored"]; got != 2 {
		t.Errorf("dropped_total.ignored rose by %d, want 2", got)
	}
	if got := after.Truncated - before.Truncated; got != 1 {
		t.Errorf("truncated_total rose by %d, want 1", got)
	}
}

// dropped_unauthorized_total is the allowlist's refusals summed over
// every source address.
func TestServeHealth_SumsUnauthorizedDrops(t *testing.T) {
	read := func() uint64 {
		t.Helper()
		rec := httptest.NewRecorder()
		ServeHealth().ServeHTTP(rec, httptest.NewRequest("GET", "/health/ingest", nil))
		var got struct {
			Dropped *uint64 `json:"dropped_unauthorized_total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v\n%s", err, rec.Body.String())
		}
		if got.Dropped == nil {
			t.Fatalf("dropped_unauthorized_total missing: %s", rec.Body.String())
		}
		return *got.Dropped
	}
	before := read()
	IngestDroppedUnauthorized.WithLabelValues("192.0.2.1").Add(3)
	IngestDroppedUnauthorized.WithLabelValues("192.0.2.2").Add(4)
	if got := read() - before; got != 7 {
		t.Errorf("dropped_unauthorized_total rose by %d, want 7", got)
	}
}

func hasPair(pairs []IngestPair, protocol, label string, atLeast uint64) bool {
	for _, p := range pairs {
		if p.Protocol == protocol && p.Label == label && p.Value >= atLeast {
			return true
		}
	}
	return false
}
