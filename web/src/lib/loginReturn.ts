// Where to land after an SSO sign-in.
//
// GET /auth/callback always redirects to "/" (cmd/api/auth.go), so the
// address the operator asked for would be lost on the way through the
// identity provider. The sign-in page writes it down in sessionStorage
// before leaving for /auth/login, and the page that loads at "/"
// afterwards puts it back in the address bar before React mounts. The
// note stays in this tab, never reaches the server, and is used once.

const KEY = 'flowscope:post-login-return'

// The api gives the identity provider round trip ten minutes (the
// state cookie's lifetime). A note older than that belongs to a
// sign-in that was abandoned, not to this page load.
export const RETURN_MAX_AGE_MS = 10 * 60 * 1000

// validReturnPath holds for an address inside this app: a path on this
// origin that is not one of the api's own /auth/ pages. "//host" and
// "/\host" are other origins to a browser.
export function validReturnPath(p: unknown): p is string {
  if (typeof p !== 'string' || p.length === 0 || p.length > 4096) return false
  if (p[0] !== '/' || p[1] === '/' || p[1] === '\\') return false
  if (p === '/auth' || p.startsWith('/auth/') || p.startsWith('/auth?')) return false
  return true
}

// returnPathToRestore reads a note (the raw sessionStorage value) and
// answers the address to put back, or null: no note, one that cannot
// be read, one that is too old, or a page that already has an address
// of its own (anything but a bare "/").
export function returnPathToRestore(raw: string | null, nowMs: number, current: string): string | null {
  if (!raw || current !== '/') return null
  let note: unknown
  try {
    note = JSON.parse(raw)
  } catch {
    return null
  }
  if (!note || typeof note !== 'object') return null
  const { path, at } = note as { path?: unknown; at?: unknown }
  if (typeof at !== 'number' || !Number.isFinite(at)) return null
  const age = nowMs - at
  if (age < 0 || age > RETURN_MAX_AGE_MS) return null
  if (!validReturnPath(path) || path === '/') return null
  return path
}

function currentAddress(): string {
  return window.location.pathname + window.location.search + window.location.hash
}

// stashReturnPath notes the current address; call it just before
// leaving for /auth/login.
export function stashReturnPath() {
  try {
    const path = currentAddress()
    if (validReturnPath(path)) sessionStorage.setItem(KEY, JSON.stringify({ path, at: Date.now() }))
    else sessionStorage.removeItem(KEY)
  } catch {
    // storage unavailable: sign-in lands on "/"
  }
}

// restoreReturnPath puts a noted address back and forgets the note.
// main.tsx calls it once, before React mounts, so every component
// reads the restored address as it starts.
export function restoreReturnPath() {
  try {
    const raw = sessionStorage.getItem(KEY)
    if (raw === null) return
    sessionStorage.removeItem(KEY)
    const path = returnPathToRestore(raw, Date.now(), currentAddress())
    if (path) window.history.replaceState({}, '', path)
  } catch {
    // storage unavailable, or an address the browser refuses: stay put
  }
}
