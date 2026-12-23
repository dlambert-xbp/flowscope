# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

This document is the developer-facing companion to [VISION.md](VISION.md). VISION.md describes *what* the product is and *why*; this file describes *how* the codebase is laid out and the rules for changing it.

## Stack at a glance

- **Backend services**: Go 1.26+ — `ingest`, `api`, `alert`, `snmp`, plus the one-shot `init` job and the `synth` traffic generator. `gnmi` is planned (VISION.md Phase 3) and not in the tree yet. One module, multiple internal packages, multiple binaries built from `cmd/<service>/main.go`.
- **Frontend**: React 19 + TypeScript + Vite. Tailwind + TanStack Query + uPlot. Lives in `web/`.
- **Storage**: ClickHouse (warm + cold via TTL tiering). In-process Go ring buffer per ingest replica for sub-second hot views.
- **Deployment**: Helm chart targeting AKS or Azure Container Apps, and a docker compose stack for single-host installs. Bicep for the Azure substrate — today that is the ClickHouse VM only (`deploy/infra/`).
- **Auth**: API token via `X-Auth-Token` (Phase 1) → OIDC/Entra ID (Phase 2). Master keys read from Azure Key Vault via Workload Identity, never from env vars in prod.

## Repository layout

```
.
├── cmd/                          # Service entrypoints (one main.go per binary)
│   ├── ingest/
│   ├── api/
│   ├── alert/
│   ├── snmp/
│   ├── init/                     # One-shot job: schema migrations + retention TTLs
│   └── synth/                    # Synthetic NetFlow v5 / sFlow v5 / syslog generator (dev only, no image)
├── internal/                     # Shared Go packages, not importable externally
│   ├── record/                   # Canonical flow record + Emit fan-out, hot ring
│   ├── netflow/                  # v5/v9/IPFIX parsers, template cache
│   ├── sflow/                    # sFlow v5 parser (flow + counter samples)
│   ├── syslogx/                  # Device syslog: RFC 3164 / 5424 parsers, per-sender rate limiter, log Emit fan-out
│   ├── seqtrack/                 # Per-exporter datagram sequence tracking (ingest loss)
│   ├── store/                    # ClickHouse client, schema migrations, batchers, queries
│   ├── settings/                 # Typed accessors for the settings tables
│   ├── snmpx/                    # gosnmp wrapper, scheduler, encrypted credential store
│   ├── alerteng/                 # Rule evaluation, templates and instances
│   ├── alertclass/               # Alert or anomaly: each template's default class
│   ├── notifier/                 # Webhook dispatcher and formatters
│   ├── leaderlease/              # ClickHouse-backed leader lease used by alert
│   ├── authz/                    # X-Auth-Token / session middleware
│   ├── oidc/                     # OIDC auth-code + PKCE login
│   ├── ssopolicy/                # Who may sign in through OIDC, and with which scope
│   ├── sessionsign/              # Signed session cookies
│   ├── audit/                    # Append-only audit ledger (audit_events)
│   ├── rdns/                     # Cached reverse-DNS resolver
│   ├── services/                 # (proto, port) → service name lookup
│   ├── secrets/                  # Key Vault / file / env loader, single interface
│   └── obs/                      # Prometheus metrics, health, /metrics server
├── web/                          # React SPA (Vite project)
│   ├── src/                      # src/api.ts is the hand-written API client
│   ├── playwright/               # Playwright specs
│   ├── package.json
│   └── vite.config.ts
├── deploy/
│   ├── helm/flowscope/           # Helm chart
│   ├── compose/                  # Rollout script for compose installs
│   ├── ci/                       # Compose override used by the Playwright CI job
│   ├── clickhouse/               # ClickHouse user config mounted by compose
│   └── infra/                    # Bicep + cloud-init for the ClickHouse VM
├── test/
│   └── integration/              # Shared helpers for integration-tagged tests (testcontainers ClickHouse)
├── docker-compose.yml
├── Makefile                      # help, bootstrap-secrets
└── go.mod
```

Not in the tree yet: `cmd/gnmi/` and `internal/gnmix/` (gNMI ingest, planned), a TS client generated from `api/openapi.yaml` (issue #80), and `test/golden/` (no captured pcaps; parser tests build their packets in code, next to the parser in `internal/netflow/*_test.go` and `internal/sflow/parse_test.go`). Integration tests sit next to the package under test in `*_integration_test.go` files behind the `integration` build tag.

## Commands

```bash
# Backend
go build ./...                              # Compile all binaries
go test -race ./...                         # Unit tests with race detector (required before merge)
go test -race -tags=integration ./...       # Integration tests (start ClickHouse in Docker via testcontainers)
golangci-lint run                           # Lint
go run ./cmd/ingest                         # Run ingest locally
FLOWSCOPE_AUTH_MODE=open go run ./cmd/api   # Run api locally (default mode "required" exits with no credential source)

# Frontend
cd web && npm install
cd web && npm run dev                       # Vite dev server with HMR
cd web && npm run build                     # tsc --noEmit, then the production bundle
cd web && npm run typecheck                 # tsc --noEmit
cd web && npm run lint                      # tsc --noEmit (same check today)
cd web && npm run test                      # Vitest unit tests (src/**/*.test.ts[x])
cd web && npm run e2e:install               # First-time: Playwright Chromium
cd web && npm run e2e                       # Playwright (requires the compose stack running)

# Local stack via docker compose (ClickHouse + all services)
make bootstrap-secrets                      # First-time: creates ./secrets/snmp_master
docker compose up --build

# Helm chart smoke test
helm lint deploy/helm/flowscope
helm template deploy/helm/flowscope > /tmp/rendered.yaml

# Synthetic traffic (no `--` before the flags: Go's flag parsing stops at it and synth runs on its defaults)
go run ./cmd/synth --target 127.0.0.1:2055 --rate 50000 --duration 60s
# Device syslog as well (stored under the sending machine's address; 5514 is ingest's own port, 514 through compose)
go run ./cmd/synth --rate 0 --syslog-target 127.0.0.1:5514 --syslog-rate 5 --duration 60s
```

Not available yet: `make gen-client` (issue #80).

CI gates (every PR): `go vet`, `go test -race`, `golangci-lint` (new issues only), integration tests, the web typecheck, `vitest` and build, `playwright` against an ephemeral compose stack, `helm lint` + `helm template`, container image build (images are pushed and signed on `main` and tags, not on PRs).

## Configuration surface

All services read configuration from environment variables, with Key Vault references resolved at startup via `internal/secrets`.

| Variable | Service | Purpose |
|---|---|---|
| `FLOWSCOPE_NETFLOW_ADDR` | ingest | NetFlow v5/v9/IPFIX UDP listener (default `:2055`) |
| `FLOWSCOPE_SFLOW_ADDR` | ingest | sFlow v5 UDP listener (default `:6343`) |
| `FLOWSCOPE_IPFIX_ADDR` | ingest | IPFIX UDP listener (default `:4739`; same handler as NetFlow; `off` disables) |
| `FLOWSCOPE_SYSLOG_ADDR` | ingest | Device syslog UDP listener (default `:5514`; `off` disables). Devices send to 514; compose and the Helm Service map 514 to it, because the image runs as nonroot and a listener that cannot bind stops the process |
| `FLOWSCOPE_SYSLOG_RATE_PER_SENDER` | ingest | Syslog messages per second accepted from one sender, per replica (default 20, burst 10×; `0` = no limit). The rest are dropped and counted |
| `FLOWSCOPE_METRICS_ADDR` | ingest, alert, snmp | `/metrics` listener; on ingest also `/health/ingest` (default `:9100` ingest, `:9101` alert, `:9102` snmp) |
| `FLOWSCOPE_UDP_RCVBUF_BYTES` | ingest | Receive buffer requested per listener socket (default 8 MiB; `0` = kernel default). Capped by the host's `net.core.rmem_max` — ingest logs a warning when it is |
| `FLOWSCOPE_FLOW_BUFFER_MAX_ROWS` | ingest | Flow rows held in memory while ClickHouse is slow before new ones are dropped and counted (default 250 000) |
| `FLOWSCOPE_NETFLOW_CUMULATIVE_MAX_ENTRIES` | ingest | Connections remembered per replica to turn Check Point running totals into deltas (default 2 000 000, 84 B of heap each as measured, about 170 MB at the cap); reaching it rotates early (counted) |
| `FLOWSCOPE_NETFLOW_CUMULATIVE_IDLE` | ingest | Rotation period of that state: a connection is remembered 1–2 periods after its last update (default `30m`) |
| `FLOWSCOPE_NETFLOW_CUMULATIVE_MIN_BYTES` | ingest | Running total below which a connection not yet remembered is emitted whole and not remembered (default 16384; `0` remembers all) |
| `FLOWSCOPE_HTTP_ADDR` | api | Listen address (default `:8080`) |
| `FLOWSCOPE_INGEST_HEALTH_URL` | api | Where api fetches ingest health for `/api/health/ingest` (default `http://flowscope-ingest:9100/health/ingest`) |
| `FLOWSCOPE_CLICKHOUSE_DSN` | all | ClickHouse cluster DSN. Required by api, alert, snmp and init; ingest without it runs ring-only, with no persistence |
| `FLOWSCOPE_AUTH_MODE` | api | `required` (default) or `open`. `required`: no valid credential = 401, and api refuses to start with no credential source (shared token, session key or active API token). `open`: unauthenticated requests pass while no credential is configured, counted in `flowscope_api_unauth_requests_total`; the dev `docker-compose.yml` sets it. Unknown value refuses to start |
| `FLOWSCOPE_AUTH_TOKEN_REF` | api | `env:` / `file:` / `kv:` reference for the shared API auth token, resolved by `internal/secrets` (plaintext `FLOWSCOPE_AUTH_TOKEN` still accepted with a deprecation warning) |
| `FLOWSCOPE_SNMP_KEY_REF` | snmp, api, alert | Reference (`env:` / `file:` / `kv:`) to the SNMP master key. api needs it for credential management, alert to decrypt webhook secrets |
| `FLOWSCOPE_SNMP_KEY` | snmp, api, alert | Deprecated plaintext fallback for `FLOWSCOPE_SNMP_KEY_REF`; logs a warning |
| `FLOWSCOPE_SESSION_KEY_REF` | api | Reference to the session-cookie signing key; OIDC login is off without it. Separate from the SNMP master key |
| `FLOWSCOPE_SESSION_KEY` | api | Plaintext fallback for `FLOWSCOPE_SESSION_KEY_REF`; logs a warning |
| `FLOWSCOPE_LOG_LEVEL` | all | `debug` / `info` / `warn` / `error` |
| `FLOWSCOPE_SNMP_WORKERS` | snmp | Worker pool size (default 8) |
| `FLOWSCOPE_SNMP_MOCK` | snmp | `1` to use the mock client as the fallback when a device has no credential bound |
| `FLOWSCOPE_SNMP_INTERVAL` | snmp, alert | Default walk interval per device (default `15m`). alert reads it for `device_unreachable` and must be given the same value as snmp (the chart copies it from `snmp.env`) |
| `FLOWSCOPE_SNMP_COMMUNITY` | snmp | Legacy cluster-wide v2c community, used when a device has no credential bound (default `public`) |
| `FLOWSCOPE_ALERT_TICK` | alert | Rule evaluation interval (default `10s`) |
| `FLOWSCOPE_ALERT_STABILITY` | alert | Alert stability window (default `60s`) |
| `FLOWSCOPE_NOTIFIER_TICK` | alert | Webhook dispatcher poll interval (default `5s`) |
| `FLOWSCOPE_ALERT_LEASE_TTL` | alert | Leader lease lifetime (default `30s`) |
| `FLOWSCOPE_ALERT_LEASE_RENEW` | alert | Leader lease renew interval (default `10s`) |
| `FLOWSCOPE_INIT_BACKFILL_BUDGET` | init | Longest one init run spends copying old counter samples into the per-minute rollup (default `4m`; `0` = no limit). Stopping at it is not a failure: the next run continues |

Site settings live in the `app_settings` table and are edited in Settings → General, not through environment variables. One of them changes what the services do: `new_devices` is `auto` (default: every sender becomes a device as soon as it is heard from) or `approval` (a new sender waits in Devices → Discovered until an operator adds it). Switching to `approval` records every device listed at that moment as added (heard from, walked by SNMP in the last 7 days, or bound to an SNMP credential), in the same request, so nothing disappears. Binding an SNMP credential in approval mode adds the device too. `temperature_unit` is `F` (default) or `C` and is display only: sensors are stored and returned in degrees Celsius, and the SPA converts through `web/src/lib/temperature.ts` — anything new that shows a temperature must go through it. The retention settings are there as well (`flow_retention_days`, `counter_retention_days`, `log_retention_days` for `device_logs`, default 14); they are applied as table TTLs when `cmd/init` next runs (`store.RetentionTargets`).

`FLOWSCOPE_SNMP_KEY_REF` resolves to a master key the snmp service uses to derive an AES-256-GCM key via HKDF-SHA256 for credential encryption at rest. The resolved value MUST stay constant across restarts — rotating it invalidates every stored v3 credential.

## Architecture

### Concurrency model (Go)

- **`ingest`**: one goroutine per UDP listener that reads, parses and calls `record.Emit`, which writes to (a) the in-process hot ring and (b) the ClickHouse batchers. Loss is bounded and counted, never silent: the kernel's per-socket drops (receive buffer full) are sampled into `flowscope_udp_socket_drops_total`; the batchers never block a listener, and rows they cannot write — buffer at its cap while ClickHouse is slow, or a failed/timed-out insert — are counted in `flowscope_batch_rows_dropped_total{table,reason}`. A listener or metrics server that dies stops the process so the orchestrator restarts it. The device syslog listener is one more such goroutine: it owns its rate limiter and its sequence counter (no lock, one goroutine) and hands messages to `syslogx.Emitter` and the `device_logs` batcher, under the same rules.
- **`api`**: `net/http` with `chi` for routing, stateless. Reads come from ClickHouse with prepared queries and a small per-request cache. The live stream (`WS /api/stream`, `internal/stream`) holds one goroutine per topic — a (stream, query string) pair with at least one subscriber — that runs the mirrored REST handler on a tick and fans the answer out, so N clients on the Overview cost one set of queries per replica, not N. Each client has a bounded send queue and is dropped, and counted, when it is full.
- **`alert`**: singleton via leader election (a ClickHouse-backed lease, `internal/leaderlease`). Single evaluation loop on a ticker; rules are pure functions over query results, idempotent.
- **`snmp` auto-bind**: a device with no SNMP credential is probed with every discovery profile in priority order, one small GET each (`RealClient.Reach`), and bound to the first that answers. A profile that gets no reply is skipped, never taken to mean the device is down: silence is how a device answers a community or user it does not know. When none answers, the pass is counted in `flowscope_snmp_auto_bind_failures_total` and the device waits 10 minutes, unless the discovery profiles change or an operator asks for a walk.
- **`snmp`**: worker pool (goroutines fed from one job channel) sized via `FLOWSCOPE_SNMP_WORKERS`. Per-device cadence comes from the bound credential's interval, else `FLOWSCOPE_SNMP_INTERVAL`. In-flight walks deduped per exporter. The job channel holds 256 walks; a device due while it is full is left for the next dispatch tick (a sixth of the interval, at least 30 s) and counted in `flowscope_snmp_jobs_skipped_total{reason="queue_full"}`. `flowscope_snmp_job_queue_depth` is the backlog and `flowscope_snmp_walk_start_lag_seconds` how late each walk started against when it was due (last walk + interval, or a "walk now" request); lag past one tick means the workers are behind.
- **`gnmi`** (planned, not in the tree): long-lived gRPC streams, one goroutine per subscription, fan-in to a single writer goroutine that emits records via `record.Emit` (same fan-out point as flow ingest).

Shared mutable state across goroutines uses `sync.RWMutex` or channels — never both, never bare globals. Every shared struct has a comment naming the lock that guards it. The race detector runs on every CI invocation.

### Data flow: parser → `record.Emit` → fan-out

Every parser (NetFlow v5, NetFlow v9/IPFIX, sFlow v5) produces a canonical `record.Flow` and calls `record.Emit(ctx, rec)`. `Emit` is the **single fan-out point** that:

1. Pushes to the in-process hot ring (`internal/record/ring.go`) for sub-second live views.
2. Hands off to the ClickHouse batch writer (`internal/store/batcher.go`), which accumulates and flushes every N records or T milliseconds, whichever comes first.
3. Updates per-exporter / per-interface counter aggregates used by the Overview tab.

**Asymmetry for sFlow / gNMI counter samples.** Counter samples bypass the flow-derived aggregation path and write directly to `iface_counter_samples` in ClickHouse with absolute octets/packets. The per-interface timeseries endpoint diffs successive counter samples to compute authoritative bytes/sec. When an interface has no counter samples in the range (NetFlow / IPFIX exporters), it falls back to flow-bucketed aggregation and labels the response `"source": "flows"`; `GET /api/interfaces` lists such an exporter's interfaces from its flow records the same way, each row carrying its `source` (`internal/store/interfaces_flows.go`). A flow estimate is summed per bucket (60 s up to an hour of range, coarser beyond), bytes by input interface as in and by output interface as out, and the bucket still filling at the end of the range is left out. This `counters > flows` invariant is non-negotiable — see VISION.md §3.3.

**Counter rollup (rates over long ranges).** A materialized view (migration 000035) keeps `iface_counter_rollup_1m`: per interface and UTC minute, the first and the last sample (time and all eight counters, as `argMin`/`argMax` states; readers always `GROUP BY` and `-Merge`). Rates are read from its *spans* (`internal/store/counter_rollup.go`, `counterSpansSQL`): a span ends at a minute's last sample and starts at the previous present minute's last sample (the first minute in the range: its own first sample); its bytes are the cross-minute step plus the within-minute step, each read as 0 when the counter went back. With no reset the spans add up exactly to the per-sample diffs; a reset inside a minute loses that minute's traffic up to the reset. Every minute that overlaps the range counts whole (`rollupBucketPredicate`). The interface list's counter half, the flow half's "has counters" test, the device interface count and interface charts over more than an hour (`step_seconds: 60`, one point per minute; up to an hour the chart is still one point per sample, `step_seconds: 0`) read the rollup, never the samples, so their cost grows with interfaces x minutes, not with samples. So a counter "peak" is the highest ~1-minute average and "latest" the newest span's average, not a 2 s step. The alert rules `interface_utilization_high` / `interface_errors_rate` still read the samples over their short trailing window. The rollup's TTL follows `counter_retention_days`. `cmd/init` backfills it from the samples stored before the view existed (`store.BackfillCounterRollup`): one statement per (day, exporter), newest day first from the day migration 000035 ran, each exporter-day and day recorded in `_flowscope_migrations` as it finishes, at most `FLOWSCOPE_INIT_BACKFILL_BUDGET` per init run (stopping at the budget logs the days left at WARN and exits 0; the next run continues), and `000035_iface_counter_rollup.backfill` once done. Until that is recorded, a read whose range starts before the oldest day copied reads the samples with the old per-sample query instead (`counterRollupCovers`, progress cached 30 s per connection), so a partial backfill is slower, never wrong; once done, readers never read the samples for these rates. Anything new that diffs counters over more than a few minutes reads the rollup.


### Which senders are devices (the Discovered inbox)

Operator decisions about a sender are appended to `device_decisions` (`added`, `ignored`, `cleared`; newest row per exporter wins, no TTL). `store.SQLHiddenExporters` is the **single definition** of a sender that is not a device right now: forgotten (`store.SQLForgottenExporters`, unchanged), ignored (either mode), or, in approval mode, pending — heard from (`exporter_last_seen`) with no decision, or with an `added` older than its newest forget. The fragment reads the mode from `app_settings` itself, so no caller is told the mode. The Devices list and detail, the heard-from count on the top strip, the per-exporter loss rows behind Overview (`/api/health/exporters`), the `exporter_silent`, `device_unreachable` and `device_hardware_fault` rules, and SNMP discovery and auto-bind all use it; anything new that enumerates devices must too. When SNMP discovery cannot read it, the tick leaves out the senders hidden at the last good read (or walks nothing if there was none) and counts the failure.

- **Keep but hide.** A pending sender's flows and counters are stored as usual; adding it shows its history from the first packet. Flow-level screens (Investigate, Top-N, live tail) are not filtered.
- **Ignored senders are dropped at the listener.** Ingest re-reads the ignored set on its allowlist refresh tick (30 s) and drops their datagrams before parse, counted in `flowscope_ingest_dropped_ignored_total{exporter}` and summed as `dropped_ignored_total` in `/health/ingest`. An sFlow datagram is also checked against its agent address after parse, because that is the address its data is stored under. Ignoring deletes nothing; SNMP walks stop because discovery skips hidden senders.
- **API.** `GET /api/devices/discovered?state=pending|ignored&limit=&offset=` (paged, with both totals, the mode and the server time); `POST /api/devices/discovered/{add,ignore,clear}` with `{"exporters": [...]}` answers per address; `DELETE /api/devices/{exporter}?ignore=1` is "forget and ignore".

### Who may sign in through OIDC

The provider says who someone is; `internal/ssopolicy.Decide` is the **single definition** of whether that identity gets a session and with which scope. `/auth/callback` calls it after the ID token is verified, with four settings stored on the `oidc_config` row (migration 000030) and edited in Settings → Auth & tokens → OIDC SSO:

- `allowed_domains` — email domains, lower case, **exact match** (no subdomain or suffix matching). Empty means nobody; `PUT /api/settings/oidc` refuses `enabled` with none, and a row from before the migration that is enabled with none reads `sign_in_blocked: true`.
- `require_email_verified` (default true) — the token must carry `email_verified: true`; a missing claim is not verified. Off only for providers that never send it (Entra ID, single-tenant issuer).
- `default_scope` (`read` default, `write`, `admin`) and `admin_emails` (exact addresses, each in an allowed domain, get `admin`). Nothing grants admin by default any more.

A login passes only if a domain is allowed, the email is a plain `local@domain` (one `@`, ASCII only: a non-ASCII email or `hd` is refused, never case-folded), it is verified, its domain is allowed, and Google's `hd` claim, when present, is allowed too. A refusal sets no session, clears the state cookie and any session cookie, redirects to `/?auth_error=<reason>` (a fixed code, never request input), logs WARN with the reason and the domain (not the address), and counts `flowscope_auth_oidc_rejected_total{reason}` (`no_allowed_domains`, `no_email`, `email_unverified`, `domain_not_allowed`, `hd_not_allowed`). `settings.NormalizeOIDC` validates and normalises the lists with the same package, so storage and decision cannot disagree.

Scope is fixed at sign-in: the session cookie is verified statelessly (`internal/sessionsign`; `oidc_sessions` is written on logout but not read per request), so a policy change does not reach sessions already issued (24 h at most; rotating `FLOWSCOPE_SESSION_KEY_REF` ends them all). API-token and shared-token auth are untouched by the policy; an admin token is the break-glass path, and `authz` lets a token that is sufficient by itself through when the same request carries a session whose scope is too low (a session that is sufficient still wins). Operator guide, including Google and Entra ID notes: `docs/oidc-setup.md`.

### Interface names

`if_descr` on `device_snmp_interfaces` is the name an interface is shown and matched by everywhere (flow rows, search, alert `ifname_glob`, LLDP port matching). The walker fills it from IF-MIB `ifDescr`, except where that is not a usable name — empty, with a space in it, or shared by another interface of the same device — and the device gave an `ifName` without a space: then `ifName` is stored instead (`snmpx.nameInterfaces`). Check Point Gaia puts the NIC's product name in `ifDescr`, the same for every port of a card. A usable `ifDescr` is never replaced, so a Cisco port stays `GigabitEthernet1/0/1` and not `Gi1/0/1`. There is no separate `if_name` column.

### Neighbours the other end reported

`GET /api/devices/{exporter}/neighbors` returns the device's own newest LLDP/CDP walk (`neighbors`) and `seen_by`: the ports of other devices on which this one was reported. `seen_by` comes from the topology snapshot (`TopologySnapshot.SeenBy`), built from the same rows and the same matching as the map (management address, then sysName), so hidden senders report nothing and the two cannot disagree. Each row carries `reported_here`; the Neighbors sub-tab lists only the rows where it is false, under the device's own table (`web/src/lib/seenBy.ts`). A firewall whose SNMP agent serves no LLDP table gets its neighbours this way.

### The SNMP badge

A device's SNMP badge is lit while its last walk is no older than two walk intervals plus two minutes, never under five minutes (`web/src/lib/snmpFresh.ts`). The interval is `snmp_interval_sec` on the device rows of `/api/devices` (the bound credential's; 0 when none is bound, read as the service default of 15 minutes). A new binding made in Settings → SNMP starts at its profile's interval.

### Port-channel (LAG) membership

A device usually reports a port-channel member's flows under the port-channel's ifIndex, so the member itself shows none. The SNMP interface walk reads membership in the same pass (no extra poller or cadence): IEEE8023-LAG-MIB `dot3adAggPortAttachedAggID` first, and IF-MIB `ifStackTable` when that names no member and the device has an `ieee8023adLag` interface. It is stored as `lag_ifindex` on `device_snmp_interfaces` (`0` = not a member, or the device did not say). A device that serves neither table is normal. Membership is the last thing a walk asks, after the resource tables, so a device that does not answer it (three lost replies end the session) costs the walk nothing else. A membership column that fails, or a session that had already given up, keeps the interface rows, writes membership as unknown for that walk, and is counted in `flowscope_snmp_walk_failures_total{stage="lag_membership"}`.

The device inventory endpoint returns `lag_ifindex`, `lag_name` and, for a port-channel, `lag_members`. Investigate's interface picker never hides or disables a member: one proven to have no flows of its own in the chosen direction is swapped for its port-channel, with a one-line note and a way back to the member (`_via_<key>` in the URL). The decision is a pure function in `web/src/lib/lagMembers.ts`. Interface rates are unaffected: a member's chart still comes from its own counters.

### Which alerts are anomalies

A rule's findings are alerts or anomalies. An alert needs someone to act: it is in the Alerts tab, in its counts, on the header badge and the Overview rail, and it is sent to the notification channels. An anomaly is worth a look while troubleshooting and nothing more: it is listed under Flows → Anomalies and nowhere else, and it notifies nobody. Both are evaluated the same way by the one engine and kept in the same ledger (`alert_events`) for the same 90 days.

The class belongs to the rule instance. Each template has a default (`internal/alertclass`, the one table: only `top_talker_baseline_anomaly` is an anomaly), and an instance may choose the other in `alert_rule_instances.class` (`''` = the template's default; migration 000032). `store.SQLAnomalyOwner` is the **single definition** of an alert that is an anomaly right now: it reads the class from the newest version of the owner's instance row (a deleted instance's tombstone included), else the template's default, and for an owner with no instance row the default of the alert's `rule_id`. `/api/alerts` and `/api/alerts/summary` leave out what it matches, `/api/anomalies` is what it matches, and the notifier does not send what it matches; anything new that lists, counts or sends alerts must use it too.

- **Resolved when read, not stored on the alert.** Changing an instance's class moves everything it has fired, open or closed. A rule moved to anomaly while one of its alerts is open sends no close for it.
- **The notifier still reads past anomalies.** Their transitions take part in choosing how far a batch reads, so the cursor moves over them; they are just not handed to a channel. That is intended, so nothing counts it.
- **Every writer of `alert_rule_instances` names `class`.** The table is a ReplacingMergeTree written whole, so a column left out goes back to its default. The api keeps the stored class when an update leaves it out.
- **What a baseline anomaly is judged against.** `top_talker_baseline_anomaly` compares a (src, dst) pair's bytes in the current hour with the average of the same hour on the previous days of the same type in the last 7 days: a weekday hour with the previous weekdays (Mon–Fri), a weekend hour with the previous Saturday and Sunday. Days and hours are the site's timezone (`app_settings.timezone`, Settings → General, UTC when unset; an unknown name is logged and read as UTC), computed in Go (`baselineWindows`, DST-aware, `time/tzdata` embedded in `cmd/alert`) and bound to the query as UTC instants, so ClickHouse's server timezone plays no part; the device lookup reads the same hour. Seven days always hold 5 weekdays and 2 weekend days, and a pair is judged only once it was seen at this hour on `min_baseline_weekdays` of the 5 (default 5, one working week) or `min_baseline_weekend_days` of the 2 (default 2), capped as below; after install, or for a new pair, that is a working week of that hour (4 weekdays at 7-day retention). The old `min_baseline_days` is accepted and not read (instances carry the old default 3, which would hold them below a working week). Only hours wholly inside flow retention are read: the rule reads `flow_retention_days` from `app_settings` (as `cmd/init` does for the TTL, default 7) and leaves out any baseline hour that starts before now − retention, and the minimums are capped to the hours left (never below 1; none left and it judges nothing). A full working week needs flow retention of 8 days or more; at 7 days the oldest weekday is out of reach and the rule judges on 4 (a weekend hour on 1 weekend day). The query reads only the current hour and those baseline hours, as ranges on `observed`.
- **An anomaly names its device.** `top_talker_baseline_anomaly` judges pairs across every exporter, then one more query over the current hour names the exporter that reported most of each pair among the senders that are devices (not hidden by `store.SQLHiddenExporters`), as the violation's `exporter` label (the label every per-device rule writes; `store.alertExporter` reads it). Scope and group key do not include it, so an anomaly keeps its identity whichever device is named. If that query fails the anomalies are still returned, without a device, and the failure is counted in `flowscope_alert_rule_eval_failures_total`. Anomalies recorded before the label have no device and match no device filter.
- **A burst of anomalies is an alert.** `anomaly_burst` (class alert, warning) fires per device when at least `min_anomalies` (default 10) distinct anomalies opened on it within `window_seconds` (default 3600). It counts `opened` rows of `alert_events` whose owner matches `store.SQLAnomalyOwner` right now, by their `exporter` label, once per alert, leaving out hidden senders (`store.SQLHiddenExporters`) and its own rows by `rule_id`, so it cannot feed itself even when an operator sets its class to anomaly. It is evaluated at most once a minute.
- **API.** `GET /api/anomalies?hours=&limit=&offset=` (hours 1..2160, default 24; newest opened first, open or closed, with `active`, `ended_at`, the total and the server time). `exporter=<ip>` keeps the anomalies about one device and `addr=<ip>` those whose `src_addr` or `dst_addr` label is that address; `from=&to=` (RFC 3339, both or neither, at most 2160 h apart) is a window in place of `hours`, and an anomaly is in a window when the time from its `opened_at` to its `last_active_at` overlaps it. `hours` reads `alert_state`, so each anomaly is listed as its newest occurrence. `from=&to=` reads the ledger instead (`store.anomalyEpisodesCTE`): a baseline anomaly keeps one identity per address pair, so a past window has to find the occurrence that was running then, and the row carries that occurrence's times, state, text and labels (its device too), under the same id. The answer carries the window read as `from` and `to`. `GET /api/alerts/{id}` and its ack and close take an anomaly's id. Instances carry `class` (the choice), `class_default` and `class_effective`; templates carry `default_class`.
- **Web.** Flows → Anomalies takes `?anomalies_device=<ip>` (shown as a removable chip). An alert's detail lists the anomalies on its device from an hour before it opened to an hour after it ended, the device page's Summary lists the last 24 hours, and Investigate shows one line when its exporter or address filters match anomalies in the page range; each links to the narrowed list. The logic is in `web/src/lib/anomalyContext.ts`.

### What the SNMP rules judge

- **A link that is down stays alerted.** `interface_oper_status_change` fires (critical) for an interface that is admin up, is `down` or `lowerLayerDown` in the device's newest walk, was seen `up` by some walk (`iface_last_up`, migration 000036: the newest up walk per interface, kept by a materialized view on `device_snmp_interfaces` and backfilled one day partition at a time, 90-day TTL), and has been down for `debounce_seconds` (default 60; `0` or unset = 60) counted from the first walk after its last up walk. It holds, however long the link stays down, until a walk sees the interface up or admin down. A port never up (an unused access port) never fires; one last up more than 90 days ago no longer does either. `lookback_hours` (default 24) bounds only how old the device's newest walk may be: a device not walked for that long drops out and its alerts close, as does an interface its newest walk no longer reports. When the last up walk is older than `lookback_hours`, the oldest walk inside it stands in for "first walk after", which is past any debounce the UI allows. Hidden senders (`store.SQLHiddenExporters`) are left out. No other status change fires any more (the rule used to raise a short-lived warning for any change between two walks). Cost: evaluated at most once a minute (`MinInterval`); the current state comes from `device_snmp_interfaces_latest`, the last up time from `iface_last_up`, and the raw `device_snmp_interfaces` history is read only for the interfaces down now that were up once, by key, over `lookback_hours`.
- **`critical_bump_pct` 0 means no escalation.** `device_cpu_high`, `device_memory_high` and `device_storage_high` are critical at `threshold_pct + critical_bump_pct`. An explicit 0 (the Settings UI allows it) keeps them at warning; an absent, negative or non-numeric value is the rule's own value, else the template default (`paramCriticalBump`). Seeds store the default, so they keep escalating.
- **A device is unreachable after three of its walk intervals.** `device_unreachable` fires when a device's newest `device_inventory` row is older than max(`stale_seconds`, 3 × its walk interval), or its newest status is `error` within that. The interval is the newest `interval_sec` of its `snmp_credentials` binding (`argMax(interval_sec, updated_at)`, as the scheduler and `store.QueryDevices` read it), else the snmp default, which `cmd/alert` reads from `FLOWSCOPE_SNMP_INTERVAL` (`TemplateRegistry.WithSNMPWalkInterval`). Only `exporter`, `interval_sec` and `updated_at` of `snmp_credentials` are read. A device not walked for `lookback_hours` (default 24) drops out and its alert closes, so a device whose staleness reaches the lookback can never fire.

### Topology and flow-path trace

`store.TopologySnapshot` (built by `store.LoadTopology`, pure part `buildTopology`) is the **single definition** of which ports are joined. `GET /api/topology` serves its graph and `GET /api/topology/trace` chains hops over the same edges; the api caches one snapshot for 30 s (`topoCache`, guarded by its mutex, never modified once stored). Anything new that needs adjacency reads the snapshot, not `lldp_neighbors`.

- **Nodes** are the devices the Devices list shows (heard from, or walked in the last 7 days), with or without links, plus a `chassis:<id>` node (`discovered: true`) per neighbour that is not one. Hidden senders (`store.SQLHiddenExporters`) are read once per load and left out of every input: a hidden sender is never a device node or a trace hop, and a neighbour that would resolve to one is drawn as a `chassis:` node. `reachable` is "heard from in the last 5 minutes" from `exporter_last_seen`.
- **Edges** are one per pair of ports (parallel links stay separate), from each device's **newest walk only**, with numeric `source_ifindex` / `target_ifindex`. The far port is found by name (if_descr, or the far device's own neighbour-walk port name); `0` means it could not be. Every read in the load returns its error: there is no degraded graph.
- **A neighbour row carries the ifIndex.** LLDP names the local port by `lldpLocPortNum`, which is not the ifIndex on every device (an Arista switch with slot/port numbering: Ethernet33/1 is port 133, ifIndex 33001). The neighbour walk reads `lldpLocPortId` last (and `lldpLocPortDesc` only if that settles nothing for some row) and replaces the port number with the ifIndex of the one interface that has that name; a port that matches none is left as the device gave it. If the table cannot be read the rows are kept unresolved and counted in `flowscope_snmp_walk_failures_total{stage="lldp_local_port"}`.
- **Trace.** One query over raw `flows` for both directions, grouped by (exporter, direction, input_ifindex, output_ifindex); bytes and packets are each device's own and are never summed across devices. `store.BuildTrace` (pure) orders the devices: U then V when U's out interface is on a link to V, or V's in interface is on a link to U; both on one link is `confirmed`, one is `inferred`. A flow ifindex also matches its port-channel's member links and a member's port-channel (`lag_ifindex`). A neighbour the evidence leads to that reported nothing is a gap hop (`no_flows_seen` for a device, `not_monitored` for a chassis node); one silent hop is bridged, two in a row split the path into segments (`ordering: partial`). ECMP branches share a rank; a cycle is broken the same way every time and flagged `loop`. With no usable links the devices are listed by bytes (`ordering: none`, with the reason).
- **What a trace cannot see.** A flow whose addresses or ports are translated on the way (NAT) does not match beyond the translation, and this is not detected. A sampled device may have seen none of a small stream. A device whose sFlow agent address is not the address SNMP walks is listed but not placed. The SPA shows these as a caveat that is always visible.
- **Bounds and cost.** The trace's parameters are strict (a bad address, port, proto or time is a 400, never dropped). The range is capped at 6 h (`store.TraceMaxWindow`; a longer one is cut to its newest 6 h and the response says so with `clamped` and the range read), the query at 20 s (then 504) and the result at 2000 groups (`truncated`). The time range prunes partitions and the leading key column; the addresses sit behind `exporter` in the key and ports and protocol are unindexed, so cost is roughly the flow rows in the range. The 6 h and 20 s figures are not measured yet. Failures are counted in `flowscope_api_topology_failures_total{op,reason}` (`graph`/`trace`, `query`/`timeout`) and truncations in `flowscope_api_topology_trace_truncated_total`.
- **In the SPA** the map and the trace are a pane of the Devices tab chosen by URL: `topo=map|trace`, `tfocus`, `thops`, `tunmon`, `tsrc`, `tdst`, `tproto`, `tsport`, `tdport`, `tdir`, plus the page's time range. The names differ from `src_addr` / `dst_addr` on purpose: those are Investigate's filter chips. It is reached from "Topology" at the top of the Devices rail (under "All devices", above Discovered), from "Show in topology" on a device's Neighbors sub-tab, and from "Trace across devices" in the flow drill-down drawer (shown when the drill names both addresses). With no `tfocus` the map is the whole network (`layoutWhole`): every device, linked ones grouped and each group laid out around its best-connected device, devices with no links in a grid underneath. A click or the search box centres it on one device and what is within 1–3 hops of it (default 2). Either way it draws at most 60 nodes and says how many it left out; neighbours that are not monitored are drawn only on request. It is plain SVG with a layout in `web/src/lib/topology.ts` (pure, tested); there is no graph library. The same file decides where each name goes (`placeLabels`: the first place beside the circle that none of the device's own links crosses; a hub with more spokes than that allows gets the least-crossed place) and sizes names for the measured pane (about 11.5 px on screen; one very large group at the 60-node cap draws smaller). Links and devices are keyboard buttons: Tab reaches them, Enter or Space picks, Escape lets go of a link. The trace is asked for once per flow and time range and again only by "Run again": it is never polled.

### Device health sensors and power supplies

The SNMP resource walk stores every ENTITY-SENSOR-MIB sensor in `device_resource_samples`, an optic's included. A sensor that sits inside a power supply (`entPhysicalContainedIn` up to an entity of class `powerSupply`) is stored under that supply's name, because a device names both supplies' sensors alike, and each such supply gets one `power` sample with unit `state`: `value_percent` 0 (OK) or 100 (FAULT). A fault is a sensor of the supply that is not operational, or an input or output voltage under 1 V. A device that reports supply status itself (Cisco FRU control) is taken at its word instead. The device page's health tiles are built by `healthRows` in `web/src/lib/sensorRows.ts`: an optic's own sensors (Arista names them `DOM …`) are left out of every tile and counted in a note, and the power tile is the supplies' state when the device has one.

A sensor outside a supply that reports itself `nonoperational` (entPhySensorOperStatus 3) is stored as a fault row of its kind: unit `fault`, `value_percent` 100, `value_numeric` 0 (not a reading). An `unavailable` sensor (2) is still not written: the agent has no reading, which is not a fault. A sensor inside a supply never gets a fault row; its supply's state says FAULT. The device page shows a faulted sensor as `FAULT` (the tile counts them, like supplies), never as 0, and draws its faulted points as gaps (`isSensorFault`, `sensorPointValue`, `readingUnit` in `sensorRows.ts`).

The `device_hardware_fault` rule (`internal/alerteng/rules_hardware.go`, scope: exporter) alerts on these rows, per (device, component): a supply `state` row in FAULT is **critical**; a `fault` row of kind fan, temperature, voltage or current is warning; and, when `temperature_c_max` (°C, whatever unit the site shows; default 0 = off) is set, a temperature reading at or above it is warning. A measured power (`W`, an optic's `mW`), even faulted, is never judged: only real supplies count. Optics are left out by the same name test as `isOpticSensor` (kept in step by hand: `hwOpticComponentRE`). Each device is judged on its newest walk **per sensor family** (`source` `entity-sensor` and `cisco-fru` separately) within `lookback_hours` (default 24, as `device_unreachable`), so a walk that could not read the sensor table, or a device that stops answering, holds its faults instead of clearing them; they clear when a later walk of that family reports the part OK or no longer lists it, or `lookback_hours` after the last walk that saw them. Hidden senders are skipped. It runs at most once a minute (`MinInterval`); its read is the newest `polled_at` per (device, family) over the lookback, three narrow columns of the sensor kinds, then that walk's rows. Known gap: an optic a device does not name `DOM …`, `xcvr` or `transceiver` (Cisco names them after the port, e.g. `Te1/1 Receive Power Sensor`) is judged as device hardware.

### NetFlow v9 / IPFIX templates

Templates are stored per ingest replica in `internal/netflow.TemplateCache`, keyed by `(exporter, source_id, template_id)`. Data flowsets that arrive before their template is seen are dropped and the `flowscope_template_cache_misses_total` counter increments. The 5-tuple-hashed UDP load balancer ensures a given exporter consistently lands on the same replica, so template state is reliably colocated with data records from that exporter. Field IDs FlowScope cares about are listed in `internal/netflow/v9.go`; unknown fields are skipped by declared length.

**Running totals (Check Point).** Check Point firewalls fill octetDeltaCount / packetDeltaCount (and the post-NAT pair) with the connection's **running total**, resent in every update, so summing their rows counted the same traffic again in each update (a long-lived connection's whole lifetime landed in one row, showing as ~200 Gbps spikes). A record carrying IE 346 privateEnterpriseNumber = 2620 is the only trigger — deterministic, no heuristics; every other exporter's records pass through untouched. For those records the parser (`internal/netflow/cumulative.go`, `CumulativeTracker`, called from the data-record walker, so `record.Emit` stays the single fan-out point) remembers the last totals per connection `(exporter, observation domain, src, dst, sport, dport, proto, flowStartSeconds)` and emits the difference. What the firewall sends, measured live: nearly every connection is reported once, and long-lived ones come back on a wall-clock sweep about every 10 minutes with their lifetime total. So:
- **Small connections are not remembered.** A record under `FLOWSCOPE_NETFLOW_CUMULATIVE_MIN_BYTES` (default 16 KiB) that is not already remembered is emitted whole and not stored (`small_untracked`); a re-report of one is overcounted by under 16 KiB, bounded and negligible. Once remembered, a connection is differenced whatever its size.
- **Closed TCP is forgotten.** A TCP record with FIN or RST is the last report: converted as usual, then its state deleted.
- **Rules for a remembered connection:** totals went up → the delta; nothing new → no row; totals went down with a later flowEndSeconds → counter restarted, emit them whole; went down with the same or an earlier end → a reordered update already counted, no row.
- **State:** two generations of `map[64-bit maphash of the key]{bytes, packets, endSec}`, rotated every `FLOWSCOPE_NETFLOW_CUMULATIVE_IDLE` (default `30m`), so an entry lives 30–60 min after its last update and a 10-minute re-report finds it even if a sweep is late or skips it once; a hit in the old generation moves it to the new one. Hash collisions (two connections treated as one) have odds of about n²/2^65. When the two reach `FLOWSCOPE_NETFLOW_CUMULATIVE_MAX_ENTRIES` (default 2 000 000; 84 B of heap each, measured) the tracker rotates early, dropping the old generation.
- **First sighting depends on the connection's age.** The tracker notes when its memory became unbroken (its first record, an early capacity rotation, or two periods with nothing received). A first-seen connection older than that memory (its age on the exporter's own clock, IPFIX export time minus flowStartSeconds, exceeds the memory's age on ours, so the clocks need not agree) is one whose earlier reports this replica missed. When it is longer than 120 s it is prorated to `total × 120 / (flowEnd − flowStart)` (its lifetime average rate over two minutes, an estimate) rather than dumping its lifetime total. Any other first sighting is new, or all its earlier reports were small, and is emitted whole. A fixed warm-up after a restart was not enough: a 30-day-old connection was first re-reported 12 minutes after a restart.
- The state is per replica, shared by the netflow and ipfix listeners under one mutex, and relies on the same exporter-to-replica colocation as the template cache.
- Counted in `flowscope_netflow_cumulative_records_total{outcome}` (`delta`, `first`, `first_prorated`, `small_untracked`, `reset`, `zero_dropped`, `stale_dropped`), `flowscope_netflow_cumulative_evictions_total{reason}` (`idle`, `capacity`, `closed`) and the `flowscope_netflow_cumulative_entries` gauge. IPFIX loss tracking counts every record read, including the ones held back.

**Rows stored before this conversion existed are overstated for Check Point exporters; there is no retroactive fix**: they age out with flow retention.



### sFlow v5 parser

`sflow.Parse` dispatches by sample format (`tag & 0xFFF`):

- 1 / 3 — flow_sample / flow_sample_expanded → `parseFlowSample` → `parseRawHeader` (Ethernet / VLAN / IPv4/IPv6 / TCP/UDP)
- 2 / 4 — counters_sample / counters_sample_expanded → `parseCountersSample` (writes absolute interface totals)

A flow sample is one packet out of every `sampling_rate` the exporter forwarded. `parseFlowSample` multiplies the frame's bytes and its packet count (1) by that rate, so every stored sFlow row is an estimate of real traffic and can be summed as it is; the rate itself is kept in `flows.sampling_rate` (`0` = no rate applied: rows older than migration 000026, and NetFlow / IPFIX, whose sampling rate is not read yet).

The agent address from the sFlow datagram header overrides the UDP source IP as the canonical exporter ID, except when it's `0.0.0.0`.

### Device syslog

Syslog is event context for one device (link flaps, BGP changes, config commits, reloads) beside its flows and counters. It is not log search: VISION.md's non-goal stands. UDP only.

- **Listener** (`cmd/ingest/syslog.go`, started through `startListener` like the flow listeners). One datagram is one message. In order: the gate (`allowlistGate.check`: ignored senders and the allowlist, before anything else), the per-sender rate limit (`syslogx.Limiter`, before parsing), `syslogx.Parse`, then `syslogx.Emitter`, the **single fan-out point for logs**, into `store.LogBatcher`.
- **Sender identity** is the UDP source address, in the form a flow's exporter takes. A device that sends syslog from another address than its flows are stored under (notably an sFlow agent address that is not the source interface) has its logs under that other address; nothing maps one to the other.
- **Syslog never makes a sender a device.** The listener does not touch `seqtrack` or `exporter_health`, and no materialized view reads `device_logs`, so `exporter_last_seen` and the Discovered inbox never hear of a syslog-only host. Messages from a permitted address that is not a device are stored all the same (keep but hide), so adding the device later shows them.
- **Parsers** (`internal/syslogx`): RFC 5424 and RFC 3164 with what Arista EOS and Cisco IOS / NX-OS really send. Only a datagram with no valid `<PRI>` is malformed (counted, not stored); anything else is stored, as `raw` if no header is recognised. Text is made valid UTF-8 with control characters replaced by spaces, and cut at `syslogx.MaxMessageBytes` (2048) with `truncated` set. Fixtures are in `internal/syslogx/parse_test.go`, constructed from the RFCs and vendor formats.
- **Storage**: `device_logs` (migration 000034), ordered by `(exporter, received_at, seq)`. `received_at` is the ingest clock and is the ordering, partition and TTL column; the device's own stamp is kept apart in `device_ts` (nullable) and never ordered by. TTL 14 days, setting `log_retention_days`.
- **Counters**: syslog has its own (`flowscope_syslog_received_total`, `_parsed_total`, `_malformed_total{reason}`, `_dropped_total{reason}`, `_truncated_total`; received = parsed + malformed + dropped) and its own `syslog` block in `/health/ingest`, shown on Overview. It must not use the flow receive / parse counters: Overview sums those over every listener to judge the flow pipeline. A gate refusal is also counted in the per-sender `flowscope_ingest_dropped_ignored_total` / `_unauthorized_total`; batcher drops are `flowscope_batch_rows_dropped_total{table="device_logs"}`; the socket is `listener="syslog"` in the listener metrics.
- **API**: `GET /api/devices/{exporter}/logs` (`window` / `from`+`to`, `severity` = this bad or worse, `q` = substring of message or app, `limit`, `before` cursor). A hidden sender answers 404 through `store.IsDeviceHidden`.

### Frontend

The SPA polls REST endpoints via TanStack Query. The Overview tab and the live flow tail are also pushed over the WebSocket stream (`WS /api/stream`, below) and stop polling while it delivers. All filtering (by exporter, by ifIndex, by 5-tuple) is encoded in the URL search params (`URLSearchParams` + `history.replaceState`; there is no router library) and passed through to the API as query parameters. The API client is hand-written in `web/src/api.ts`. The plan is an OpenAPI-generated TS client in `web/src/api/generated/`, regenerated by `make gen-client` whenever `api/openapi.yaml` changes and never hand-edited; the spec exists, the target and the generated client do not yet (issue #80).

**Sign-in.** `web/src/authSession.ts` holds the one decision "app or sign-in page" (`decideScreen`, pure), and `AuthGate` (`web/src/components/login/`) renders from it; the app is not mounted behind the sign-in page. Before the first paint `main.tsx` reads `/api/config/effective` and, unless it says `auth_open`, makes one authenticated read (`api.authProbe`, `GET /api/alerts/templates`: read tier, answered from memory): a 401 means the first paint is the sign-in page. After that every request in `api.ts` goes through `apiFetch`, which reports each 401 — a new gated request must use it, not bare `fetch`. A 401 after the credential had worked shows the sign-in page with "your session ended"; there is no automatic redirect to the identity provider. An api that reported `auth_open` never gets the sign-in page mid-session, because the first API token minted on an open api starts the 401s while its plaintext is still on screen; and on any api, a newly minted token's plaintext holds the app in place (`holdApp`) until it is dismissed, so a mis-pasted session token cannot take it off the screen. A token typed into the page is verified (`api.verifyToken`, first without the session cookie so a live SSO session cannot vouch for it) before it is stored in `localStorage` (`flowscope:auth-token`, the same place Settings → Auth & tokens writes); it never goes in a URL. "Sign in with SSO" shows only when `oidc_enabled` is true in `/api/config/effective` (session key wired and the stored OIDC config enabled). `/auth/callback` always redirects to `/`, so the deep link survives SSO client-side: `web/src/lib/loginReturn.ts` notes the address in `sessionStorage` before leaving and restores it on the next load of `/`. The background (`gridLinks.ts` + `GridLinks.tsx`) takes its colours from the theme tokens, runs only while the sign-in page is mounted and visible, and is a still picture under `prefers-reduced-motion`.

**Chart markers.** `TimeseriesChart` (the shared uPlot wrapper) takes an optional `markers: ChartMarker[]` — `{ t (unix seconds), kind: 'alert' | 'anomaly', severity?, label, href? }` — and draws each as a thin vertical line across the plot with a glyph above it (triangle = alert, diamond and a dashed line = anomaly, a plate with a count = several). The drawing is a uPlot `draw` hook (`drawMarkers`), so markers follow the x scale through refetch, resize and drag-zoom; colours are read from the theme tokens when the plot is built (crit / warn by severity, `--color-dim` for info, `--color-series-2` for anomalies), like the series colours. The pure decisions live in `web/src/lib/chartMarkers.ts`: which markers are inside the x range (`markersInWindow`), which share a glyph (`clusterMarkers`: within 12 px of the first marker of the group, so a glyph never spans more than that), and a cluster's kind and severity (an alert cluster if any member is an alert, coloured by its worst alert). The hook reports where the glyphs landed and the component lays one focusable link or button over each (`data-testid="chart-marker"`), in time order; hover or focus shows an in-app note (`role="tooltip"`, first three of a cluster and "+N more"), Escape puts it away. A chart given no `markers` prop has no marker layer and is unchanged.

Today the one chart with markers is the interface rate chart (`InterfaceChart`, Devices → a device → Interfaces → chart); the device page has no rate chart of its own, and the sensor charts are left alone. `web/src/components/ChartEvents.tsx` supplies them per device: alerts from one `GET /api/alerts?state=all&from=&to=&exporter=&limit=1000` (every alert of the device active in the window, open or closed however long ago, kept in the browser to those that opened in it) and anomalies from `GET /api/anomalies?from=&to=&exporter=&limit=500`. The two never overlap, because the api keeps anomalies out of `/api/alerts`. Known limits: `/api/alerts` lists each alert as its current (or last) episode, so an alert that opened again after the window is marked at its newest opening, not inside the window; and a device with more than 1000 alerts active in one window shows the newest opened. A failed lookup never touches the chart: the line under it says "alerts unavailable", "anomalies unavailable" or "events unavailable". The "Events" switch on the chart header is `?events=0` in the address when off (on by default, shared by every open chart, a Devices-tab parameter in `DEVICES_TAB_PARAMS`); off, nothing is fetched. A glyph for one alert links to that alert (`?tab=alerts&alert=<id>`, over its state's list narrowed to the device); the count under the chart ("3 alerts · 12 anomalies in this window") links to the Alerts tab narrowed to the device and to Flows → Anomalies narrowed to the device. The anomaly count is the api's total, which includes an anomaly still active in the window that opened before it; that one has no glyph.

**Alerts tab links.** `?tab=alerts&alert=<id>` opens that alert's detail on load and when the address changes (back/forward, an in-app link), whether or not it is in the list on screen: the detail fetches `GET /api/alerts/{id}`, which answers any alert kept (90 days), closed or not, anomalies too, and 404 for an id no alert has (or one that is not 16 hex digits); the drawer then says "Alert not found" (`alert-detail-not-found`). Clicking a row writes the id, closing the detail removes it. `?alerts_device=<ip>` narrows the list to one device, asked of the api (`exporter=`), shown as a removable chip (`alerts-device-chip`); the summary tiles still count every device, and the state tabs then count only the list on screen. Not `?exporter=`: Investigate uses that. Both are Alerts-tab parameters (`ALERTS_TAB_PARAMS`), dropped when another tab opens. `web/src/lib/alertFilter.ts` reads and writes them, `web/src/lib/alertLinks.ts` builds a link from another tab (`alertsSearch`, `openAlerts`). A device's header links to its alerts ("N open alerts", `device-alerts-link`).

**Live stream.** `web/src/stream.ts` keeps one WebSocket for the page; the decisions (connect, back off with jitter, stop until the credential changes, push or poll) are pure functions in `web/src/lib/streamState.ts`. A component keeps its `useQuery` and its polling interval and adds `useStreamed(stream, query, queryKey)` beside it: while the socket delivers that query's data the frames are written into the same cache entry and the hook returns true, and the component turns its `refetchInterval` off. In every other case (no socket, reconnecting, the subscription refused, a frame carrying an error status) the hook returns false and the query polls as before, so **polling is the fallback and must stay on every streamed query**. Only `api.openStream` in `api.ts` opens the socket: it sends the token in the first frame (never in the address), and reports "ready" and a 4401 close to `authSession` the way `apiFetch` reports a success and a 401.

### Live stream (`WS /api/stream`)

`internal/stream` is the hub; `streamSources` in `cmd/api/stream.go` is the **single list** of streams, each naming the REST handler it is the push form of (`summary`, `flows`, `streams`, `devices`, `alert_summary`, `alerts`, `storage`, `ingest`, `exporters`). The hub calls that handler in process on the stream's interval, so a frame's `status` and `data` are what the endpoint would have answered: there is no second copy of a query, and a new stream is one line there plus its name in `StreamName` (`api.ts`). The live tail (`flows`) is read from ClickHouse like `/api/flows/recent`; the api cannot reach the ingest replicas' hot rings (issue #84, still open for that part).

- **Auth is the read tier, on the first frame.** A browser cannot set `X-Auth-Token` on a WebSocket handshake, so the route is mounted outside the `RequireRead` group and the hub runs that same middleware itself over the handshake request (cookies included) with the first frame's token as its header. Nothing is sent before it passes. A refusal closes with 4401 (reason `session expired` for an expired OIDC session) or 4403. The check is repeated every 60 s, so a revoked token or expired session ends an open connection within a minute, not at once.
- **Origin.** The handshake is refused (403) when it has an `Origin` whose host is not the request's `Host`: the session cookie rides on a WebSocket handshake whatever page opened it. A proxy in front of the api must therefore pass the browser's `Host` on for this route and send the `Upgrade` / `Connection` headers; `web/nginx.conf`, the Helm web ConfigMap and the vite dev proxy do. A proxy that does not shows up as `flowscope_api_stream_rejected_total{reason="origin"}` and a WARN log, and the SPA keeps polling.
- **Protocol.** Client: `{"type":"auth","token":…}`, then `{"type":"subscribe","id":…,"stream":…,"query":…}` / `{"type":"unsubscribe","id":…}`. Server: `{"type":"ready","heartbeat_ms":…}`, data frames `{"type":"<stream>","id":…,"ts":…,"status":…,"data":…}`, `{"type":"rejected","id":…,"error":…}`, and `{"type":"hb"}` every 15 s.
- **Counters.** `flowscope_api_stream_clients`, `_topics` (gauges), `_messages_sent_total`, `_slow_clients_dropped_total`, `_rejected_total{reason}`, `_subscribe_rejected_total{reason}`, `_source_errors_total{stream}`.

### REST API surface

Source of truth: `api/openapi.yaml`, which lists every route `newRouter` in `cmd/api/main.go` registers. `TestOpenAPIContract` (`cmd/api/openapi_contract_test.go`, part of the unit tests CI runs) fails when a route is missing from the spec or the spec has an operation no route serves; it compares methods and paths, not parameters or response bodies. Adding an endpoint means editing the spec, implementing the Go handler, registering the route in `newRouter` and adding it to `web/src/api.ts`, which is still a hand-written mirror: the TS client generated from the spec is not built yet (issue #80).

Key endpoints (full list in `cmd/api/main.go`):

- `GET /api/summary`, `/api/devices`, `/api/interfaces`, `/api/flows/recent`
- `GET /api/top/talkers`, `/api/top/services`, `/api/top/protocols`, `/api/flows/timeseries`
- `GET /api/flows/export.csv` — the Investigate rows as CSV, streamed from ClickHouse with no row limit (`limit=N` optional). The headers go out with the first row or after 20 s, whichever is first, so a client is not left with no response while a large sort runs; a failure after that drops the connection and counts in `flowscope_flow_export_aborted_total{reason}`. The query's sort may spill up to 8 GiB to ClickHouse's disk (`store.FlowsExportMaxSpillBytes`) and fails past that. `GET /api/flows/export/count` says how many rows it would hold. The SPA starts it as a form `POST` so the browser saves the file itself
- `GET /api/interfaces/{exporter}/{ifindex}/timeseries?seconds=N` — ingress/egress bits/s; response carries `"source"`: `"counters"`, or `"flows"` when the interface has no counter samples in the range (`"gnmi"` is not implemented), and `"step_seconds"`: 0 (one point per counter sample, ranges up to an hour), 60 (the counter rollup, longer ranges) or the flow bucket
- `GET /api/alerts?state=open|acknowledged|closed|all` — with no parameters every open and acknowledged alert, as always; `exporter=<ip>` keeps one device's (its `exporter` label); `from=&to=` (RFC 3339, both or neither, at most 2160 h apart, else 400) keeps the alerts active at any time in the window, and `closed` then means closed in the window instead of the last 24 h; `all` needs a window; `limit=` 1..1000 (default none, 500 with a window), and `truncated` says it cut the list. `GET /api/alerts/{id}` — one alert, any state, 404 when no alert has the id. `POST /api/alerts/{id}/ack`, `POST /api/alerts/{id}/close`
- `GET /api/topology` — the neighbour graph, one edge per physical link; `GET /api/topology/trace?src_addr=&dst_addr=[&proto=&src_port=&dst_port=]` — which devices carried a conversation, in path order
- `GET /api/anomalies?hours=N` — the anomaly-class alerts, which `/api/alerts` leaves out; `exporter=`, `addr=` and `from=&to=` narrow it
- `GET /api/devices/{exporter}/logs` — one device's syslog messages, newest first, paged with `before`
- `WS  /api/stream` — Overview metrics + live flow tail, pushed (see "Live stream" above). The SPA falls back to polling the REST endpoints whenever it is not delivering

Most accept `?exporter=<ip>` for filtering; flows + timeseries also accept `?ifindex=<n>`.

## Constraints worth knowing

- **Pollerless-first.** Receivers, not interrogators. Don't add a periodic SNMP poller for anything that streaming telemetry or sFlow counters can provide.
- **Counter samples win.** Anywhere the UI shows a rate, prefer counter-sample diffs and fall back to flow buckets, labeling the source.
- **One fan-out point per data type.** All flows through `record.Emit`. All SNMP through the worker pool. All alerts through the engine. New features extend these, not bypass them.
- **TLS at the edge, not in the binaries.** Azure Application Gateway, nginx, or Caddy terminates TLS. The Go services speak plain HTTP inside the cluster.
- **No flow data leaves the customer's tenant.** No SaaS callbacks, no telemetry-back-to-vendor. The only outbound traffic is what the customer explicitly configures (webhook URLs, SMTP relay, syslog server).
- **Schema migrations are forward-only and idempotent.** They run from a one-shot init container before new pods take traffic. No external migration tool.

## Working agreement

- **99% confidence rule.** Before making any change, you must be ≥99% confident the change is correct and complete. If you are not, stop and either ask clarifying questions, or write down the specific reasons it may not work (unknown protocol field layouts, untested concurrency interactions, ambiguous user intent, missing dependency, untested platform behavior, etc.) so the user can decide whether to proceed. This applies to code edits, schema changes, dependency additions, and infra changes. A confident plan with explicit caveats is preferred over a guess that compiles.
- **Tests gate merges.** A PR that touches a parser must add or update a golden-pcap test (no captured pcaps exist yet — until they do, that means the packet-building tests next to the parser). A PR that touches a schema must include the migration and a migration test. A PR that touches a critical user journey must update the Playwright spec. CI enforces this; reviewers enforce it harder.
- **Race detector is non-negotiable.** `go test -race` runs on every CI invocation. Any new shared state must survive the race detector under concurrent load.
- **Typed contracts at every boundary.** Go interfaces internally; OpenAPI-generated TS client between api and web (not generated yet — until issue #80 lands the client is the hand-written `web/src/api.ts`). Don't bypass the client to "just hit the endpoint" from React.
- **No silent failures.** Every dropped packet, malformed template, failed walk increments a Prometheus counter and is visible on the Overview tab. If you add a new failure mode, you add the counter in the same PR.
- **Render on state change.** React click handlers update local state synchronously *before* awaiting fetches. A dashboard that feels broken for 200ms is a dashboard the user does not trust.
- **No browser pop-ups.** Use the in-app modal primitives (`Dialog`, `useAppConfirm` / `useAppChoice` in `web/src/components/ui/`). Never `window.prompt` / `confirm` / `alert`.
- **Adding a new Go binary requires a Helm chart update.** New `cmd/<service>/` needs a Deployment, Service, and (if applicable) HPA + PDB in `deploy/helm/flowscope/templates/`. CI's `helm lint` will catch missing pieces, but reviewers should verify.
