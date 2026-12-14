// Vendor and model of a device, from what SNMP read of it: the vendor
// from the enterprise number in its sysObjectID (1.3.6.1.4.1.<n>), the
// model from a curated table of product families per vendor (longest
// prefix wins) or, for Arista, from the model the device names in its
// own sysDescr. Nothing is guessed: an enterprise number that is not
// listed gives no vendor, and a product that is not listed gives no
// model. gosnmp returns OID strings with a leading dot, which is
// dropped before matching.

type ProductPrefix = { prefix: string; label: string }

type VendorEntry = {
  enterprise: string
  name: string
  products: ProductPrefix[]
}

const VENDORS: VendorEntry[] = [
  {
    enterprise: '1.3.6.1.4.1.9',
    name: 'Cisco',
    products: [
      { prefix: '1.3.6.1.4.1.9.1.516', label: 'Catalyst 3550' },
      { prefix: '1.3.6.1.4.1.9.1.696', label: 'Catalyst 3750' },
      { prefix: '1.3.6.1.4.1.9.1.1208', label: 'Catalyst 3850' },
      { prefix: '1.3.6.1.4.1.9.1.2557', label: 'Catalyst 9300' },
      { prefix: '1.3.6.1.4.1.9.1.2693', label: 'Nexus 9300' },
      { prefix: '1.3.6.1.4.1.9.1.1216', label: 'Nexus 7000' },
      { prefix: '1.3.6.1.4.1.9.1.1166', label: 'Nexus 5000' },
      { prefix: '1.3.6.1.4.1.9.1.1862', label: 'ASR 9000' },
      { prefix: '1.3.6.1.4.1.9.1.1864', label: 'ISR 4000' },
    ],
  },
  {
    enterprise: '1.3.6.1.4.1.30065',
    name: 'Arista',
    products: [
      { prefix: '1.3.6.1.4.1.30065.1.3011.7050', label: '7050 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7060', label: '7060 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7150', label: '7150 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7170', label: '7170 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7250', label: '7250 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7280', label: '7280 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7300', label: '7300 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7320', label: '7320 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7368', label: '7368 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7500', label: '7500 series' },
      { prefix: '1.3.6.1.4.1.30065.1.3011.7800', label: '7800 series' },
    ],
  },
  {
    enterprise: '1.3.6.1.4.1.2636',
    name: 'Juniper',
    products: [
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.21', label: 'EX series' },
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.29', label: 'MX series' },
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.31', label: 'QFX series' },
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.55', label: 'SRX series' },
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.57', label: 'PTX series' },
      { prefix: '1.3.6.1.4.1.2636.1.1.1.2.130', label: 'ACX series' },
    ],
  },
  { enterprise: '1.3.6.1.4.1.674', name: 'Dell', products: [] },
  { enterprise: '1.3.6.1.4.1.6027', name: 'Force10/Dell', products: [] },
  { enterprise: '1.3.6.1.4.1.4526', name: 'Netgear', products: [] },
  { enterprise: '1.3.6.1.4.1.890', name: 'Zyxel', products: [] },
  { enterprise: '1.3.6.1.4.1.14988', name: 'MikroTik', products: [] },
  { enterprise: '1.3.6.1.4.1.11', name: 'HP/Aruba', products: [] },
  { enterprise: '1.3.6.1.4.1.25506', name: 'H3C', products: [] },
  { enterprise: '1.3.6.1.4.1.2011', name: 'Huawei', products: [] },
  { enterprise: '1.3.6.1.4.1.12356', name: 'Fortinet', products: [] },
  { enterprise: '1.3.6.1.4.1.25461', name: 'Palo Alto', products: [] },
  { enterprise: '1.3.6.1.4.1.8741', name: 'Extreme', products: [] },
  { enterprise: '1.3.6.1.4.1.6486', name: 'Alcatel-Lucent', products: [] },
  { enterprise: '1.3.6.1.4.1.2620', name: 'Check Point', products: [] },
  // net-snmp's own enterprise number: what a Linux host, or an appliance
  // built on one that kept the stock agent, reports.
  { enterprise: '1.3.6.1.4.1.8072', name: 'net-snmp', products: [] },
]

function normalize(oid: string): string {
  if (!oid) return ''
  return oid.startsWith('.') ? oid.slice(1) : oid
}

function findVendor(oid: string): VendorEntry | undefined {
  return VENDORS.find(
    (v) => oid === v.enterprise || oid.startsWith(v.enterprise + '.'),
  )
}

function findProduct(oid: string, v: VendorEntry): ProductPrefix | undefined {
  return v.products
    .filter((p) => oid === p.prefix || oid.startsWith(p.prefix + '.'))
    .sort((a, b) => b.prefix.length - a.prefix.length)[0]
}

export type VendorModel = {
  // '' when the enterprise number is not one listed here, or SNMP has
  // not walked the device.
  vendor: string
  // '' when neither the product table nor the device's sysDescr names
  // one.
  model: string
}

// An EOS device ends its sysDescr with its own model: "Arista Networks
// EOS version 4.31.2F running on an Arista Networks DCS-7050SX3-48YC8".
// Only that exact wording is read, and only a single model-like word.
const ARISTA_DESCR_MODEL = /running on an Arista Networks ([A-Za-z0-9][A-Za-z0-9+._/-]{1,39})$/

function aristaModelFromDescr(sysDescr: string): string {
  return ARISTA_DESCR_MODEL.exec(sysDescr.trim())?.[1] ?? ''
}

// deviceVendorModel names a device's vendor and model from its latest
// walked sysObjectID and sysDescr. For Arista the model the device
// states in its sysDescr is preferred to the table's family ("7050
// series"): it is exact and it is the device's own.
export function deviceVendorModel(
  sysObjectID: string | null | undefined,
  sysDescr: string | null | undefined,
): VendorModel {
  const o = normalize(sysObjectID ?? '')
  const v = o ? findVendor(o) : undefined
  if (!v) return { vendor: '', model: '' }
  const stated = v.name === 'Arista' ? aristaModelFromDescr(sysDescr ?? '') : ''
  return { vendor: v.name, model: stated || (findProduct(o, v)?.label ?? '') }
}

// vendorModelLabel is the two as one text: "Arista DCS-7050SX3-48YC8",
// the vendor alone when the model is not known, '' when neither is.
export function vendorModelLabel(vm: VendorModel): string {
  return vm.model ? `${vm.vendor} ${vm.model}` : vm.vendor
}

// formatModel is the device detail's model cell. Beyond the vendor and
// model it falls back on what the sysObjectID itself says: the first
// tokens of the product subtree for a known vendor, the whole OID for
// an unknown one.
export function formatModel(oid: string, sysDescr = ''): string {
  const o = normalize(oid)
  if (!o) return '—'
  const vm = deviceVendorModel(o, sysDescr)
  if (!vm.vendor) return oid
  if (vm.model) return vendorModelLabel(vm)
  const v = findVendor(o)
  const tail = v ? o.slice(v.enterprise.length + 1) : ''
  if (!tail) return vm.vendor
  // Show the first 2–3 tokens after the enterprise OID; the full
  // string is preserved as the title attribute by the consumer.
  const tailShort = tail.split('.').slice(0, 3).join('.')
  return `${vm.vendor} · ${tailShort}`
}