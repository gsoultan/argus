/*
SQL Server's partitions for the Partitions page, from the catalog views as
the person's own user (every level sees definitions). A table is
partitioned by its clustered index (or heap) living on a partition scheme,
which maps a partition function's ranges to filegroups. SQL Server
partitions only by range; there is no list or hash.

New ranges are SPLITs of the function, a range removed is a MERGE, and a
partition is emptied with TRUNCATE … WITH (PARTITIONS (n)). A function and
scheme may be shared by several tables, and a SPLIT or MERGE changes them
all: the page says so before it runs.

Splitting an existing table creates the function and scheme and rebuilds
its clustered index on the scheme (or creates one on a heap), in one
transaction. A unique clustered index must include the split column, so a
primary key that does not is refused with the reason.
*/

import {
  BIG_COPY, commonNotes, manyNotes, ranges as layRanges, refuse, sizePhrase, sortNotes, specProblem, valueKind,
  type Plan, type Pt, type PtMethod, type PtReport, type PtSpec, type PtTable, type Range, type Step,
} from '~/lib/partitions/model'
import { may, must, num, type Collected, type PtAction, type PtDialect, type PtFacts } from '~/lib/partitions/dialect'
import { bytes } from '~/lib/pgPerformance'

type Row = (string | null)[]

export const bracket = (s: string) => `[${s.replace(/]/g, ']]')}]`
const q = (t: { schema?: string; name: string }) => `${bracket(t.schema ?? 'dbo')}.${bracket(t.name)}`
const lit = (v: string) => `N'${v.replace(/'/g, "''")}'`

/** A column's full type as a partition function parameter needs it: datetime2(7), decimal(18,2). */
const TYPE_SQL = `ty.name + CASE
  WHEN ty.name IN ('varchar', 'char', 'varbinary', 'binary') THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length AS varchar(10)) END + ')'
  WHEN ty.name IN ('nvarchar', 'nchar') THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length / 2 AS varchar(10)) END + ')'
  WHEN ty.name IN ('decimal', 'numeric') THEN '(' + CAST(c.precision AS varchar(5)) + ',' + CAST(c.scale AS varchar(5)) + ')'
  WHEN ty.name IN ('datetime2', 'datetimeoffset', 'time') THEN '(' + CAST(c.scale AS varchar(5)) + ')'
  ELSE '' END`

export const MS_PT_SQL = {
  /** Every table: its partition function and scheme when it has one, and the key column. */
  tables: `SELECT s.name, t.name, ISNULL(pf.name, ''), ISNULL(ps.name, ''), ISNULL(CAST(pf.boundary_value_on_right AS varchar(1)), ''),
  ISNULL(c.name, ''), ISNULL(${TYPE_SQL}, ''),
  ISNULL((SELECT CAST(COUNT(DISTINCT x.object_id) AS varchar(10)) FROM sys.indexes x WHERE x.data_space_id = ps.data_space_id AND x.object_id <> t.object_id), '0'),
  CASE WHEN ps.data_space_id IS NULL THEN '' ELSE ISNULL(STUFF((SELECT ',' + x.name FROM sys.indexes x WHERE x.object_id = t.object_id AND x.index_id > 1 AND x.type IN (2, 6)
    AND NOT EXISTS (SELECT 1 FROM sys.partition_schemes y WHERE y.data_space_id = x.data_space_id) ORDER BY x.name FOR XML PATH(''), TYPE).value('.', 'nvarchar(max)'), 1, 1, ''), '') END
FROM sys.tables t JOIN sys.schemas s ON s.schema_id = t.schema_id
JOIN sys.indexes i ON i.object_id = t.object_id AND i.index_id IN (0, 1)
LEFT JOIN sys.partition_schemes ps ON ps.data_space_id = i.data_space_id
LEFT JOIN sys.partition_functions pf ON pf.function_id = ps.function_id
LEFT JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.partition_ordinal = 1
LEFT JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
LEFT JOIN sys.types ty ON ty.user_type_id = c.user_type_id
WHERE t.is_ms_shipped = 0
ORDER BY 1, 2`,

  /** Every table's partitions (one for a table that is not partitioned): rows, data size, filegroup. */
  partitions: `SELECT s.name, t.name, CAST(p.partition_number AS varchar(10)), CAST(p.rows AS varchar(20)),
  CAST(ISNULL((SELECT SUM(a.total_pages) FROM sys.allocation_units a WHERE a.container_id IN (p.hobt_id, p.partition_id)), 0) * 8192 AS varchar(30)),
  ISNULL(fg.name, '')
FROM sys.partitions p JOIN sys.tables t ON t.object_id = p.object_id JOIN sys.schemas s ON s.schema_id = t.schema_id
JOIN sys.indexes i ON i.object_id = p.object_id AND i.index_id = p.index_id
LEFT JOIN sys.destination_data_spaces dds ON dds.partition_scheme_id = i.data_space_id AND dds.destination_id = p.partition_number
LEFT JOIN sys.filegroups fg ON fg.data_space_id = COALESCE(dds.data_space_id, i.data_space_id)
WHERE p.index_id IN (0, 1) AND t.is_ms_shipped = 0
ORDER BY 1, 2, p.partition_number`,

  /** Every partition function's boundaries, in order, as ISO text. */
  boundaries: `SELECT pf.name, CAST(rv.boundary_id AS varchar(10)), CONVERT(nvarchar(4000), rv.value, 126)
FROM sys.partition_functions pf JOIN sys.partition_range_values rv ON rv.function_id = pf.function_id
ORDER BY 1, rv.boundary_id`,
}

/** A boundary as ISO text, without a midnight time: 2024-01-01T00:00:00 → 2024-01-01. */
export function msValue(v: string): string {
  return v.replace(/T00:00:00(\.0+)?$/, '').replace('T', ' ')
}

export function msTables(tables: Row[], parts: Row[], bounds: Row[]): PtTable[] {
  const values = new Map<string, string[]>()
  for (const r of bounds) {
    const l = values.get(r[0] ?? '') ?? []
    l[num(r[1]) - 1] = msValue(r[2] ?? '')
    values.set(r[0] ?? '', l)
  }
  const by = new Map<string, PtTable>()
  for (const r of tables) {
    const t: PtTable = { key: `${r[0]}.${r[1]}`, schema: r[0] ?? 'dbo', name: r[1] ?? '', partitions: [], rows: 0, bytes: 0 }
    if (r[2]) {
      Object.assign(t, {
        method: 'range' as const, fn: r[2], scheme: r[3] ?? '', rangeRight: r[4] === '1', keyText: r[5] ?? '', columns: r[5] ? [r[5]] : [],
        keyType: r[6] ?? '', sharedWith: num(r[7]), ...(r[8] ? { unaligned: r[8].split(',') } : {}),
      })
    }
    by.set(t.key, t)
  }
  for (const r of parts) {
    const t = by.get(`${r[0]}.${r[1]}`)
    if (!t) continue
    t.rows! += num(r[3])
    t.bytes! += num(r[4])
    if (!t.method) continue
    const n = num(r[2])
    const v = values.get(t.fn!) ?? []
    const from = n > 1 ? v[n - 2] : undefined
    const to = n <= v.length ? v[n - 1] : undefined
    const left = !t.rangeRight
    t.partitions.push({
      name: String(n), number: n, rows: num(r[3]), bytes: num(r[4]), ...(r[5] ? { storage: r[5] } : {}),
      from, to, catchAll: to === undefined,
      bound: from === undefined && to === undefined ? 'every row'
        : from === undefined ? `${left ? '≤' : '<'} ${to}`
          : to === undefined ? `${left ? '>' : '≥'} ${from}`
            : left ? `> ${from} and ≤ ${to}` : `≥ ${from} and < ${to}`,
    })
  }
  return [...by.values()]
}

export function analyzeMs(tables: Row[], parts: Row[], bounds: Row[], now = new Date()): PtReport {
  const ts = msTables(tables, parts, bounds)
  const pt = ts.filter((t) => t.method)
  return {
    engine: 'mssql', tables: ts,
    // SQL Server's last range is always open, so there is no "no catch-all" to warn of.
    notes: sortNotes([
      ...commonNotes(pt, now, 'last partition').filter((n) => !n.id.startsWith('no-catch:')),
      ...manyNotes(pt, 1000, 'SQL Server allows 15,000, but every query and rebuild then works through each one.'),
    ]),
  }
}

export async function readMsPartitions(collect: Collected): Promise<PtReport> {
  const tables = await must(collect, MS_PT_SQL.tables, 'SQL Server refused to list the tables', 5000)
  const parts = await must(collect, MS_PT_SQL.partitions, 'SQL Server refused to list the partitions', 50000)
  const bounds = (await may(collect, MS_PT_SQL.boundaries, 50000)) ?? []
  return analyzeMs(tables, parts, bounds)
}

// ---- Statements ----

/** A boundary literal: numbers bare for a number column, anything else as text SQL Server converts. */
const boundLit = (v: string, type?: string) => (valueKind(type) === 'number' && Number.isFinite(Number(v)) && v.trim() !== '' ? v : lit(v))

const shared = (t: PtTable) => (t.sharedWith ? [`${t.fn} is shared: ${t.sharedWith} other ${t.sharedWith === 1 ? 'table uses' : 'tables use'} the scheme ${t.scheme}, and they are split the same way at the same time.`] : [])

function addRanges(t: PtTable, rs: Range[]): Plan {
  if (!t.fn || !t.scheme) return refuse(`${t.name} is not partitioned.`)
  const last = t.partitions[t.partitions.length - 1]
  const fg = last?.storage ?? 'PRIMARY'
  const steps: Step[] = []
  for (const r of rs) {
    steps.push({ title: `The next new partition goes on ${fg}`, sql: `ALTER PARTITION SCHEME ${bracket(t.scheme)} NEXT USED ${bracket(fg)};` })
    steps.push({ title: `New boundary at ${r.to}`, sql: `ALTER PARTITION FUNCTION ${bracket(t.fn)}() SPLIT RANGE (${boundLit(r.to, t.keyType)});` })
  }
  const warnings = shared(t)
  if (last?.rows) warnings.push(`The last partition holds about ${last.rows.toLocaleString()} rows. SQL Server moves those that fall in a new range, which is slow and fully logged on a big table; splitting an empty partition is instant.`)
  return { steps, warnings }
}

function partitionActions(t: PtTable, p: Pt): PtAction[] {
  const out: PtAction[] = [{
    key: 'truncate', label: 'Empty', hint: 'no copy kept', danger: true,
    plan: t.unaligned?.length ? refuse(`SQL Server empties one partition only when every index of ${t.name} is on its partition scheme, and ${t.unaligned.join(', ')} ${t.unaligned.length === 1 ? 'is' : 'are'} not. Rebuild ${t.unaligned.length === 1 ? 'it' : 'them'} ON ${t.scheme}(${t.columns?.[0] ?? 'the key'}) first.`) : {
      destructive: true,
      why: `Every row of partition ${p.name} goes${p.rows ? `, about ${p.rows.toLocaleString()}` : ''}, and nothing keeps a copy. Every index on ${t.name} must be on its partition scheme for this to run.`,
      steps: [{ title: `Empty partition ${p.name}`, sql: `TRUNCATE TABLE ${q(t)} WITH (PARTITIONS (${p.number}));` }],
    },
  }]
  if (p.from !== undefined && t.fn) out.push({
    key: 'merge', label: 'Merge with the one before', hint: 'keeps every row',
    plan: {
      why: `The boundary at ${p.from} goes, and partition ${p.name} joins partition ${(p.number ?? 2) - 1}. Rows are kept; SQL Server moves them when both hold some.`,
      steps: [{ title: `Remove the boundary at ${p.from}`, sql: `ALTER PARTITION FUNCTION ${bracket(t.fn)}() MERGE RANGE (${boundLit(p.from, t.keyType)});` }],
      warnings: shared(t),
    },
  })
  return out
}

// ---- Splitting ----

interface MsIndex { name: string; type: number; unique: boolean; primary: boolean; columns: { name: string; desc: boolean }[] }
interface MsExtra { clustered?: MsIndex; others: MsIndex[]; taken?: string[] }

export const msFactsSQL = (t: PtTable) => {
  const obj = `OBJECT_ID(${lit(q(t))})`
  return {
    columns: `SELECT c.name, ${TYPE_SQL}, CAST(1 - c.is_nullable AS varchar(1)), CAST(c.is_computed AS varchar(1))
FROM sys.columns c JOIN sys.types ty ON ty.user_type_id = c.user_type_id WHERE c.object_id = ${obj} ORDER BY c.column_id`,
    indexes: `SELECT ISNULL(i.name, ''), CAST(i.type AS varchar(2)), CAST(i.is_unique AS varchar(1)), CAST(i.is_primary_key AS varchar(1)),
  ISNULL(STUFF((SELECT ',' + c.name + CASE WHEN ic.is_descending_key = 1 THEN ' DESC' ELSE '' END FROM sys.index_columns ic JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
    WHERE ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.key_ordinal > 0 ORDER BY ic.key_ordinal FOR XML PATH(''), TYPE).value('.', 'nvarchar(max)'), 1, 1, ''), '')
FROM sys.indexes i WHERE i.object_id = ${obj} ORDER BY i.index_id`,
    size: `SELECT CAST(SUM(p.rows) AS varchar(20)), CAST(ISNULL((SELECT SUM(a.total_pages) FROM sys.allocation_units a JOIN sys.partitions x ON a.container_id IN (x.hobt_id, x.partition_id) WHERE x.object_id = ${obj}), 0) * 8192 AS varchar(30))
FROM sys.partitions p WHERE p.object_id = ${obj} AND p.index_id IN (0, 1)`,
  }
}

export async function readMsFacts(collect: Collected, t: PtTable): Promise<PtFacts> {
  const s = msFactsSQL(t)
  const cols = await must(collect, s.columns, 'Could not read the columns')
  const ix = await must(collect, s.indexes, 'Could not read the indexes', 500)
  const size = (await may(collect, s.size, 1))?.[0] ?? []
  const taken = (await may(collect, 'SELECT name FROM sys.partition_functions UNION ALL SELECT name FROM sys.partition_schemes', 10000)) ?? []
  return msFacts(t, cols, ix, size, taken.map((r) => r[0] ?? ''))
}

/** taken: the partition function and scheme names in use, so a new pair never collides with one left by a dropped table. */
export function msFacts(t: PtTable, cols: Row[], ix: Row[], size: Row, taken: string[] = []): PtFacts {
  const indexes: MsIndex[] = ix.map((r) => ({
    name: r[0] ?? '', type: num(r[1]), unique: r[2] === '1', primary: r[3] === '1',
    columns: (r[4] ?? '').split(',').filter(Boolean).map((c) => (c.endsWith(' DESC') ? { name: c.slice(0, -5), desc: true } : { name: c, desc: false })),
  }))
  const refusals: string[] = [], warnings: string[] = []
  const clustered = indexes.find((i) => i.type === 1)
  if (indexes.some((i) => i.type === 5)) refusals.push(`${t.name} is a clustered columnstore; rebuild it on a partition scheme in a query tab.`)
  if (t.method) refusals.push(`${t.name} is already partitioned.`)
  const others = indexes.filter((i) => i.type === 2 || i.type === 6)
  if (others.length) warnings.push(`Its other indexes (${others.map((i) => i.name).join(', ')}) stay where they are. Emptying one partition needs them on the scheme too: rebuild them ON the scheme when you want that.`)
  const rows = num(size[0]), b = num(size[1])
  if (b >= BIG_COPY) warnings.push(`It holds ${sizePhrase({ rows, bytes: b })}. Rebuilding its clustered index moves every row, needs about ${bytes(b)} of free space again, and blocks writes until it commits.`)
  return {
    columns: cols.filter((r) => r[3] !== '1').map((r) => ({ name: r[0] ?? '', type: r[1] ?? '', notNull: r[2] === '1' })),
    refusals, warnings, extra: { clustered, others, taken } satisfies MsExtra,
  }
}

/** The partition function and scheme for a table's column: pf_orders_created_at, or with _2, _3 when a dropped table left that name behind. */
export function names(t: { name: string }, col: string, taken: string[] = []): { fn: string; scheme: string } {
  const used = new Set(taken.map((x) => x.toLowerCase()))
  for (let i = 1; ; i++) {
    const tail = i === 1 ? '' : `_${i}`
    const base = `${t.name}_${col}`.slice(0, 125 - tail.length)
    const n = { fn: `pf_${base}${tail}`, scheme: `ps_${base}${tail}` }
    if (!used.has(n.fn.toLowerCase()) && !used.has(n.scheme.toLowerCase())) return n
  }
}

/** The boundaries a spec asks for: each range's start, and the end of the last. Below the first and after the last are always partitions of their own. */
function boundaries(s: PtSpec): string[] {
  const rs = layRanges(s.from, s.count, s.unit, s.step)
  return rs.length ? [...rs.map((r) => r.from), rs[rs.length - 1]!.to] : []
}

function fnAndScheme(n: { fn: string; scheme: string }, s: PtSpec): Step[] {
  return [
    { title: `Partition function: a boundary at the start of each range`, sql: `CREATE PARTITION FUNCTION ${bracket(n.fn)} (${s.columnType}) AS RANGE RIGHT FOR VALUES (${boundaries(s).map((v) => boundLit(v, s.columnType)).join(', ')});` },
    { title: 'Partition scheme: every partition on PRIMARY', sql: `CREATE PARTITION SCHEME ${bracket(n.scheme)} AS PARTITION ${bracket(n.fn)} ALL TO ([PRIMARY]);` },
  ]
}

function methodProblem(m: PtMethod, type: string): string {
  if (m !== 'range') return 'SQL Server partitions by range only.'
  const k = valueKind(type)
  if (k !== 'date' && k !== 'time' && k !== 'number') return `Ranges are laid out by date or number; ${type} is neither.`
  return ''
}

function convert(t: PtTable, s: PtSpec, f: PtFacts): Plan {
  if (f.refusals.length) return refuse(f.refusals.join(' '), f.warnings)
  const problem = specProblem(s) || methodProblem(s.method, s.columnType ?? '')
  if (problem) return refuse(problem, f.warnings)
  const x = f.extra as MsExtra
  const n = names(t, s.column, x.taken)
  const on = `ON ${bracket(n.scheme)}(${bracket(s.column)})`
  const c = x.clustered
  const warnings = [...f.warnings]
  let build: Step
  if (!c) {
    build = { title: `${t.name} is a heap: a clustered index on ${s.column} puts its rows on the scheme`, sql: `CREATE CLUSTERED INDEX ${bracket(`cx_${t.name}_${s.column}`.slice(0, 128))} ON ${q(t)} (${bracket(s.column)}) ${on};` }
  } else {
    const lacks = c.unique && !c.columns.some((k) => k.name === s.column)
    const what = `${c.primary ? 'The primary key' : 'The unique clustered index'} ${c.name}`
    if (lacks && !s.extendKeys) {
      return refuse(`${what} is on (${c.columns.map((k) => k.name).join(', ')}). SQL Server partitions a table by its clustered index, and a unique one must include ${s.column}. Allow adding it, or make it nonclustered first.`, f.warnings)
    }
    const col = f.columns.find((k) => k.name === s.column)
    if (lacks && c.primary && col && !col.notNull) return refuse(`${s.column} allows NULL, and a primary key cannot. Make it NOT NULL first, or pick another column.`, f.warnings)
    const keys = [...c.columns.map((k) => `${bracket(k.name)}${k.desc ? ' DESC' : ''}`), ...(lacks ? [bracket(s.column)] : [])].join(', ')
    if (lacks && c.primary) {
      // A primary key's columns change only by dropping it; foreign keys that point at it make SQL Server refuse, and the transaction rolls back.
      build = {
        title: `Rebuild the primary key ${c.name} as (${[...c.columns.map((k) => k.name), s.column].join(', ')}) on the scheme`,
        sql: `ALTER TABLE ${q(t)} DROP CONSTRAINT ${bracket(c.name)};
ALTER TABLE ${q(t)} ADD CONSTRAINT ${bracket(c.name)} PRIMARY KEY CLUSTERED (${keys}) ${on};`,
      }
      warnings.push(`${c.name} will be unique on ${s.column} too: two rows may then share (${c.columns.map((k) => k.name).join(', ')}) if their ${s.column} differs. Foreign keys that point at it stop the change.`)
    } else {
      build = {
        title: `Rebuild ${c.name} on the scheme${lacks ? `, with ${s.column} added to its key` : ', with the same key'}`,
        sql: `CREATE ${c.unique ? 'UNIQUE ' : ''}CLUSTERED INDEX ${bracket(c.name)} ON ${q(t)} (${keys}) WITH (DROP_EXISTING = ON) ${on};`,
      }
      if (lacks) warnings.push(`${c.name} will be unique on ${s.column} too.`)
    }
  }
  return {
    why: `${t.name} keeps its name, rows and keys. Rows before ${s.from} go to the first partition and rows after the last range to the last, so none is refused.`,
    steps: [
      { title: 'Start one transaction: all of it holds, or none', sql: 'BEGIN TRANSACTION;' },
      ...fnAndScheme(n, s), build,
      { title: 'Commit', sql: 'COMMIT TRANSACTION;' },
    ],
    undo: ['IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION;'],
    warnings,
  }
}

function create(schema: string | undefined, name: string, columns: string[], s: PtSpec): Plan {
  const problem = specProblem(s) || (s.columnType ? methodProblem(s.method, s.columnType) : '')
  if (problem) return refuse(problem)
  if (!s.columnType) return refuse(`Give ${s.column}’s type: the partition function is declared with it.`)
  if (!name.trim()) return refuse('Name the table.')
  if (!columns.length) return refuse('Add its columns, one a line: a name and a type.')
  const t = { schema, name: name.trim() }
  const n = names(t, s.column)
  return {
    steps: [
      { title: 'Start one transaction', sql: 'BEGIN TRANSACTION;' },
      ...fnAndScheme(n, s),
      { title: `Create ${t.name} on the scheme`, sql: `CREATE TABLE ${q(t)} (\n  ${columns.join(',\n  ')}\n) ON ${bracket(n.scheme)}(${bracket(s.column)});` },
      { title: 'Commit', sql: 'COMMIT TRANSACTION;' },
    ],
    undo: ['IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION;'],
    warnings: ['A primary key or unique index on it must include the split column.'],
  }
}

export const msPtDialect: PtDialect = {
  engine: 'mssql',
  catchWord: 'last partition',
  names: false,
  methods: [{ value: 'range', label: 'Range', hint: 'SQL Server partitions by range only: a partition a month, a year, a million ids. Rows before the first and after the last range have partitions of their own.' }],
  extendsKeys: true,
  addRanges, partitionActions,
  tableActions: () => [],
  readFacts: readMsFacts,
  convert, create, methodProblem,
}
