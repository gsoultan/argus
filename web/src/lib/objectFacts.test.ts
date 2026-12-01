import { describe, expect, it } from 'vitest'
import { factsTitle, objectFacts, ownerApart, serverTime } from './objectFacts'

describe('serverTime', () => {
  it('reads the server clock as written, with no zone shift', () => {
    expect(serverTime('2025-03-03T14:02:59')).toBe('3 Mar 2025, 14:02')
    expect(serverTime('2025-03-03T14:02:59', false)).toBe('3 Mar 2025')
    expect(serverTime('')).toBe('')
    expect(serverTime(undefined)).toBe('')
  })
})

describe('objectFacts', () => {
  it('says Postgres keeps no creation date instead of leaving it blank', () => {
    expect(objectFacts('postgres', { kind: 'table', owner: 'orders_app' })).toEqual([
      { label: 'Owner', value: 'orders_app', note: undefined },
      { label: 'Created', value: 'not recorded by Postgres', missing: true },
    ])
  })
  it('names a SQL Server owner that comes from the schema', () => {
    const f = objectFacts('mssql', { kind: 'table', owner: 'dbo', ownerViaSchema: true, created: '2025-03-03T14:02:00', altered: '2026-11-12T09:40:00' })
    expect(f[0]).toEqual({ label: 'Owner', value: 'dbo', note: 'through its schema' })
    expect(f[1]).toEqual({ label: 'Created', value: '3 Mar 2025, 14:02' })
    expect(f[2]).toEqual({ label: 'Last altered', value: '12 Nov 2026, 09:40' })
  })
  it('leaves out Last altered when it is the creation itself', () => {
    expect(objectFacts('mssql', { kind: 'view', owner: 'dbo', created: '2025-03-03T14:02:00', altered: '2025-03-03T14:02:00' })).toHaveLength(2)
  })
  it('says MySQL tables have no owner, and when a view has no date', () => {
    expect(objectFacts('mysql', { kind: 'view' })).toEqual([
      { label: 'Owner', value: 'MySQL tables have no owner', missing: true },
      { label: 'Created', value: 'not recorded by MySQL', missing: true },
    ])
  })
})

describe('ownerApart', () => {
  it('flags only an owner other than the schema’s', () => {
    expect(ownerApart({ kind: 'table', owner: 'postgres' }, 'orders_app')).toBe('postgres')
    expect(ownerApart({ kind: 'table', owner: 'orders_app' }, 'orders_app')).toBeUndefined()
    expect(ownerApart({ kind: 'table', owner: 'dbo', ownerViaSchema: true }, 'app')).toBeUndefined()
    expect(ownerApart({ kind: 'table' }, 'app')).toBeUndefined()
  })
})

describe('factsTitle', () => {
  it('joins the facts for the hover text', () => {
    expect(factsTitle('postgres', { kind: 'table', owner: 'a' })).toBe('owner a · created not recorded by Postgres')
  })
})
