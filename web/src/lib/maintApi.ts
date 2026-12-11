/*
 * Database maintenance: its calls, queries and words (internal/control/maint_runs.go).
 * Apart from live.ts and queries.ts, which every page loads, so only a
 * database's workspace pays for them.
 *
 * A run is one statement Argus builds from a kind and a target (VACUUM,
 * ANALYZE, a rebuild of an index), run by the database's agent. A light one
 * starts at once; a heavy one on a database whose writes wait for approval
 * waits for someone else first. One runs at a time on a database.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, post } from '~/lib/live'

export type MaintKindName = 'pg.analyze' | 'pg.vacuum' | 'pg.freeze' | 'pg.reindex'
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
  createdAt: string
  startedAt?: string
  finishedAt?: string
  updatedAt: string
}

export interface MaintKind { kind: MaintKindName; weight: MaintWeight; approval: boolean }

export interface MaintView { runs: MaintRun[]; kinds: MaintKind[]; agentConnected: boolean }

const maintPath = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}/maintenance`

/** The calls; an object so tests can stub one. */
export const maintCalls = {
  read: (id: string): Promise<MaintView> => get(maintPath(id)),
  run: (id: string, input: { kind: MaintKindName; target: MaintTarget; reason?: string }): Promise<MaintRun> =>
    post<MaintRun>(`${maintPath(id)}/runs`, input),
  cancel: (id: string, run: string): Promise<MaintRun> =>
    post<MaintRun>(`${maintPath(id)}/runs/${encodeURIComponent(run)}/cancel`, {}),
}

export const isActive = (r: MaintRun) => r.state === 'queued' || r.state === 'running' || r.state === 'cancelling'

/** A database's runs, newest first; every 3 s while one waits or runs. */
export const maintenanceQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'maintenance'] as const,
    queryFn: () => maintCalls.read(id),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => ((q.state.data as MaintView | undefined)?.runs?.some((r) => isActive(r) || r.state === 'waiting')
      ? 3_000 : 30_000),
  })

function useMaintMutation<V extends { id: string }>(fn: (v: V) => Promise<MaintRun>) {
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
  useMaintMutation((v: { id: string; kind: MaintKindName; target: MaintTarget; reason?: string }) =>
    maintCalls.run(v.id, { kind: v.kind, target: v.target, reason: v.reason }))
export const useCancelMaint = () => useMaintMutation((v: { id: string; run: string }) => maintCalls.cancel(v.id, v.run))

/* ── Words ─────────────────────────────────────────────────────────────── */

export const KIND_WORDS: Record<MaintKindName, { label: string; what: string; target: 'table' | 'index-or-table' }> = {
  'pg.analyze': { label: 'Analyze', what: 'Refreshes the statistics the planner chooses plans from. Reads a sample; blocks nothing.', target: 'table' },
  'pg.vacuum': { label: 'Vacuum', what: 'Removes dead rows so their space is used again, then analyzes. Reads and writes go on; it reads the whole table.', target: 'table' },
  'pg.freeze': { label: 'Vacuum and freeze', what: 'A vacuum that also freezes every old row, pushing back transaction ID wraparound. Reads and writes go on; it rewrites pages.', target: 'table' },
  'pg.reindex': { label: 'Rebuild index', what: 'Builds a fresh copy of an index beside the old one and swaps them (REINDEX CONCURRENTLY). Reads and writes go on; it needs room for the copy.', target: 'index-or-table' },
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
  if (kind === 'pg.reindex' && !n) return { why: 'A rebuild needs an index or a table; Argus never rebuilds a whole database' }
  if (!n) return { target: {} }
  if (!s) return { why: 'Name the schema too' }
  if (n.length > 63 || s.length > 63) return { why: 'Postgres names are at most 63 characters' }
  return { target: isIndex && kind === 'pg.reindex' ? { schema: s, index: n } : { schema: s, table: n } }
}

/** Why this person cannot start a run now, or null. */
export function runRefusal(level: string | undefined, view: MaintView | undefined): string | null {
  if (level !== 'dba') return 'Running maintenance needs DBA access to this database'
  if (view && !view.agentConnected) return 'The agent on this server is not connected, so nothing can run there'
  if (view?.runs.some(isActive)) return 'One run at a time: wait for the one going now, or cancel it'
  return null
}
