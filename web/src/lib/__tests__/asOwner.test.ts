import { describe, expect, it } from 'vitest'
import { changesOwner, makesTable, mayRunAsOwner } from '~/lib/asOwner'

describe('mayRunAsOwner', () => {
  it('offers what only an owner may run', () => {
    for (const sql of [
      'ALTER TABLE orders ADD COLUMN note text',
      '-- why\nalter view v rename to w',
      '/* c */ COMMENT ON TABLE orders IS $$x$$',
      'GRANT SELECT ON orders TO reporting',
      'revoke select on orders from reporting',
      'CREATE INDEX ON orders (lower(email)) WHERE deleted_at IS NULL',
      'create unique index concurrently i on t (a)',
      'CREATE OR REPLACE TRIGGER t BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION f()',
      'DROP POLICY p ON orders',
      'REFRESH MATERIALIZED VIEW totals',
      'ALTER ROLE app SET work_mem = \'64MB\'',
      'CREATE TABLE app.t (a int)',
      'create unlogged table app.t (a int)',
    ]) expect(mayRunAsOwner(sql), sql).toBe(true)
  })
  it('leaves the rest to the person', () => {
    for (const sql of [
      undefined, '', 'SELECT 1', 'UPDATE orders SET x = 1', 'ALTER SYSTEM SET work_mem = \'1GB\'',
      'CREATE VIEW v AS SELECT 1', 'DROP TABLE orders', 'TRUNCATE orders', 'refresh something',
    ]) expect(mayRunAsOwner(sql), String(sql)).toBe(false)
  })
})

describe('changesOwner', () => {
  it('reads ALTER … OWNER TO, and nothing else, as a change of owner', () => {
    expect(changesOwner('ALTER TABLE orders OWNER TO app')).toBe(true)
    expect(changesOwner('alter schema shop owner to "Shop Owner";')).toBe(true)
    expect(changesOwner('ALTER TABLE orders RENAME owner TO owner_id')).toBe(false)
    expect(changesOwner('ALTER TABLE orders ADD COLUMN note text')).toBe(false)
    expect(changesOwner('GRANT SELECT ON orders TO app')).toBe(false)
    expect(changesOwner(undefined)).toBe(false)
  })
})

describe('makesTable', () => {
  it('reads CREATE TABLE, which Argus makes as the schema’s owner', () => {
    expect(makesTable('CREATE TABLE app.orders (id int)')).toBe(true)
    expect(makesTable('-- new\ncreate unlogged table app.t (a int)')).toBe(true)
    expect(makesTable('CREATE INDEX ON app.orders (id)')).toBe(false)
    expect(makesTable('ALTER TABLE app.orders OWNER TO app')).toBe(false)
    expect(makesTable(undefined)).toBe(false)
  })
})
