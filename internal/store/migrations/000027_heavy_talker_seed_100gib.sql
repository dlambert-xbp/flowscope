-- 000027_heavy_talker_seed_100gib.sql
--
-- Raise the default heavy_talker instance's bytes_threshold from 1 GiB
-- to 100 GiB per window, the rule's default now that sFlow rows are
-- scaled by their sampling rate (000026). Stored instances keep the
-- params they were saved with. 1 GiB was set while a row held one
-- unscaled sample, when it meant roughly 1 TiB on the wire; against
-- real volumes it is about 29 Mbit/s over five minutes, and an install
-- seeded with it would open an alert for every busy pair as soon as
-- the new ingest starts.
--
-- Only an untouched seed moves: its newest version (ReplacingMergeTree
-- on updated_at, read here with argMax) must still be the one the
-- system wrote (updated_by = 'system') with exactly the old defaults,
-- {"bytes_threshold": 1073741824, "window_seconds": 300}. A seed an
-- operator has edited, even back to those values, keeps whatever they
-- chose. The new version copies every column of the current one except
-- params_json and updated_at.
--
-- Forward-only and idempotent: once the new version is the newest,
-- bytes_threshold is no longer 1073741824 and running this again
-- inserts nothing.

INSERT INTO alert_rule_instances
    (instance_id, template_id, name, enabled, severity,
     scope_json, params_json, runbook, channels,
     is_seed, created_at, updated_at, updated_by)
SELECT
    instance_id,
    a_template_id,
    a_name,
    a_enabled,
    a_severity,
    a_scope_json,
    '{"bytes_threshold":107374182400,"window_seconds":300}',
    a_runbook,
    a_channels,
    a_is_seed,
    a_created_at,
    now64(3, 'UTC'),
    a_updated_by
FROM
(
    SELECT
        instance_id,
        argMax(template_id, updated_at) AS a_template_id,
        argMax(name, updated_at)        AS a_name,
        argMax(enabled, updated_at)     AS a_enabled,
        argMax(severity, updated_at)    AS a_severity,
        argMax(scope_json, updated_at)  AS a_scope_json,
        argMax(params_json, updated_at) AS a_params_json,
        argMax(runbook, updated_at)     AS a_runbook,
        argMax(channels, updated_at)    AS a_channels,
        argMax(is_seed, updated_at)     AS a_is_seed,
        argMax(created_at, updated_at)  AS a_created_at,
        argMax(updated_by, updated_at)  AS a_updated_by
    FROM alert_rule_instances
    WHERE instance_id = 'seed_heavy_talker'
    GROUP BY instance_id
)
WHERE a_updated_by = 'system'
  AND length(JSONExtractKeys(a_params_json)) = 2
  AND JSONExtractUInt(a_params_json, 'bytes_threshold') = 1073741824
  AND JSONExtractInt(a_params_json, 'window_seconds') = 300
