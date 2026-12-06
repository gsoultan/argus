import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, post, send } from '~/lib/live'
import type { DatabaseReplica } from '~/types/domain'

/*
 * A Postgres cluster: a primary and the streaming replicas Argus made of it,
 * failing over to one another (db_cluster*.go). Here rather than in live.ts,
 * so only the database workspace pays for it.
 */

export type ClusterState = 'healthy' | 'degraded' | 'waiting' | 'refused' | 'failing_over' | 'switching' | 'rejoining'
export type MemberRole = 'primary' | 'replica' | 'fenced' | 'rejoining'

export interface ClusterProbe {
  running: boolean
  error?: string
  inRecovery: boolean
  versionNum?: number
  lsn: number
  receiving: boolean
  senderHost?: string
  streaming: number
  unit?: string
  leaseTerm?: number
  leaseUntil?: string
  fenced?: boolean
  fencedTerm?: number
  fencedAt?: string
  fenceReason?: string
  /** mysql, mariadb or mssql; absent on Postgres. */
  engine?: string
  /** The SQL Server availability group. */
  group?: string
}

/** What a person calls the server software a probe read. */
export function probeServer(p?: ClusterProbe): string {
  switch (p?.engine) {
    case 'mysql': return 'MySQL'
    case 'mariadb': return 'MariaDB'
    case 'mssql': return 'SQL Server'
  }
  return 'Postgres'
}

/** What a replica does with the primary's changes: Postgres streams its WAL; the others replicate. */
export function replicaVerb(p?: ClusterProbe): string {
  return p?.engine ? 'replicating' : 'streaming'
}

/**
 * How far behind a replica is, in the unit its engine counts: MySQL and
 * MariaDB count transactions, Postgres and SQL Server their log.
 */
export function lagWords(engine: string, n: number, size: (n: number) => string): string {
  return engine === 'mysql' ? `${n} transaction${n === 1 ? '' : 's'}` : size(n)
}

export interface ClusterMember {
  databaseId: string
  assetId: string
  hostname: string
  port: number
  dbname: string
  name: string
  address: string
  priority: number
  preferred: boolean
  role: MemberRole
  connected: boolean
  probedAt?: string
  probeError?: string
  probe?: ClusterProbe
  reachable: boolean
  downSince?: string
  lagBytes: number
}

export interface DatabaseCluster {
  id: string
  primaryDatabaseId: string
  autoFailover: boolean
  failoverAfterS: number
  maxLagBytes: number
  autoFailback: boolean
  failbackWindow: string
  term: number
  leaseUntil?: string
  primaryLsn: number
  witnessReachable: boolean
  witnessDownSince?: string
  state: ClusterState
  reason: string
  decidedAt?: string
  busySince?: string
  createdBy: string
  createdAt: string
  members: ClusterMember[]
  upgrade: ClusterUpgrade
  connect: string
}

export type UpgradeAction = 'upgrade' | 'switchover' | 'switchback'
export type UpgradeStepState = 'waiting' | 'running' | 'done' | 'failed' | 'skipped'

export interface UpgradeStep {
  action: UpgradeAction
  member: string
  hostname: string
  packages?: string[]
  runId?: string
  state: UpgradeStepState
  detail?: string
}

/** A rolling upgrade of the members' Postgres packages (db_cluster_upgrade.go). */
export interface ClusterUpgrade {
  running: boolean
  startedBy?: string
  startedAt?: string
  finishedAt?: string
  error?: string
  steps?: UpgradeStep[]
}

/** The latest upgrade, and what one would do now or why there is none. */
export interface UpgradeView { upgrade: ClusterUpgrade; plan?: UpgradeStep[]; why?: string }

export interface ClusterCandidate { eligible: boolean; why?: string; replicas: DatabaseReplica[] }
export interface ClusterView { cluster: DatabaseCluster | null; candidate?: ClusterCandidate }

export interface ClusterSettings {
  autoFailover?: boolean
  failoverAfterS?: number
  maxLagBytes?: number
  autoFailback?: boolean
  failbackWindow?: string
  preferred?: string
  priorities?: Record<string, number>
}

const path = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}/cluster`

export const clusterQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'cluster'] as const,
    queryFn: () => get<ClusterView>(path(id)),
    enabled: isConfigured() && enabled,
    // Quick while a change runs or a primary is in doubt, otherwise the watch's own pace.
    refetchInterval: (q) => {
      const c = (q.state.data as ClusterView | undefined)?.cluster
      return c && (c.busySince || c.state !== 'healthy') ? 3_000 : 15_000
    },
  })

export const upgradeQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'cluster', 'upgrade'] as const,
    queryFn: () => get<UpgradeView>(`${path(id)}/upgrade`),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => ((q.state.data as UpgradeView | undefined)?.upgrade?.running ? 3_000 : 60_000),
  })

type Action =
  | { kind: 'create' }
  | { kind: 'settings'; settings: ClusterSettings }
  | { kind: 'remove' }
  | { kind: 'switchover'; to: string }
  | { kind: 'failover'; to: string }
  | { kind: 'rejoin'; member: string }
  | { kind: 'start' }
  | { kind: 'upgrade' }

function act(id: string, a: Action): Promise<unknown> {
  switch (a.kind) {
    case 'create': return post(path(id), {})
    case 'settings': return send('PUT', path(id), a.settings)
    case 'remove': return send('DELETE', path(id))
    case 'switchover': return post(`${path(id)}/switchover`, { to: a.to })
    case 'failover': return post(`${path(id)}/failover`, { to: a.to, confirm: true })
    case 'rejoin': return post(`${path(id)}/rejoin`, { member: a.member })
    case 'start': return post(`${path(id)}/start`, {})
    case 'upgrade': return post(`${path(id)}/upgrade`, {})
  }
}

export function useClusterAction(id: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (a: Action) => act(id, a),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['database'] })
    },
  })
}

export const CLUSTER_STATE: Record<ClusterState, { color: string; words: string }> = {
  healthy: { color: 'teal', words: 'healthy' },
  degraded: { color: 'amber', words: 'degraded' },
  waiting: { color: 'amber', words: 'deciding' },
  refused: { color: 'rose', words: 'needs a person' },
  failing_over: { color: 'azure', words: 'failing over' },
  switching: { color: 'azure', words: 'switching over' },
  rejoining: { color: 'azure', words: 'rejoining' },
}

/** What a member is doing, in words, and how worrying it is. */
export function memberHealth(m: ClusterMember, size: (n: number) => string = (n) => `${n} bytes`, engine = 'postgres'): { color: string; words: string } {
  const p = m.probe
  if (!m.connected) return { color: 'rose', words: `the agent on ${m.hostname} is not connected` }
  if (m.role === 'fenced') return { color: 'rose', words: 'stopped by Argus; rejoin it as a replica' }
  if (m.role === 'rejoining') return { color: 'azure', words: 'rejoining as a replica' }
  if (m.probeError && !p) return { color: 'rose', words: m.probeError }
  if (!p) return { color: 'dimmed', words: 'not looked at yet' }
  if (p.fenced) return { color: 'rose', words: `fenced itself: ${p.fenceReason ?? 'its lease ran out'}` }
  if (!p.running) return { color: 'rose', words: `${probeServer(p)} does not answer${p.error ? `: ${p.error}` : ''}` }
  const flow = replicaVerb(p)
  if (m.role === 'primary') {
    return p.inRecovery
      ? { color: 'rose', words: 'is in recovery, not taking writes' }
      : { color: 'teal', words: `taking writes · ${p.streaming} ${flow} from it` }
  }
  if (!p.receiving) return { color: 'amber', words: `not ${flow}` }
  return { color: 'teal', words: m.lagBytes > 0 ? `${flow} · ${lagWords(engine, m.lagBytes, size)} behind` : `${flow} · caught up` }
}

/** Why a member cannot be switched over to now, or undefined. */
export function switchRefusal(c: DatabaseCluster, m: ClusterMember): string | undefined {
  if (c.busySince) return 'Another change is running'
  if (m.role !== 'replica') return 'Only a replica can become the primary'
  if (!m.probe?.receiving) return `${m.hostname} is not ${replicaVerb(m.probe)}`
  const prim = c.members.find((x) => x.databaseId === c.primaryDatabaseId)
  if (!prim?.probe?.running || prim.probe.inRecovery) return 'The primary is down: fail over instead'
  return undefined
}

/** Whether the primary is down, so a failover rather than a switchover is the way. */
export function primaryDown(c: DatabaseCluster): boolean {
  const prim = c.members.find((x) => x.databaseId === c.primaryDatabaseId)
  return !prim || !prim.probe?.running || Boolean(prim.probe?.inRecovery) || Boolean(prim.probe?.fenced) || !prim.connected
}

/** Whether the primary fenced itself in the current term, so starting it again is safe. */
export function canStart(c: DatabaseCluster): boolean {
  const prim = c.members.find((x) => x.databaseId === c.primaryDatabaseId)
  return Boolean(prim?.probe?.fenced && (prim.probe.fencedTerm ?? 0) >= c.term && !c.busySince)
}

/** "HH:MM-HH:MM" or empty. */
export function validWindow(s: string): boolean {
  if (s === '') return true
  const m = /^([01]\d|2[0-3]):([0-5]\d)-([01]\d|2[0-3]):([0-5]\d)$/.exec(s)
  return Boolean(m)
}

/** One step of an upgrade, in words. */
export function upgradeStepWords(s: UpgradeStep): string {
  if (s.action === 'upgrade') {
    return `Install ${(s.packages ?? []).join(', ') || 'nothing'} on ${s.hostname}`
  }
  return s.action === 'switchback' ? `Switch back over to ${s.hostname}` : `Switch over to ${s.hostname}`
}
