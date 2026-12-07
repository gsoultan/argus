/*
Which tables are worth partitioning, and how, from each table's own numbers.

Partitioning pays when a table is big and its rows have a time: old rows are
then dropped a partition at a time instead of deleted row by row, and a query
for a period reads only that period's partitions. So a table is suggested
only when it is big enough for that to matter and has a date or time column
that could carry it; everything else stays as it is. The column is the one
the evidence points at: named for when a row happened, never NULL, leading
an index, filtered on by recorded queries. The size of each range comes from
how fast the table grows, aiming at partitions of a few gigabytes.

Every suggestion lists the numbers it rests on. A number the engine did not
give (no statistics, no recorded queries at this level) is left out, never
guessed, and the suggestion says what it was not able to see.
*/

import { bytes, count } from '~/lib/pgPerformance'
import { days } from '~/lib/indexes/model'
import { addUnit, splitDate, startOf, today, valueKind, type PtNote, type PtSpec, type Unit } from '~/lib/partitions/model'

export interface CandidateColumn {
  name: string
  type: string
  notNull?: boolean
  /** The first column of some index. */
  leadsIndex?: boolean
  /** Recorded statements that filter on it. */
  filters?: number
}

/** One table's numbers, as each engine read them. */
export interface Candidate {
  table: string
  name: string
  rows?: number
  bytes?: number
  /** Since counting began (countingS): rows inserted, deleted, and reads of the whole table. */
  inserts?: number
  deletes?: number
  fullScans?: number
  countingS?: number
  columns: CandidateColumn[]
}

/** Smallest table worth splitting: below this the gain does not pay for the care. */
export const MIN_BYTES = 2 * 1024 ** 3
export const MIN_ROWS = 20_000_000
/** Deletes this large a share of inserts mean old rows are cleaned out: partitions would drop them instead. */
const CLEANUP_SHARE = 0.2

const WHEN = /(^|_)(created|inserted|logged|occurred|recorded|received|sent|event|happened|captured|ts|time|timestamp|date|day)(_|$)|_(at|on|time|date|ts)$/i

/** How likely a column is to be the one: its score, and why. */
export function scoreColumn(c: CandidateColumn): { score: number; why: string[] } {
  const why: string[] = []
  let score = 1
  if (WHEN.test(c.name)) { score += 2; why.push('named for when a row happened') }
  if (c.notNull) { score += 1; why.push('never NULL') }
  if (c.leadsIndex) { score += 2; why.push('leads an index') }
  if (c.filters) { score += Math.min(3, c.filters); why.push(`${count(c.filters)} recorded ${c.filters === 1 ? 'query filters' : 'queries filter'} on it`) }
  if (/updated|modified|changed|deleted|expires|expiry|valid_to/i.test(c.name)) score -= 3
  return { score, why }
}

/** The range size that keeps partitions at a few gigabytes, from what a month adds. */
export function unitFor(monthBytes: number): Unit {
  if (monthBytes > 60 * 1024 ** 3) return 'day'
  if (monthBytes > 15 * 1024 ** 3) return 'week'
  if (monthBytes < 300 * 1024 ** 2) return 'year'
  return 'month'
}

const UNIT_WORD: Record<Unit, string> = { day: 'a day', week: 'a week', month: 'a month', year: 'a year' }

/** A suggestion for one table, or null when it is not worth it or has no column to carry it. */
export function advise(c: Candidate, now = new Date(), units: Unit[] = ['day', 'week', 'month', 'year']): PtNote | null {
  const big = (c.bytes ?? 0) >= MIN_BYTES || (c.rows ?? 0) >= MIN_ROWS
  const cleanup = c.inserts !== undefined && c.deletes !== undefined && c.inserts > 0 && c.deletes >= c.inserts * CLEANUP_SHARE
  if (!big && !(cleanup && (c.bytes ?? 0) >= MIN_BYTES / 4)) return null
  const dated = c.columns.filter((x) => { const k = valueKind(x.type.replace(/^Nullable\((.*)\)$/, '$1')); return k === 'date' || k === 'time' })
  if (!dated.length) return null
  const ranked = dated.map((x) => ({ x, ...scoreColumn(x) })).sort((a, b) => b.score - a.score || a.x.name.localeCompare(b.x.name))
  const best = ranked[0]!
  if (best.score < 2) return null

  const evidence: string[] = []
  evidence.push(`${[c.bytes !== undefined ? bytes(c.bytes) : '', c.rows !== undefined ? `${count(c.rows)} rows` : ''].filter(Boolean).join(', ')}.`)
  const perDay = c.inserts !== undefined && c.countingS && c.countingS >= 86400 ? c.inserts / (c.countingS / 86400) : undefined
  const rowBytes = c.rows && c.bytes ? c.bytes / c.rows : undefined
  if (perDay !== undefined) evidence.push(`About ${count(Math.round(perDay))} rows inserted a day, over the last ${days(c.countingS!)}.`)
  if (cleanup) evidence.push(`${count(c.deletes!)} rows deleted while ${count(c.inserts!)} were inserted: old rows are being cleaned out. Dropping a partition does that at once, with no dead rows left behind.`)
  if (c.fullScans) evidence.push(`${count(c.fullScans)} reads of the whole table${c.countingS ? ` in ${days(c.countingS)}` : ''}. A query for a period would read only that period’s partitions.`)
  evidence.push(`${best.x.name} is ${best.why.length ? best.why.join(', ') : `a ${best.x.type} column`}.`)
  const blind: string[] = []
  if (c.inserts === undefined) blind.push('how fast it grows')
  if (!c.columns.some((x) => x.filters !== undefined)) blind.push('which columns queries filter on')
  if (blind.length) evidence.push(`Not read at this level: ${blind.join(' and ')}.`)

  const monthBytes = perDay !== undefined && rowBytes ? perDay * 30 * rowBytes : (c.bytes ?? 0) / 24
  const want = unitFor(monthBytes)
  const unit = units.includes(want) ? want : units.includes('month') ? 'month' : units[0]!
  const from = startOf(today(now), unit)
  return {
    id: `advise:${c.table}`, table: c.table, severity: cleanup || (c.bytes ?? 0) >= 10 * MIN_BYTES ? 'low' : 'info', fix: 'partition',
    title: `Partition ${c.name} by ${best.x.name}, ${UNIT_WORD[unit]} a partition`,
    why: `${cleanup ? 'Old rows are deleted from it, and it' : 'It'} is big enough that splitting by ${best.x.name} pays: old ${unit === 'day' ? 'days' : `${unit}s`} drop whole, and queries for a period read only their partitions.${perDay !== undefined && rowBytes ? ` It grows by about ${bytes(monthBytes)} a month.` : ''}`,
    spec: { method: 'range', column: best.x.name, columnType: best.x.type, unit, from, count: unit === 'day' ? 60 : unit === 'week' ? 26 : unit === 'year' ? 3 : 12, before: true },
    evidence,
  }
}

/** Counts how many recorded statements filter on each column of a table: they name the table, and the column after WHERE, AND or ON. */
export function filterCounts(statements: string[], table: string, columns: string[]): Map<string, number> {
  const out = new Map<string, number>()
  const esc = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const tw = new RegExp(`(^|[^\\w$])["\`\\[]?${esc(table)}["\`\\]]?($|[^\\w$])`, 'i')
  const on = statements.filter((s) => tw.test(s))
  for (const c of columns) {
    const cw = new RegExp(`\\b(where|and|or|on)\\b[^;]*?(^|[^\\w$])["\`\\[]?${esc(c)}["\`\\]]?\\s*(=|<|>|between|>=|<=|in\\b)`, 'i')
    const n = on.filter((s) => cw.test(s)).length
    if (n) out.set(c, n)
  }
  return out
}

const AHEAD: Record<Unit, number> = { day: 14, week: 4, month: 3, year: 1 }
const COARSER: Record<Unit, Unit | undefined> = { day: 'week', week: 'month', month: 'year', year: undefined }

/**
 * Lays a suggestion's ranges over the rows the table holds: from the oldest
 * row's period to a few periods past the newest, so the old rows get
 * partitions of their own instead of all landing in the one for older rows.
 * A span too long for one unit (more than 500 ranges) takes the next coarser.
 * min and max come from the column's own index, which makes them cheap;
 * without them the spec is left as it was, starting today.
 */
export function spanSpec(spec: Partial<PtSpec>, min: string | null | undefined, max: string | null | undefined): Partial<PtSpec> {
  const a = min ? splitDate(min) : null, z = max ? splitDate(max) : null
  if (!a || !z || !spec.unit || spec.unit === 'number') return spec
  const lo = `${a.y}-${String(a.m).padStart(2, '0')}-${String(a.d).padStart(2, '0')}`
  const hi = `${z.y}-${String(z.m).padStart(2, '0')}-${String(z.d).padStart(2, '0')}`
  let unit: Unit | undefined = spec.unit
  while (unit) {
    const from = startOf(lo, unit)
    let n = 0
    for (let at = from; at <= hi && n <= 500; at = addUnit(at, unit)) n++
    n += AHEAD[unit]
    if (n <= 500) return { ...spec, unit, from, count: n, before: true }
    unit = COARSER[unit]
  }
  return spec
}

/** The oldest and newest value of a column, read through the index it leads. */
export const SPAN_SQL = {
  postgres: (table: string, col: string) => `SELECT min(${col})::text, max(${col})::text FROM ${table}`,
  mysql: (table: string, col: string) => `SELECT CAST(MIN(${col}) AS CHAR), CAST(MAX(${col}) AS CHAR) FROM ${table}`,
  mssql: (table: string, col: string) => `SELECT CONVERT(varchar(40), MIN(${col}), 126), CONVERT(varchar(40), MAX(${col}), 126) FROM ${table}`,
  clickhouse: (table: string, col: string) => `SELECT toString(min(${col})), toString(max(${col})) FROM ${table}`,
}
