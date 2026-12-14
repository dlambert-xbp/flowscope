-- device_decisions records what an operator decided about a sender:
-- one row per decision, append-only, and the newest row per exporter
-- is the one that counts.
--
-- decision is one of
--   added    the sender is a device. In approval mode ("new devices"
--            in Settings > General) this is what lists it.
--   ignored  the sender is hidden in both modes and ingest drops its
--            datagrams at the listener.
--   cleared  the decision before it is withdrawn: the sender has no
--            decision again.
--
-- In approval mode a sender heard from (exporter_last_seen) that has
-- no added or ignored decision is pending: its data is stored but it
-- is hidden wherever a forgotten device is. A forget
-- (device_forgotten) outlives an older "added": a forgotten device
-- that sends again is pending until it is added again. See
-- store.SQLHiddenExporters, the one definition every reader uses.
--
-- No TTL, for the same reason device_forgotten has none: a decision
-- that aged out would hide a device the operator added, or bring back
-- one they ignored.
CREATE TABLE IF NOT EXISTS device_decisions
(
    exporter    IPv6 CODEC(ZSTD(1)),
    decision    LowCardinality(String),
    decided_at  DateTime64(3, 'UTC'),
    decided_by  LowCardinality(String) DEFAULT 'anonymous'
)
ENGINE = MergeTree
ORDER BY (exporter, decided_at)
SETTINGS index_granularity = 8192;
