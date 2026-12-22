<div align="center">

# FlowScope

**Self-hosted network observability: flows, device state and alerting in one product.**

*Receivers, not interrogators.*

[![ci-go](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-go.yml/badge.svg?branch=main)](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-go.yml)
[![ci-web](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-web.yml/badge.svg?branch=main)](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-web.yml)
[![ci-e2e-playwright](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-e2e-playwright.yml/badge.svg?branch=main)](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-e2e-playwright.yml)
[![ci-container](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-container.yml/badge.svg?branch=main)](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-container.yml)
[![ci-helm](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-helm.yml/badge.svg?branch=main)](https://github.com/dlambert-xbp/flowscope/actions/workflows/ci-helm.yml)

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](go.mod)
[![React](https://img.shields.io/badge/React-19-61DAFB?logo=react&logoColor=black)](web/package.json)
[![TypeScript](https://img.shields.io/badge/TypeScript-5.7-3178C6?logo=typescript&logoColor=white)](web/package.json)
[![ClickHouse](https://img.shields.io/badge/ClickHouse-24.10-FFCC01?logo=clickhouse&logoColor=black)](docker-compose.yml)
[![Helm chart](https://img.shields.io/badge/Helm%20chart-0.1.0%20(untested)-0F1689?logo=helm&logoColor=white)](deploy/helm/flowscope)
[![Status](https://img.shields.io/badge/status-pre--release-orange)](#project-status)
[![License](https://img.shields.io/badge/license-not%20yet%20chosen-lightgrey)](https://github.com/dlambert-xbp/flowscope/issues/77)
[![Open issues](https://img.shields.io/github/issues/dlambert-xbp/flowscope)](https://github.com/dlambert-xbp/flowscope/issues)

</div>

---

FlowScope collects **NetFlow v5/v9, IPFIX and sFlow v5** from your switches and routers, adds **on-demand SNMP v2c/v3** inventory, BGP, LLDP and resource data, stores everything in **ClickHouse**, evaluates **alert rules** with webhook notifications, and presents it in a **React dashboard**. It runs entirely inside your own environment: no SaaS callbacks and no telemetry sent back to a vendor.

> [!NOTE]
> FlowScope is **pre-release software** under active development. It runs end-to-end on Docker Compose and on a single-VM appliance. The Kubernetes (Helm) chart covers every service but has not been proven on a cluster yet. See [Project status](#project-status).

## Table of contents

- [Features](#features)
- [Architecture](#architecture)
- [Quick start](#quick-start)
- [Configuring exporters](#configuring-exporters)
- [Configuration](#configuration)
- [Security](#security)
- [REST API](#rest-api)
- [Observability](#observability)
- [Development](#development)
- [Continuous integration](#continuous-integration)
- [Deployment](#deployment)
- [Project status](#project-status)
- [Documentation](#documentation)
- [Contributing](#contributing)
- [License](#license)

## Features

| Area | What you get |
|---|---|
| **Flow ingest** | NetFlow v5, NetFlow v9, IPFIX (UDP 2055 and 4739) and sFlow v5 flow and counter samples (UDP 6343). Per-exporter template cache. Optional exporter allowlist. |
| **Authoritative rates** | Interface bytes/sec come from sFlow counter-sample diffs and fall back to flow buckets only when no counters exist. Every response says which it used (`"source": "counters" \| "flows"`). |
| **Device monitoring** | On-demand and scheduled SNMP v2c/v3 walks: inventory, interfaces and which port-channel each is a member of, BGP peers (per VRF), LLDP neighbors, and CPU, memory and storage. Subnet scan and discovery. Reusable credential profiles. |
| **Device syslog** | RFC 3164 and RFC 5424 syslog over UDP 514, shown on each device's Logs tab beside its flows and counters: link flaps, BGP changes, config commits, reloads. Kept 14 days by default, rate-limited per sender. It is event context for a device, not a log search product. |
| **Credential security** | SNMP and webhook secrets are encrypted at rest with AES-256-GCM under an HKDF-SHA256 key. The master key is resolved from `env:`, `file:` or Azure Key Vault (`kv:`). |
| **Alerting** | 11 built-in rules (below) with per-instance scoping and parameters, preview before saving, dedup and grouping, ack/close, and Slack, Microsoft Teams, PagerDuty and generic HTTP webhooks with retry. A single active evaluator is chosen by a ClickHouse-backed leader lease. |
| **Dashboard** | React 19 SPA with Overview, Flows, Devices, Alerts and Settings tabs; filters are kept in the URL; light and dark themes. |
| **Access control** | Shared or per-user API tokens with read, write and admin scopes, OIDC single sign-on (Entra ID, Okta, Auth0, Keycloak…) and an audit log of settings changes. |
| **No silent loss** | Every dropped datagram, missing template, failed insert and failed walk increments a Prometheus counter. |

<details>
<summary><b>Built-in alert rules</b></summary>

| Rule | Default severity | Fires when |
|---|---|---|
| `exporter_silent` | critical | An exporter stops sending flows |
| `heavy_talker` | warning | A host exceeds a byte threshold in a window |
| `top_talker_baseline_anomaly` | warning | A top talker deviates from its trailing baseline. An anomaly by default: listed under Flows → Anomalies, not in Alerts, and not notified (any rule can be switched either way in Settings). Each one names the device that reported most of it |
| `anomaly_burst` | warning | Many anomalies open on one device at once: at least 10 distinct ones within an hour by default. The alert that anomalies can raise |
| `bgp_neighbor_down` | critical | A BGP session leaves Established |
| `device_unreachable` | critical | A device stops answering SNMP |
| `device_cpu_high` | warning | CPU above threshold |
| `device_memory_high` | warning | Memory above threshold |
| `device_storage_high` | warning | Storage above threshold |
| `device_hardware_fault` | warning (critical for a power supply) | The newest walk reports a power supply in FAULT, or a fan or other sensor that reports itself broken; optionally a temperature over a threshold (°C, off by default). Optics are left out |
| `interface_oper_status_change` | warning | An interface changes operational state (debounced) |
| `interface_utilization_high` | warning | Utilisation above a percentage of ifSpeed |
| `interface_errors_rate` | warning | Errors or discards per minute above threshold |

Defaults and parameters are in [`internal/alerteng/`](internal/alerteng); each rule can be tuned in **Settings → Alert rules**.

</details>

## Architecture

```mermaid
flowchart LR
    subgraph Network
        SW[Switches / routers]
    end

    subgraph FlowScope
        ING["ingest<br/>UDP 2055 · 4739 · 6343 · 514"]
        SNMP["snmp<br/>walk scheduler"]
        ALERT["alert<br/>rules + notifier<br/>(leader-elected)"]
        API["api<br/>REST · OIDC · :8080"]
        WEB["web<br/>React SPA · nginx :80"]
        INIT["init<br/>migrations (one-shot)"]
        CH[(ClickHouse)]
    end

    SW -- "NetFlow / IPFIX / sFlow" --> ING
    SNMP -- "SNMP v2c/v3" --> SW
    ING --> CH
    SNMP --> CH
    ALERT <--> CH
    API <--> CH
    INIT --> CH
    WEB -- "/api/*" --> API
    ALERT -- webhooks --> HOOK[Slack · Teams · PagerDuty · HTTP]
```

| Service | Source | Ports | Role |
|---|---|---|---|
| `ingest` | [`cmd/ingest`](cmd/ingest) | 2055/udp, 4739/udp, 6343/udp, 514/udp (syslog; the container listens on 5514), 9100/tcp | UDP receivers. Parsers call `record.Emit`, the single fan-out point, which feeds the in-memory hot ring and the ClickHouse batchers. Device syslog has its own fan-out point and batcher. |
| `snmp` | [`cmd/snmp`](cmd/snmp) | 9102/tcp | Worker pool for scheduled and on-demand walks. |
| `alert` | [`cmd/alert`](cmd/alert) | 9101/tcp | Rule evaluation loop and webhook dispatcher. Runs on one replica at a time via [`internal/leaderlease`](internal/leaderlease). |
| `api` | [`cmd/api`](cmd/api) | 8080/tcp | Stateless REST API (chi), authentication and settings. |
| `web` | [`web/`](web) | 80/tcp | React SPA served by nginx; `/api/*` is proxied to `api`. |
| `init` | [`cmd/init`](cmd/init) | — | Forward-only, idempotent schema migrations and retention TTLs; runs before the other services start. |
| `synth` | [`cmd/synth`](cmd/synth) | — | Synthetic NetFlow v5/v9, sFlow and syslog generator for testing. |

The design rationale is in [VISION.md](VISION.md). The code layout and engineering rules are in [CLAUDE.md](CLAUDE.md).

## Quick start

**Prerequisites:** Docker with Compose v2, `make` and `openssl`. Go 1.26+ is needed only for the synthetic traffic generator.

```bash
git clone https://github.com/dlambert-xbp/flowscope.git
cd flowscope

make bootstrap-secrets     # one time: creates secrets/snmp_master (gitignored)
docker compose up --build
```

The stack is ready when you see:

```
flowscope-ingest      | clickhouse migrations applied
flowscope-ingest      | flowscope ingest started
flowscope-api         | flowscope api started addr=:8080
```

To fill the views without a real network, send synthetic traffic from a second terminal:

```bash
go run ./cmd/synth -- --target 127.0.0.1:2055 --rate 5000 --duration 60s
```

Add `--syslog-target 127.0.0.1:514 --syslog-rate 5` to send device syslog messages as well. They are stored under the address they are sent from (this machine's, as the stack sees it), so they appear on the Logs tab of the device with that address; NetFlow from the same command is stored under the same address.

| Open | URL |
|---|---|
| Dashboard | <http://localhost/> |
| JSON API | <http://localhost:8080/api/summary> |
| Prometheus metrics | `:9100` ingest · `:9101` alert · `:9102` snmp |

`docker compose down` stops the stack and keeps the data. `docker compose down -v` also deletes the ClickHouse volume.

> [!WARNING]
> With no token or OIDC configured, the API accepts **unauthenticated** requests (see [Security](#security)). Do not expose a default stack outside a trusted network.

Native builds, an Azure ClickHouse VM and troubleshooting are covered in [BUILD.md](BUILD.md).

## Configuring exporters

Replace `<collector-ip>` with the address of the host running `ingest`.

<details open>
<summary><b>Arista EOS: sFlow (recommended)</b></summary>

```
configure
sflow source-interface Management1
sflow destination <collector-ip> 6343
sflow polling-interval 10
sflow sample 10000
sflow run
end
```

`polling-interval 10` sends absolute interface counters every 10 s. FlowScope diffs them to get exact bytes/sec.

</details>

<details>
<summary><b>Arista EOS: IPFIX</b></summary>

```
flow tracking hardware
   tracker FLOWSCOPE
      record export on inactive timeout 15
      record export on interval 60
      exporter FLOWSCOPE_EXP
         collector <collector-ip> port 4739
         format ipfix version 10
         template interval 5000
   no shutdown
!
interface Ethernet1
   flow tracker hardware FLOWSCOPE
```

</details>

<details>
<summary><b>Cisco IOS / IOS-XE: NetFlow v9</b></summary>

```
flow exporter FLOWSCOPE
 destination <collector-ip>
 transport udp 2055
 template data timeout 60
!
flow monitor FM
 exporter FLOWSCOPE
 record netflow ipv4 original-input
!
interface GigabitEthernet0/1
 ip flow monitor FM input
 ip flow monitor FM output
```

</details>

<details>
<summary><b>Arista EOS: syslog</b></summary>

```
configure
logging host <collector-ip>
logging source-interface Management1
logging trap informational
end
```

Use the same source interface as `sflow source-interface` (or the flow exporter's). See the note on source addresses below.

</details>

<details>
<summary><b>Cisco IOS / IOS-XE: syslog</b></summary>

```
logging host <collector-ip> transport udp port 514
logging source-interface GigabitEthernet0/0
logging trap informational
service timestamps log datetime msec show-timezone year
```

</details>

<details>
<summary><b>Linux test source</b></summary>

```bash
sudo apt install softflowd
sudo softflowd -i eth0 -n <collector-ip>:2055 -v 9
```

</details>

> [!NOTE]
> **Syslog source address.** A message is stored under the UDP source address it arrives from, and a device's Logs tab shows the messages stored under the device's own address: the UDP source for NetFlow and IPFIX, the sFlow agent address for sFlow. Point `logging source-interface` at the interface that owns that address. If syslog leaves from another address, the messages are still stored but sit under that address and do not appear on the device's Logs tab; ignoring the device does not stop them; and with a non-empty exporter allowlist they are refused (and counted) unless that address is on the list too. Syslog is UDP only (devices send to port 514), and each sender is limited to `FLOWSCOPE_SYSLOG_RATE_PER_SENDER` messages a second.

> [!TIP]
> At high flow rates, raise the host's `net.core.rmem_max` to at least 8 MiB so UDP bursts are not dropped by the kernel. `ingest` logs a warning when its requested buffer is capped. See [BUILD.md → Common issues](BUILD.md#common-issues).

## Configuration

All services are configured with environment variables. Secret-bearing variables ending in `_REF` accept `env:VAR`, `file:/path` or `kv:https://<vault>.vault.azure.net/secrets/<name>` and are resolved by [`internal/secrets`](internal/secrets).

| Variable | Service | Default | Purpose |
|---|---|---|---|
| `FLOWSCOPE_CLICKHOUSE_DSN` | all | — | ClickHouse DSN (required by `api`; `ingest` runs ring-only without it) |
| `FLOWSCOPE_LOG_LEVEL` | all | `info` | `debug` / `info` / `warn` / `error` |
| `FLOWSCOPE_NETFLOW_ADDR` | ingest | `:2055` | NetFlow v5/v9/IPFIX listener |
| `FLOWSCOPE_IPFIX_ADDR` | ingest | `:4739` | IPFIX listener (`off` disables) |
| `FLOWSCOPE_SFLOW_ADDR` | ingest | `:6343` | sFlow v5 listener |
| `FLOWSCOPE_SYSLOG_ADDR` | ingest | `:5514` | Device syslog listener, UDP (`off` disables). Devices send to 514; `docker-compose.yml` and the Helm Service map 514 to this port, because the image runs as a non-root user. On compose, `FLOWSCOPE_SYSLOG_HOST_PORT` moves the host side if 514 is taken |
| `FLOWSCOPE_SYSLOG_RATE_PER_SENDER` | ingest | `20` | Syslog messages per second accepted from one sender, with bursts of ten times that; the rest are dropped and counted. `0` = no limit. Per ingest replica |
| `FLOWSCOPE_METRICS_ADDR` | ingest | `:9100` | `/metrics` and `/health/ingest` |
| `FLOWSCOPE_UDP_RCVBUF_BYTES` | ingest | 8 MiB | Socket receive buffer per listener (`0` = kernel default) |
| `FLOWSCOPE_FLOW_BUFFER_MAX_ROWS` | ingest | `250000` | Rows held while ClickHouse is slow before new rows are dropped and counted |
| `FLOWSCOPE_HTTP_ADDR` | api | `:8080` | API listen address |
| `FLOWSCOPE_AUTH_MODE` | api | `required` | `required`: a request without a valid credential gets 401, and the api refuses to start when no credential source exists (no shared token, no session key, no active API token). `open`: requests are served unauthenticated while no credential is configured, counted in `flowscope_api_unauth_requests_total`; `docker-compose.yml` sets this. Any other value refuses to start |
| `FLOWSCOPE_AUTH_TOKEN_REF` | api | — | Shared bootstrap API token |
| `FLOWSCOPE_SESSION_KEY_REF` | api | — | Session-cookie signing key; enables OIDC login |
| `FLOWSCOPE_INGEST_HEALTH_URL` | api | `http://flowscope-ingest:9100/health/ingest` | Where the api reads ingest health from |
| `FLOWSCOPE_SNMP_KEY_REF` | api, snmp, alert | — | Master key for credential encryption. **Must stay constant**: rotating it invalidates every stored secret |
| `FLOWSCOPE_SNMP_WORKERS` | snmp | `8` | Walk worker pool size |
| `FLOWSCOPE_SNMP_INTERVAL` | snmp | `15m` | Scheduled walk cadence |
| `FLOWSCOPE_SNMP_COMMUNITY` | snmp | `public` | Legacy fallback community when no stored credential matches |
| `FLOWSCOPE_SNMP_MOCK` | snmp | — | `1` = mock SNMP client (CI / demos) |
| `FLOWSCOPE_ALERT_TICK` | alert | `10s` | Rule evaluation interval |
| `FLOWSCOPE_ALERT_STABILITY` | alert | `60s` | How long a condition must hold before it fires |
| `FLOWSCOPE_ALERT_LEASE_TTL` | alert | `30s` | Leader lease lifetime |
| `FLOWSCOPE_ALERT_LEASE_RENEW` | alert | `10s` | Leader lease renewal interval |
| `FLOWSCOPE_NOTIFIER_TICK` | alert | `5s` | Webhook dispatch interval |

`FLOWSCOPE_SNMP_KEY`, `FLOWSCOPE_SESSION_KEY` and `FLOWSCOPE_AUTH_TOKEN` (plaintext) are still accepted but log a deprecation warning. Settings stored in the database (retention, allowlist, webhooks, OIDC, alert rules) are edited in **Settings** in the UI.

## Security

- **Authentication.** API tokens (`X-Auth-Token`) with `read`, `write` and `admin` scopes, minted in **Settings → Auth & tokens**, plus optional OIDC SSO. See [docs/oidc-setup.md](docs/oidc-setup.md). When the api requires a credential and the browser has none that works, the UI shows a sign-in page instead of the dashboard: paste an API token (it is checked before it is stored in the browser), or use **Sign in with SSO** when OIDC is enabled. A session that stops working mid-use returns to the same page; **sign out** is in the header chip.
- **Who SSO admits.** A sign-in the identity provider accepts is still refused unless its email is verified and its domain is in **allowed domains** (exact match; for Google the `hd` claim must be allowed too). SSO cannot be enabled with no allowed domain. A signed-in user gets **default access** (`read` unless changed); addresses in **admin emails** get `admin`. All four settings are in **Settings → Auth & tokens → OIDC SSO**. Refused sign-ins are counted in `flowscope_auth_oidc_rejected_total{reason}` and logged with the reason and the domain. Restrict the provider's own consent screen to your organisation as well, and keep an admin API token as the break-glass path. Changing these settings does not end sessions already issued (24 hours at most; rotating `FLOWSCOPE_SESSION_KEY_REF` ends them all). **Google:** issuer `https://accounts.google.com`, redirect URI `https://<host>/auth/callback` (Google requires HTTPS and a hostname, not an IP address), consent screen user type *Internal*.
- **Closed by default.** The api requires a credential (`FLOWSCOPE_AUTH_MODE=required`) and refuses to start when none is configured. `FLOWSCOPE_AUTH_MODE=open`, which the development `docker-compose.yml` sets, serves requests unauthenticated while no shared token, minted token or OIDC session key exists: they pass as `unauth-bypass`, are recorded that way in the audit log, are counted in `flowscope_api_unauth_requests_total`, and the UI shows an "API open" marker. Do not expose an open deployment to a network you do not trust. In `required` mode, minted API tokens alone are not a durable credential source: only active ones count at startup, so once the last one is revoked or expires the api refuses to start on its next restart. Keep a shared token (`FLOWSCOPE_AUTH_TOKEN_REF`) or an OIDC session key configured. **Upgrading a compose host:** `flowscope-rollout.sh deploy` replaces images only, so a host that ran with no credential must add a credential, or `FLOWSCOPE_AUTH_MODE: "open"`, to the api service in its own compose file before rolling out an api image with this default; otherwise the new api exits at startup and the rollout reverts.
- **Secrets at rest.** SNMP communities, v3 keys and webhook secrets are encrypted with AES-256-GCM. The master key never belongs in source control; `secrets/` is gitignored.
- **TLS** is terminated at the edge (Application Gateway, nginx, Caddy). Services speak plain HTTP inside the cluster. The live stream (`/api/stream`) is a WebSocket: the edge must allow the upgrade and pass the browser's `Host` header through unchanged, because the api refuses a WebSocket whose `Origin` is not the host it was sent to. An edge that does not leaves the UI polling, and shows as `flowscope_api_stream_rejected_total{reason="origin"}` on the api.
- **Data residency.** The only outbound traffic is what you configure: webhook URLs and the devices you poll.
- **Supply chain.** Third-party GitHub Actions are pinned to commit SHAs. Service and web images are signed with cosign (keyless) on `main` and on release tags.

To report a vulnerability, follow [SECURITY.md](SECURITY.md) rather than opening a public issue.

## REST API

Every endpoint returns JSON. Most read endpoints accept `?exporter=<ip>`, and flow and timeseries endpoints also accept `?ifindex=<n>`. Routes are registered in [`cmd/api/main.go`](cmd/api/main.go) and described in [`api/openapi.yaml`](api/openapi.yaml); the `TestOpenAPIContract` unit test fails when the two list different routes. A TypeScript client generated from the spec is still to come ([#80](https://github.com/dlambert-xbp/flowscope/issues/80)).

| Group | Endpoints |
|---|---|
| Summary & health | `GET /api/summary` · `/api/health/{ingest,storage,exporters,streams}` · `/healthz` · `/healthcheck` (for a load balancer or ingress probe: 200 with `{"status":"ok"}` when web and api are both answering; needs no sign-in and does not query ClickHouse) |
| Flows | `GET /api/flows/{recent,list,timeseries,flags-timeseries}` · `GET /api/flows/export.csv` (every matching row as CSV, streamed; no row limit unless `limit=N` is given) · `GET /api/flows/export/count` (how many rows that is) |
| Top-N | `GET /api/top/{talkers,services,protocols,conversations,interfaces,asn}` |
| Devices | `GET /api/devices` · `/api/devices/{exporter}` · `…/{inventory,bgp,neighbors,resources}` · `POST …/snmp/walk` · `GET /api/topology` (the neighbour graph, one edge per physical link) · `GET /api/topology/trace?src_addr=&dst_addr=` (which devices carried a conversation, in path order, each with its own counts; reads at most 6 hours) |
| Interfaces | `GET /api/interfaces` · `/api/interfaces/{exporter}/{ifindex}/timeseries?seconds=N` |
| Search | `GET /api/search?q=<text>&limit=N` (devices by name or address, interfaces by name or description; per-group limit, default 8, max 25) |
| Alerts | `GET /api/alerts` · `/api/alerts/summary` (both without anomalies) · `GET /api/anomalies?hours=N` (the alerts whose rule has the class anomaly: listed under Flows → Anomalies, never notified; `exporter=`, `addr=` and `from=&to=` narrow it to a device, an address or a window) · `POST /api/alerts/{id}/{ack,close}` · CRUD + preview on `/api/alerts/instances` · `/api/alerts/templates` |
| SNMP | Credentials (`/api/snmp/credentials/{exporter}`, `…/test`), profiles (`/api/snmp/profiles`), discovery (`/api/snmp/scan`, `…/{id}/commit`) |
| Services | `/api/services/{library,lookup,custom}` |
| Settings | `/api/settings/{general,advanced,alert-rules,tokens,oidc,audit}` · `/api/settings/exporters/allowlist` · `/api/settings/integrations/webhooks` · `GET /api/config/effective` |
| Auth | `GET /auth/login` · `/auth/callback` · `/auth/me` · `POST /auth/logout` |

```bash
curl -s -H "X-Auth-Token: $TOKEN" "http://localhost:8080/api/top/talkers?exporter=10.0.0.1" | jq
```

## Observability

Every service exposes Prometheus `/metrics`. Counters that show where data was lost or work failed include:

| Metric | Meaning |
|---|---|
| `flowscope_udp_socket_drops_total` | Datagrams dropped by the kernel (receive buffer full) |
| `flowscope_batch_rows_dropped_total{table,reason}` | Rows not written: buffer at its cap, insert failed or timed out |
| `flowscope_template_cache_misses_total` | NetFlow v9 / IPFIX data that arrived before its template |
| `flowscope_snmp_replies_lost_total{exporter}` | SNMP replies that never arrived (often IP fragmentation) |
| `flowscope_snmp_walk_failures_total{stage}` | Walk stages that failed or returned incomplete tables |
| `flowscope_flow_export_aborted_total{reason}` | Flow CSV exports cut off after the download began (the connection is dropped, so the download fails instead of saving a short file) |

The **Overview** tab and `GET /api/health/*` show the same signals in the UI.

## Development

| Need | Version |
|---|---|
| Go | 1.26+ |
| Node.js | 20+ |
| Docker | Compose v2 |

```bash
# Backend
go build ./...                              # all binaries
go test -race ./...                         # unit tests (race detector required)
go test -tags=integration ./...             # integration tests (need a Docker daemon)
golangci-lint run

# Frontend (web/)
npm install
npm run dev                                 # Vite on :5173, proxies /api to :8080
npm run typecheck                           # tsc --noEmit
npm run lint                                # tsc --noEmit (same check today)
npm test                                    # Vitest unit tests (src/**/*.test.{ts,tsx})
npm run build
npm run e2e                                 # Playwright (needs the compose stack running)
```

A typical loop: `docker compose up clickhouse`, then `go run ./cmd/api` with `FLOWSCOPE_CLICKHOUSE_DSN=clickhouse://flowscope:flowscope@localhost:9000/flowscope` and `FLOWSCOPE_AUTH_MODE=open` (or a token in `FLOWSCOPE_AUTH_TOKEN_REF`), then `npm run dev`.

**Engineering rules** (full text in [CLAUDE.md](CLAUDE.md#working-agreement)):

- All flow records go through `record.Emit`; all SNMP goes through the worker pool; all alerts go through the engine.
- Every new failure mode gets a Prometheus counter in the same PR.
- Parser changes need a golden test; schema changes need a forward-only, idempotent migration and a migration test.
- No browser pop-ups: use the in-app `Dialog` / `AlertDialog` / `Prompt` primitives.
- A new `cmd/<service>` needs a Helm template and a container-matrix entry.

## Continuous integration

Workflows run on every pull request and on pushes to `main`.

| Workflow | Checks |
|---|---|
| [`ci-go`](.github/workflows/ci-go.yml) | `go vet`, `golangci-lint`, `go test -race`, integration tests against a real ClickHouse |
| [`ci-web`](.github/workflows/ci-web.yml) | `npm ci`, `npm run typecheck` and `npm run lint` (both `tsc --noEmit`), `npm test` (Vitest unit tests), production build |
| [`ci-e2e-playwright`](.github/workflows/ci-e2e-playwright.yml) | Brings up the compose stack and runs the Playwright smoke suite ([`web/playwright/`](web/playwright)) |
| [`ci-container`](.github/workflows/ci-container.yml) | Builds the service and web images; on `main` / `v*` tags pushes them to GHCR and signs them with cosign |
| [`ci-helm`](.github/workflows/ci-helm.yml) | `helm lint` and `helm template` with default and non-default values (runs only when the chart changes) |

## Deployment

| Target | Status | Where |
|---|---|---|
| Docker Compose (dev / single host) | ✅ Supported | [`docker-compose.yml`](docker-compose.yml) |
| Single-VM appliance with rolling updates | ✅ Supported | [`deploy/compose/flowscope-rollout.sh`](deploy/compose/flowscope-rollout.sh) |
| ClickHouse data tier on an Azure VM | ✅ Supported | [`deploy/infra/`](deploy/infra) (Bicep + cloud-init), see [BUILD.md](BUILD.md#level-3--self-hosted-clickhouse-vm-on-azure) |
| Kubernetes (AKS) via Helm | 🚧 Untested | [`deploy/helm/flowscope/`](deploy/helm/flowscope): templates for every service, rendered in CI; the completed chart has not been smoke-tested on a cluster yet; see the [chart README](deploy/helm/flowscope/README.md) ([#79](https://github.com/dlambert-xbp/flowscope/issues/79)) |

## Project status

**Working today:** flow ingest for every supported protocol, counter-accurate interface rates, SNMP v2c/v3 walks with BGP, LLDP and resource tables, discovery scan, encrypted credential and webhook storage, 11 alert rules with webhook notifications and a leader-elected evaluator, API tokens, OIDC SSO, audit log, exporter allowlist, configurable retention, and the full dashboard.

**Known gaps and planned work** (tracked as issues):

| Issue | Topic |
|---|---|
| [#77](https://github.com/dlambert-xbp/flowscope/issues/77) | Choose and add a license |
| [#78](https://github.com/dlambert-xbp/flowscope/issues/78) | Fail-closed API auth; resolve the auth token through `internal/secrets` |
| [#79](https://github.com/dlambert-xbp/flowscope/issues/79) | Prove the Helm chart on a cluster (kind / AKS smoke test) |
| [#80](https://github.com/dlambert-xbp/flowscope/issues/80) | TypeScript client generated from the OpenAPI spec (the spec and its contract test exist) |
| [#82](https://github.com/dlambert-xbp/flowscope/issues/82) | Build and sign the `web` image in CI |
| [#83](https://github.com/dlambert-xbp/flowscope/issues/83) | Bring CLAUDE.md, BUILD.md and TASKS.md up to date |
| [#84](https://github.com/dlambert-xbp/flowscope/issues/84) | WebSocket live stream (`/api/stream`) |
| [#85](https://github.com/dlambert-xbp/flowscope/issues/85) | gNMI streaming telemetry (Phase 3) |

Longer-term direction (multi-replica ClickHouse with Keeper, cold-tier storage, Flows and Monitoring workspaces, GeoIP enrichment) is described in [VISION.md](VISION.md).

> The original single-file Python collector is preserved on the [`v1` branch](https://github.com/dlambert-xbp/flowscope/tree/v1).

## Documentation

| Document | Contents |
|---|---|
| [VISION.md](VISION.md) | Product vision, principles and roadmap |
| [BUILD.md](BUILD.md) | Build levels, local stack, Azure ClickHouse VM, troubleshooting |
| [CLAUDE.md](CLAUDE.md) | Code layout, architecture rules, working agreement |
| [docs/oidc-setup.md](docs/oidc-setup.md) | Configuring OIDC single sign-on |
| [docs/architecture.html](docs/architecture.html) | Architecture deep-dive |
| [docs/kubernetes.html](docs/kubernetes.html) | Kubernetes deployment notes |
| [docs/snmp-credential-resolution.html](docs/snmp-credential-resolution.html) | How SNMP credentials are chosen per device |
| [web/playwright/README.md](web/playwright/README.md) | Running the end-to-end suite |
| [test/integration/README.md](test/integration/README.md) | Running integration tests |

## Contributing

1. Branch from `main` and open a pull request; all CI workflows must pass. See [CONTRIBUTING.md](CONTRIBUTING.md).
2. Follow the [working agreement](CLAUDE.md#working-agreement): race-clean tests, golden tests for parsers, migrations with tests, a counter for every new failure mode.
3. Report bugs and feature requests in [Issues](https://github.com/dlambert-xbp/flowscope/issues); report vulnerabilities as described in [SECURITY.md](SECURITY.md).

## License

No license has been chosen yet, so all rights are reserved by the author. Choosing one is tracked in [#77](https://github.com/dlambert-xbp/flowscope/issues/77).
