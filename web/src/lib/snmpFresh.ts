// How old a device's last SNMP walk may be while SNMP still counts as
// working on it. A device is walked at the interval of the credential
// bound to it, which runs from seconds to a quarter of an hour, so one
// fixed window either hides the SNMP badge between two walks of a slow
// device or keeps it lit long after a fast one stopped answering.

// The snmp service's default walk interval (FLOWSCOPE_SNMP_INTERVAL),
// used for a device with no credential bound.
export const SNMP_DEFAULT_INTERVAL_SECONDS = 900

const FLOOR_SECONDS = 300
// One walk can run for a while, and the scheduler starts it on its own
// tick rather than on the second.
const SLACK_SECONDS = 120

// snmpFreshSeconds returns that age: two walk intervals and some slack,
// so one missed walk does not drop the badge and two do. Never under
// five minutes.
export function snmpFreshSeconds(intervalSec: number | null | undefined): number {
  const interval =
    typeof intervalSec === 'number' && Number.isFinite(intervalSec) && intervalSec > 0
      ? intervalSec
      : SNMP_DEFAULT_INTERVAL_SECONDS
  return Math.max(FLOOR_SECONDS, 2 * interval + SLACK_SECONDS)
}
