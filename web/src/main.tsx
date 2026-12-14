import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { App } from './App'
import { AppConfirmProvider } from './components/ui/appConfirm'
import { AppCrashed, ErrorBoundary } from './components/ui/ErrorBoundary'
import { hydrateConfig, onConfigChange } from './config'
import { TimeRangeProvider } from './timeRange'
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
hydrateConfig().finally(() => {
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      {/* Last resort: each tab has its own boundary (App.tsx); this one
          catches the shell itself so a crash never leaves a blank page. */}
      <ErrorBoundary fallback={(error) => <AppCrashed error={error} />}>
        <QueryClientProvider client={queryClient}>
          <TimeRangeProvider>
            <AppConfirmProvider>
              <App />
            </AppConfirmProvider>
          </TimeRangeProvider>
        </QueryClientProvider>
      </ErrorBoundary>
    </StrictMode>,
  )
})
