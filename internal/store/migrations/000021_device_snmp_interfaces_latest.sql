-- device_snmp_interfaces_latest holds each interface's newest walked
-- snapshot, so readers that only need an interface's current name,
-- speed or status stop re-aggregating its history. device_snmp_interfaces
-- gains a row per interface per walk (every few minutes), so taking
-- argMax(..., polled_at) over 7 days read thousands of rows per
-- interface on every alert tick, growing with the fleet.
--
-- ReplacingMergeTree keeps the row with the highest polled_at per
-- (exporter, ifindex) once parts merge. Until then a key can have a few
-- rows, so readers still take argMax(..., polled_at) per key, over a
-- handful of rows instead of thousands.
CREATE TABLE IF NOT EXISTS device_snmp_interfaces_latest
(
    polled_at       DateTime64(3, 'UTC'),
    exporter        IPv6 CODEC(ZSTD(1)),
    ifindex         UInt32,
    if_descr        String,
    if_alias        String,
    if_type         UInt32,
    if_speed_bps    UInt64,
    if_mtu          UInt32,
    if_admin_status LowCardinality(String),
    if_oper_status  LowCardinality(String),
    if_in_errors    UInt64,
    if_out_errors   UInt64,
    if_in_discards  UInt64,
    if_out_discards UInt64
)
ENGINE = ReplacingMergeTree(polled_at)
ORDER BY (exporter, ifindex)
TTL toDateTime(polled_at) + INTERVAL 90 DAY
SETTINGS index_granularity = 8192;

-- Every snapshot written from now on is copied here too. The columns
-- are listed rather than * so a column added to the base table later
-- cannot break its inserts.
CREATE MATERIALIZED VIEW IF NOT EXISTS device_snmp_interfaces_latest_mv
TO device_snmp_interfaces_latest
AS SELECT
    polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
    if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards
FROM device_snmp_interfaces;

-- Backfill: the newest snapshot of each interface walked in the last 7
-- days, the window every reader of this table filters on. Interfaces
-- last walked before that come back on their next walk. The statement
-- runs once; the time limit is lifted so a large fleet's history cannot
-- fail the migration at the client's default 60 s.
INSERT INTO device_snmp_interfaces_latest
    (polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
     if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)
SELECT
    max(polled_at), exporter, ifindex,
    argMax(if_descr, polled_at), argMax(if_alias, polled_at), argMax(if_type, polled_at),
    argMax(if_speed_bps, polled_at), argMax(if_mtu, polled_at),
    argMax(if_admin_status, polled_at), argMax(if_oper_status, polled_at),
    argMax(if_in_errors, polled_at), argMax(if_out_errors, polled_at),
    argMax(if_in_discards, polled_at), argMax(if_out_discards, polled_at)
FROM device_snmp_interfaces
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
