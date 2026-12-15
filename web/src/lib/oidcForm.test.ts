import { describe, expect, it } from 'vitest'
import { formatList, parseDomainList, parseEmailList, policyFieldError } from './oidcForm'

describe('parseDomainList', () => {
  it('is empty for blank input', () => {
    expect(parseDomainList('')).toEqual([])
    expect(parseDomainList('  \n , ,\n')).toEqual([])
  })

  it('splits on commas and line breaks', () => {
    expect(parseDomainList('example.com, example.org\nexample.net')).toEqual([
      'example.com',
      'example.org',
      'example.net',
    ])
    expect(parseDomainList('example.com\r\nexample.org')).toEqual(['example.com', 'example.org'])
  })

  it('trims, lower-cases and drops a leading @', () => {
    expect(parseDomainList('  Example.COM ,@example.org, @ Example.NET')).toEqual([
      'example.com',
      'example.org',
      'example.net',
    ])
  })

  it('drops duplicates, keeping the first', () => {
    expect(parseDomainList('example.org, example.com, EXAMPLE.ORG, @example.com')).toEqual([
      'example.org',
      'example.com',
    ])
  })

  it('does not split on spaces or repair an entry: the api refuses it by name', () => {
    expect(parseDomainList('exa mple.com')).toEqual(['exa mple.com'])
    expect(parseDomainList('example.com.')).toEqual(['example.com.'])
    expect(parseDomainList('*.example.com')).toEqual(['*.example.com'])
  })
})

describe('parseEmailList', () => {
  it('splits, trims, lower-cases and drops duplicates', () => {
    expect(parseEmailList(' Root@Example.com,\nops@example.org\nroot@example.com ')).toEqual([
      'root@example.com',
      'ops@example.org',
    ])
  })

  it('keeps the @ of an address', () => {
    expect(parseEmailList('@example.com')).toEqual(['@example.com'])
  })

  it('is empty for blank input', () => {
    expect(parseEmailList('\n\n')).toEqual([])
  })
})

describe('formatList', () => {
  it('shows one entry per line', () => {
    expect(formatList(['example.com', 'example.org'])).toBe('example.com\nexample.org')
  })

  it('is empty for a missing list', () => {
    expect(formatList(undefined)).toBe('')
    expect(formatList(null)).toBe('')
    expect(formatList([])).toBe('')
  })

  it('round-trips through the parsers', () => {
    const domains = ['example.com', 'example.org']
    expect(parseDomainList(formatList(domains))).toEqual(domains)
    const emails = ['root@example.com', 'ops@example.org']
    expect(parseEmailList(formatList(emails))).toEqual(emails)
  })
})

describe('policyFieldError', () => {
  const refused = (reason: string) =>
    new Error(`PUT /api/settings/oidc → 400: ${JSON.stringify({ error: reason })}`)

  it('names the field of an api refusal', () => {
    expect(
      policyFieldError(refused('oidc: allowed_domains: "exa mple.com" is not a valid domain: only letters')),
    ).toEqual({ field: 'allowed_domains', message: '"exa mple.com" is not a valid domain: only letters' })
    expect(policyFieldError(refused('oidc: default_scope: "owner" is not one of read, write, admin'))).toEqual({
      field: 'default_scope',
      message: '"owner" is not one of read, write, admin',
    })
    expect(
      policyFieldError(refused('oidc: admin_emails: "root@example.net" is not in an allowed domain')),
    ).toEqual({ field: 'admin_emails', message: '"root@example.net" is not in an allowed domain' })
  })

  it('reads a refusal that is not wrapped in JSON', () => {
    expect(policyFieldError('oidc: allowed_domains: add at least one allowed email domain')).toEqual({
      field: 'allowed_domains',
      message: 'add at least one allowed email domain',
    })
  })

  it('is null for a refusal about another field', () => {
    expect(policyFieldError(refused('oidc: enabled requires issuer, client_id, redirect_uri'))).toBeNull()
  })

  it('is null for failures that are not a validation refusal', () => {
    expect(policyFieldError(new Error('PUT /api/settings/oidc → 403: session scope insufficient'))).toBeNull()
    expect(policyFieldError(new Error('Failed to fetch'))).toBeNull()
    expect(policyFieldError(undefined)).toBeNull()
    expect(policyFieldError(null)).toBeNull()
    expect(policyFieldError('')).toBeNull()
  })

  it('survives a body that only looks like JSON', () => {
    expect(policyFieldError(new Error('PUT /api/settings/oidc → 400: {not json'))).toBeNull()
  })
})
