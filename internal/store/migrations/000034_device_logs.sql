-- device_logs holds the syslog messages devices send to ingest.
--
-- It is event context for one device beside its flows and counters:
-- link flaps, BGP changes, config commits, reloads. It is not a log
-- search store. Retention is short (14 days unless Settings > General
-- says otherwise, key log_retention_days) and the only reader asks for
-- one device, newest first, optionally "this severe or worse", which is
-- what the sort key is built for.
--
-- received_at is the ingest clock when the datagram was read, and it is
-- the column rows are ordered, partitioned and expired by. A device's
-- own clock drifts or was never set, and an RFC 3164 stamp carries no
-- year or zone, so the device's stamp is kept beside it in device_ts
-- and never used for ordering.
--
-- seq breaks ties between messages received in the same millisecond (a
-- reload logs hundreds of lines at once), so paging has a total order.
-- The listener assigns it, counting up from its start time.
--
-- exporter is the UDP source address the message came from, in the same
-- form as flows.exporter.
--
-- No materialized view reads this table, on purpose. exporter_last_seen
-- decides which senders are devices and which wait in the Discovered
-- inbox, and it is fed from flows, counter samples and exporter_health
-- only: a host that sends nothing but syslog must not become a device.
--
-- format is which parser understood the message: rfc5424, rfc3164, or
-- raw (a valid priority and nothing else recognisable).
CREATE TABLE IF NOT EXISTS device_logs
(
    received_at DateTime64(3, 'UTC'),
    exporter    IPv6 CODEC(ZSTD(1)),
    seq         UInt64,
    facility    UInt8,
    severity    UInt8,
    hostname    String CODEC(ZSTD(1)),
    app         String CODEC(ZSTD(1)),
    procid      String CODEC(ZSTD(1)),
    msgid       String CODEC(ZSTD(1)),
    message     String CODEC(ZSTD(3)),
    device_ts   Nullable(DateTime64(3, 'UTC')),
    truncated   UInt8,
    format      LowCardinality(String)
)
ENGINE = MergeTree
PARTITION BY toYYYYMMDD(received_at)
ORDER BY (exporter, received_at, seq)
TTL toDateTime(received_at) + INTERVAL 14 DAY
SETTINGS index_granularity = 8192;
