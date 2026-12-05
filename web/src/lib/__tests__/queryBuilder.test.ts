import { describe, expect, it } from 'vitest'
import { addedKeys, buildSQL, catalogue, isJSON, jsonKeySources, paramFor, parseFks, quoteName, refSQL, type BQuery, type ForeignKeyRef } from '~/lib/queryBuilder'

const orders = { schema: 'public', name: 'orders' }
const customers = { schema: 'public', name: 'customers' }
const fk: ForeignKeyRef = { name: 'orders_customer_fk', from: orders, fromCols: ['customer_id'], to: customers, toCols: ['id'] }
const base = (over: Partial<BQuery> = {}): BQuery => ({ base: orders, joins: [], columns: [], measures: [], filters: [], sort: [], limit: 100, ...over })

describe('Keep rows editable', () => {
  const join = { on: 't0', fk, forward: true, kind: 'inner' as const, alias: 't1' }
  const pks = { 'public.orders': ['id'], 'public.customers': ['id'] }

  it("adds each shown table's key and says where a JSON key came from", () => {
    const q = base({ editable: true, joins: [join], columns: [{ alias: 't0', column: 'meta', key: 'tier' }, { alias: 't1', column: 'name' }], limit: 0 })
    expect(addedKeys(q, pks)).toEqual([{ alias: 't0', column: 'id' }, { alias: 't1', column: 'id' }])
    expect(buildSQL(q, pks)).toBe([
      'SELECT /* argus:json {"meta_tier":["public.orders","meta",["tier"]]} */',
      `       t0.meta->>'tier' AS meta_tier,`,
      '       t1.name AS name,',
      '       t0.id AS id,',
      '       t1.id AS id',
      'FROM public.orders t0',
      'JOIN public.customers t1 ON t1.id = t0.customer_id;',
    ].join('\n'))
  })

  it('adds nothing to a summary, when off, or when the key is picked', () => {
    const cols = [{ alias: 't0', column: 'id' }, { alias: 't0', column: 'meta', key: 'tier' }]
    expect(addedKeys(base({ editable: true, columns: cols }), pks)).toEqual([])
    expect(addedKeys(base({ editable: false, columns: [{ alias: 't0', column: 'status' }] }), pks)).toEqual([])
    const summary = base({ editable: true, columns: cols.slice(1), measures: [{ fn: 'count' }] })
    expect(addedKeys(summary, pks)).toEqual([])
    expect(jsonKeySources(summary)).toEqual({})
    // A table only joined through, with nothing of it shown, is not edited.
    expect(addedKeys(base({ editable: true, joins: [join], columns: [{ alias: 't0', column: 'status' }] }), pks)).toEqual([{ alias: 't0', column: 'id' }])
  })
})

describe('query builder SQL', () => {
  it('reads every column with nothing picked', () => {
    expect(buildSQL(base())).toBe('SELECT t0.*\nFROM public.orders t0\nLIMIT 100;')
  })

  it('walks down to a JSON key', () => {
    expect(refSQL({ alias: 't0', column: 'meta', key: 'address.city' })).toBe(`t0.meta->'address'->>'city'`)
    expect(buildSQL(base({ columns: [{ alias: 't0', column: 'id' }, { alias: 't0', column: 'meta', key: 'tier' }], limit: 0 })))
      .toBe(`SELECT t0.id,\n       t0.meta->>'tier' AS meta_tier\nFROM public.orders t0;`)
  })

  it('joins along a foreign key, filters by parameters, groups and sorts', () => {
    const sql = buildSQL(base({
      joins: [{ on: 't0', fk, forward: true, kind: 'inner', alias: 't1' }],
      columns: [{ alias: 't1', column: 'name' }],
      measures: [{ fn: 'count' }, { fn: 'sum', ref: { alias: 't0', column: 'meta', key: 'total' } }],
      filters: [{ ref: { alias: 't0', column: 'status' }, op: '=', param: 'status' }, { ref: { alias: 't1', column: 'name' }, op: 'contains', param: 'name' }],
      sort: [{ by: 1, desc: true }],
      limit: 10,
    }))
    expect(sql).toBe([
      'SELECT t1.name AS name,',
      '       count(*) AS count,',
      `       sum((t0.meta->>'total')::numeric) AS sum_meta_total`,
      'FROM public.orders t0',
      'JOIN public.customers t1 ON t1.id = t0.customer_id',
      'WHERE t0.status = :status',
      `  AND t1.name::text ILIKE '%' || :name || '%'`,
      'GROUP BY 1',
      'ORDER BY 2 DESC',
      'LIMIT 10;',
    ].join('\n'))
  })

  it('follows a key back to the rows that point here', () => {
    const sql = buildSQL({ ...base({ base: customers }), joins: [{ on: 't0', fk, forward: false, kind: 'left', alias: 't1' }] })
    expect(sql).toContain('LEFT JOIN public.orders t1 ON t1.customer_id = t0.id')
  })

  it('quotes identifiers that need it', () => {
    expect(buildSQL(base({ base: { schema: 'Sales', name: 'order lines' }, columns: [{ alias: 't0', column: 'Qty' }] })))
      .toContain('SELECT t0."Qty"\nFROM "Sales"."order lines" t0')
  })

  it('names each filter parameter once', () => {
    const q = base({ filters: [{ ref: { alias: 't0', column: 'status' }, op: '=', param: 'status' }] })
    expect(paramFor(q, { alias: 't0', column: 'status' })).toBe('status_2')
    expect(paramFor(q, { alias: 't0', column: 'meta', key: 'a.b' })).toBe('meta_a_b')
  })

  it('reads foreign keys from the catalogue rows', () => {
    expect(parseFks([['k', 'public', 'orders', '["a","b"]', 'public', 'c', '["x","y"]']])[0])
      .toEqual({ name: 'k', from: orders, fromCols: ['a', 'b'], to: { schema: 'public', name: 'c' }, toCols: ['x', 'y'] })
  })
})

/*
MySQL, MariaDB and SQL Server. The statements below were run on MariaDB
10.11, MySQL 8.0.46 and SQL Server 2022 against an orders table with a
two-column key, a foreign key to customers and a JSON column, and the
catalogue rows in the component test are what they answered.
*/
describe('query builder SQL on MySQL and SQL Server', () => {
  const my = { schema: 'shop', name: 'orders' }
  const myCustomers = { schema: 'shop', name: 'customers' }
  const myFk: ForeignKeyRef = { name: 'fk_c', from: my, fromCols: ['cust'], to: myCustomers, toCols: ['id'] }
  const summary = (dialect: 'mysql' | 'mssql'): BQuery => ({
    dialect, base: my, joins: [{ on: 't0', fk: myFk, forward: true, kind: 'left', alias: 't1' }],
    columns: [{ alias: 't1', column: 'name' }],
    measures: [{ fn: 'count' }, { fn: 'sum', ref: { alias: 't0', column: 'meta', key: 'total' } }],
    filters: [{ ref: { alias: 't1', column: 'name' }, op: 'contains', param: 'name' }, { ref: { alias: 't0', column: 'meta', key: 'a.b' }, op: 'is null', param: 'x' }],
    sort: [{ by: 1, desc: true }], limit: 10, editable: true,
  })

  it('writes MySQL: backticks, JSON_EXTRACT, CONCAT for a match, LIMIT', () => {
    expect(buildSQL(summary('mysql'), { 'shop.orders': ['id'] })).toBe([
      'SELECT t1.`name` AS `name`,',
      '       count(*) AS `count`,',
      `       sum(JSON_UNQUOTE(JSON_EXTRACT(t0.\`meta\`, '$."total"'))) AS \`sum_meta_total\``,
      'FROM `shop`.`orders` t0',
      'LEFT JOIN `shop`.`customers` t1 ON t1.`id` = t0.`cust`',
      `WHERE CAST(t1.\`name\` AS CHAR) LIKE CONCAT('%', :name, '%')`,
      `  AND JSON_UNQUOTE(JSON_EXTRACT(t0.\`meta\`, '$."a"."b"')) IS NULL`,
      'GROUP BY 1',
      'ORDER BY 2 DESC',
      'LIMIT 10;',
    ].join('\n'))
  })

  it('writes SQL Server: brackets, JSON_VALUE, TOP, and groups by expression', () => {
    expect(buildSQL(summary('mssql'))).toBe([
      'SELECT TOP (10) t1.[name] AS [name],',
      '       count(*) AS [count],',
      `       sum(TRY_CAST(JSON_VALUE(t0.[meta], N'$."total"') AS decimal(38, 10))) AS [sum_meta_total]`,
      'FROM [shop].[orders] t0',
      'LEFT JOIN [shop].[customers] t1 ON t1.[id] = t0.[cust]',
      `WHERE CAST(t1.[name] AS nvarchar(max)) LIKE N'%' + :name + N'%'`,
      `  AND JSON_VALUE(t0.[meta], N'$."a"."b"') IS NULL`,
      'GROUP BY t1.[name]',
      'ORDER BY 2 DESC;',
    ].join('\n'))
  })

  it('keeps no rows editable: the grid writes back on Postgres only', () => {
    const q: BQuery = { ...summary('mysql'), measures: [], columns: [{ alias: 't0', column: 'meta', key: 'tier' }] }
    expect(addedKeys(q, { 'shop.orders': ['id'] })).toEqual([])
    expect(jsonKeySources(q)).toEqual({})
    expect(buildSQL(q)).not.toContain('argus:json')
  })

  it('quotes names and JSON keys so neither can end the quoting', () => {
    expect(quoteName('a`b', 'mysql')).toBe('`a``b`')
    expect(quoteName('a]b', 'mssql')).toBe('[a]]b]')
    expect(refSQL({ alias: 't0', column: 'm', key: `it's"\\` }, 'mysql')).toBe(`JSON_UNQUOTE(JSON_EXTRACT(t0.\`m\`, '$."it''s\\\\"\\\\\\\\"'))`)
    expect(refSQL({ alias: 't0', column: 'm', key: `it's` }, 'mssql')).toBe(`JSON_VALUE(t0.[m], N'$."it''s"')`)
  })

  it('reads the catalogue with the schema and table as parameters', () => {
    expect(catalogue('mysql').columns(my)).toMatchObject({ params: ['shop', 'orders'] })
    expect(catalogue('mysql').fks(my).sql).toContain('information_schema.KEY_COLUMN_USAGE')
    expect(catalogue('mssql').columns(my).sql).toContain('OBJECT_ID(QUOTENAME($1) + N\'.\' + QUOTENAME($2))')
    expect(catalogue().columns(orders)).toEqual({ sql: expect.stringContaining('$1::regclass'), params: ['public.orders'] })
    expect(catalogue('mysql').jsonKeys(my, 'meta').sql).toContain('JSON_TABLE(JSON_KEYS(s.j)')
  })

  it('offers JSON keys for json columns, and jsonb on Postgres only', () => {
    expect(isJSON('jsonb')).toBe(true)
    expect(isJSON('json', 'mysql')).toBe(true)
    expect(isJSON('jsonb', 'mysql')).toBe(false)
    expect(isJSON('longtext', 'mysql')).toBe(false)
  })
})
