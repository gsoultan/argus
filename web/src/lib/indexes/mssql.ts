/*
SQL Server's indexes for the Indexes page, from the agent's ms.indexes read
(internal/agent/mssql_dba.go), run as the admin login at DBA only, as the
old Indexes & statistics panel did. The fragmentation advice and the
statistics' staleness rule are the ones that panel used.
*/

import { commonNotes, explainUnused, sortNotes, type Ix, type IxNote, type IxReport, type IxTable } from '~/lib/indexes/model'
import { count } from '~/lib/pgPerformance'

export interface MSIndexRow {
  schema: string; table: string; name?: string; type: string; primary?: boolean; unique?: boolean; disabled?: boolean
  pages: number; fragmentation: number; seeks: number; scans: number; lookups: number; updates: number; lastUsed?: string
  keys?: string[]
}
export interface MSStatistic { schema: string; table: string; name: string; auto?: boolean; lastUpdated?: string; rows: number; sampled: number; modified: number }
export interface MSMissing { schema: string; table: string; equality?: string; range?: string; include?: string; seeks: number; impact: number; create: string }
export interface MSIndexes { indexes: MSIndexRow[]; statistics: MSStatistic[]; missing: MSMissing[]; truncated?: boolean }

/** What to do about an index, by the usual rule: reorganize from 5%, rebuild from 30%, and only past 1,000 pages. */
export function indexAdvice(x: { name?: string; disabled?: boolean; pages?: number; fragmentation?: number }): 'rebuild' | 'reorganize' | '' {
  if (!x.name || x.disabled || (x.pages ?? 0) < 1000) return ''
  if ((x.fragmentation ?? 0) >= 30) return 'rebuild'
  if ((x.fragmentation ?? 0) >= 5) return 'reorganize'
  return ''
}

/** A statistic is stale when a fifth of its rows (and at least 500) changed since it was updated. */
export const staleStatistic = (x: MSStatistic) => x.rows > 0 && x.modified > Math.max(500, x.rows * 0.2)

const bracket = (s: string) => `[${s.replace(/]/g, ']]')}]`

export function msTables(d: MSIndexes): IxTable[] {
  const by = new Map<string, IxTable>()
  for (const r of d.indexes) {
    const key = `${r.schema}.${r.table}`
    let t = by.get(key)
    if (!t) { t = { key, schema: r.schema, name: r.table, indexes: [] }; by.set(key, t) }
    if (!r.name) { t.heap = true; t.dataBytes = r.pages * 8192; continue }
    if (r.type === 'clustered') t.dataBytes = r.pages * 8192
    const ix: Ix = {
      name: r.name, kind: r.type, primary: r.primary, unique: r.unique, disabled: r.disabled,
      columns: (r.keys ?? []).map((name) => ({ name })),
      bytes: r.pages * 8192, pages: r.pages, fragmentation: r.fragmentation,
      reads: r.seeks + r.scans + r.lookups, writes: r.updates, lastUsed: r.lastUsed,
    }
    t.indexes.push(ix)
  }
  for (const s of d.statistics) {
    const key = `${s.schema}.${s.table}`
    const t = by.get(key)
    if (t && t.rows === undefined) t.rows = s.rows
  }
  return [...by.values()].sort((a, b) => a.key.localeCompare(b.key))
}

export const msDrop = (t: IxTable, i: Ix) => `DROP INDEX ${bracket(i.name)} ON ${bracket(t.schema ?? 'dbo')}.${bracket(t.name)};`

/** "[a], [b]" as its names. */
export const splitBracketed = (s: string) => (s.match(/\[(?:[^\]]|\]\])*\]|[^,\s][^,]*/g) ?? []).map((x) => x.trim().replace(/^\[|\]$/g, '').replace(/\]\]/g, ']'))

export function msNotes(d: MSIndexes, tables: IxTable[]): IxNote[] {
  const out: IxNote[] = []
  for (const t of tables) for (const i of t.indexes) {
    const a = indexAdvice(i)
    if (!a) continue
    out.push({
      id: `frag:${t.key}:${i.name}`, table: t.key, index: i.name, severity: a === 'rebuild' ? 'medium' : 'low',
      title: `${i.name} is ${Math.round(i.fragmentation ?? 0)}% fragmented`,
      why: a === 'rebuild'
        ? 'Past 30%, scans read pages out of order and the index takes more pages than it needs. Rebuild it; online keeps the table usable on Enterprise and Developer.'
        : 'Between 5% and 30%, reorganizing puts pages back in order in place, and can be stopped without losing what was done.',
    })
  }
  for (const m of d.missing) {
    const table = `${m.schema}.${m.table}`
    const cols = [m.equality, m.range].filter(Boolean).join(', ')
    out.push({
      id: `missing:${table}:${cols}`, table, severity: m.seeks * m.impact >= 100_000 ? 'medium' : 'info',
      title: `SQL Server asked for an index on (${cols})${m.include ? ` including ${m.include}` : ''}`,
      why: `Wanted ${count(m.seeks)} times since SQL Server started; it estimates those queries ${Math.round(m.impact)}% cheaper. Weigh it against the write every index costs.`,
      sql: m.create,
      create: { columns: splitBracketed(cols), ...(m.include ? { include: splitBracketed(m.include) } : {}) },
    })
  }
  return out
}

export function analyzeMsIndexes(d: MSIndexes): IxReport {
  const ts = msTables(d)
  // Usage counts run since SQL Server started; ms.indexes does not report when
  // that was, so "never read" is judged as the old panel did: written to, never read.
  const unused: IxNote[] = []
  for (const t of ts) for (const i of t.indexes) {
    if (i.primary || i.unique || i.disabled || i.reads !== 0 || !i.writes) continue
    unused.push({
      id: `unused:${t.key}:${i.name}`, table: t.key, index: i.name, severity: 'low', title: `${i.name} was never read`, badge: 'written, never read',
      why: `${count(i.writes)} writes kept it up to date since SQL Server started, and no query read it. Check that no monthly job needs it before dropping it.`,
      sql: msDrop(t, i),
    })
  }
  const common = commonNotes(ts, { drop: msDrop })
  const covered = new Set(common.map((x) => `${x.table}:${x.index}`))
  return explainUnused({
    engine: 'mssql', tables: ts, truncated: d.truncated,
    notes: sortNotes([...msNotes(d, ts), ...common, ...unused.filter((x) => !covered.has(`${x.table}:${x.index}`))]),
    readsNote: 'Reads and writes since SQL Server started.',
  }, { countedSince: 'since SQL Server started' })
}
