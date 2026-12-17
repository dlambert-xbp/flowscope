package obs

import (
	"encoding/json"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// IngestHealth is the JSON snapshot exposed by cmd/ingest at
// /health/ingest. It collapses the relevant Prometheus counters
// into a single typed payload the api service can fetch and the
// Overview tab can render. Stable schema — adding new counters
// here should be additive.
type IngestHealth struct {
	StartedAt     time.Time           `json:"started_at"`
	UptimeSeconds int64               `json:"uptime_seconds"`
	UDPReceived   map[string]uint64   `json:"udp_received_total"`
	ParseRecords  []IngestPair        `json:"parse_records_total"`
	ParseErrors   []IngestPair        `json:"parse_errors_total"`
	EmitErrors    map[string]uint64   `json:"emit_errors_total"`
	TemplateCache IngestTemplateCache `json:"template_cache"`
	RingSize      float64             `json:"ring_size"`

	// DroppedUnauthorized is the datagrams refused by the exporter
	// allowlist, summed over sources: the per-source label set is
	// unbounded, so it stays on /metrics.
	DroppedUnauthorized uint64 `json:"dropped_unauthorized_total"`

	// DroppedIgnored is the datagrams refused because an operator
	// ignored the sender, summed over senders.
	DroppedIgnored uint64 `json:"dropped_ignored_total"`

	// Listener and kernel receive health, by listener. UDPSocketDrops
	// is empty (not zero) where the kernel's per-socket counters can't
	// be read, so the UI can say "unavailable" instead of "0".
	ListenerUp     map[string]float64 `json:"listener_up"`
	UDPSocketDrops map[string]uint64  `json:"udp_socket_drops_total"`
	UDPRxQueue     map[string]float64 `json:"udp_rx_queue_bytes"`
	UDPRcvBuf      map[string]float64 `json:"udp_rcvbuf_bytes"`

	// ClickHouse write path, by table. Pairs carry the table in
	// Protocol and the reason (drops) or result (flushes) in Label.
	BatchRows        map[string]uint64  `json:"batch_rows_total"`
	BatchRowsDropped []IngestPair       `json:"batch_rows_dropped_total"`
	BatchFlushes     []IngestPair       `json:"batch_flushes_total"`
	BatchBuffered    map[string]float64 `json:"batch_buffered_rows"`

	// Syslog is the device syslog listener's own counters. They are
	// apart from the flow counters above so that junk on the syslog
	// port never counts against the flow pipeline. Whether the
	// listener is on shows in ListenerUp having a "syslog" entry.
	Syslog IngestSyslog `json:"syslog"`
}

// IngestSyslog is what happened to the datagrams read from the syslog
// socket: received = parsed + sum(malformed) + sum(dropped). Truncated
// messages are among the parsed (and stored) ones.
type IngestSyslog struct {
	Received  uint64            `json:"received_total"`
	Parsed    uint64            `json:"parsed_total"`
	Malformed map[string]uint64 `json:"malformed_total"` // by reason
	Dropped   map[string]uint64 `json:"dropped_total"`   // by reason
	Truncated uint64            `json:"truncated_total"`
}

// IngestPair is one row in a per-pair counter dump. Sorted
// lexicographically for stable JSON output so dashboards can diff
// snapshots cleanly.
type IngestPair struct {
	Protocol string `json:"protocol"` // or table, for batch metrics
	Label    string `json:"label"`    // reason for errors, kind for records, result for flushes
	Value    uint64 `json:"value"`
}

type IngestTemplateCache struct {
	Hits   uint64  `json:"hits"`
	Misses uint64  `json:"misses"`
	Size   float64 `json:"size"`
}

// startedAtUnixNano is captured the first time ServeHealth is
// invoked. SnapshotIngestHealth uses it for the uptime field.
var startedAtUnixNano int64

// SnapshotIngestHealth gathers current counter values into the
// IngestHealth shape. Reads are point-in-time and may not all
// reflect the same instant — the Overview panel that consumes
// this is happy with within-a-tick consistency.
func SnapshotIngestHealth() IngestHealth {
	startedNs := atomic.LoadInt64(&startedAtUnixNano)
	var started time.Time
	if startedNs == 0 {
		started = time.Now()
	} else {
		started = time.Unix(0, startedNs)
	}
	return IngestHealth{
		StartedAt:     started,
		UptimeSeconds: int64(time.Since(started).Seconds()),
		UDPReceived:   counterVecToMap(UDPPacketsReceived, "listener"),
		ParseRecords:  counterVecToPairs(ParseRecordsTotal, "protocol", "kind"),
		ParseErrors:   counterVecToPairs(ParseErrorsTotal, "protocol", "reason"),
		EmitErrors:    counterVecToMap(EmitErrorsTotal, "emitter"),
		TemplateCache: IngestTemplateCache{
			Hits:   counterValue(TemplateCacheHits),
			Misses: counterValue(TemplateCacheMisses),
			Size:   gaugeValue(TemplateCacheSize),
		},
		RingSize: gaugeValue(RingSize),

		DroppedUnauthorized: counterVecSum(IngestDroppedUnauthorized),
		DroppedIgnored:      counterVecSum(IngestDroppedIgnored),

		ListenerUp:     gaugeVecToMap(ListenerUp, "listener"),
		UDPSocketDrops: counterVecToMap(UDPSocketDrops, "listener"),
		UDPRxQueue:     gaugeVecToMap(UDPRxQueueBytes, "listener"),
		UDPRcvBuf:      gaugeVecToMap(UDPRcvBufBytes, "listener"),

		BatchRows:        counterVecToMap(BatchRowsTotal, "table"),
		BatchRowsDropped: counterVecToPairs(BatchRowsDropped, "table", "reason"),
		BatchFlushes:     counterVecToPairs(BatchFlushesTotal, "table", "result"),
		BatchBuffered:    gaugeVecToMap(BatchBufferedRows, "table"),

		Syslog: IngestSyslog{
			Received:  counterValue(SyslogReceived),
			Parsed:    counterValue(SyslogParsed),
			Malformed: counterVecToMap(SyslogMalformed, "reason"),
			Dropped:   counterVecToMap(SyslogDropped, "reason"),
			Truncated: counterValue(SyslogTruncated),
		},
	}
}

// ServeHealth returns the http.Handler for the JSON ingest health
// endpoint. Mounted by ServeMetrics on cmd/ingest.
func ServeHealth() http.Handler {
	atomic.CompareAndSwapInt64(&startedAtUnixNano, 0, time.Now().UnixNano())
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SnapshotIngestHealth())
	})
}

func counterValue(c prometheus.Counter) uint64 {
	if c == nil {
		return 0
	}
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return 0
	}
	return uint64(m.GetCounter().GetValue())
}

func gaugeValue(g prometheus.Gauge) float64 {
	if g == nil {
		return 0
	}
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		return 0
	}
	return m.GetGauge().GetValue()
}

func counterVecToMap(v *prometheus.CounterVec, labelKey string) map[string]uint64 {
	out := map[string]uint64{}
	collect := make(chan prometheus.Metric, 32)
	go func() {
		v.Collect(collect)
		close(collect)
	}()
	for m := range collect {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			continue
		}
		for _, lp := range d.GetLabel() {
			if lp.GetName() == labelKey {
				out[lp.GetValue()] = uint64(d.GetCounter().GetValue())
				break
			}
		}
	}
	return out
}

// counterVecSum adds up every series of v.
func counterVecSum(v *prometheus.CounterVec) uint64 {
	var sum uint64
	collect := make(chan prometheus.Metric, 32)
	go func() {
		v.Collect(collect)
		close(collect)
	}()
	for m := range collect {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			continue
		}
		sum += uint64(d.GetCounter().GetValue())
	}
	return sum
}

func gaugeVecToMap(v *prometheus.GaugeVec, labelKey string) map[string]float64 {
	out := map[string]float64{}
	collect := make(chan prometheus.Metric, 32)
	go func() {
		v.Collect(collect)
		close(collect)
	}()
	for m := range collect {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			continue
		}
		for _, lp := range d.GetLabel() {
			if lp.GetName() == labelKey {
				out[lp.GetValue()] = d.GetGauge().GetValue()
				break
			}
		}
	}
	return out
}

func counterVecToPairs(v *prometheus.CounterVec, keyA, keyB string) []IngestPair {
	out := []IngestPair{}
	collect := make(chan prometheus.Metric, 32)
	go func() {
		v.Collect(collect)
		close(collect)
	}()
	for m := range collect {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			continue
		}
		var a, b string
		for _, lp := range d.GetLabel() {
			switch lp.GetName() {
			case keyA:
				a = lp.GetValue()
			case keyB:
				b = lp.GetValue()
			}
		}
		out = append(out, IngestPair{
			Protocol: a,
			Label:    b,
			Value:    uint64(d.GetCounter().GetValue()),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Protocol != out[j].Protocol {
			return out[i].Protocol < out[j].Protocol
		}
		return out[i].Label < out[j].Label
	})
	return out
}
