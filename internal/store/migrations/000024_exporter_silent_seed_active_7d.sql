-- 000024_exporter_silent_seed_active_7d.sql
--
-- Raise the default exporter_silent instance's active_seconds from 600
-- to 604800 (7 days), the rule's default since it judges liveness from
-- exporter_last_seen (000022). Stored instances keep the params they
-- were saved with, so an install seeded before that change still
-- forgets a dead exporter, and silently auto-closes its alert, ten
-- minutes after it goes quiet.
--
-- Only an untouched seed moves: its newest version (ReplacingMergeTree
-- on updated_at, read here with argMax) must still be the one the
-- system wrote (updated_by = 'system') with exactly the old defaults,
-- {"active_seconds": 600, "silent_seconds": 60}. A seed an operator
-- has edited, even back to those values, keeps whatever they chose.
-- The new version copies every column of the current one except
-- params_json and updated_at.
--
-- Forward-only and idempotent: once the new version is the newest,
-- active_seconds is no longer 600 and running this again inserts
-- nothing.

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
    '{"active_seconds":604800,"silent_seconds":60}',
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
    WHERE instance_id = 'seed_exporter_silent'
    GROUP BY instance_id
)
WHERE a_updated_by = 'system'
  AND length(JSONExtractKeys(a_params_json)) = 2
  AND JSONExtractInt(a_params_json, 'active_seconds') = 600
  AND JSONExtractInt(a_params_json, 'silent_seconds') = 60
