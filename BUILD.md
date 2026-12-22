# Building FlowScope

This is the operator's build manual for the v1 (Go + ClickHouse + React) line of FlowScope. The Python-era stack lives on the [`v1` branch](https://github.com/dlambert-xbp/flowscope/tree/v1).

There are three levels you can build at, in increasing fidelity:

| Level | What you get | Time | Needs |
|---|---|---|---|
| **1 — Native** | Go binaries + tests + React bundle, no DB | seconds | Go 1.26+, Node 20+ |
| **2 — Local Docker stack** | ClickHouse + all four Go services + the SPA, real end-to-end | ~1 min | Docker Desktop |
| **3 — Self-hosted ClickHouse on Azure** | Production data tier on a Premium SSD VM | 3–5 min | Azure CLI, an Azure subscription |

Level 3 is the **data tier only**. To run the Go services and the SPA on Kubernetes, build the container images from this repo and install the Helm chart in [`deploy/helm/flowscope/`](deploy/helm/flowscope/README.md); the chart renders in CI, but the completed chart has not been smoke-tested on a cluster yet.

---

## Level 1 — Native binaries

Quickest verification that everything compiles and tests pass. No database, no containers.

```bash
go build ./...        # compiles cmd/{alert,api,ingest,init,snmp,synth} and every internal package
go test ./...         # unit tests: roughly 400 Test functions across cmd/api, cmd/ingest and internal/
go vet ./...          # static analysis
```

`go build ./...` only proves that everything compiles; it writes no binaries. To get one, build a single command, for example `go build -o bin/ingest ./cmd/ingest` (`bin/` is gitignored).

Roughly 100 more Test functions carry the `integration` build tag and start ClickHouse in Docker through testcontainers-go; run them with `go test -tags=integration ./...` (see [test/integration/README.md](test/integration/README.md)).

`cmd/ingest` will start without a ClickHouse DSN and run in ring-only mode — useful for parser testing without a database:

```bash
go run ./cmd/ingest
```

`cmd/api` requires a `FLOWSCOPE_CLICKHOUSE_DSN`; without one it exits immediately. For dev, point it at the compose ClickHouse:

```bash
FLOWSCOPE_AUTH_MODE=open FLOWSCOPE_CLICKHOUSE_DSN=clickhouse://flowscope:flowscope@localhost:9000/flowscope go run ./cmd/api
```

`cmd/synth` is standalone — it just sends UDP packets and doesn't care whether anything receives them:

```bash
go run ./cmd/synth --target 127.0.0.1:2055 --rate 5000 --duration 10s
```

Put the flags straight after the package path. With a `--` in between, Go stops parsing flags and synth runs on its defaults.

### React app

The SPA lives in `web/` and builds independently:

```bash
cd web
npm install
npm run dev          # Vite dev server on :5173 with HMR
npm run build        # production bundle into web/dist/
npm run lint         # tsc --noEmit
```

`npm run dev` proxies `/api/*` to `http://localhost:8080` (where `cmd/api` runs), so the typical local loop is: compose up ClickHouse → `go run ./cmd/api` → `npm run dev` in another terminal.

---

## Level 2 — Full local Docker stack

Brings up ClickHouse + all four Go services + the nginx-served React SPA. This is the everyday dev loop.

```bash
docker compose up --build
```

Wait for these log lines:

```
flowscope-clickhouse  | <Information> Application: Ready for connections
flowscope-ingest      | clickhouse migrations applied
flowscope-ingest      | flowscope ingest started
flowscope-api         | flowscope api started addr=:8080
flowscope-alert       | alert engine starting
flowscope-snmp        | snmp service starting
```

Exposed ports:

| Port | Service |
|---|---|
| 80/tcp | nginx → React SPA + reverse proxy to `api:8080` |
| 8080/tcp | `cmd/api` direct (REST/JSON) |
| 2055/udp | NetFlow v5/v9/IPFIX |
| 6343/udp | sFlow v5 |
| 4739/udp | IPFIX (standard port) |
| 514/udp | Device syslog (mapped to 5514 in the ingest container; `FLOWSCOPE_SYSLOG_HOST_PORT` changes the host port) |
| 9100/tcp | ingest Prometheus `/metrics` |
| 9101/tcp | alert Prometheus `/metrics` |
| 9102/tcp | snmp Prometheus `/metrics` |

In a second terminal, drive synthetic traffic:

```bash
go run ./cmd/synth --target localhost:2055 --rate 5000 --duration 30s
```

Verify rows landed:

```bash
docker compose exec clickhouse clickhouse-client \
  --user flowscope --password flowscope \
  --query "SELECT count(), uniq(exporter), formatReadableSize(sum(bytes)) FROM flowscope.flows"
```

Expected output after a 30s run at 5000 fps: `~150000  3  ~XX MiB`.

To shut down (preserving ClickHouse data):

```bash
docker compose down
```

To shut down and wipe all flow data:

```bash
docker compose down -v
```

---

## Level 3 — Self-hosted ClickHouse VM on Azure

Provisions a `Standard_D8s_v5` VM with a Premium SSD v2 data disk, Ubuntu 24.04, and cloud-init that installs ClickHouse, mounts the data disk, applies kernel tuning, disables transparent hugepages, and starts the systemd service. See [`deploy/infra/clickhouse-vm.bicep`](deploy/infra/clickhouse-vm.bicep) and [`deploy/infra/cloud-init.yaml`](deploy/infra/cloud-init.yaml).

This level provisions the **data tier**. The Go services and the SPA still run from container images you build from this repo (compose locally, or the [Helm chart](deploy/helm/flowscope/README.md) on AKS, which is not yet proven on a cluster).

**Prerequisites:** an Azure subscription, the `az` CLI logged in, an existing VNet + subnet for FlowScope.

```bash
az group create --name flowscope-rg --location eastus2

az deployment group create \
  --resource-group flowscope-rg \
  --template-file deploy/infra/clickhouse-vm.bicep \
  --parameters \
    vmName=flowscope-clickhouse-01 \
    subnetId=<your-subnet-resource-id> \
    adminPublicKey="$(cat ~/.ssh/id_ed25519.pub)" \
    clickhousePassword=<strong-secret-from-keyvault>
```

Cloud-init takes 3–5 minutes after deployment returns. SSH in to verify:

```bash
ssh flowscope@<vm-private-ip>
sudo systemctl status clickhouse-server
clickhouse-client --user flowscope --password '<password>' --query 'SELECT version()'
```

Point the Go services at it via `FLOWSCOPE_CLICKHOUSE_DSN=clickhouse://flowscope:<password>@<vm-ip>:9000/flowscope`.

---

## Viewing the dashboard

After `docker compose up`, the React SPA is served from <http://localhost/> via nginx, with `/api/*` proxied to `cmd/api`.

The two static design mocks in [`mock/`](mock/) are historical — they were the v1.0 design-language reference before the SPA was built. They still open standalone in any browser and are useful for comparing visual choices, but the SPA is the canonical thing now:

- [`mock/dashboard-final.html`](mock/dashboard-final.html) — the v1.0 reference
- [`mock/dashboard.html`](mock/dashboard.html) — earlier cleaner-enterprise variant

---

## Common issues

- **`docker compose up` hangs at "starting" for 20 seconds.** ClickHouse first boot. The healthcheck blocks the Go services until ClickHouse responds to `/ping`. Patience.
- **Port 2055 already in use.** Some other tool is binding the NetFlow port. On Windows: `Get-NetUDPEndpoint -LocalPort 2055`. On Linux/macOS: `lsof -i :2055`. Stop the other process or change `FLOWSCOPE_NETFLOW_ADDR` in [`docker-compose.yml`](docker-compose.yml).
- **Ingest will not start: UDP port 514 already in use.** Compose publishes host UDP 514 for device syslog, and a syslog daemon on the host (rsyslog or syslog-ng with UDP input turned on) may already hold it. Check with `sudo ss -lunp | grep ':514 '`. Either turn the daemon's UDP input off, or start the stack with another host port, `FLOWSCOPE_SYSLOG_HOST_PORT=5514 docker compose up -d`, and point the devices at that port. Inside the container ingest always listens on 5514.
- **Ingest logs `udp: kernel capped the receive buffer`.** The host's `net.core.rmem_max` is below the receive buffer ingest asks for on each UDP listener (`FLOWSCOPE_UDP_RCVBUF_BYTES`, default 8 MiB), so a burst from the exporters can overflow the socket and be dropped. Raise it to at least the warning's `rmem_max_needed`, then restart ingest, which sizes its sockets only at startup: `echo 'net.core.rmem_max = 8388608' | sudo tee /etc/sysctl.d/99-flowscope-udp.conf && sudo sysctl -p /etc/sysctl.d/99-flowscope-udp.conf && docker compose restart ingest`. The file name matters on Ubuntu's Azure images: they ship `/etc/sysctl.d/99-cloudimg-udp.conf`, which sets 1 MiB, and sysctl.d files apply in filename order with the last one winning, so a file that sorts before it is overridden at the next boot. The setting is host-wide, not per container; on Kubernetes it belongs to the node.
- **SNMP walks end `partial` and the snmp service logs `replies in a row lost`.** The device answers, but some of its replies never reach the collector. A reply larger than the path MTU leaves the device as IP fragments, and a firewall, NAT or load-balancing hop that mishandles fragments drops the whole reply. The walker asks for pages whose replies should fit in one packet of about 1,200 bytes, resends a lost one with a smaller page, and gives up on the walk after three losses in a row. `flowscope_snmp_replies_lost_total{exporter}` on the snmp service's `/metrics` counts every lost reply, and a partial walk keeps the last complete interface list rather than writing an incomplete one. A CPU, memory, storage or sensor table that cannot be read whole is left out of that walk the same way, and counted in `flowscope_snmp_walk_failures_total{stage="resources"}`; the device keeps its last readings. If a device stays partial, find the hop that drops its replies: compare the path MTU between the device and the collector with the reply sizes, and check the firewalls in between for fragment handling.
- **Webhooks stop arriving.** The alert service posts each opened or closed alert to every enabled webhook. It tries a post up to three times (a 4xx answer other than 408 or 429 is not retried) and writes one that still fails to the audit log; `flowscope_webhook_dispatch_failures_total{kind,reason}` on the alert service's `/metrics` (port 9101) counts those. If ClickHouse errors stop the dispatcher reading new alerts or its delivery ledger, it posts nothing until it can, counting each try in `flowscope_webhook_dispatcher_errors_total{stage}`, and then carries on from where it stopped. A delivery it could not record in the ledger is counted there too, as `stage="ledger_write"`; that alert may be posted twice.
- **Race detector unavailable on Windows.** `go test -race` requires cgo + a C compiler. CI on Linux runs it; locally on Windows, install MSYS2 / mingw-w64 or use WSL.
- **`docker compose build` fails on Go version mismatch.** The Dockerfiles expect `golang:1.26-alpine` matching `go.mod`'s directive. If you bump dependencies that require a newer Go, update both.
- **ClickHouse memory pressure on small dev hosts.** The official image wants ~1 GiB minimum. If Docker Desktop is starved, raise its memory limit in Settings → Resources.
- **`cmd/api` exits immediately with `FLOWSCOPE_CLICKHOUSE_DSN is required`.** Unlike `cmd/ingest`, the API does not have a no-DB mode. Set the DSN env var or run via compose.

---

## What is *not* yet buildable

- **`cmd/gnmi`** — streaming-telemetry ingest (Phase 3 in [VISION.md](VISION.md)). Neither `cmd/gnmi/` nor `internal/gnmix/` is in the tree.
- **Generated TypeScript client** — [api/openapi.yaml](api/openapi.yaml) exists and `TestOpenAPIContract` checks it against the routes in `cmd/api`, but a `make gen-client` target does not exist (issue #80); the TS client in [web/src/api.ts](web/src/api.ts) is hand-written. The [Makefile](Makefile) has two targets, `help` and `bootstrap-secrets`.
- **Live tail from the ingest hot ring** — `WS /api/stream` exists (`internal/stream`) and pushes the Overview and the live flow tail, but the tail is read from ClickHouse like `/api/flows/recent`: the api cannot reach the ingest replicas' in-memory rings (issue #84).
- **Helm chart for AKS, end to end** — [`deploy/helm/flowscope/`](deploy/helm/flowscope/) has templates for every service and renders in CI, but the kind smoke test in its [README](deploy/helm/flowscope/README.md) has not been run and the `web` image is not built in CI
- **Golden-pcap parser tests** — there are no captured pcaps in the tree; the NetFlow and sFlow parser tests build their packets in code (`internal/netflow/*_test.go`, `internal/sflow/parse_test.go`).

The full open-tasks list is in [TASKS.md](TASKS.md).
