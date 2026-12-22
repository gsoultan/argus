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
 * A plan (maint_plans.go) runs the fixes of the Due rules it takes on by
 * itself, inside a weekly window on the server's clock.
 *
 * Postgres, SQL Server, MySQL, MongoDB, ClickHouse, Redis and Valkey have
 * it (maint_due_mssql.go, maint_due_mysql.go, maint_due_mongo.go,
 * maint_due_clickhouse.go and maint_due_redis.go are theirs).
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, post, send } from '~/lib/live'
import type { DBEngine, DBLabel } from '~/types/domain'

export type MaintKindName = 'pg.analyze' | 'pg.vacuum' | 'pg.freeze' | 'pg.reindex' | 'pg.vacuum_full' | 'pg.drop_invalid' | 'pg.autovacuum'
  | 'pg.create_index' | 'pg.drop_index' | 'pg.as_owner'
  | 'ms.stats' | 'ms.reorganize' | 'ms.rebuild' | 'ms.rebuild_offline' | 'ms.resume' | 'ms.abort' | 'ms.checkdb' | 'ms.history' | 'ms.errorlog'
  | 'my.analyze' | 'my.histogram' | 'my.optimize' | 'my.rebuild_offline' | 'my.check'
  | 'mo.validate' | 'mo.plan_cache_clear' | 'mo.compact' | 'mo.compact_primary' | 'mo.rebuild_index'
  | 'ch.optimize' | 'ch.optimize_final' | 'ch.materialize_ttl' | 'ch.kill_mutation' | 'ch.drop_detached'
  | 'rd.aof_rewrite' | 'rd.defrag' | 'rd.memory_purge'
export type MaintWeight = 'light' | 'heavy' | 'locks' | 'drops'
export type MaintState = 'waiting' | 'scheduled' | 'queued' | 'running' | 'cancelling' | 'done' | 'failed' | 'cancelled' | 'denied' | 'interrupted' | 'skipped'

export interface MaintTarget {
  schema?: string; table?: string; index?: string
  /** For pg.as_owner: what the statement runs as the owner of, a relation (schema and table), a schema, or a role. */
  object?: 'relation' | 'schema' | 'role'
  role?: string
}

/** What the agent last saw the statement doing, from the engine's progress views. */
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
  /** The plan that started it, and the window it ran in or waits for. */
  planId?: string
  planVersion?: number
  windowStart?: string
  windowEnd?: string
  /** For pg.as_owner: the owner the statement ran as. */
  ranAs?: string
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

/** A Due rule a plan may take on. */
export type PlanRule = 'stale-stats' | 'dead-rows' | 'wraparound' | 'index-bloat' | 'invalid-index'
  | 'fragmented-index' | 'resumable' | 'checkdb' | 'msdb-history' | 'errorlog' | 'data-free' | 'validate' | 'free-space' | 'parts'
  | 'aof' | 'fragmentation'

/** What a person sets on a plan. */
export interface MaintPlanSpec {
  name: string
  enabled: boolean
  /** 0 = Sunday. */
  windowDays: number[]
  /** Minutes after midnight, server time. */
  windowStart: number
  /** Minutes, 30 to 720. */
  windowLen: number
  work: { rule: PlanRule }[]
}

export interface MaintPlan extends MaintPlanSpec {
  id: string
  databaseId: string
  /** Goes up with each change in force; 0 for a new plan waiting for approval. */
  version: number
  /** A change waiting for approval, and who asked. */
  pending?: MaintPlanSpec & { by: string }
  requestId?: string
  changedBy: string
  approvedBy?: string
  createdAt: string
  updatedAt: string
  nextWindow?: string
  inWindow?: boolean
}

export interface MaintView {
  runs: MaintRun[]
  plans: MaintPlan[]
  /** The soonest window of a plan turned on. */
  nextWindow?: string
  /** Minutes from UTC of the server clock windows run on. */
  clockOffset: number
  kinds: MaintKind[]
  agentConnected: boolean
  due: MaintDue[]
  surveyedAt?: string
  /** Why the latest survey failed; the Due list is from the one before. */
  surveyError?: string
  surveyTriedAt?: string
  surveying: boolean
  surveyEvery: string
  /** What the server's edition allows, from the latest SQL Server survey. */
  server?: {
    edition: string; online: boolean; resumable: boolean; mariadb?: boolean; histograms?: boolean
    /** MongoDB's replica set, empty on a standalone server, and its healthy secondaries. */
    replicaSet?: string; secondaries?: number
    /** Redis's: whether it can defragment and purge, has an append-only file, and defragments on its own already. */
    jemalloc?: boolean; aof?: boolean; activeDefrag?: boolean
  }
  /** The Due rules a plan here may take on. */
  planRules?: PlanRule[]
}

/** A run read back without making it (check: true). */
/** handsTo is, for ALTER … OWNER TO, the role the object goes to: Argus runs its own statement on its admin account. */
export interface MaintCheck { statement: string; target: MaintTarget; weight: MaintWeight; waits: boolean; handsTo?: string }

const maintPath = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}/maintenance`

/** The calls; an object so tests can stub one. */
export const maintCalls = {
  read: (id: string): Promise<MaintView> => get(maintPath(id)),
  run: (id: string, input: { kind: MaintKindName; target: MaintTarget; options?: Record<string, string>; reason?: string; when?: 'window' }): Promise<MaintRun> =>
    post<MaintRun>(`${maintPath(id)}/runs`, input),
  createPlan: (id: string, spec: MaintPlanSpec & { reason?: string }): Promise<MaintPlan> => post<MaintPlan>(`${maintPath(id)}/plans`, spec),
  updatePlan: (id: string, plan: string, spec: MaintPlanSpec & { reason?: string }): Promise<MaintPlan> =>
    send<MaintPlan>('PUT', `${maintPath(id)}/plans/${encodeURIComponent(plan)}`, spec),
  deletePlan: (id: string, plan: string): Promise<unknown> => send('DELETE', `${maintPath(id)}/plans/${encodeURIComponent(plan)}`),
  survey: (id: string): Promise<{ surveying: boolean }> => post(`${maintPath(id)}/survey`, {}),
  /** Reads a run back without making it: the statement, its target and whether it would wait. */
  check: (id: string, input: { kind: MaintKindName; target?: MaintTarget; options?: Record<string, string> }): Promise<MaintCheck> =>
    post<MaintCheck>(`${maintPath(id)}/runs`, { ...input, check: true }),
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

/** One plan window on the fleet view's week. */
export interface MaintWindow { planId: string; plan: string; start: string; end: string; work: PlanRule[] }

/** One database on the fleet view (internal/control/maint_fleet.go). */
export interface MaintFleetDB {
  id: string
  dbname: string
  engine: DBEngine
  hostname: string
  label: DBLabel
  level: string
  agentConnected: boolean
  due: MaintDue[]
  surveyedAt?: string
  surveyError?: string
  /** Plans turned on; windows are theirs in the week. */
  plans: number
  windows: MaintWindow[]
  clockOffset: number
}

/** Databases › Maintenance: every database the person may read, one week of windows, and the runs. */
export interface MaintFleet { from: string; to: string; databases: MaintFleetDB[]; runs: MaintRun[] }

/** The fleet view; every 10 s while a run waits or runs anywhere, else every minute. */
export const maintFleetQuery = () =>
  queryOptions({
    queryKey: ['maintenance-fleet'] as const,
    queryFn: (): Promise<MaintFleet> => get<MaintFleet>('/api/v1/maintenance'),
    enabled: isConfigured(),
    refetchInterval: (q) => {
      const v = q.state.data as MaintFleet | undefined
      return v?.runs?.some((r) => isActive(r) || r.state === 'waiting') ? 10_000 : 60_000
    },
  })

const SEVERITY_RANK: Record<DueSeverity, number> = { high: 0, medium: 1, low: 2 }

/** Every Due item on the fleet with its database, most severe first, then by server and database. */
export function fleetDue(dbs: MaintFleetDB[]): { db: MaintFleetDB; due: MaintDue }[] {
  return dbs
    .flatMap((db) => db.due.map((due) => ({ db, due })))
    .sort((a, b) => SEVERITY_RANK[a.due.severity] - SEVERITY_RANK[b.due.severity] ||
      a.db.hostname.localeCompare(b.db.hostname) || a.db.dbname.localeCompare(b.db.dbname))
}

/** The seven days of the week from `from`, each as its local midnight. */
export function weekDays(from: string): Date[] {
  const start = new Date(from)
  start.setHours(0, 0, 0, 0)
  return Array.from({ length: 7 }, (_, i) => new Date(start.getFullYear(), start.getMonth(), start.getDate() + i))
}

/** The windows that open on day (local), and the one already open at the week's start on its first day. */
export function windowsOn(windows: MaintWindow[], day: Date, first: boolean): MaintWindow[] {
  const end = new Date(day.getFullYear(), day.getMonth(), day.getDate() + 1)
  return windows.filter((w) => {
    const s = new Date(w.start)
    return (s >= day && s < end) || (first && s < day && new Date(w.end) > day)
  })
}

function useMaintMutation<V extends { id: string }, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'maintenance'] })
      void qc.invalidateQueries({ queryKey: ['maintenance-fleet'] })
      void qc.invalidateQueries({ queryKey: ['requests'] })
    },
  })
}

export const useRunMaint = () =>
  useMaintMutation((v: { id: string; kind: MaintKindName; target: MaintTarget; options?: Record<string, string>; reason?: string; when?: 'window' }) =>
    maintCalls.run(v.id, { kind: v.kind, target: v.target, ...(v.options ? { options: v.options } : {}), reason: v.reason, ...(v.when ? { when: v.when } : {}) }))
export const useSavePlan = () =>
  useMaintMutation((v: { id: string; plan?: string; spec: MaintPlanSpec; reason?: string }) => {
    const body = { ...v.spec, ...(v.reason ? { reason: v.reason } : {}) }
    return v.plan ? maintCalls.updatePlan(v.id, v.plan, body) : maintCalls.createPlan(v.id, body)
  })
export const useDeletePlan = () => useMaintMutation((v: { id: string; plan: string }) => maintCalls.deletePlan(v.id, v.plan))
export const useSurveyMaint = () => useMaintMutation((v: { id: string }) => maintCalls.survey(v.id))
export const useCancelMaint = () => useMaintMutation((v: { id: string; run: string }) => maintCalls.cancel(v.id, v.run))

/* ── Words ─────────────────────────────────────────────────────────────── */

/**
 * What each kind runs on: a table or the whole database, an index or a
 * table's indexes, one table only, or one index only; on SQL Server, a
 * table (and maybe one of its statistics or indexes), an index on its
 * table, or nothing named; on MySQL a table, on MongoDB a collection
 * or an index on one, and on ClickHouse a table (what in it comes as an
 * option: a partition, a mutation, detached parts). Redis's is the whole
 * server, so it names nothing.
 */
export type MaintTargetShape = 'table' | 'index-or-table' | 'one-table' | 'index' | 'ms-table' | 'ms-index-or-table' | 'ms-index' | 'my-table' | 'mo-collection' | 'mo-index' | 'ch-table' | 'none'

export const KIND_WORDS: Record<MaintKindName, { label: string; what: string; target: MaintTargetShape }> = {
  'pg.analyze': { label: 'Analyze', what: 'Refreshes the statistics the planner chooses plans from. Reads a sample; blocks nothing.', target: 'table' },
  'pg.vacuum': { label: 'Vacuum', what: 'Removes dead rows so their space is used again, then analyzes. Reads and writes go on; it reads the whole table.', target: 'table' },
  'pg.freeze': { label: 'Vacuum and freeze', what: 'A vacuum that also freezes every old row, pushing back transaction ID wraparound. Reads and writes go on; it rewrites pages.', target: 'table' },
  'pg.reindex': { label: 'Rebuild index', what: 'Builds a fresh copy of an index beside the old one and swaps them (REINDEX CONCURRENTLY). Reads and writes go on; it needs room for the copy.', target: 'index-or-table' },
  'pg.vacuum_full': { label: 'VACUUM FULL', what: 'Rewrites the table and its indexes into new files and gives the empty space back to the disk. Nobody can read or write the table while it runs, and it needs room for the copy.', target: 'one-table' },
  'pg.drop_invalid': { label: 'Drop invalid index', what: 'Drops an index Postgres marks invalid (DROP INDEX CONCURRENTLY): one a failed or cancelled build left, which costs every write and serves no read. Argus checks it is still invalid first.', target: 'index' },
  'pg.create_index': { label: 'Create index as the owner', what: 'Builds a new index CONCURRENTLY as the server’s admin account, so it works on a table your role does not own. Reads and writes go on; a build that fails or is cancelled is dropped again.', target: 'one-table' },
  'pg.as_owner': { label: 'Run as the owner', what: 'Runs one statement only an object’s owner may run (ALTER TABLE, COMMENT, GRANT, a policy or trigger, ALTER ROLE … SET) as that owner, after someone else approves it. Asked for from a query tab, where Postgres refused it.', target: 'none' },
  'pg.drop_index': { label: 'Drop index as the owner', what: 'Drops an index CONCURRENTLY as the server’s admin account, so it works on a table your role does not own. Refused for an index a constraint stands on.', target: 'index' },
  'pg.autovacuum': { label: 'Autovacuum settings', what: 'Sets how soon autovacuum visits one table (ALTER TABLE … SET). Takes a brief lock; the run keeps the old settings so it can be undone.', target: 'one-table' },
  'ms.stats': { label: 'Update statistics', what: 'Refreshes the statistics SQL Server chooses plans from, for a table or one of its statistics. Reads a sample unless told to read every row; blocks nothing.', target: 'ms-table' },
  'ms.reorganize': { label: 'Reorganize index', what: 'Puts an index’s pages back in order in place, a page at a time. Always online; stopping it keeps what it has done.', target: 'ms-index-or-table' },
  'ms.rebuild': { label: 'Rebuild index online', what: 'Builds the index again while reads and writes go on, waiting at low priority for the brief locks it needs. Resumable, one index at a time, where the edition allows: a cancel pauses it. Needs room for the copy.', target: 'ms-index-or-table' },
  'ms.rebuild_offline': { label: 'Rebuild index offline', what: 'Builds the index again with the table locked: all Standard and Express can do. Nobody can use the table while it runs.', target: 'ms-index-or-table' },
  'ms.resume': { label: 'Resume a paused rebuild', what: 'Carries on a resumable rebuild from where it paused.', target: 'ms-index' },
  'ms.abort': { label: 'Abandon a paused rebuild', what: 'Drops what a paused rebuild built; the index stays as it was before it.', target: 'ms-index' },
  'ms.checkdb': { label: 'DBCC CHECKDB', what: 'Reads every page of the database and checks it is whole. Reads and writes go on; it is heavy on I/O. Pages only is much faster and finds damage on disk.', target: 'none' },
  'ms.history': { label: 'Clear msdb history', what: 'Deletes backup and job history older than the days kept, on the whole server (sp_delete_backuphistory, sp_purge_jobhistory). Argus keeps its own backup record.', target: 'none' },
  'ms.errorlog': { label: 'Cycle the error log', what: 'Starts a new SQL Server error log (sp_cycle_errorlog); the old ones are kept.', target: 'none' },
  'my.analyze': { label: 'Update statistics', what: 'ANALYZE TABLE: recomputes the index statistics the optimizer plans from. Quick, and reads and writes go on.', target: 'my-table' },
  'my.histogram': { label: 'Build histograms', what: 'ANALYZE TABLE … UPDATE HISTOGRAM (MySQL 8): how values spread in columns that have no index, so the optimizer stops guessing. Reads a sample; blocks nothing.', target: 'my-table' },
  'my.optimize': { label: 'Optimize online', what: 'OPTIMIZE TABLE on InnoDB: writes the table out again without the gaps deleted rows left, and gives the space back. Reads and writes go on, but for a moment at the start and end. Needs room for the copy.', target: 'my-table' },
  'my.rebuild_offline': { label: 'Rebuild, holding writes', what: 'ALTER TABLE … FORCE, ALGORITHM = COPY: rebuilds any table, including one with a FULLTEXT index or on MyISAM. Reads go on; writes wait until it ends.', target: 'my-table' },
  'my.check': { label: 'CHECK TABLE', what: 'Reads the table and its indexes and checks they are whole. On InnoDB, writes wait while it reads.', target: 'my-table' },
  'mo.validate': { label: 'Validate', what: 'Reads the collection and its indexes and checks they agree, in the background from the last checkpoint: reads and writes go on.', target: 'mo-collection' },
  'mo.plan_cache_clear': { label: 'Clear the plan cache', what: 'Forgets the query plans the primary cached for this collection, so its queries choose again. Useful after an index change or when one query turned slow.', target: 'mo-collection' },
  'mo.compact': { label: 'Compact the secondaries', what: 'Gives the space deleted documents left back to the disk, a secondary at a time, each caught up before the next; the primary keeps serving and is not touched. A standalone server is compacted in place.', target: 'mo-collection' },
  'mo.compact_primary': { label: 'Step down and compact the primary', what: 'The primary steps down, which stops writes for the seconds an election takes, and is compacted once it is a secondary. The last step after the secondaries.', target: 'mo-collection' },
  'mo.rebuild_index': { label: 'Rebuild an index', what: 'Drops the index and builds it again from its own definition, on every member at once. While it builds, queries that used it read the whole collection. Not for a unique index.', target: 'mo-index' },
  'ch.optimize': { label: 'Merge a partition', what: 'OPTIMIZE TABLE … PARTITION: merges the partition’s parts now, as a background merge would. Reads and inserts go on; it needs room for the merged part.', target: 'ch-table' },
  'ch.optimize_final': { label: 'Merge into one part (FINAL)', what: 'OPTIMIZE … FINAL: rewrites every part of the table, or of one partition, into one per partition. Nothing is locked, but on a large table it is hours of disk and CPU every query shares.', target: 'ch-table' },
  'ch.materialize_ttl': { label: 'Apply the TTL', what: 'ALTER TABLE … MATERIALIZE TTL: applies a TTL set or changed since the parts were written, as a mutation that rewrites them. Reads and inserts go on.', target: 'ch-table' },
  'ch.kill_mutation': { label: 'Kill a mutation', what: 'KILL MUTATION: stops a mutation that keeps failing, and the retries. The parts it rewrote stay rewritten; the rest stay as they were, and the mutations after it can run.', target: 'ch-table' },
  'ch.drop_detached': { label: 'Drop detached parts', what: 'Deletes parts from the table’s detached folder: ones ClickHouse set aside as broken or unexpected, which nothing reads. They cannot be attached again.', target: 'ch-table' },
  'rd.memory_purge': { label: 'Give empty pages back', what: 'MEMORY PURGE: asks jemalloc to return the pages it holds empty to the system. Brief; nothing waits.', target: 'none' },
  'rd.aof_rewrite': { label: 'Rewrite the append-only file', what: 'BGREWRITEAOF: writes the file again from what is in memory, in a child process, while the server goes on serving. Needs room for the new file; once started it cannot be stopped.', target: 'none' },
  'rd.defrag': { label: 'Defragment memory', what: 'Turns activedefrag on until the server finds nothing more to move, or the time limit, then off again. Values are moved in the main thread, within its CPU limits; a cancel turns it off at once.', target: 'none' },
}

/**
 * Index changes Argus runs as the table's owner. They are asked for from
 * the Indexes page, which has the column picker, rather than from Run.
 */
export const OWNER_INDEX_KINDS: MaintKindName[] = ['pg.create_index', 'pg.drop_index']

/** Every kind Argus runs as someone else's role; none is offered under Run. */
export const OWNER_KINDS: MaintKindName[] = [...OWNER_INDEX_KINDS, 'pg.as_owner']

/** What a pg.as_owner run acts as the owner of, as a person reads it. */
export function ownerOf(t: MaintTarget): string {
  if (t.object === 'role') return `role ${t.role ?? ''}`
  if (t.object === 'schema') return `schema ${t.schema ?? ''}`
  return `${t.schema ?? 'public'}.${t.table ?? ''}`
}

/** Who a pg.as_owner run acts as: "the owner of public.orders", or for ALTER ROLE … SET "the role app itself". */
export function actsAs(t: MaintTarget): string {
  return t.object === 'role' ? `the role ${t.role ?? ''} itself` : `the owner of ${ownerOf(t)}`
}

/** The engine a kind is for, as the control plane names it. */
export const kindEngine = (k: MaintKindName) =>
  (k.startsWith('ms.') ? 'mssql' : k.startsWith('my.') ? 'mysql' : k.startsWith('mo.') ? 'mongodb' : k.startsWith('ch.') ? 'clickhouse' : k.startsWith('rd.') ? 'redis' : 'postgres')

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
  waiting: 'amber', scheduled: 'violet', queued: 'azure', running: 'azure', cancelling: 'amber',
  done: 'teal', failed: 'rose', cancelled: 'slate', denied: 'rose', interrupted: 'amber', skipped: 'slate',
}

export const STATE_WORDS: Record<MaintState, string> = {
  waiting: 'waiting for approval', scheduled: 'waiting for its window', queued: 'starting', running: 'running', cancelling: 'stopping',
  done: 'done', failed: 'failed', cancelled: 'cancelled', denied: 'denied', interrupted: 'interrupted', skipped: 'skipped',
}

/** Waits, or runs, rather than ended: the Running tab. */
export const isOpen = (r: MaintRun) => isActive(r) || r.state === 'waiting' || r.state === 'scheduled'

/** The rules a plan may take on, in order, and what each does. */
export const PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'stale-stats', label: 'Analyze stale statistics', what: 'ANALYZE where half the rows changed since, or never analyzed. Keeps working.' },
  { rule: 'dead-rows', label: 'Vacuum dead rows', what: 'VACUUM (ANALYZE) where dead rows are a fifth of the live ones. Reads and writes go on.' },
  { rule: 'wraparound', label: 'Freeze old tables', what: 'VACUUM (FREEZE) past autovacuum_freeze_max_age, before Postgres has to. Reads and writes go on.' },
  { rule: 'index-bloat', label: 'Rebuild bloated indexes', what: 'REINDEX CONCURRENTLY where an index is a third empty space. Needs room for the copy.' },
  { rule: 'invalid-index', label: 'Drop what cancelled rebuilds left', what: 'Only the invalid _ccnew copies REINDEX CONCURRENTLY leaves; never another index.' },
]

/** SQL Server's plan rules. */
export const MS_PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'stale-stats', label: 'Update stale statistics', what: 'UPDATE STATISTICS where a fifth of the rows changed since. Keeps working.' },
  { rule: 'fragmented-index', label: 'Reorganize or rebuild fragmented indexes', what: 'Reorganize from 5% fragmented, rebuild online past 30%; resumable where the edition allows, so the window’s end pauses it. Never offline.' },
  { rule: 'resumable', label: 'Resume paused rebuilds', what: 'Carries on a rebuild an earlier window paused.' },
  { rule: 'checkdb', label: 'Run CHECKDB when it is due', what: 'When no clean check is a week old; pages only on a database over 100 GB.' },
  { rule: 'msdb-history', label: 'Clear msdb history', what: 'Keeps 90 days of backup and job history, server-wide.' },
  { rule: 'errorlog', label: 'Cycle the error log', what: 'When it is over 100 MB or a month old.' },
]

/** MySQL's and MariaDB's plan rules. */
export const MY_PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'stale-stats', label: 'Update stale statistics', what: 'ANALYZE TABLE where a fifth of the rows changed since InnoDB computed them. Keeps working.' },
  { rule: 'data-free', label: 'Optimize tables with much free space', what: 'OPTIMIZE online where a fifth of a table, and at least 256 MB, is free space. Never the rebuild that holds writes.' },
]

/** MongoDB's plan rules. */
export const MO_PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'validate', label: 'Validate each collection monthly', what: 'Validate in the background, the largest collections first. Reads and writes go on.' },
  { rule: 'free-space', label: 'Compact collections with much free space', what: 'Where a fifth, and at least 256 MB, is free: the secondaries one at a time. Never steps the primary down.' },
]

/** ClickHouse's plan rules. */
export const CH_PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'parts', label: 'Merge partitions with too many parts', what: 'OPTIMIZE on a partition from 300 active parts, the fullest first. Never FINAL.' },
]

/** Redis's and Valkey's plan rules. */
export const RD_PLAN_RULES: { rule: PlanRule; label: string; what: string }[] = [
  { rule: 'aof', label: 'Rewrite the append-only file when it has grown', what: 'BGREWRITEAOF once the file is twice the size its last rewrite left, and at least 64 MB, or after a rewrite failed.' },
  { rule: 'fragmentation', label: 'Defragment memory when it is fragmented', what: 'From a fragmentation ratio of 1.5 and 100 MB over: defragments for up to 30 minutes inside the window, or gives empty pages back where that is what it is.' },
]

/** The plan rules a database of engine offers, in order. */
export function planRulesFor(engine: string | undefined): { rule: PlanRule; label: string; what: string }[] {
  return engine === 'mssql' ? MS_PLAN_RULES : engine === 'mysql' ? MY_PLAN_RULES : engine === 'mongodb' ? MO_PLAN_RULES
    : engine === 'clickhouse' ? CH_PLAN_RULES : engine === 'redis' ? RD_PLAN_RULES : PLAN_RULES
}

/** A rule's label, whichever engine. */
export function planRuleLabel(engine: string | undefined, rule: PlanRule): string {
  return planRulesFor(engine).find((x) => x.rule === rule)?.label ?? rule
}

const DAY_SHORT = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']

const clock = (m: number) => `${String(Math.floor(m / 60) % 24).padStart(2, '0')}:${String(m % 60).padStart(2, '0')}`

/** A plan's window in words: "Sun, Wed 02:00 to 05:00 server time"; "Every day …". */
export function windowWords(p: Pick<MaintPlanSpec, 'windowDays' | 'windowStart' | 'windowLen'>): string {
  const days = p.windowDays.length === 7 ? 'Every day' : p.windowDays.map((d) => DAY_SHORT[d]).join(', ')
  return `${days} ${clock(p.windowStart)} to ${clock((p.windowStart + p.windowLen) % 1440)} server time`
}

/** Why a plan cannot be saved as it stands, or null. */
export function planRefusal(spec: MaintPlanSpec): string | null {
  if (!spec.name.trim()) return 'Name the plan'
  if (spec.windowDays.length === 0) return 'Pick at least one day'
  if (spec.windowLen < 30 || spec.windowLen > 720) return 'A window is 30 minutes to 12 hours'
  if (spec.work.length === 0) return 'Pick something for it to do'
  return null
}

/** Where it got to, as a fraction, when the engine counts it. */
export function progressFraction(p?: MaintProgress): number | null {
  if (!p || !p.total || p.total <= 0 || p.done === undefined) return null
  return Math.min(1, Math.max(0, p.done / p.total))
}

/** Where it got to, in words. */
export function progressWords(p?: MaintProgress): string {
  if (!p) return 'starting'
  const phase = p.phase || 'running'
  const frac = progressFraction(p)
  const count = frac === null ? ''
    : p.unit === 'percent' ? ` · ${Math.round(frac * 100)}%`
      : ` · ${Math.round(frac * 100)}% of ${p.total!.toLocaleString()} ${p.unit ?? ''}`.trimEnd()
  return `${phase}${p.table ? ` on ${p.table}` : ''}${count}`
}

/** How much smaller it came out, when it did. */
export function savedWords(r: Pick<MaintRun, 'bytesBefore' | 'bytesAfter'>, bytes: (n: number) => string): string | null {
  const { bytesBefore: b, bytesAfter: a } = r
  if (!b || a === undefined) return null
  if (a >= b) return `${bytes(b)} before, ${bytes(a)} after`
  return `${bytes(b)} → ${bytes(a)}, ${bytes(b - a)} smaller`
}

/** The target as the form takes it, or why it cannot be run. On SQL Server, name is the table and index the index or statistics. */
export function targetFor(kind: MaintKindName, schema: string, name: string, isIndex: boolean, index = ''): { target?: MaintTarget; why?: string } {
  const s = schema.trim(), n = name.trim(), ix = index.trim()
  const shape = KIND_WORDS[kind].target
  if (shape === 'none') return { target: {} }
  if (shape === 'my-table') {
    if (!n) return { why: 'Name the table' }
    if (!s) return { why: 'Name the database' }
    if ([...s].length > 64 || [...n].length > 64) return { why: 'MySQL names are at most 64 characters' }
    return { target: { schema: s, table: n } }
  }
  if (shape === 'ch-table') {
    if (!n) return { why: 'Name the table' }
    if (!s) return { why: 'Name the database' }
    if (n !== name || [...n].some((c) => c < ' ' || c === '\u007f' || c === '/' || c === '\\')) return { why: `${n} is not a table name` }
    return { target: { schema: s, table: n } }
  }
  if (shape === 'mo-collection' || shape === 'mo-index') {
    if (!n) return { why: 'Name the collection' }
    if (!s) return { why: 'Name the database' }
    if (n.includes('$') || n.startsWith('system.')) return { why: `${n} is not a collection Argus maintains` }
    if (new TextEncoder().encode(n).length > 255) return { why: 'A collection name is at most 255 bytes' }
    if (shape === 'mo-collection') return { target: { schema: s, table: n } }
    if (!ix) return { why: 'Name the index' }
    if (ix === '_id_') return { why: 'The _id index cannot be dropped; compact the collection instead' }
    return { target: { schema: s, table: n, index: ix } }
  }
  if (shape.startsWith('ms-')) {
    if (!n) return { why: 'Name the table' }
    if (!s) return { why: 'Name the schema too' }
    if (s.length > 128 || n.length > 128 || ix.length > 128) return { why: 'SQL Server names are at most 128 characters' }
    if (shape === 'ms-index' && !ix) return { why: 'Name the index' }
    return { target: ix ? { schema: s, table: n, index: ix } : { schema: s, table: n } }
  }
  if (kind === 'pg.reindex' && !n) return { why: 'A rebuild needs an index or a table; Argus never rebuilds a whole database' }
  if (shape === 'one-table' && !n) return { why: `${KIND_WORDS[kind].label} runs on one table; name it` }
  if (shape === 'index' && !n) return { why: 'Name the index' }
  if (!n) return { target: {} }
  if (!s) return { why: 'Name the schema too' }
  if (n.length > 63 || s.length > 63) return { why: 'Postgres names are at most 63 characters' }
  const index2 = shape === 'index' || (isIndex && kind === 'pg.reindex')
  return { target: index2 ? { schema: s, index: n } : { schema: s, table: n } }
}

/** A SQL Server kind's options from the form, or why they cannot be sent. */
export function msOptions(kind: MaintKindName, o: { sample: string; resumable: boolean; physicalOnly: boolean; days: string }, index: string):
  { options?: Record<string, string>; why?: string } {
  switch (kind) {
    case 'ms.stats': {
      if (!o.sample || o.sample === 'default') return {}
      if (o.sample === 'fullscan') return { options: { sample: 'fullscan' } }
      const n = Number(o.sample)
      if (!Number.isInteger(n) || n < 1 || n > 100) return { why: 'The sample is 1 to 100 percent' }
      return { options: { sample: String(n) } }
    }
    case 'ms.rebuild':
      if (!o.resumable) return {}
      if (!index.trim()) return { why: 'A resumable rebuild is of one index: name it' }
      return { options: { resumable: 'on' } }
    case 'ms.checkdb':
      return o.physicalOnly ? { options: { physicalOnly: 'on' } } : {}
    case 'ms.history': {
      const n = Number(o.days)
      if (!Number.isInteger(n) || n < 7 || n > 3650) return { why: 'Keep 7 to 3650 days' }
      return { options: { days: String(n) } }
    }
  }
  return {}
}

/** A MySQL kind's options from the form, or why they cannot be sent. */
export function myOptions(kind: MaintKindName, o: { local: boolean; persistent: boolean; columns: string; buckets: string; mode: string }):
  { options?: Record<string, string>; why?: string } {
  const out: Record<string, string> = {}
  if (o.local && (kind === 'my.analyze' || kind === 'my.histogram' || kind === 'my.optimize')) out.local = 'on'
  switch (kind) {
    case 'my.analyze':
      if (o.persistent) out.persistent = 'on'
      break
    case 'my.histogram': {
      const cols = o.columns.split(',').map((c) => c.trim()).filter(Boolean)
      if (cols.length === 0) return { why: 'Name the columns to build histograms on' }
      if (cols.length > 16) return { why: 'At most 16 columns at a time' }
      if (new Set(cols).size !== cols.length) return { why: 'A column is named twice' }
      out.columns = cols.join(',')
      if (o.buckets.trim()) {
        const n = Number(o.buckets)
        if (!Number.isInteger(n) || n < 1 || n > 1024) return { why: 'A histogram has 1 to 1024 buckets' }
        out.buckets = String(n)
      }
      break
    }
    case 'my.check':
      if (o.mode === 'quick' || o.mode === 'extended') out.mode = o.mode
      break
  }
  return Object.keys(out).length ? { options: out } : {}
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

/** Why this person cannot change plans, or null. */
export function planChangeRefusal(level: string | undefined): string | null {
  return level === 'dba' ? null : 'Changing maintenance plans needs DBA access to this database'
}

/** Whether a change to this database waits for someone else, from what its kinds say. */
export const changesWait = (view: MaintView | undefined) => Boolean(view?.kinds.some((k) => k.weight === 'heavy' && k.approval))

/** The ClickHouse tokens an option carries: letters, digits and these. */
const chToken = (v: string, extra: string, max: number) =>
  v.length > 0 && v.length <= max && [...v].every((c) => /[A-Za-z0-9]/.test(c) || extra.includes(c))

/** A ClickHouse kind's options from the form, or why they cannot be sent: what tunnel.chMaintOptions allows. */
export function chOptions(kind: MaintKindName, o: { partition: string; mutation: string; parts: string }):
  { options?: Record<string, string>; why?: string } {
  const out: Record<string, string> = {}
  const p = o.partition.trim()
  switch (kind) {
    case 'ch.optimize':
    case 'ch.optimize_final':
    case 'ch.materialize_ttl':
      if (!p && kind === 'ch.optimize') return { why: 'Name the partition’s ID (all, for a table with no partition key)' }
      if (p && !chToken(p, '_-', 128)) return { why: `${p} is not a partition ID` }
      if (p) out.partition = p
      break
    case 'ch.kill_mutation': {
      const m = o.mutation.trim()
      if (!m) return { why: 'Name the mutation’s ID' }
      if (!chToken(m, '_.-', 128)) return { why: `${m} is not a mutation ID` }
      out.mutation = m
      break
    }
    case 'ch.drop_detached': {
      const parts = [...new Set(o.parts.split(/[\s,]+/).filter(Boolean))]
      if (parts.length === 0) return { why: 'Name the detached parts to drop' }
      if (parts.length > 100) return { why: 'One run drops at most 100 detached parts' }
      const bad = parts.find((x) => !chToken(x, '_-', 255))
      if (bad) return { why: `${bad} is not a detached part’s name` }
      out.parts = parts.join(',')
      break
    }
  }
  return Object.keys(out).length ? { options: out } : {}
}

/** A Redis kind's options from the form, or why they cannot be sent: rd.defrag's time limit, empty for its default of 30 minutes. */
export function rdOptions(kind: MaintKindName, minutes: string): { options?: Record<string, string>; why?: string } {
  const m = minutes.trim()
  if (kind !== 'rd.defrag' || !m) return {}
  const n = Number(m)
  if (!/^\d+$/.test(m) || n < 1 || n > 240) return { why: 'The time limit is 1 to 240 minutes' }
  return { options: { maxMinutes: String(n) } }
}
