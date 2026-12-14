import { describe, expect, it } from 'vitest'
import { deviceVendorModel, formatModel, vendorModelLabel } from './oidModels'

const ARISTA_DESCR =
  'Arista Networks EOS version 4.31.2F running on an Arista Networks DCS-7050SX3-48YC8'

describe('deviceVendorModel', () => {
  it('names the vendor from the enterprise number and the model from the product table', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.9.1.2557', '')).toEqual({ vendor: 'Cisco', model: 'Catalyst 9300' })
    expect(deviceVendorModel('1.3.6.1.4.1.2636.1.1.1.2.29', '')).toEqual({ vendor: 'Juniper', model: 'MX series' })
  })

  it('ignores the leading dot gosnmp writes', () => {
    expect(deviceVendorModel('.1.3.6.1.4.1.9.1.2557', '')).toEqual({ vendor: 'Cisco', model: 'Catalyst 9300' })
  })

  it('matches a product by prefix', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.9.1.2557.4', null)).toEqual({ vendor: 'Cisco', model: 'Catalyst 9300' })
  })

  it('prefers the model an Arista device states in its sysDescr', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.30065.1.3011.7050.3741', ARISTA_DESCR)).toEqual({
      vendor: 'Arista',
      model: 'DCS-7050SX3-48YC8',
    })
  })

  it('falls back to the Arista product family when the sysDescr names no model', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.30065.1.3011.7050.3741', 'Arista Networks EOS')).toEqual({
      vendor: 'Arista',
      model: '7050 series',
    })
    expect(deviceVendorModel('1.3.6.1.4.1.30065.1.3011.7050.3741', undefined)).toEqual({
      vendor: 'Arista',
      model: '7050 series',
    })
  })

  it('reads a model from the sysDescr for Arista only', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.9.1.2557', ARISTA_DESCR)).toEqual({
      vendor: 'Cisco',
      model: 'Catalyst 9300',
    })
  })

  it('gives the vendor alone for a product that is not listed', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.9.1.99999', '')).toEqual({ vendor: 'Cisco', model: '' })
    expect(deviceVendorModel('1.3.6.1.4.1.674.10895.3000', '')).toEqual({ vendor: 'Dell', model: '' })
  })

  it('gives nothing for an enterprise number that is not listed', () => {
    expect(deviceVendorModel('1.3.6.1.4.1.99999.1', ARISTA_DESCR)).toEqual({ vendor: '', model: '' })
  })

  it('matches whole OID components, not digits', () => {
    // 1.3.6.1.4.1.90 starts with the text of Cisco's 1.3.6.1.4.1.9.
    expect(deviceVendorModel('1.3.6.1.4.1.90.1', '')).toEqual({ vendor: '', model: '' })
  })

  it('gives nothing when SNMP has not walked the device', () => {
    expect(deviceVendorModel('', '')).toEqual({ vendor: '', model: '' })
    expect(deviceVendorModel(null, null)).toEqual({ vendor: '', model: '' })
    expect(deviceVendorModel(undefined, undefined)).toEqual({ vendor: '', model: '' })
  })
})

describe('vendorModelLabel', () => {
  it('joins vendor and model, or gives the vendor alone', () => {
    expect(vendorModelLabel({ vendor: 'Arista', model: 'DCS-7050SX3-48YC8' })).toBe('Arista DCS-7050SX3-48YC8')
    expect(vendorModelLabel({ vendor: 'Dell', model: '' })).toBe('Dell')
    expect(vendorModelLabel({ vendor: '', model: '' })).toBe('')
  })
})

describe('formatModel', () => {
  it('is a dash with no sysObjectID', () => {
    expect(formatModel('')).toBe('—')
  })

  it('is vendor and model when both are known', () => {
    expect(formatModel('.1.3.6.1.4.1.9.1.2557')).toBe('Cisco Catalyst 9300')
    expect(formatModel('1.3.6.1.4.1.30065.1.3011.7050.3741', ARISTA_DESCR)).toBe('Arista DCS-7050SX3-48YC8')
  })

  it('shows the start of the product subtree for a known vendor with no listed model', () => {
    expect(formatModel('1.3.6.1.4.1.674.10895.3000.1.2')).toBe('Dell · 10895.3000.1')
    expect(formatModel('1.3.6.1.4.1.674')).toBe('Dell')
  })

  it('is the OID as given for a vendor that is not listed', () => {
    expect(formatModel('.1.3.6.1.4.1.99999.1')).toBe('.1.3.6.1.4.1.99999.1')
  })
})
