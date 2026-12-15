import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { api } from './api'
import { App } from './App'
import { bootAuth, type ProbeResult } from './authSession'
import { AuthGate } from './components/login/AuthGate'
import { AppConfirmProvider } from './components/ui/appConfirm'
import { AppCrashed, ErrorBoundary } from './components/ui/ErrorBoundary'
import { NotFound } from './components/ui/NotFound'
import { getConfig, hydrateConfig, onConfigChange } from './config'
import { isAppPath } from './lib/appPath'
import { restoreReturnPath } from './lib/loginReturn'
import { TimeRangeProvider } from './timeRange'
import './fonts'
import './index.css'

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      // Nothing polls unless it opts in. Live dashboard queries set
      // their own cadence via useLiveInterval(ms) (trailing-window
      // presets stream, absolute ranges freeze); alert queries use a
      // plain interval; config/settings/static queries never poll.
      // A global default interval would clobber in-progress settings
      // edits and flood per-row lookups (rDNS, service names).
      refetchInterval: false,
      refetchOnWindowFocus: false,
      retry: 1,
      staleTime: 30_000,
    },
  },
})

export { queryClient }

// A config that arrives after the first paint (the request at boot
// failed or timed out) is picked up the way a save in Settings >
// General is: everything refetches and re-renders with it.
onConfigChange(() => {
  void queryClient.invalidateQueries()
})

// Hydrate effective config (display name, default theme, default
// time range) before mounting so the first paint matches the
// admin-configured defaults. The hydrator has its own timeout — if
// the api is slow, fall through to the config this browser last saw
// (hard-coded defaults on a first visit) and keep trying behind the app.
//
// Then learn whether this browser may see the app at all. An api that
// says it is open is taken at its word and asked nothing more. Any
// other gets one authenticated read: a 401 means the first paint is the
// sign-in page, not an app whose every request fails. No answer in
// time, or an error, shows the app as before — if its requests then
// come back 401, the sign-in page takes over (authSession.ts).
async function boot() {
  await hydrateConfig()
  const authOpen = getConfig().auth_open
  let probe: ProbeResult = 'unknown'
  let expired = false
  if (!authOpen) {
    const check = await api.authProbe()
    if (check.kind === 'ok') probe = 'ok'
    else if (check.kind === 'unauthorized') {
      probe = 'unauthorized'
      expired = check.expired
    }
  }
  bootAuth({ authOpen, probe, expired })
  // An SSO sign-in comes back to "/": put the address the operator
  // asked for back before anything reads it.
  restoreReturnPath()
}

function mount() {
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      {/* Last resort: each tab has its own boundary (App.tsx); this one
          catches the shell itself so a crash never leaves a blank page. */}
      <ErrorBoundary fallback={(error) => <AppCrashed error={error} />}>
        <QueryClientProvider client={queryClient}>
          <TimeRangeProvider>
            <AppConfirmProvider>
              <AuthGate>
                <App />
              </AuthGate>
            </AppConfirmProvider>
          </TimeRangeProvider>
        </QueryClientProvider>
      </ErrorBoundary>
    </StrictMode>,
  )
}

// Any path but "/" is not a page of this app: say so, and ask the api
// nothing.
if (isAppPath(window.location.pathname)) {
  void boot().finally(mount)
} else {
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      <NotFound pathname={window.location.pathname} />
    </StrictMode>,
  )
}
