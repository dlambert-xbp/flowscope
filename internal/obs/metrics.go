// Package obs centralises FlowScope observability — Prometheus
// metrics, structured logging helpers, and the small HTTP server that
// exposes /metrics on services that don't already run an HTTP stack
// (today: cmd/ingest).
//
// Every counter visible on the Overview dashboard's "Receiver health"
// tile must originate here. Adding a new failure mode means adding the
// counter in the same PR — see VISION.md §11 #6.
package obs

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// API metrics.
var (
	// APIUnauthRequestsTotal counts requests the api let through
	// without a credential: FLOWSCOPE_AUTH_MODE=open and no shared
	// token, active API token or OIDC session key configured (the
	// "unauth-bypass" subject in internal/authz). It stays at zero in
	// the default "required" mode. A rising value means the API is
	// serving unauthenticated traffic.
	APIUnauthRequestsTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_api_unauth_requests_total",
			Help: "Requests served without authentication because FLOWSCOPE_AUTH_MODE=open and no credential is configured.",
		},
	)

	// AuthOIDCRejectedTotal counts OIDC logins the api refused after
	// the provider had authenticated the person, by reason. The
	// reasons are the closed set in internal/ssopolicy
	// (no_allowed_domains, no_email, email_unverified,
	// domain_not_allowed, hd_not_allowed); the email and its domain
	// are never a label. cmd/api registers every reason at zero on
	// startup, so a rate over the series works from the first
	// rejection.
	AuthOIDCRejectedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_auth_oidc_rejected_total",
			Help: "OIDC logins refused by the sign-in policy (allowed domains, verified email), by reason.",
		},
		[]string{"reason"},
	)
)

// Live stream (WS /api/stream) metrics. internal/stream registers every
// reason at zero when the hub is built.
var (
	// StreamClients is the number of WebSocket clients that have
	// authenticated and are connected to this api replica.
	StreamClients = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_api_stream_clients",
			Help: "Authenticated WebSocket clients connected to /api/stream on this replica.",
		},
	)

	// StreamTopics is the number of distinct (stream, query) pairs
	// that have at least one subscriber. Each runs one query per
	// tick, however many clients are subscribed to it.
	StreamTopics = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_api_stream_topics",
			Help: "Distinct (stream, query) topics with at least one subscriber; each runs one query per tick.",
		},
	)

	// StreamMessagesSent counts frames written to stream clients:
	// data frames, the ready frame, heartbeats and rejections.
	StreamMessagesSent = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_messages_sent_total",
			Help: "Frames written to /api/stream clients.",
		},
	)

	// StreamSlowClientsDropped counts clients disconnected because
	// their send buffer was full when a frame was due.
	StreamSlowClientsDropped = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_slow_clients_dropped_total",
			Help: "Stream clients disconnected because they did not read fast enough (send buffer full).",
		},
	)

	// StreamRejected counts connections to /api/stream that were
	// refused or ended by the server for a reason other than being
	// slow: origin (cross-origin handshake), capacity, handshake (not a
	// WebSocket upgrade), auth_timeout, bad_auth (first frame was not
	// an auth frame), unauthorized, forbidden, auth_error (the gate
	// could not decide), session_ended (a periodic re-check of the
	// credential failed on an established connection).
	StreamRejected = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_rejected_total",
			Help: "Connections to /api/stream refused or ended by the server, by reason.",
		},
		[]string{"reason"},
	)

	// StreamSubscribeRejected counts client frames the hub did not
	// act on: bad_message, unknown_stream, bad_query,
	// too_many_subscriptions (per client), too_many_topics (per
	// replica). The client falls back to polling for that data.
	StreamSubscribeRejected = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_subscribe_rejected_total",
			Help: "Client frames on /api/stream the server refused, by reason.",
		},
		[]string{"reason"},
	)

	// StreamSourceErrors counts ticks on which a stream's query
	// answered something other than 200 (the frame carries that
	// status and the error body, as the REST endpoint would).
	StreamSourceErrors = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_source_errors_total",
			Help: "Stream ticks whose query did not answer 200, by stream.",
		},
		[]string{"stream"},
	)

	// StreamRingFallback counts live-tail answers (/api/flows/recent,
	// and so the "flows" stream) that came from the ClickHouse query
	// instead of ingest's hot rings, by reason: unreachable (an ingest
	// ring could not be resolved or fetched), gap (a ring had already
	// overwritten flows the tail had not seen, or an ingest replica
	// restarted or appeared, and the ring alone could not fill the
	// tail), directory (the hidden-sender set could not be read),
	// capacity (too many distinct filters live at once). The first
	// answer for a filter reads ClickHouse too (older rows than the
	// rings hold); that is not a fallback and is not counted.
	StreamRingFallback = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_api_stream_ring_fallback_total",
			Help: "Live-tail answers read from ClickHouse instead of ingest's hot rings, by reason.",
		},
		[]string{"reason"},
	)
)

// Listener / receiver metrics.
var (
	// UDPPacketsReceived counts datagrams accepted from the kernel
	// per listener. Datagrams the kernel dropped before ingest could
	// read them are counted separately in UDPSocketDrops.
	UDPPacketsReceived = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_udp_packets_received_total",
			Help: "Total UDP datagrams received per listener.",
		},
		[]string{"listener"},
	)

	// ParseRecordsTotal counts records emitted by parsers, by
	// protocol (netflow.v5 / netflow.v9 / ipfix / sflow.v5) and
	// kind (flow / counter).
	ParseRecordsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_parse_records_total",
			Help: "Total records produced by parsers, by protocol and kind.",
		},
		[]string{"protocol", "kind"},
	)

	// ParseErrorsTotal counts parse failures. Reasons are short
	// stable identifiers (short_packet, bad_version, truncated,
	// template_miss, ...).
	ParseErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_parse_errors_total",
			Help: "Total parse errors by protocol and reason.",
		},
		[]string{"protocol", "reason"},
	)

	// IngestDroppedUnauthorized counts UDP datagrams dropped at the
	// listener because the source IP is not on the exporter
	// allowlist (or its row is disabled). Labeled by exporter so the
	// Overview "Receiver health" panel can highlight which sources
	// are being rejected. Empty allowlist = accept-all and never
	// increments this counter.
	//
	// Cardinality note: a hostile sender can spray packets from
	// random source IPs and bloat this label set. Operators running
	// in deny-by-default mode should fronted the listener with a UDP
	// firewall rule that limits sources to the management subnet —
	// the same rule that would normally precede an allowlist anyway.
	// IngestDroppedIgnored counts UDP datagrams dropped at the listener
	// because an operator ignored the sender (device_decisions, newest
	// decision "ignored"). Labeled by exporter: the label set is the
	// operator's own ignore list, so it stays as small as that list.
	IngestDroppedIgnored = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_ingest_dropped_ignored_total",
			Help: "UDP datagrams dropped at the listener because an operator ignored the sender.",
		},
		[]string{"exporter"},
	)

	// IngestIgnoredRefreshFailures counts failed reads of the ignored
	// senders. Ingest keeps dropping the list it last read, so a
	// sender ignored or un-ignored since then is not picked up until a
	// read succeeds.
	IngestIgnoredRefreshFailures = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_ingest_ignored_refresh_failures_total",
			Help: "Failed reads of the ignored-senders list by ingest. The previous list stays in force.",
		},
	)

	IngestDroppedUnauthorized = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_ingest_dropped_unauthorized_total",
			Help: "UDP datagrams dropped at the listener because the source is not on the exporter allowlist (or is disabled).",
		},
		[]string{"exporter"},
	)

	// UDPSocketDrops counts datagrams the kernel discarded on a
	// listener's socket before ingest read them — almost always a
	// full receive buffer (ingest fell behind a burst), occasionally
	// a bad checksum. Linux only: sampled from the per-socket drops
	// column of /proc/self/net/udp{,6}. A rising value means flows
	// are being lost; raise FLOWSCOPE_UDP_RCVBUF_BYTES (and the
	// host's net.core.rmem_max) or give ingest more CPU.
	UDPSocketDrops = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_udp_socket_drops_total",
			Help: "Datagrams the kernel dropped on a listener socket before ingest read them (receive buffer full or bad checksum), by listener.",
		},
		[]string{"listener"},
	)

	// UDPRxQueueBytes is the listener socket's current receive-queue
	// depth, sampled together with UDPSocketDrops. A value close to
	// UDPRcvBufBytes means drops are imminent.
	UDPRxQueueBytes = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "flowscope_udp_rx_queue_bytes",
			Help: "Bytes waiting in a listener socket's kernel receive queue, by listener.",
		},
		[]string{"listener"},
	)

	// UDPRcvBufBytes is the receive buffer size the kernel granted
	// each listener socket, as getsockopt(SO_RCVBUF) reports it (Linux
	// doubles the requested value for its own bookkeeping).
	UDPRcvBufBytes = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "flowscope_udp_rcvbuf_bytes",
			Help: "Kernel receive buffer size (SO_RCVBUF) of each listener socket, by listener.",
		},
		[]string{"listener"},
	)

	// ListenerUp is 1 while a listener is bound and reading and 0
	// once it has stopped. A listener that stops unexpectedly also
	// takes the process down so the orchestrator restarts it.
	ListenerUp = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "flowscope_listener_up",
			Help: "1 while the UDP listener is bound and reading, 0 after it stops, by listener.",
		},
		[]string{"listener"},
	)
)

// Device syslog metrics.
//
// Syslog has its own counters instead of sharing
// flowscope_udp_packets_received_total, flowscope_parse_records_total
// and flowscope_parse_errors_total. Overview sums those three over
// every listener and protocol to judge the flow pipeline, and a stream
// of junk on the syslog port must not turn that verdict red.
//
// Every datagram read from the syslog socket ends in exactly one of
// three places, so
//
//	received = parsed + sum(malformed) + sum(dropped)
//
// None of them is labelled by sender: UDP source addresses can be
// forged, and a per-sender label would grow without bound.
var (
	// SyslogReceived counts every datagram read from the syslog socket.
	SyslogReceived = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_syslog_received_total",
			Help: "Datagrams read from the syslog socket.",
		},
	)

	// SyslogParsed counts messages parsed and handed to the log
	// emitter. Whether they then reach ClickHouse is the batcher's
	// business: flowscope_batch_rows_dropped_total{table="device_logs"}.
	SyslogParsed = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_syslog_parsed_total",
			Help: "Syslog messages parsed and handed on for storage.",
		},
	)

	// SyslogMalformed counts datagrams that are not syslog and are not
	// stored. reason is "empty", "no_pri" (does not start with a
	// priority field), "bad_pri" or "other".
	SyslogMalformed = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_syslog_malformed_total",
			Help: "Datagrams on the syslog port that are not syslog and were not stored, by reason (empty / no_pri / bad_pri / other).",
		},
		[]string{"reason"},
	)

	// SyslogDropped counts datagrams refused before parsing. reason is
	// "ignored" (an operator ignored the sender), "unauthorized" (not
	// on the exporter allowlist), "rate_limited" (the sender is over
	// FLOWSCOPE_SYSLOG_RATE_PER_SENDER) or "sender_table_full" (more
	// senders than the rate limiter tracks). The first two are also
	// counted per sender in flowscope_ingest_dropped_ignored_total and
	// flowscope_ingest_dropped_unauthorized_total, like any other
	// refused datagram.
	SyslogDropped = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_syslog_dropped_total",
			Help: "Syslog datagrams refused before parsing, by reason (ignored / unauthorized / rate_limited / sender_table_full).",
		},
		[]string{"reason"},
	)

	// SyslogTruncated counts messages stored with their text cut at
	// the length cap. They are stored, so this is not part of the
	// received = parsed + malformed + dropped sum.
	SyslogTruncated = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_syslog_truncated_total",
			Help: "Syslog messages stored with their text cut at the length cap.",
		},
	)
)

// NetFlow v9 / IPFIX template cache metrics.
var (
	TemplateCacheHits = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_template_cache_hits_total",
			Help: "Total NetFlow v9 / IPFIX template lookup hits (data flowsets decoded).",
		},
	)

	TemplateCacheMisses = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_template_cache_misses_total",
			Help: "Total NetFlow v9 / IPFIX template lookup misses (data flowsets dropped).",
		},
	)

	TemplateCacheSize = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_template_cache_size",
			Help: "Number of templates currently cached.",
		},
	)
)

// Running-total (cumulative) counter conversion for exporters that send
// a connection's total so far in every update (Check Point, matched on
// IE 346 privateEnterpriseNumber = 2620). See internal/netflow/cumulative.go.
var (
	// NetflowCumulativeRecords counts converted records by outcome:
	// delta (difference from the previous update), first (first update
	// of a connection not remembered, emitted whole), first_prorated
	// (same during warm-up for a long-lived connection, prorated to an
	// estimate), small_untracked (under the size threshold and not
	// remembered: emitted whole, not stored), reset (the
	// counters went back down: emitted whole), zero_dropped (nothing
	// new since the previous update: no row), stale_dropped (an update
	// older than one already counted: no row).
	NetflowCumulativeRecords = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_netflow_cumulative_records_total",
			Help: "NetFlow v9 / IPFIX records whose counters are running totals, converted to deltas, by outcome.",
		},
		[]string{"outcome"},
	)

	// NetflowCumulativeEvictions counts connections forgotten by the
	// converter: idle (dropped with the old generation, no update for at
	// least a rotation period), capacity (dropped by an early rotation at
	// the entry limit) or closed (TCP FIN / RST: the last report).
	NetflowCumulativeEvictions = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_netflow_cumulative_evictions_total",
			Help: "Connections forgotten by the running-total converter, by reason (idle, capacity, closed).",
		},
		[]string{"reason"},
	)

	NetflowCumulativeEntries = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_netflow_cumulative_entries",
			Help: "Connections the running-total converter remembers on this replica.",
		},
	)
)

// Storage / batcher metrics.
var (
	BatchFlushesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_batch_flushes_total",
			Help: "Total batch flushes by table and result (ok / error).",
		},
		[]string{"table", "result"},
	)

	BatchRowsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_batch_rows_total",
			Help: "Total rows successfully written to ClickHouse, by table.",
		},
		[]string{"table"},
	)

	BatchFlushDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "flowscope_batch_flush_duration_seconds",
			Help:    "Latency of batch flush to ClickHouse, by table.",
			Buckets: prometheus.ExponentialBucketsRange(0.001, 5, 12),
		},
		[]string{"table"},
	)

	// BatchRowsDropped counts rows that were parsed but never reached
	// ClickHouse. reason is "buffer_full" (the batcher hit its memory
	// cap because flushes are not keeping up) or "flush_error" (the
	// insert failed or timed out). Failed batches are not retried, so
	// an insert that committed despite reporting an error can never
	// be written twice.
	BatchRowsDropped = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_batch_rows_dropped_total",
			Help: "Rows dropped before reaching ClickHouse, by table and reason (buffer_full / flush_error).",
		},
		[]string{"table", "reason"},
	)

	// BatchBufferedRows is the number of rows waiting in a batcher's
	// buffer for the next flush. It climbs toward the batcher's cap
	// when ClickHouse inserts slow down.
	BatchBufferedRows = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "flowscope_batch_buffered_rows",
			Help: "Rows buffered in memory awaiting the next ClickHouse flush, by table.",
		},
		[]string{"table"},
	)
)

// Hot ring metrics.
var (
	RingSize = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_ring_size",
			Help: "Current number of records in the in-process flow ring.",
		},
	)
)

// Emit fan-out metrics.
var (
	EmitErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_emit_errors_total",
			Help: "Errors returned by sinks during Emit fan-out, by emitter type.",
		},
		[]string{"emitter"},
	)
)

// Webhook dispatcher metrics. Labeled by kind ('slack' | 'teams' |
// 'pagerduty' | 'http') so the Overview panel can show which channel
// type is silent / flapping. result is 'ok' for production sends and
// 'test' for the /webhooks/{id}/test endpoint.
var (
	WebhookDispatchTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_webhook_dispatch_total",
			Help: "Successful webhook POSTs by kind and result.",
		},
		[]string{"kind", "result"},
	)

	WebhookDispatchFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_webhook_dispatch_failures_total",
			Help: "Webhook dispatch failures by kind and reason ('format', 'decrypt', 'client_error', 'exhausted', 'test_network', 'test_status', 'no_crypter').",
		},
		[]string{"kind", "reason"},
	)

	WebhookDispatchRetriesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_webhook_dispatch_retries_total",
			Help: "Webhook dispatch retry attempts (every non-final failed attempt increments this).",
		},
		[]string{"kind"},
	)

	// WebhookDispatcherErrorsTotal counts the webhook dispatcher's
	// ClickHouse errors, by stage. An error reading the cursor, the
	// events, the endpoints or the delivery ledger ends the tick with
	// the cursor where it was, so the next tick reads the same events
	// again; a read stage that keeps failing means webhooks have stopped
	// going out. 'ledger_write' is a delivery the ledger did not record:
	// if it was a 'sent' row, a later tick may post that event again. A
	// tick cut short by shutdown or a lost lease is not counted.
	WebhookDispatcherErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_webhook_dispatcher_errors_total",
			Help: "Webhook dispatcher ClickHouse errors, by stage. 'cursor_load', 'events', 'endpoints' and 'ledger' end the tick, and the next reads the same events again; 'cursor_save' leaves the cursor behind; 'ledger_write' is a delivery left unrecorded, which a later tick may post again.",
		},
		[]string{"stage"},
	)
)

// SNMP scheduler metrics. Labeled by exporter so the Overview panel
// can highlight which devices are misbehaving without aggregating
// across the fleet.
//
// Cardinality note: in practice the exporter set is small (tens to
// low-hundreds of devices). The credentials store + allowlist already
// bound the universe.
var (
	// SNMPWalkFailuresTotal counts inventory walk failures by exporter
	// and stage: "inventory" = the device did not answer the sys* GET,
	// "interfaces" = the interface table walk stopped part-way (the
	// walk's interface rows are not written), "resources" = a CPU,
	// memory, storage, sensor or power-supply table stopped part-way (its
	// samples are not written), "lag_membership" = the port-channel
	// membership column stopped part-way (the interface rows are written
	// with membership unknown), "persist" = ClickHouse insert.
	SNMPWalkFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_walk_failures_total",
			Help: "SNMP inventory walk failures, by exporter and stage.",
		},
		[]string{"exporter", "stage"},
	)

	// SNMPLLDPWalkFailuresTotal counts neighbor-discovery walk failures
	// (LLDP + CDP combined — the walker tries both and only the
	// outermost SNMP failure / persist failure bumps the counter).
	SNMPLLDPWalkFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_lldp_walk_failures_total",
			Help: "LLDP/CDP neighbor walk failures, by exporter.",
		},
		[]string{"exporter"},
	)

	// SNMPLLDPNeighborsTotal counts neighbor rows produced by each
	// walk pass — an operational signal that the topology graph is
	// being kept fresh. A device that suddenly drops to zero is a
	// vendor MIB regression or a cabling change worth noticing.
	SNMPLLDPNeighborsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_lldp_neighbors_total",
			Help: "Cumulative LLDP/CDP neighbors discovered, by exporter.",
		},
		[]string{"exporter"},
	)

	// SNMPRepliesLostTotal counts SNMP requests whose reply did not
	// arrive before the timeout. A table walk resends the request asking
	// for fewer rows, so a lost reply costs time rather than data until
	// several in a row are lost and the walk gives up, which the failure
	// counters record. A steady count against one exporter usually means
	// the path loses IP fragments of big replies, or the agent is
	// overloaded.
	SNMPRepliesLostTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_replies_lost_total",
			Help: "SNMP requests whose reply did not arrive before the timeout, by exporter.",
		},
		[]string{"exporter"},
	)

	// SNMPBGPWalkFailuresTotal counts BGP peer walks that failed in
	// whole or in part, by exporter and stage ("walk" = SNMP, "persist"
	// = ClickHouse insert). The peers of the VRFs that were walked in
	// full are still written.
	SNMPBGPWalkFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_bgp_walk_failures_total",
			Help: "SNMP BGP peer walk failures, by exporter and stage.",
		},
		[]string{"exporter", "stage"},
	)

	// SNMPDiscoveryReadFailuresTotal counts failed reads of the list of
	// exporters SNMP discovery takes from flows, by source:
	// "last_seen" = the exporter_last_seen read failed and discovery
	// scanned a day of raw flows instead; "flows" = that scan failed too,
	// and the tick walked nothing; "forgotten" = the read of hidden
	// senders (forgotten, ignored, pending approval) failed and the tick
	// left out the senders hidden at the last good read, or walked
	// nothing when there was none.
	// AuditWriteFailuresTotal counts audit_events rows that could not
	// be written. The change being audited still went through; this is
	// the only trace that its ledger entry is missing.
	AuditWriteFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_audit_write_failures_total",
			Help: "Audit ledger rows that could not be written. The audited change itself was applied.",
		},
	)

	// DeviceDecisionWriteFailuresTotal counts Discovered-inbox writes
	// (add, ignore, stop ignoring, and the "added" rows written when
	// the site switches to approval mode) that ClickHouse refused. The
	// request that made them failed too; this is what shows it on
	// /metrics.
	DeviceDecisionWriteFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_device_decision_write_failures_total",
			Help: "Discovered-inbox decisions (add, ignore, stop ignoring, mode switch) that could not be written.",
		},
	)

	// RetentionApplyFailuresTotal counts tables whose TTL the api could
	// not set after a retention setting was saved (the ALTER, the
	// queueing of MATERIALIZE TTL, or the timeout around them). The
	// setting itself was stored, the PUT answered 500 naming the table,
	// and Settings → General shows the table's TTL still differing from
	// the setting; cmd/init applies it on its next run.
	RetentionApplyFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_retention_apply_failures_total",
			Help: "Tables whose TTL could not be set when a retention setting was saved, by table.",
		},
		[]string{"table"},
	)

	// OIDCConfigReadFailuresTotal counts reads of the stored OIDC
	// config, made to answer oidc_enabled in /api/config/effective,
	// that failed. Each one is a sign-in page told that SSO is off
	// when it may not be: the "Sign in with SSO" button is missing
	// and this is what says why.
	OIDCConfigReadFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_api_oidc_config_read_failures_total",
			Help: "Reads of the stored OIDC config for /api/config/effective that failed; oidc_enabled was reported false, so the sign-in page did not offer SSO.",
		},
	)

	// TopologyFailuresTotal counts /api/topology ("graph") and
	// /api/topology/trace ("trace") requests the api could not answer:
	// "query" is a ClickHouse read that failed (answered 500), "timeout"
	// a trace that ran past its time limit (answered 504). The operator
	// sees the error text on the Topology page; this is what says how
	// often.
	TopologyFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_api_topology_failures_total",
			Help: "Topology requests that failed, by op (graph, trace) and reason (query: a ClickHouse read failed; timeout: the trace ran past its time limit).",
		},
		[]string{"op", "reason"},
	)

	// TopologyTraceTruncatedTotal counts traces whose conversation had
	// more (device, direction, interface pair) groups than the cap, so
	// the smallest were left out. The response says so (truncated) and
	// the trace view shows it.
	TopologyTraceTruncatedTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_api_topology_trace_truncated_total",
			Help: "Flow-path traces that returned only the largest groups because the conversation had more than the cap.",
		},
	)

	// SNMPAutoBindFailuresTotal counts auto-bind passes in which a
	// device with no SNMP credential answered none of the discovery
	// profiles. The device is tried again after the backoff, when the
	// profiles change, or on "walk now".
	SNMPAutoBindFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_auto_bind_failures_total",
			Help: "Auto-bind passes in which a device with no SNMP credential answered none of the discovery profiles.",
		},
	)

	SNMPDiscoveryReadFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_discovery_read_failures_total",
			Help: "SNMP discovery reads of the exporter list that failed, by source. 'last_seen' fell back to scanning flows; 'flows' skipped the tick; 'forgotten' is the read of hidden senders (forgotten, ignored, pending): the tick reused the last good list, or walked nothing without one.",
		},
		[]string{"source"},
	)

	// SNMPJobsSkippedTotal counts devices that were due for a walk but
	// were not queued, by reason. "queue_full" = the walk queue was full
	// (the workers are behind); the device is offered again on the next
	// dispatch tick, and its lateness then shows in
	// flowscope_snmp_walk_start_lag_seconds.
	SNMPJobsSkippedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_snmp_jobs_skipped_total",
			Help: "Devices due for an SNMP walk that were not queued this tick, by reason (queue_full: the walk queue was full; retried next tick).",
		},
		[]string{"reason"},
	)

	// SNMPJobQueueDepth is the number of walks waiting for a worker,
	// read after each dispatch tick and each time a worker takes a walk.
	// It sitting near the queue's capacity means the worker pool cannot
	// keep up with the fleet at its configured intervals.
	SNMPJobQueueDepth = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_snmp_job_queue_depth",
			Help: "SNMP walks queued and waiting for a worker.",
		},
	)

	// SNMPWalkStartLag is how late each walk started against when it was
	// due: its last walk plus its interval, the time of an operator's
	// "walk now", or (first walk since the service started) the tick
	// that queued it. A dispatch tick is a sixth of the interval (at
	// least 30 s), so lag up to one tick is normal; more means the
	// workers are behind.
	SNMPWalkStartLag = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "flowscope_snmp_walk_start_lag_seconds",
			Help:    "How late an SNMP walk started against when it was due (last walk + interval, or a walk-now request).",
			Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
		},
	)
)

// Alert leader-election metrics. The lease is ClickHouse-backed (see
// migration 000010_leader_lease.sql). These counters are observed by
// the Overview "Receiver health" panel so an operator can spot a
// flapping lease before users notice silent alerts.
var (
	AlertLeaseAcquiredTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_lease_acquired_total",
			Help: "Times this replica won the alert leader lease.",
		},
	)

	AlertLeaseLostTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_lease_lost_total",
			Help: "Times this replica lost the alert leader lease (DB reports a different holder).",
		},
	)

	AlertLeaseRenewFailedTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_lease_renew_failed_total",
			Help: "Failed lease renew attempts (DB error or lease expired before write). A non-zero rate is a red flag.",
		},
	)

	AlertLeaseHeld = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "flowscope_alert_lease_held",
			Help: "1 if this replica currently holds the alert leader lease, 0 otherwise.",
		},
	)

	// AlertRuleEvalFailuresTotal counts rule evaluations that returned
	// an error (typically a ClickHouse query failure). Labelled by
	// template rule_id — a bounded set — not by instance id. While a
	// rule is failing, the engine holds its open alerts as-is rather
	// than auto-closing them. The baseline anomaly rule also counts
	// here when it found its anomalies but could not read which device
	// each was seen on: those are recorded without a device, and none
	// is held.
	AlertRuleEvalFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_alert_rule_eval_failures_total",
			Help: "Alert rule evaluations that failed; open alerts for the rule are held, not closed.",
		},
		[]string{"rule"},
	)

	// AlertUtilUnknownSpeedTotal counts interfaces the
	// interface_utilization_high rule could not judge: counter traffic in
	// its window, and no known speed (never walked by SNMP in the last 7
	// days, or ifSpeed 0). One per interface per evaluation, so its rate
	// is about the number of such interfaces times the evaluations per
	// second.
	AlertUtilUnknownSpeedTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_util_unknown_speed_total",
			Help: "Interfaces with counter traffic that interface_utilization_high skipped because their speed is unknown or 0, counted once per evaluation.",
		},
	)

	// AlertWriteFailuresTotal counts alert_events batches the engine
	// failed to write (one per failed tick). The engine leaves its
	// in-memory state as it was, so the next tick writes the same opens
	// and closes again; a sustained rate means alerts are not reaching
	// the ledger, the UI or the notifier.
	AlertWriteFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_write_failures_total",
			Help: "Alert engine ticks whose alert_events batch failed to write; the opens and closes are retried on the next tick.",
		},
	)

	// AlertOperatorReadFailuresTotal counts ticks the engine skipped
	// because it could not read the operator closes from alert_events.
	// Evaluating without them could auto-close, and notify again, an
	// alert an operator has just closed, so the tick waits.
	AlertOperatorReadFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_operator_read_failures_total",
			Help: "Alert engine ticks skipped because operator closes could not be read from alert_events.",
		},
	)

	// AlertBootstrapFailuresTotal counts failed attempts to rebuild the
	// engine's open alerts from alert_events at the start of a
	// leadership term. The engine evaluates nothing until a rebuild
	// succeeds (it retries every tick): evaluating without it would
	// re-open, and notify again, every alert already open.
	AlertBootstrapFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "flowscope_alert_bootstrap_failures_total",
			Help: "Failed attempts to restore open alerts from alert_events at the start of a leadership term; the engine does not evaluate until one succeeds.",
		},
	)
)

// API metrics.
var (
	// FlowExportAbortedTotal counts flow CSV exports (GET or POST
	// /api/flows/export.csv) that stopped after the download had begun.
	// By then the status code is sent, so the api drops the connection
	// and the browser reports a failed download instead of saving a
	// short file. An export refused before its first byte answers with
	// a JSON error and is not counted here. Reasons:
	//
	//	query        ClickHouse failed or timed out part-way
	//	client_write the client stopped accepting the file (stalled past
	//	             the write deadline, or the write failed)
	//	client_gone  the client disconnected while the api was waiting
	//	             on ClickHouse for more rows
	FlowExportAbortedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "flowscope_flow_export_aborted_total",
			Help: "Flow CSV exports cut off after the download began, by reason (query, client_write, client_gone).",
		},
		[]string{"reason"},
	)
)
