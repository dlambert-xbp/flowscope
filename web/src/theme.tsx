import { useSyncExternalStore, type ReactNode } from 'react'
import { getConfig } from './config'

export type ThemePref = 'light' | 'dark' | 'system'
export type ResolvedTheme = 'light' | 'dark'

const STORAGE_KEY = 'flowscope-theme'

function readPref(): ThemePref {
  try {
    const v = localStorage.getItem(STORAGE_KEY)
    if (v === 'light' || v === 'dark' || v === 'system') return v
  } catch {
    // localStorage unavailable — fall through
  }
  // Operator-configured tenant default takes the next slot — falls
  // back to 'system' if config didn't load or set this key.
  const cfg = getConfig().default_theme
  if (cfg === 'light' || cfg === 'dark' || cfg === 'system') return cfg
  return 'system'
}

function resolve(pref: ThemePref): ResolvedTheme {
  if (pref === 'system') {
    return window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark'
  }
  return pref
}

// The theme is one piece of state for the whole page, not one per
// component. Every useTheme() caller subscribes to it, so a switch
// re-renders all of them together: the charts, which read the --color-*
// tokens when they draw, rebuild in the new theme's colours at once
// instead of keeping the old ones until they remount.
type ThemeState = { pref: ThemePref; resolved: ResolvedTheme }

let state: ThemeState | null = null
const listeners = new Set<() => void>()

// apply makes next the page's theme: <html data-theme> first, so that
// the subscribers re-rendering next read the new tokens, then the
// saved preference, then the subscribers.
function apply(next: ThemeState) {
  state = next
  document.documentElement.setAttribute('data-theme', next.resolved)
  try {
    localStorage.setItem(STORAGE_KEY, next.pref)
  } catch {
    // ignore — prefs won't persist across reloads
  }
  listeners.forEach((l) => l())
}

// snapshot sets the theme up on first use, after main.tsx has loaded
// the config that holds the tenant's default. Like the per-component
// hook it replaces, it saves the starting preference, which is what
// lets the bootstrap script in index.html paint the right theme first
// on the next load.
function snapshot(): ThemeState {
  if (state === null) {
    const pref = readPref()
    apply({ pref, resolved: resolve(pref) })
    window
      .matchMedia('(prefers-color-scheme: light)')
      .addEventListener('change', () => {
        if (state?.pref === 'system') apply({ pref: 'system', resolved: resolve('system') })
      })
  }
  return state!
}

function subscribe(onChange: () => void) {
  listeners.add(onChange)
  return () => {
    listeners.delete(onChange)
  }
}

function setPref(pref: ThemePref) {
  apply({ pref, resolved: resolve(pref) })
}

export function useTheme() {
  const { pref, resolved } = useSyncExternalStore(subscribe, snapshot)
  return { pref, setPref, resolved }
}

export function ThemeToggle() {
  const { pref, setPref } = useTheme()
  const opts: Array<{ id: ThemePref; label: string; icon: ReactNode }> = [
    { id: 'light', label: 'Light', icon: <SunIcon /> },
    { id: 'dark', label: 'Dark', icon: <MoonIcon /> },
    { id: 'system', label: 'System', icon: <MonitorIcon /> },
  ]
  return (
    <div
      role="radiogroup"
      aria-label="Theme"
      className="flex items-center border border-line"
    >
      {opts.map((o) => {
        const selected = pref === o.id
        return (
          <button
            key={o.id}
            role="radio"
            aria-checked={selected}
            aria-label={o.label}
            title={o.label}
            onClick={() => setPref(o.id)}
            className={`flex items-center justify-center w-7 h-6 transition-colors ${
              selected
                ? 'bg-accent-wash text-accent'
                : 'text-faint hover:text-text hover:bg-surface'
            }`}
          >
            {o.icon}
          </button>
        )
      })}
    </div>
  )
}

function SunIcon() {
  return (
    <svg
      width="13"
      height="13"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden
    >
      <circle cx="12" cy="12" r="4" />
      <path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41" />
    </svg>
  )
}

function MoonIcon() {
  return (
    <svg
      width="13"
      height="13"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden
    >
      <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z" />
    </svg>
  )
}

function MonitorIcon() {
  return (
    <svg
      width="13"
      height="13"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden
    >
      <rect x="2.5" y="3.5" width="19" height="13" rx="1.5" />
      <path d="M8 21h8M12 17v4" />
    </svg>
  )
}
