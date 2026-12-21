import { describe, expect, it } from 'vitest'
import type { IxTable } from '~/lib/indexes/model'
import type { IxSpec } from '~/lib/indexes/statements'
import { notOwner, ownerCreate, ownerCreateSQL, ownerDrop } from '~/lib/indexes/owner'

/*
The preview of what Argus runs as the owner. These texts are the same as
TestMaintIndexText's in internal/tunnel/maint_index_test.go: what a DBA
reads before asking is what the approver sees and the agent runs.
*/

const t = (schema: string, name: string): IxTable => ({ key: `${schema}.${name}`, schema, name, indexes: [] })
const spec = (p: Partial<IxSpec> = {}): IxSpec => ({ name: 'orders_customer_id_idx', columns: [{ name: 'customer_id' }], include: [], unique: false, where: '', kind: 'btree', online: true, ...p })

describe('indexes as the owner', () => {
  it('writes the statement the control plane builds', () => {
    expect(ownerCreateSQL(t('public', 'orders'), spec())).toBe('CREATE INDEX CONCURRENTLY orders_customer_id_idx ON public.orders USING btree (customer_id)')
    expect(ownerCreateSQL(t('App', 'order'), spec({ name: 'by_when', columns: [{ name: 'tenant' }, { name: 'createdAt', desc: true }], include: ['desc'], unique: true })))
      .toBe('CREATE UNIQUE INDEX CONCURRENTLY by_when ON "App"."order" USING btree (tenant, "createdAt" DESC) INCLUDE ("desc")')
    expect(ownerCreateSQL(t('public', 'docs'), spec({ name: 'docs_body_idx', columns: [{ name: 'body' }], kind: 'gin' })))
      .toBe('CREATE INDEX CONCURRENTLY docs_body_idx ON public.docs USING gin (body)')
    expect(ownerDrop(t('app', 'orders'), { name: 'Order Idx', columns: [] }).sql).toBe('DROP INDEX CONCURRENTLY app."Order Idx"')
  })

  it('sends structured options, never text', () => {
    const r = ownerCreate(t('public', 'orders'), spec({ columns: [{ name: 'a' }, { name: 'b', desc: true }], include: ['c'], unique: true }))
    expect(r.why).toBeUndefined()
    expect(r.target).toEqual({ schema: 'public', table: 'orders', index: 'orders_customer_id_idx' })
    expect(r.options).toEqual({ columns: '[{"name":"a"},{"name":"b","desc":true}]', include: '["c"]', unique: 'true' })
    expect(ownerCreate(t('public', 'd'), spec({ kind: 'gin' })).options).toEqual({ columns: '[{"name":"customer_id"}]', method: 'gin' })
  })

  it('refuses what would run code as the admin account, and what Postgres would refuse', () => {
    expect(ownerCreate(t('public', 'o'), spec({ where: "status <> 'done'" })).why).toMatch(/partial/)
    expect(ownerCreate(t('public', 'o'), spec({ columns: [{ name: 'lower(note)', expr: true }] })).why).toMatch(/expression/)
    expect(ownerCreate(t('public', 'o'), spec({ online: false })).why).toMatch(/CONCURRENTLY/)
    expect(ownerCreate(t('public', 'o'), spec({ kind: 'hash', unique: true })).why).toMatch(/B-tree/)
    expect(ownerCreate(t('public', 'o'), spec({ name: '' })).why).toMatch(/empty/)
  })

  it('knows Postgres saying the role is not the owner', () => {
    expect(notOwner('ERROR: must be owner of table orders (SQLSTATE 42501)')).toBe(true)
    expect(notOwner('duplicate key value')).toBe(false)
  })
})
