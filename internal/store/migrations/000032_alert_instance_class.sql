-- 000032_alert_instance_class.sql
--
-- Anomalies are tracked apart from alerts (issue #156). Whether a
-- rule's findings are alerts or anomalies is a property of its
-- template (internal/alertclass), and a rule instance may choose the
-- other one. This column holds that choice:
--
--   ''         the template's default (every row written before this
--              migration, and every row whose operator never chose)
--   'alert'    listed in the Alerts tab, counted there, notified
--   'anomaly'  listed under Flows -> Anomalies only, never notified
--
-- The default lives in code, not in the row, so a template whose
-- default changes in a later release moves every instance that never
-- chose. store.SQLAnomalyOwner is the one place that resolves it.
--
-- alert_rule_instances is a ReplacingMergeTree: an edit inserts the
-- whole row again and the newest updated_at wins. Every writer that
-- names its columns must therefore name class too, or the edit would
-- put it back to ''.
--
-- Forward-only and idempotent: ADD COLUMN IF NOT EXISTS is a no-op the
-- second time, and adding a column with a DEFAULT rewrites no data.

ALTER TABLE alert_rule_instances
    ADD COLUMN IF NOT EXISTS class LowCardinality(String) DEFAULT '';
