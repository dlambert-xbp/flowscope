# FlowScope — Enterprise Network Observability, Done Right

> *Written by an engineer who has paid the SolarWinds bill, fought NNMi licensing, lived through ScienceLogic upgrades, and watched Kentik invoices climb a comma every year. This is the tool the industry has owed itself for a decade.*

---

## 1. Vision

A self-hostable, Azure-native appliance that gives an enterprise network team **one pane of glass** for everything that matters:

- **Flow** — NetFlow v5, NetFlow v9, IPFIX, sFlow v5
- **State & inventory** — SNMP v2c/v3 (on-demand, not blanket polling)
- **Streaming telemetry** — gNMI dial-in / dial-out, OpenConfig models
- **Synthetic correlation** — BGP session state, interface up/down, capacity headroom

The product is organised around two jobs an operator actually has:

- **Flows — "where is the traffic going, and why?"** Find and follow *any* flow, enriched with hostnames, countries, ASNs, owners, applications and your own site tags, and dig into it with graphing at least as deep as the best dedicated flow tools.
- **Monitoring — "is every device healthy, and what is about to break?"** Everything about a device — SNMP, gNMI streaming telemetry, sFlow counters, BGP, LLDP — in one place, with baselines and topology-aware alerting that say something meaningful instead of the threshold noise of a traditional NMS.

Both share one device inventory, one alert engine and one graphing language, so a saturated interface in Monitoring is one click from *who* is saturating it in Flows.

It must be:

- **Polished** — looks and feels like a product, not a homelab project
- **Stable** — runs for months untouched; survives device floods, malformed packets, slow disks, node failures
- **Pollerless by default** — receivers, not interrogators. SNMP is a fallback, not a workhorse.
- **Self-hostable** — runs in the customer's Azure tenant. No SaaS dependency, no per-flow billing, no agents on devices, no flow data ever leaves the customer's environment.
- **Highly available** — UDP load balancer fronting stateless ingest replicas; storage tier replicated. Single-node failures cause no data loss and no operator action.
- **Operable by a small team** — managed via Bicep/Terraform, upgrades via versioned container images, observability of the observer is built in.

This is a deliberate rejection of the current enterprise norm: six disparate tools, three license servers, a Java console from 2011, and a quarterly invoice that funds someone else's yacht.

---

## 2. Why this exists

Current commercial offerings each fail in at least one of these ways:

| Tool class | Failure mode |
|---|---|
| Legacy NMS (SolarWinds Orion, NNMi, WhatsUp) | Poll-every-5-minutes mindset, Windows-only stacks, plugin sprawl, eight-figure refresh cycles |
| Flow analyzers (Plixer, ManageEngine NetFlow Analyzer) | Per-exporter licensing, slow drilldowns, dated UI |
| SaaS observability (Kentik, ThousandEyes, Auvik) | Requires shipping flow off-prem, recurring cost scales with traffic, opaque retention |
| Open source (LibreNMS, ntopng, Akvorado, Elastiflow) | Each does one slice well; integrating four of them is a part-time job |

FlowScope's job is to deliver **80% of all four categories** in one cohesive product, with the remaining 20% being intentional scope discipline (e.g., we will not become a SIEM, we will not do APM).

---

## 3. Architectural pillars

### 3.1 Pollerless-first

The platform is **receiver-shaped**:

- Flow exporters push to us (UDP 2055 / 6343 / 4739)
- gNMI dial-in subscriptions stream changes once subscribed
- sFlow counter samples replace SNMP for interface throughput on capable hardware

SNMP is reserved for:

- Initial device discovery / inventory (sysDescr, ifTable, lldpRemTable)
- Filling gaps where streaming telemetry is unavailable
- Triggered, on-demand walks (e.g., "user opened device page → fetch live ARP table")

We never run a fleet-wide 5-minute SNMP poll. That model is why every legacy NMS feels slow — they are perpetually one cycle behind reality, and they bury switches under getbulk traffic.

### 3.2 Stack and modular service shape

The product is one cohesive system delivered as a small set of components, each with a single responsibility:

| Component | Language / runtime | Role |
|---|---|---|
| `ingest` | Go 1.23+ | Stateless UDP receivers (NetFlow v5/v9, IPFIX, sFlow v5). Decode → canonical record → write path. |
| `api` | Go 1.23+ | HTTP/JSON REST + WebSocket for live streams. Reads ClickHouse + in-memory hot state. |
| `alert` | Go 1.23+ | Rule evaluation, notification fan-out (webhook/email/syslog), dedup + grouping. |
| `snmp` | Go 1.23+ | On-demand walks via gosnmp (v2c/v3). Encrypted credential store. |
| `gnmi` | Go 1.23+ | Dial-in/dial-out subscriptions via openconfig/gnmic. |
| `web` | TypeScript / React 19 / Vite | Single-page application, design system, all dashboards. |
| `clickhouse` | ClickHouse | Warm + cold storage, queryable as one logical table via TTL tiering. |

The Go backend is one repo, multiple packages. Components run as separate processes only where the operational model demands it (ingest replicas behind a UDP LB; API replicas behind an HTTP LB). Internal interfaces are stable Go interfaces, not network RPC, so refactoring across module boundaries is cheap.

The reasoning is operational: we are no longer pretending one engineer with vim is the maintenance model. The product must be maintainable by a small team with proper CI, typed contracts, and tests.

### 3.3 Storage tiering

Two physical tiers, one logical view:

| Tier | Store | Retention | Purpose |
|---|---|---|---|
| **Hot** | In-process ring (Go channel-fed deque, ~5k entries per ingest replica) | seconds | Sub-second live views before ClickHouse commits land |
| **Warm + Cold** | ClickHouse with TTL policies — `flows`, `iface_counter_samples`, `events` | 7 days local SSD → 90+ days S3/ADLS via TTL move | Historical drilldown, forensics, per-flow investigation |
| **Rollups** | ClickHouse materialized views into `SummingMergeTree` tables, 1-minute and 1-hour grain, keyed by the common dimensions (exporter, interface, src/dst, port/proto, country, ASN, tags) | 30–90+ days (hours grain: 13 months) | Every dashboard, top-N, Sankey, map and trend chart |

ClickHouse handles the warm/cold split transparently via partition TTL clauses: hot partitions live on premium SSD, age out to blob storage, all queryable as one table. No external mover, no Parquet rotation logic, no DuckDB swap.

**Dashboards read rollups, investigations read raw.** A chart that re-aggregates days of raw flows every few seconds is how a flow tool becomes slow; the rollup tables make any graph over any window a small read. Raw flows are reserved for drill-down to individual records, where the window is already narrow.

**Key invariant:** sFlow / gNMI counter samples are *authoritative* for interface throughput. Flow-derived totals are estimates. Anywhere the UI shows a rate, it prefers counter-sample diffs and falls back to flow buckets, labeling the source explicitly (`counters` | `gnmi` | `flows`).

### 3.4 Concurrency and HA model

- Each `ingest` replica owns its UDP listeners. A UDP load balancer (Azure Standard LB) fronts replicas with 5-tuple hashing so a given exporter consistently lands on one replica — keeps NetFlow v9 template state local to that replica.
- Within a replica: one goroutine per listener, fan-in via buffered channels into a worker pool of parsers, single canonical write path (`record.Emit`) into the hot ring and the ClickHouse batch writer.
- ClickHouse is run in a 3-node replicated configuration (or managed via ClickHouse Cloud / Altinity on Azure). Ingest replicas write through the cluster; failures of any single node are transparent.
- `api` replicas are stateless; they hold no local state beyond a brief query cache. Scale horizontally behind an HTTP LB.
- `alert` runs as a singleton with leader election (ClickHouse Keeper or a small lease in the same store). Rules evaluate on a single replica at a time to avoid duplicate notifications.

No shared mutable global outside of explicitly synchronized stores. New state crosses goroutines via channels or a `sync.RWMutex`-guarded struct, with a comment justifying it. Race detector is on for every CI run.

---

## 4. Data ingestion in detail

### 4.1 Flow

- **NetFlow v5** — fixed format, simplest path
- **NetFlow v9 / IPFIX** — template-driven; templates cached per `(exporter, source_id, template_id)` per ingest replica. Unknown fields are skipped by declared length, never guessed.
- **sFlow v5** — flow samples decoded from the raw packet header (Ethernet → VLAN → IPv4/IPv6 → TCP/UDP). Counter samples are the throughput backbone.

We extend `goflow2` parsers as a base; every parsed record funnels into a single `record.Emit` fan-out so there is exactly one place to instrument, rate-limit, or extend.

**Volumes must be true.** Sampled sources (sFlow, sampled NetFlow/IPFIX) are scaled by their sampling rate at ingest, and the rate is stored with the record. A flow tool whose byte counts are off by the sampling ratio cannot be trusted for anything else.

### 4.2 SNMP

- v2c and v3 supported via `gosnmp/gosnmp`
- v3 passphrases encrypted at rest with AES-256-GCM, key derived via HKDF-SHA256 from a master key sourced from Azure Key Vault (via Managed Identity) at startup
- Per-device polling cadence stored in the binding, not hard-coded
- Failures bypass the interval so flapping devices retry on the next scheduler tick
- In-flight walks are de-duplicated so a slow device cannot stack work
- Mock client behind a build tag for dev without a lab

### 4.3 gNMI

- Dial-in subscriptions to `/interfaces/interface/state/counters`, `/network-instances/.../bgp/.../state`, `/components/component/state`
- TLS with cert-based auth; credentials live in the same encrypted store as SNMP v3
- Falls back to SNMP automatically if a device does not advertise gNMI
- Dial-out collector for vendors that prefer push-from-device

**The fleet is multi-vendor.** Arista EOS is the majority and the first gNMI target; Cisco (IOS-XR / NX-OS / IOS-XE, where gNMI is available) follows. Check Point and other platforms without usable streaming telemetry stay on SNMP, with vendor-specific health MIBs where the standard ones fall short. A device is never second-class in the UI because of how its data arrives — the source is a label on the chart, not a different screen.

### 4.4 BGP state

Two acquisition paths, in preference order:

1. gNMI subscription to OpenConfig BGP neighbor state (instant, push)
2. SNMP `bgpPeerTable` walk on demand (compatibility)

Up/down transitions feed the alert engine.

### 4.5 Enrichment

Enrichment happens **once, at ingest**, and is stored on the record — never computed per page view in the browser. That is what makes "every flow to Germany" or "everything owned by AS16509" an instant filter instead of a scan.

| Enrichment | Source | Stored as |
|---|---|---|
| Country / city (src + dst) | Offline GeoIP database file — **DB-IP Lite** (free, no account; CC BY 4.0, so the UI carries an attribution), refreshed monthly. MaxMind GeoLite2 or a commercial database are drop-in alternatives. | Columns on the flow and in rollups |
| ASN + organisation (src + dst) | Offline ASN database file; BGP-learned origin AS where available | Columns on the flow and in rollups |
| Site / zone tags | Operator-defined subnet → tag mappings (Settings) | Columns on the flow and in rollups |
| Application (src + dst) | Application catalog: operator-defined applications, then published provider IP ranges, then ASN (see *Application identification* below) | Columns on the flow and in rollups |
| Exporter + interface names | Device inventory (SNMP / gNMI) | Joined at query time from a dictionary |
| Hostnames | In priority order: operator-maintained IP / subnet → name mappings (edited in Settings, bulk CSV import); device inventory (sysName and interface addresses of every polled device); optional IPAM / DHCP export import; reverse DNS last, best-effort | ClickHouse dictionary; searchable (`*.amazonaws.com`, `*-sql-*`) |

**Most internal addresses have no PTR records**, so reverse DNS cannot be the primary hostname source for internal traffic — it is a bonus for the addresses that do resolve (mostly public ones). The names that matter for troubleshooting come from what the organisation already knows: its devices, its subnets and its address management. Every hostname shown in the UI says where it came from.

Rules:

- **No flow-time network calls.** GeoIP/ASN are local files; rDNS runs asynchronously off the hot path and never blocks ingest.
- **No data leaves the tenant.** Database files are pulled in; nothing about the customer's traffic is sent out to look anything up.
- Every enrichment miss or resolver failure increments a counter, like every other failure.

#### Application identification

Flow records carry addresses, ports and protocols — no hostnames, no URLs, no TLS server names. FlowScope therefore identifies an application by **who owns the address**, never by inspecting traffic, and says so in the UI.

One **application catalog** holds built-in and operator-defined entries. Each entry has a name, a category, a logo and match rules. At ingest each side of a flow is matched in this order, most specific first, and the result is stored as `src_app` / `dst_app`:

1. **Operator-defined applications** — a subnet, optionally narrowed by protocol and port (`10.40.8.0/24` tcp/1433 → "Payroll DB"). Edited in Settings, with bulk CSV import. These always win.
2. **Published provider ranges** — the address lists that AWS, Azure, Google Cloud, Microsoft 365, Cloudflare, GitHub, Zoom and others publish, including the per-service and per-region breakdown where the provider gives one.
3. **ASN** — the organisation that originates the address (AS2906 → Netflix), from the same offline ASN database as above.

Every label records which of the three produced it, and the UI shows that on hover — the same rule as hostnames.

**What this cannot do, and the UI must not pretend otherwise:**

- Services that share address space are not separable. YouTube is labelled "Google (incl. YouTube)", not "YouTube".
- Traffic served from caches inside ISP networks, or from a CDN, is labelled as the ISP or the CDN — not as the service behind it. Netflix is only partly visible for this reason.
- A provider range says whose cloud it is, not whose workload. "AWS · EC2 · us-east-1" is the honest label for a third party's site hosted there.

Exporter-supplied application IDs (Cisco NBAR2 over IPFIX) are a later, optional source for exporters that send them; nothing depends on them, because most of the fleet does not.

**Range data.** Provider range files ship with each release, so identification works with no outbound access. Refreshing them between releases is opt-in — a scheduled download from the providers' own URLs, or a manual file upload — and is the only network traffic involved; nothing about the customer's traffic is sent anywhere. A stale or failed refresh is counted and shown in FlowScope's own health view.

**Logos.** Built-in logos are bundled in the web application as SVG; the browser never fetches a logo from an external service, because that request would reveal which applications the customer talks to. Operators can upload a logo (SVG or PNG, size-capped, SVG sanitised) for any application, built-in or their own. An application without a logo gets a coloured monogram tile, so the catalog never looks half-finished. Brand logos are trademarks: each bundled logo is checked against its owner's usage terms before it ships, and a brand that does not permit it gets the monogram.

---

## 5. UI — the part nobody else gets right

The web UI is a React 19 + TypeScript application built with Vite. It uses Tailwind, shadcn/ui primitives, TanStack Query for data, Recharts for time-series, and react-flow for topology. The API contract is typed end-to-end (OpenAPI spec → generated TS client) so the frontend cannot drift from the backend silently.

All dashboards must:

- Update local UI state on click *before* the network request resolves — never let a 200ms fetch make the dashboard feel broken.
- Use in-app modals — never `window.prompt/confirm/alert`.
- Survive empty data (zero exporters, zero flows) with no console exceptions.
- Meet WCAG 2.2 AA on color contrast, focus order, keyboard navigation.

### 5.1 Workspaces

The top-level navigation is four tabs:

| Tab | Question it answers |
|---|---|
| **Flows** | Where is the traffic going, who is sending it, and why? |
| **Monitoring** | Is every device and link healthy, and what is about to break? |
| **Alerts** | What needs a human right now? |
| **Settings** | Configuration, credentials, enrichment, access. |

There is no separate "Overview" tab. The fleet-health summary is the **home page of Monitoring**, and FlowScope's own health (receivers, storage, enrichment) is a view inside it.

**Refresh discipline.** Live panels opt in to a refresh cadence that matches their data (headline numbers ~2 s, aggregates and charts 5–10 s). Investigation views, flow detail and every configuration screen never auto-refresh — they change when the user acts or when the data they edited is saved. An in-progress edit is never overwritten by a background refresh. Polling is the fallback; a WebSocket push stream replaces it for live panels.

### 5.2 Flows — "find it, follow it, explain it"

**Explore.** A dashboard of top-N panels — talkers, conversations, services, protocols, countries, ASNs, applications (with logos), interfaces, site/zone tags — every one rendered from rollups and every row clickable.

**Filter in place.** Clicking any value offers *filter to* or *exclude*; filter chips at the top hold the active set and the URL holds the whole view, so every view is shareable and deep-linkable, and the matching flows download as CSV. Filters work on enriched fields: hostname patterns, country, ASN/organisation, application, tags, exporter and interface by name.

**Investigate any flow.** From any row, open the conversation: both directions, over time, with bytes/packets/flows timelines, TCP-flag mix, the exporters and interfaces it traversed, src/dst enrichment (hostname, country, ASN, owner, application, tags) and a comparison against the previous period. Saved searches let an operator come back to "that flow" tomorrow.

**Graphing.** The bar is the best dedicated flow-analytics tools, delivered with FlowScope's own design language:

- Group by *any* dimension, split by a second, stacked or overlaid over time
- Sankey views of src → dst → service (or any three dimensions)
- A world map of traffic by country, in and out
- Top-N tables with inline trend sparklines
- Compare with the previous period (yesterday / last week) on any chart
- Brush-to-zoom on time; click-to-filter on every mark

**Live tail** of incoming flows, honouring the active filters.

### 5.3 Monitoring — "everything about every device"

**Fleet home.** Health at a glance: devices up/down/degraded, the busiest and most error-prone interfaces, BGP sessions not Established, devices whose telemetry has gone quiet, open alerts — plus FlowScope's own pipeline health.

**Interfaces, fleet-wide.** One sortable view across every device: utilization in/out, errors, discards, flaps, with each rate labelled by source (`gnmi` | `counters` | `flows`). Click an interface for its timeseries *and the flows traversing it*.

**Device detail.** Summary (model, software, serial, uptime, location), interfaces, health (CPU, memory, temperature, fans, PSUs), neighbors (LLDP/CDP), BGP, the device's flows, and on-demand live panels (ARP, MAC, routes — fetched only when opened).

**Topology.** The LLDP/CDP graph with link utilization and alert state overlaid.

**Meaningful, not noisy.** What a traditional NMS doesn't do:

- **Streaming first.** gNMI at ~10 s resolution where devices support it, so bursts are not averaged away by a 5-minute poll.
- **Baselines, not just thresholds.** "Unusual for this interface at this hour of the week" alongside the classic static limits.
- **Topology-aware alerting.** A core link or upstream failure produces one root-cause incident, not one alert per downstream device.
- **Flows + device data together.** A saturated link shows who is saturating it, without a second product.
- **Capacity forecasting.** Trend-based "this uplink reaches 80% in ~6 weeks".

### 5.4 Alerts tab

- Open / acknowledged / closed views, flow and device alerts in one inbox
- Per-alert timeline with the underlying samples that triggered it
- Acknowledge / close from the list *and* the detail view, attributed to the signed-in user
- Acknowledgement notes, assignee
- Webhook delivery log per alert (for proving PagerDuty / Slack actually fired)
- Runbook field rendered as markdown

---

## 6. Alerting

A small, opinionated rule engine. **No DSL, no YAML inheritance hierarchy**, no Grafana-style alert manager labyrinth. Rules are JSON objects with five fields: `metric`, `scope`, `condition`, `for`, `severity`.

Built-in rule types:

- **Interface up/down** — oper_status transitions, with debounce (`for: 30s`)
- **Interface utilization** — > X% of ifSpeed for Y duration
- **Errors / discards** — rate-of-change thresholds, not absolute (counters reset on reboot)
- **Exporter silence** — nothing received from an exporter (flow records, sFlow counter samples or NetFlow/IPFIX datagrams) for N seconds; an exporter gone longer than a week (configurable) is treated as decommissioned
- **BGP neighbor state change** — Established → anything else
- **Device unreachable** — gNMI subscription dropped *and* SNMP ping fails
- **Flow anomaly** — top-talker delta vs. trailing 7-day baseline (evaluated on its own slower interval; reads rollups once they exist)

Notification channels:

- Webhook (Slack, Teams, PagerDuty, Opsgenie via their respective inbound formats)
- Email (SMTP relay only, no built-in MTA)
- Syslog (so the existing SIEM can ingest)

**Alert hygiene is a feature.** Every alert has:

- A *runbook* field (markdown, rendered in the alert detail)
- An auto-close condition (so flapping interfaces do not leave 4,000 stale alerts)
- A grouping key so 200 BGP neighbors going down with one upstream are *one* incident

The `alert` service runs as a singleton via leader election. Rule evaluation is idempotent so a fail-over does not double-fire notifications.

---

## 7. Authentication & multi-tenancy

- **Phase 1**: API token via `X-Auth-Token` header, constant-time comparison; static SPA shell ungated, browser prompts on first 401 and caches in `sessionStorage`. Backend reads token from Key Vault.
- **Phase 2**: OIDC (Entra ID first) for SSO. Layered alongside the token — token remains for machine clients (CI, scripted exports).
- **Phase 3**: Read-only / admin / per-exporter-group RBAC, claims-driven from OIDC.
- TLS is **always** terminated at a reverse proxy (Azure Application Gateway, nginx, or Caddy in front of the cluster). FlowScope does not ship its own TLS stack — operating one well is a full-time job.

---

## 8. Deployment in Azure

### 8.1 Reference architecture

```
                ┌──────────────────────────────────┐
   Exporters ──▶│  Azure Standard LB (UDP, 5-tuple)│
                └──────┬─────────────────┬─────────┘
                       ▼                 ▼
                ┌──────────────┐   ┌──────────────┐
                │ ingest       │   │ ingest       │   stateless Go
                │ (replica 1)  │   │ (replica 2)  │   2+ replicas
                └──────┬───────┘   └──────┬───────┘
                       └─────┬───────────┘
                             ▼
                ┌──────────────────────────────────┐
                │ ClickHouse cluster (3 replicas)  │   replicated, TTL-tiered
                │ + ClickHouse Keeper              │   warm SSD → cold blob
                └──────┬───────────────────────────┘
                       ▼
                ┌──────────────┐  ┌──────────────┐  ┌──────────────┐
                │ api          │  │ alert        │  │ snmp / gnmi  │
                │ (replica N)  │  │ (singleton)  │  │ (replica N)  │
                └──────┬───────┘  └──────────────┘  └──────────────┘
                       ▼
                ┌──────────────────────────────────┐
                │ Azure App Gateway (TLS, OIDC)    │
                └──────┬───────────────────────────┘
                       ▼
                ┌──────────────────────────────────┐
                │ React SPA (static, served by api │
                │  or hosted on Azure Static Web)  │
                └──────────────────────────────────┘
```

### 8.2 Hosting

- **AKS** is the canonical deployment target. Helm chart published per release; values file is the customer's only configuration surface.
- **Azure Container Apps** is supported for smaller deployments (≤25k fps) where AKS is overkill.
- ClickHouse: managed (ClickHouse Cloud, Altinity) is the default recommendation. Self-hosted on Azure VMs / AKS StatefulSet is supported and documented.
- Cold blob storage: Azure Blob (or ADLS Gen2) lifecycle-managed by ClickHouse TTL policies.
- Identity: Workload Identity for pod-to-Key-Vault, no static secrets in env vars or files.

### 8.3 Sizing reference

| Scale | Ingest replicas | ClickHouse | api replicas |
|---|---|---|---|
| ≤ 10k fps | 2 × 2 vCPU / 4 GiB | 3 × 4 vCPU / 16 GiB / 1 TB SSD | 2 × 1 vCPU |
| ≤ 50k fps | 2 × 4 vCPU / 8 GiB | 3 × 8 vCPU / 32 GiB / 2 TB SSD | 3 × 2 vCPU |
| ≤ 200k fps | 4 × 8 vCPU / 16 GiB | 3 × 16 vCPU / 64 GiB / 4 TB SSD | 4 × 4 vCPU |

Cold tier sized to retention target; ClickHouse compression typically yields 10:1 on flow data.

### 8.4 Upgrades

- Helm upgrade with a new chart version. Deployments use rolling strategies; a single-replica restart never drops more than the kernel UDP buffer of one node.
- ClickHouse schema migrations are forward-only, idempotent, and run by a one-shot init container before the new version's pods receive traffic.
- No external migration tool, no Alembic, no DBA in the loop.

### 8.5 Observability of the observer

- Prometheus `/metrics` on every Go service (receiver counters, parser errors, ClickHouse insert lag, alert engine evaluation time)
- The Overview tab consumes the same metrics for human-facing self-monitoring
- Optional: ship metrics to Azure Monitor via the Azure Monitor agent if the customer is already standardized on it
- Structured JSON logs at `info` by default, `debug` togglable per service via runtime env

---

## 9. What we will deliberately *not* build

Saying no is half of staying polished.

- ❌ Application performance monitoring (APM) — Datadog/New Relic territory
- ❌ Log aggregation / SIEM — Splunk/Sentinel territory
- ❌ Configuration management — Ansible/NSO territory
- ❌ A custom query DSL — ClickHouse SQL is exposed for power users; clickable filters for everyone else
- ❌ A mobile app — the web UI is responsive; a native app is a tax on the maintainer
- ❌ Plugins / marketplace — the entire reason commercial NMS tools rot. We ship features in core or not at all.

Multi-region active/active federation is in scope (Phase 4) — we accepted that "solid product" includes serving MSPs and multi-site enterprises.

---

## 10. Roadmap

### Where we are (December 2026)

Delivered and running in production on a single appliance: sFlow v5 / NetFlow v5 / v9 / IPFIX ingest, ClickHouse storage, the REST api, SNMP v2c/v3 with an encrypted credential store, device inventory and health, LLDP topology, BGP peers via SNMP, the alert engine with webhooks, API tokens and OIDC, and a Helm chart.

Not yet built, despite being described above: the gNMI service, a live tail fed from the ingest hot ring (the WebSocket push stream exists for the Overview and the live tail, read from ClickHouse), the OpenAPI spec and generated TS client, rollup tables, sampling-rate scaling for NetFlow / IPFIX (sFlow is scaled), and enrichment beyond on-demand rDNS.

**Priority (decided December 2026): stabilise first, then Monitoring, then Flows.** Monitoring rides mostly on counters and device telemetry, which are already authoritative, so it does not have to wait for the flow-side rollups and enrichment.

### Phase 1 — *Stabilise* (in progress)
- Alert rules declare their own evaluation interval; expensive rules (7-day baselines) stop running back-to-back and starving ClickHouse
- SNMP exporter discovery stops re-scanning a day of raw flows on every tick
- UI refresh discipline (§5.1): no global 2 s polling; settings edits are never overwritten; rDNS is not re-requested every refresh
- Fix broken health endpoints and OIDC routing; every panel shows errors instead of looking empty
- No silent failures: UDP buffer drops, failed batch inserts, dead listeners counted and shown
- Security baseline: API auth on, ClickHouse credentials locked down, TLS at the edge, management ports firewalled
- Reproducible builds and a repeatable deploy of the appliance; CI gates actually running (lint, race tests, integration tests, e2e)

### Phase 2 — *Monitoring workspace + streaming telemetry*
- Monitoring home (replaces Overview), fleet-wide interfaces, device detail, topology overlays (§5.3)
- Multi-vendor health: Arista, Cisco, Check Point and the rest of the fleet via SNMP, with vendor MIBs where needed (§4.3)
- gNMI dial-in for Arista first, then Cisco; dial-out; auto-promotion from SNMP when gNMI is available
- Baselines and topology-aware root-cause grouping in the alert engine
- Capacity forecasting

### Phase 3 — *Numbers you can trust (flows)*
- Sampling-rate scaling for sampled sources (sFlow done; NetFlow v5 header interval and v9 / IPFIX sampler options still to do)
- 1-minute / 1-hour rollup tables; dashboards read rollups (§3.3)
- Timestamp sanity (clamp and count exporter clock skew)
- Retention settings that match the TTLs actually applied

### Phase 4 — *Enrichment*
- GeoIP + ASN at ingest from DB-IP Lite (§4.5)
- Hostname dictionary: operator mappings + CSV import, device inventory, optional IPAM import, rDNS best-effort
- Operator-defined subnet → site / zone tags
- Application identification: catalog of built-in + operator-defined applications with logos, matched by operator rules → provider ranges → ASN (§4.5)
- Device and interface names everywhere an ID appears today

### Phase 5 — *Flows workspace*
- Explore / filter-in-place / investigate-any-flow / saved searches (§5.2)
- Graphing: any-dimension group-by, Sankey, world map, compare-to-previous-period, sparklines, brush-to-zoom
- WebSocket live stream for live panels and live tail
- OpenAPI spec + generated TS client, contract-tested in CI

### Phase 6 — *Scale and federation*
- Multi-node ClickHouse, multiple ingest replicas behind the UDP LB, cold tier to blob storage
- RBAC: read-only / admin / per-exporter-group, claims-driven from OIDC
- Multi-appliance federation — one query, multiple sites
- Threat-intel enrichment (file-based), compliance archival export

---

## 11. Operating principles

These are non-negotiable, learned-the-hard-way rules:

1. **99% confidence before changing anything.** If a change is not provably correct and complete, document the doubts and let the operator decide. A confident plan with caveats beats a guess that compiles.
2. **Render on state change.** Click handlers update local React state and trigger render *before* fetches resolve. A dashboard that feels broken for 200ms is a dashboard the user does not trust.
3. **Counter samples win.** When sFlow/gNMI counters and flow-derived rates disagree, counters are truth. The UI labels the source so the operator never wonders.
4. **One fan-out point per data type.** All flows go through `record.Emit`. All SNMP requests go through the worker pool. All alerts evaluate in one place. New features extend these, they do not bypass them.
5. **Logs over metrics over traces** — in that priority order for the maintainer's debugging needs. We instrument what helps a human at 2 AM.
6. **No silent failures.** A dropped UDP packet, a malformed template, a failed SNMP poll — every one increments a counter visible on the Overview tab and on `/metrics`. You cannot fix what you cannot see.
7. **Typed contracts at every boundary.** Go interfaces internally; OpenAPI-generated TS client between api and web. The compiler catches drift, not the customer.
8. **Tests gate merges.** Golden packet captures for every parser version, race-detector on every CI run, Playwright e2e for the critical user journeys. "Stable, runs for months" is enforced by automation, not hope.
9. **Deployable infrastructure-as-code.** Bicep or Terraform module published per release. The customer's only manual step is `helm install` with a values file.

---

## 12. The bottom line

This is a tool built by someone who has had to explain to a CFO why the network monitoring renewal is six figures, while the actual signal — *"is the network up, and where is the traffic going?"* — could fit in a small Azure cluster.

FlowScope's promise is simple:

> **One product. One UI. Live, historical, alerting. No agents. No per-flow license. No quarterly invoice. No yacht.**

If we hold the line on scope, polish, and the architecture above, this is the tool the industry has owed itself since the day NetFlow shipped.
