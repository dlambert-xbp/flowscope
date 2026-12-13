-- 000026_flows_sampling_rate.sql
--
-- Record the packet sampling rate each flow row was scaled by.
--
-- sFlow exporters sample 1 packet in N and report N with every
-- sample. Ingest used to store the one sampled frame as it was, so
-- every byte and packet total for an sFlow exporter was low by a
-- factor of N. Ingest now multiplies bytes and packets by N before
-- the row is written, and stores N here so a row says how it was
-- derived.
--
--   0   no rate was applied: every row written before this migration,
--       and formats whose parser does not read one (NetFlow v5 / v9 /
--       IPFIX today)
--   1   the exporter reported that it does not sample
--   N   bytes and packets are the sampled frame multiplied by N
--
-- Forward-only and idempotent. Existing rows read 0 and keep their
-- unscaled values until the 7-day TTL on flows removes them.

ALTER TABLE flows
    ADD COLUMN IF NOT EXISTS sampling_rate UInt32 DEFAULT 0;
