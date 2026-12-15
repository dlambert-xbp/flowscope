import { dateTime } from './lib/time'
import { ALERTS_TAB_PARAMS } from './lib/alertFilter'
import { ANOMALIES_TAB_PARAMS } from './lib/anomalies'
import { useQuery } from '@tanstack/react-query'
import { useCallback, useEffect, useState, type ReactNode } from 'react'
import { api, fmt, hasSettingsAuthToken, setSettingsAuthToken } from './api'
import { EFFECTIVE_CONFIG_KEY, getConfig, hydrateConfig } from './config'
import {
  Overview,
  TONE_TEXT,
  classifyStorage,
  fmtLag,
  useStorageHealth,
  type StorageStatus,
} from './components/Overview'
import { Flows } from './components/Flows'
import { Devices } from './components/Devices'
import { Alerts } from './components/Alerts'
import { Settings } from './components/Settings'
import { useQueryClient } from '@tanstack/react-query'
import { ThemeToggle } from './theme'
import { useTimeRange, useLiveInterval, type TimeRange } from './timeRange'
import { TimeRangeSelector } from './components/TimeRangeSelector'
import { setURLFilters, type Filter } from './filters'
import { DEVICES_TAB_PARAMS, devicesHref } from './lib/fleet'
import { searchArrival } from './lib/search'
import { GlobalSearch } from './components/GlobalSearch'
import { ErrorBoundary, ViewCrashed } from './components/ui/ErrorBoundary'
import { Brand } from './components/ui/Brand'
type Tab = 'overview' | 'flows' | 'devices' | 'alerts' | 'settings'

const TAB_PARAM = 'tab'
const DEFAULT_TAB: Tab = 'overview'

const TAB_LABELS: Record<Tab, string> = {
  overview: 'Overview',
  flows: 'Flows',
  devices: 'Devices',
  alerts: 'Alerts',
  settings: 'Settings',
}

const VALID_TABS: ReadonlySet<Tab> = new Set<Tab>([
  'overview',
  'flows',
  'devices',
  'alerts',
  'settings',
])

const TIME_TABS: ReadonlySet<Tab> = new Set<Tab>(['overview', 'flows', 'devices'])

function readTabFromURL(): Tab {
  if (typeof window === 'undefined') return DEFAULT_TAB
  const v = new URLSearchParams(window.location.search).get(TAB_PARAM)
  return v && VALID_TABS.has(v as Tab) ? (v as Tab) : DEFAULT_TAB
}

// Params that are scoped to a single tab and should not linger in the
// URL once the operator navigates elsewhere. ?device= is meaningful
// only on Devices, as are ?discovered= and the fleet table's view;
// ?s= (Settings sub-section) only on Settings; ?alerts= and ?sev=
// (the Alerts tab's state and severity) only on Alerts; ?anomalies=
// (the window of Flows → Anomalies) only on Flows.
const TAB_SCOPED_PARAMS: Partial<Record<Tab, readonly string[]>> = {
  alerts: ALERTS_TAB_PARAMS,
  devices: DEVICES_TAB_PARAMS,
  flows: ANOMALIES_TAB_PARAMS,
  settings: ['s', 'item'],
}

function writeTabToURL(next: Tab) {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  if (next === DEFAULT_TAB) sp.delete(TAB_PARAM)
  else sp.set(TAB_PARAM, next)
  // Strip any tab-scoped params that don't belong on the destination tab.
  for (const [tab, params] of Object.entries(TAB_SCOPED_PARAMS) as [Tab, readonly string[]][]) {
    if (tab === next) continue
    for (const p of params) sp.delete(p)
  }
  const qs = sp.toString()
  const nextHref = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
  if (window.location.pathname + window.location.search !== nextHref) {
    window.history.replaceState({}, '', nextHref)
  }
}

export function App() {
  // Tab lives in the URL via ?tab=…  so a reload or a shared link lands
  // on the same surface. Default tab (overview) is omitted from the URL
  // to keep clean links short. The popstate listener restores state on
  // back/forward navigation.
  const [tab, setTabState] = useState<Tab>(() => readTabFromURL())
  useEffect(() => {
    const onPop = () => setTabState(readTabFromURL())
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const setTab = useCallback((next: Tab) => {
    // Render-on-state-change: flip state synchronously, then write the
    // URL — so the tab re-renders in the same paint as the click.
    setTabState(next)
    writeTabToURL(next)
  }, [])
  // navigateToFlowsInvestigate lets any tab hand off to Flows →
  // Investigate with a pre-seeded chip set. Chips are written to the
  // URL before the tab swap so when Flows() mounts and reads from URL
  // they're already in place — render-on-state-change.
  const navigateToFlowsInvestigate = useCallback(
    (chips: Filter[]) => {
      setURLFilters(chips, { fs: 'investigate' })
      setTab('flows')
    },
    [setTab],
  )
  // openDevices lets Overview link into the Devices tab: a device, the
  // fleet table in some view, or the Discovered inbox. The address is
  // written before the tab swap, so Devices reads it as it mounts.
  const openDevices = useCallback(
    (href: string) => {
      window.history.replaceState({}, '', href)
      setTab('devices')
    },
    [setTab],
  )
  // The header search can land on the tab that is already showing,
  // whose components read the address only as they mount or on
  // back/forward. So after writing the address it announces the change
  // the way back/forward does, and they read it again.
  const searchOpenDevice = useCallback(
    (exporter: string, ifindex?: number) => {
      openDevices(devicesHref({ device: exporter, iface: ifindex }))
      window.dispatchEvent(searchArrival())
    },
    [openDevices],
  )
  const searchInvestigate = useCallback(
    (chips: Filter[]) => {
      navigateToFlowsInvestigate(chips)
      window.dispatchEvent(searchArrival())
    },
    [navigateToFlowsInvestigate],
  )
  const tr = useTimeRange()
  const showRange = TIME_TABS.has(tab)
  const qc = useQueryClient()
  return (
    <div
      className="grid bg-ink text-text overflow-hidden h-screen"
      // One column exactly as wide as the window: a row whose content
      // will not shrink must not widen the page for every other row.
      style={{ gridTemplateRows: '32px 44px 32px 1fr 24px', gridTemplateColumns: 'minmax(0, 1fr)' }}
    >
      <Strip />
      <Bar
        tab={tab}
        onTab={setTab}
        search={
          <GlobalSearch
            onOpenDevice={searchOpenDevice}
            onOpenInterface={searchOpenDevice}
            onInvestigate={searchInvestigate}
          />
        }
      />
      <PageContext tab={tab} showRange={showRange} range={tr.range} onRangeChange={tr.set} />
      <main className="overflow-auto" data-testid={`tab-panel-${tab}`}>
        {/* A render crash stays inside the tab; switching tabs clears it. */}
        <ErrorBoundary
          resetKey={tab}
          fallback={(error, retry) => (
            <ViewCrashed
              what={TAB_LABELS[tab]}
              error={error}
              onRetry={() => {
                // Bad data still in the cache would crash the redraw
                // too: drop every cached result so the view refetches.
                qc.resetQueries()
                retry()
              }}
            />
          )}
        >
          {tab === 'overview' && (
            <Overview range={tr.range} rangeKey={tr.queryKey} onOpenDevices={openDevices} />
          )}
          {tab === 'flows' && (
            <Flows range={tr.range} rangeKey={tr.queryKey} />
          )}
          {tab === 'devices' && (
            <Devices
              range={tr.range}
              rangeKey={tr.queryKey}
              onInvestigate={navigateToFlowsInvestigate}
            />
          )}
          {tab === 'alerts' && <Alerts />}
          {tab === 'settings' && <Settings />}
        </ErrorBoundary>
      </main>
      <Cmd />
    </div>
  )
}

/* ----------------------------- Page context row ----------------------------- */

function PageContext({
  tab,
  showRange,
  range,
  onRangeChange,
}: {
  tab: Tab
  showRange: boolean
  range: TimeRange
  onRangeChange: (r: TimeRange) => void
}) {
  return (
    <div className="flex items-center gap-3 px-4 bg-surface border-b border-line">
      <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold">
        {TAB_LABELS[tab]}
      </span>
      {showRange && (
        <span className="ml-auto flex items-center gap-2">
          <RefreshButton range={range} />
          <TimeRangeSelector range={range} onChange={onRangeChange} />
        </span>
      )}
    </div>
  )
}

// RefreshButton forces a one-shot refetch across every active query.
// Useful as a "force now" shortcut in live mode, and the only way to
// pull fresh data when the operator has pinned an absolute window
// (the QueryClient defaults pause auto-refresh in that mode).
function RefreshButton({ range }: { range: TimeRange }) {
  const qc = useQueryClient()
  const [spinning, setSpinning] = useState(false)
  const click = async () => {
    setSpinning(true)
    try {
      await qc.invalidateQueries()
    } finally {
      setTimeout(() => setSpinning(false), 400)
    }
  }
  const fixed = range.kind === 'absolute'
  return (
    <button
      type="button"
      onClick={click}
      aria-label="Refresh now"
      title={
        fixed
          ? 'Refresh — fixed time range pauses auto-refresh'
          : 'Refresh now'
      }
      className={`font-mono text-[11px] px-2 py-1 border ${
        fixed
          ? 'border-accent text-accent hover:bg-accent-wash'
          : 'border-line text-dim hover:border-accent hover:text-text'
      }`}
    >
      <span
        className={`inline-block ${spinning ? 'animate-spin' : ''}`}
        aria-hidden
      >
        ↻
      </span>{' '}
      refresh
    </button>
  )
}

/* ----------------------------- Top strip ----------------------------- */

// useHeadlineSummary is the single /api/summary?seconds=60 query
// shared by the top strip and the tab bar. One key, one fetch per
// interval, regardless of how many header widgets read it.
function useHeadlineSummary() {
  return useQuery({
    queryKey: ['summary', 'headline', 60],
    queryFn: () => api.summary(60),
    refetchInterval: useLiveInterval(2000),
  })
}

function Strip() {
  const { range } = useTimeRange()
  const summary = useHeadlineSummary()
  const ifaces = useQuery({
    queryKey: ['interfaces', 'strip'],
    queryFn: () => api.interfaces(60),
    refetchInterval: useLiveInterval(5000),
  })
  // Exporters heard from by any means, not only those with a flow
  // record in the minute: an sFlow agent on a quiet link can go minutes
  // between flow samples while its counter samples arrive every few
  // seconds, and it is still reporting.
  const heard = useQuery({
    queryKey: ['exporters', 'heard', 60],
    queryFn: () => api.exportersHeard(60),
    refetchInterval: useLiveInterval(5000),
  })
  // Same key and fetch as the tab bar's device count, so the two share
  // one cache entry and the strip's "known" always matches the badge.
  const devices = useDevicesBar()
  const [now, setNow] = useState<string>(() => dateTime(new Date()))
  useEffect(() => {
    const id = setInterval(() => setNow(dateTime(new Date())), 1000)
    return () => clearInterval(id)
  }, [])

  // Same query (key + fn) as the Overview storage panel, so the strip
  // and the panel share one cache entry and can never disagree. The
  // strip is on every tab, so it only asks for a refresh every 15s; on
  // the Overview the panel's 5s interval keeps both current.
  const storage = useStorageHealth(15000)
  const chLag = chLagPair(classifyStorage(storage.data, storage.error))

  // Unknown (loading / failed) renders "—", never a zero that reads
  // as real data; on failure the status pill says "error".
  const headline = summary.error ? undefined : summary.data
  const flows = headline ? fmt.num(headline.flows) : '—'
  const known = devices.isError ? undefined : devices.data?.count
  const heardN = heard.isError ? undefined : heard.data?.heard
  const exporters =
    heardN === undefined ? '—' : known === undefined ? fmt.num(heardN) : `${fmt.num(heardN)}/${fmt.num(known)}`
  const exportersTitle =
    heardN === undefined
      ? heard.error
        ? `exporters: ${heard.error.message}`
        : undefined
      : `${heardN} exporters heard from in the last 60 s (flow records, sFlow counter samples or NetFlow/IPFIX templates)` +
        (known === undefined ? '' : `, of ${known} devices known (the Devices tab: heard from in the last 30 days, flows in the last 5 min, or an SNMP walk in the last 7 days)`)
  // Status dot reflects live-vs-fixed mode plus connection health.
  // The mode part is what's actionable: in fixed mode the page is a
  // frozen snapshot and the operator should know nothing is moving
  // behind their back. "error" stays louder than "paused" because
  // it's a failure, not a deliberate state.
  const fixed = range.kind === 'absolute'
  const status: 'error' | 'connecting' | 'paused' | 'live' = summary.error
    ? 'error'
    : summary.isLoading
      ? 'connecting'
      : fixed
        ? 'paused'
        : 'live'
  // Persistent marker while the api serves requests unauthenticated
  // (open mode, no credential configured). The gate flips on the very
  // next request after the first API token is minted, and back when
  // the last one is revoked or expires, so the value hydrated before
  // React mounted is only the starting point: Settings → Auth & tokens
  // invalidates this query on every mint / revoke, and the interval
  // catches changes made elsewhere (another tab, an expiry). A failed
  // re-read keeps the last known value.
  const authCfg = useQuery({
    queryKey: EFFECTIVE_CONFIG_KEY,
    queryFn: async () => {
      await hydrateConfig()
      return getConfig()
    },
    initialData: getConfig,
    refetchInterval: 60_000,
  })
  const authOpen = authCfg.data.auth_mode === 'open' && authCfg.data.auth_open
  const statusDot =
    status === 'error'
      ? 'bg-crit'
      : status === 'live'
        ? 'bg-ok'
        : status === 'paused'
          ? 'bg-dim'
          : 'bg-warn'
  const statusText =
    status === 'error'
      ? 'text-crit'
      : status === 'live'
        ? 'text-ok'
        : status === 'paused'
          ? 'text-dim'
          : 'text-warn'

  return (
    <div className="flex items-center gap-6 px-4 bg-surface border-b border-line font-mono text-[11px] text-dim tabular whitespace-nowrap overflow-hidden">
      <span className="flex items-center gap-2">
        <span className={`w-1.5 h-1.5 rounded-full ${statusDot} ${status === 'live' ? 'animate-pulse' : ''}`} />
        <span className={`${statusText} text-[10.5px] uppercase tracking-[0.08em]`}>{status}</span>
      </span>
      <Pair label="flows · 60s" value={flows} />
      {heard.error ? (
        <Pair label="exporters" value="error" tone="text-crit" title={exportersTitle} testid="strip-exporters" />
      ) : (
        <Pair label="exporters" value={exporters} title={exportersTitle} testid="strip-exporters" />
      )}
      {ifaces.error ? (
        <Pair
          label="interfaces"
          value="error"
          tone="text-crit"
          title={`interfaces: ${ifaces.error.message}`}
          testid="strip-interfaces"
        />
      ) : (
        <Pair
          label="interfaces"
          value={ifaces.data ? fmt.num(ifaces.data.total) : '—'}
          title="Interfaces with sFlow counter samples in the last 60 s. NetFlow-only exporters send none."
          testid="strip-interfaces"
        />
      )}
      <Pair label="ch lag" {...chLag} />
      <div className="ml-auto flex items-center gap-6">
        {authOpen && (
          <span
            className="text-warn text-[10px] uppercase tracking-[0.08em]"
            title="FLOWSCOPE_AUTH_MODE=open and no shared token, API token or OIDC session key is configured: anyone who can reach this address can read and change everything. Requests served this way are counted in flowscope_api_unauth_requests_total."
            data-testid="auth-open-marker"
          >
            API open · no authentication
          </span>
        )}
        <span className="text-text" data-testid="strip-clock">{now}</span>
      </div>
    </div>
  )
}

// chLagPair renders ClickHouse insert lag (now − newest flow row) for
// the strip. "—" while the first fetch is in flight; a failed fetch
// says "error" rather than a reassuring number.
function chLagPair(s: StorageStatus): { value: string; tone?: string; title?: string } {
  switch (s.kind) {
    case 'error':
      return { value: 'error', tone: 'text-crit', title: `storage health: ${s.error.message}` }
    case 'unknown':
      return { value: '—' }
    case 'empty':
      return {
        value: '>24h',
        tone: 'text-crit',
        title: 'no flow rows written to ClickHouse in the last 24h',
      }
    case 'lag':
      return {
        value: fmtLag(s.seconds),
        tone: s.tone === 'ok' ? undefined : TONE_TEXT[s.tone],
        title: 'ClickHouse insert lag: now − newest flow row',
      }
  }
}

function Pair({
  label,
  value,
  tone,
  title,
  testid,
}: {
  label: string
  value: string
  tone?: string
  title?: string
  testid?: string
}) {
  return (
    <span className="flex items-baseline gap-2" title={title} data-testid={testid}>
      <span className="text-faint text-[10px] uppercase tracking-[0.08em]">{label}</span>
      <span className={tone ?? 'text-text'}>{value}</span>
    </span>
  )
}

/* ----------------------------- Brand + tabs ----------------------------- */

// useDevicesBar is the /api/devices?seconds=300 query behind the tab
// bar's device count and the top strip's "known" exporters. One key,
// one fetch.
function useDevicesBar() {
  return useQuery({
    queryKey: ['devices', 'bar'],
    queryFn: () => api.devices(300),
    refetchInterval: useLiveInterval(10_000),
  })
}

function Bar({ tab, onTab, search }: { tab: Tab; onTab: (t: Tab) => void; search: ReactNode }) {
  const summary = useHeadlineSummary()
  const devices = useDevicesBar()
  // Alerts are not time-windowed: the badge keeps updating even when
  // a fixed range is pinned, so a plain interval rather than
  // useLiveInterval. Shares its key with the Alerts tab and Overview
  // so all three dedupe to one fetch.
  const alertSummary = useQuery({
    queryKey: ['alerts', 'summary'],
    queryFn: () => api.alertSummary(),
    refetchInterval: 5_000,
  })

  const flowCount = summary.isError ? undefined : summary.data?.flows
  const deviceCount = devices.isError ? undefined : devices.data?.count
  const openAlertCount = alertSummary.isError
    ? undefined
    : alertSummary.data
      ? alertSummary.data.open_critical +
        alertSummary.data.open_warning +
        alertSummary.data.open_info
      : undefined
  // Critical alerts get a louder treatment so the operator can spot
  // them without reading the number. Warning/info still light up the
  // tab but in the muted style.
  const alertTone = alertSummary.data && alertSummary.data.open_critical > 0 ? 'crit' : undefined

  return (
    <div
      className="grid items-center bg-ink border-b border-line"
      // The tabs keep the width their labels and counts need and take
      // the slack; the search box and the account group give way first
      // (down to 160px and to the group's own width) when the window is
      // too narrow for 320px each.
      style={{
        gridTemplateColumns: '200px minmax(max-content, 1fr) minmax(160px, 320px) minmax(max-content, 320px)',
      }}
    >
      <div className="flex items-center gap-3 px-4 h-full border-r border-line">
        <Brand testid="brand-name" />
      </div>
      <div className="flex h-full">
        <TabBtn id="overview" active={tab} onTab={onTab} label="Overview" />
        <TabBtn id="flows" active={tab} onTab={onTab} label="Flows" count={fmt.compact(flowCount)} />
        <TabBtn id="devices" active={tab} onTab={onTab} label="Devices" count={fmt.compact(deviceCount)} />
        <TabBtn id="alerts" active={tab} onTab={onTab} label="Alerts" count={fmt.compact(openAlertCount)} tone={alertTone} />
        <TabBtn id="settings" active={tab} onTab={onTab} label="Settings" />
      </div>
      <div className="px-4">{search}</div>
      <div
        className="flex items-center justify-end gap-3 px-4 h-full border-l border-line"
        data-testid="bar-account"
      >
        <ThemeToggle />
        <a className="text-faint text-[11px] hover:text-text" href="/metrics">/metrics</a>
        <UserChip />
      </div>
    </div>
  )
}

/* ----------------------------- User chip ----------------------------- */

// UserChip fetches /auth/me on app boot. When an OIDC session exists
// it renders the operator's initials + email; when there is none but
// this browser holds an API token it says so; otherwise it falls back
// to the unauthenticated marker. Clicking the chip when signed in
// (either way) opens a small menu with "sign out"; when signed out
// there is no menu.
//
// Signing out drops both credentials — the session cookie and the
// stored token — and reloads. If the api requires one, the reload
// lands on the sign-in page (main.tsx); if it is open, on the app.
function UserChip() {
  const me = useQuery({
    queryKey: ['auth-me'],
    queryFn: () => api.authMe(),
    // The /auth/me endpoint is cheap and stateless; refetching on
    // window focus keeps the chip honest if the operator just logged
    // out in another tab. No interval: polling an identity check is
    // overkill and causes a visible chip flicker on retry.
    refetchOnWindowFocus: true,
    refetchInterval: false,
    retry: false,
    staleTime: 30_000,
  })
  const [open, setOpen] = useState(false)
  const signOut = async () => {
    // Render-on-state-change rule: close the menu first, then perform
    // the async work. Otherwise the menu lingers while the logout
    // request flies and the dashboard feels unresponsive.
    setOpen(false)
    try {
      await api.authLogout()
    } catch {
      /* clearing the cookie is best-effort */
    }
    setSettingsAuthToken('')
    // Reload so nothing fetched with the old credential stays on
    // screen.
    window.location.assign('/')
  }
  if (me.isLoading) {
    return (
      <span className="flex items-center gap-2 px-2 py-1 border border-line text-[12px] text-faint">
        …
      </span>
    )
  }
  if (!me.data && hasSettingsAuthToken()) {
    return (
      <div className="relative">
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          className="flex items-center gap-2 px-2 py-1 border border-line text-[12px] text-dim hover:bg-surface"
          aria-expanded={open}
          title="Signed in with the API token saved in this browser"
          data-testid="user-chip"
        >
          <span className="font-normal">API token</span>
        </button>
        {open && (
          <div className="absolute right-0 mt-1 w-56 border border-line bg-surface z-10">
            <button
              type="button"
              onClick={signOut}
              className="block w-full text-left px-3 py-2 text-[12px] hover:bg-raise"
              data-testid="user-sign-out"
            >
              sign out
            </button>
          </div>
        )}
      </div>
    )
  }
  if (!me.data) {
    return (
      <span className="flex items-center gap-2 px-2 py-1 border border-line text-[12px] text-dim">
        <span className="font-normal">signed out</span>
      </span>
    )
  }
  const email = me.data.email || me.data.subject
  const initials = email
    .split(/[.@]/)
    .filter(Boolean)
    .slice(0, 2)
    .map((s) => s[0]?.toUpperCase())
    .join('') || '·'
  return (
    <div className="relative">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex items-center gap-2 px-2 py-1 border border-line text-[12px] hover:bg-surface"
        aria-expanded={open}
        data-testid="user-chip"
      >
        <span className="font-medium">{initials}</span>
        <span className="text-dim">·</span>
        <span className="text-dim font-normal truncate max-w-[16ch]" title={email}>{email}</span>
      </button>
      {open && (
        <div className="absolute right-0 mt-1 w-56 border border-line bg-surface z-10">
          <div className="px-3 py-2 border-b border-line/60 text-[11px] text-faint font-mono">
            scope · {me.data.scope}
          </div>
          <button
            type="button"
            onClick={signOut}
            className="block w-full text-left px-3 py-2 text-[12px] hover:bg-raise"
            data-testid="user-sign-out"
          >
            sign out
          </button>
        </div>
      )}
    </div>
  )
}

function TabBtn({
  id,
  active,
  onTab,
  label,
  count,
  tone,
}: {
  id: Tab
  active: Tab
  onTab: (t: Tab) => void
  label: string
  count?: string
  tone?: 'crit'
}) {
  const selected = active === id
  const countClass = tone === 'crit' ? 'text-crit' : 'text-faint'
  return (
    <button
      onClick={() => onTab(id)}
      aria-selected={selected}
      data-testid={`tab-${id}`}
      className={`relative px-4 h-full flex items-center gap-2 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      <span>{label}</span>
      {count && <span className={`font-mono text-[11px] tabular ${countClass}`}>{count}</span>}
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

/* ----------------------------- Bottom command line ----------------------------- */

function Cmd() {
  return (
    <div className="flex items-center gap-4 px-4 border-t border-line bg-surface font-mono text-[10.5px] text-faint tracking-[0.02em]">
      <Kbd>↑↓</Kbd>
      <span>navigate</span>
      <Kbd>Enter</Kbd>
      <span>open</span>
      <Kbd>/</Kbd>
      <span>search</span>
      <Kbd>?</Kbd>
      <span>help</span>
      <div className="ml-auto flex gap-4">
        <a className="text-accent" href="/api/summary">api</a>
        <a className="text-accent" href="/metrics">metrics</a>
        <span>v1 · build dev</span>
      </div>
    </div>
  )
}

function Kbd({ children }: { children: ReactNode }) {
  return (
    <span className="text-dim border border-line px-1.5 py-px text-[10px]">{children}</span>
  )
}

