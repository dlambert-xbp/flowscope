-- device_forgotten records an operator's "forget this device": one row
-- per request, append-only. Nothing else is deleted. A device counts as
-- forgotten while its newest row here is at least as new as both
--   * the last time anything was heard from it (exporter_last_seen), and
--   * its SNMP credential binding, if it has one (snmp_credentials).
-- So it comes back by itself the moment it sends flows, counter samples
-- or templates again, or when an operator binds a credential to it. See
-- store.SQLForgottenExporters, the one definition every reader uses: the
-- Devices list hides forgotten devices, the SNMP scheduler does not
-- walk or auto-bind them, and exporter_silent does not alert on them.
--
-- No TTL: a forget must outlive everything it hides. The Devices list
-- also finds a device through its old flows, and flow retention is an
-- operator setting with no upper bound, so a forget that aged out
-- would put the device back on the list. The table is one small row
-- per forget.
CREATE TABLE IF NOT EXISTS device_forgotten
(
    exporter      IPv6 CODEC(ZSTD(1)),
    forgotten_at  DateTime64(3, 'UTC'),
    forgotten_by  LowCardinality(String) DEFAULT 'anonymous'
)
ENGINE = MergeTree
ORDER BY (exporter, forgotten_at)
SETTINGS index_granularity = 8192;
