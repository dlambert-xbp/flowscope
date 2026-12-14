// Pure helpers for the header search box: what the typed text could
// mean as a flow filter, worked out in the browser with no request.

import type { SearchResults } from '../api'
import type { Filter } from '../filters'

// The server answers only for at least this many characters, and
// refuses more than SEARCH_MAX_CHARS (store.SearchMinQueryLen /
// SearchMaxQueryLen).
export const SEARCH_MIN_CHARS = 2
export const SEARCH_MAX_CHARS = 100

// FlowSuggestion is one "show me the flows…" row: its text and the
// filter chips Flows → Investigate opens with.
export type FlowSuggestion = {
  // Stable within one list; used for the row's key and DOM id.
  id: string
  label: string
  chips: Filter[]
}

// isIPv4 holds for a dotted quad with each part 0–255 and no leading
// zeros ("192.0.2.7", not "192.0.2" or "192.0.2.07").
export function isIPv4(s: string): boolean {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(s)
  if (!m) return false
  return m.slice(1).every((o) => Number(o) <= 255 && (o.length === 1 || o[0] !== '0'))
}

// isIPv6 holds for a full or ::-compressed IPv6 address, with or
// without a dotted IPv4 tail ("2001:db8::1", "::ffff:192.0.2.7"). No
// zone, no brackets, no prefix length.
export function isIPv6(s: string): boolean {
  if (!s.includes(':') || !/^[0-9a-fA-F:.]+$/.test(s)) return false
  const gap = s.indexOf('::')
  // "::" may appear once; ":::" is two overlapping ones.
  if (gap !== s.lastIndexOf('::')) return false
  const groupsOf = (part: string) => (part === '' ? [] : part.split(':'))
  const groups =
    gap === -1 ? groupsOf(s) : [...groupsOf(s.slice(0, gap)), ...groupsOf(s.slice(gap + 2))]
  let words = 0
  for (let i = 0; i < groups.length; i++) {
    const g = groups[i]
    if (g.includes('.')) {
      // A dotted tail stands for the last two 16-bit words.
      if (i !== groups.length - 1 || !isIPv4(g)) return false
      words += 2
    } else {
      if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return false
      words += 1
    }
  }
  // "::" stands for at least one word of zeros.
  return gap === -1 ? words === 8 : words <= 7
}

// flowSuggestions reads text as an address, a port or an AS number and
// returns the flow searches it could stand for; none when it is none
// of those.
//
//   an IPv4 or IPv6 address → flows from it, flows to it
//   an integer 1–65535      → flows to that port
//   "AS64500" / "as 64500"  → flows from that AS, flows to it
export function flowSuggestions(text: string): FlowSuggestion[] {
  const t = text.trim()
  if (t === '') return []
  if (isIPv4(t) || isIPv6(t)) {
    const ip = t.toLowerCase()
    return [
      { id: 'src_addr', label: `flows from ${ip}`, chips: [{ key: 'src_addr', value: ip }] },
      { id: 'dst_addr', label: `flows to ${ip}`, chips: [{ key: 'dst_addr', value: ip }] },
    ]
  }
  if (/^\d{1,5}$/.test(t)) {
    const port = Number(t)
    if (port < 1 || port > 65535) return []
    const value = String(port)
    return [{ id: 'dst_port', label: `flows to port ${value}`, chips: [{ key: 'dst_port', value }] }]
  }
  const as = /^as\s*(\d{1,10})$/i.exec(t)
  if (as) {
    const n = Number(as[1])
    if (n < 1 || n > 4294967295) return []
    const value = String(n)
    return [
      { id: 'src_as', label: `flows from AS${value}`, chips: [{ key: 'src_as', value, label: `AS${value}` }] },
      { id: 'dst_as', label: `flows to AS${value}`, chips: [{ key: 'dst_as', value, label: `AS${value}` }] },
    ]
  }
  return []
}

// isEditableTarget holds when a key event's target takes typed text,
// so a bare "/" there is a character and not the search shortcut.
export function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  const tag = target.tagName
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable
}

// stillMatching keeps the rows of an answer to earlier text that also
// match the text now in the box, by the server's own test (the text as
// a substring of a device's name or address, or of an interface's name
// or description, ignoring case). While the answer for the new text is
// on its way the list then never offers a row the text rules out.
export function stillMatching(res: SearchResults, text: string): SearchResults {
  const t = text.trim().toLowerCase()
  const has = (s: string) => s.toLowerCase().includes(t)
  return {
    ...res,
    devices: res.devices.filter((d) => has(d.sys_name) || has(d.exporter)),
    interfaces: res.interfaces.filter((i) => has(i.if_descr) || has(i.if_alias)),
  }
}

// A modal (ui/Dialog, AlertDetail, FlowDrawer) covers the header: the
// search shortcuts must not move the focus out from under it.
export function modalOpen(): boolean {
  return document.querySelector('[aria-modal="true"]') !== null
}

// The header search announces where it went with a popstate event that
// carries this state, so a listener can tell it from back/forward and
// from the other code that announces an address change.
const SEARCH_ARRIVAL = 'flowscope.search'

export function searchArrival(): PopStateEvent {
  return new PopStateEvent('popstate', { state: SEARCH_ARRIVAL })
}

export function isSearchArrival(e: Event): boolean {
  return e instanceof PopStateEvent && e.state === SEARCH_ARRIVAL
}
