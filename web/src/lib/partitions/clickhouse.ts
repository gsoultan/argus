/*
ClickHouse's partitions for the Partitions page, from system.tables and
system.parts as the person's own user. A MergeTree table is partitioned by
the expression in its PARTITION BY, and ClickHouse makes a partition when
the first row for it arrives, so there is nothing to add by hand: the page
shows each partition's rows, size and parts, and offers what ClickHouse
does to one (detach, attach, merge, drop).

The partition key is fixed when a table is created. Splitting an existing
table is a copy: a new table with the same columns and engine and the new
PARTITION BY, every row inserted into it, the counts compared, then both
renamed in one RENAME so the table keeps its name and the old one stays
beside it. A table that materialized views read from, or a replicated one,
is refused: either would go on pointing at the old table.

DROP PARTITION and DROP DETACHED PARTITION lose rows, and the agent's guard
stops both until the table's name is typed.
*/

import { chIdent } from '~/lib/clickhousePerformance'
import {
  BIG_COPY, manyNotes, refuse, sizePhrase, sortNotes, valueKind,
  type Plan, type Pt, type PtMethod, type PtNote, type PtReport, type PtSpec, type PtTable,
} from '~/lib/partitions/model'
import { may, must, num, type Collected, type PtAction, type PtDialect, type PtFacts } from '~/lib/partitions/dialect'
import { bytes, count } from '~/lib/pgPerformance'

type Row = (string | null)[]

export const chString = (s: string) => `'${s.replace(/[\\']/g, '\\$&')}'`

export const CH_PT_SQL = {
  tables: `SELECT name, engine, partition_key, toString(ifNull(total_rows, 0)), toString(ifNull(total_bytes, 0)), engine_full
FROM system.tables WHERE database = currentDatabase() AND NOT is_temporary
  AND engine NOT IN ('View', 'MaterializedView', 'LiveView', 'WindowView', 'Dictionary')
ORDER BY name LIMIT 5000`,
  partitions: `SELECT table, partition, partition_id, toString(count()), toString(sum(rows)), toString(sum(bytes_on_disk))
FROM system.parts WHERE database = currentDatabase() AND active
GROUP BY table, partition, partition_id ORDER BY table, partition_id LIMIT 50000`,
  detached: `SELECT table, ifNull(partition_id, ''), toString(count()), toString(sum(bytes_on_disk)), any(ifNull(reason, ''))
FROM system.detached_parts WHERE database = currentDatabase()
GROUP BY table, partition_id ORDER BY table, partition_id LIMIT 10000`,
}

const isMergeTree = (e: string) => /MergeTree$/.test(e)

export function chTables(tables: Row[], parts: Row[], detached: Row[]): PtTable[] {
  const by = new Map<string, PtTable>()
  for (const r of tables) {
    const engine = r[1] ?? ''
    const t: PtTable = { key: r[0] ?? '', name: r[0] ?? '', engine, engineFull: r[5] ?? '', rows: num(r[3]), bytes: num(r[4]), partitions: [] }
    if (r[2]) { t.method = 'expression'; t.keyText = r[2] }
    if (!isMergeTree(engine)) t.cannot = `${t.name} uses the ${engine} engine. Only MergeTree tables have partitions.`
    else if (/^(Replicated|Shared)/.test(engine)) t.cannot = `${t.name} is ${engine}. A copy needs its own replica path on every replica, so split it in a query tab.`
    by.set(t.key, t)
  }
  for (const r of parts) {
    const t = by.get(r[0] ?? '')
    if (!t) continue
    t.partitions.push({ name: r[2] ?? '', bound: r[1] ?? '', parts: num(r[3]), rows: num(r[4]), bytes: num(r[5]) })
  }
  for (const r of detached) {
    const t = by.get(r[0] ?? '')
    if (!t) continue
    t.partitions.push({ name: r[1] ?? '', bound: r[4] ? `detached (${r[4]})` : 'detached', parts: num(r[2]), bytes: num(r[3]), detached: true })
  }
  return [...by.values()]
}

export function chNotes(tables: PtTable[]): PtNote[] {
  const out: PtNote[] = []
  for (const t of tables) {
    for (const p of t.partitions) {
      if (p.detached || (p.parts ?? 0) < 100) continue
      out.push({
        id: `parts:${t.key}:${p.name}`, table: t.key, partition: p.name, severity: (p.parts ?? 0) >= 300 ? 'medium' : 'low',
        title: `Partition ${p.bound || p.name} has ${count(p.parts!)} parts`,
        why: 'ClickHouse slows inserts into a partition past 1,000 active parts and refuses them past 3,000. Many small inserts make this: batch them, or use async inserts. Merge it now to catch up.',
      })
    }
    const live = t.partitions.filter((p) => !p.detached)
    const avg = live.length ? live.reduce((a, p) => a + (p.bytes ?? 0), 0) / live.length : 0
    if (live.length > 100 && avg < 10 * 1024 ** 2) {
      out.push({
        id: `fine:${t.key}`, table: t.key, severity: 'low',
        title: `${count(live.length)} partitions averaging ${bytes(avg)}`,
        why: `${t.keyText} splits ${t.name} too finely: each partition keeps its own parts and merges never cross them. A month (toYYYYMM) is usually right; a partition is for dropping old data, not for speeding queries.`,
      })
    }
    const det = t.partitions.filter((p) => p.detached)
    if (det.length) {
      out.push({
        id: `detached:${t.key}`, table: t.key, severity: 'info',
        title: `${det.length} detached ${det.length === 1 ? 'partition' : 'partitions'}`,
        why: 'Detached parts are on disk but no query reads them. Attach them back, or drop them to free the space.',
      })
    }
  }
  return out
}

export function analyzeCh(tables: Row[], parts: Row[], detached: Row[]): PtReport {
  const ts = chTables(tables, parts, detached)
  const pt = ts.filter((t) => t.method)
  return {
    engine: 'clickhouse', tables: ts,
    notes: sortNotes([...chNotes(ts), ...manyNotes(pt, 1000, 'ClickHouse opens and merges each one separately, and an insert may touch at most 100 by default.')]),
  }
}

export async function readChPartitions(collect: Collected): Promise<PtReport> {
  const tables = await must(collect, CH_PT_SQL.tables, 'ClickHouse refused to list the tables', 5000)
  const parts = await must(collect, CH_PT_SQL.partitions, 'ClickHouse refused to list the partitions', 50000)
  const detached = (await may(collect, CH_PT_SQL.detached, 10000)) ?? []
  return analyzeCh(tables, parts, detached)
}

// ---- Statements ----

const pid = (p: Pt) => `PARTITION ID ${chString(p.name)}`
const label = (p: Pt) => (p.bound && !p.detached ? p.bound : p.name)

function partitionActions(t: PtTable, p: Pt): PtAction[] {
  const tn = chIdent(t.name)
  if (p.detached) {
    return [
      { key: 'attach', label: 'Attach', hint: 'queries read it again', plan: { why: `ClickHouse checks the detached parts of ${p.name} and puts them back into ${t.name}.`, steps: [{ title: `Attach ${p.name}`, sql: `ALTER TABLE ${tn} ATTACH ${pid(p)};` }] } },
      {
        key: 'drop-detached', label: 'Drop from disk', hint: 'no copy kept', danger: true,
        plan: { destructive: true, why: `The detached parts of ${p.name}${p.bytes ? ` (${bytes(p.bytes)})` : ''} are deleted from disk, and nothing keeps a copy.`, steps: [{ title: `Drop detached ${p.name}`, sql: `ALTER TABLE ${tn} DROP DETACHED ${pid(p)} SETTINGS allow_drop_detached = 1;` }] },
      },
    ]
  }
  const out: PtAction[] = []
  if ((p.parts ?? 0) > 1) out.push({
    key: 'optimize', label: 'Merge its parts', hint: `${p.parts} into one`,
    plan: { why: `ClickHouse merges the ${p.parts} parts of ${label(p)} into one. It reads and writes the whole partition${p.bytes ? ` (${bytes(p.bytes)})` : ''}, in the background of the server.`, steps: [{ title: `Merge ${label(p)}`, sql: `OPTIMIZE TABLE ${tn} ${pid(p)} FINAL;` }] },
  })
  out.push({
    key: 'detach', label: 'Detach', hint: 'kept on disk',
    plan: { why: `${label(p)} leaves ${t.name}: queries stop reading it, and its parts stay on disk under detached/ until attached again or dropped.`, steps: [{ title: `Detach ${label(p)}`, sql: `ALTER TABLE ${tn} DETACH ${pid(p)};` }] },
  })
  out.push({
    key: 'drop', label: 'Drop', hint: 'no copy kept', danger: true,
    plan: { destructive: true, why: `${label(p)} and its ${p.rows ? `${p.rows.toLocaleString()} ` : ''}rows go, and nothing keeps a copy. Detach it instead to keep it on disk.`, steps: [{ title: `Drop ${label(p)}`, sql: `ALTER TABLE ${tn} DROP ${pid(p)};` }] },
  })
  return out
}

// ---- Splitting ----

/** The expression a spec splits by: a month of a date, a range of numbers, or what was typed. */
export function chExpression(s: PtSpec): string {
  if (s.method === 'expression' && s.expression?.trim()) return s.expression.trim()
  const c = chIdent(s.column)
  const k = valueKind(s.columnType)
  if (k === 'date' || k === 'time') return s.unit === 'day' ? `toYYYYMMDD(${c})` : s.unit === 'week' ? `toMonday(${c})` : s.unit === 'year' ? `toYear(${c})` : `toYYYYMM(${c})`
  if (k === 'number') return `intDiv(${c}, ${Math.max(1, Math.floor(s.step))})`
  return c
}

/** An ENGINE clause with its PARTITION BY replaced or added: before ORDER BY or PRIMARY KEY, else at the end. */
export function withPartitionBy(engineFull: string, expr: string): string {
  const clause = /\s+(PARTITION BY|PRIMARY KEY|ORDER BY|SAMPLE BY|TTL|SETTINGS)\s/g
  const cut: { at: number; word: string }[] = []
  for (let m = clause.exec(engineFull); m; m = clause.exec(engineFull)) cut.push({ at: m.index, word: m[1]! })
  let s = engineFull
  const pb = cut.findIndex((c) => c.word === 'PARTITION BY')
  if (pb >= 0) {
    const end = cut[pb + 1]?.at ?? s.length
    s = s.slice(0, cut[pb]!.at) + s.slice(end)
  }
  const next = /\s+(PRIMARY KEY|ORDER BY|SAMPLE BY|TTL|SETTINGS)\s/.exec(s)
  return next ? `${s.slice(0, next.index)} PARTITION BY ${expr}${s.slice(next.index)}` : `${s} PARTITION BY ${expr}`
}

interface ChExtra { readers: string[]; rows: number; bytes: number; exchange: boolean }

export async function readChFacts(collect: Collected, t: PtTable): Promise<PtFacts> {
  const name = chString(t.name)
  const cols = await must(collect, `SELECT name, type, default_kind FROM system.columns WHERE database = currentDatabase() AND table = ${name} ORDER BY position`, 'Could not read the columns')
  const deps = (await may(collect, `SELECT arrayStringConcat(dependencies_table, ',') FROM system.tables WHERE database = currentDatabase() AND name = ${name}`, 1))?.[0]?.[0] ?? ''
  const near = (await may(collect, `SELECT name FROM system.tables WHERE database = currentDatabase() AND name IN (${chString(`${t.name}__partitioned`)}, ${chString(`${t.name}__unpartitioned`)})`, 2)) ?? []
  const engine = (await may(collect, 'SELECT engine FROM system.databases WHERE name = currentDatabase()', 1))?.[0]?.[0] ?? ''
  return chFacts(t, cols, deps, near.map((r) => r[0] ?? ''), engine)
}

/** The facts of one table; near is which of its copy's two names are taken, dbEngine the database's engine. */
export function chFacts(t: PtTable, cols: Row[], deps: string, near: string[] = [], dbEngine = 'Atomic'): PtFacts {
  const refusals: string[] = [], warnings: string[] = []
  if (t.cannot) refusals.push(t.cannot)
  const readers = deps.split(',').filter(Boolean)
  if (near.includes(`${t.name}__partitioned`)) refusals.push(`${t.name}__partitioned is left from an earlier try that did not finish, and may hold part of a copy. Drop it first; ${t.name} itself was not changed.`)
  if (near.includes(`${t.name}__unpartitioned`)) refusals.push(`${t.name}__unpartitioned already exists, from an earlier split. Drop or rename it first, so the table as it is now has a name to keep.`)
  if (readers.length) refusals.push(`${readers.join(', ')} ${readers.length === 1 ? 'reads' : 'read'} the rows inserted into ${t.name}, and would go on reading the old table. Recreate ${readers.length === 1 ? 'it' : 'them'} after splitting, in a query tab.`)
  if ((t.bytes ?? 0) >= BIG_COPY) warnings.push(`It holds ${sizePhrase(t)}. The copy needs about ${bytes(t.bytes!)} of free disk again and reads the whole table.`)
  warnings.push(`Rows inserted into ${t.name} while it copies make the counts differ, and nothing is swapped: pause the writers first, or run it again.`)
  return {
    columns: cols.filter((r) => r[2] !== 'MATERIALIZED' && r[2] !== 'ALIAS' && r[2] !== 'EPHEMERAL').map((r) => ({ name: r[0] ?? '', type: r[1] ?? '', notNull: !/^Nullable/.test(r[1] ?? '') })),
    refusals, warnings, extra: { readers, rows: t.rows ?? 0, bytes: t.bytes ?? 0, exchange: /^(Atomic|Replicated)$/.test(dbEngine) } satisfies ChExtra,
  }
}

/** The most partitions a copy may make; finer is refused before anything is created. */
export const CH_MAX_PARTITIONS = 1000

function methodProblem(m: PtMethod, type: string): string {
  if (m === 'expression') return ''
  const k = valueKind(type.replace(/^(Nullable|LowCardinality)\((.*)\)$/, '$2'))
  if (m === 'range' && k !== 'date' && k !== 'time' && k !== 'number') return `Ranges are laid out by date or number; ${type} is neither. Give an expression instead.`
  return ''
}

function specProblemCh(s: PtSpec): string {
  if (s.method === 'expression') return s.expression?.trim() ? '' : 'Give the expression to split by.'
  if (!s.column) return 'Pick the column to split by.'
  return methodProblem(s.method, s.columnType ?? '')
}

function convert(t: PtTable, s: PtSpec, f: PtFacts): Plan {
  if (f.refusals.length) return refuse(f.refusals.join(' '), f.warnings)
  const problem = specProblemCh(s)
  if (problem) return refuse(problem, f.warnings)
  const expr = chExpression(s)
  const tn = chIdent(t.name)
  const nu = chIdent(`${t.name}__partitioned`)
  const old = chIdent(`${t.name}__unpartitioned`)
  return {
    why: `${t.name} keeps its name and rows; the table as it is now stays beside it as ${t.name}__unpartitioned until you drop it. ${t.name} is not touched until the copy is complete and its count matches. If anything stops it first (a failure, the time limit, the server going away), ${t.name} is as it was and ${t.name}__partitioned holds a partial copy to drop.`,
    steps: [
      { title: `Check it makes at most ${CH_MAX_PARTITIONS} partitions`, sql: `SELECT throwIf(uniq(${expr}) > ${CH_MAX_PARTITIONS}, 'PARTITION BY ${expr.replace(/'/g, '')} would make more than ${CH_MAX_PARTITIONS} partitions: pick a coarser one') FROM ${tn};` },
      { title: `Create ${t.name}__partitioned like ${t.name}, split by ${expr}`, sql: `CREATE TABLE ${nu} AS ${tn} ENGINE = ${withPartitionBy(t.engineFull ?? 'MergeTree ORDER BY tuple()', expr)};` },
      { title: `Copy every row${t.rows ? `, about ${t.rows.toLocaleString()}` : ''}`, sql: `INSERT INTO ${nu} SELECT * FROM ${tn} SETTINGS max_partitions_per_insert_block = ${CH_MAX_PARTITIONS};` },
      { title: 'Stop unless both hold the same number of rows', sql: `SELECT throwIf((SELECT count() FROM ${tn}) != (SELECT count() FROM ${nu}), 'rows changed during the copy: nothing was renamed');` },
      ...((f.extra as ChExtra | undefined)?.exchange !== false
        ? [
          // EXCHANGE is atomic: readers see the old table or the new one, never neither.
          { title: `Swap ${t.name} and the copy in one atomic step`, sql: `EXCHANGE TABLES ${tn} AND ${nu};` },
          { title: `Name the old table ${t.name}__unpartitioned`, sql: `RENAME TABLE ${nu} TO ${old};` },
        ]
        : [{ title: 'Swap the names', sql: `RENAME TABLE ${tn} TO ${old}, ${nu} TO ${tn};` }]),
    ],
    warnings: f.warnings,
  }
}

function create(_schema: string | undefined, name: string, columns: string[], s: PtSpec, extra?: { orderBy?: string }): Plan {
  const problem = specProblemCh(s)
  if (problem) return refuse(problem)
  if (!name.trim()) return refuse('Name the table.')
  if (!columns.length) return refuse('Add its columns, one a line: a name and a type.')
  const order = extra?.orderBy?.trim() || 'tuple()'
  return {
    steps: [{
      title: `Create ${name.trim()}, split by ${chExpression(s)}`,
      sql: `CREATE TABLE ${chIdent(name.trim())} (\n  ${columns.join(',\n  ')}\n) ENGINE = MergeTree\nPARTITION BY ${chExpression(s)}\nORDER BY ${order.startsWith('(') || order === 'tuple()' ? order : `(${order})`};`,
    }],
    warnings: order === 'tuple()' ? ['With no ORDER BY, rows are stored as they arrive and every query reads the whole partition. Order by what queries filter on.'] : [],
  }
}

export const chPtDialect: PtDialect = {
  engine: 'clickhouse',
  catchWord: 'partition',
  names: false,
  orderBy: true,
  methods: [
    { value: 'range', label: 'By date or number', hint: 'A partition a month (toYYYYMM), a day, a year, or a range of numbers. A month suits most tables: a partition is for dropping old data whole.' },
    { value: 'expression', label: 'Expression', hint: 'Any expression of the columns, such as (tenant, toYYYYMM(day)). Keep the number of partitions under a thousand.' },
  ],
  partitionActions,
  tableActions: () => [],
  readFacts: readChFacts,
  convert, create, methodProblem,
}
