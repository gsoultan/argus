import { describe, expect, it } from 'vitest'
import { commonNotes, leads, redundant, sameKey, tableLine, type Ix, type IxTable } from '~/lib/indexes/model'
import { analyzePgIndexes, pgColumn, pgDrop } from '~/lib/indexes/postgres'
import { analyzeMyIndexes, myTables } from '~/lib/indexes/mysql'
import { analyzeMsIndexes, indexAdvice, msTables } from '~/lib/indexes/mssql'
import { analyzeMongoIndexes, mongoColumns, mongoSpec } from '~/lib/indexes/mongo'
import { firstTable } from '~/components/indexes/IndexesPage'
import type { MySQLPerf } from '~/lib/mysqlPerformance'
import type { MongoPerf } from '~/lib/mongoPerformance'

/*
The Indexes page reads every engine into one shape, table by table, and
words what wants a look the same way on each. Indexes were only a flat
SQL Server list, a Postgres diagram side panel and findings elsewhere,
which is what this replaces.
*/

const ix = (name: string, cols: string[], extra: Partial<Ix> = {}): Ix => ({ name, columns: cols.map((c) => ({ name: c })), ...extra })
const table = (indexes: Ix[]): IxTable => ({ key: 'public.orders', schema: 'public', name: 'orders', indexes })
const WEEK = 7 * 86400

describe('the shared rules', () => {
  it('finds an index whose key leads a longer one, and one with the same key', () => {
    const short = ix('by_customer', ['customer_id'], { reads: 5 })
    const long = ix('by_customer_date', ['customer_id', 'created_at'], { reads: 9 })
    const twin = ix('by_customer_2', ['customer_id', 'created_at'], { reads: 1 })
    expect(leads(short, long)).toBe(true)
    expect(leads(long, short)).toBe(false)
    expect(sameKey(long, twin)).toBe(true)
    const r = redundant(table([short, long, twin]))
    expect(r.get(short)).toEqual({ by: long, same: false })
    // The one read less is the one to drop, never both.
    expect(r.get(twin)).toEqual({ by: long, same: true })
    expect(r.has(long)).toBe(false)
  })

  it('never calls a key, a unique index or a partial one redundant, and a descending key differs', () => {
    const pk = ix('orders_pkey', ['id'], { primary: true })
    const uq = ix('orders_id_key', ['id'], { unique: true })
    const longer = ix('by_id_date', ['id', 'created_at'])
    const partial = ix('open_by_customer', ['customer_id', 'status'], { where: "status <> 'done'" })
    const short = ix('by_customer', ['customer_id'])
    const desc = { ...ix('by_id_desc', ['id']), columns: [{ name: 'id', desc: true }] }
    const r = redundant(table([pk, uq, longer, partial, short, desc]))
    expect(r.has(pk)).toBe(false)
    expect(r.has(uq)).toBe(false)
    // A longer index with a WHERE does not cover every row the short one does.
    expect(r.has(short)).toBe(false)
    expect(r.has(desc)).toBe(false)
  })

  it('says an index was never read only after a week of counting, and never of a key', () => {
    const t = table([ix('idle', ['note'], { reads: 0, bytes: 2048 }), ix('orders_pkey', ['id'], { primary: true, reads: 0 })])
    const drop = { drop: () => 'DROP' }
    expect(commonNotes([t], drop, 3 * 86400)).toEqual([])
    const n = commonNotes([t], drop, WEEK)
    expect(n.map((x) => x.id)).toEqual(['unused:public.orders:idle'])
    expect(n[0]!.why).toMatch(/in 7 days/)
  })

  it('sums a table in one line', () => {
    expect(tableLine({ ...table([ix('a', ['x'], { bytes: 1024 }), ix('b', ['y'], { bytes: 1024 })]), rows: 1200 })).toBe('2 indexes · 2.0 KB · 1200 rows')
    expect(tableLine(table([ix('a', ['x'])]), 'documents')).toBe('1 index')
  })
})

describe('Postgres', () => {
  it('reads the key in order, DESC and INCLUDE marked', () => {
    expect(pgColumn('created_at DESC')).toEqual({ name: 'created_at', desc: true })
    expect(pgColumn('total INCLUDE')).toEqual({ name: 'total', include: true })
    expect(pgColumn('lower(email)')).toEqual({ name: 'lower(email)' })
  })

  it('groups indexes by table, keeps tables with none, and notes a foreign key without an index', () => {
    const tables = [['public', 'orders', '1200', '8192'], ['public', 'notes', '10', '8192']]
    const indexes = [
      ['public', 'orders', 'orders_pkey', 'btree', 'true', 'true', 'true', '', '16384', '900', 'id', 'true', 'CREATE UNIQUE INDEX orders_pkey ON public.orders USING btree (id)'],
      ['public', 'orders', 'orders_customer_idx', 'btree', 'false', 'false', 'true', '', '8192', '4', 'customer_id', 'false', 'CREATE INDEX …'],
      ['public', 'orders', 'orders_customer_date_idx', 'btree', 'false', 'false', 'true', '', '8192', '40', 'customer_id\u001fcreated_at DESC', 'false', 'CREATE INDEX …'],
      ['public', 'orders', 'orders_broken_idx', 'btree', 'false', 'false', 'false', "status <> 'done'", '8192', '0', 'status', 'false', 'CREATE INDEX …'],
    ]
    const fks = [['public', 'orders', 'orders_shipment_fk', 'shipment_id', 'shipments']]
    const r = analyzePgIndexes(tables, indexes, fks, WEEK * 2)
    expect(r.tables.map((t) => t.key)).toEqual(['public.orders', 'public.notes'])
    const orders = r.tables[0]!
    expect(orders.indexes[2]!.columns).toEqual([{ name: 'customer_id' }, { name: 'created_at', desc: true }])
    expect(orders.indexes[3]!).toMatchObject({ invalid: true, where: "status <> 'done'" })
    expect(r.notes.map((n) => n.id)).toEqual([
      'invalid:public.orders:orders_broken_idx',
      'covered:public.orders:orders_customer_idx',
      'fk:public.orders:orders_shipment_fk',
    ])
    expect(r.notes.find((n) => n.id.startsWith('fk'))!.sql).toBe('CREATE INDEX CONCURRENTLY ON public.orders (shipment_id);')
  })

  it('drops without blocking writes, and quotes what needs it', () => {
    expect(pgDrop({ key: 'Sales.Orders', schema: 'Sales', name: 'Orders', indexes: [] }, ix('By Day', ['d'], { def: 'CREATE INDEX "By Day" …' })))
      .toBe('-- CREATE INDEX "By Day" …\nDROP INDEX CONCURRENTLY "Sales"."By Day";')
  })
})

describe('MySQL', () => {
  const tables = [['orders', '5000', '1048576']]
  const stats = [
    ['orders', 'PRIMARY', '0', '1', 'id', 'A', '', 'BTREE'],
    ['orders', 'by_customer', '1', '1', 'customer_id', 'A', '', 'BTREE'],
    ['orders', 'by_customer', '1', '2', 'created_at', 'D', '', 'BTREE'],
    ['orders', 'by_note', '1', '1', 'note', 'A', '10', 'BTREE'],
  ]

  it('puts each index’s columns in key order, with prefix lengths and directions', () => {
    const [t] = myTables(tables, stats)
    expect(t!.indexes.map((i) => [i.name, i.columns])).toEqual([
      ['PRIMARY', [{ name: 'id' }]],
      ['by_customer', [{ name: 'customer_id' }, { name: 'created_at', desc: true }]],
      ['by_note', [{ name: 'note(10)' }]],
    ])
    expect(t!.indexes[0]).toMatchObject({ primary: true, unique: true })
    // Not read, so not shown as zero.
    expect(t!.indexes[1]!.bytes).toBeUndefined()
    expect(t!.indexes[1]!.reads).toBeUndefined()
  })

  it('takes sizes when the user may read them, and reads at DBA, and says what is missing otherwise', () => {
    const perf = { version: '8.0', status: { Uptime: String(WEEK * 2) }, variables: {},
      indexUsage: { columns: [], rows: [['orders', 'by_note', '50', '0', '50'], ['orders', 'by_customer', '90', '80', '10']] } } as unknown as MySQLPerf
    const r = analyzeMyIndexes(tables, stats, [['orders', 'by_note', '16384']], perf)
    const t = r.tables[0]!
    expect(t.indexes.find((i) => i.name === 'by_note')).toMatchObject({ bytes: 16384, reads: 0, writes: 50 })
    expect(r.notes.map((n) => n.id)).toEqual(['unused:orders:by_note'])
    expect(r.readsNote).toBeUndefined()
    expect(analyzeMyIndexes(tables, stats, undefined, null).readsNote).toBe('Not shown: sizes (the user may not read mysql.innodb_index_stats) and reads (at DBA only).')
  })
})

describe('SQL Server', () => {
  const data = {
    indexes: [
      { schema: 'dbo', table: 'orders', name: 'PK_orders', type: 'clustered', primary: true, unique: true, pages: 5000, fragmentation: 2, seeks: 90, scans: 0, lookups: 0, updates: 5, keys: ['id'] },
      { schema: 'dbo', table: 'orders', name: 'IX_customer', type: 'nonclustered', pages: 3000, fragmentation: 41, seeks: 10, scans: 0, lookups: 0, updates: 99, keys: ['customer_id'] },
      { schema: 'dbo', table: 'orders', name: 'IX_old', type: 'nonclustered', pages: 200, fragmentation: 0, seeks: 0, scans: 0, lookups: 0, updates: 40, keys: ['region'] },
      { schema: 'dbo', table: 'log', type: 'heap', pages: 80, fragmentation: 0, seeks: 0, scans: 3, lookups: 0, updates: 0 },
    ],
    statistics: [{ schema: 'dbo', table: 'orders', name: 'PK_orders', rows: 1000, sampled: 1000, modified: 10 }],
    missing: [{ schema: 'dbo', table: 'orders', equality: '[status]', seeks: 4000, impact: 80, create: 'CREATE INDEX [IX_orders_status] ON [dbo].[orders] ([status])' }],
  }

  it('keeps a heap as a table with no indexes, and the clustered index as its data', () => {
    const ts = msTables(data)
    expect(ts.map((t) => [t.key, t.heap ?? false, t.indexes.length])).toEqual([['dbo.log', true, 0], ['dbo.orders', false, 3]])
    expect(ts[1]!.dataBytes).toBe(5000 * 8192)
    expect(ts[1]!.rows).toBe(1000)
  })

  it('notes fragmentation by the usual rule, the indexes it asked for, and one written but never read', () => {
    const r = analyzeMsIndexes(data)
    expect(r.notes.map((n) => n.id)).toEqual([
      'frag:dbo.orders:IX_customer',
      'missing:dbo.orders:[status]',
      'unused:dbo.orders:IX_old',
    ])
    expect(r.notes[1]!.sql).toBe(data.missing[0]!.create)
    expect(indexAdvice({ name: 'x', pages: 5000, fragmentation: 12 })).toBe('reorganize')
  })
})

describe('MongoDB', () => {
  it('reads a key document in order, with direction and kind', () => {
    expect(mongoColumns({ customerId: 1, createdAt: { $numberInt: '-1' }, body: 'text' }))
      .toEqual([{ name: 'customerId' }, { name: 'createdAt', desc: true }, { name: 'body', special: 'text' }])
    expect(mongoSpec({ name: 'expiresAt_1', key: { expiresAt: 1 }, expireAfterSeconds: 3600, hidden: true }))
      .toMatchObject({ name: 'expiresAt_1', ttlS: 3600, hidden: true })
  })

  it('does not call an index made yesterday unused, whatever the server’s uptime', () => {
    const now = Date.parse('2026-12-01T00:00:00Z')
    const old = '2026-11-01T00:00:00Z'
    const perf = {
      version: '7.0', slow: [], running: [],
      collections: [{
        name: 'orders', count: 10, size: 100, storage: 100, free: 0,
        indexes: [
          { name: '_id_', key: { _id: 1 }, accesses: { ops: 9, since: old } },
          { name: 'legacy_1', key: { legacy: 1 }, accesses: { ops: 0, since: old } },
          { name: 'fresh_1', key: { fresh: 1 }, accesses: { ops: 0, since: '2026-11-30T00:00:00Z' } },
        ],
        indexSize: { _id_: 4096, legacy_1: 8192, fresh_1: 4096 },
      }],
    } as unknown as MongoPerf
    const r = analyzeMongoIndexes(perf, now)
    expect(r.notes.map((n) => n.id)).toEqual(['unused:orders:legacy_1'])
    expect(r.notes[0]!.sql).toBe('db.orders.dropIndex("legacy_1")')
    expect(r.tables[0]!.indexes[1]).toMatchObject({ bytes: 8192, reads: 0 })
  })
})

describe('where the page opens', () => {
  const r = analyzePgIndexes([['public', 'a', '1', '1'], ['public', 'b', '1', '1']], [], [['public', 'b', 'fk', 'x', 'y']])
  it('opens the table it was sent to, by its full or bare name, else the first one with a note', () => {
    expect(firstTable(r, { table: 'public.a' })).toBe('public.a')
    expect(firstTable(r, { table: 'a' })).toBe('public.a')
    expect(firstTable(r, null)).toBe('public.b')
  })
})
