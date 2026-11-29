import { describe, expect, it } from 'vitest'
import { planTruncate, readFacts, textArray, truncatePhrase, truncateSet, truncateSQL } from '~/lib/bulkTruncate'

/**
 * A script of plain TRUNCATEs becomes one set; anything else keeps running
 * statement by statement. The plan says what one TRUNCATE would empty, what
 * CASCADE reaches, and what is left out, and why.
 */

const table = (key: string, name: string | null, rows = 10, bytes = 8192, ext: string | null = null, may = true) =>
  ['table', key, name, String(rows), String(bytes), ext, String(may), null]
const named = (name: string, key = name.replace(/^public\./, '')) => ['name', key, name, null, null, null, null, null]
const edge = (child: string, parent: string) => ['edge', child, null, null, null, null, null, parent]

describe('truncateSet', () => {
  it('reads a script of TRUNCATE … CASCADE as one set', () => {
    const s = truncateSet(['TRUNCATE public.roles CASCADE;', 'truncate table public.role_permissions cascade', 'TRUNCATE "Odd"."T 1" CASCADE', 'TRUNCATE public.roles CASCADE'])
    expect(s).toEqual({ names: ['public.roles', 'public.role_permissions', '"Odd"."T 1"'], cascade: true, statements: 4 })
  })
  it('leaves anything else to run one by one', () => {
    expect(truncateSet(['TRUNCATE a CASCADE'])).toBeNull()
    expect(truncateSet(['TRUNCATE a CASCADE', 'TRUNCATE b'])).toBeNull()
    expect(truncateSet(['TRUNCATE a', 'TRUNCATE b RESTART IDENTITY'])).toBeNull()
    expect(truncateSet(['TRUNCATE ONLY a', 'TRUNCATE b'])).toBeNull()
    expect(truncateSet(['TRUNCATE a', 'DELETE FROM b'])).toBeNull()
    expect(truncateSet(['-- empty\nTRUNCATE a', 'TRUNCATE b'])).toBeNull()
  })
  it('builds the statement, its phrase, and the array parameter', () => {
    expect(truncateSQL(['a', 'b'], true)).toBe('TRUNCATE a, b CASCADE')
    expect(truncatePhrase('crm', ['a', 'b', 'c'])).toBe('crm/a, b, c')
    expect(truncatePhrase('crm', ['a', 'b', 'c', 'd'])).toBe('crm/4 tables')
    expect(textArray(['public.a', '"Odd"."T 1"'])).toBe('{"public.a","\\"Odd\\".\\"T 1\\""}')
  })
})

describe('planTruncate', () => {
  const set = truncateSet(['TRUNCATE public.users CASCADE', 'TRUNCATE public.spatial_ref_sys CASCADE', 'TRUNCATE public.logs CASCADE', 'TRUNCATE public.gone CASCADE'])!
  const facts = readFacts([
    table('users', 'public.users', 100), table('spatial_ref_sys', 'public.spatial_ref_sys', 8500, 7e6, 'postgis'),
    table('logs', 'public.logs', 4e6, 3.4 * 1024 ** 3), table('audit_trails', null, 50),
    named('public.users'), named('public.spatial_ref_sys'), named('public.logs'),
    ['missing', null, 'public.gone', null, null, null, null, null],
    edge('audit_trails', 'users'),
  ])

  it('leaves an extension’s table out, names what CASCADE reaches, and waits on the rest', () => {
    const p = planTruncate(set, facts, false)
    expect(p.run).toEqual(['public.users'])
    expect(p.leftOut).toEqual([{ name: 'public.spatial_ref_sys', why: expect.stringMatching(/postgis extension/) }])
    expect(p.settle.map((s) => s.name)).toEqual(['public.logs', 'public.gone'])
    expect(p.reached.map((r) => [r.table.name, r.via])).toEqual([['audit_trails', 'public.users']])
    expect(p.rows).toBe(150)
    expect(p.blocked).toEqual([])
  })
  it('leaves the rest out once the person agrees', () => {
    const p = planTruncate(set, facts, true)
    expect(p.settle).toEqual([])
    expect(p.leftOut.map((o) => o.name)).toEqual(['public.spatial_ref_sys', 'public.logs', 'public.gone'])
  })
  it('stops when CASCADE reaches a table Argus will not empty', () => {
    const f = readFacts([table('users', 'public.users'), table('geo', null, 1, 1, 'postgis'), named('public.users'), edge('geo', 'users')])
    const p = planTruncate(truncateSet(['TRUNCATE public.users CASCADE', 'TRUNCATE public.users CASCADE'])!, f, true)
    expect(p.blocked[0]).toMatch(/CASCADE reaches geo/)
  })
  it('stops without CASCADE when a table outside points in', () => {
    const f = readFacts([table('a', 'a'), table('b', 'b'), table('c', null), named('a', 'a'), named('b', 'b'), edge('c', 'a')])
    const p = planTruncate(truncateSet(['TRUNCATE a', 'TRUNCATE b'])!, f, true)
    expect(p.blocked[0]).toMatch(/c points at a/)
  })
})
