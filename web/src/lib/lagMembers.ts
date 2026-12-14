// Port-channel (LAG) membership as the SNMP walk read it, and what the
// Investigate interface picker does with it.
//
// A device usually reports the flows of a port-channel member under
// the port-channel's ifindex, so the physical port an operator reaches
// for often has no flows of its own. Whether a member reports under
// itself or under the port-channel depends on the vendor and sometimes
// on the direction, so nothing here hides or disables a member: a
// member with flows of its own is picked as it always was, and only a
// member proven to have none is swapped for its port-channel.

// LagIface is what these helpers read of an interface. The lag fields
// are optional because an api older than migration 000029 does not
// send them.
export type LagIface = {
  ifindex: number
  if_descr: string
  lag_ifindex?: number
  lag_name?: string
}

export type LagRef = { ifindex: number; name: string }

export function ifaceName(i: { ifindex: number; if_descr?: string; if_alias?: string }): string {
  return i.if_descr || i.if_alias || `ifindex ${i.ifindex}`
}

// lagOf is the port-channel an interface is a member of, or null when
// it is a member of none or the device did not say.
export function lagOf(i: LagIface | undefined): LagRef | null {
  if (!i || !i.lag_ifindex || i.lag_ifindex === i.ifindex) return null
  return { ifindex: i.lag_ifindex, name: i.lag_name || `ifindex ${i.lag_ifindex}` }
}

// IfaceFlowsSeen is what is known of one device's flows per interface
// in one direction over the window.
export type IfaceFlowsSeen = {
  // known: the totals loaded and the device has flows on some
  // interface. Without that, nothing is a fact about any one port.
  known: boolean
  // complete: an interface the totals do not list had no flows at all
  // (a full-length reply may simply have left it out).
  complete: boolean
  // flows in the chosen direction; undefined when the totals do not
  // list the interface.
  flowsOf: (ifindex: number) => number | undefined
}

// provenNoFlows is true only when the totals prove the interface
// carried no flows in the chosen direction.
export function provenNoFlows(ifindex: number, seen: IfaceFlowsSeen): boolean {
  if (!seen.known) return false
  const n = seen.flowsOf(ifindex)
  if (n === undefined) return seen.complete
  return n <= 0
}

// lagRedirect decides what picking an interface filters on. It returns
// the port-channel to filter on instead when the interface is a member
// of a known port-channel and is proven to have no flows of its own in
// the chosen direction; otherwise null, and the interface itself is
// filtered on, as before.
export function lagRedirect(i: LagIface, seen: IfaceFlowsSeen): LagRef | null {
  const lag = lagOf(i)
  if (!lag) return null
  return provenNoFlows(i.ifindex, seen) ? lag : null
}

// PickerRow is one row of the picker list. under is true for a member
// listed beneath its port-channel.
export type PickerRow<T> = { iface: T; under: boolean }

// groupLagMembers lists members beneath their port-channel. sorted is
// the list in the order the picker would otherwise show it. A member
// moves under its port-channel when the port-channel is in the list
// and keepPlace(member) is false; the picker keeps the place of a
// member that carries flows of its own or was named exactly. Members
// keep their order under the port-channel; nothing is dropped.
export function groupLagMembers<T extends LagIface>(sorted: T[], keepPlace: (i: T) => boolean): PickerRow<T>[] {
  const listed = new Set(sorted.map((i) => i.ifindex))
  const under = new Map<number, T[]>()
  for (const i of sorted) {
    const lag = lagOf(i)
    if (!lag || !listed.has(lag.ifindex) || keepPlace(i)) continue
    // A port-channel that is itself listed as a member of another
    // interface stays where it is, so no row can end up under a row
    // that has moved.
    if (sorted.some((m) => m.lag_ifindex === i.ifindex && m.ifindex !== i.ifindex)) continue
    const list = under.get(lag.ifindex)
    if (list) list.push(i)
    else under.set(lag.ifindex, [i])
  }
  const moved = new Set<number>()
  for (const list of under.values()) for (const i of list) moved.add(i.ifindex)
  const out: PickerRow<T>[] = []
  for (const i of sorted) {
    if (moved.has(i.ifindex)) continue
    out.push({ iface: i, under: false })
    for (const m of under.get(i.ifindex) ?? []) out.push({ iface: m, under: true })
  }
  return out
}

// RedirectNote is what the "showing the port-channel instead" note
// says: the member the operator picked and the port-channel shown.
export type RedirectNote = { member: LagRef; lag: LagRef }

// redirectNote resolves a chip that was swapped for a port-channel
// (chipIfindex, picked via the member viaIfindex) against the device's
// interfaces. It returns null unless the inventory confirms that the
// member is in that port-channel, so a stale or hand-edited address
// never states a membership the device did not report.
export function redirectNote(
  chipIfindex: number,
  viaIfindex: number,
  ifaces: LagIface[] | undefined,
): RedirectNote | null {
  if (!ifaces || !Number.isInteger(chipIfindex) || !Number.isInteger(viaIfindex)) return null
  const member = ifaces.find((i) => i.ifindex === viaIfindex)
  const lag = lagOf(member)
  if (!member || !lag || lag.ifindex !== chipIfindex) return null
  return { member: { ifindex: member.ifindex, name: ifaceName(member) }, lag }
}

// FlippedRedirect is what a swapped chip becomes when the operator
// flips it to the other direction.
//   lag, noted     the port-channel, still noted as picked via the member
//   member         the member itself: it is not proven to have no flows
//                  of its own that way
//   lag, not noted the port-channel alone: the device's interfaces do
//                  not confirm the member, so nothing is said of it
export type FlippedRedirect =
  | { show: 'lag'; noted: boolean }
  | { show: 'member'; member: LagRef }

// flipRedirect decides that. A swap was decided for one direction and
// says nothing of the other: a member can report its own flows in and
// none out. So the member is put through lagRedirect again, with what
// is known of the new direction (seen).
export function flipRedirect(
  chipIfindex: number,
  viaIfindex: number,
  ifaces: LagIface[] | undefined,
  seen: IfaceFlowsSeen,
): FlippedRedirect {
  const note = redirectNote(chipIfindex, viaIfindex, ifaces)
  const member = note && ifaces?.find((i) => i.ifindex === viaIfindex)
  if (!note || !member) return { show: 'lag', noted: false }
  return lagRedirect(member, seen) ? { show: 'lag', noted: true } : { show: 'member', member: note.member }
}

// lagMemberNames lists the names of a port-channel's members, in
// ifindex order, from the device's interfaces.
export function lagMemberNames(lagIfindex: number, ifaces: LagIface[] | undefined): string[] {
  return (ifaces ?? [])
    .filter((i) => i.lag_ifindex === lagIfindex && i.ifindex !== lagIfindex)
    .sort((a, b) => a.ifindex - b.ifindex)
    .map(ifaceName)
}
