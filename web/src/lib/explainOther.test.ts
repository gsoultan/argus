import { describe, expect, it } from 'vitest'
import { explainDialect, explainModes, explainRun, parseExplain, parseMySQLJSON, parseMySQLTree } from '~/lib/explainOther'
import captured from '~/lib/explainOther.fixture.json'

/*
Real answers, captured from MySQL 8.0.46, MariaDB 10.11 and SQL Server 2022
for one join: SELECT c.name, SUM(o.amt) FROM o JOIN c ON c.id = o.cid WHERE
o.amt > 1 GROUP BY c.name ORDER BY 2.
*/

describe('explain for MySQL, MariaDB and SQL Server', () => {
  it('tells the servers apart by version', () => {
    expect(explainDialect('mysql', '10.11.14-MariaDB-0ubuntu0.24.04.1')).toBe('mariadb')
    expect(explainDialect('mysql', '8.0.46-0ubuntu0.24.04.1')).toBe('mysql')
    expect(explainDialect('mysql', '5.7.44-log')).toBe('mysql57')
    expect(explainDialect('mssql', 'Microsoft SQL Server 2022')).toBe('mssql')
    expect(explainDialect('postgres', '16.4')).toBe('postgres')
    expect(explainModes('mysql', '8.0.17')).toEqual(['plan'])
    expect(explainModes('mysql', '8.4.3')).toEqual(['plan', 'analyze'])
  })

  it('sends each engine its own statement, SQL Server’s SET alone and undone', () => {
    expect(explainRun('mysql', 'SELECT 1;', 'plan').stmt).toBe('EXPLAIN FORMAT=TREE SELECT 1')
    expect(explainRun('mariadb', 'SELECT 1', 'analyze').stmt).toBe('ANALYZE FORMAT=JSON SELECT 1')
    expect(explainRun('mssql', 'SELECT 1', 'plan')).toMatchObject({ before: 'SET SHOWPLAN_ALL ON', stmt: 'SELECT 1', after: 'SET SHOWPLAN_ALL OFF', begin: 'BEGIN TRANSACTION' })
    expect(explainRun('mysql', 'DELETE FROM t', 'analyze').begin).toBe('START TRANSACTION')
  })

  it('reads MySQL 8’s EXPLAIN ANALYZE tree', () => {
    const p = parseMySQLTree(captured.mysql8Analyze)
    expect(p.analyzed).toBe(true)
    expect(p.nodes.map((n) => n.type)).toEqual(['Sort', 'Table scan', 'Aggregate using temporary table', 'Nested loop inner join', 'Filter', 'Table scan', 'Single-row index lookup'])
    const scan = p.nodes[5]!
    expect(scan).toMatchObject({ relation: 'o', depth: 5, rows: 3, loops: 1, estRows: 3 })
    expect(scan.details).toContain('Filter: ((o.amt > 1) and (o.cid is not null))')
    expect(p.nodes[6]).toMatchObject({ relation: 'c', loops: 3 })
    expect(p.executionMs).toBeGreaterThan(0)
    expect(p.engine).toBe('MySQL')
  })

  it('reads MariaDB’s ANALYZE FORMAT=JSON', () => {
    const p = parseMySQLJSON(captured.mariadbAnalyze, 'mariadb')
    expect(p.analyzed).toBe(true)
    expect(p.noCost).toBe(true)
    expect(p.nodes.map((n) => n.type)).toEqual(['Select #1', 'Sort', 'Temporary table', 'Nested loop', 'Table scan', 'Block nested loop join', 'Table scan'])
    const o = p.nodes.find((n) => n.relation === 'o')!
    expect(o).toMatchObject({ rows: 3, loops: 1, estRows: 3 })
    expect(o.details).toContain('Filter: o.amt > 1')
    expect(p.executionMs).toBeCloseTo(0.11, 1)
  })

  it('reads MySQL’s FORMAT=JSON, with its costs', () => {
    const p = parseMySQLJSON(captured.mysqlJSON, 'mysql57')
    expect(p.analyzed).toBe(false)
    expect(p.noCost).toBe(false)
    expect(p.nodes.filter((n) => n.relation).map((n) => n.relation)).toEqual(['o', 'c'])
  })

  it('reads SQL Server’s SHOWPLAN_ALL rows into a tree', () => {
    const p = parseExplain('mssql', captured.showplan.cols, captured.showplan.rows)
    expect(p.root?.type).toBe('Sort')
    expect(p.nodes.map((n) => `${n.depth}:${n.type}`)).toEqual(['0:Sort', '1:Nested Loops', '2:Clustered Index Scan', '2:Clustered Index Scan'])
    expect(p.nodes[3]).toMatchObject({ relation: 'dbo.o', estRows: 3 })
    expect(p.engine).toBe('SQL Server')
  })

  it('flags a full scan that reads many rows, in the engine’s own words', () => {
    const big = captured.mysql8Analyze.replace(/Table scan on o .*/, 'Table scan on o  (cost=5000 rows=50000) (actual time=0.03..90 rows=50000 loops=1)')
    const p = parseMySQLTree(big)
    const f = p.findings.find((x) => x.node.relation === 'o')
    expect(f?.title).toMatch(/^Table scan on o reads 50k rows/)
    expect(f?.detail).toMatch(/let MySQL go straight/)
  })
})
