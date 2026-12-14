# FlowScope — Open Tasks

Living TODO list, ranked by priority. Done items are deleted on commit
per the note at the bottom of CLAUDE.md.

Last updated: 2026-12-14.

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

---

## Big rocks (Phase 4+)

- [ ] RBAC (read-only / admin / per-exporter-group)
- [ ] Multi-appliance federation (one query, multiple sites)
- [ ] GeoIP / IRR / threat-intel enrichment
- [ ] Capacity-planning reports (90-day interface trend → "this link
      will saturate in N weeks")
