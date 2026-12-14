## What and why

<!-- What this changes and the issue it resolves (e.g. "Closes #123"). -->

## How it was tested

<!-- Commands run and their result. Say what you could not test. -->

## Checklist

- [ ] `go test -race ./...` passes; new shared state names its lock
- [ ] Parser change: parser test added or updated
- [ ] Schema change: new forward-only, idempotent migration plus a migration test
- [ ] New failure mode: Prometheus counter added in this PR
- [ ] UI change: no `window.prompt` / `confirm` / `alert`; state updates before the fetch
- [ ] User journey change: Playwright spec updated, selecting by `data-testid`
- [ ] New `cmd/<service>`: Helm templates and `ci-container` matrix updated
- [ ] New or bumped GitHub Action: pinned to a full commit SHA with a version comment
- [ ] No real hostnames, addresses or credentials in code, tests, docs or screenshots
- [ ] Anything uncertain or unverified is written down above
