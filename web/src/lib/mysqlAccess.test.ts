import { describe, expect, it } from 'vitest'
import { myName, outOfReach, sortAccounts, throughRoles, type MyAccount } from '~/lib/mysqlAccess'

describe('mysql access', () => {
  it('writes an account with its host and a MariaDB role without one', () => {
    expect(myName({ user: 'ana', host: '%' })).toBe('ana@%')
    expect(myName({ user: 'reader' })).toBe('reader')
  })

  it('keeps accounts that reach past this database out of reach', () => {
    expect(outOfReach({ user: 'ana', host: '%' })).toBe('')
    expect(outOfReach({ user: 'ops', host: '%', global: ['RELOAD'] })).toBe('It holds RELOAD on every database')
    expect(outOfReach({ user: 'app', host: '%', elsewhere: ['billing'] })).toBe('It also holds privileges on billing')
    expect(outOfReach({ user: 'argus-ana-dba', host: 'localhost', argus: true })).toMatch(/Argus/)
  })

  it('shows what an account holds through each role', () => {
    const reader: MyAccount = { user: 'reader', role: true, database: ['SELECT'] }
    const ana: MyAccount = { user: 'ana', host: '%', database: ['INSERT'], memberOf: [{ role: { user: 'reader' }, default: true }] }
    expect(throughRoles(ana, [reader, ana])).toEqual([{ privileges: ['INSERT'] }, { via: 'reader', privileges: ['SELECT'] }])
  })

  it('lists people’s accounts, then roles, then Argus’s', () => {
    const list = sortAccounts([
      { user: 'argus-x', host: 'localhost', argus: true }, { user: 'writer', role: true }, { user: 'bob', host: '%' }, { user: 'ana', host: '%' },
    ])
    expect(list.map(myName)).toEqual(['ana@%', 'bob@%', 'writer', 'argus-x@localhost'])
  })
})
