import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fragment, useEffect, useState } from 'react'
import { api, fmt, setSettingsAuthToken, type APIToken, type OIDCConfig } from '../../../api'
import { holdApp } from '../../../authSession'
import { EFFECTIVE_CONFIG_KEY } from '../../../config'
import {
  formatList,
  parseDomainList,
  parseEmailList,
  policyFieldError,
  type OIDCPolicyField,
} from '../../../lib/oidcForm'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { useAppConfirm } from '../../ui/appConfirm'
import { SectionHeader } from '../Shell'
import {
  Banner,
  Btn,
  Empty,
  Field,
  LoadError,
  RowError,
  SaveErrorBanner,
  Section,
  StyleScope,
  Tag,
  errorText,
} from '../shared'

// AuthTokens: per-token API tokens + OIDC config: how to reach the
// identity provider, which email domains may sign in, and what access
// a signed-in user gets.

export function AuthTokens() {
  return (
    <div data-testid="auth-tokens-section">
      <SectionHeader
        eyebrow="Auth & tokens"
        title="API access & SSO"
        subtitle="Mint tokens for automation; configure OIDC sign-in and who it admits."
      />
      <StyleScope />
      <SessionToken />
      <Tokens />
      <OIDC />
    </div>
  )
}

/* ----------------------------- Session token (local) ----------------------------- */

function SessionToken() {
  const initial = (() => {
    try {
      return localStorage.getItem('flowscope:auth-token') ?? ''
    } catch {
      return ''
    }
  })()
  const [tok, setTok] = useState(initial)
  const [saved, setSaved] = useState(false)
  const qc = useQueryClient()
  return (
    <Section
      eyebrow="Session token"
      hint="sent on every API request via X-Auth-Token · stored in localStorage only"
    >
      <Banner tone="accent">
        Paste a token here and it'll be attached, as the{' '}
        <code className="font-mono text-text">X-Auth-Token</code> header, to every API
        request from this browser: reads (GET) as well as writes (PUT/POST/DELETE). When
        the server enforces auth, reads need a token with read scope, settings and SNMP
        changes need write scope, and API tokens, OIDC and the audit log need admin scope.
      </Banner>
      <div className="flex items-end gap-3 max-w-[800px]" data-testid="auth-session-token-form">
        <div className="flex-1">
          <Field label="token">
            <input
              type="password"
              value={tok}
              onChange={(e) => {
                setTok(e.target.value)
                setSaved(false)
              }}
              placeholder="fls_…  (or the shared FLOWSCOPE_AUTH_TOKEN)"
              data-testid="auth-session-token-input"
              className="s-input"
            />
          </Field>
        </div>
        <Btn
          tone="accent"
          size="md"
          data-testid="auth-session-token-save"
          onClick={() => {
            setSettingsAuthToken(tok)
            setSaved(true)
            // Re-run every query with the new X-Auth-Token: results
            // (and 401/403s) fetched under the old token are stale.
            qc.invalidateQueries()
          }}
        >
          {saved ? 'saved' : 'save'}
        </Btn>
        <Btn
          onClick={() => {
            setTok('')
            setSettingsAuthToken('')
            setSaved(false)
            qc.invalidateQueries()
          }}
        >
          clear
        </Btn>
      </div>
    </Section>
  )
}

/* ----------------------------- API tokens (server) ----------------------------- */

// isRevoked and lastUsedAt read past the zero timestamps the api
// sends for "not revoked" and "never used".
function isRevoked(t: APIToken): boolean {
  return !!t.revoked_at && t.revoked_at !== '0001-01-01T00:00:00Z' && !t.revoked_at.startsWith('1970')
}

function lastUsedAt(t: APIToken): string | null {
  const v = t.last_used_at
  return v && !v.startsWith('0001') && !v.startsWith('1970') ? v : null
}

// epochMs is an api timestamp as a sort value; a missing or
// unparseable one is null, which sorts last.
function epochMs(iso: string | null | undefined): number | null {
  const ms = iso ? Date.parse(iso) : NaN
  return Number.isNaN(ms) ? null : ms
}

// Sort values for the token list, each the value its column shows.
const TOKEN_COLS: SortColumns<APIToken> = {
  name: (t) => t.name,
  scope: (t) => t.scope,
  prefix: (t) => t.prefix,
  created: (t) => epochMs(t.created_at),
  last_used: (t) => epochMs(lastUsedAt(t)),
  state: (t) => (isRevoked(t) ? 'revoked' : 'active'),
}

function Tokens() {
  const list = useQuery({
    queryKey: ['api-tokens'],
    queryFn: () => api.listTokens(),
  })
  const [creating, setCreating] = useState(false)
  const [minted, setMinted] = useState<APIToken | null>(null)

  // Rows only once the list has loaded; a failed (e.g. 403) fetch must
  // not read as "API tokens · 0".
  const rows = list.error ? undefined : list.data?.rows
  const { sortedRows, thProps } = useTableSort(rows ?? [], TOKEN_COLS)
  return (
    <Section
      eyebrow={`API tokens · ${rows ? (list.data?.count ?? rows.length) : '—'}`}
      hint="bcrypt-hashed in ClickHouse · plaintext shown once"
      actions={
        <Btn tone="accent" size="md" onClick={() => setCreating(true)}>
          + token
        </Btn>
      }
    >
      {creating && (
        <CreateForm
          onCancel={() => setCreating(false)}
          onCreated={(t) => {
            setMinted(t)
            setCreating(false)
          }}
        />
      )}
      {minted && <MintedReveal t={minted} onClose={() => setMinted(null)} />}

      {list.isLoading && <div className="text-dim text-[12px] font-mono">loading…</div>}
      {list.error && <LoadError what="API tokens" error={list.error} need="admin" />}
      {rows && rows.length === 0 && !creating && !minted && (
        <Empty>no tokens · the shared FLOWSCOPE_AUTH_TOKEN env var still works</Empty>
      )}
      {rows && rows.length > 0 && (
        <div className="border border-line">
          <DataTable id="settings-api-tokens" className="w-full">
            <thead>
              {/* font-mono here: the header cells inherit it. */}
              <tr className="border-b border-line bg-raise font-mono">
                <Th {...thProps('name')}>name</Th>
                <Th {...thProps('scope')}>scope</Th>
                <Th {...thProps('prefix')}>prefix</Th>
                <Th {...thProps('created')}>created</Th>
                <Th {...thProps('last_used')}>last used</Th>
                <Th {...thProps('state')}>state</Th>
                <Th />
              </tr>
            </thead>
            <tbody>
              {sortedRows.map((t) => (
                <TokenRow key={t.id} t={t} />
              ))}
            </tbody>
          </DataTable>
        </div>
      )}
    </Section>
  )
}

function TokenRow({ t }: { t: APIToken }) {
  const qc = useQueryClient()
  const confirm = useAppConfirm()
  const revoke = useMutation({
    mutationFn: () => api.revokeToken(t.id),
    onSuccess: () => {
      // Revoking the last token re-opens an open-mode api: have the
      // strip re-read its "API open" marker.
      qc.invalidateQueries({ queryKey: EFFECTIVE_CONFIG_KEY })
      return qc.invalidateQueries({ queryKey: ['api-tokens'] })
    },
  })
  const revoked = isRevoked(t)
  const usedAt = lastUsedAt(t)
  return (
    <Fragment>
      <tr className="border-b border-line/60 hover:bg-surface">
        <td className="px-3 py-1.5 text-[12.5px] text-text">{t.name}</td>
        <td className="px-3 py-1.5">
          <Tag tone={t.scope === 'admin' ? 'crit' : t.scope === 'write' ? 'accent' : undefined}>
            {t.scope}
          </Tag>
        </td>
        <td className="px-3 py-1.5 text-[12px] font-mono text-faint">fls_{t.prefix}</td>
        <td className="px-3 py-1.5 text-[11px] font-mono text-faint">
          {fmt.time(t.created_at)} {t.created_by ? `· ${t.created_by}` : ''}
        </td>
        <td className="px-3 py-1.5 text-[11px] font-mono text-faint">
          {usedAt ? fmt.time(usedAt) : 'never'}
        </td>
        <td className="px-3 py-1.5">
          {revoked ? <Tag tone="crit">revoked</Tag> : <Tag tone="ok">active</Tag>}
        </td>
        <td className="px-3 py-1.5 text-right">
          {!revoked && (
            <Btn
              tone="crit"
              disabled={revoke.isPending}
              onClick={async () => {
                const ok = await confirm({
                  title: `Revoke "${t.name}"?`,
                  body: 'Active integrations using this token will start failing.',
                  confirmLabel: 'Revoke',
                  tone: 'crit',
                })
                if (ok) revoke.mutate()
              }}
            >
              {revoke.isPending ? 'revoking…' : 'revoke'}
            </Btn>
          )}
        </td>
      </tr>
      {revoke.error && (
        <RowError
          colSpan={7}
          error={revoke.error}
          need="admin"
          onDismiss={() => revoke.reset()}
        />
      )}
    </Fragment>
  )
}

function CreateForm({ onCancel, onCreated }: { onCancel: () => void; onCreated: (t: APIToken) => void }) {
  const [name, setName] = useState('')
  const [scope, setScope] = useState<APIToken['scope']>('write')
  const [error, setError] = useState<string | null>(null)
  const qc = useQueryClient()
  const create = useMutation({
    mutationFn: () => api.createToken(name, scope),
    onSuccess: (t) => {
      // The list doesn't poll; refetch so the new token shows up
      // without a page reload.
      qc.invalidateQueries({ queryKey: ['api-tokens'] })
      // The first token closes an open-mode api: have the strip
      // re-read its "API open" marker.
      qc.invalidateQueries({ queryKey: EFFECTIVE_CONFIG_KEY })
      onCreated(t as APIToken)
    },
    onError: (e: Error) => setError(errorText(e, 'admin')),
  })
  return (
    <div className="border border-accent/40 bg-accent-wash px-4 py-4 mb-4">
      <div className="flex items-baseline gap-3 mb-3">
        <span className="text-[11px] uppercase tracking-[0.1em] text-accent font-semibold">
          New token
        </span>
        <button onClick={onCancel} className="ml-auto font-mono text-[11px] text-dim hover:text-text">cancel</button>
      </div>
      <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
        <Field label="name">
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="ci-bot · ansible · grafana-flow-import"
            className="s-input"
          />
        </Field>
        <Field label="scope">
          <select
            value={scope}
            onChange={(e) => setScope(e.target.value as APIToken['scope'])}
            className="s-input"
          >
            <option value="read">read</option>
            <option value="write">write</option>
            <option value="admin">admin</option>
          </select>
        </Field>
        <div />
      </div>
      {error && <div className="mt-3 text-crit font-mono text-[12px]">{error}</div>}
      <div className="flex items-center gap-3 mt-4">
        <Btn
          tone="accent"
          size="md"
          disabled={!name || create.isPending}
          onClick={() => {
            setError(null)
            create.mutate()
          }}
        >
          {create.isPending ? 'creating…' : 'mint'}
        </Btn>
        <Btn size="md" onClick={onCancel}>cancel</Btn>
        <span className="ml-auto font-mono text-[10.5px] text-faint">
          plaintext shown once · keep it safe
        </span>
      </div>
    </div>
  )
}

function MintedReveal({ t, onClose }: { t: APIToken; onClose: () => void }) {
  // The plaintext exists only here. While it is on screen the sign-in
  // page must not replace the app, even if the api starts answering
  // 401 (the first token on an open api, or a mis-pasted session
  // token): it would take the only copy with it.
  useEffect(() => holdApp(), [])
  return (
    <div className="border border-warn/40 bg-warn-wash px-4 py-4 mb-4">
      <div className="flex items-baseline gap-3 mb-3">
        <span className="text-[11px] uppercase tracking-[0.1em] text-warn font-semibold">
          copy this now — it won't be shown again
        </span>
        <button onClick={onClose} className="ml-auto font-mono text-[11px] text-dim hover:text-text">dismiss</button>
      </div>
      <code className="block font-mono text-[12.5px] bg-ink border border-line px-3 py-2 select-all break-all">
        {t.plaintext}
      </code>
      <div className="text-[12px] text-faint mt-2 font-mono">
        scope · {t.scope} · prefix · fls_{t.prefix}
      </div>
    </div>
  )
}

/* ----------------------------- OIDC ----------------------------- */

function OIDC() {
  const data = useQuery({
    queryKey: ['oidc'],
    queryFn: () => api.getOIDC(),
  })
  const [c, setC] = useState<OIDCConfig | null>(null)
  // The two lists are edited as free text (comma or newline separated)
  // and only turned into lists on save, so typing a separator never
  // rewrites what is in the box.
  const [domainsText, setDomainsText] = useState('')
  const [adminsText, setAdminsText] = useState('')
  // True while the operator has unsaved edits. Server refetches (the
  // post-save invalidation, the global refresh button) only hydrate
  // the form when it's clean, so in-progress edits are never wiped.
  const [dirty, setDirty] = useState(false)
  useEffect(() => {
    if (data.data && !dirty) {
      setC(data.data)
      setDomainsText(formatList(data.data.allowed_domains))
      setAdminsText(formatList(data.data.admin_emails))
    }
  }, [data.dataUpdatedAt])
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: (cfg: OIDCConfig) => api.putOIDC(cfg),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['oidc'] }),
    // Failed save: keep the local edits protected from refetches.
    onError: () => setDirty(true),
  })
  // Every edit goes through touched(): it marks the form dirty and
  // drops the last save's refusal. That message is about what was
  // sent, not about what is in the form now, so it must not stay
  // under a field the operator has since corrected.
  const touched = () => {
    setDirty(true)
    if (save.isError) save.reset()
  }
  const edit = (next: OIDCConfig) => {
    setC(next)
    touched()
  }
  const submit = () => {
    if (!c) return
    // Clear dirty up front so the post-save refetch hydrates the
    // saved config; edits made while the save is in flight re-mark it.
    setDirty(false)
    save.mutate({
      ...c,
      allowed_domains: parseDomainList(domainsText),
      admin_emails: parseEmailList(adminsText),
    })
  }

  // Not hydrated yet: say whether it's loading or failed (a 403 here
  // means the session token isn't admin) instead of rendering nothing.
  if (!c) {
    return (
      <Section eyebrow="OIDC SSO">
        {data.error ? (
          <LoadError what="OIDC config" error={data.error} need="admin" />
        ) : (
          <div className="text-dim text-[12px] font-mono">loading…</div>
        )}
      </Section>
    )
  }

  // The banner and the sign-in link track the SAVED config, not the
  // form: an unsaved (or rejected) "enabled" must not claim the login
  // flow is active.
  const saved = data.data ?? c
  const enabled = !!saved.enabled
  // Enabled with no allowed domain: the api refuses every login. Only
  // a config saved before allowed domains existed can be in this state.
  const blocked = !!saved.sign_in_blocked
  // A refusal about one of the policy fields is shown under that
  // field; anything else (403, outage, another field) in the banner
  // under the form.
  const fieldError = save.error ? policyFieldError(save.error) : null
  const errorFor = (field: OIDCPolicyField) =>
    fieldError?.field === field ? fieldError.message : null
  return (
    <Section
      eyebrow="OIDC SSO"
      hint={
        blocked
          ? 'sign-in blocked · add an allowed domain'
          : enabled
            ? 'login flow active'
            : 'login flow staged · enable to activate'
      }
    >
      {/* The form keeps the last good config (and any edits) when a
          refetch fails, e.g. after switching to a non-admin token. */}
      {data.error && (
        <div className="mb-3">
          <LoadError what="OIDC config" error={data.error} need="admin" />
        </div>
      )}
      {blocked ? (
        <div data-testid="oidc-sign-in-blocked">
          <Banner tone="crit">
            <strong className="text-crit">Sign-in is blocked.</strong> SSO is enabled but no
            email domain is allowed, so every sign-in is refused. Add at least one allowed
            domain below and save. API tokens keep working.
          </Banner>
        </div>
      ) : enabled ? (
        <Banner tone="accent">
          <strong className="text-accent">Active.</strong> People whose email is in an
          allowed domain can sign in via your IdP at{' '}
          <a href="/auth/login" className="underline">/auth/login</a>. The shared / per-token
          paths still work — OIDC is additive.
        </Banner>
      ) : (
        <Banner tone="warn">
          <strong className="text-warn">Staged.</strong> Fill in the fields, add at least one
          allowed domain and flip <em>enabled</em> on to activate the login flow. Shared and
          per-token auth keep working either way.
        </Banner>
      )}
      <div className="flex items-center gap-3 mb-3">
        {enabled && !blocked && (
          <a
            href="/auth/login"
            className="px-3 py-1.5 border border-accent text-accent text-[12px] hover:bg-accent-wash font-mono"
          >
            sign in with SSO →
          </a>
        )}
      </div>
      <div className="grid grid-cols-1 md:grid-cols-2 gap-3 max-w-[820px]">
        <Field label="enabled" hint="flipping this on activates /auth/login for users">
          <select
            value={c.enabled ? 'on' : 'off'}
            onChange={(e) => edit({ ...c, enabled: e.target.value === 'on' })}
            data-testid="oidc-enabled"
            className="s-input"
          >
            <option value="off">disabled</option>
            <option value="on">enabled</option>
          </select>
        </Field>
        <Field
          label="issuer"
          hint="Google: https://accounts.google.com · Entra ID: https://login.microsoftonline.com/<tenant>/v2.0"
        >
          <input
            value={c.issuer ?? ''}
            onChange={(e) => edit({ ...c, issuer: e.target.value })}
            className="s-input"
          />
        </Field>
        <Field label="client id">
          <input
            value={c.client_id ?? ''}
            onChange={(e) => edit({ ...c, client_id: e.target.value })}
            className="s-input"
          />
        </Field>
        <Field label={`client secret ${c.has_secret ? '· (set; blank = preserve)' : ''}`}>
          <input
            type="password"
            value={c.client_secret ?? ''}
            onChange={(e) => edit({ ...c, client_secret: e.target.value })}
            placeholder={c.has_secret ? '••••••••' : ''}
            className="s-input"
          />
        </Field>
        <Field label="redirect URI" hint="must be registered with the IdP">
          <input
            value={c.redirect_uri ?? ''}
            onChange={(e) => edit({ ...c, redirect_uri: e.target.value })}
            placeholder="https://flowscope.example.com/auth/callback"
            className="s-input"
          />
        </Field>
        <Field label="scopes">
          <input
            value={c.scopes ?? ''}
            onChange={(e) => edit({ ...c, scopes: e.target.value })}
            placeholder="openid email profile"
            className="s-input"
          />
        </Field>
      </div>

      <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-mono font-semibold mt-6 mb-2">
        Who may sign in
      </div>
      <div className="grid grid-cols-1 md:grid-cols-2 gap-3 max-w-[820px]">
        <Field
          label="allowed domains"
          hint="Email domains that may sign in, separated by commas or new lines. Exact match: example.com does not admit sub.example.com. Required before SSO can be enabled. Keep your IdP's own restriction (Google: consent screen user type Internal) as well."
        >
          <textarea
            value={domainsText}
            onChange={(e) => {
              setDomainsText(e.target.value)
              touched()
            }}
            rows={3}
            placeholder="example.com"
            spellCheck={false}
            aria-invalid={!!errorFor('allowed_domains')}
            data-testid="oidc-allowed-domains"
            className="s-input"
          />
          <PolicyFieldError testid="oidc-allowed-domains-error" message={errorFor('allowed_domains')} />
        </Field>
        <Field
          label="verified email"
          hint="Required: the IdP must state that the email is verified (Google always does). Turn this off only for an IdP that never sends email_verified, such as Entra ID, and only with a single-tenant issuer."
        >
          <select
            value={c.require_email_verified === false ? 'off' : 'on'}
            onChange={(e) => edit({ ...c, require_email_verified: e.target.value === 'on' })}
            data-testid="oidc-require-email-verified"
            className="s-input"
          >
            <option value="on">required</option>
            <option value="off">not required</option>
          </select>
        </Field>
        <Field
          label="default access"
          hint="What someone who signs in may do unless listed as an admin: read (view only), write (also change settings and SNMP) or admin (also tokens, SSO and the audit log)."
        >
          <select
            value={c.default_scope || 'read'}
            onChange={(e) => edit({ ...c, default_scope: e.target.value as OIDCConfig['default_scope'] })}
            aria-invalid={!!errorFor('default_scope')}
            data-testid="oidc-default-scope"
            className="s-input"
          >
            <option value="read">read</option>
            <option value="write">write</option>
            <option value="admin">admin</option>
          </select>
          <PolicyFieldError testid="oidc-default-scope-error" message={errorFor('default_scope')} />
        </Field>
        <Field
          label="admin emails"
          hint="Exact addresses that get admin access whatever the default is, separated by commas or new lines. Each must be in an allowed domain. Keep an admin API token as well: pasted into the session token box above, it is the way back in if SSO is misconfigured, even while you are signed in with less access."
        >
          <textarea
            value={adminsText}
            onChange={(e) => {
              setAdminsText(e.target.value)
              touched()
            }}
            rows={3}
            placeholder="you@example.com"
            spellCheck={false}
            aria-invalid={!!errorFor('admin_emails')}
            data-testid="oidc-admin-emails"
            className="s-input"
          />
          <PolicyFieldError testid="oidc-admin-emails-error" message={errorFor('admin_emails')} />
        </Field>
      </div>
      <div
        className="text-[11px] text-faint mt-3 max-w-[820px] leading-[1.4]"
        data-testid="oidc-session-note"
      >
        Access is decided when someone signs in. Changing these settings does not end or
        change sessions that already exist: they keep the access they were given until they
        expire (24 hours) or the person signs out. To end every session at once, rotate
        FLOWSCOPE_SESSION_KEY_REF and restart the api.
      </div>
      <div className="flex items-center gap-3 mt-4">
        <Btn tone="accent" size="md" disabled={save.isPending} onClick={submit} data-testid="oidc-save">
          {save.isPending ? 'saving…' : 'save'}
        </Btn>
        {dirty && <span className="font-mono text-[11px] text-warn">unsaved changes</span>}
      </div>
      {save.error && !fieldError && (
        <div className="mt-3">
          <SaveErrorBanner error={save.error} need="admin" />
        </div>
      )}
      {save.error && fieldError && (
        <div className="mt-3 font-mono text-[11px] text-crit" data-testid="oidc-save-refused">
          Not saved: see the message under the highlighted field. Your changes are kept.
        </div>
      )}
    </Section>
  )
}

// PolicyFieldError is the api's refusal for one policy field, shown
// directly under that field.
function PolicyFieldError({ testid, message }: { testid: string; message: string | null }) {
  if (!message) return null
  return (
    <span role="alert" data-testid={testid} className="block text-[11.5px] text-crit font-mono mt-1 leading-[1.4]">
      {message}
    </span>
  )
}
