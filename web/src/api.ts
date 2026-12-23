// Typed wrappers around the FlowScope JSON API. Mirrors the Go types
// in internal/store/queries.go. When api/openapi.yaml lands these
// types should be regenerated from it instead of hand-maintained.

import { clock, dateTime } from './lib/time'
import { credentialChanged, credentialEpoch, reportAuthorized, reportUnauthorized } from './authSession'

export type Summary = {
  window: number // nanoseconds (Go time.Duration JSON shape)
  flows: number
  bytes: number
  packets: number
  exporters: number
  newest: string
  oldest: string
}

export type RecentFlow = {
  observed: string
  exporter: string
  exporter_name: string // SNMP-resolved sys_name; empty when not yet walked
  src_addr: string
  dst_addr: string
  src_port: number
  dst_port: number
  proto: number
  bytes: number
  packets: number
  input_ifindex: number
  output_ifindex: number
  src_as: number
  dst_as: number
  tcp_flags: number
  source: string
  /** 1-in-N rate bytes and packets were multiplied by at ingest; above 1 the row is an estimate. 0 = none applied. */
  sampling_rate: number
}

export type InterfaceRow = {
  exporter: string
  sys_name: string // SNMP-resolved hostname; empty when not yet walked
  ifindex: number
  if_descr: string // SNMP-resolved interface name (e.g. Te1/0/47)
  if_alias: string // operator-set description, optional
  last_seen: string
  in_bps_latest: number
  out_bps_latest: number
  in_bps_peak: number
  out_bps_peak: number
  source: string
}

// IFACE_PEAK_TITLE explains the "peak" columns of an interface list: a
// counter row's rates are averages over about a minute (the per-minute
// counter rollup), not single sample steps; a flow row's over one flow
// bucket.
export const IFACE_PEAK_TITLE =
  'highest rate in the range: from counters, the highest average over about a minute; from flow records, the busiest flow bucket'

export type InterfaceTimeseriesPoint = {
  ts: string
  in_bps: number
  out_bps: number
}

export type InterfaceTimeseries = {
  exporter: string
  sys_name: string
  ifindex: number
  if_descr: string
  if_alias: string
  window_seconds: number
  source: string
  // What one point averages over: 0 = one counter-sample step (ranges up
  // to an hour), 60 = about a minute from the counter rollup (longer
  // ranges); the flow bucket when source is "flows".
  step_seconds: number
  points: InterfaceTimeseriesPoint[]
}

export type Device = {
  exporter: string
  sys_name: string // SNMP-resolved hostname; empty when not yet walked
  // sys_location comes from device_inventory.sys_location, joined into
  // /api/devices by the latest-inventory CTE. Empty when SNMP has not
  // walked the exporter; the Devices left-rail uses it to group
  // exporters by site (see lib/deviceGroups.ts).
  sys_location: string
  // sys_object_id and sys_descr are the latest walked sysObjectID and
  // sysDescr: lib/oidModels.ts names the vendor and model from them.
  // Empty when SNMP has not walked the device; absent from an api
  // older than the fields.
  sys_object_id?: string
  sys_descr?: string
  flows: number
  bytes: number
  packets: number
  first_seen: string
  // last_seen is the newest flow record inside the time window; the
  // unix epoch (1970-01-01) when there is none. It says nothing about
  // whether the device is reporting: see last_heard.
  last_seen: string
  // last_heard is when anything was last received from the device
  // (flow records, counter samples, NetFlow v9 / IPFIX datagrams),
  // whatever the time window. Absent when it was never heard from.
  // lib/deviceState.ts turns it into reporting / down / SNMP only.
  last_heard?: string
  // iface_count is the number of distinct interfaces known for the
  // device: with a counter sample in the time window, or walked by SNMP
  // in the last 7 days. One known from both counts once.
  iface_count: number
  // last_walked is the most recent SNMP poll timestamp from
  // device_inventory; epoch when SNMP has not walked yet.
  last_walked: string
  // snmp_interval_sec is the walk interval of the SNMP credential bound
  // to the device; 0 or absent when none is bound. lib/snmpFresh.ts
  // turns it into how old last_walked may be.
  snmp_interval_sec?: number
}

// One device matched by /api/search (store.SearchDevice): the fields of
// a Device that say which device it is.
export type SearchDevice = {
  exporter: string
  sys_name: string // empty when SNMP has not walked it
  // Absent when the device was never heard from (SNMP only).
  last_heard?: string
}

// One interface matched by /api/search (store.SearchInterface). The
// names come from SNMP, so every match has been walked.
export type SearchInterface = {
  exporter: string
  sys_name: string
  ifindex: number
  if_descr: string
  if_alias: string
}

// The /api/search answer. limit is per group; truncated says which
// groups had more matches than that.
export type SearchResults = {
  query: string
  limit: number
  devices: SearchDevice[]
  interfaces: SearchInterface[]
  truncated: { devices: boolean; interfaces: boolean }
}

// isEpoch returns true when the supplied ISO timestamp represents the
// unix epoch (or earlier). Used to distinguish "no data" from "stale
// data" — the QueryDevices SQL substitutes epoch via ifNull() when a
// LEFT JOIN misses, so the frontend can render those rows as
// "discovered" / "never walked" instead of pretending they are merely
// offline.
export function isEpoch(iso: string): boolean {
  if (!iso) return true
  const t = new Date(iso).getTime()
  return !Number.isFinite(t) || t <= 0
}

export type SNMPInterface = {
  ifindex: number
  if_descr: string
  if_alias: string
  if_type: number
  if_speed_bps: number
  if_mtu: number
  admin_status: string
  oper_status: string
  in_errors: number
  out_errors: number
  in_discards: number
  out_discards: number
  // lag_ifindex is the ifindex of the port-channel (LAG) this interface
  // is a member of, as the SNMP walk read it; 0 when it is a member of
  // none or the device did not say. lag_name is that port-channel's
  // if_descr ('' when unknown). A device usually reports a member's
  // flows under the port-channel.
  lag_ifindex: number
  lag_name: string
  // lag_members: for a port-channel, its members' ifindexes in
  // ascending order. Absent for any other interface.
  lag_members?: number[]
}

export type DeviceInventory = {
  polled_at: string
  exporter: string
  sys_descr: string
  sys_object_id: string
  sys_uptime_ms: number
  sys_name: string
  sys_location: string
  sys_contact: string
  iface_count: number
  poll_duration_ms: number
  poll_status: string
  // snmp_version is the wire version used to walk this device on the
  // last poll ('v2c' | 'v3'). Empty string for rows written before
  // migration 000016 — UI falls back to a neutral label.
  snmp_version: string
  interfaces: SNMPInterface[]
}

export type DeviceResourceKind =
  | 'cpu'
  | 'memory'
  | 'storage'
  | 'temperature'
  | 'fan'
  | 'power'
  | 'voltage'
  | 'current'

export type DeviceResourcePoint = {
  ts: string
  value_percent: number
  value_numeric: number
}

export type DeviceResource = {
  kind: DeviceResourceKind
  component: string
  source: string
  latest_ts: string
  latest_percent: number
  latest_bytes: number
  max_bytes: number
  latest_numeric: number
  unit: string
  points: DeviceResourcePoint[]
}

export type DeviceResourcesResponse = {
  exporter: string
  count: number
  rows: DeviceResource[]
  window: string
}

// DeviceLog is one syslog message a device sent, as
// GET /api/devices/{exporter}/logs lists it. received_at is the ingest
// clock and is what the list is ordered by; device_time is the device's
// own stamp, null when it sent none or it could not be read. severity
// is the syslog number, 0 (emergency) to 7 (debug). hostname, app,
// procid, msgid and message are text the device supplied: show them as
// text, never as markup. truncated marks a message cut at ingest's
// length cap. id is opaque and unique within the device.
export type DeviceLog = {
  id: string
  received_at: string
  device_time: string | null
  facility: number
  severity: number
  hostname: string
  app: string
  procid: string
  msgid: string
  message: string
  truncated: boolean
  format: string
}

// DeviceLogsResponse is one page, newest first. window is the range
// the api used, which is the most recent 168h of a longer one.
// next_before is the cursor of the next older page ("" when has_more
// is false).
export type DeviceLogsResponse = {
  exporter: string
  window: string
  server_time: string
  count: number
  has_more: boolean
  next_before: string
  logs: DeviceLog[]
}

// Neighbor mirrors a row of GET /api/devices/{exporter}/neighbors: one
// LLDP/CDP neighbour as the device reported it. GET /api/topology has
// its own shape (TopologyEdge), one row per physical link.
export type Neighbor = {
  last_seen: string
  first_seen: string
  local_exporter: string
  local_ifindex: number
  local_port_name: string
  discovery_proto: 'lldp' | 'cdp'
  remote_chassis_id: string
  remote_sys_name: string
  remote_sys_desc: string
  remote_port_id: string
  remote_capabilities: string
  remote_management_addr: string
}

// SeenByNeighbor is one port of another device on which this device
// was reported as the neighbour: the far end's account of a link.
// port is this device's own port as the reporter was told it (ifindex
// 0 when it matched none of this device's interfaces). reported_here
// says the device's own walk lists the reporter too.
export type SeenByNeighbor = {
  reporter: string
  reporter_name: string
  reporter_port: string
  reporter_ifindex: number
  port: string
  ifindex: number
  discovery_proto: string
  last_seen: string
  reported_here: boolean
}

export type NeighborsResponse = {
  exporter: string
  count: number
  neighbors: Neighbor[]
  seen_by: SeenByNeighbor[]
}

// TopologyNode is one node of GET /api/topology: a monitored device
// (id is its address) or a neighbour that LLDP/CDP reported and that
// is not a monitored device (discovered: true, id "chassis:<id>"). A
// hidden sender (forgotten, ignored, pending) is never a monitored
// node.
export type TopologyNode = {
  id: string
  label: string
  // The device's address; for a discovered node the management address
  // its neighbour reported, or ''.
  address: string
  sys_descr: string
  sys_location: string
  // What its neighbours report it as ("bridge", "router"); may be empty.
  capabilities: string[]
  discovered: boolean
  // Heard from in the last 5 minutes; always false for a discovered node.
  reachable: boolean
  // RFC 3339, '' when never heard from.
  last_seen: string
}

// TopologyEdge is one physical link (a port pair) of GET /api/topology,
// from the newest SNMP walk of each device. source sorts before target.
export type TopologyEdge = {
  // "<source>|<source_ifindex>|<target>|<target_ifindex>"
  id: string
  source: string
  target: string
  // Port names for display; '' when not known.
  source_port: string
  target_port: string
  // 0: not known, or the end is not a walked device.
  source_ifindex: number
  target_ifindex: number
  // Both devices reported the link.
  both_ends: boolean
  discovery_proto: 'lldp' | 'cdp'
  last_seen: string
}

export type TopologyResponse = {
  nodes: TopologyNode[]
  edges: TopologyEdge[]
  // The server's clock when the graph was built: age last_seen against
  // it, not against the browser's clock.
  generated_at: string
}

// One (input, output) interface pair a device reported a traced flow
// on, with that device's own figures for it. 0 / '' is an interface
// the device did not name.
export type TraceHopInterface = {
  in_ifindex: number
  out_ifindex: number
  in_name: string
  out_name: string
  bytes: number
  packets: number
  flows: number
  first_seen: string
  last_seen: string
  // 0: no sampling rate was applied to the rows.
  sampling_rate_min: number
  sampling_rate_max: number
}

// TraceHop is one device on (or beside) a traced flow's path.
//   reported       the device has flow records for the flow
//   no_flows_seen  a monitored device the links pass through that has
//                  none (sampling can miss a small flow)
//   not_monitored  a neighbour that is not a monitored device
export type TraceHop = {
  // The topology node id.
  id: string
  // '' for not_monitored.
  exporter: string
  label: string
  kind: 'reported' | 'no_flows_seen' | 'not_monitored'
  // Which connected piece of the path, from 0; -1 when the device could
  // not be placed by any link.
  segment: number
  // Position inside the piece, from 0; devices an ECMP split shares
  // have the same rank. -1 when not placed.
  rank: number
  // This device's own totals; never added to another device's.
  bytes: number
  packets: number
  flows: number
  // '' for the two gap kinds.
  first_seen: string
  last_seen: string
  sampling_rate_min: number
  sampling_rate_max: number
  interfaces: TraceHopInterface[]
}

// TraceLink is one step of the path between two hops, in the direction
// the traffic travels.
export type TraceLink = {
  from: string
  to: string
  // confirmed: both devices' records agree on the link. inferred: one
  // side's only.
  state: 'confirmed' | 'inferred'
  // The /api/topology edges this step uses.
  edge_ids: string[]
  from_port: string
  to_port: string
  // The step left out of the ranking to break a loop.
  back: boolean
}

export type TraceDirection = {
  direction: 'forward' | 'reverse'
  src_addr: string
  dst_addr: string
  // full: every reporting device is in one ordered path. partial: the
  // path is in pieces or some devices are not placed. none: no order.
  ordering: 'full' | 'partial' | 'none'
  ordering_reason: '' | 'no_neighbour_data' | 'no_interface_match'
  loop: boolean
  hops: TraceHop[]
  links: TraceLink[]
}

// TopologyTraceResponse is GET /api/topology/trace: the devices that
// reported one flow, in path order where LLDP/CDP links allow, for both
// directions ("forward" first).
export type TopologyTraceResponse = {
  // The range that was read, which is shorter than the one asked for
  // when clamped is true.
  from: string
  to: string
  clamped: boolean
  max_window_seconds: number
  // More result groups than the server returns: the smallest were left
  // out.
  truncated: boolean
  generated_at: string
  directions: TraceDirection[]
}

// Alert is one alert's current state. state is never 'heartbeat': the
// list reports the newest transition, and an alert still firing reads
// as 'opened'. id hashes (instance_id, scope, group_key).
export type Alert = {
  id: string
  instance_id: string
  rule_id: string
  severity: 'critical' | 'warning' | 'info'
  state: 'opened' | 'closed' | 'acknowledged'
  scope: string
  scope_display: string // SNMP-enriched human form; falls back to scope when empty
  group_key: string
  title: string
  body: string
  runbook: string
  actor: string
  // opened_at is the newest open. first_opened_at is the first open
  // since the alert was last closed, by the engine or an operator:
  // earlier than opened_at only when it opened more than once with no
  // close in between.
  // Absent from an api older than the field.
  opened_at: string
  first_opened_at?: string
  last_active_at: string
  labels: Record<string, string>
  // exporter is the device the alert is about, written as Device.exporter
  // is; empty when it is not about one device. Absent from an api older
  // than the field: such an alert is matched to no device.
  exporter?: string
}

// Anomaly is an alert whose rule has the class "anomaly", as
// /api/anomalies lists it. Such alerts are left out of /api/alerts and
// its summary. active is true while it is opened or acknowledged;
// ended_at is when a closed one was closed, null while it is active.
export type Anomaly = Alert & {
  active: boolean
  ended_at: string | null
}

// AnomaliesResponse is one page of /api/anomalies: the anomalies of a
// window, newest opened first. total counts the whole window; from and
// to are the window that was read (absent from an api older than the
// fields); server_time is the clock opened_at and ended_at were
// stamped against. Asked with hours, an anomaly is given as it is now.
// Asked with from and to, it is given as it was in that window (its
// times, state, title and labels then), under the same id: the same
// condition can come back, and a past window is about the earlier time.
export type AnomaliesResponse = {
  anomalies: Anomaly[]
  total: number
  hours: number
  from?: string
  to?: string
  server_time: string
}

// AnomaliesQuery is what /api/anomalies is asked for. With neither a
// window nor hours the api reads its default, the trailing 24 hours.
export type AnomaliesQuery = {
  hours?: number
  from?: Date
  to?: Date
  exporter?: string
  addr?: string
  limit?: number
  offset?: number
}

// AlertsQuery narrows /api/alerts beyond its state. from and to come
// together and name a window (at most 2160 hours): an alert is listed
// when the time it was active overlaps it, and 'closed' is then every
// closed alert in the window instead of the last 24 hours. 'all' (every
// state) needs a window. exporter keeps the alerts about one device.
// limit is 1..1000; left out it is no limit, or 500 with a window.
export type AlertsQuery = {
  from?: Date
  to?: Date
  exporter?: string
  limit?: number
}

export type AlertListState = 'open' | 'acknowledged' | 'closed' | 'all'

export type AlertsResponse = {
  count: number
  alerts: Alert[]
  state: string
  // The limit left alerts out.
  truncated?: boolean
  from?: string
  to?: string
}

export type AlertSummary = {
  open_critical: number
  open_warning: number
  open_info: number
  acknowledged: number
  closed_last_24h: number
}

// AlertEvent is one row from the append-only alert_events ledger,
// as returned by /api/alerts/{id}.timeline. The detail modal
// renders these chronologically. Heartbeats are samples; opened /
// escalated / acknowledged / closed are state transitions worth
// highlighting. escalated is written once per episode, when an open
// alert first rises above the severity it opened at, and is notified;
// any other severity change is a heartbeat with the new severity.
export type AlertEvent = {
  ts: string
  state: 'opened' | 'heartbeat' | 'escalated' | 'closed' | 'acknowledged'
  severity: 'critical' | 'warning' | 'info'
  title: string
  body: string
  actor: string
  labels: Record<string, string>
}

// AlertDetail is the full payload behind /api/alerts/{id}: the
// summary the row already shows, the event timeline, and a short
// list of linked flows derived from the alert's labels. flows_source
// explains how those flows were filtered:
//   "labels"   — src/dst labels narrowed the query meaningfully
//   "exporter" — only the exporter IP was usable
//   "none"     — no labels carried scope; flows array is empty
//   "error: …" — backend hit an error fetching flows; timeline still valid
export type AlertDetail = {
  alert: Alert
  timeline: AlertEvent[]
  flows: RecentFlow[]
  flows_source: string
}

export type StreamRow = {
  source: string
  flows: number
  bytes: number
  packets: number
  exporters: number
}

export type DNSLookupResult = {
  ip: string
  hostname: string
  err?: string
  skipped: boolean
  at: string
}

export type DNSLookupResponse = {
  count: number
  results: Record<string, DNSLookupResult>
}

export type IngestHealth = {
  started_at: string
  uptime_seconds: number
  udp_received_total: Record<string, number>
  parse_records_total: { protocol: string; label: string; value: number }[]
  parse_errors_total: { protocol: string; label: string; value: number }[]
  emit_errors_total: Record<string, number>
  // Datagrams the exporter allowlist refused, all sources together.
  // Absent from an ingest older than the field.
  dropped_unauthorized_total?: number
  // Datagrams dropped because an operator ignored the sender
  // (Devices → Discovered). Absent from an ingest older than the field.
  dropped_ignored_total?: number
  template_cache: { hits: number; misses: number; size: number }
  ring_size: number
  // Fields below are newer than the endpoint itself: an older ingest
  // omits them, so every reader must tolerate undefined.
  //
  // 1 = bound and receiving, 0 = down; keyed by listener (netflow, ipfix, sflow).
  listener_up?: Record<string, number>
  // Kernel UDP socket drops per listener. Empty or missing = not
  // available on this platform (non-Linux), which is NOT zero drops.
  udp_socket_drops_total?: Record<string, number>
  udp_rx_queue_bytes?: Record<string, number>
  udp_rcvbuf_bytes?: Record<string, number>
  // ClickHouse batch writer, keyed / labelled by table (flows,
  // iface_counter_samples).
  batch_rows_total?: Record<string, number>
  // label: 'buffer_full' | 'flush_error'
  batch_rows_dropped_total?: { protocol: string; label: string; value: number }[]
  // label: 'ok' | 'error'
  batch_flushes_total?: { protocol: string; label: string; value: number }[]
  batch_buffered_rows?: Record<string, number>
  // The device syslog listener's own counters; an older ingest omits
  // it. They are apart from the flow counters above on purpose:
  // udp_received_total and parse_errors_total never count a syslog
  // datagram. received = parsed + malformed + dropped. malformed_total
  // is keyed by reason (empty, no_pri, bad_pri, other), dropped_total
  // by reason (ignored, unauthorized, rate_limited, sender_table_full).
  // Datagrams dropped as ignored or unauthorized are also in
  // dropped_ignored_total / dropped_unauthorized_total above. Whether
  // the listener is on is listener_up having a "syslog" key.
  syslog?: {
    received_total: number
    parsed_total: number
    malformed_total: Record<string, number>
    dropped_total: Record<string, number>
    truncated_total: number
  }
}

export type ExporterHealthRow = {
  exporter: string
  sys_name: string
  source: string
  datagrams: number
  seq_gaps: number
  loss_pct: number
  last_seen: string
}

export type StorageHealth = {
  insert_lag_seconds: number
  rows_per_sec_recent: number
  rows_last_60s: number
  newest_observed: string
  // oldest_observed comes from part metadata and can be up to a day
  // earlier than the oldest flow row still kept; the epoch when the
  // table is empty or the metadata could not be read.
  oldest_observed: string
  // The server's clock when the figures were read.
  server_time?: string
  // The flows table's configured TTL; absent when it could not be read.
  flows_ttl_days?: number
  flows_rows_estimate: number
  iface_counter_samples_rows_estimate: number
  device_inventory_rows_estimate: number
}

// FlowsListSort is what /api/flows/list (and the CSV export) orders the
// Investigate rows by: one per column of its table, with src and dst
// for the two ends of the src → dst column. exporter is the SNMP name,
// then the address; src and dst the address, then the port; service
// the protocol, then the destination port. Rows that tie come newest
// first.
export type FlowsListSort =
  | 'observed'
  | 'bytes'
  | 'packets'
  | 'exporter'
  | 'src'
  | 'dst'
  | 'proto'
  | 'service'
export type FlowsListDir = 'asc' | 'desc'

export type FlowTimeseriesPoint = {
  ts: string
  bytes: number
  packets: number
  flows: number
}

export type FlowsTimeseriesResponse = {
  count: number
  points: FlowTimeseriesPoint[]
  bucket_seconds: number
  window: string
}

export type FlagsBucket = {
  ts: string
  syn: number
  syn_ack: number
  fin: number
  rst: number
  ack_only: number
  psh: number
  urg: number
  total: number
}

export type FlowsFlagsTimeseriesResponse = {
  count: number
  buckets: FlagsBucket[]
  bucket_seconds: number
  window: string
}

export type FlowsListResponse = {
  count: number
  flows: RecentFlow[]
  limit: number
  offset: number
  sort: FlowsListSort
  dir: FlowsListDir
  window: string
}

// SNMPCredential is one per-exporter binding. profile_id "" (or unset)
// means a custom inline credential — the row owns the secrets.
// profile_id set means the binding references a Profile from the
// library; the row's port/interval may still override the profile's.
export type SNMPCredential = {
  exporter: string
  profile_id?: string
  version: 'v2c' | 'v3'
  port: number
  interval_sec: number
  community?: string
  v3_username?: string
  v3_auth_proto?: string
  v3_auth_pass?: string
  v3_priv_proto?: string
  v3_priv_pass?: string
  v3_context?: string
  has_community: boolean
  has_auth_pass: boolean
  has_priv_pass: boolean
  updated_at?: string
  updated_by?: string
}

// SNMPProfile is one entry in the named credential library. Profiles
// flagged use_for_discovery participate in auto-binding for
// flow-discovered exporters, in discovery_priority order.
export type SNMPProfile = {
  id: string
  name: string
  version: 'v2c' | 'v3'
  port: number
  interval_sec: number
  community?: string
  v3_username?: string
  v3_auth_proto?: string
  v3_auth_pass?: string
  v3_priv_proto?: string
  v3_priv_pass?: string
  v3_context?: string
  use_for_discovery: boolean
  discovery_priority: number
  has_community: boolean
  has_auth_pass: boolean
  has_priv_pass: boolean
  updated_at?: string
  updated_by?: string
}

// SNMPScanResult is one row of a bulk-discovery scan. Matched=true
// means the probe got back a sysDescr (profile authenticated). Silent
// means the IP didn't respond at all. Error set without Matched is
// "alive but the profile didn't auth."
export type SNMPScanResult = {
  ip: string
  matched: boolean
  silent?: boolean
  sys_name?: string
  sys_descr?: string
  error?: string
}

export type SNMPScan = {
  id: string
  profile_id: string
  range: string
  state: 'running' | 'done' | 'cancelled'
  total: number
  probed: number
  matched: number
  rejected: number
  silent: number
  started_at: string
  finished_at?: string
  results: SNMPScanResult[]
}

export type SNMPTestResult = {
  ok: boolean
  error?: string
  // 'partial' when the device answered but its interface table could
  // not be walked to the end; problem says why and interfaces is 0.
  status?: string
  problem?: string
  sys_descr?: string
  sys_name?: string
  interfaces?: number
  poll_duration_ms?: number
}

export type TopTalker = {
  src_addr: string
  dst_addr: string
  bytes: number
  packets: number
  flows: number
}

export type TopService = {
  dst_port: number
  proto: number
  bytes: number
  packets: number
  flows: number
}

export type TopNSort = 'bytes' | 'packets' | 'flows'

export type TopProtocol = {
  proto: number
  bytes: number
  packets: number
  flows: number
}

export type TopASN = {
  src_as: number
  dst_as: number
  bytes: number
  packets: number
  flows: number
}

export type TopConversation = {
  src_addr: string
  dst_addr: string
  src_port: number
  dst_port: number
  proto: number
  bytes: number
  packets: number
  flows: number
  last_seen: string
}

export type TopInterface = {
  exporter: string
  sys_name: string
  ifindex: number
  if_descr: string
  if_alias: string
  in_bytes: number
  out_bytes: number
  in_packets: number
  out_packets: number
  in_flows: number
  out_flows: number
  bytes: number
  packets: number
  flows: number
}

export type TopResponse<T> = {
  count: number
  rows: T[]
  source: string
  sort?: TopNSort
  window: string
}

/* ----------------------------- Settings & Services ----------------------------- */

export type ServiceSource = 'nmap' | 'iana' | 'both' | 'custom'

export type ServiceEntry = {
  name: string
  description?: string
  proto: string
  port: number
  port_lo?: number
  port_hi?: number
  group?: string
  source: ServiceSource
  frequency?: number
}

export type ServiceLookup = {
  found: boolean
  primary: ServiceEntry
  alternatives?: ServiceEntry[]
  multi: boolean
}

export type LibraryRow = {
  name: string
  proto: string
  port: number
  description?: string
  source: ServiceSource
  multi: boolean
  frequency?: number
}

export type LibraryResponse = {
  total: number
  limit: number
  offset: number
  rows: LibraryRow[]
  counts: { built_in: number }
}

export type CustomService = {
  id: string
  proto: string
  port_lo: number
  port_hi: number
  name: string
  description?: string
  group?: string
  owner?: string
  updated_at?: string
  updated_by?: string
}

export type APIToken = {
  id: string
  name: string
  prefix: string
  plaintext?: string
  scope: 'read' | 'write' | 'admin'
  created_at: string
  created_by?: string
  last_used_at?: string
  expires_at?: string
  revoked_at?: string
}

export type ExporterAllowlistEntry = {
  exporter: string
  label?: string
  enabled: boolean
  notes?: string
  updated_at?: string
  updated_by?: string
}

// NewDevicesMode is the "new devices" site setting: 'auto' lists every
// sender as a device as soon as it is heard from, 'approval' holds new
// senders in the Discovered inbox until someone adds them.
export type NewDevicesMode = 'auto' | 'approval'

export type DiscoveredState = 'pending' | 'ignored'

// DiscoveredSender is a sender that is not a device: waiting for a
// decision (pending) or ignored.
export type DiscoveredSender = {
  exporter: string
  state: DiscoveredState
  // What it sends: 'health' is NetFlow v9 / IPFIX datagrams, templates
  // included.
  sources: ('flows' | 'counters' | 'health')[]
  // null: not heard from in the last 30 days (an ignored sender).
  last_heard: string | null
  flows_5m: number
  // Who ignored it and when; absent for a pending sender.
  decided_by?: string
  decided_at?: string
}

export type DiscoveredPage = {
  mode: NewDevicesMode
  state: DiscoveredState
  rows: DiscoveredSender[]
  // total is how many senders are in `state`; rows is one page of them.
  total: number
  pending_total: number
  ignored_total: number
  limit: number
  offset: number
  server_time: string
}

export type DiscoveredDecision = {
  decision: 'added' | 'ignored' | 'cleared'
  ok: number
  failed: number
  results: { exporter: string; ok: boolean; error?: string }[]
}

export type AppSettingValue = {
  name: string
  value: unknown
  updated_at?: string
  updated_by?: string
}

// The retention settings. Saving one sets the TTL of the tables it
// drives in the same request (GET /api/settings/retention shows them).
export type RetentionSettingKey = 'flow_retention_days' | 'counter_retention_days' | 'log_retention_days'

// RetentionTableState is one retention-driven table as ClickHouse has
// it now (store.RetentionTableState).
export type RetentionTableState = {
  table: string
  // The TTL in force; 0 when ttl_known is false.
  ttl_days: number
  ttl_known: boolean
  // A MATERIALIZE TTL rewrite has not finished.
  applying: boolean
  applying_fail_reason?: string
  bytes_on_disk: number
  rows: number
  // Earliest time in the table's parts; absent when it is empty.
  oldest?: string
}

export type RetentionSettingState = {
  setting: RetentionSettingKey
  // The stored value, or default_days when none is stored.
  days: number
  stored: boolean
  default_days: number
  tables: RetentionTableState[]
}

export type RetentionState = {
  settings: RetentionSettingState[]
  min_days: number
  max_days: number
  // ClickHouse's clock: age `oldest` against it.
  server_time: string
}

export type AlertRuleParamSpec = {
  name: string
  kind: 'int' | 'float' | 'string' | 'bool'
  default: number | string | boolean
  min?: number
  max?: number
}

export type AlertRuleAvailable = {
  rule_id: string
  label: string
  description: string
  params: AlertRuleParamSpec[]
  default_severity: 'critical' | 'warning' | 'info'
}

export type AlertRuleSetting = {
  rule_id: string
  enabled: boolean
  severity?: string
  params?: Record<string, unknown>
  runbook?: string
  channels?: string[]
  updated_at?: string
  updated_by?: string
}

// Per-device alerting (phase 1) — see docs/snmp-per-device-alerting.html.
//
// AlertTemplate is one built-in detector the engine knows how to
// evaluate. The wizard composes (template + scope + params) into an
// AlertRuleInstance the operator can save.
export type AlertScopeKind = 'exporter' | 'interface' | 'bgp_peer'

export type AlertTemplate = {
  template_id: string
  label: string
  description: string
  runbook: string
  params: AlertRuleParamSpec[]
  default_params: Record<string, unknown>
  default_severity: 'critical' | 'warning' | 'info'
  // What an instance fires when it does not choose a class. Absent
  // from an api older than classes, where everything is an alert.
  default_class?: 'alert' | 'anomaly'
  scope_kinds: AlertScopeKind[]
}

export type AlertScopeSelector = {
  exporters?: string[]
  exporter_cidrs?: string[]
  exporter_labels?: Record<string, string>
  ifindex?: number[]
  ifname_glob?: string
  bgp_peers?: string[]
  asn_remote?: number[]
  vrfs?: string[]
}

// BGP / VRF — surfaced on the Device detail page and used by the
// BGPNeighborDown alert template's scope selector.
export type BGPPeerRow = {
  vrf: string
  peer_addr: string
  peer_asn: number
  local_asn: number
  state: 'idle' | 'connect' | 'active' | 'opensent' | 'openconfirm' | 'established' | 'unknown'
  admin_status: string
  established_at: string
  last_change_at: string
  afi: string
  safi: string
  peer_description: string
  source: 'bgp4' | 'cbgp' | 'jnxbgp' | string
  polled_at: string
}

export type BGPPeersByVRF = {
  vrf: string
  peer_count: number
  up_count: number
  down_count: number
  peers: BGPPeerRow[]
}

export type DeviceBGPResponse = {
  exporter: string
  vrf_count: number
  peer_count: number
  vrfs: BGPPeersByVRF[]
}

export type AlertRuleInstance = {
  instance_id: string
  template_id: string
  name: string
  enabled: boolean
  severity?: string
  // class is the choice made for this instance: 'alert', 'anomaly', or
  // '' to follow the template (class_default). class_effective is the
  // one in force. The api works the last two out; it ignores them in a
  // request body, and an update that leaves class out keeps the stored
  // choice.
  class?: '' | 'alert' | 'anomaly'
  class_default?: 'alert' | 'anomaly'
  class_effective?: 'alert' | 'anomaly'
  scope: AlertScopeSelector
  params?: Record<string, unknown>
  runbook?: string
  channels?: string[]
  is_seed: boolean
  created_at?: string
  updated_at?: string
  updated_by?: string
}

export type AlertScopePreview = {
  template_id: string
  matched_all: boolean
  matched_exporters: string[]
  matched_ifindex: number[]
  note?: string
}

export type Webhook = {
  id: string
  name: string
  kind: 'slack' | 'teams' | 'pagerduty' | 'http'
  url: string
  secret?: string
  has_secret: boolean
  header_template?: Record<string, string>
  enabled: boolean
  severity_filter?: string[]
  updated_at?: string
  updated_by?: string
}

// WebhookTestResult is the response from POST /api/settings/integrations/
// webhooks/{id}/test. OK = endpoint accepted the synthetic alert
// (HTTP 2xx). Skipped = severity_filter excluded the test (rare). On
// failure http_status + error carry the diagnostic so the UI can
// render "401 Unauthorized — check the token".
export type WebhookTestResult = {
  ok: boolean
  skipped?: boolean
  reason?: string
  http_status?: number
  duration_ms?: number
  error?: string
}

export type OIDCConfig = {
  enabled: boolean
  issuer?: string
  client_id?: string
  client_secret?: string
  has_secret: boolean
  redirect_uri?: string
  scopes?: string
  updated_at?: string
  updated_by?: string
  // Who may sign in, and with which scope. The api stores the lists
  // trimmed, lower-cased and de-duplicated and answers with that form.
  // allowed_domains: email domains, exact match; empty = nobody.
  allowed_domains: string[]
  // Scope of a signed-in user who is not in admin_emails.
  default_scope: 'read' | 'write' | 'admin'
  // Exact addresses that get admin; each in an allowed domain.
  admin_emails: string[]
  // The ID token must carry email_verified: true. Off only for
  // providers that never send the claim (Entra ID).
  require_email_verified: boolean
  // Read-only: enabled with no allowed domain, so every login is
  // refused until one is added.
  sign_in_blocked: boolean
  login_flow_status: string
}

// The reasons the api refuses an OIDC login for; it redirects the
// browser to /?auth_error=<reason>.
export type OIDCAuthError =
  | 'no_allowed_domains'
  | 'no_email'
  | 'email_unverified'
  | 'domain_not_allowed'
  | 'hd_not_allowed'

export type AdvancedField = {
  name: string
  service: string
  env_var?: string
  description: string
  reload: 'live' | 'restart'
  default_text?: string
}

export type AuditEntry = {
  ts: string
  actor: string
  action: string
  resource: string
  target: string
  before_json?: string
  after_json?: string
  request_id?: string
  source_ip?: string
}

// AuthMe is the payload from GET /auth/me — the signed-in user's
// identity as carried in the OIDC session cookie. Used by the brand
// bar to show "alice@example.com" and by the Settings page to render
// the active session card.
export type AuthMe = {
  subject: string
  email: string
  scope: 'read' | 'write' | 'admin'
  id: string
  expires_at: string
}

// sessionExpired holds for the api's "your OIDC session cookie has
// expired" answer: a 401 with WWW-Authenticate: oidc (internal/authz).
function sessionExpired(r: Response): boolean {
  return r.status === 401 && (r.headers?.get('WWW-Authenticate') ?? '').toLowerCase().includes('oidc')
}

// apiFetch is fetch for every endpoint behind the api's auth gate. It
// tells authSession how the credential fared: a 401 brings up the
// sign-in page (there is no automatic redirect to the identity
// provider), a success records that the credential works. The answer
// is handed back untouched, so each caller still reads its own errors.
//
// Not for /auth/me (401 there means "no SSO session", which is normal
// for an operator signed in with a token), /auth/logout, or the
// sign-in checks below, which decide for themselves.
async function apiFetch(url: string, init?: RequestInit): Promise<Response> {
  const epoch = credentialEpoch()
  const r = await fetch(url, init)
  if (r.status === 401) reportUnauthorized(epoch, sessionExpired(r))
  else if (r.ok) reportAuthorized(epoch)
  return r
}

// The live stream: WS /api/stream (internal/stream in the api). Each
// stream is the push form of one polled endpoint and carries the same
// body, so what arrives is put straight into that endpoint's query
// cache (stream.ts).
export type StreamName =
  | 'summary' // /api/summary
  | 'flows' // /api/flows/recent
  | 'streams' // /api/health/streams
  | 'devices' // /api/devices
  | 'alert_summary' // /api/alerts/summary
  | 'alerts' // /api/alerts
  | 'storage' // /api/health/storage
  | 'ingest' // /api/health/ingest
  | 'exporters' // /api/health/exporters

export type StreamFrame =
  // Sent on an interval so a dead connection can be told from a quiet one.
  | { type: 'hb' }
  // The api refused a subscription.
  | { type: 'rejected'; id: string; error: string }
  // One tick of a subscription: the status and body the stream's REST
  // endpoint answered.
  | { type: StreamName; id: string; ts: string; status: number; data: unknown }

export type StreamSocket = {
  // query is the endpoint's query string, without the "?".
  subscribe(id: string, stream: StreamName, query: string): void
  unsubscribe(id: string): void
  // close ends the connection; no handler is called after it.
  close(): void
}

export type StreamHandlers = {
  // The api accepted the credential. heartbeatMs: how often it will
  // send an hb frame.
  onReady(heartbeatMs: number): void
  onFrame(frame: StreamFrame): void
  // The connection ended, or never opened. code is the close code
  // (1006 when the browser has none to give).
  onClose(code: number): void
}

// Close codes of the stream that mean the credential was refused: the
// 401 and 403 of a REST read.
const STREAM_CLOSE_UNAUTHORIZED = 4401
const STREAM_REASON_SESSION_EXPIRED = 'session expired'

// openStream opens the live stream and authenticates it. It is the
// stream's apiFetch: the credential goes the same places and its fate
// is reported to authSession the same way.
//
// A browser cannot put X-Auth-Token on a WebSocket handshake, and the
// token never goes in an address. So the socket is opened with no
// token (the session cookie rides on the handshake by itself) and the
// first frame carries it; the api sends nothing until it has checked.
// "ready" is the success of a gated request; a close with 4401 is its
// 401 and brings up the sign-in page.
export function openStream(h: StreamHandlers): StreamSocket {
  const epoch = credentialEpoch()
  const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:'
  const ws = new WebSocket(`${scheme}//${location.host}/api/stream`)
  let done = false
  ws.onopen = () => {
    ws.send(JSON.stringify({ type: 'auth', token: settingsAuthToken() }))
  }
  ws.onmessage = (ev: MessageEvent) => {
    if (done) return
    let frame: { type?: unknown; heartbeat_ms?: unknown }
    try {
      frame = JSON.parse(String(ev.data))
    } catch {
      return
    }
    if (!frame || typeof frame.type !== 'string') return
    if (frame.type === 'ready') {
      reportAuthorized(epoch)
      const hb = Number(frame.heartbeat_ms)
      h.onReady(Number.isFinite(hb) && hb > 0 ? hb : 15_000)
      return
    }
    h.onFrame(frame as StreamFrame)
  }
  // An error is always followed by a close, which is where it is handled.
  ws.onclose = (ev: CloseEvent) => {
    if (done) return
    done = true
    if (ev.code === STREAM_CLOSE_UNAUTHORIZED) {
      reportUnauthorized(epoch, ev.reason === STREAM_REASON_SESSION_EXPIRED)
    }
    h.onClose(ev.code)
  }
  const send = (msg: Record<string, string>) => {
    // 1 is OPEN. Before that there is nothing to say: subscriptions
    // are sent when the api answers "ready".
    if (!done && ws.readyState === 1) ws.send(JSON.stringify(msg))
  }
  return {
    subscribe: (id, stream, query) => send({ type: 'subscribe', id, stream, query }),
    unsubscribe: (id) => send({ type: 'unsubscribe', id }),
    close: () => {
      done = true
      ws.close()
    },
  }
}

// AuthCheck is the answer to "does this credential get in?".
export type AuthCheck =
  | { kind: 'ok' }
  // The api refused the credential. expired: it named an expired SSO
  // session as the reason.
  | { kind: 'unauthorized'; expired: boolean }
  // No verdict: the api could not be reached (no status), or answered
  // something that is neither a yes nor a no.
  | { kind: 'error'; status?: number }

// The read the sign-in checks make. Any valid credential may read it
// (read tier), and the api answers it from memory, so it says whether
// the credential works even while ClickHouse is slow or down.
const AUTH_CHECK_URL = '/api/alerts/templates'

// How long the page waits, before its first paint, to learn whether it
// may show the app; and how long a token typed into the sign-in page
// may take to verify.
const AUTH_PROBE_TIMEOUT_MS = 2500
const AUTH_VERIFY_TIMEOUT_MS = 15_000

// authCheck makes one read with the given token (null: the stored
// one). cookie: whether the session cookie goes with it, as it does on
// every other request; without it the answer is about the token alone.
// It stores nothing and reports nothing to authSession.
async function authCheck(token: string | null, timeoutMs: number, cookie = true): Promise<AuthCheck> {
  const tok = token ?? settingsAuthToken()
  let headers: Headers
  try {
    headers = new Headers(tok ? { 'X-Auth-Token': tok } : undefined)
  } catch {
    // Text no HTTP header can carry is not a token the api issued.
    return { kind: 'unauthorized', expired: false }
  }
  try {
    const r = await fetch(AUTH_CHECK_URL, {
      cache: 'no-store',
      headers,
      credentials: cookie ? 'same-origin' : 'omit',
      signal: AbortSignal.timeout(timeoutMs),
    })
    if (r.ok) return { kind: 'ok' }
    if (r.status === 401) return { kind: 'unauthorized', expired: sessionExpired(r) }
    return { kind: 'error', status: r.status }
  } catch {
    return { kind: 'error' }
  }
}

// HttpError is what getJSON / settingsWrite reject with on a non-2xx
// response. The message is unchanged from the plain-Error days; the
// typed status lets the UI tell "the request failed because the token
// lacks scope" (403) or "no/invalid token" (401) apart from a real
// outage without parsing message strings.
export class HttpError extends Error {
  readonly status: number
  constructor(message: string, status: number) {
    super(message)
    this.name = 'HttpError'
    this.status = status
  }
}

async function getJSON<T>(url: string): Promise<T> {
  // Phase 1 auth: when the operator has saved an X-Auth-Token in
  // localStorage (Settings page), attach it to every read so the
  // backend's RequireRead middleware lets the request through. When
  // no token is saved we still send the request — the backend allows
  // unauth-bypass when no auth is configured server-side, and returns
  // 401 when it is. The caller's existing error path surfaces that.
  //
  // Phase 2: credentials: 'same-origin' carries the OIDC session
  // cookie when one is present. A 401 (no credential, a wrong one, an
  // expired session) is reported by apiFetch and brings up the sign-in
  // page.
  const headers: Record<string, string> = {}
  const tok = settingsAuthToken()
  if (tok) headers['X-Auth-Token'] = tok
  const r = await apiFetch(url, { cache: 'no-store', headers, credentials: 'same-origin' })
  if (!r.ok) {
    throw new HttpError(`${url} → ${r.status} ${r.statusText}`, r.status)
  }
  return (await r.json()) as T
}

// alertAction POSTs an alert ack or close. A failure rejects with an
// HttpError whose message carries the server's reason.
async function alertAction(id: string, action: 'ack' | 'close'): Promise<unknown> {
  const r = await apiFetch(`/api/alerts/${encodeURIComponent(id)}/${action}`, {
    method: 'POST',
    headers: authHeaders(false),
  })
  if (!r.ok) {
    let reason = r.statusText
    try {
      const body = (await r.json()) as { error?: string }
      if (body.error) reason = body.error
    } catch {
      // Not JSON: keep the status text.
    }
    throw new HttpError(`${action} → ${r.status}: ${reason}`, r.status)
  }
  return r.json()
}

// authHeaders builds the headers a read-tier POST (alert ack/close,
// SNMP test/walk) needs: optional Content-Type plus the saved
// X-Auth-Token if present. Centralised so every fetch in this file
// behaves the same way after the Phase 1 read gate landed.
function authHeaders(hasBody: boolean): Record<string, string> {
  const headers: Record<string, string> = {}
  if (hasBody) headers['Content-Type'] = 'application/json'
  const tok = settingsAuthToken()
  if (tok) headers['X-Auth-Token'] = tok
  return headers
}

// TimeRangeArg is the API-facing slice of a TimeRange — either a
// preset window string ("5m") or a number of seconds, or an explicit
// {from, to} pair. Pass either to any api wrapper that supports it.
export type TimeRangeArg =
  | number
  | string
  | { from: Date; to: Date }

// timeQuery is the range as the query string the api's time-ranged
// endpoints take. Exported for the live stream, whose subscriptions
// take the same query string as the endpoint they mirror.
export function timeQuery(t: TimeRangeArg | undefined, defaultSec = 300): string {
  if (t === undefined) return `window=${defaultSec}s`
  if (typeof t === 'number') return `window=${t}s`
  if (typeof t === 'string') return `window=${encodeURIComponent(t)}`
  const from = encodeURIComponent(t.from.toISOString())
  const to = encodeURIComponent(t.to.toISOString())
  return `from=${from}&to=${to}`
}

// timeQuerySeconds emits the legacy `seconds=N` form for endpoints that
// only accept it (interface timeseries on older clients). Falls back to
// the absolute form when {from,to} is given — the backend handles both.
function timeQuerySeconds(t: TimeRangeArg | undefined, defaultSec = 300): string {
  if (t === undefined) return `seconds=${defaultSec}`
  if (typeof t === 'number') return `seconds=${t}`
  if (typeof t === 'string') {
    // Map preset to seconds.
    const sec = presetToSeconds(t)
    return `seconds=${sec}`
  }
  const from = encodeURIComponent(t.from.toISOString())
  const to = encodeURIComponent(t.to.toISOString())
  return `from=${from}&to=${to}`
}

function presetToSeconds(p: string): number {
  switch (p) {
    case '5m': return 300
    case '15m': return 900
    case '1h': return 3600
    case '6h': return 21600
    case '24h': return 86400
    default: {
      const m = /^(\d+)([smhd])$/.exec(p)
      if (!m) return 300
      const n = Number(m[1])
      const u = m[2]
      const mul = u === 's' ? 1 : u === 'm' ? 60 : u === 'h' ? 3600 : 86400
      return n * mul
    }
  }
}

// flowsExportSeq numbers the hidden frames of api.startFlowsExport.
let flowsExportSeq = 0

export const api = {
  summary: (range?: TimeRangeArg) =>
    getJSON<Summary>(`/api/summary?${timeQuery(range)}`),
  // Exporters heard from in the last `seconds` by any means: flows,
  // sFlow counter samples, NetFlow v9 / IPFIX templates.
  exportersHeard: (seconds: number) =>
    getJSON<{ heard: number; window: string }>(`/api/exporters/heard?seconds=${seconds}`),
  // search finds devices by name or address and interfaces by name or
  // description, for the header search box. The server answers with
  // empty groups for fewer than two characters and 400s above 100.
  search: (q: string, limit?: number) =>
    getJSON<SearchResults>(
      `/api/search?q=${encodeURIComponent(q)}${limit ? `&limit=${limit}` : ''}`,
    ),
  healthStreams: (range?: TimeRangeArg) =>
    getJSON<{ count: number; rows: StreamRow[]; window: string }>(
      `/api/health/streams?${timeQuery(range)}`,
    ),
  healthStorage: () => getJSON<StorageHealth>(`/api/health/storage`),
  healthIngest: () => getJSON<IngestHealth>(`/api/health/ingest`),
  dnsLookup: (ips: string[]) => {
    const sp = new URLSearchParams()
    for (const ip of ips) sp.append('ip', ip)
    return getJSON<DNSLookupResponse>(`/api/dns/lookup?${sp.toString()}`)
  },
  healthExporters: (range?: TimeRangeArg) =>
    getJSON<{ count: number; rows: ExporterHealthRow[]; window: string }>(
      `/api/health/exporters?${timeQuery(range)}`,
    ),
  // recentFlows is the live tail: the newest flows matching filters
  // (the same chips as the top-N calls; none = every flow). It takes
  // no time range — the server searches a fixed trailing window and
  // reports it as window_seconds, so a narrow filter can return fewer
  // than limit rows.
  // source: ingest's hot rings (sub-second) or ClickHouse (fallback).
  recentFlows: (limit = 20, filters?: URLSearchParams) =>
    getJSON<{ count: number; flows: RecentFlow[]; window_seconds: number; source?: 'ring' | 'clickhouse' }>(
      withFilters(`/api/flows/recent?limit=${limit}`, filters ?? new URLSearchParams()),
    ),
  flowsList: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    {
      limit = 50,
      offset = 0,
      sort = 'observed',
      dir = 'desc',
    }: {
      limit?: number
      offset?: number
      sort?: FlowsListSort
      dir?: FlowsListDir
    } = {},
  ) =>
    getJSON<FlowsListResponse>(
      withFilters(
        `/api/flows/list?${timeQuery(range)}&limit=${limit}&offset=${offset}&sort=${sort}&dir=${dir}`,
        filters,
      ),
    ),
  // flowsExportCount asks how many rows a CSV export of these filters
  // and this range would hold. A failure rejects with an HttpError
  // carrying the server's reason (a filter it cannot parse, say). For
  // a trailing window the answer is for the moment it was asked.
  flowsExportCount: async (
    filters: URLSearchParams,
    range: TimeRangeArg | undefined,
    signal?: AbortSignal,
  ): Promise<number> => {
    const url = withFilters(`/api/flows/export/count?${timeQuery(range)}`, filters)
    const r = await apiFetch(url, {
      cache: 'no-store',
      headers: authHeaders(false),
      credentials: 'same-origin',
      signal,
    })
    if (!r.ok) {
      throw new HttpError(await errorMessage(r), r.status)
    }
    const body = (await r.json()) as { rows?: unknown }
    if (typeof body.rows !== 'number') throw new Error('the count answer has no row count')
    return body.rows
  },
  // startFlowsExport hands the CSV export (the Investigate rows for the
  // same filters, range and order as flowsList, without paging and
  // without a row limit) to the browser as a download of its own: the
  // file goes from the network to disk and never through this page's
  // memory, whatever its size.
  //
  // It posts a form into a hidden frame made for this one export. A
  // file answer is saved by the browser and leaves the frame as it was;
  // any other answer (the api refusing: busy, a bad filter, not signed
  // in) loads in the frame as text, which is handed to onRefused, and
  // the app itself is never navigated away.
  //
  // The frame belongs to the document, not to the component that asked,
  // and each export has its own. The request lives in its frame until
  // the api answers, which for a large export is after ClickHouse has
  // begun its sort: a frame that went away with a component (a tab
  // switch, a collapsed panel) would cancel the export, and so would a
  // second export posted into the same frame. A frame that got a file
  // stays, empty, for the life of the page: nothing tells the page that
  // a download began, so there is no safe moment to remove it. A frame
  // that got a refusal is removed once read. Its one navigation
  // replaces the frame's initial empty page, so the browser's Back
  // button never steps through export answers.
  //
  // The session cookie travels with the post as with any same-origin
  // request. A saved API token cannot go in a header here, and must
  // not go in the URL (proxy logs and the browser's download list keep
  // URLs), so it is sent as a form field in the body. The form is
  // removed again at once.
  startFlowsExport: (
    filters: URLSearchParams,
    range: TimeRangeArg | undefined,
    { sort, dir }: { sort: FlowsListSort; dir: FlowsListDir },
    onRefused: (message: string) => void,
  ): void => {
    const frame = document.createElement('iframe')
    frame.name = `flows-export-${Date.now()}-${++flowsExportSeq}`
    frame.title = 'flow export download'
    frame.hidden = true
    // The frame loads a document only when the api answered with
    // something other than a file. The frame is same-origin, so its
    // text can be read; a browser error page is not, and reads as null.
    frame.addEventListener('load', () => {
      let text: string | null = null
      try {
        const doc = frame.contentDocument
        if (doc && doc.location.href === 'about:blank') return // the empty frame itself
        text = doc?.body?.innerText ?? null
      } catch {
        text = null
      }
      frame.remove()
      const message = (text ?? '').trim().replace(/\s+/g, ' ').slice(0, 300)
      onRefused(message || 'the server did not answer the download request')
    })
    document.body.appendChild(frame)
    const form = document.createElement('form')
    form.method = 'POST'
    form.action = withFilters(
      `/api/flows/export.csv?${timeQuery(range)}&sort=${sort}&dir=${dir}`,
      filters,
    )
    form.target = frame.name
    form.style.display = 'none'
    const tok = settingsAuthToken()
    if (tok) {
      const field = document.createElement('input')
      field.type = 'hidden'
      field.name = 'auth_token'
      field.value = tok
      form.appendChild(field)
    }
    document.body.appendChild(form)
    form.submit()
    form.remove()
  },
  flowsTimeseries: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    bucketSeconds?: number,
  ) =>
    getJSON<FlowsTimeseriesResponse>(
      withFilters(
        `/api/flows/timeseries?${timeQuery(range)}${
          bucketSeconds ? `&bucket=${bucketSeconds}` : ''
        }`,
        filters,
      ),
    ),
  flowsFlagsTimeseries: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    bucketSeconds?: number,
  ) =>
    getJSON<FlowsFlagsTimeseriesResponse>(
      withFilters(
        `/api/flows/flags-timeseries?${timeQuery(range)}${
          bucketSeconds ? `&bucket=${bucketSeconds}` : ''
        }`,
        filters,
      ),
    ),
  // count is the rows returned (capped across all exporters); total is
  // every interface with counter samples in the range.
  interfaces: (range?: TimeRangeArg, exporter?: string) =>
    getJSON<{ count: number; total: number; interfaces: InterfaceRow[]; source: string; window: string }>(
      exporter
        ? `/api/interfaces?${timeQuery(range)}&exporter=${encodeURIComponent(exporter)}`
        : `/api/interfaces?${timeQuery(range)}`,
    ),
  interfaceTimeseries: (exporter: string, ifindex: number, range?: TimeRangeArg) =>
    getJSON<InterfaceTimeseries>(
      `/api/interfaces/${exporter}/${ifindex}/timeseries?${timeQuerySeconds(range)}`,
    ),
  devices: (range?: TimeRangeArg) =>
    // server_time is the server's clock at the time of the answer: age
    // each device's last_heard against it, not against Date.now().
    getJSON<{ count: number; devices: Device[]; window: string; server_time?: string }>(
      `/api/devices?${timeQuery(range)}`,
    ),
  // forgetDevice removes a device from the Devices list and deletes its
  // SNMP credential. 409 = it is still reporting; the error's message is
  // the server's explanation, ready to show.
  //
  // With ignore, the device is also ignored: ingest drops what it sends
  // and it stays hidden until someone stops ignoring it, so a device
  // that is still reporting is not refused.
  forgetDevice: async (exporter: string, opts?: { ignore?: boolean }) => {
    const r = await apiFetch(`/api/devices/${encodeURIComponent(exporter)}${opts?.ignore ? '?ignore=1' : ''}`, {
      method: 'DELETE',
      headers: authHeaders(false),
    })
    if (!r.ok) {
      const txt = await r.text()
      let msg = txt
      try {
        const parsed: unknown = JSON.parse(txt)
        if (parsed && typeof parsed === 'object' && 'error' in parsed && typeof parsed.error === 'string') {
          msg = parsed.error
        }
      } catch {
        // not JSON: show the body as it is
      }
      throw new HttpError(msg || `forget ${exporter} → ${r.status}`, r.status)
    }
    return r.json() as Promise<{ ok: boolean; exporter: string; forgotten_at: string; ignored?: boolean }>
  },
  // discovered lists one page of the senders that are not devices:
  // pending ones (approval mode only) or ignored ones, with both totals
  // and the current mode.
  discovered: (state: DiscoveredState, limit = 100, offset = 0) =>
    getJSON<DiscoveredPage>(`/api/devices/discovered?state=${state}&limit=${limit}&offset=${offset}`),
  // decideDiscovered adds senders as devices, ignores them, or stops
  // ignoring them ('clear'). The answer has a result per address: one
  // address can fail while the rest go through. A failed request
  // rejects with the server's reason.
  decideDiscovered: async (action: 'add' | 'ignore' | 'clear', exporters: string[]) => {
    const r = await apiFetch(`/api/devices/discovered/${action}`, {
      method: 'POST',
      headers: authHeaders(true),
      body: JSON.stringify({ exporters }),
      credentials: 'same-origin',
    })
    if (!r.ok) {
      throw new HttpError(await errorMessage(r), r.status)
    }
    return (await r.json()) as DiscoveredDecision
  },
  device: (exporter: string, range?: TimeRangeArg) =>
    getJSON<Device>(
      `/api/devices/${encodeURIComponent(exporter)}?${timeQuery(range)}`,
    ),
  // deviceInventory resolves 404 ("SNMP hasn't walked this exporter
  // yet", an expected state) to null — TanStack Query rejects undefined
  // query data — and rejects on every other failure, so a 500 or 403 is
  // never mistaken for "not walked yet". Every query on
  // ['device-inventory', exporter] goes through here, so the views
  // sharing that cache entry (Devices, the Flows interface picker) agree
  // on what a 404 means whichever of them fetched last.
  deviceInventory: (exporter: string): Promise<DeviceInventory | null> =>
    getJSON<DeviceInventory>(
      `/api/devices/${encodeURIComponent(exporter)}/inventory`,
    ).catch((e: unknown) => {
      if (e instanceof HttpError && e.status === 404) return null
      throw e
    }),
  deviceResources: (exporter: string, range?: TimeRangeArg) =>
    getJSON<DeviceResourcesResponse>(
      `/api/devices/${encodeURIComponent(exporter)}/resources?${timeQuery(range, 86400)}`,
    ),
  // One page of a device's syslog messages, newest first. severity N
  // asks for that severity or worse (numbers 0..N); q is a substring
  // of the message or the app, any case; before is the next_before of
  // the page this one continues. A hidden device answers 404.
  deviceLogs: (
    exporter: string,
    range: TimeRangeArg | undefined,
    opts: { severity?: number; q?: string; limit?: number; before?: string } = {},
  ) => {
    const q = new URLSearchParams()
    if (opts.severity !== undefined) q.set('severity', String(opts.severity))
    if (opts.q) q.set('q', opts.q)
    if (opts.limit !== undefined) q.set('limit', String(opts.limit))
    if (opts.before) q.set('before', opts.before)
    const tail = q.toString()
    return getJSON<DeviceLogsResponse>(
      `/api/devices/${encodeURIComponent(exporter)}/logs?${timeQuery(range, 3600)}${tail ? `&${tail}` : ''}`,
    )
  },
  deviceNeighbors: (exporter: string) =>
    getJSON<NeighborsResponse>(
      `/api/devices/${encodeURIComponent(exporter)}/neighbors`,
    ),
  // topology is the whole link graph; the page draws a part of it.
  topology: () => getJSON<TopologyResponse>('/api/topology'),
  // topologyTrace asks which devices reported one flow. q carries
  // src_addr and dst_addr, and optionally proto, src_port and dst_port.
  // It reads raw flow records, so it is asked for once and not polled.
  // A failure rejects with an HttpError carrying the server's reason (a
  // bad address, a query that ran out of time).
  topologyTrace: async (q: URLSearchParams, range?: TimeRangeArg): Promise<TopologyTraceResponse> => {
    const url = withFilters(`/api/topology/trace?${timeQuery(range, 3600)}`, q)
    const r = await apiFetch(url, {
      cache: 'no-store',
      headers: authHeaders(false),
      credentials: 'same-origin',
    })
    if (!r.ok) {
      throw new HttpError(await errorMessage(r), r.status)
    }
    return (await r.json()) as TopologyTraceResponse
  },
  deviceBGP: (exporter: string) =>
    getJSON<DeviceBGPResponse>(
      `/api/devices/${encodeURIComponent(exporter)}/bgp`,
    ),
  // Alerts in one state (open and acknowledged when left out), newest
  // opened first; opts narrows them (AlertsQuery). With no opts the
  // address is the one every list has always polled.
  alerts: (state?: AlertListState, opts: AlertsQuery = {}) => {
    const q = new URLSearchParams()
    if (state) q.set('state', state)
    if (opts.from && opts.to) {
      q.set('from', opts.from.toISOString())
      q.set('to', opts.to.toISOString())
    }
    if (opts.exporter) q.set('exporter', opts.exporter)
    if (opts.limit !== undefined) q.set('limit', String(opts.limit))
    const qs = q.toString()
    return getJSON<AlertsResponse>(qs ? `/api/alerts?${qs}` : `/api/alerts`)
  },
  alertSummary: () => getJSON<AlertSummary>(`/api/alerts/summary`),
  // The anomaly-class alerts of a window, newest opened first; the
  // api's first page of 100 unless limit says more. The window is the
  // trailing hours (1..2160), or from..to when both are given: an
  // anomaly is in it when the time it was active overlaps it. exporter
  // keeps the anomalies about one device, addr those whose source or
  // destination is that address.
  anomalies: (opts: AnomaliesQuery) => {
    const q = new URLSearchParams()
    if (opts.from && opts.to) {
      q.set('from', opts.from.toISOString())
      q.set('to', opts.to.toISOString())
    } else if (opts.hours !== undefined) q.set('hours', String(opts.hours))
    if (opts.exporter) q.set('exporter', opts.exporter)
    if (opts.addr) q.set('addr', opts.addr)
    if (opts.limit !== undefined) q.set('limit', String(opts.limit))
    if (opts.offset) q.set('offset', String(opts.offset))
    return getJSON<AnomaliesResponse>(`/api/anomalies?${q.toString()}`)
  },
  // One alert by id, open or closed, anomalies too. Rejects with an
  // HttpError of status 404 when no alert has the id.
  alertDetail: (id: string) =>
    getJSON<AlertDetail>(`/api/alerts/${encodeURIComponent(id)}`),
  // ackAlert / closeAlert reject with an HttpError carrying the status:
  // 409 means the alert is no longer in a state the action applies to
  // (someone else acknowledged or closed it, or the engine closed it).
  ackAlert: (id: string) => alertAction(id, 'ack'),
  closeAlert: (id: string) => alertAction(id, 'close'),
  listCredentials: () =>
    getJSON<{ count: number; credentials: SNMPCredential[] }>(
      `/api/snmp/credentials`,
    ),
  getCredential: (exporter: string) =>
    getJSON<SNMPCredential>(
      `/api/snmp/credentials/${encodeURIComponent(exporter)}`,
    ),
  putCredential: async (c: SNMPCredential) => {
    const r = await apiFetch(
      `/api/snmp/credentials/${encodeURIComponent(c.exporter)}`,
      {
        method: 'PUT',
        headers: authHeaders(true),
        body: JSON.stringify(c),
      },
    )
    if (!r.ok) {
      const txt = await r.text()
      throw new Error(`PUT ${c.exporter} → ${r.status}: ${txt}`)
    }
    return r.json()
  },
  deleteCredential: async (exporter: string) => {
    const r = await apiFetch(`/api/snmp/credentials/${encodeURIComponent(exporter)}`, {
      method: 'DELETE',
      headers: authHeaders(false),
    })
    if (!r.ok) {
      const txt = await r.text()
      throw new HttpError(`DELETE ${exporter} → ${r.status}: ${txt}`, r.status)
    }
    return r.json()
  },
  testCredential: async (exporter: string): Promise<SNMPTestResult> => {
    const r = await apiFetch(
      `/api/snmp/credentials/${encodeURIComponent(exporter)}/test`,
      { method: 'POST', headers: authHeaders(false) },
    )
    if (!r.ok) {
      const txt = await r.text()
      throw new Error(`test ${exporter} → ${r.status}: ${txt}`)
    }
    return r.json()
  },
  listProfiles: () =>
    getJSON<{ count: number; profiles: SNMPProfile[] }>(`/api/snmp/profiles`),
  getProfile: (id: string) =>
    getJSON<SNMPProfile>(`/api/snmp/profiles/${encodeURIComponent(id)}`),
  createProfile: async (p: Omit<SNMPProfile, 'id'> & { id?: string }) => {
    const r = await apiFetch(`/api/snmp/profiles`, {
      method: 'POST',
      headers: authHeaders(true),
      body: JSON.stringify(p),
    })
    if (!r.ok) throw new Error(`POST profile → ${r.status}: ${await r.text()}`)
    return r.json() as Promise<{ ok: true; id: string }>
  },
  updateProfile: async (p: SNMPProfile) => {
    const r = await apiFetch(`/api/snmp/profiles/${encodeURIComponent(p.id)}`, {
      method: 'PUT',
      headers: authHeaders(true),
      body: JSON.stringify(p),
    })
    if (!r.ok) throw new Error(`PUT profile ${p.id} → ${r.status}: ${await r.text()}`)
    return r.json() as Promise<{ ok: true; id: string }>
  },
  deleteProfile: async (id: string) => {
    const r = await apiFetch(`/api/snmp/profiles/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      headers: authHeaders(false),
    })
    if (!r.ok) {
      throw new HttpError(`DELETE profile ${id} → ${r.status}: ${await r.text()}`, r.status)
    }
    return r.json()
  },
  createScan: async (profile_id: string, range: string) => {
    const r = await apiFetch(`/api/snmp/scan`, {
      method: 'POST',
      headers: authHeaders(true),
      body: JSON.stringify({ profile_id, range }),
    })
    if (!r.ok) throw new Error(`POST scan → ${r.status}: ${await r.text()}`)
    return r.json() as Promise<SNMPScan>
  },
  getScan: (id: string) =>
    getJSON<SNMPScan>(`/api/snmp/scan/${encodeURIComponent(id)}`),
  commitScan: async (id: string, ips: string[]) => {
    const r = await apiFetch(`/api/snmp/scan/${encodeURIComponent(id)}/commit`, {
      method: 'POST',
      headers: authHeaders(true),
      body: JSON.stringify({ ips }),
    })
    if (!r.ok) throw new Error(`commit scan ${id} → ${r.status}: ${await r.text()}`)
    return r.json() as Promise<{ ok: true; bound: string[]; skipped: string[] }>
  },
  cancelScan: async (id: string) => {
    const r = await apiFetch(`/api/snmp/scan/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      headers: authHeaders(false),
    })
    if (!r.ok) throw new Error(`cancel scan ${id} → ${r.status}: ${await r.text()}`)
    return r.json()
  },
  requestSnmpWalk: async (exporter: string) => {
    const r = await apiFetch(
      `/api/devices/${encodeURIComponent(exporter)}/snmp/walk`,
      { method: 'POST', headers: authHeaders(false) },
    )
    if (!r.ok) {
      const txt = await r.text()
      throw new Error(`walk ${exporter} → ${r.status}: ${txt}`)
    }
    return r.json()
  },
  topTalkers: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    limit = 20,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopTalker>>(
      withFilters(
        `/api/top/talkers?${timeQuery(range)}&limit=${limit}&sort=${sort}`,
        filters,
      ),
    ),
  topServices: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    limit = 20,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopService>>(
      withFilters(
        `/api/top/services?${timeQuery(range)}&limit=${limit}&sort=${sort}`,
        filters,
      ),
    ),
  topProtocols: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopProtocol>>(
      withFilters(
        `/api/top/protocols?${timeQuery(range)}&sort=${sort}`,
        filters,
      ),
    ),
  topConversations: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    limit = 20,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopConversation>>(
      withFilters(
        `/api/top/conversations?${timeQuery(range)}&limit=${limit}&sort=${sort}`,
        filters,
      ),
    ),
  topASN: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    limit = 20,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopASN>>(
      withFilters(
        `/api/top/asn?${timeQuery(range)}&limit=${limit}&sort=${sort}`,
        filters,
      ),
    ),
  topInterfaces: (
    filters: URLSearchParams,
    range?: TimeRangeArg,
    limit = 20,
    sort: TopNSort = 'bytes',
  ) =>
    getJSON<TopResponse<TopInterface>>(
      withFilters(
        `/api/top/interfaces?${timeQuery(range)}&limit=${limit}&sort=${sort}`,
        filters,
      ),
    ),

  /* --------------------- Services --------------------- */
  serviceLookup: (proto: string, port: number) =>
    getJSON<ServiceLookup>(
      `/api/services/lookup?proto=${encodeURIComponent(proto)}&port=${port}`,
    ),
  serviceLibrary: (q: string, proto: string, limit = 200, offset = 0) => {
    const params = new URLSearchParams()
    if (q) params.set('q', q)
    if (proto) params.set('proto', proto)
    params.set('limit', String(limit))
    params.set('offset', String(offset))
    return getJSON<LibraryResponse>(`/api/services/library?${params.toString()}`)
  },
  listCustomServices: () =>
    getJSON<{ count: number; rows: CustomService[] }>(`/api/services/custom`),
  putCustomService: (c: Partial<CustomService>) =>
    settingsWrite(c.id ? `/api/services/custom/${encodeURIComponent(c.id)}` : `/api/services/custom`, 'PUT', c),
  deleteCustomService: (id: string) =>
    settingsWrite(`/api/services/custom/${encodeURIComponent(id)}`, 'DELETE'),

  /* --------------------- General settings --------------------- */
  listGeneralSettings: () =>
    getJSON<{ rows: AppSettingValue[] }>(`/api/settings/general`),
  putGeneralSetting: (name: string, value: unknown) =>
    settingsWrite(`/api/settings/general/${encodeURIComponent(name)}`, 'PUT', { value }),
  getRetentionState: () => getJSON<RetentionState>(`/api/settings/retention`),
  // putRetentionSetting saves a retention setting; the api sets the
  // tables' TTL before answering. A 500 means the setting was saved but
  // a table's TTL was not set: it rejects with the server's sentence
  // naming the table.
  putRetentionSetting: async (name: RetentionSettingKey, days: number): Promise<void> => {
    const r = await apiFetch(`/api/settings/general/${encodeURIComponent(name)}`, {
      method: 'PUT',
      headers: authHeaders(true),
      body: JSON.stringify({ value: days }),
      credentials: 'same-origin',
    })
    if (!r.ok) throw new HttpError(await errorMessage(r), r.status)
  },

  /* --------------------- Allowlist --------------------- */
  listAllowlist: () =>
    getJSON<{ count: number; rows: ExporterAllowlistEntry[] }>(`/api/settings/exporters/allowlist`),
  putAllowlist: (e: ExporterAllowlistEntry) =>
    settingsWrite(`/api/settings/exporters/allowlist/${encodeURIComponent(e.exporter)}`, 'PUT', e),
  deleteAllowlist: (exporter: string) =>
    settingsWrite(`/api/settings/exporters/allowlist/${encodeURIComponent(exporter)}`, 'DELETE'),

  /* --------------------- API tokens --------------------- */
  listTokens: () =>
    getJSON<{ count: number; rows: APIToken[] }>(`/api/settings/tokens`),
  createToken: (name: string, scope: APIToken['scope']) =>
    settingsWrite<APIToken>(`/api/settings/tokens`, 'POST', { name, scope }),
  revokeToken: (id: string) =>
    settingsWrite(`/api/settings/tokens/${encodeURIComponent(id)}`, 'DELETE'),

  /* --------------------- Audit --------------------- */
  listAudit: (filters: { resource?: string; actor?: string; action?: string; limit?: number; offset?: number } = {}) => {
    const p = new URLSearchParams()
    if (filters.resource) p.set('resource', filters.resource)
    if (filters.actor) p.set('actor', filters.actor)
    if (filters.action) p.set('action', filters.action)
    p.set('limit', String(filters.limit ?? 100))
    p.set('offset', String(filters.offset ?? 0))
    return getJSON<{ count: number; rows: AuditEntry[] }>(`/api/settings/audit?${p.toString()}`)
  },

  /* --------------------- Alert rule tunables --------------------- */
  listAlertRules: () =>
    getJSON<{ count: number; rows: AlertRuleSetting[]; available: AlertRuleAvailable[] }>(
      `/api/settings/alert-rules`,
    ),
  putAlertRule: (s: AlertRuleSetting) =>
    settingsWrite(`/api/settings/alert-rules/${encodeURIComponent(s.rule_id)}`, 'PUT', s),

  /* --------------------- Alert templates + instances (phase 1) --------------------- */
  listAlertTemplates: () =>
    getJSON<{ templates: AlertTemplate[] }>(`/api/alerts/templates`),
  listAlertInstances: (templateID?: string) =>
    getJSON<{ count: number; rows: AlertRuleInstance[] }>(
      templateID
        ? `/api/alerts/instances?template_id=${encodeURIComponent(templateID)}`
        : `/api/alerts/instances`,
    ),
  getAlertInstance: (id: string) =>
    getJSON<AlertRuleInstance>(`/api/alerts/instances/${encodeURIComponent(id)}`),
  createAlertInstance: (in_: Partial<AlertRuleInstance>) =>
    settingsWrite<AlertRuleInstance>(`/api/alerts/instances`, 'POST', in_),
  updateAlertInstance: (in_: Partial<AlertRuleInstance> & { instance_id: string }) =>
    settingsWrite<AlertRuleInstance>(
      `/api/alerts/instances/${encodeURIComponent(in_.instance_id)}`,
      'PUT',
      in_,
    ),
  deleteAlertInstance: (id: string) =>
    settingsWrite(`/api/alerts/instances/${encodeURIComponent(id)}`, 'DELETE'),
  previewAlertInstance: (templateID: string, scope: AlertScopeSelector) =>
    settingsWrite<AlertScopePreview>(`/api/alerts/instances/preview`, 'POST', {
      template_id: templateID,
      scope,
    }),

  /* --------------------- Webhooks --------------------- */
  listWebhooks: () =>
    getJSON<{ count: number; rows: Webhook[] }>(`/api/settings/integrations/webhooks`),
  putWebhook: (w: Partial<Webhook>) =>
    settingsWrite<Webhook>(
      w.id
        ? `/api/settings/integrations/webhooks/${encodeURIComponent(w.id)}`
        : `/api/settings/integrations/webhooks`,
      'PUT',
      w,
    ),
  deleteWebhook: (id: string) =>
    settingsWrite(`/api/settings/integrations/webhooks/${encodeURIComponent(id)}`, 'DELETE'),
  testWebhook: (id: string) =>
    settingsWrite<WebhookTestResult>(
      `/api/settings/integrations/webhooks/${encodeURIComponent(id)}/test`,
      'POST',
    ),

  /* --------------------- OIDC --------------------- */
  getOIDC: () => getJSON<OIDCConfig>(`/api/settings/oidc`),
  putOIDC: (c: OIDCConfig) => settingsWrite<OIDCConfig>(`/api/settings/oidc`, 'PUT', c),

  /* --------------------- Advanced --------------------- */
  listAdvanced: () => getJSON<{ fields: AdvancedField[] }>(`/api/settings/advanced`),

  /* --------------------- Auth (Phase 2 OIDC) --------------------- */
  authMe: async (): Promise<AuthMe | null> => {
    // /auth/me semantics:
    //   200 → signed-in payload
    //   401 → signed out (the common case before login)
    //   anything else (404 from a proxy, 5xx, network error) → also
    //     treat as signed out. Throwing here triggers TanStack's
    //     retry + the global 2s refetchInterval, which makes the
    //     brand-bar chip flicker between "signed out" and "…".
    //     There is no useful retry for "I don't know if you're
    //     logged in" — signed-out is the safe rendering.
    try {
      const r = await fetch('/auth/me', { cache: 'no-store', credentials: 'same-origin' })
      if (!r.ok) return null
      return (await r.json()) as AuthMe
    } catch {
      return null
    }
  },
  // authProbe asks, before the first paint, whether the credential
  // this browser holds (a stored token, a session cookie, or none) gets
  // in. main.tsx hands the answer to authSession.
  authProbe: (): Promise<AuthCheck> => authCheck(null, AUTH_PROBE_TIMEOUT_MS),
  // verifyToken asks whether a token typed into the sign-in page gets
  // in, without storing it.
  //
  // The token is judged on its own first, with no session cookie: the
  // api accepts a valid cookie before it reads any token, so with one
  // (an SSO sign-in finished in another tab) any text at all would
  // pass. Then once more the way the app will send it, cookie
  // included: an expired cookie is refused by the api before it looks
  // at the token, so a dead one is cleared (POST /auth/logout) or the
  // app's first request would be refused in spite of the good token.
  verifyToken: async (token: string): Promise<AuthCheck> => {
    const alone = await authCheck(token, AUTH_VERIFY_TIMEOUT_MS, false)
    if (alone.kind !== 'ok') return alone
    const asSent = await authCheck(token, AUTH_VERIFY_TIMEOUT_MS)
    if (asSent.kind !== 'unauthorized' || !asSent.expired) return alone
    try {
      await api.authLogout()
    } catch {
      // The token is good but the dead cookie is still in the way.
      return { kind: 'error' }
    }
    return alone
  },
  authLogout: async (): Promise<{ ok: boolean }> => {
    const r = await fetch('/auth/logout', {
      method: 'POST',
      credentials: 'same-origin',
    })
    if (!r.ok) throw new Error(`/auth/logout → ${r.status}`)
    return (await r.json()) as { ok: boolean }
  },
}

// settingsAuthToken is read once per page-load. The Settings UI keeps
// it in localStorage so the operator only has to paste it once. The
// "store nothing" mode is the default when no token is set: requests
// go through, and the api treats them as unauth-bypass when no auth
// is configured anywhere.
function settingsAuthToken(): string {
  try {
    return localStorage.getItem('flowscope:auth-token') ?? ''
  } catch {
    return ''
  }
}

// hasSettingsAuthToken: whether this browser holds a token. The token
// itself never leaves this file except in a request.
export function hasSettingsAuthToken(): boolean {
  return settingsAuthToken() !== ''
}

// setSettingsAuthToken stores t as this browser's token ('' removes
// it) and answers whether it did. false: the browser refused the write
// (storage turned off or full) and the stored token, if any, is what
// it was, so nothing about the credential has changed.
export function setSettingsAuthToken(t: string): boolean {
  try {
    if (t) localStorage.setItem('flowscope:auth-token', t)
    else localStorage.removeItem('flowscope:auth-token')
  } catch {
    return false
  }
  // Answers to requests made with the old token say nothing about the
  // new one.
  credentialChanged()
  return true
}

async function settingsWrite<T = unknown>(
  url: string,
  method: 'PUT' | 'POST' | 'DELETE',
  body?: unknown,
): Promise<T> {
  const headers: Record<string, string> = {}
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const tok = settingsAuthToken()
  if (tok) headers['X-Auth-Token'] = tok
  const r = await apiFetch(url, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    credentials: 'same-origin',
  })
  if (!r.ok) {
    const text = await r.text()
    throw new HttpError(`${method} ${url} → ${r.status}: ${text}`, r.status)
  }
  return (await r.json()) as T
}

// errorMessage reads the server's {"error": "..."} body, falling back
// to the status line when the body is not JSON.
async function errorMessage(r: Response): Promise<string> {
  try {
    const body = (await r.json()) as { error?: unknown }
    if (typeof body.error === 'string' && body.error) return body.error
  } catch {
    // not JSON
  }
  return `${r.status} ${r.statusText}`
}

// saveFile hands a downloaded file to the browser's own download
// handling, the same as following a link with a download attribute.
export function saveFile(blob: Blob, filename: string): void {
  const href = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = href
  a.download = filename
  document.body.appendChild(a)
  a.click()
  a.remove()
  // The click starts the download; give the browser time to read the
  // blob before its URL is released.
  setTimeout(() => URL.revokeObjectURL(href), 60_000)
}

function withFilters(url: string, filters: URLSearchParams): string {
  const tail = filters.toString()
  if (!tail) return url
  return `${url}&${tail}`
}

// Formatting helpers used across components.
export const fmt = {
  num: (n: number | null | undefined) =>
    n == null ? '—' : new Intl.NumberFormat('en-US').format(n),
  compact: (n: number | null | undefined) => {
    if (n == null) return '—'
    if (n < 1000) return String(n)
    if (n < 1_000_000) return `${(n / 1000).toFixed(n < 10_000 ? 1 : 0)}k`
    if (n < 1_000_000_000) return `${(n / 1_000_000).toFixed(n < 10_000_000 ? 1 : 0)}M`
    return `${(n / 1_000_000_000).toFixed(1)}B`
  },
  bytes: (n: number | null | undefined) => {
    if (n == null) return '—'
    const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
    let i = 0
    let v = Number(n)
    while (v >= 1024 && i < u.length - 1) {
      v /= 1024
      i++
    }
    return `${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${u[i]}`
  },
  bps: (n: number | null | undefined) => {
    if (n == null) return '—'
    const u = ['bps', 'kbps', 'Mbps', 'Gbps', 'Tbps']
    let i = 0
    let v = Number(n)
    while (v >= 1000 && i < u.length - 1) {
      v /= 1000
      i++
    }
    return `${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${u[i]}`
  },
  // A timestamp in the zone chosen in Settings > General.
  time: (iso: string | null | undefined) => (iso ? dateTime(iso) : '—'),
  // The time of day alone, in the same zone.
  clock: (iso: string | null | undefined) => (iso ? clock(iso) : '—'),
  proto: (n: number) =>
    ({ 1: 'icmp', 6: 'tcp', 17: 'udp', 47: 'gre', 50: 'esp' } as Record<number, string>)[n] ??
    `p${n}`,
}

// labelExporter and labelInterface are the two enrichment helpers.
// Backend joins SNMP inventory at query time; the UI just picks
// whichever fields are populated and renders them in the agreed
// stacked format. Long names truncate via the `truncate` Tailwind
// utility on the parent cell.
export const labelExporter = (e: { exporter: string; sys_name?: string }) => ({
  primary: e.sys_name && e.sys_name.length > 0 ? e.sys_name : e.exporter,
  secondary: e.sys_name && e.sys_name.length > 0 ? e.exporter : '',
})

export const labelInterface = (
  i: { ifindex: number; if_descr?: string; if_alias?: string },
) => ({
  primary: i.if_descr && i.if_descr.length > 0 ? i.if_descr : `ifindex ${i.ifindex}`,
  secondary: i.if_alias ?? '',
})
