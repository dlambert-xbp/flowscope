# FlowScope OIDC setup (Phase 2)

This guide walks an operator through wiring an OIDC-compliant identity
provider (Entra ID / Azure AD, Auth0, Okta, Google Workspace, Keycloak,
etc.) so users can sign in to FlowScope without pasting an X-Auth-Token.
OIDC is **additive**: shared-token and per-token auth keep working
exactly as they did before; OIDC is a new, higher-priority path.

## TL;DR

1. Register the app with your IdP. Redirect URI: `https://<host>/auth/callback`.
2. Set `FLOWSCOPE_SESSION_KEY_REF` on the `api` deployment (see below).
3. In **Settings → Auth & tokens → OIDC SSO**, paste issuer / client id /
   client secret / redirect URI, list the **allowed domains** (the email
   domains that may sign in), put your own address in **admin emails**,
   then flip **enabled** on. SSO cannot be enabled without an allowed
   domain. See [Who may sign in](#4-who-may-sign-in-and-what-they-may-do).
4. Click **sign in with SSO** to verify the round-trip works.

If anything goes wrong, flip the flag off and you're back to the
shared/per-token path — no data is lost.

Keep an admin API token (or the shared `FLOWSCOPE_AUTH_TOKEN_REF`) even
when everyone signs in with SSO. It is the break-glass path: the way
back into Settings if the provider is down or the SSO settings lock
you out.

## 1. Register an Entra ID app

In the Azure portal:

1. **Microsoft Entra ID → App registrations → New registration**
2. Name: `FlowScope`
3. Supported account types: usually *Accounts in this organizational
   directory only* (single tenant).
4. **Redirect URI**: platform = *Web*, value = `https://<your-flowscope-host>/auth/callback`.
5. Register. Copy the **Application (client) ID** and the **Directory (tenant) ID**.
6. **Certificates & secrets → New client secret**. Copy the generated
   value immediately — Entra ID shows it only once.
7. **API permissions** are already correct: Microsoft Graph →
   `User.Read` (delegated) is enough for the `email`, `profile`, and
   `openid` scopes FlowScope requests.

Two things about Entra ID and the sign-in policy
([section 4](#4-who-may-sign-in-and-what-they-may-do)):

- **Add the `email` claim.** Entra ID does not put `email` in the ID
  token unless asked: **Token configuration → Add optional claim → ID →
  email**. Without it every sign-in is refused with `no_email`.
- **Entra ID never sends `email_verified`.** FlowScope treats a missing
  `email_verified` as "not verified" and refuses the sign-in
  (`email_unverified`). For Entra ID, set **verified email** to *not
  required* in the OIDC settings. Do that only with a single-tenant app
  and the tenant-specific issuer
  (`https://login.microsoftonline.com/<tenant>/v2.0`): then every
  account comes from your directory, where an administrator controls
  the email attribute. With a multi-tenant app the `email` claim can be
  set by whoever runs the other tenant and must not be trusted.

For other providers (Auth0, Okta, Keycloak, …) the equivalent steps
are: create an OIDC application, set the redirect URI, copy the
issuer URL + client ID + client secret. The flow is the same.

### Google

- **Issuer:** `https://accounts.google.com`
- **Redirect URI:** `https://<host>/auth/callback`, added under
  *Authorized redirect URIs* of an OAuth client of type *Web
  application* (Google Cloud console → APIs & Services → Credentials).
  Google requires HTTPS and a hostname here: it does not accept a
  plain-HTTP URI or an IP address (only `http://localhost` is exempt),
  and the hostname must be under a public top-level domain (not
  `.local` or `.internal`; it does not have to resolve publicly). So
  the appliance needs a DNS name and TLS at the edge first.
- **Consent screen user type: Internal** (Google Auth Platform →
  Audience). Internal limits sign-in to accounts of your Google
  Workspace organisation at Google's side. Leave it Internal even
  though FlowScope checks the domain as well. With user type External,
  anyone with a Google account reaches FlowScope's callback, and the
  allowed-domains list is then the only check. That list does **not**
  turn away a personal (non-Workspace) Google account that was created
  on an address in your domain: Google verified that address once, the
  token carries no `hd` claim, and FlowScope checks `hd` only when it
  is present. Such an account is outside your Workspace admin's
  control, so disabling the person in Workspace does not stop it. Only
  the Internal user type does.
- **Scopes:** the default `openid email profile`.
- **Allowed domains:** your Workspace domain(s). Google sends
  `email_verified` and, for Workspace accounts, the `hd` (hosted
  domain) claim; FlowScope requires the email's domain to be allowed
  and, when `hd` is present, `hd` to be allowed too. Leave **verified
  email** at *required*.

## 2. Wire `FLOWSCOPE_SESSION_KEY_REF` on the api

The api binary signs session cookies with HMAC-SHA256. The key is read
once at startup. Same loader as `FLOWSCOPE_SNMP_KEY_REF` —
`env:`/`file:`/`kv:` URIs supported.

```yaml
# Helm values snippet
env:
  - name: FLOWSCOPE_SESSION_KEY_REF
    value: "kv:https://my-vault.vault.azure.net/secrets/flowscope-session-key"
```

For dev / docker-compose:

```bash
FLOWSCOPE_SESSION_KEY=$(openssl rand -base64 32)
export FLOWSCOPE_SESSION_KEY_REF="env:FLOWSCOPE_SESSION_KEY"
```

**Distinct from `FLOWSCOPE_SNMP_KEY`.** The two roots are independent
by design: rotating the session key invalidates outstanding cookies
(operators sign back in) but does not affect stored SNMP credentials.
Rotating the SNMP key invalidates every stored v3 credential but does
not log anyone out. Pick the right one for the right blast radius.

If `FLOWSCOPE_SESSION_KEY_REF` is unset, the OIDC endpoints return 503
and the legacy shared/per-token paths handle every request — same as
before this PR.

## 3. Paste the IdP config in the FlowScope UI

**Settings → Auth & tokens → OIDC SSO**. Fields:

| Field           | Entra ID value |
|-----------------|----------------|
| issuer          | `https://login.microsoftonline.com/<tenant>/v2.0` |
| client id       | the Application (client) ID from step 1 |
| client secret   | the value from "Certificates & secrets" |
| redirect URI    | `https://<your-host>/auth/callback` (must match exactly) |
| scopes          | `openid email profile` |

For Auth0 / Okta / Keycloak / Google, the **issuer** is whatever the
provider's `.well-known/openid-configuration` is served under (drop the
`/.well-known/openid-configuration` suffix). FlowScope discovers the
endpoints automatically via go-oidc.

The client secret is encrypted at rest under `FLOWSCOPE_SNMP_KEY` (same
key the webhook secrets use). Saved blanks preserve the existing
ciphertext — you only need to re-paste on rotation.

## 4. Who may sign in, and what they may do

The identity provider answers "who is this?". Whether that person may
use FlowScope is decided by four settings in the same form, stored
with the rest of the OIDC config. Restrict the provider as well (an
*Internal* consent screen at Google, a single-tenant app at Entra ID):
the two checks back each other up.

| Setting | What it does |
|---------|--------------|
| **allowed domains** | Email domains that may sign in, separated by commas or new lines. Stored lower-cased; a leading `@` is dropped. **Exact match only**: `example.com` does not admit `sub.example.com`. SSO cannot be enabled while this is empty. |
| **verified email** | *required* (default): the ID token must carry `email_verified: true`; a missing claim counts as not verified. *not required* is for providers that never send the claim (Entra ID, see above). |
| **default access** | `read` (default), `write` or `admin`: the scope of anyone who signs in and is not listed as an admin. `read` can view; `write` can also change settings and SNMP; `admin` can also manage API tokens, these SSO settings and the audit log. |
| **admin emails** | Exact addresses that get `admin` whatever the default is. Each must be in an allowed domain. This is how you make SSO admins until group mapping exists. |

A sign-in is accepted only when **all** of these hold:

1. at least one domain is allowed;
2. the ID token carries an email that is a plain `local@domain` address
   (exactly one `@`, no spaces, ASCII characters only);
3. `email_verified` is true (unless *verified email* is *not required*);
4. the email's domain is one of the allowed domains;
5. if the token carries Google's `hd` claim, `hd` is one of the allowed
   domains too. A token without `hd` passes this step (see the Google
   note in section 1 for what that means with an External consent
   screen).

Only ASCII is compared. An email or `hd` with any other character is
refused (`no_email`, `hd_not_allowed`) rather than case-folded, because
some non-ASCII characters lower-case to an ASCII letter and would
otherwise pass for an allowed domain or an admin address. Write an
internationalised domain in its `xn--` form in **allowed domains**; an
address with a non-ASCII local part cannot sign in.

Otherwise no session is created, the browser is sent to
`/?auth_error=<reason>`, where the sign-in page says what the reason
means, the api logs a WARN line with the reason and
the email's domain (never the address), and
`flowscope_auth_oidc_rejected_total{reason}` goes up by one. The
reasons are `no_allowed_domains`, `no_email`, `email_unverified`,
`domain_not_allowed` and `hd_not_allowed`.

**Upgrading from a release where every SSO user was an admin.** After
the upgrade the stored config has no allowed domain and default access
`read`. If SSO was enabled, sign-in is refused (`no_allowed_domains`)
and the settings page says *Sign-in is blocked* until an admin adds a
domain. Do that with an admin API token, or from a browser session
that was signed in before the upgrade. Add your own address to **admin
emails** in the same save, or your next sign-in is read-only.

**Sessions already issued are not affected by a change.** The scope is
decided at sign-in and carried in the signed session cookie, which the
api checks without a database lookup. Removing a domain, lowering the
default access or removing an admin email therefore applies to the
next sign-in; a session that already exists keeps the access it was
given until it expires (24 hours) or the person signs out. This
includes sessions issued before the upgrade, which are admin. To end
every session at once, rotate `FLOWSCOPE_SESSION_KEY_REF` and restart
the api (section 6).

**Break-glass.** An admin API token (or the shared token) is not
subject to any of this and keeps working. Keep one. It also works from
a browser that is signed in with less than admin: paste it into
**Settings → Auth & tokens → session token** and the admin pages open
without signing out first (when the session's scope is too low for a
request, the api uses the token sent with it, if that token is enough
by itself).

## 5. Flip the flag on and test

1. Set **enabled** to `enabled` and save. The save is refused if no
   domain is allowed.
2. Click **sign in with SSO**. You'll be redirected to your IdP, sign
   in there, and land back on the FlowScope dashboard with your email
   shown in the top-right brand bar. From then on the sign-in page
   (shown whenever the api requires a credential and the browser has
   none) offers **Sign in with SSO** as well: `/api/config/effective`
   reports `oidc_enabled: true` once the session key is set and the
   config is enabled.
3. To verify: open `GET /auth/me`. A 200 with `{ "subject": "...", "email": "...", "scope": "..." }`
   confirms the session cookie is valid and shows the scope you were
   given.

## 6. Rollback

Turn **enabled** off in the same form, or `PUT /api/settings/oidc`
with `enabled=false`. Users with active sessions stay signed in until
their cookie expires (24h default) or they explicitly log out — but
**new** logins go back to the shared/per-token path. There is no data
migration required.

To invalidate every outstanding session immediately, rotate
`FLOWSCOPE_SESSION_KEY_REF` (assign a new value and restart the api).
Every signed cookie minted under the old key fails verification and
users are returned to the sign-in page.

## 7. What is not done yet

- **Group → scope mapping.** Scope comes from **default access** and
  **admin emails** (section 4). Reading the `groups` claim (Entra ID's
  group GUIDs, Okta's group names, etc.) and mapping groups to
  `read`/`write`/`admin` is still to come.
- **Ending sessions when the settings change.** See section 4: a
  change applies to the next sign-in. Rotating the session key is the
  only way to end sessions early.
- **OIDC logout federated with the IdP.** `POST /auth/logout` clears
  the FlowScope cookie only. Following the IdP's end_session_endpoint
  is a small follow-up.
- **Multi-tenant tenant detection.** Entra ID multi-tenant apps need
  per-request tenant resolution. FlowScope's single-tenant setup is the
  common case; multi-tenant support can land on top of the existing
  provider abstraction in `internal/oidc`.

## 8. Troubleshooting

| Symptom | Where to look |
|---------|---------------|
| After signing in at the IdP you land on `/?auth_error=<reason>` and are not signed in | The sign-in policy refused you (section 4). `domain_not_allowed` / `hd_not_allowed`: your email's domain is not in **allowed domains**. `email_unverified`: the IdP did not say the email is verified (Entra ID: set **verified email** to *not required*). `no_email`: the ID token has no email (Entra ID: add the optional `email` claim). `no_allowed_domains`: nobody is allowed yet; add a domain. The api log has a WARN line `auth: oidc login rejected` with the reason and domain; `flowscope_auth_oidc_rejected_total{reason}` counts them. |
| You can sign in but Settings answers 403 | Your session is `read` or `write`. Have an admin add your address to **admin emails** (or raise **default access**), then sign out and in again. If you are the admin, paste an admin API token into the session token box on the same page: it is used for the requests your session may not make, and you can then fix the list. |
| `/auth/login` returns 503 | `FLOWSCOPE_SESSION_KEY_REF` not set, or OIDC `enabled=false`. Check api logs for "oidc login disabled". |
| `/auth/callback` returns "state mismatch" | The state cookie expired (>10 min between login and callback) or got dropped by an aggressive cookie policy. Try again. |
| `/auth/callback` returns "OIDC exchange failed" | Redirect URI in FlowScope doesn't match the IdP registration, or the client secret is wrong. Check api logs for the structured `exchange failed` line. |
| Users hit `/auth/login` but never get redirected back | Application Gateway or another proxy is stripping the session cookie. Confirm `Secure`/`SameSite=Lax`/`HttpOnly` are preserved end-to-end. |
| Session works but immediately expires | Clock skew between api replicas — the cookie carries a Unix timestamp; ±1 minute skew is tolerable, anything larger and tokens "expire" instantly. NTP your nodes. |

Each of these failure modes increments a structured log line that
operators can grep for in production. There is no silent failure mode
in the auth path — that's the project rule (CLAUDE.md "no silent
failures").
