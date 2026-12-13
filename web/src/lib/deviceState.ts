// deviceState is the one definition of whether a device is reporting.
// It is judged from last_heard, the last time anything was received
// from the device (flow records, counter samples, NetFlow v9 / IPFIX
// datagrams), against the server's clock: never from flow records
// alone, the selected time range, or the browser's clock.
//
//   reporting   heard from within REPORTING_SECONDS
//   down        heard from before, but not that recently
//   snmp_only   never heard from; known because SNMP walks it

export const REPORTING_SECONDS = 300

export type DeviceState =
  | { kind: 'reporting'; since: number }
  | { kind: 'down'; since: number }
  | { kind: 'snmp_only' }

// since is seconds between last_heard and serverNowMs, never negative.
export function deviceState(lastHeard: string | undefined, serverNowMs: number): DeviceState {
  const t = lastHeard ? new Date(lastHeard).getTime() : NaN
  if (!Number.isFinite(t) || t <= 0) return { kind: 'snmp_only' }
  const since = Math.max(0, (serverNowMs - t) / 1000)
  return since < REPORTING_SECONDS ? { kind: 'reporting', since } : { kind: 'down', since }
}

// DEVICE_STATE_LABEL is the wording for each state, used wherever a
// state is named.
export const DEVICE_STATE_LABEL: Record<DeviceState['kind'], string> = {
  reporting: 'reporting',
  down: 'down',
  snmp_only: 'SNMP only',
}

export type DeviceStateCounts = Record<DeviceState['kind'], number>

export function countDeviceStates(
  devices: { last_heard?: string }[],
  serverNowMs: number,
): DeviceStateCounts {
  const out: DeviceStateCounts = { reporting: 0, down: 0, snmp_only: 0 }
  for (const d of devices) out[deviceState(d.last_heard, serverNowMs).kind]++
  return out
}
