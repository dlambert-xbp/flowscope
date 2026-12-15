// Why the api refused an SSO sign-in.
//
// When the identity provider accepts someone the sign-in policy does
// not (cmd/api/auth.go, internal/ssopolicy), the api creates no
// session and sends the browser to /?auth_error=<reason>. The sign-in
// page reads the reason from the address, says what it means, and
// takes it out of the address so a reload or a later sign-in does not
// repeat it.

import type { OIDCAuthError } from '../api'

const PARAM = 'auth_error'

const MESSAGES: Record<OIDCAuthError, string> = {
  no_allowed_domains:
    'SSO sign-in is not set up yet: no email domain is allowed. An administrator must add one in Settings → Auth & tokens.',
  no_email: 'Your identity provider sent no usable email address for that account, so it cannot be signed in here.',
  email_unverified: 'Your identity provider has not verified that account’s email address.',
  domain_not_allowed:
    'That account’s email domain is not allowed to sign in here. Use your work account, or ask your FlowScope administrator.',
  hd_not_allowed:
    'That account’s organisation is not allowed to sign in here. Use your work account, or ask your FlowScope administrator.',
}

// What the page says for a reason it does not know (an api newer than
// this page, or an address somebody typed).
const UNKNOWN = 'The sign-in was refused. Ask your FlowScope administrator.'

export type AuthRefusal = {
  // One of the api's reasons, or "unknown". Never text from the address.
  reason: OIDCAuthError | 'unknown'
  message: string
}

// authRefusal reads the reason from a query string ("?a=b"), or
// answers null when it carries none.
export function authRefusal(search: string): AuthRefusal | null {
  const raw = new URLSearchParams(search).get(PARAM)
  if (raw === null || raw === '') return null
  if (Object.prototype.hasOwnProperty.call(MESSAGES, raw)) {
    const reason = raw as OIDCAuthError
    return { reason, message: MESSAGES[reason] }
  }
  return { reason: 'unknown', message: UNKNOWN }
}

// withoutAuthError is the same query string with the reason taken out
// ("" when nothing else is left).
export function withoutAuthError(search: string): string {
  const q = new URLSearchParams(search)
  if (!q.has(PARAM)) return search
  q.delete(PARAM)
  const s = q.toString()
  return s ? `?${s}` : ''
}
