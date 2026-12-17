# FlowScope — Open Tasks

Living TODO list, ranked by priority. Done items are deleted on commit
per the note at the bottom of CLAUDE.md.

Last updated: 2026-12-15.

> **Session label:** items prefixed with `[Session X]` are scoped to fit
> one focused work session. Pick one when you sit down — clear start,
> end, and PR shape. Detail blocks for each open session live below.

---

## P0 — production blockers, ship-gating

2. [ ] **Master key resolution via Azure Key Vault.** File-backed refs
       (`FLOWSCOPE_SNMP_KEY_REF=file:/run/secrets/snmp_master`) ship in
       compose today; the `kv:` resolver in `internal/secrets` still
       needs Workload Identity wiring and a values.yaml story. Until
       this lands, prod has no way to consume the SNMP master without
       baking it into a K8s Secret by hand.
3. [ ] **Prove the Helm chart on a cluster.** `deploy/helm/flowscope`
       now has templates for every service (Deployments, Services,
       PDBs for api/ingest, an HPA for api) and renders in CI, but the
       completed chart has not been smoke-tested. Remaining:
   - Run the kind smoke test in `deploy/helm/flowscope/README.md` and
     fix what it finds; then repeat on AKS with a real load balancer.
   - Check that an exporter stays on one ingest replica behind the
     UDP load balancer (template cache is per replica).
   - The `web` image is not built in CI, so there is nothing to pull.

## P1 — high value, concrete scope

8. [x] **Integration tests via testcontainers-go.** `internal/alerteng`
       has zero tests because they want a live ClickHouse. Today's unit
       tests don't touch a DB.
23. [ ] **Topology page + flow-path trace.** `GET /api/topology` serves
        the LLDP/CDP graph but no SPA page renders it (react-flow is
        not installed). Build the page, then a "Trace across devices"
        mode: for a 5-tuple or src/dst pair and time window, query
        every exporter that reported it (exporter, in/out ifindex,
        bytes), highlight those nodes and the links matching the
        in/out interfaces, ordered by chaining out-interface → LLDP
        neighbour → in-interface. Entry points: conversation row, flow
        drawer, interface drill. Design for: non-exporting hops shown
        as gaps, sFlow sampling missing small streams on some hops,
        NAT breaking the 5-tuple match, per-device (not summed) bytes.

## P2 — quality of life

10. [ ] Per-rule alert history view ("how often does `exporter_silent`
        fire for this device this week?").
11. [ ] Grouping key for incident correlation. Engine writes `group_key`
        on each event; api treats every alert as independent.
12. [ ] NetFlow v9 / IPFIX enterprise fields and options templates —
        decoded but skipped today.
13. [ ] Bulk import of credentials. CSV upload or `flowscope snmp import`
        CLI for fleets.
14. [ ] SNMP master key rotation. Today, rotating invalidates every
        blob. Need a `re-encrypt under new master` admin action.

## P3 — Phase 2/3 bets, multi-week

16. [ ] gNMI ingest (Phase 3 in VISION.md). Dial-in subscriptions,
        OpenConfig models, auto-promotion logic that retires SNMP
        polls when gNMI covers the same OIDs.
17. [ ] ClickHouse TTL → cold blob storage. Schema has 7-day delete TTL;
        need `TO VOLUME 'cold'` policy + ADLS / S3 storage policy.
18. [ ] 3-replica ClickHouse + Keeper coordination. Single-node today.
19. [ ] UDP load balancer fronting multiple ingest replicas. Architecture
        document describes the shape; compose only runs one.
20. [ ] SNMP v3 walk validation against a real lab. Crypto / store / API
        / UI all done; needs a real v3-only switch to confirm gosnmp's
        USM stack handshakes correctly.
22. [ ] Golden tests for alert rules. Depends on #8
        (testcontainers-go).

## HA track — single server → HA pair → AKS

Ordered; each step is useful on its own. Supersedes the one-liners in
#17–#19 above (kept for numbering). Measured on the test box
2026-12-15: `flows` 8.1 B/row on disk, `iface_counter_samples`
24.2 B/row, 13 devices ≈ 1,150 flow rows/s + 193 counter rows/s.

**Step 0 — make the single server safe (no HA yet)**

24. [ ] **Cap ClickHouse system logs.** The test box held 300 GiB of
        `system.text_log` / `query_log` / `trace_log` /
        `processors_profile_log` / `part_log` (no TTL, growing since
        May) against 12 GiB of FlowScope data. Cleared by hand on
        2026-12-15 (partitions before December dropped, 7-day TTL set
        with `ALTER TABLE … MODIFY TTL`); that fix lives only on that
        box and may not survive a ClickHouse restart or upgrade. Ship
        a `config.d` file in `deploy/clickhouse/` (compose,
        cloud-init, Helm) with a TTL per log table and `text_log` at
        warning level, so every install starts capped.
25. [ ] **Backups to a Storage Account.** Nothing backs up ClickHouse
        today. Nightly `BACKUP … TO AzureBlobStorage` (full weekly,
        incremental daily) of the config tables at minimum (devices,
        decisions, credentials, settings, alert rules, tokens), plus a
        tested restore runbook. The SNMP master key goes to Key Vault
        (P0 #2): losing the file loses every stored credential.
26. [ ] **Disk-full guard.** Alert rule + Overview indicator on
        ClickHouse free disk; today a full disk stops inserts with only
        `flowscope_batch_rows_dropped_total` to show for it.
27. [ ] **Compress `iface_counter_samples`.** 3:1 today and already
        larger than `flows`. Try `Delta`/`DoubleDelta` + ZSTD codecs on
        the counter and timestamp columns (migration + migration test).

41. [ ] **Settings → Storage page (possible, later).** An in-app
        view of the database so nobody needs SQL to see where the disk
        went. Today `store.QueryStorageHealth` reports only flow lag,
        row estimates and the flows TTL.
   - Disk: used / free per ClickHouse disk, days-until-full from the
     last 7 days of growth.
   - Per table (FlowScope and `system.*_log`): size on disk, rows,
     bytes/row, compression ratio, oldest and newest data, TTL,
     part count, growth per day.
   - Activity: running merges and mutations, failed inserts, slow
     queries from `query_log`.
   - Actions (admin, audited, in-app confirm dialog): purge a system
     log older than N days; set its TTL. Purging FlowScope tables
     stays with the retention settings, not a free-form button.
   - Feeds the disk-full alert in #26.

**Step 1 — code changes HA depends on**

28. [ ] **Multi-host DSN.** `store.parseDSN` takes one address
        (`internal/store/client.go`). Accept a host list so every
        service fails over between ClickHouse replicas.
29. [ ] **Replicated tables.** All 32 tables are `MergeTree` /
        `ReplacingMergeTree`. Decide: `Replicated` database engine vs
        explicit `ReplicatedMergeTree` + `ON CLUSTER` in migrations,
        and how the existing single node converts in place. Forward-
        only migration + migration test against a 2-replica + Keeper
        testcontainer.
30. [ ] **Leader lease under replication.** `internal/leaderlease` is
        a ClickHouse row; prove two `alert` replicas talking to
        different ClickHouse replicas never both hold it (quorum
        insert + sequential-consistency read, or move the lease to
        Keeper).
31. [ ] **`snmp` cannot run twice.** No lease; two replicas double-walk
        every device. Put it behind the same lease, or shard devices
        across replicas by hash.
32. [ ] **Ingest health across replicas.** `api` reads one
        `FLOWSCOPE_INGEST_HEALTH_URL`. With N ingest replicas it must
        fan out and sum (drop counters, template misses), or Overview
        under-reports loss. Check the same for any per-exporter
        aggregate held in ingest memory.
33. [ ] **Cold tier.** Storage policy `hot` (local SSD) → `cold`
        (Azure Blob) and `TTL … TO VOLUME 'cold'` ahead of the delete
        TTL; retention settings grow a "keep on fast disk for N days"
        field. (Was #17.)

**Step 2 — Medium build (HA pair on VMs)**

34. [ ] Compose/systemd bundle for 2 app+ClickHouse nodes + 1 small
        Keeper-only witness (Keeper needs 3 votes; 2 nodes cannot
        survive losing one). Bicep for the three VMs across zones.
35. [ ] Azure Standard LB: UDP 2055/4739/6343 with source-IP affinity
        (keeps v9/IPFIX templates on one replica) and health probe on
        ingest `:9100/healthz`; TCP 443 to the web/api pair.
36. [ ] Failover test: kill each node under synth load; record rows
        lost, alert duplicates, UI downtime. Upgrade runbook
        (one node at a time).

**Step 3 — AKS build**

37. [ ] Prove the chart on AKS (P0 #3), then add what it still
        lacks for HA: an Ingress, topology spread across zones, and a
        checked answer for ingest affinity behind the Azure LB (the
        chart has `externalTrafficPolicy: Local` and an optional
        `sessionAffinity: ClientIP`). `snmp` stays at one replica
        until #31.
38. [ ] ClickHouse on AKS: Altinity operator, 3 replicas + 3 Keeper
        on a dedicated tainted node pool, Premium SSD v2 PVCs, blob
        cold tier via Workload Identity. Or keep ClickHouse on VMs
        (`deploy/infra/clickhouse-vm.bicep` ×3). Decide and document.
39. [ ] Bicep/Terraform for the substrate: AKS, node pools, LB, Key
        Vault, Storage Account, private endpoints.
40. [ ] Load test at production shape (500+ devices) with `cmd/synth`
        before calling the sizing table in VISION.md §8.3 real — it
        has never been measured.

---

## Big rocks (Phase 4+)

- [ ] RBAC (read-only / admin / per-exporter-group)
- [ ] Multi-appliance federation (one query, multiple sites)
- [ ] GeoIP / IRR / threat-intel enrichment
- [ ] Capacity-planning reports (90-day interface trend → "this link
      will saturate in N weeks")
- [ ] **Syslog from devices** (requested 2026-12-15; nothing built).
      Needs a scope decision first: VISION.md lists "log aggregation /
      SIEM" as a non-goal, so this is device event context next to
      flows and counters (link flaps, BGP changes, config commits,
      reloads), not a log search product. Shape if it goes ahead:
  - Receiver in `ingest`: UDP 514 (and TCP for devices that need
    it), RFC 3164 + RFC 5424 parsers with golden-capture tests,
    sender keyed to the same exporter ID as its flows, ignored
    senders dropped at the listener like every other datagram.
  - One fan-out point and its own batcher into a `device_logs`
    table (short TTL, own retention setting); malformed and dropped
    messages counted and shown on Overview.
  - UI: a Logs tab on the device page and markers on interface /
    device charts; alert rules on severity or pattern.
  - Optional forward to the customer's SIEM so devices need only
    one syslog target.
  - Sizing unknown: measure messages/s per device on the test box
    before promising retention; a chatty or debugging device can
    out-write its flows.
