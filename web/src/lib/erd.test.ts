import { describe, expect, it } from 'vitest'
import { buildErd, erdIndexesSQL, erdLinksSQL, erdTablesSQL, layout, neighbours, shownTables } from './erd'

const tables = [['1', 'customers', 'r', '84000', '1'], ['2', 'orders', 'r', '1200000', '2'], ['3', 'shipments', 'r', '9', '3']]
const columns = [
  ['1', 'id', 'bigint', 't', 't'], ['1', 'email', 'text', 'f', 'f'],
  ['2', 'id', 'bigint', 't', 't'], ['2', 'customer_id', 'bigint', 'f', 'f'],
  ['3', 'id', 'bigint', 't', 't'], ['3', 'order_id', 'bigint', 'f', 'f'],
]
const links = [
  ['2', '1', 'public', 'customers', 'orders_customer_id_fkey', 'customer_id', 'id'],
  ['3', '2', 'public', 'orders', 'shipments_order_id_fkey', 'order_id', 'id'],
  ['2', '99', 'billing', 'accounts', 'orders_account_fkey', 'account_id', 'id'],
]

describe('erd', () => {
  const erd = buildErd('public', tables, columns, links)

  it('marks keys and keeps links to other schemas apart', () => {
    expect(erd.byId.get('2')!.columns.find((c) => c.name === 'customer_id')!.fk).toBe(true)
    expect(erd.byId.get('1')!.columns[0]!.pk).toBe(true)
    expect(erd.links[2]!.external).toBe('billing.accounts')
  })

  it('knows a table’s neighbours', () => {
    expect(neighbours(erd, '2')).toEqual({ parents: ['1'], children: ['3'] })
    expect(shownTables(erd, '1').sort()).toEqual(['1', '2'])
    expect(shownTables(erd, null)).toHaveLength(3)
  })

  it('puts parents left and children right of the focus', () => {
    const p = layout(erd, shownTables(erd, '2'), '2')
    expect(p['1']!.x).toBeLessThan(p['2']!.x)
    expect(p['3']!.x).toBeGreaterThan(p['2']!.x)
  })

  it('lays the whole schema out without overlaps', () => {
    const p = layout(erd, shownTables(erd, null), null)
    const spots = Object.values(p).map((v) => `${v.x},${v.y}`)
    expect(new Set(spots).size).toBe(3)
  })

  it('quotes the schema name as a literal', () => {
    expect(erdTablesSQL("it's")).toContain("n.nspname = 'it''s'")
  })
})

/*
MySQL, MariaDB and SQL Server read their own catalogues into the same rows.
The rows below are what MariaDB 10.11, MySQL 8.0.46 and SQL Server 2022
answered for a customers/orders schema with a two-column primary key, a
foreign key and a view, so a change to the statements that changes their
shape fails here.
*/
describe('erd on MySQL and SQL Server', () => {
  it('reads MySQL’s answer, whose ids are table names', () => {
    const erd = buildErd('erdt',
      [['customers', 'customers', 'r', '0', '16384'], ['orders', 'orders', 'r', '0', '32768'], ['v', 'v', 'v', '0', '0']],
      [['customers', 'id', 'int', 't', 't'], ['orders', 'id', 'int', 't', 't'], ['orders', 'line', 'int', 't', 't'], ['orders', 'cust', 'int', 't', 'f']],
      [['orders', 'customers', 'erdt', 'customers', 'fk_c', 'cust', 'id']])
    expect(erd.links[0]).toMatchObject({ from: 'orders', to: 'customers', fromCols: ['cust'], toCols: ['id'] })
    expect(erd.links[0]!.external).toBeUndefined()
    expect(erd.byId.get('orders')!.columns.filter((c) => c.pk).map((c) => c.name)).toEqual(['id', 'line'])
    expect(erd.byId.get('v')!.kind).toBe('v')
  })

  it('reads SQL Server’s answer, whose ids are object ids', () => {
    const erd = buildErd('dbo',
      [['901578250', 'customers', 'r', '1', '73728'], ['933578364', 'orders', 'r', '0', '0']],
      [['901578250', 'id', 'int', 't', 't'], ['933578364', 'cust', 'int', 't', 'f']],
      [['933578364', '901578250', 'dbo', 'customers', 'fk_c', 'cust', 'id']])
    expect(neighbours(erd, '933578364')).toEqual({ parents: ['901578250'], children: [] })
    expect(erd.byId.get('933578364')!.columns[0]!.fk).toBe(true)
  })

  it('quotes the schema as each engine reads a literal', () => {
    expect(erdTablesSQL("o'brien", 'mysql')).toContain("TABLE_SCHEMA = 'o''brien'")
    expect(erdTablesSQL('a\\b', 'mysql')).toContain("TABLE_SCHEMA = 'a\\\\b'")
    expect(erdTablesSQL('sales', 'mssql')).toContain("SCHEMA_ID(N'sales')")
    expect(erdIndexesSQL('dbo', "it's", 'mssql')).toContain("QUOTENAME(N'it''s')")
    expect(erdLinksSQL('erdt', 'mysql')).toContain('information_schema.KEY_COLUMN_USAGE')
    expect(erdTablesSQL('public')).toContain('pg_class')
  })
})
