import { useQuery } from '@tanstack/react-query'
import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from 'react'
import { api, fmt, labelExporter, labelInterface, type SearchDevice, type SearchInterface } from '../api'
import type { Filter } from '../filters'
import {
  SEARCH_MAX_CHARS,
  SEARCH_MIN_CHARS,
  flowSuggestions,
  isEditableTarget,
  modalOpen,
  stillMatching,
  type FlowSuggestion,
} from '../lib/search'

// How long the text must rest before the server is asked.
const DEBOUNCE_MS = 200

const IS_MAC =
  typeof navigator !== 'undefined' && /Mac|iPhone|iPad|iPod/.test(navigator.platform || navigator.userAgent)

// One row of the list, in the order the arrow keys walk it.
type Item =
  | { kind: 'flow'; key: string; suggestion: FlowSuggestion }
  | { kind: 'device'; key: string; device: SearchDevice }
  | { kind: 'interface'; key: string; iface: SearchInterface }

const GROUP_LABEL: Record<Item['kind'], string> = {
  flow: 'flows',
  device: 'devices',
  interface: 'interfaces',
}

function useDebounced<T>(value: T, ms: number): T {
  const [settled, setSettled] = useState(value)
  useEffect(() => {
    const id = setTimeout(() => setSettled(value), ms)
    return () => clearTimeout(id)
  }, [value, ms])
  return settled
}

// GlobalSearch is the header search box: devices and interfaces found
// by the server (/api/search, bounded per group), plus flow searches
// read from the text itself (an address, a port, an AS number).
//
// Ctrl+K / ⌘K focuses it from anywhere; "/" does when the focus is not
// in a field. Arrow keys move through the rows, Enter or a click opens
// one, Escape closes the list and leaves the box.
export function GlobalSearch({
  onOpenDevice,
  onOpenInterface,
  onInvestigate,
}: {
  onOpenDevice: (exporter: string) => void
  onOpenInterface: (exporter: string, ifindex: number) => void
  onInvestigate: (chips: Filter[]) => void
}) {
  const inputRef = useRef<HTMLInputElement>(null)
  const listId = useId()
  const [text, setText] = useState('')
  // The list shows while the box has the focus and holds text.
  const [focused, setFocused] = useState(false)
  // False after Escape, until the text changes or the box is focused
  // again.
  const [dismissed, setDismissed] = useState(false)
  const [active, setActive] = useState(0)

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      // Chrome sends a keydown without a key when it fills a field in.
      if (typeof e.key !== 'string') return
      const k = e.key.toLowerCase()
      const focusBox =
        (k === 'k' && (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey) ||
        (e.key === '/' && !e.ctrlKey && !e.metaKey && !e.altKey && !isEditableTarget(e.target))
      if (!focusBox) return
      // Under a dialog or drawer the box is out of reach: the focus,
      // and the dialog's own Escape, stay where they are.
      if (modalOpen()) return
      e.preventDefault()
      inputRef.current?.focus()
      inputRef.current?.select()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])

  const live = text.trim()
  const term = useDebounced(live, DEBOUNCE_MS)
  const searchable = live.length >= SEARCH_MIN_CHARS
  const q = useQuery({
    queryKey: ['search', term],
    queryFn: () => api.search(term),
    enabled: term.length >= SEARCH_MIN_CHARS,
    // The next keystroke asks again; a retry would only delay the
    // error row.
    retry: false,
    // While a longer or shorter version of the same text loads, keep
    // the rows already shown, so the list does not blink on every
    // keystroke. Unrelated text starts from an empty list.
    placeholderData: (prev, prevQuery) => {
      const was = prevQuery?.queryKey[1]
      return typeof was === 'string' && (term.startsWith(was) || was.startsWith(term)) ? prev : undefined
    },
  })
  // Rows from the server answer `term`, or an earlier text while
  // `term` loads, and the box may already hold something else. Until
  // the answer for what it holds arrives, only the rows that match
  // that text too stay listed: Enter never opens one the text rules
  // out.
  const answered = live === term && !q.isPlaceholderData
  const data = searchable && term.length >= SEARCH_MIN_CHARS ? q.data : undefined
  const found = useMemo(
    () => (data && !answered ? stillMatching(data, live) : data),
    [data, answered, live],
  )
  const waiting = searchable && (live !== term || q.isFetching)
  const failed = searchable && live === term && q.isError ? q.error : null

  const suggestions = useMemo(() => flowSuggestions(live), [live])
  // Flow searches first: they are known as soon as the text is typed,
  // so the rows above the cursor do not move when the server answers.
  const items = useMemo<Item[]>(
    () => [
      ...suggestions.map((s): Item => ({ kind: 'flow', key: `flow/${s.id}`, suggestion: s })),
      ...(found?.devices ?? []).map((d): Item => ({ kind: 'device', key: `device/${d.exporter}`, device: d })),
      ...(found?.interfaces ?? []).map(
        (i): Item => ({ kind: 'interface', key: `interface/${i.exporter}/${i.ifindex}`, iface: i }),
      ),
    ],
    [suggestions, found],
  )
  const open = focused && !dismissed && live !== ''
  const activeIdx = items.length === 0 ? -1 : Math.min(active, items.length - 1)
  const optionId = (i: number) => `${listId}-option-${i}`

  useEffect(() => {
    if (!open || activeIdx < 0) return
    document.getElementById(`${listId}-option-${activeIdx}`)?.scrollIntoView({ block: 'nearest' })
  }, [open, activeIdx, listId])

  const activate = (item: Item) => {
    // Clear and close first, then navigate: the box is back to rest in
    // the same paint as the tab change.
    setText('')
    setActive(0)
    setDismissed(true)
    inputRef.current?.blur()
    if (item.kind === 'flow') onInvestigate(item.suggestion.chips)
    else if (item.kind === 'device') onOpenDevice(item.device.exporter)
    else onOpenInterface(item.iface.exporter, item.iface.ifindex)
  }

  const onKeyDown = (e: ReactKeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Escape') {
      // Only this box reacts: a drawer or dialog behind it stays open.
      e.nativeEvent.stopPropagation()
      setDismissed(true)
      inputRef.current?.blur()
      return
    }
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault()
      if (!open) {
        setDismissed(false)
        return
      }
      if (items.length === 0) return
      const step = e.key === 'ArrowDown' ? 1 : -1
      setActive((activeIdx + step + items.length) % items.length)
      return
    }
    if (e.key === 'Enter' && open && activeIdx >= 0) {
      e.preventDefault()
      // Opening a row takes the focus out of the box; the same Enter
      // must not go on to a page that acts on it (Investigate would
      // open its highlighted flow).
      e.nativeEvent.stopPropagation()
      activate(items[activeIdx])
    }
  }

  const more = !!found && (found.truncated.devices || found.truncated.interfaces)
  const noServerRows = !!found && found.devices.length === 0 && found.interfaces.length === 0
  let status: { text: string; tone: string } | null = null
  if (failed) status = { text: `search failed · ${failed.message}`, tone: 'text-crit' }
  else if (waiting) status = { text: 'searching…', tone: 'text-faint' }
  else if (!searchable && items.length === 0)
    status = { text: `type at least ${SEARCH_MIN_CHARS} characters`, tone: 'text-faint' }
  else if (noServerRows)
    status = {
      text: items.length === 0 ? 'no matches' : 'no matching devices or interfaces',
      tone: 'text-dim',
    }
  else if (more) status = { text: 'more matches · keep typing to narrow', tone: 'text-faint' }

  return (
    <div className="relative">
      <div className="flex items-center gap-2 px-3 h-7 bg-surface border border-line focus-within:border-accent">
        <span className="text-faint text-[12px]" aria-hidden>
          ⌕
        </span>
        <input
          ref={inputRef}
          type="text"
          role="combobox"
          aria-label="Search devices, interfaces and IPs"
          aria-autocomplete="list"
          aria-expanded={open}
          aria-controls={listId}
          aria-activedescendant={open && activeIdx >= 0 ? optionId(activeIdx) : undefined}
          autoComplete="off"
          spellCheck={false}
          maxLength={SEARCH_MAX_CHARS}
          placeholder="search devices, interfaces, IPs"
          data-testid="global-search"
          value={text}
          onChange={(e) => {
            setText(e.target.value)
            setActive(0)
            setDismissed(false)
          }}
          onFocus={() => {
            setFocused(true)
            setDismissed(false)
          }}
          // A click on a row does not take the focus (see the list's
          // onMouseDown), so losing it means the operator went
          // elsewhere: a click outside, Tab, or another window.
          onBlur={() => setFocused(false)}
          onKeyDown={onKeyDown}
          className="w-full min-w-0 text-[12.5px] placeholder:text-faint bg-transparent outline-none"
        />
        <span
          className="shrink-0 whitespace-nowrap text-faint text-[10.5px] border border-line px-1.5 py-px font-mono"
          title={`${IS_MAC ? '⌘K' : 'Ctrl+K'} or / to search`}
          data-testid="global-search-hint"
        >
          {IS_MAC ? '⌘K' : 'Ctrl K'}
        </span>
      </div>
      {open && (
        <div
          className="absolute left-0 top-full mt-1 z-30 w-[520px] max-w-[calc(100vw-2rem)] max-h-[70vh] overflow-auto bg-surface border border-line shadow-xl"
          data-testid="global-search-results"
          // Keep the focus in the box while a row or the scrollbar is
          // pressed.
          onMouseDown={(e) => e.preventDefault()}
        >
          <div id={listId} role="listbox" aria-label="Search results">
            {items.map((item, i) => {
              const firstOfGroup = i === 0 || items[i - 1].kind !== item.kind
              const isActive = i === activeIdx
              return (
                <div key={item.key} role="presentation">
                  {firstOfGroup && (
                    <div
                      role="presentation"
                      className="px-3 pt-2 pb-1 text-[10px] uppercase tracking-[0.1em] text-faint font-semibold"
                    >
                      {GROUP_LABEL[item.kind]}
                    </div>
                  )}
                  <div
                    id={optionId(i)}
                    role="option"
                    aria-selected={isActive}
                    data-testid="global-search-item"
                    data-kind={item.kind}
                    data-active={isActive ? 'true' : undefined}
                    onMouseMove={() => {
                      if (!isActive) setActive(i)
                    }}
                    onClick={() => activate(item)}
                    className={`flex items-baseline gap-2 px-3 py-1.5 cursor-pointer border-l-2 ${
                      isActive ? 'bg-raise border-accent' : 'border-transparent'
                    }`}
                  >
                    <Row item={item} />
                  </div>
                </div>
              )
            })}
          </div>
          {status && (
            <div
              role={failed ? 'alert' : 'status'}
              data-testid={failed ? 'global-search-error' : 'global-search-status'}
              className={`px-3 py-2 font-mono text-[11px] ${status.tone} ${
                items.length > 0 ? 'border-t border-line' : ''
              }`}
            >
              {status.text}
            </div>
          )}
        </div>
      )}
    </div>
  )
}

function Row({ item }: { item: Item }) {
  if (item.kind === 'flow') {
    return (
      <>
        <span className="min-w-0 flex-1 truncate text-[12.5px] font-mono">{item.suggestion.label}</span>
        <span className="shrink-0 font-mono text-[10.5px] text-accent">investigate →</span>
      </>
    )
  }
  if (item.kind === 'device') {
    const lbl = labelExporter(item.device)
    return (
      <>
        <span className="min-w-0 flex-1 truncate text-[12.5px]">
          {lbl.primary}
          {lbl.secondary && <span className="ml-2 font-mono text-[11px] text-dim">{lbl.secondary}</span>}
        </span>
        <span className="shrink-0 font-mono text-[10.5px] text-faint">
          {item.device.last_heard ? `heard ${fmt.time(item.device.last_heard)}` : 'SNMP only'}
        </span>
      </>
    )
  }
  const lbl = labelInterface(item.iface)
  return (
    <>
      <span className="min-w-0 flex-1 truncate text-[12.5px]">
        {lbl.primary}
        {lbl.secondary && <span className="ml-2 text-[11px] text-dim">{lbl.secondary}</span>}
      </span>
      <span className="shrink-0 max-w-[45%] truncate font-mono text-[10.5px] text-faint">
        {item.iface.sys_name || item.iface.exporter}
      </span>
    </>
  )
}
