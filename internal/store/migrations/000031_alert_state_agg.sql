-- 000031_alert_state_agg.sql
--
-- Alert reads stop scanning the whole ledger.
--
-- store.AlertStateCTE derives every alert's current state from
-- alert_events, the append-only ledger (000002). It grouped the whole
-- ledger on every read: the alert list, the summary, the header count,
-- the Overview rail, an ack or close lookup, the engine's bootstrap.
-- Most of the ledger is heartbeats (one per open alert per evaluation),
-- so the cost grew with how long alerts stay open, not with how many
-- there are: 1.26 M rows on a 13-device install took 1.7 s to list 8
-- open alerts.
--
-- alert_state_agg holds the same aggregates the CTE computes, as
-- aggregate-function states, one row per alert once its parts merge. A
-- materialized view feeds it from every insert into alert_events, and
-- the CTE now merges these states instead of reading the ledger. The
-- aggregates, their conditions and their arguments are the ones the
-- CTE used, so the state it derives is the same. alert_events stays the
-- ledger: the detail timeline, the notifier and the engine's
-- operator-close scan still read it, bounded by key or by time.
--
-- owner is store.AlertOwnerExpr; keep the two the same.
--
-- Retention: a row leaves 90 days after the newest ledger row it has
-- seen (last_day), matching the ledger's TTL for an alert that has
-- gone quiet. For an alert that stays active longer than 90 days the
-- merged row keeps what the ledger has already dropped (its opened row,
-- its ack), so it no longer reads as opened again when those age out.
--
-- Backfill and idempotency: the view is created first, then the ledger
-- is copied in. Rows inserted between the two statements, and every
-- row if this migration is ever applied twice, are counted twice. That
-- is harmless: the counts are only ever compared with zero, an argMax
-- or max of a duplicated row is unchanged, and the duplicated opened
-- timestamps in s_open_tss sort next to each other.
--
-- Rollout: an alert engine or api from before this migration keeps
-- working. The old engine's inserts go through the view like any
-- other; the old api keeps reading the ledger.

CREATE TABLE IF NOT EXISTS alert_state_agg
(
    owner             String,
    scope             String,
    group_key         String,
    last_day          SimpleAggregateFunction(max, Date),
    s_rule_id         AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_base_rows       AggregateFunction(countIf, UInt8),
    s_base_state      AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_base_actor      AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_base_ts         AggregateFunction(maxIf, DateTime64(3, 'UTC'), UInt8),
    s_acks            AggregateFunction(countIf, UInt8),
    s_ack_actor       AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_ack_ts          AggregateFunction(maxIf, DateTime64(3, 'UTC'), UInt8),
    s_opens           AggregateFunction(countIf, UInt8),
    s_opened_at       AggregateFunction(maxIf, DateTime64(3, 'UTC'), UInt8),
    s_open_tss        AggregateFunction(groupArrayIf, DateTime64(3, 'UTC'), UInt8),
    s_close_ts        AggregateFunction(maxIf, DateTime64(3, 'UTC'), UInt8),
    s_engine_any      AggregateFunction(countIf, UInt8),
    s_engine_rows     AggregateFunction(countIf, UInt8),
    s_engine_severity AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_engine_title    AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_engine_body     AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_engine_runbook  AggregateFunction(argMaxIf, String, DateTime64(3, 'UTC'), UInt8),
    s_engine_labels   AggregateFunction(argMaxIf, Map(String, String), DateTime64(3, 'UTC'), UInt8),
    s_latest_severity AggregateFunction(argMax, String, DateTime64(3, 'UTC')),
    s_latest_title    AggregateFunction(argMax, String, DateTime64(3, 'UTC')),
    s_latest_body     AggregateFunction(argMax, String, DateTime64(3, 'UTC')),
    s_latest_runbook  AggregateFunction(argMax, String, DateTime64(3, 'UTC')),
    s_latest_labels   AggregateFunction(argMax, Map(String, String), DateTime64(3, 'UTC')),
    s_first_ts        SimpleAggregateFunction(min, DateTime64(3, 'UTC')),
    s_last_ts         SimpleAggregateFunction(max, DateTime64(3, 'UTC'))
)
ENGINE = AggregatingMergeTree
ORDER BY (owner, scope, group_key)
TTL last_day + INTERVAL 90 DAY
SETTINGS index_granularity = 8192;

CREATE MATERIALIZED VIEW IF NOT EXISTS alert_state_agg_mv
TO alert_state_agg
AS SELECT
    if(instance_id = '', concat('seed_', rule_id), instance_id)                            AS owner,
    scope,
    group_key,
    max(toDate(ts))                                                                        AS last_day,
    argMaxIfState(toString(rule_id), ts, rule_id != '')                                    AS s_rule_id,
    countIfState(state IN ('opened', 'closed'))                                            AS s_base_rows,
    argMaxIfState(toString(state), ts, state IN ('opened', 'closed'))                      AS s_base_state,
    argMaxIfState(actor, ts, state IN ('opened', 'closed'))                                AS s_base_actor,
    maxIfState(ts, state IN ('opened', 'closed'))                                          AS s_base_ts,
    countIfState(state = 'acknowledged')                                                   AS s_acks,
    argMaxIfState(actor, ts, state = 'acknowledged')                                       AS s_ack_actor,
    maxIfState(ts, state = 'acknowledged')                                                 AS s_ack_ts,
    countIfState(state = 'opened')                                                         AS s_opens,
    maxIfState(ts, state = 'opened')                                                       AS s_opened_at,
    groupArrayIfState(ts, state = 'opened')                                                AS s_open_tss,
    maxIfState(ts, state = 'closed')                                                       AS s_close_ts,
    countIfState(actor = 'engine')                                                         AS s_engine_any,
    countIfState(actor = 'engine' AND state != 'closed')                                   AS s_engine_rows,
    argMaxIfState(toString(severity), ts, actor = 'engine' AND state != 'closed')          AS s_engine_severity,
    argMaxIfState(title, ts, actor = 'engine' AND state != 'closed')                       AS s_engine_title,
    argMaxIfState(body, ts, actor = 'engine' AND state != 'closed')                        AS s_engine_body,
    argMaxIfState(runbook, ts, actor = 'engine' AND state != 'closed')                     AS s_engine_runbook,
    argMaxIfState(labels, ts, actor = 'engine' AND state != 'closed')                      AS s_engine_labels,
    argMaxState(toString(severity), ts)                                                    AS s_latest_severity,
    argMaxState(title, ts)                                                                 AS s_latest_title,
    argMaxState(body, ts)                                                                  AS s_latest_body,
    argMaxState(runbook, ts)                                                               AS s_latest_runbook,
    argMaxState(labels, ts)                                                                AS s_latest_labels,
    min(ts)                                                                                AS s_first_ts,
    max(ts)                                                                                AS s_last_ts
FROM alert_events
GROUP BY owner, scope, group_key;

INSERT INTO alert_state_agg
SELECT
    if(instance_id = '', concat('seed_', rule_id), instance_id)                            AS owner,
    scope,
    group_key,
    max(toDate(ts))                                                                        AS last_day,
    argMaxIfState(toString(rule_id), ts, rule_id != '')                                    AS s_rule_id,
    countIfState(state IN ('opened', 'closed'))                                            AS s_base_rows,
    argMaxIfState(toString(state), ts, state IN ('opened', 'closed'))                      AS s_base_state,
    argMaxIfState(actor, ts, state IN ('opened', 'closed'))                                AS s_base_actor,
    maxIfState(ts, state IN ('opened', 'closed'))                                          AS s_base_ts,
    countIfState(state = 'acknowledged')                                                   AS s_acks,
    argMaxIfState(actor, ts, state = 'acknowledged')                                       AS s_ack_actor,
    maxIfState(ts, state = 'acknowledged')                                                 AS s_ack_ts,
    countIfState(state = 'opened')                                                         AS s_opens,
    maxIfState(ts, state = 'opened')                                                       AS s_opened_at,
    groupArrayIfState(ts, state = 'opened')                                                AS s_open_tss,
    maxIfState(ts, state = 'closed')                                                       AS s_close_ts,
    countIfState(actor = 'engine')                                                         AS s_engine_any,
    countIfState(actor = 'engine' AND state != 'closed')                                   AS s_engine_rows,
    argMaxIfState(toString(severity), ts, actor = 'engine' AND state != 'closed')          AS s_engine_severity,
    argMaxIfState(title, ts, actor = 'engine' AND state != 'closed')                       AS s_engine_title,
    argMaxIfState(body, ts, actor = 'engine' AND state != 'closed')                        AS s_engine_body,
    argMaxIfState(runbook, ts, actor = 'engine' AND state != 'closed')                     AS s_engine_runbook,
    argMaxIfState(labels, ts, actor = 'engine' AND state != 'closed')                      AS s_engine_labels,
    argMaxState(toString(severity), ts)                                                    AS s_latest_severity,
    argMaxState(title, ts)                                                                 AS s_latest_title,
    argMaxState(body, ts)                                                                  AS s_latest_body,
    argMaxState(runbook, ts)                                                               AS s_latest_runbook,
    argMaxState(labels, ts)                                                                AS s_latest_labels,
    min(ts)                                                                                AS s_first_ts,
    max(ts)                                                                                AS s_last_ts
FROM alert_events
GROUP BY owner, scope, group_key
SETTINGS max_execution_time = 0;
