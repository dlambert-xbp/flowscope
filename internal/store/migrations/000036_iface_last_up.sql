-- 000036_iface_last_up.sql
--
-- iface_last_up holds, per interface, the newest walk that saw it with
-- if_oper_status 'up'. interface_oper_status_change fires for a link
-- that is down now and was up at some point, however long ago (within
-- this table's retention), and reads "was up" here instead of from
-- the walk history in device_snmp_interfaces, which gains a row per
-- interface per walk.
--
-- AggregatingMergeTree with last_up a SimpleAggregateFunction(max):
-- parts merge to one row per (exporter, ifindex) holding the newest up
-- time. Until they merge a key can have a few rows, so readers take
-- max(last_up) per key.
--
-- Retention matches device_snmp_interfaces (000003): a row leaves 90
-- days after the interface was last up.
--
-- Numbered 000036: 000035 is left to a change in flight at the time.
-- Migrations are applied by name in sorted order and an applied name is
-- never re-run, so whichever lands first, both apply.
CREATE TABLE IF NOT EXISTS iface_last_up
(
    exporter IPv6 CODEC(ZSTD(1)),
    ifindex  UInt32,
    last_up  SimpleAggregateFunction(max, DateTime64(3, 'UTC'))
)
ENGINE = AggregatingMergeTree
ORDER BY (exporter, ifindex)
TTL toDateTime(last_up) + INTERVAL 90 DAY
SETTINGS index_granularity = 8192;

-- Every walk written from now on reaches it.
CREATE MATERIALIZED VIEW IF NOT EXISTS iface_last_up_mv
TO iface_last_up
AS SELECT
    exporter,
    ifindex,
    max(polled_at) AS last_up
FROM device_snmp_interfaces
WHERE if_oper_status = 'up'
GROUP BY exporter, ifindex;

-- Backfill from the walk history that already exists, one UTC day at a
-- time, newest first, over the 91 days device_snmp_interfaces can hold
-- (90-day TTL, plus today). The table is partitioned by
-- toYYYYMMDD(polled_at) and if_oper_status is not in its sort key, so a
-- single statement would scan the whole history: about 430 M rows at
-- 500 devices x 100 interfaces x 96 walks a day x 90 days, close to
-- the client's 5-minute read timeout on a small host. Each statement
-- below names one partition by its key and reads only it (about 4.8 M
-- rows at that size). Rows the view writes meanwhile, and every row if
-- the migration is applied twice, are counted again, which max()
-- leaves unchanged.
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 0 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 1 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 2 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 3 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 4 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 5 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 6 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 7 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 8 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 9 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 10 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 11 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 12 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 13 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 14 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 15 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 16 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 17 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 18 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 19 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 20 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 21 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 22 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 23 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 24 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 25 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 26 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 27 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 28 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 29 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 30 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 31 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 32 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 33 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 34 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 35 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 36 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 37 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 38 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 39 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 40 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 41 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 42 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 43 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 44 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 45 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 46 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 47 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 48 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 49 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 50 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 51 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 52 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 53 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 54 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 55 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 56 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 57 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 58 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 59 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 60 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 61 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 62 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 63 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 64 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 65 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 66 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 67 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 68 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 69 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 70 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 71 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 72 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 73 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 74 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 75 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 76 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 77 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 78 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 79 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 80 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 81 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 82 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 83 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 84 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 85 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 86 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 87 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 88 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 89 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
INSERT INTO iface_last_up (exporter, ifindex, last_up)
SELECT exporter, ifindex, max(polled_at)
FROM device_snmp_interfaces
WHERE toYYYYMMDD(polled_at) = toYYYYMMDD(now() - INTERVAL 90 DAY, 'UTC')
  AND if_oper_status = 'up'
GROUP BY exporter, ifindex
SETTINGS max_execution_time = 0;
