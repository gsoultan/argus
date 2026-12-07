/*
The numbers behind the partitioning suggestions, read per engine as the
person's own user. Each read that the level may not make (pg_stat_statements
not installed, performance_schema or server state not granted) is skipped,
and advise() says what it could not see. Only tables of at least 512 MB are
read column by column, so this stays cheap on a database with thousands of
tables.
*/

import { PG_IX_SQL } from '~/lib/indexes/postgres'
import { advise, filterCounts, spanSpec, SPAN_SQL, type Candidate } from '~/lib/partitions/advice'
import { pgIdent, pgQualified } from '~/lib/indexes/postgres'
import { myIdent } from '~/lib/mysqlPerformance'
import { chIdent } from '~/lib/clickhousePerformance'
import { bracket } from '~/lib/partitions/mssql'
import type { PtEngine } from '~/lib/partitions/model'
import { may, num, type Collected } from '~/lib/partitions/dialect'
import { sortNotes, type PtNote, type Unit } from '~/lib/partitions/model'

type Row = (string | null)[]

const FLOOR = 512 * 1024 * 1024
const b = (v: string | null | undefined) => v === 'true' || v === 't' || v === '1'

export const PG_STATS_SQL = {
  tables: `SELECT s.schemaname || '.' || s.relname, s.relname, greatest(c.reltuples, 0)::bigint::text, pg_total_relation_size(c.oid)::text,
  s.n_tup_ins::text, s.n_tup_del::text, s.seq_scan::text
FROM pg_stat_user_tables s JOIN pg_class c ON c.oid = s.relid
WHERE c.relkind = 'r' AND NOT c.relispartition AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhparent = c.oid OR i.inhrelid = c.oid)
  AND pg_total_relation_size(c.oid) >= ${FLOOR}
ORDER BY pg_total_relation_size(c.oid) DESC LIMIT 200`,
  columns: `SELECT n.nspname || '.' || c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull::text,
  EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indkey[0] = a.attnum)::text
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid
WHERE c.relkind = 'r' AND NOT c.relispartition AND a.attnum > 0 AND NOT a.attisdropped
  AND a.atttypid IN ('date'::regtype, 'timestamp'::regtype, 'timestamptz'::regtype)
  AND pg_total_relation_size(c.oid) >= ${FLOOR}
LIMIT 2000`,
}

/** Joins tables and their dated columns into candidates; statements give the filters. */
export function candidates(tables: Row[], columns: Row[], statements: string[] | undefined, countingS: number | undefined, usage: boolean): Candidate[] {
  const cols = new Map<string, Row[]>()
  for (const r of columns) cols.set(r[0] ?? '', [...(cols.get(r[0] ?? '') ?? []), r])
  return tables.map((r) => {
    const cs = cols.get(r[0] ?? '') ?? []
    const f = statements ? filterCounts(statements, r[1] ?? '', cs.map((c) => c[1] ?? '')) : undefined
    return {
      table: r[0] ?? '', name: r[1] ?? '', rows: num(r[2]), bytes: num(r[3]),
      ...(usage && r[4] != null ? { inserts: num(r[4]), deletes: num(r[5]) } : {}),
      ...(usage && r[6] != null && r[6] !== '' ? { fullScans: num(r[6]) } : {}),
      ...(countingS ? { countingS } : {}),
      columns: cs.map((c) => ({ name: c[1] ?? '', type: c[2] ?? '', notNull: b(c[3]), leadsIndex: b(c[4]), ...(f ? { filters: f.get(c[1] ?? '') ?? 0 } : {}) })),
    }
  })
}

const notes = (cs: Candidate[], units?: Unit[]): PtNote[] => sortNotes(cs.map((c) => advise(c, undefined, units)).filter((n): n is PtNote => n !== null))

const two = (t: string) => { const i = t.indexOf('.'); return i < 0 ? [undefined, t] as const : [t.slice(0, i), t.slice(i + 1)] as const }
const QUOTE: Record<PtEngine, { table: (t: string) => string; col: (c: string) => string }> = {
  postgres: { table: (t) => { const [a, b] = two(t); return pgQualified(a, b) }, col: pgIdent },
  mysql: { table: myIdent, col: myIdent },
  mssql: { table: (t) => { const [a, b] = two(t); return a ? `${bracket(a)}.${bracket(b)}` : bracket(b) }, col: bracket },
  clickhouse: { table: chIdent, col: chIdent },
}

/**
 * Lays each suggestion's ranges over the rows its table holds. Only a column
 * that leads an index (or ClickHouse's sorting key) is read, where min and max
 * come from the index's two ends rather than the table; at most 20 tables.
 */
async function spans(collect: Collected, engine: PtEngine, cs: Candidate[], ns: PtNote[]): Promise<PtNote[]> {
  const out: PtNote[] = []
  for (const [i, n] of ns.entries()) {
    const c = cs.find((x) => x.table === n.table)
    const col = c?.columns.find((x) => x.name === n.spec?.column)
    if (i >= 20 || !c || !col?.leadsIndex || !n.spec) { out.push(n); continue }
    const r = await may(collect, SPAN_SQL[engine](QUOTE[engine].table(c.table), QUOTE[engine].col(col.name)), 1)
    out.push(r?.[0] ? { ...n, spec: spanSpec(n.spec, r[0][0], r[0][1]) } : n)
  }
  return out
}

export async function pgAdvice(collect: Collected): Promise<PtNote[]> {
  const tables = await may(collect, PG_STATS_SQL.tables, 200)
  if (!tables?.length) return []
  const cols = (await may(collect, PG_STATS_SQL.columns, 2000)) ?? []
  const st = await may(collect, PG_IX_SQL.statements, 1000)
  const c = await may(collect, PG_IX_SQL.counting, 1)
  const cs = candidates(tables, cols, st?.map((r) => r[0] ?? '').filter((s) => s && !s.startsWith('<insufficient')), c?.[0] ? num(c[0][0]) : undefined, true)
  return spans(collect, 'postgres', cs, notes(cs))
}

export const MY_STATS_SQL = {
  tables: `SELECT TABLE_NAME, TABLE_NAME, COALESCE(TABLE_ROWS, 0), COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0)
FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'
  AND COALESCE(CREATE_OPTIONS, '') NOT LIKE '%partitioned%' AND COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0) >= ${FLOOR}
ORDER BY 4 DESC LIMIT 200`,
  // TIMESTAMP is left out: MySQL splits it by range only through UNIX_TIMESTAMP().
  columns: `SELECT c.TABLE_NAME, c.COLUMN_NAME, c.COLUMN_TYPE, IF(c.IS_NULLABLE = 'NO', '1', '0'),
  IF(EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = c.TABLE_SCHEMA AND s.TABLE_NAME = c.TABLE_NAME AND s.COLUMN_NAME = c.COLUMN_NAME AND s.SEQ_IN_INDEX = 1), '1', '0')
FROM information_schema.COLUMNS c JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
WHERE c.TABLE_SCHEMA = DATABASE() AND c.DATA_TYPE IN ('date', 'datetime') AND COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0) >= ${FLOOR}
LIMIT 2000`,
  io: `SELECT OBJECT_NAME, COUNT_INSERT, COUNT_DELETE FROM performance_schema.table_io_waits_summary_by_table WHERE OBJECT_SCHEMA = DATABASE()`,
  uptime: `SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Uptime'`,
  statements: `SELECT DIGEST_TEXT FROM performance_schema.events_statements_summary_by_digest WHERE SCHEMA_NAME = DATABASE() ORDER BY COUNT_STAR DESC LIMIT 1000`,
}

export async function myAdvice(collect: Collected): Promise<PtNote[]> {
  const tables = await may(collect, MY_STATS_SQL.tables, 200)
  if (!tables?.length) return []
  const cols = (await may(collect, MY_STATS_SQL.columns, 2000)) ?? []
  const io = await may(collect, MY_STATS_SQL.io, 5000)
  const up = await may(collect, MY_STATS_SQL.uptime, 1)
  const st = await may(collect, MY_STATS_SQL.statements, 1000)
  const usage = new Map((io ?? []).map((r) => [r[0] ?? '', r]))
  const rows = tables.map((r) => { const u = usage.get(r[0] ?? ''); return [...r, u ? u[1] ?? '0' : null, u ? u[2] ?? '0' : null, null] })
  const cs = candidates(rows, cols, st?.map((r) => r[0] ?? ''), up?.[0] ? num(up[0][0]) : undefined, io !== undefined)
  return spans(collect, 'mysql', cs, notes(cs))
}

export const MS_STATS_SQL = {
  tables: `SELECT s.name + '.' + t.name, t.name, CAST(SUM(CASE WHEN p.index_id IN (0, 1) THEN p.rows ELSE 0 END) AS varchar(20)),
  CAST(SUM(a.total_pages) * 8192 AS varchar(30))
FROM sys.tables t JOIN sys.schemas s ON s.schema_id = t.schema_id
JOIN sys.partitions p ON p.object_id = t.object_id JOIN sys.allocation_units a ON a.container_id IN (p.hobt_id, p.partition_id)
WHERE t.is_ms_shipped = 0 AND NOT EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.partition_schemes ps ON ps.data_space_id = i.data_space_id WHERE i.object_id = t.object_id)
GROUP BY s.name, t.name HAVING SUM(a.total_pages) * 8192 >= ${FLOOR}
ORDER BY 4 DESC`,
  columns: `SELECT s.name + '.' + t.name, c.name, ty.name, CAST(1 - c.is_nullable AS varchar(1)),
  CASE WHEN EXISTS (SELECT 1 FROM sys.index_columns ic WHERE ic.object_id = c.object_id AND ic.column_id = c.column_id AND ic.key_ordinal = 1) THEN '1' ELSE '0' END
FROM sys.columns c JOIN sys.tables t ON t.object_id = c.object_id JOIN sys.schemas s ON s.schema_id = t.schema_id JOIN sys.types ty ON ty.user_type_id = c.user_type_id
WHERE t.is_ms_shipped = 0 AND ty.name IN ('date', 'datetime', 'datetime2', 'smalldatetime', 'datetimeoffset') AND c.is_computed = 0`,
  usage: `SELECT OBJECT_SCHEMA_NAME(o.object_id) + '.' + OBJECT_NAME(o.object_id), CAST(SUM(o.leaf_insert_count) AS varchar(20)), CAST(SUM(o.leaf_delete_count + o.leaf_ghost_count) AS varchar(20)),
  CAST(ISNULL((SELECT SUM(u.user_scans) FROM sys.dm_db_index_usage_stats u WHERE u.database_id = DB_ID() AND u.object_id = o.object_id AND u.index_id IN (0, 1)), 0) AS varchar(20))
FROM sys.dm_db_index_operational_stats(DB_ID(), NULL, NULL, NULL) o WHERE o.index_id IN (0, 1) GROUP BY o.object_id`,
  since: `SELECT CAST(DATEDIFF(second, sqlserver_start_time, SYSDATETIME()) AS varchar(20)) FROM sys.dm_os_sys_info`,
}

export async function msAdvice(collect: Collected): Promise<PtNote[]> {
  const tables = await may(collect, MS_STATS_SQL.tables, 200)
  if (!tables?.length) return []
  const cols = (await may(collect, MS_STATS_SQL.columns, 5000)) ?? []
  const use = await may(collect, MS_STATS_SQL.usage, 5000)
  const since = await may(collect, MS_STATS_SQL.since, 1)
  const by = new Map((use ?? []).map((r) => [r[0] ?? '', r]))
  const rows = tables.map((r) => { const u = by.get(r[0] ?? ''); return [...r, u ? u[1] ?? '0' : null, u ? u[2] ?? '0' : null, u ? u[3] ?? '0' : null] })
  const cs = candidates(rows, cols, undefined, since?.[0] ? num(since[0][0]) : undefined, use !== undefined)
  return spans(collect, 'mssql', cs, notes(cs))
}

export const CH_STATS_SQL = {
  tables: `SELECT name, name, toString(ifNull(total_rows, 0)), toString(ifNull(total_bytes, 0)) FROM system.tables
WHERE database = currentDatabase() AND engine LIKE '%MergeTree' AND engine NOT LIKE 'Replicated%' AND engine NOT LIKE 'Shared%'
  AND partition_key = '' AND ifNull(total_bytes, 0) >= ${FLOOR}
ORDER BY total_bytes DESC LIMIT 200`,
  columns: `SELECT table, name, type, if(type LIKE 'Nullable(%', '0', '1'), if(is_in_sorting_key, '1', '0')
FROM system.columns WHERE database = currentDatabase() AND (type LIKE '%Date%' OR type LIKE '%DateTime%') AND default_kind NOT IN ('ALIAS', 'EPHEMERAL')`,
}

export async function chAdvice(collect: Collected): Promise<PtNote[]> {
  const tables = await may(collect, CH_STATS_SQL.tables, 200)
  if (!tables?.length) return []
  const cols = (await may(collect, CH_STATS_SQL.columns, 5000)) ?? []
  const cs = candidates(tables.map((r) => [...r, null, null, null]), cols, undefined, undefined, false)
  return spans(collect, 'clickhouse', cs, notes(cs, ['month', 'year']))
}
