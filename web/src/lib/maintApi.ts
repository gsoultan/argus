/*
 * Database maintenance: its calls, queries and words (internal/control/maint_runs.go).
 * Apart from live.ts and queries.ts, which every page loads, so only a
 * database's workspace pays for them.
 *
 * A run is one statement Argus builds from a kind and a target (VACUUM,
 * ANALYZE, a rebuild of an index), run by the database's agent. A light one
 * starts at once; a heavy one on a database whose writes wait for approval
 * waits for someone else first. One runs at a time on a database.
 *
 * The Due list is what the latest survey of the database says it needs
 * (internal/control/maint_due.go), each item with the run that fixes it.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, post } from '~/lib/live'

export type MaintKindName = 'pg.analyze' | 'pg.vacuum' | 'pg.freeze' | 'pg.reindex' | 'pg.vacuum_full' | 'pg.drop_invalid' | 'pg.autovacuum'
export type MaintWeight = 'light' | 'heavy' | 'locks' | 'drops'
export type MaintState = 'waiting' | 'queued' | 'running' | 'cancelling' | 'done' | 'failed' | 'cancelled' | 'denied' | 'interrupted'

export interface MaintTarget { schema?: string; table?: string; index?: string }

/** What the agent last saw the statement doing, from Postgres's progress views. */
export interface MaintProgress {
  phase?: string
  done?: number
  total?: number
  unit?: string
  table?: string
  /** What it waits for, when it waits: a lock, or older transactions to finish. */
  waiting?: string
  pid?: number
}

export interface MaintRun {
  id: string
  databaseId: string
  kind: MaintKindName
  target: MaintTarget
  statement: string
  weight: MaintWeight
  state: MaintState
  stage?: string
  error?: string
  requestedBy: string
  requestId?: string
  decidedBy?: string
  cancelledBy?: string
  progress?: MaintProgress
  bytesBefore?: number
  bytesAfter?: number
  /** Leftovers of a rebuild that stopped, dropped again. */
  cleanedUp: string[]
  cleanupError?: string
  /** A setting run's settings ("" resets one), and the settings that put the table back. */
  options?: Record<string, string>
  undo?: Record<string, string>
  createdAt: string
  startedAt?: string
  finishedAt?: string
  updatedAt: string
}

export interface MaintKind { kind: MaintKindName; weight: MaintWeight; approval: boolean }

export type DueSeverity = 'high' | 'medium' | 'low'

/** A run a Due item offers: what the form opens with. */
export interface MaintAction { label: string; kind: MaintKindName; target: MaintTarget; options?: Record<string, string>; weight: MaintWeight }

/** One thing the database needs, from its latest survey. */
export interface MaintDue {
  id: string
  rule: string
  severity: DueSeverity
  title: string
  why: string
  evidence: string[]
  /** The numbers come from statistics, not a measurement (bloat). */
  estimate?: boolean
  action?: MaintAction
  also?: MaintAction[]
}

export interface MaintView {
  runs: MaintRun[]
  kinds: MaintKind[]
  agentConnected: boolean
  due: MaintDue[]
  surveyedAt?: string
  /** Why the latest survey failed; the Due list is from the one before. */
  surveyError?: string
  surveyTriedAt?: string
  surveying: boolean
  surveyEvery: string
}

const maintPath = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}/maintenance`

/** The calls; an object so tests can stub one. */
export const maintCalls = {
  read: (id: string): Promise<MaintView> => get(maintPath(id)),
  run: (id: string, input: { kind: MaintKindName; target: MaintTarget; options?: Record<string, string>; reason?: string }): Promise<MaintRun> =>
    post<MaintRun>(`${maintPath(id)}/runs`, input),
  survey: (id: string): Promise<{ surveying: boolean }> => post(`${maintPath(id)}/survey`, {}),
  cancel: (id: string, run: string): Promise<MaintRun> =>
    post<MaintRun>(`${maintPath(id)}/runs/${encodeURIComponent(run)}/cancel`, {}),
}

export const isActive = (r: MaintRun) => r.state === 'queued' || r.state === 'running' || r.state === 'cancelling'

/** A database's runs, newest first, and its Due list; every 3 s while a run waits or runs, or a survey reads. */
export const maintenanceQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'maintenance'] as const,
    queryFn: () => maintCalls.read(id),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => {
      const v = q.state.data as MaintView | undefined
      return v?.surveying || v?.runs?.some((r) => isActive(r) || r.state === 'waiting') ? 3_000 : 30_000
    },
  })

function useMaintMutation<V extends { id: string }, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'maintenance'] })
      void qc.invalidateQueries({ queryKey: ['requests'] })
    },
  })
}

export const useRunMaint = () =>
  useMaintMutation((v: { id: string; kind: MaintKindName; target: MaintTarget; options?: Record<string, string>; reason?: string }) =>
    maintCalls.run(v.id, { kind: v.kind, target: v.target, ...(v.options ? { options: v.options } : {}), reason: v.reason }))
export const useSurveyMaint = () => useMaintMutation((v: { id: string }) => maintCalls.survey(v.id))
export const useCancelMaint = () => useMaintMutation((v: { id: string; run: string }) => maintCalls.cancel(v.id, v.run))

/* ── Words ─────────────────────────────────────────────────────────────── */

/**
 * What each kind runs on: a table or the whole database, an index or a
 * table's indexes, one table only, or one index only.
 */
export type MaintTargetShape = 'table' | 'index-or-table' | 'one-table' | 'index'

export const KIND_WORDS: Record<MaintKindName, { label: string; what: string; target: MaintTargetShape }> = {
  'pg.analyze': { label: 'Analyze', what: 'Refreshes the statistics the planner chooses plans from. Reads a sample; blocks nothing.', target: 'table' },
  'pg.vacuum': { label: 'Vacuum', what: 'Removes dead rows so their space is used again, then analyzes. Reads and writes go on; it reads the whole table.', target: 'table' },
  'pg.freeze': { label: 'Vacuum and freeze', what: 'A vacuum that also freezes every old row, pushing back transaction ID wraparound. Reads and writes go on; it rewrites pages.', target: 'table' },
  'pg.reindex': { label: 'Rebuild index', what: 'Builds a fresh copy of an index beside the old one and swaps them (REINDEX CONCURRENTLY). Reads and writes go on; it needs room for the copy.', target: 'index-or-table' },
  'pg.vacuum_full': { label: 'VACUUM FULL', what: 'Rewrites the table and its indexes into new files and gives the empty space back to the disk. Nobody can read or write the table while it runs, and it needs room for the copy.', target: 'one-table' },
  'pg.drop_invalid': { label: 'Drop invalid index', what: 'Drops an index Postgres marks invalid (DROP INDEX CONCURRENTLY): one a failed or cancelled build left, which costs every write and serves no read. Argus checks it is still invalid first.', target: 'index' },
  'pg.autovacuum': { label: 'Autovacuum settings', what: 'Sets how soon autovacuum visits one table (ALTER TABLE … SET). Takes a brief lock; the run keeps the old settings so it can be undone.', target: 'one-table' },
}

/** The per-table autovacuum settings Argus sets, as tunnel.MaintAutovacuumOptions allows them. */
export const AUTOVACUUM_OPTIONS: { key: string; label: string; hint: string; whole: boolean; min: number; max: number }[] = [
  { key: 'autovacuum_vacuum_scale_factor', label: 'Vacuum after this share of rows changed', hint: 'Server default 0.2: a fifth of the table', whole: false, min: 0, max: 100 },
  { key: 'autovacuum_vacuum_threshold', label: '…plus this many rows', hint: 'Server default 50', whole: true, min: 0, max: 2147483647 },
  { key: 'autovacuum_analyze_scale_factor', label: 'Analyze after this share of rows changed', hint: 'Server default 0.1', whole: false, min: 0, max: 100 },
  { key: 'autovacuum_analyze_threshold', label: '…plus this many rows', hint: 'Server default 50', whole: true, min: 0, max: 2147483647 },
  { key: 'autovacuum_vacuum_cost_limit', label: 'Work per round (cost limit)', hint: 'Higher is faster and busier; -1 uses the server’s', whole: true, min: -1, max: 10000 },
  { key: 'autovacuum_vacuum_cost_delay', label: 'Pause between rounds, ms', hint: 'Lower is faster and busier; -1 uses the server’s', whole: false, min: -1, max: 100 },
]

/**
 * The settings to send, from what was typed: an empty field is left alone.
 * Why they cannot be sent, when one is not a number in its range.
 */
export function autovacuumOptions(typed: Record<string, string>): { options?: Record<string, string>; why?: string } {
  const out: Record<string, string> = {}
  for (const o of AUTOVACUUM_OPTIONS) {
    const v = (typed[o.key] ?? '').trim()
    if (!v) continue
    const n = Number(v)
    if (!/^-?\d+(\.\d+)?$/.test(v) || !Number.isFinite(n)) return { why: `${o.label}: write a plain number, such as ${o.whole ? '1000' : '0.02'}` }
    if (o.whole && !Number.isInteger(n)) return { why: `${o.label}: a whole number` }
    if (n < o.min || n > o.max) return { why: `${o.label}: between ${o.min} and ${o.max.toLocaleString()}` }
    out[o.key] = v
  }
  if (Object.keys(out).length === 0) return { why: 'Set at least one' }
  return { options: out }
}

/** A setting run's settings in words: "key = value", or "not set". */
export function optionWords(opts: Record<string, string>): string[] {
  return Object.keys(opts).sort().map((k) => `${k} = ${opts[k] || 'not set'}`)
}

export const SEVERITY_WORDS: Record<DueSeverity, { label: string; color: string }> = {
  high: { label: 'High', color: 'rose' },
  medium: { label: 'Medium', color: 'amber' },
  low: { label: 'Low', color: 'slate' },
}

export const WEIGHT_WORDS: Record<MaintWeight, { label: string; color: string }> = {
  light: { label: 'Keeps working', color: 'teal' },
  heavy: { label: 'Heavy', color: 'amber' },
  locks: { label: 'Locks', color: 'rose' },
  drops: { label: 'Drops something', color: 'rose' },
}

export const STATE_COLOR: Record<MaintState, string> = {
  waiting: 'amber', queued: 'azure', running: 'azure', cancelling: 'amber',
  done: 'teal', failed: 'rose', cancelled: 'slate', denied: 'rose', interrupted: 'amber',
}

export const STATE_WORDS: Record<MaintState, string> = {
  waiting: 'waiting for approval', queued: 'starting', running: 'running', cancelling: 'stopping',
  done: 'done', failed: 'failed', cancelled: 'cancelled', denied: 'denied', interrupted: 'interrupted',
}

/** Where it got to, as a fraction, when Postgres counts it. */
export function progressFraction(p?: MaintProgress): number | null {
  if (!p || !p.total || p.total <= 0 || p.done === undefined) return null
  return Math.min(1, Math.max(0, p.done / p.total))
}

/** Where it got to, in words. */
export function progressWords(p?: MaintProgress): string {
  if (!p) return 'starting'
  const phase = p.phase || 'running'
  const frac = progressFraction(p)
  const count = frac !== null ? ` · ${Math.round(frac * 100)}% of ${p.total!.toLocaleString()} ${p.unit ?? ''}`.trimEnd() : ''
  return `${phase}${p.table ? ` on ${p.table}` : ''}${count}`
}

/** How much smaller it came out, when it did. */
export function savedWords(r: Pick<MaintRun, 'bytesBefore' | 'bytesAfter'>, bytes: (n: number) => string): string | null {
  const { bytesBefore: b, bytesAfter: a } = r
  if (!b || a === undefined) return null
  if (a >= b) return `${bytes(b)} before, ${bytes(a)} after`
  return `${bytes(b)} → ${bytes(a)}, ${bytes(b - a)} smaller`
}

/** The target as the form takes it, or why it cannot be run. */
export function targetFor(kind: MaintKindName, schema: string, name: string, isIndex: boolean): { target?: MaintTarget; why?: string } {
  const s = schema.trim(), n = name.trim()
  const shape = KIND_WORDS[kind].target
  if (kind === 'pg.reindex' && !n) return { why: 'A rebuild needs an index or a table; Argus never rebuilds a whole database' }
  if (shape === 'one-table' && !n) return { why: `${KIND_WORDS[kind].label} runs on one table; name it` }
  if (shape === 'index' && !n) return { why: 'Name the index' }
  if (!n) return { target: {} }
  if (!s) return { why: 'Name the schema too' }
  if (n.length > 63 || s.length > 63) return { why: 'Postgres names are at most 63 characters' }
  const index = shape === 'index' || (isIndex && kind === 'pg.reindex')
  return { target: index ? { schema: s, index: n } : { schema: s, table: n } }
}

/** Why a survey cannot be asked for now, or null. */
export function surveyRefusal(level: string | undefined, view: MaintView | undefined): string | null {
  if (level !== 'dba') return 'Asking for a survey needs DBA access to this database'
  if (view && !view.agentConnected) return 'The agent on this server is not connected, so nothing can be read there'
  if (view?.surveying) return 'A survey is reading the database now'
  return null
}

/** Why this person cannot start a run now, or null. */
export function runRefusal(level: string | undefined, view: MaintView | undefined): string | null {
  if (level !== 'dba') return 'Running maintenance needs DBA access to this database'
  if (view && !view.agentConnected) return 'The agent on this server is not connected, so nothing can run there'
  if (view?.runs.some(isActive)) return 'One run at a time: wait for the one going now, or cancel it'
  return null
}
