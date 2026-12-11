-- exporter_last_seen records when each exporter was last heard from, per
-- kind of data, so the exporter_silent rule can judge liveness from
-- everything an exporter sends rather than from flow records alone. An
-- sFlow agent on a quiet link can go minutes between flow samples while
-- still sending counter samples every few seconds, and a NetFlow v9 or
-- IPFIX exporter keeps sending templates when it has no flows.
--
-- source is one of
--   flows       a row reached the flows table
--   counters    an sFlow interface counter sample reached iface_counter_samples
--   netflow_v9  a NetFlow v9 datagram was counted in exporter_health
--   ipfix       an IPFIX datagram was counted in exporter_health
-- exporter_health's sflow rows are left out on purpose: they are keyed
-- by the datagram's UDP source address, while flows and counter samples
-- are keyed by the sFlow agent address. Where the two differ (an agent
-- address on a loopback, or source NAT in front of ingest) the UDP
-- source would show up as a second exporter that never stops being
-- silent. sFlow liveness comes from flows and counters, which share the
-- agent-address key.
--
-- last_seen is when the rows were inserted, not a time the exporter
-- reported: NetFlow and IPFIX flow times come from the exporter's clock,
-- and an exporter whose clock runs behind would otherwise look silent
-- for as long as it is wrong.
--
-- ReplacingMergeTree keeps the newest row per (exporter, source) once
-- parts merge. Until then a key can have several rows, so readers take
-- max(last_seen). An exporter not heard from for 30 days ages out.
CREATE TABLE IF NOT EXISTS exporter_last_seen
(
    exporter  IPv6 CODEC(ZSTD(1)),
    source    LowCardinality(String),
    last_seen DateTime64(3, 'UTC')
)
ENGINE = ReplacingMergeTree(last_seen)
ORDER BY (exporter, source)
TTL toDateTime(last_seen) + INTERVAL 30 DAY
SETTINGS index_granularity = 8192;

-- One view per source table. Each insert block adds one row per exporter
-- in it, stamped with the insert time.
CREATE MATERIALIZED VIEW IF NOT EXISTS exporter_last_seen_flows_mv
TO exporter_last_seen
AS SELECT
    exporter,
    'flows' AS source,
    now64(3, 'UTC') AS last_seen
FROM flows
GROUP BY exporter;

CREATE MATERIALIZED VIEW IF NOT EXISTS exporter_last_seen_counters_mv
TO exporter_last_seen
AS SELECT
    exporter,
    'counters' AS source,
    now64(3, 'UTC') AS last_seen
FROM iface_counter_samples
GROUP BY exporter;

CREATE MATERIALIZED VIEW IF NOT EXISTS exporter_last_seen_health_mv
TO exporter_last_seen
AS SELECT
    exporter,
    source,
    now64(3, 'UTC') AS last_seen
FROM exporter_health
WHERE source IN ('netflow_v9', 'ipfix')
GROUP BY exporter, source;

-- Backfill from the last day of history, so an exporter that went quiet
-- shortly before this migration is still known afterwards. Inserted rows
-- carry no insert time, so these use the data's own newest time, capped
-- at now in case an exporter's clock runs ahead. The views above already
-- record everything inserted from here on, and the newer row wins. The
-- window is a day because flows is the largest table: a longer one would
-- make the first start after an upgrade scan days of flow records. The
-- time limit is lifted so a large install cannot fail the migration at
-- the client's default 60 s.
INSERT INTO exporter_last_seen (exporter, source, last_seen)
SELECT exporter, 'flows', least(max(observed), now64(3, 'UTC'))
FROM flows
WHERE observed >= now() - INTERVAL 1 DAY
GROUP BY exporter
SETTINGS max_execution_time = 0;

INSERT INTO exporter_last_seen (exporter, source, last_seen)
SELECT exporter, 'counters', least(max(ts), now64(3, 'UTC'))
FROM iface_counter_samples
WHERE ts >= now() - INTERVAL 1 DAY
GROUP BY exporter
SETTINGS max_execution_time = 0;

INSERT INTO exporter_last_seen (exporter, source, last_seen)
SELECT exporter, source, least(max(ts), now64(3, 'UTC'))
FROM exporter_health
WHERE ts >= now() - INTERVAL 1 DAY AND source IN ('netflow_v9', 'ipfix')
GROUP BY exporter, source
SETTINGS max_execution_time = 0;
