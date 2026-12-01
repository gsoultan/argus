import { describe, expect, it } from 'vitest'
import type { Ix, IxTable } from '~/lib/indexes/model'
import { dropRefusal, msDialect, mongoDialect, myDialect, overlaps, pgDialect, specOf, type IxSpec } from '~/lib/indexes/statements'
import { splitBracketed } from '~/lib/indexes/mssql'

/*
The Indexes page's forms only write statements; these pin what they write
on each engine. The Postgres ones were also run against PostgreSQL 16:
create, the three-step edit, a failed edit's cleanup, rename, reindex and
drop.
*/

const pgT: IxTable = { key: 'public.orders', schema: 'public', name: 'orders', indexes: [] }
const spec = (p: Partial<IxSpec> = {}): IxSpec => ({ name: 'orders_status_created_idx', columns: [{ name: 'status' }, { name: 'created_at', desc: true }], include: [], unique: false, where: '', kind: 'btree', online: true, ...p })

describe('index statements', () => {
  it('Postgres: creates without blocking writes, with INCLUDE and WHERE, and quotes what needs it', () => {
    expect(pgDialect.create(pgT, spec({ include: ['total'], where: "status <> 'done'" }))[0]!.sql).toBe(
      "CREATE INDEX CONCURRENTLY orders_status_created_idx\n  ON public.orders USING btree (status, created_at DESC) INCLUDE (total) WHERE status <> 'done';")
    expect(pgDialect.create(pgT, spec({ name: 'Mixed', columns: [{ name: 'Weird Col' }, { name: 'lower(note)', expr: true }], online: false, unique: true }))[0]!.sql)
      .toBe('CREATE UNIQUE INDEX "Mixed"\n  ON public.orders USING btree ("Weird Col", lower(note));')
    expect(pgDialect.defaultName(pgT, spec())).toBe('orders_status_created_at_idx')
  })

  it('Postgres: an edit builds beside, drops the old one and renames, and cleans up when the build fails', () => {
    const old: Ix = { name: 'orders_status_idx', kind: 'btree', where: "status <> 'done'::text", columns: [{ name: 'status' }] }
    const e = pgDialect.edit(pgT, old, { ...specOf(old, pgDialect.kinds), columns: [{ name: 'status' }, { name: 'created_at', desc: true }] })
    expect(e.steps.map((s) => s.sql)).toEqual([
      "CREATE INDEX CONCURRENTLY orders_status_idx_new\n  ON public.orders USING btree (status, created_at DESC) WHERE status <> 'done'::text;",
      'DROP INDEX CONCURRENTLY public.orders_status_idx;',
      'ALTER INDEX public.orders_status_idx_new RENAME TO orders_status_idx;',
    ])
    expect(e.cleanup).toEqual(['DROP INDEX CONCURRENTLY IF EXISTS public.orders_status_idx_new;'])
    // Changing only the name is just the rename.
    expect(pgDialect.edit(pgT, old, { ...specOf(old, pgDialect.kinds), name: 'orders_open_idx' }).steps.map((s) => s.sql))
      .toEqual(['ALTER INDEX public.orders_status_idx RENAME TO orders_open_idx;'])
  })

  it('MySQL: one ALTER TABLE for an edit, online where the kind allows it', () => {
    const t: IxTable = { key: 'orders', name: 'orders', indexes: [] }
    const old: Ix = { name: 'ix_status', kind: 'btree', columns: [{ name: 'status' }] }
    expect(myDialect.edit(t, old, spec({ name: 'ix_status' })).steps[0]!.sql)
      .toBe('ALTER TABLE `orders` DROP INDEX `ix_status`, ADD INDEX `ix_status` (`status`, `created_at` DESC), ALGORITHM=INPLACE, LOCK=NONE;')
    expect(myDialect.create(t, spec({ kind: 'fulltext', columns: [{ name: 'note' }], name: 'ft_note' }))[0]!.sql).toBe('ALTER TABLE `orders` ADD FULLTEXT INDEX `ft_note` (`note`);')
    expect(myDialect.create(t, spec({ columns: [{ name: 'note(20)' }], name: 'ix_note' }))[0]!.sql).toContain('(`note`(20))')
  })

  it('SQL Server: DROP_EXISTING for an edit, INCLUDE, and sp_rename', () => {
    const t: IxTable = { key: 'dbo.orders', schema: 'dbo', name: 'orders', indexes: [] }
    const old: Ix = { name: 'IX_orders_status', kind: 'nonclustered', columns: [{ name: 'status' }] }
    const e = msDialect.edit(t, old, { ...spec({ kind: 'nonclustered', online: false, include: ['total'] }), name: 'IX_orders_status_created' })
    expect(e.steps.map((s) => s.sql)).toEqual([
      'CREATE NONCLUSTERED INDEX [IX_orders_status]\n  ON [dbo].[orders] ([status], [created_at] DESC) INCLUDE ([total]) WITH (DROP_EXISTING = ON);',
      "EXEC sp_rename N'[dbo].[orders].[IX_orders_status]', N'IX_orders_status_created', N'INDEX';",
    ])
    expect(splitBracketed('[CustomerID], [Status]')).toEqual(['CustomerID', 'Status'])
  })

  it('MongoDB: names from the keys, rebuilds when only options change, and hides to test', () => {
    const t: IxTable = { key: 'orders', name: 'orders', indexes: [] }
    const s = spec({ name: '', columns: [{ name: 'customerId' }, { name: 'createdAt', desc: true }] })
    expect(mongoDialect.create(t, s)[0]!.sql).toBe('db.orders.createIndex({ "customerId": 1, "createdAt": -1 }, { name: "customerId_1_createdAt_-1" })')
    const old: Ix = { name: 'expiresAt_1', columns: [{ name: 'expiresAt' }], ttlS: 3600 }
    expect(mongoDialect.edit(t, old, { ...specOf(old, []), ttlS: 7200 }).steps.map((x) => x.sql)).toEqual([
      'db.orders.dropIndex("expiresAt_1")', 'db.orders.createIndex({ "expiresAt": 1 }, { name: "expiresAt_1", expireAfterSeconds: 7200 })'])
    expect(mongoDialect.indexActions(t, { name: 'a_1', columns: [{ name: 'a' }] })[0]!.steps[0]!.sql).toBe('db.orders.hideIndex("a_1")')
  })

  it('warns as the form is filled when an index already does the job, or this one would cover another', () => {
    const t: IxTable = { ...pgT, indexes: [{ name: 'orders_customer_idx', kind: 'btree', columns: [{ name: 'customer_id' }] }, { name: 'orders_cc_idx', kind: 'btree', columns: [{ name: 'customer_id' }, { name: 'created_at DESC' }] }] }
    expect(overlaps(t, spec({ columns: [{ name: 'customer_id' }, { name: 'created_at', desc: true }] })).map((o) => `${o.kind} ${o.other.name}`))
      .toEqual(['covers orders_customer_idx', 'same orders_cc_idx'])
  })

  it('never drops a key or a constraint from here, and says what to do instead', () => {
    expect(dropRefusal({ name: 'orders_pkey', primary: true, columns: [] }, 'postgres')).toMatch(/primary key/)
    expect(dropRefusal({ name: 'orders_ref_key', constraint: true, unique: true, columns: [] }, 'postgres')).toMatch(/constraint/)
    expect(dropRefusal({ name: 'ix', columns: [] }, 'mysql')).toBe('')
  })
})
