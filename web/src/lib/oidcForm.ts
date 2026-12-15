// Pure helpers for the OIDC sign-in policy form (Settings → Auth &
// tokens → OIDC SSO). The api is the authority on what is valid: these
// only turn what the operator typed into the lists it expects, and its
// refusals into a message next to the field they are about.

// splitList breaks free text into entries: separated by commas or
// line breaks, trimmed, blanks dropped.
function splitList(text: string): string[] {
  return text
    .split(/[,\n\r]+/)
    .map((s) => s.trim())
    .filter((s) => s !== '')
}

function unique(list: string[]): string[] {
  return Array.from(new Set(list))
}

// parseDomainList reads the allowed-domains box: comma or newline
// separated, lower-cased, a leading "@" removed, duplicates dropped
// (first occurrence kept). It does not judge whether an entry is a
// domain; the api does, and names the entry it refuses.
export function parseDomainList(text: string): string[] {
  return unique(
    splitList(text)
      .map((s) => s.toLowerCase().replace(/^@/, '').trim())
      .filter((s) => s !== ''),
  )
}

// parseEmailList reads the admin-emails box: comma or newline
// separated, lower-cased, duplicates dropped.
export function parseEmailList(text: string): string[] {
  return unique(splitList(text).map((s) => s.toLowerCase()))
}

// formatList is the text shown for a stored list: one entry per line.
export function formatList(list: readonly string[] | null | undefined): string {
  return (list ?? []).join('\n')
}

// The policy fields the api names in a refusal.
export type OIDCPolicyField = 'allowed_domains' | 'default_scope' | 'admin_emails'

const POLICY_FIELDS: readonly OIDCPolicyField[] = ['allowed_domains', 'default_scope', 'admin_emails']

// policyFieldError finds the field a failed save was refused for. The
// api answers 400 with {"error": "oidc: <field>: <why>"}; the web's
// write helper carries that body in the error's message. Returns null
// for any other failure (403, a network error, a refusal about another
// field), which the caller shows as a general save error.
export function policyFieldError(
  err: unknown,
): { field: OIDCPolicyField; message: string } | null {
  const text = err instanceof Error ? err.message : typeof err === 'string' ? err : ''
  if (!text) return null
  let reason = text
  const brace = text.indexOf('{')
  if (brace >= 0) {
    try {
      const body = JSON.parse(text.slice(brace)) as { error?: unknown }
      if (typeof body.error === 'string') reason = body.error
    } catch {
      // Not JSON: look in the text as it is.
    }
  }
  for (const field of POLICY_FIELDS) {
    const marker = `oidc: ${field}: `
    const at = reason.indexOf(marker)
    if (at >= 0) {
      return { field, message: reason.slice(at + marker.length).trim() }
    }
  }
  return null
}
