-- 000029_snmp_interface_lag.sql
--
-- Record which port-channel (LAG) each walked interface is a member of.
--
-- A device usually reports the flows of a port-channel member under
-- the port-channel's ifIndex, so the physical port an operator looks
-- for shows no flows and nothing said where they went. The SNMP
-- interface walk now reads membership (IEEE8023-LAG-MIB
-- dot3adAggPortAttachedAggID, else IF-MIB ifStackTable) and stores the
-- aggregate's ifIndex with each interface row.
--
--   0   not a member of a port-channel, or the device did not say:
--       every row written before this migration, devices that serve
--       neither table, and a walk whose membership column failed
--   N   the ifIndex of the port-channel this interface is a member of
--
-- Forward-only and idempotent. Existing rows read 0 until the next
-- walk of their device.
--
-- Rollout: the snmp binary of the release before this one inserts into
-- device_snmp_interfaces without naming columns, so from this ALTER
-- until that binary is replaced its walks fail to persist (14 values
-- for 15 columns; counted in
-- flowscope_snmp_walk_failures_total{stage="persist"}) and devices keep
-- showing their previous walk. Nothing stored is lost and the first
-- walk by the new binary repairs it. The Helm chart stops the old snmp
-- pod first (strategy Recreate), which keeps the window to its
-- shutdown; with the compose rollout script, deploy snmp straight
-- after init. The scheduler names its columns from this release on,
-- so a later column does not do this again.

ALTER TABLE device_snmp_interfaces
    ADD COLUMN IF NOT EXISTS lag_ifindex UInt32 DEFAULT 0;

ALTER TABLE device_snmp_interfaces_latest
    ADD COLUMN IF NOT EXISTS lag_ifindex UInt32 DEFAULT 0;

-- The view (000021) lists its columns, so it copies the new one only
-- once its query names it. The target table has the column by now, and
-- MODIFY QUERY swaps the query in one step: no walk is missed.
ALTER TABLE device_snmp_interfaces_latest_mv MODIFY QUERY
SELECT
    polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
    if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards,
    lag_ifindex
FROM device_snmp_interfaces;
