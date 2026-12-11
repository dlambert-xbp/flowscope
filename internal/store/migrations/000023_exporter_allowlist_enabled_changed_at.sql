-- 000023_exporter_allowlist_enabled_changed_at.sql
--
-- exporter_allowlist grows enabled_changed_at: when the row was added,
-- or when its enabled flag last flipped. updated_at moves on every save,
-- a label or notes edit included. The exporter_silent rule holds off
-- judging an exporter for a short while after ingest starts accepting
-- it again, and keying that on updated_at would also close a dead
-- exporter's alert, and page again a minute later, when someone adds a
-- note to its row (internal/alerteng/rules.go).
--
-- The allowlist store writes the column on every upsert, carrying it
-- forward when enabled is unchanged. Rows written before the column
-- existed, and rows an older api writes without it, read as updated_at,
-- which is what the rule used before.
--
-- Forward-only. Re-applying is a no-op.

ALTER TABLE exporter_allowlist
    ADD COLUMN IF NOT EXISTS enabled_changed_at DateTime64(3, 'UTC') DEFAULT updated_at;
