/*
The Indexes page's model: every engine's indexes, table by table, and what
wants a look on each table. Pure, so it is tested without a server.

Each engine has an adapter beside this file (postgres, mysql, mssql, mongo)
that turns what the server answered into IxTable values and knows its own
statements. The rules that hold on every engine live here: an index whose
columns lead a longer one, one with the same key as another, one nobody
read. They are worded once so the page reads the same on every engine.
*/

import { bytes, count } from '~/lib/pgPerformance'

export type IxEngine = 'postgres' | 'mysql' | 'mssql' | 'mongodb'

/** One column (or expression, or field) of an index, in key order. */
export interface IxColumn {
  name: string
  /** Descending in the key. */
  desc?: boolean
  /** Carried in the index but not part of its key (INCLUDE). */
  include?: boolean
  /** A MongoDB key kind other than 1/-1: text, 2dsphere, hashed. */
  special?: string
}

export interface Ix {
  name: string
  columns: IxColumn[]
  /** The engine's own word for its kind: btree, gin, nonclustered, … */
  kind?: string
  primary?: boolean
  unique?: boolean
  /** Backs a constraint (primary key, unique, exclusion). */
  constraint?: boolean
  /** Only rows that match: Postgres's WHERE, a filtered or partial index. */
  where?: string
  disabled?: boolean
  hidden?: boolean
  /** Not valid (a failed CREATE INDEX CONCURRENTLY). */
  invalid?: boolean
  ttlS?: number
  sparse?: boolean
  /** Its full definition, when the engine gives one. */
  def?: string
  /** Undefined when the engine did not say (not read at this level). */
  bytes?: number
  reads?: number
  writes?: number
  /** SQL Server: average fragmentation, percent; pages, for the advice. */
  fragmentation?: number
  pages?: number
  lastUsed?: string
}

export interface IxTable {
  /** How the page names the table: schema.table, or the bare name. */
  key: string
  schema?: string
  name: string
  rows?: number
  dataBytes?: number
  /** A SQL Server heap: a table with no clustered index. */
  heap?: boolean
  indexes: Ix[]
}

export type IxSeverity = 'medium' | 'low' | 'info'

/** Something on one table that wants a look. */
export interface IxNote {
  id: string
  table: string
  /** The index it is about, when it is about one. */
  index?: string
  severity: IxSeverity
  title: string
  why: string
  /** A statement that carries out the fix, for a query tab or the command line. */
  sql?: string
}

export interface IxReport {
  engine: IxEngine
  tables: IxTable[]
  notes: IxNote[]
  /** Seconds the reads were counted over, when known. */
  countingS?: number
  /** Where reads and sizes come from, or why they are missing. */
  readsNote?: string
  /** The list was cut at the engine's limit. */
  truncated?: boolean
}

/** Whether an index may be dropped by a rule: never a key or a constraint. */
export function droppable(i: Ix): boolean {
  return !i.primary && !i.unique && !i.constraint
}

const keyOf = (c: IxColumn) => `${c.name.toLowerCase()}${c.desc ? ' desc' : ''}${c.special ? ` ${c.special}` : ''}`
const keyCols = (i: Ix) => i.columns.filter((c) => !c.include)

/** Same key columns in the same order and direction, and the same WHERE. */
export function sameKey(a: Ix, b: Ix): boolean {
  const x = keyCols(a), y = keyCols(b)
  return x.length === y.length && x.every((c, n) => keyOf(c) === keyOf(y[n]!)) && (a.where ?? '') === (b.where ?? '') && (a.kind ?? '') === (b.kind ?? '')
}

/** a's key is a strict prefix of b's: b serves every lookup a does. */
export function leads(a: Ix, b: Ix): boolean {
  const x = keyCols(a), y = keyCols(b)
  return x.length > 0 && x.length < y.length && x.every((c, n) => keyOf(c) === keyOf(y[n]!))
    && !b.where && (a.kind ?? '') === (b.kind ?? '') && !b.disabled && !b.hidden && !b.invalid
}

/** Which index another one makes needless, and why: same key, or a shorter lead. */
export function redundant(t: IxTable): Map<Ix, { by: Ix; same: boolean }> {
  const out = new Map<Ix, { by: Ix; same: boolean }>()
  for (const i of t.indexes) {
    if (!droppable(i) || i.disabled || i.invalid || i.ttlS !== undefined) continue
    const same = t.indexes.find((o) => o !== i && sameKey(i, o) && !out.has(o) && (!droppable(o) || (o.reads ?? 0) >= (i.reads ?? 0)))
    if (same) { out.set(i, { by: same, same: true }); continue }
    const longer = t.indexes.find((o) => o !== i && leads(i, o))
    if (longer) out.set(i, { by: longer, same: false })
  }
  return out
}

export const columnsText = (i: Ix) => keyCols(i).map((c) => `${c.name}${c.desc ? ' DESC' : ''}`).join(', ')

/** What a statement builder needs to drop or hide an index. */
export interface IxStatements {
  drop: (t: IxTable, i: Ix) => string
}

/** The rules every engine shares: redundant and unused indexes. */
export function commonNotes(tables: IxTable[], s: IxStatements, countingS?: number): IxNote[] {
  const out: IxNote[] = []
  const longEnough = countingS !== undefined && countingS >= 7 * 86400
  for (const t of tables) {
    const red = redundant(t)
    for (const [i, { by, same }] of red) {
      out.push({
        id: `${same ? 'dup' : 'covered'}:${t.key}:${i.name}`, table: t.key, index: i.name, severity: same ? 'medium' : 'low',
        title: same ? `${i.name} is the same as ${by.name}` : `${i.name} is covered by ${by.name}`,
        why: same
          ? `Both index (${columnsText(i)}). Every write updates both and both take memory, but queries need only one.${i.bytes ? ` Dropping it saves ${bytes(i.bytes)}.` : ''}`
          : `(${columnsText(i)}) leads (${columnsText(by)}), so queries can use the longer one. Every write still updates both.${i.bytes ? ` Dropping it saves ${bytes(i.bytes)}.` : ''}`,
        sql: s.drop(t, i),
      })
    }
    if (!longEnough) continue
    for (const i of t.indexes) {
      if (!droppable(i) || red.has(i) || i.reads !== 0 || i.disabled || i.hidden || i.invalid) continue
      if (i.writes === 0) continue
      out.push({
        id: `unused:${t.key}:${i.name}`, table: t.key, index: i.name, severity: (i.bytes ?? 0) >= 1024 ** 3 ? 'medium' : 'low',
        title: `${i.name} was never read`,
        why: `No query used it in ${days(countingS!)}${i.writes ? `, while ${count(i.writes)} writes kept it up to date` : ''}.${i.bytes ? ` It takes ${bytes(i.bytes)}.` : ''} Check that no monthly job or replica needs it before dropping it.`,
        sql: s.drop(t, i),
      })
    }
  }
  return out
}

export function days(sec: number): string {
  const d = Math.floor(sec / 86400)
  if (d >= 2) return `${d} days`
  const h = Math.max(1, Math.round(sec / 3600))
  return h === 1 ? '1 hour' : `${h} hours`
}

/** Notes first by table, then medium before low before info. */
const ORDER: Record<IxSeverity, number> = { medium: 0, low: 1, info: 2 }
export function sortNotes(n: IxNote[]): IxNote[] {
  return [...n].sort((a, b) => ORDER[a.severity] - ORDER[b.severity] || a.id.localeCompare(b.id))
}

/** Total bytes of a table's indexes, when every one is known. */
export function indexBytes(t: IxTable): number | undefined {
  let sum = 0
  for (const i of t.indexes) {
    if (i.bytes === undefined) return undefined
    sum += i.bytes
  }
  return sum
}

/** The one-line summary under a table's name in the list. */
export function tableLine(t: IxTable, rowWord = 'rows'): string {
  const n = t.indexes.length
  const parts = [t.heap && n === 0 ? 'no indexes' : `${n} ${n === 1 ? 'index' : 'indexes'}`]
  const b = indexBytes(t)
  if (b !== undefined && n) parts.push(bytes(b))
  if (t.rows !== undefined && t.rows >= 0) parts.push(`${count(t.rows)} ${rowWord}`)
  return parts.join(' · ')
}

/** Where to open the page: a table, and an index on it to point at. */
export interface IxFocus { table: string; index?: string }
