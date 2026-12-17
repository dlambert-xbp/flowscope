// Effective runtime config from /api/config/effective. Hydrated once
// at boot before React mounts; readers consume it lazily so module
// import order doesn't matter.
//
// Operator-set localStorage / URL values still win over these defaults
// — the config seeds first-time visitors. See web/src/theme.tsx and web/src/timeRange.ts for
// consumers.

export type EffectiveConfig = {
  default_theme: 'light' | 'dark' | 'system'
  default_time_range: string
  timezone: string
  // Whether a new sender becomes a device by itself ('auto') or waits
  // in Devices → Discovered ('approval'). The value at page load: the
  // Discovered list itself carries the current one.
  new_devices: 'auto' | 'approval'
  // Unit temperatures are shown in. Sensor values from the api are
  // always degrees Celsius; web/src/lib/temperature.ts converts.
  temperature_unit: 'F' | 'C'
  // FLOWSCOPE_AUTH_MODE as the api runs it. 'required': a request
  // without a valid credential gets 401. 'open': the operator opted in
  // to serving requests unauthenticated while no credential exists.
  auth_mode: 'open' | 'required'
  // Whether the api lets unauthenticated requests through right now:
  // open mode AND no shared token, API token or OIDC session key
  // configured. It changes when the first API token is minted or the
  // last one is revoked or expires; the strip re-reads it (App.tsx).
  auth_open: boolean
  // Whether GET /auth/login would start an OIDC sign-in right now. The
  // sign-in page offers "Sign in with SSO" on it.
  oidc_enabled: boolean
}

const DEFAULTS: EffectiveConfig = {
  default_theme: 'system',
  default_time_range: '5m',
  timezone: 'UTC',
  new_devices: 'auto',
  temperature_unit: 'F',
  // Unknown until the api answers: claim nothing rather than show a
  // warning that may be false.
  auth_mode: 'required',
  auth_open: false,
  oidc_enabled: false,
}

let cached: EffectiveConfig = DEFAULTS

// Query key under which the strip re-reads the effective config for
// its "API open" marker. Whatever changes auth_open (minting or
// revoking an API token) invalidates it.
export const EFFECTIVE_CONFIG_KEY = ['effective-config'] as const

// The last config the api gave this browser. A page load whose config
// request fails or is slow starts from it, not from DEFAULTS: without
// it a slow link showed every time in UTC although a zone was set.
const STORAGE_KEY = 'flowscope.config'

function readStored(): Partial<EffectiveConfig> {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    const v: unknown = raw ? JSON.parse(raw) : null
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Partial<EffectiveConfig>) : {}
  } catch {
    return {}
  }
}

function writeStored(cfg: EffectiveConfig) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(cfg))
  } catch {
    // storage unavailable: the next load starts from DEFAULTS
  }
}

// How long the first paint waits for the config, and how long a retry
// after that may take. The first is short so a slow api cannot hold the
// page blank; the retries run behind the rendered app.
export const BOOT_TIMEOUT_MS = 1500
export const RETRY_TIMEOUT_MS = 15_000
// Waits before each retry; the last one repeats until the api answers.
export const RETRY_DELAYS_MS = [1000, 3000, 10_000, 30_000]

type Listener = (cfg: EffectiveConfig) => void
const listeners = new Set<Listener>()

// onConfigChange calls fn when a config read after the first paint
// differs from the one the page was drawn with. Returns the unsubscribe.
export function onConfigChange(fn: Listener): () => void {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

let retryTimer: ReturnType<typeof setTimeout> | null = null

async function load(timeoutMs: number): Promise<boolean> {
  try {
    const r = await fetch('/api/config/effective', {
      signal: AbortSignal.timeout(timeoutMs),
    })
    if (!r.ok) return false
    const body = (await r.json()) as Partial<EffectiveConfig>
    cached = { ...DEFAULTS, ...body }
    writeStored(cached)
    return true
  } catch {
    // network error / timeout / abort
    return false
  }
}

function retry(attempt: number) {
  if (retryTimer !== null) return
  const delay = RETRY_DELAYS_MS[Math.min(attempt, RETRY_DELAYS_MS.length - 1)]
  retryTimer = setTimeout(async () => {
    retryTimer = null
    const before = JSON.stringify(cached)
    if (!(await load(RETRY_TIMEOUT_MS))) {
      retry(attempt + 1)
      return
    }
    if (JSON.stringify(cached) !== before) for (const fn of listeners) fn(cached)
  }, delay)
}

// hydrateConfig fetches /api/config/effective with a short timeout so
// a slow or down api can't block the SPA from rendering. On failure
// readers see the config this browser last received (DEFAULTS on a
// first visit) and the fetch is retried behind the app until it
// succeeds; onConfigChange listeners hear of a late answer that changes
// anything. Every consumer must still tolerate DEFAULTS.
export async function hydrateConfig(): Promise<void> {
  if (await load(BOOT_TIMEOUT_MS)) return
  // The stored copy seeds display settings only. Whether the api is
  // open, and whether it offers SSO, are never taken from an old
  // answer: the strip would warn, or stay silent, about a state that
  // may have changed, and the sign-in page would offer a button that
  // may lead nowhere.
  if (cached === DEFAULTS) {
    cached = {
      ...DEFAULTS,
      ...readStored(),
      auth_mode: DEFAULTS.auth_mode,
      auth_open: DEFAULTS.auth_open,
      oidc_enabled: DEFAULTS.oidc_enabled,
    }
  }
  retry(0)
}

export function getConfig(): EffectiveConfig {
  return cached
}
