// Which memory rows say how full a device is.
//
// A Linux-based switch (Arista EOS) reports four RAM rows over SNMP:
// "RAM", "RAM (Buffers)", "RAM (Cache)" and "RAM (Unavailable)". Its
// plain "RAM" row counts the page cache and buffers as used, so it sits
// near 100% on a healthy switch. "RAM (Unavailable)" is the kernel's
// own figure for memory that cannot be handed out, and is the one to
// show. The alert rule device_memory_high makes the same choice
// (memoryPressureRows in internal/alerteng/rules_device.go); keep the
// two in step.

export const MEM_RAM = 'RAM'
export const MEM_BUFFERS = 'RAM (Buffers)'
export const MEM_CACHE = 'RAM (Cache)'
export const MEM_UNAVAILABLE = 'RAM (Unavailable)'

// memoryPressureComponents returns the rows the memory headline is
// taken from. Devices that report none of the Linux rows (Cisco pools,
// a single "Physical memory" row) get their rows back unchanged.
export function memoryPressureComponents<T extends { component: string }>(comps: T[]): T[] {
  const hasUnavailable = comps.some((c) => c.component === MEM_UNAVAILABLE)
  const kept = comps.filter((c) => {
    if (c.component === MEM_BUFFERS || c.component === MEM_CACHE) return false
    if (c.component === MEM_RAM && hasUnavailable) return false
    return true
  })
  return kept.length > 0 ? kept : comps
}

// memoryExcludesCache says whether the headline left cache and buffers
// out, so the tile can say so.
export function memoryExcludesCache(comps: { component: string }[]): boolean {
  return comps.some((c) => c.component === MEM_UNAVAILABLE)
}
