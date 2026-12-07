/*
The Partitions page's model: every engine's partitioned tables, what each
partition holds, and what wants a look. Pure, so it is tested without a
server.

Each engine has an adapter beside this file (postgres, mysql, mssql,
clickhouse) that reads its catalogs into PtTable values and writes its own
statements. What holds on every engine lives here: a range that is about to
run out, rows that fell into the catch-all partition, too many partitions,
and the date arithmetic that lays out the next ranges. MongoDB, which has no
table partitioning, has its own page (mongo.ts).
*/

import { bytes, count } from '~/lib/pgPerformance'

export type PtEngine = 'postgres' | 'mysql' | 'mssql' | 'clickhouse'

/** How rows are split: by ranges of the key, lists of values, a hash, or (ClickHouse) the value of an expression. */
export type PtMethod = 'range' | 'list' | 'hash' | 'key' | 'expression'

export interface Pt {
  /** The partition's name; on SQL Server its number, on ClickHouse its id. */
  name: string
  /** Its bound as the engine writes it: FOR VALUES FROM … TO …, VALUES LESS THAN (…), the partition value. */
  bound: string
  /** A range's lower bound, as a literal without quotes; undefined when it is open (MINVALUE, the first). */
  from?: string
  /** A range's upper bound; undefined when it is open (MAXVALUE, the last). */
  to?: string
  /** A list partition's values, as written. */
  values?: string[]
  /** The catch-all: Postgres's DEFAULT, MySQL's MAXVALUE, SQL Server's last range. */
  catchAll?: boolean
  rows?: number
  bytes?: number
  /** ClickHouse: active parts in it. */
  parts?: number
  /** SQL Server: its number in the function. */
  number?: number
  /** Postgres: partitioned again itself. */
  sub?: boolean
  /** Where it is stored: a tablespace or filegroup, when not the default. */
  storage?: string
  /** ClickHouse: detached, not read by queries. */
  detached?: boolean
}

export interface PtTable {
  /** How the page names the table: schema.table, or the bare name. */
  key: string
  schema?: string
  name: string
  /** Undefined when the table is not partitioned. */
  method?: PtMethod
  /** The partition key as the engine writes it: created_at, toYYYYMM(day), RANGE COLUMNS(d). */
  keyText?: string
  /** The key's plain columns, when it is plain columns. */
  columns?: string[]
  /** The type of the key's first column, as the engine names it. */
  keyType?: string
  partitions: Pt[]
  rows?: number
  bytes?: number
  /** SQL Server: the partition function and scheme, and whether boundaries belong to the right. */
  fn?: string
  scheme?: string
  rangeRight?: boolean
  /** SQL Server: other tables and indexes on the same partition scheme. */
  sharedWith?: number
  /** SQL Server: indexes not on the table's partition scheme, which stop emptying one partition. */
  unaligned?: string[]
  /** ClickHouse: the table engine, and the whole ENGINE clause. */
  engine?: string
  engineFull?: string
  /** Why this table cannot be partitioned from here, in a sentence. */
  cannot?: string
  /** Postgres: a partition of another table, not a table of its own. */
  partitionOf?: string
}

export type PtSeverity = 'medium' | 'low' | 'info'

/** What the page offers to fix a note. */
export type PtFix = 'add-next' | 'add-catch-all' | 'partition'

export interface PtNote {
  id: string
  table: string
  partition?: string
  severity: PtSeverity
  title: string
  why: string
  fix?: PtFix
  /** For a table worth splitting: how, to start the form from. */
  spec?: Partial<PtSpec>
  /** The numbers the note rests on, one a line. */
  evidence?: string[]
}

export interface PtReport {
  engine: PtEngine
  tables: PtTable[]
  notes: PtNote[]
  /** The server's major version, where it changes what is offered. */
  version?: number
  /** MariaDB rather than MySQL. */
  mariadb?: boolean
  truncated?: boolean
}

/** One statement of a change, with what it does. */
export interface Step { title: string; sql: string }

/**
 * A change as the page shows it before it runs: its statements, what
 * undoes it when a step fails part way, and anything that stops it.
 */
export interface Plan {
  steps: Step[]
  /** Run after a failure at any step: the ROLLBACK of a transaction the steps opened. */
  undo?: string[]
  /** It removes rows, so the person types a name first and each guarded step is answered for them. */
  destructive?: boolean
  /** Why it cannot run; the steps are then empty. */
  refusal?: string
  /** What the person should know before running it. */
  warnings?: string[]
  /** One line on what happens, above the steps. */
  why?: string
}

export const refuse = (refusal: string, warnings?: string[]): Plan => ({ steps: [], refusal, ...(warnings?.length ? { warnings } : {}) })

// ---- Dates ----

export type Unit = 'day' | 'week' | 'month' | 'year'

/** A bound's date part and whatever follows it (a time, an offset), kept as written. */
export function splitDate(v: string): { y: number; m: number; d: number; rest: string } | null {
  const x = /^(\d{4})-(\d{2})-(\d{2})(.*)$/.exec(v.trim())
  if (!x) return null
  return { y: Number(x[1]), m: Number(x[2]), d: Number(x[3]), rest: x[4] ?? '' }
}

const pad = (n: number, w = 2) => String(n).padStart(w, '0')

/** The date n units after the given one, in the same written form. */
export function addUnit(v: string, unit: Unit, n = 1): string {
  const p = splitDate(v)
  if (!p) return v
  const dt = new Date(Date.UTC(p.y, p.m - 1, p.d))
  if (unit === 'day') dt.setUTCDate(dt.getUTCDate() + n)
  else if (unit === 'week') dt.setUTCDate(dt.getUTCDate() + 7 * n)
  else if (unit === 'month') dt.setUTCMonth(dt.getUTCMonth() + n)
  else dt.setUTCFullYear(dt.getUTCFullYear() + n)
  return `${dt.getUTCFullYear()}-${pad(dt.getUTCMonth() + 1)}-${pad(dt.getUTCDate())}${p.rest}`
}

/** The start of the unit a date falls in: the first of its month, its Monday, 1 January. */
export function startOf(v: string, unit: Unit): string {
  const p = splitDate(v)
  if (!p) return v
  if (unit === 'year') return `${p.y}-01-01${p.rest}`
  if (unit === 'month') return `${p.y}-${pad(p.m)}-01${p.rest}`
  if (unit === 'week') {
    const dt = new Date(Date.UTC(p.y, p.m - 1, p.d))
    const back = (dt.getUTCDay() + 6) % 7
    return addUnit(`${p.y}-${pad(p.m)}-${pad(p.d)}${p.rest}`, 'day', -back)
  }
  return v
}

/** A short name for the range that starts at a date: 2024, 2024_03, 2024_03_15. */
export function rangeSuffix(from: string, unit: Unit): string {
  const p = splitDate(from)
  if (!p) return from.replace(/\W+/g, '_')
  if (unit === 'year') return `${p.y}`
  if (unit === 'month') return `${p.y}_${pad(p.m)}`
  return `${p.y}_${pad(p.m)}_${pad(p.d)}`
}

export interface Range { from: string; to: string; suffix: string }

/** n ranges of one unit each, starting at from; numbers step by step instead. */
export function ranges(from: string, n: number, unit: Unit | 'number', step = 1): Range[] {
  const out: Range[] = []
  let at = from
  for (let i = 0; i < Math.min(Math.max(n, 0), 500); i++) {
    if (unit === 'number') {
      const a = Number(at)
      const b = a + step
      out.push({ from: String(a), to: String(b), suffix: String(a).replace('-', 'm') })
      at = String(b)
    } else {
      const to = addUnit(at, unit)
      out.push({ from: at, to, suffix: rangeSuffix(at, unit) })
      at = to
    }
  }
  return out
}

/** Today as YYYY-MM-DD, in UTC; passed in by tests. */
export const today = (now = new Date()) => `${now.getUTCFullYear()}-${pad(now.getUTCMonth() + 1)}-${pad(now.getUTCDate())}`

/** The kind of value a column type holds, for laying out ranges. */
export function valueKind(type: string | undefined): 'date' | 'time' | 'number' | 'text' | 'other' {
  const t = (type ?? '').toLowerCase()
  if (/^date$/.test(t) || t === 'date32') return 'date'
  if (/time|date/.test(t)) return 'time'
  if (/int|numeric|decimal|serial|float|double|real|number|money/.test(t)) return 'number'
  if (/char|text|string|enum|uuid/.test(t)) return 'text'
  return 'other'
}

/** The unit a run of ranges steps by, read from its first two: a day, a week, a month, a year. */
export function stepOf(t: PtTable): Unit | 'number' | undefined {
  const r = t.partitions.filter((p) => p.from !== undefined && p.to !== undefined)
  const last = r[r.length - 1]
  if (!last) return undefined
  const a = splitDate(last.from!), b = splitDate(last.to!)
  if (!a || !b) {
    return Number.isFinite(Number(last.from)) && Number.isFinite(Number(last.to)) ? 'number' : undefined
  }
  for (const u of ['day', 'week', 'month', 'year'] as Unit[]) if (addUnit(last.from!, u) === last.to) return u
  return undefined
}

/** The last range's upper bound: where the next one starts. */
export function lastUpper(t: PtTable): string | undefined {
  const r = t.partitions.filter((p) => p.to !== undefined && !p.catchAll)
  return r.length ? r.reduce((a, p) => (cmpBound(p.to!, a) > 0 ? p.to! : a), r[0]!.to!) : undefined
}

/** Compares two bounds: dates by their text, numbers as numbers. */
export function cmpBound(a: string, b: string): number {
  const x = Number(a), y = Number(b)
  if (a.trim() !== '' && b.trim() !== '' && Number.isFinite(x) && Number.isFinite(y)) return x - y
  return a < b ? -1 : a > b ? 1 : 0
}

/** The catch-all partition: DEFAULT, MAXVALUE, or the open last range. */
export const catchAll = (t: PtTable) => t.partitions.find((p) => p.catchAll)

// ---- Notes ----

const DAY = 86400_000

/** What wants a look on each partitioned table, the same on every engine. */
export function commonNotes(tables: PtTable[], now = new Date(), catchWord = 'default partition'): PtNote[] {
  const out: PtNote[] = []
  for (const t of tables) {
    if (!t.method || t.method === 'expression') continue
    const c = catchAll(t)
    if (t.method === 'range') {
      const up = lastUpper(t)
      const d = up ? splitDate(up) : null
      if (d && !c) {
        const left = Math.floor((Date.UTC(d.y, d.m - 1, d.d) - Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate())) / DAY)
        if (left <= 14) {
          out.push({
            id: `runs-out:${t.key}`, table: t.key, severity: 'medium', fix: 'add-next',
            title: left <= 0 ? `${t.name} has no partition for today` : `${t.name}’s last partition ends in ${left} ${left === 1 ? 'day' : 'days'}`,
            why: left <= 0
              ? `Its ranges end at ${up}, and it has no ${catchWord}: every insert from then on is refused. Add the next partitions.`
              : `Its ranges end at ${up}, and it has no ${catchWord}, so inserts after that are refused. Add the next partitions now.`,
          })
        }
      } else if (d && c && (c.rows ?? 0) > 0) {
        out.push({
          id: `caught:${t.key}`, table: t.key, partition: c.name, severity: 'low', fix: 'add-next',
          title: `${count(c.rows!)} rows are in the ${catchWord}`,
          why: `They fall outside every range. Queries on them read the whole ${catchWord}, and dropping an old range cannot remove them.`,
        })
      } else if (!c && !d) {
        out.push({
          id: `no-catch:${t.key}`, table: t.key, severity: 'info', fix: 'add-catch-all',
          title: `Rows outside every range are refused`,
          why: `${t.name} has no ${catchWord}. That is often what you want; add one if an insert should never fail on its key.`,
        })
      }
    }
    if (t.method === 'list' && !c) {
      out.push({
        id: `no-catch:${t.key}`, table: t.key, severity: 'info', fix: 'add-catch-all',
        title: 'A value in no list is refused',
        why: `${t.name} has no ${catchWord}, so an insert with a new value fails until a partition lists it.`,
      })
    }
  }
  return out
}

/** Too many partitions: planning, opening files and merges all slow down. */
export function manyNotes(tables: PtTable[], limit: number, why: string): PtNote[] {
  return tables.filter((t) => t.partitions.length > limit).map((t) => ({
    id: `many:${t.key}`, table: t.key, severity: 'low' as const,
    title: `${count(t.partitions.length)} partitions`,
    why: `${why} Coarser ranges, or dropping old ones, keep it fast.`,
  }))
}

const ORDER: Record<PtSeverity, number> = { medium: 0, low: 1, info: 2 }
export function sortNotes(n: PtNote[]): PtNote[] {
  return [...n].sort((a, b) => ORDER[a.severity] - ORDER[b.severity] || a.id.localeCompare(b.id))
}

/** The one line under a table's name in the list. */
export function tableLine(t: PtTable): string {
  const parts: string[] = []
  if (t.method) parts.push(`${t.partitions.length} ${t.partitions.length === 1 ? 'partition' : 'partitions'} by ${METHOD_WORD[t.method]}`)
  else parts.push(t.partitionOf ? `partition of ${t.partitionOf}` : 'not partitioned')
  if (t.bytes !== undefined) parts.push(bytes(t.bytes))
  if (t.rows !== undefined && t.rows >= 0) parts.push(`${count(t.rows)} rows`)
  return parts.join(' · ')
}

export const METHOD_WORD: Record<PtMethod, string> = { range: 'range', list: 'list', hash: 'hash', key: 'key', expression: 'value' }

/** A partitioned table's own rows and size: the sum of its partitions, when each is known. */
export function totals(t: PtTable): { rows?: number; bytes?: number } {
  const live = t.partitions.filter((p) => !p.detached)
  const sum = (f: (p: Pt) => number | undefined) => (live.length && live.every((p) => f(p) !== undefined) ? live.reduce((a, p) => a + f(p)!, 0) : undefined)
  return { rows: sum((p) => p.rows), bytes: sum((p) => p.bytes) }
}

// ---- What a change is asked for with ----

/** How to split a table: what the forms fill in and every dialect turns into statements. */
export interface PtSpec {
  method: PtMethod
  /** The key's column; ClickHouse's expression is built from it. */
  column: string
  /** The column's type, as the engine names it. */
  columnType?: string
  // range
  unit: Unit | 'number'
  /** Numbers: the width of each range. */
  step: number
  /** Where the first range starts. */
  from: string
  /** How many ranges. */
  count: number
  /** A partition for rows before the first range. */
  before: boolean
  /** A partition for everything else: DEFAULT, MAXVALUE. */
  after: boolean
  // list
  lists: { name: string; values: string[] }[]
  // hash
  buckets: number
  /** ClickHouse: the partition expression. */
  expression?: string
  /** Postgres: add the key column to a primary key or unique index that lacks it. */
  extendKeys: boolean
}

export function blankSpec(p: Partial<PtSpec> = {}): PtSpec {
  return {
    method: 'range', column: '', unit: 'month', step: 1000000, from: startOf(today(), 'month'), count: 12,
    before: true, after: false, lists: [], buckets: 8, extendKeys: true, ...p,
  }
}

/** "eu: de, fr" lines into list partitions; blank lines and names without values are left out. */
export function parseLists(text: string): { name: string; values: string[] }[] {
  return text.split('\n').map((l) => {
    const i = l.indexOf(':')
    if (i < 0) return null
    const name = l.slice(0, i).trim()
    const values = l.slice(i + 1).split(',').map((v) => v.trim()).filter(Boolean)
    return name && values.length ? { name, values } : null
  }).filter((x): x is { name: string; values: string[] } => x !== null)
}

/** A list value as a literal: numbers bare, anything else quoted. */
export function listLiteral(v: string, quote: (s: string) => string, numeric: boolean): string {
  const s = v.replace(/^'(.*)'$/, '$1')
  if (/^null$/i.test(s)) return 'NULL'
  return numeric && Number.isFinite(Number(s)) && s !== '' ? s : quote(s)
}

/** What goes wrong with a spec before any statement is written, or ''. */
export function specProblem(s: PtSpec): string {
  if (!s.column && s.method !== 'expression') return 'Pick the column to split by.'
  if (s.method === 'range') {
    if (s.unit === 'number') {
      if (!Number.isFinite(Number(s.from)) || s.from.trim() === '') return 'The first range starts at a number.'
      if (!(s.step > 0)) return 'Each range needs a width above zero.'
    } else if (!splitDate(s.from)) return 'The first range starts at a date: YYYY-MM-DD.'
    if (!(s.count >= 1)) return 'Add at least one range.'
    if (s.count > 500) return 'At most 500 ranges at once.'
  }
  if (s.method === 'list' && !s.lists.length) return 'Add at least one list: a name, a colon, then its values.'
  if ((s.method === 'hash' || s.method === 'key') && !(s.buckets >= 2 && s.buckets <= 1024)) return 'Between 2 and 1024 partitions.'
  if (s.method === 'expression' && !s.expression?.trim()) return 'Give the expression to split by.'
  return ''
}

/** Rows and size as one phrase: "12.4M rows, 3.1 GB". */
export function sizePhrase(t: { rows?: number; bytes?: number }): string {
  return [t.rows !== undefined ? `${count(t.rows)} rows` : '', t.bytes !== undefined ? bytes(t.bytes) : ''].filter(Boolean).join(', ')
}

/** A copy of a table this big gets a warning about time, disk and blocked writes. */
export const BIG_COPY = 1024 ** 3

/**
 * A server's refusal as one readable sentence: ClickHouse's code prefix and
 * its "while executing" trail come off, so the page shows what to do.
 */
export function plainError(msg: string): string {
  return msg
    .replace(/^Code: \d+\. DB::Exception: /, '')
    .replace(/: while executing '[\s\S]*$/, '')
    .replace(/\.?\s*\([A-Z_]+\)\s*\(version .*\)\s*$/, '')
    .trim()
}
