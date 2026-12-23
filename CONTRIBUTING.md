# Contributing to FlowScope

Bugs and feature requests go in [Issues](https://github.com/dlambert-xbp/flowscope/issues). Suspected vulnerabilities do not: follow [SECURITY.md](SECURITY.md).

The full rules are in [CLAUDE.md](CLAUDE.md#working-agreement); build detail is in [BUILD.md](BUILD.md). This page is the short version.

## Prerequisites

Go 1.26+, Node.js 20+, and Docker with Compose v2 for the local stack, integration tests and the end-to-end suite.

## Build and test

Backend, from the repository root:

```bash
go build ./...
go vet ./...
go test -race ./...                      # unit tests; the race detector is required
go test -tags=integration ./...          # integration tests; need a Docker daemon
golangci-lint run
```

Frontend, from `web/`:

```bash
npm install
npm run dev                              # Vite dev server, proxies /api to :8080
npm run lint                             # tsc --noEmit
npm run build
npm run e2e                              # Playwright; needs the compose stack running
```

Local stack:

```bash
make bootstrap-secrets                   # first time only: creates secrets/snmp_master
docker compose up --build
go run ./cmd/synth -- --target 127.0.0.1:2055 --rate 5000 --duration 10s
```

See [test/integration/README.md](test/integration/README.md) and [web/playwright/README.md](web/playwright/README.md) for the two slower suites.

## Working agreement

- **99% confidence.** Be sure a change is correct and complete before making it. If you are not, say what is uncertain in the pull request instead of guessing.
- **Tests gate merges.** A parser change adds or updates a parser test. A schema change includes the migration and a migration test. A change to a critical user journey updates the Playwright spec.
- **Race detector.** `go test -race ./...` must pass. New shared state names the lock that guards it.
- **No silent failures.** Every dropped packet, malformed template or failed walk increments a Prometheus counter. A new failure mode gets its counter in the same pull request.
- **One fan-out point per data type.** Flows go through `record.Emit`, SNMP through the worker pool, alerts through the engine.
- **Migrations are forward-only and idempotent.** Add a new numbered file under `internal/store/migrations/`; never edit one that has shipped.
- **No browser pop-ups.** Use the in-app dialog primitives, never `window.prompt`, `confirm` or `alert`.
- **Render on state change.** Click handlers update local state before awaiting a fetch.
- **Playwright selects by `data-testid`.** Never by visible text or CSS class; add the attribute to the component in the same pull request.
- **A new `cmd/<service>`** needs templates in `deploy/helm/flowscope/` and an entry in the `ci-container` matrix.
- **Nothing private in the repository.** No real hostnames, addresses, credentials or captured customer traffic; use documentation ranges such as `192.0.2.0/24` in examples.

## Pull requests

FlowScope is licensed under [Apache-2.0](LICENSE). By opening a pull request you agree that your contribution is licensed under it too (section 5 of the license).

1. Branch from `main` and open the pull request against `main`.
2. Keep it to one change, and say what you tested and what you could not.
3. Third-party GitHub Actions are pinned to a full commit SHA with a version comment.
4. Every workflow that runs must pass:

| Workflow | Checks |
|---|---|
| `ci-go` | `go vet`, `go test -race`, `golangci-lint` (new issues only), integration tests |
| `ci-web` | install, `tsc --noEmit`, production build |
| `ci-e2e-playwright` | compose stack plus the Playwright suite |
| `ci-container` | builds each service image (no push on pull requests) |
| `ci-helm` | `helm lint` and `helm template`, only when the chart changes |
