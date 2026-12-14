# Security policy

## Supported versions

FlowScope is pre-release. Only the current `main` branch receives security fixes; there are no maintained release branches yet.

## Reporting a vulnerability

Please do not open a public issue for a suspected vulnerability.

Report it through GitHub private vulnerability reporting: open the repository's **Security** tab and choose **Report a vulnerability**, or go straight to <https://github.com/dlambert-xbp/flowscope/security/advisories/new>. The report is visible only to you and the maintainers.

Include as much of the following as you can:

- The commit or image tag you tested, and how FlowScope was deployed (Docker Compose, Helm, something else).
- The affected service (`ingest`, `api`, `alert`, `snmp`) or the web UI.
- Steps to reproduce, or a proof of concept.
- What an attacker gains, and what access they need first (network position, an API token and its scope, a signed-in session).
- Relevant configuration, with secrets, addresses and device names removed.

## What to expect

Reports are handled on a best-effort basis. There is no guaranteed response or fix time. Fixes for accepted reports land on `main`.

## Scope

Areas of particular interest:

- **Credential storage.** SNMP communities, SNMP v3 keys and webhook secrets are encrypted at rest with AES-256-GCM under a master key. Anything that exposes the plaintext, the master key, or lets one credential be read or replaced without the right scope.
- **API authentication and authorisation.** `X-Auth-Token` tokens with `read`, `write` and `admin` scopes, and optional OIDC sign-in. Bypasses, scope escalation, session handling and audit-log gaps.
- **Ingest listeners.** The NetFlow / IPFIX and sFlow UDP listeners parse datagrams from the network. Crashes, unbounded memory or CPU use, or state corruption caused by crafted packets.

Already known, and tracked publicly:

- With no shared token, minted token or OIDC session key configured, the API lets requests through unauthenticated ([#78](https://github.com/dlambert-xbp/flowscope/issues/78)).
- TLS is terminated in front of FlowScope by design; the services speak plain HTTP to each other.

Findings that depend on a deployment exposing the services directly to an untrusted network without the documented edge proxy, or on a credential the reporter was already given, are lower priority but still welcome.
