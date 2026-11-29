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
    expect(p.run).toEqual(['public.users', 'public.logs'])
    expect(p.leftOut).toEqual([{ name: 'public.spatial_ref_sys', why: expect.stringMatching(/postgis extension/) }])
    expect(p.settle.map((s) => s.name)).toEqual(['public.gone'])
    expect(p.reached.map((r) => [r.table.name, r.via])).toEqual([['audit_trails', 'public.users']])
    expect(p.rows).toBe(4e6 + 150)
    expect(p.blocked).toEqual([])
  })
  it('says when Trash cannot keep a copy, without blocking', () => {
    const p = planTruncate(set, facts, true)
    expect(p.noRoom).toEqual(['public.logs is over 1 GB, too big for Trash to keep a copy of.'])
    expect(p.blocked).toEqual([])
    const f = readFacts([table('a', 'a', 1, 2.5 * 1024 ** 3), table('b', 'b', 1, 2.5 * 1024 ** 3), named('a', 'a'), named('b', 'b')])
    expect(planTruncate(truncateSet(['TRUNCATE a', 'TRUNCATE b'])!, f, false).noRoom).toEqual([
      '2 tables are over 1 GB, too big for Trash to keep a copy of: a, b.',
      'Together they are more than 4 GB, more than Trash keeps from one statement.',
    ])
  })
  it('leaves the rest out once the person agrees', () => {
    const p = planTruncate(set, facts, true)
    expect(p.settle).toEqual([])
    expect(p.leftOut.map((o) => o.name)).toEqual(['public.spatial_ref_sys', 'public.gone'])
  })
  it('never calls a table left out that CASCADE empties anyway', () => {
    // The script names locked, which this level may not empty, and users,
    // which locked points at: CASCADE would reach it whatever is left out.
    const f = readFacts([table('users', 'public.users'), table('locked', 'public.locked', 5, 8192, null, false),
      named('public.users'), named('public.locked'), edge('locked', 'users')])
    const p = planTruncate(truncateSet(['TRUNCATE public.users CASCADE', 'TRUNCATE public.locked CASCADE'])!, f, true)
    expect(p.leftOut).toEqual([])
    expect(p.settle).toEqual([])
    expect(p.blocked).toEqual([expect.stringMatching(/CASCADE reaches public\.locked, so it cannot be left out, and Argus will not empty it: your level may not empty it\. Leave out public\.users/)])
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
