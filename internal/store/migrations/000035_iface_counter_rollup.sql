-- 000035_iface_counter_rollup.sql
--
-- Interface rates over long ranges stop reading every counter sample.
--
-- iface_counter_samples holds one row per interface every few seconds
-- (an sFlow agent sends a counter sample per interface every ~2 s on the
-- test install: 16.7 M rows a day for 386 interfaces). The interface
-- list diffed every one of them in a window function, per request: 2.9 s
-- for 24 h on 386 interfaces, and a 500-device install has ~60 times the
-- rows.
--
-- iface_counter_rollup_1m keeps, per interface and UTC minute, the first
-- and the last sample of that minute: their times, and every counter's
-- value at each. That is all a rate needs. The bytes between the last
-- sample of one minute and the last sample of the next present minute
-- are the difference of the two values (store.counterSpansSQL), so a
-- reader gets one rate per minute from one row per minute, and the
-- rates add up to the same total as the per-sample diffs. A counter
-- that goes back (a reset or a wrap) reads as no traffic, as before,
-- for the one step it went back in: the step from one minute's last
-- sample to the next minute's first is a single sample-to-sample step,
-- exact; only a reset inside a minute costs that minute's traffic
-- before the reset.
--
-- Merging: min/max and argMin/argMax by sample time give the same
-- answer however the rows are split into insert blocks and parts, and
-- the same answer if a sample is seen twice. So the view and the
-- backfill (store.BackfillCounterRollup, run by cmd/init) may overlap,
-- and this migration may be applied twice, without changing a value.
-- Readers always GROUP BY and -Merge; they never rely on parts having
-- merged.
--
-- Order: by hour first, so a read of a recent range across every
-- interface (the interface list) reads that range and no more, and a
-- read of one interface over a day (its chart) finds its rows in each
-- hour by the index.
--
-- Retention: the same knob as the samples (counter_retention_days,
-- store.RetentionTargets); cmd/init sets this TTL with the samples'.
--
-- Backfill: not here. The view below rolls up every insert from now
-- on; cmd/init copies the existing samples in after the migrations,
-- one statement per day and exporter, newest day first, within a time
-- budget per init run (store.BackfillCounterRollup). One statement over
-- a month of samples could outlast the client's read timeout and hold
-- a month of groups in memory at once. Until it is done, readers read
-- ranges it has not reached from the samples (counterRollupCovers).
--
-- Rollout: ingest is unchanged (the view hangs off its inserts). An api
-- from before this migration keeps reading the samples.

CREATE TABLE IF NOT EXISTS iface_counter_rollup_1m
(
    exporter           IPv6 CODEC(ZSTD(1)),
    ifindex            UInt32,
    bucket             DateTime('UTC'),
    first_ts           SimpleAggregateFunction(min, DateTime64(3, 'UTC')),
    last_ts            SimpleAggregateFunction(max, DateTime64(3, 'UTC')),
    first_in_octets    AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_in_octets     AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_out_octets   AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_out_octets    AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_in_packets   AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_in_packets    AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_out_packets  AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_out_packets   AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_in_errors    AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_in_errors     AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_out_errors   AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_out_errors    AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_in_discards  AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_in_discards   AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC')),
    first_out_discards AggregateFunction(argMin, UInt64, DateTime64(3, 'UTC')),
    last_out_discards  AggregateFunction(argMax, UInt64, DateTime64(3, 'UTC'))
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMMDD(bucket)
ORDER BY (toStartOfHour(bucket), exporter, ifindex, bucket)
TTL toDateTime(bucket) + INTERVAL 30 DAY
SETTINGS index_granularity = 8192;

-- The minute is the sample's UTC minute: toDateTime drops the
-- milliseconds (rounding down), toStartOfMinute the seconds. This
-- select list is store.counterRollupSelect; keep the two the same.
CREATE MATERIALIZED VIEW IF NOT EXISTS iface_counter_rollup_1m_mv
TO iface_counter_rollup_1m
AS SELECT
    exporter,
    ifindex,
    toStartOfMinute(toDateTime(ts, 'UTC')) AS bucket,
    min(ts) AS first_ts,
    max(ts) AS last_ts,
    argMinState(in_octets, ts)    AS first_in_octets,
    argMaxState(in_octets, ts)    AS last_in_octets,
    argMinState(out_octets, ts)   AS first_out_octets,
    argMaxState(out_octets, ts)   AS last_out_octets,
    argMinState(in_packets, ts)   AS first_in_packets,
    argMaxState(in_packets, ts)   AS last_in_packets,
    argMinState(out_packets, ts)  AS first_out_packets,
    argMaxState(out_packets, ts)  AS last_out_packets,
    argMinState(in_errors, ts)    AS first_in_errors,
    argMaxState(in_errors, ts)    AS last_in_errors,
    argMinState(out_errors, ts)   AS first_out_errors,
    argMaxState(out_errors, ts)   AS last_out_errors,
    argMinState(in_discards, ts)  AS first_in_discards,
    argMaxState(in_discards, ts)  AS last_in_discards,
    argMinState(out_discards, ts) AS first_out_discards,
    argMaxState(out_discards, ts) AS last_out_discards
FROM iface_counter_samples
GROUP BY exporter, ifindex, bucket;
