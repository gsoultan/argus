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
  /** A note that asks for an index: its columns, to start the New index form from. */
  create?: { columns: string[]; include?: string[] }
  /** The short word on the index's row: "never read in 41 days". */
  badge?: string
  /** For a never-read index: what was checked before calling it safe to drop. */
  checks?: IxCheck[]
  /** The one-line answer the checks add up to. */
  verdict?: { safe: boolean; text: string }
}

/** One thing checked about an index: fine, worth a look, or just so. */
export interface IxCheck { tone: 'ok' | 'warn' | 'info'; text: string }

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
        title: `${i.name} was never read`, badge: `never read in ${days(countingS!)}`,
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

/*
Why a never-read index may still be needed, checked before the page calls it
safe to drop. A read counter only says no query here used it while it was
counting; each check below is a way that can be true and the index still
matter. Each engine passes what it knows; a check with no facts is left out
rather than guessed.
*/
export interface UnusedFacts {
  /** Seconds the reads were counted over; undefined when the engine does not say. */
  countingS?: number
  /** Words for an unknown counting window: "since SQL Server started". */
  countedSince?: string
  /** Servers that read a copy of this one and count their reads there. */
  replicas?: number
  replicaWord?: string
  /** This server is itself a copy: its counts are only its own reads. */
  isReplica?: boolean
  /** Every foreign key, by table key, with its columns in order. */
  foreignKeys?: { table: string; name: string; columns: string[] }[]
  /** The engine refuses to drop an index a foreign key needs (MySQL). */
  fkRefuses?: boolean
  /** Recorded statements, most called first. */
  statements?: { text: string; calls: number }[]
}

const PLAIN = /^[A-Za-z_][\w$]*$/
const bare = (c: string) => c.replace(/^[`"[]|[`"\]]$/g, '')

/** An index whose leading columns are the foreign key's, and no other index that serves it. */
function fkNeeding(t: IxTable, i: Ix, f: UnusedFacts): { name: string; columns: string[] } | undefined {
  const key = (x: Ix) => keyCols(x).map((c) => bare(c.name).toLowerCase())
  const serves = (x: Ix, cols: string[]) => { const k = key(x); return cols.length <= k.length && cols.every((c, n) => k[n] === c.toLowerCase()) }
  for (const fk of f.foreignKeys ?? []) {
    if (fk.table !== t.key && fk.table !== t.name) continue
    const cols = fk.columns.map(bare)
    if (!serves(i, cols)) continue
    if (!t.indexes.some((o) => o !== i && !o.disabled && !o.invalid && !o.where && serves(o, cols))) return { name: fk.name, columns: cols }
  }
  return undefined
}

/** Recorded statements that name both the table and the index's first column. */
function statementsOn(t: IxTable, i: Ix, f: UnusedFacts): { text: string; calls: number }[] | undefined {
  if (!f.statements) return undefined
  const first = bare(keyCols(i)[0]?.name ?? '')
  if (!PLAIN.test(first)) return undefined
  const word = (w: string) => new RegExp(`(^|[^\\w$])${w.replace(/\$/g, '\\$')}($|[^\\w$])`, 'i')
  const tw = word(t.name), cw = word(first)
  return f.statements.filter((s) => tw.test(s.text) && cw.test(s.text))
}

export function unusedChecks(t: IxTable, i: Ix, f: UnusedFacts, sql?: string): { checks: IxCheck[]; verdict: { safe: boolean; text: string } } {
  const checks: IxCheck[] = []
  const s = f.countingS
  if (s === undefined) checks.push({ tone: 'warn', text: `Reads are counted ${f.countedSince ?? 'since the server started'}, and when that was is not known here. A short window can miss a monthly job.` })
  else if (s >= 30 * 86400) checks.push({ tone: 'ok', text: `Reads were counted over ${days(s)}, long enough to see a job that runs once a month.` })
  else checks.push({ tone: 'warn', text: `Reads were counted over only ${days(s)}. A job that runs monthly or at quarter end may not have run yet.` })

  const cost = [i.bytes ? `takes ${bytes(i.bytes)}` : '', i.writes ? `was updated by ${count(i.writes)} writes` : ''].filter(Boolean)
  if (cost.length) checks.push({ tone: 'info', text: `What it costs: it ${cost.join(' and ')}${i.writes ? '' : ', and every insert, and every update of its columns, updates it'}.` })

  if (f.foreignKeys) {
    const fk = fkNeeding(t, i, f)
    if (fk) checks.push({ tone: 'warn', text: f.fkRefuses
      ? `Foreign key ${fk.name} (${fk.columns.join(', ')}) needs it, and the server will refuse the drop until another index leads with those columns.`
      : `Foreign key ${fk.name} (${fk.columns.join(', ')}) relies on it. It went unread because no row it points at was deleted or changed; when one is, the check reads this whole table without it.` })
    else checks.push({ tone: 'ok', text: 'No foreign key relies on it.' })
  }

  const st = statementsOn(t, i, f)
  if (st) {
    const first = bare(keyCols(i)[0]!.name)
    if (!st.length) checks.push({ tone: 'ok', text: `No recorded statement filters on ${first}, so nothing is even asking for it.` })
    else checks.push({ tone: 'info', text: `${count(st.length)} recorded ${st.length === 1 ? 'statement uses' : 'statements use'} ${first} on ${t.name} and chose another index or a scan, so dropping it leaves their plans as they are. Most called: ${st[0]!.text.replace(/\s+/g, ' ').slice(0, 120)}` })
  }

  if (f.isReplica) checks.push({ tone: 'warn', text: 'This server is a copy of another one: these counts are only its own reads. Check the primary, where the drop would be run.' })
  else if (f.replicas !== undefined && f.replicas > 0) checks.push({ tone: 'warn', text: `${f.replicas} ${f.replicaWord ?? 'replica'}${f.replicas === 1 ? '' : 's'} read a copy of this server and count their reads there, not here. The drop reaches them too, so check each one first.` })
  else if (f.replicas === 0) checks.push({ tone: 'ok', text: `No ${f.replicaWord ?? 'replica'}s read from a copy, so these counts are every read.` })

  if (sql?.startsWith('-- ')) checks.push({ tone: 'ok', text: 'Easy to undo: its definition is kept with the drop, to create it again if something slows down.' })

  const warns = checks.filter((c) => c.tone === 'warn').length
  return {
    checks,
    verdict: warns
      ? { safe: false, text: `Check ${warns === 1 ? 'the point marked' : `the ${warns} points marked`} before dropping it.` }
      : { safe: true, text: 'Looks safe to drop: nothing found that still needs it.' },
  }
}

/** Adds the checks to every never-read note in a report. */
export function explainUnused(r: IxReport, f: UnusedFacts): IxReport {
  const by = new Map(r.tables.map((t) => [t.key, t]))
  return {
    ...r,
    notes: r.notes.map((n) => {
      if (!n.id.startsWith('unused:') || !n.index) return n
      const t = by.get(n.table)
      const i = t?.indexes.find((x) => x.name === n.index)
      return t && i ? { ...n, ...unusedChecks(t, i, { countingS: r.countingS, ...f }, n.sql) } : n
    }),
  }
}
