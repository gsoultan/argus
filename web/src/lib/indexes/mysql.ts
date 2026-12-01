/*
MySQL's and MariaDB's indexes for the Indexes page. The list comes from
information_schema as the person's own user, so it shows every index on the
tables they may see at any level. Sizes come from mysql.innodb_index_stats
when the user may read it, and how often each index is read from the
agent's mysql.perf at DBA only (performance_schema is the administrator's).
A number that was not read stays undefined and the page says why.
*/

import { myIdent, type MySQLPerf } from '~/lib/mysqlPerformance'
import { commonNotes, sortNotes, type Ix, type IxReport, type IxTable } from '~/lib/indexes/model'

type Row = (string | null)[]

export const MY_IX_SQL = {
  tables: `SELECT TABLE_NAME, COALESCE(TABLE_ROWS, 0), COALESCE(DATA_LENGTH, 0) FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME LIMIT 2000`,
  indexes: `SELECT TABLE_NAME, INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX, COLUMN_NAME, COALESCE(COLLATION, ''), COALESCE(SUB_PART, ''), INDEX_TYPE
FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE()
ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX LIMIT 10000`,
  sizes: `SELECT table_name, index_name, stat_value * @@innodb_page_size FROM mysql.innodb_index_stats
WHERE database_name = DATABASE() AND stat_name = 'size' LIMIT 5000`,
}

const n = (v: string | null | undefined) => Number(v ?? 0) || 0

export function myTables(tables: Row[], indexes: Row[], sizes?: Row[], perf?: MySQLPerf | null): IxTable[] {
  const by = new Map<string, IxTable>()
  for (const r of tables) by.set(r[0] ?? '', { key: r[0] ?? '', name: r[0] ?? '', rows: n(r[1]), dataBytes: n(r[2]), indexes: [] })
  const size = new Map<string, number>()
  for (const r of sizes ?? []) size.set(`${r[0]}\u0000${r[1]}`, n(r[2]))
  const use = new Map<string, { reads: number; writes: number }>()
  for (const r of perf?.indexUsage?.rows ?? []) use.set(`${r[0]}\u0000${r[1]}`, { reads: n(r[3]), writes: n(r[4]) })
  for (const r of indexes) {
    const tn = r[0] ?? ''
    let t = by.get(tn)
    if (!t) { t = { key: tn, name: tn, indexes: [] }; by.set(tn, t) }
    const name = r[1] ?? ''
    let ix = t.indexes.find((x) => x.name === name)
    if (!ix) {
      const k = `${tn}\u0000${name}`
      const u = use.get(k)
      ix = {
        name, columns: [], kind: (r[7] ?? '').toLowerCase(), primary: name === 'PRIMARY', unique: r[2] === '0',
        ...(sizes ? { bytes: size.get(k) ?? 0 } : {}),
        ...(perf ? { reads: u?.reads ?? 0, writes: u?.writes ?? 0 } : {}),
      }
      t.indexes.push(ix)
    }
    const col = r[4] ?? '(expression)'
    ix.columns.push({ name: r[6] ? `${col}(${r[6]})` : col, ...(r[5] === 'D' ? { desc: true } : {}) })
  }
  return [...by.values()]
}

export const myDrop = (t: IxTable, i: Ix) => `ALTER TABLE ${myIdent(t.name)} DROP INDEX ${myIdent(i.name)};`

/** Seconds since the server started, which is what performance_schema counts over. */
export function myUptime(perf?: MySQLPerf | null): number | undefined {
  const u = Number(perf?.status?.Uptime ?? perf?.status?.uptime ?? NaN)
  return Number.isFinite(u) ? u : undefined
}

export function analyzeMyIndexes(tables: Row[], indexes: Row[], sizes: Row[] | undefined, perf: MySQLPerf | null): IxReport {
  const ts = myTables(tables, indexes, sizes, perf)
  const countingS = myUptime(perf)
  const missing = [!sizes && 'sizes (the user may not read mysql.innodb_index_stats)', !perf && 'reads (at DBA only)'].filter(Boolean)
  return {
    engine: 'mysql', tables: ts, countingS, truncated: indexes.length >= 10000,
    notes: sortNotes(commonNotes(ts, { drop: myDrop }, countingS)),
    readsNote: missing.length ? `Not shown: ${missing.join(' and ')}.` : undefined,
  }
}

type Collect = (sql: string, maxRows?: number) => Promise<{ rows: Row[]; error?: { error?: string } }>
type AdminRead = (op: { kind: string }) => Promise<{ data?: unknown; error?: unknown }>

export async function readMyIndexes(collect: Collect, admin: AdminRead | null): Promise<IxReport> {
  const ix = await collect(MY_IX_SQL.indexes, 10000)
  if (ix.error) throw new Error(ix.error.error ?? 'MySQL refused to list the indexes')
  const tables = await collect(MY_IX_SQL.tables, 2000)
  const sizes = await collect(MY_IX_SQL.sizes, 5000)
  let perf: MySQLPerf | null = null
  if (admin) {
    const r = await admin({ kind: 'mysql.perf' })
    if (r.data) perf = r.data as MySQLPerf
  }
  return analyzeMyIndexes(tables.error ? [] : tables.rows, ix.rows, sizes.error ? undefined : sizes.rows, perf)
}
