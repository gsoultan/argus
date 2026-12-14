import { get, send } from '~/lib/live'
import type { PGPinning, PoolingReason } from '~/components/DatabasePooling'

/*
 * A database proxy: argus-dbproxy on a server of its own, in front of
 * Postgres databases on other servers and their replicas
 * (internal/control/dbproxy.go). Admins only. A role's password goes in the
 * request once and is kept nowhere: not in the grant, the log or Activity.
 */

/** One pool's live counts (tunnel.DBProxyPoolStat). */
export interface DBProxyPoolStat {
  total: number
  idle: number
  inUse: number
  waiting: number
  acquires: number
  waitedMs: number
  timeouts: number
  pinned: number
  maxPinned: number
  pinsRefused: number
}

/** A server behind a database, as the proxy last found it. */
export interface DBProxyServer {
  address: string
  /** Empty before any connection reached it. */
  role?: 'primary' | 'standby' | ''
  /** Its last dial failed, a few seconds ago at most. */
  down?: boolean
}

/** A database behind a proxy (tunnel.DBProxyRouteAt). */
export interface DBProxyRoute extends DBProxyPoolStat {
  name: string
  host: string
  port: number
  database: string
  /** Empty on an any-user database. */
  role: string
  /** Each application signs in as its own role, checked against Postgres. */
  anyUser?: boolean
  /** Roles an any-user database has a pool for now. */
  users?: number
  sslmode: SSLMode
  hasCa?: boolean
  maxConns: number
  pinning: PGPinning
  replicas?: string[]
  readName?: string
  readMaxConns?: number
  read?: DBProxyPoolStat
  servers?: DBProxyServer[]
}

export interface DBProxy {
  port: number
  maxClients: number
  clientTls?: boolean
  replication?: number
  /** The unix socket it also listens on. */
  socket?: string
  /** How any-user databases' applications are checked. */
  lookup?: DBProxyLookup
  createdBy?: string
  createdAt?: string
  running: boolean
  error?: string
  clients: number
  startedAt?: string
  routes: DBProxyRoute[]
}

export interface DBProxyResult {
  ok: boolean
  error?: string
  supported: boolean
  why?: string
  reason?: PoolingReason
  proxies: DBProxy[]
  /** live: taken without dropping a connection; restart: the proxy restarted. */
  applied?: 'live' | 'restart' | 'stopped'
  /** The PgBouncers on this server and what replacing each would carry over. */
  pgbouncers?: PgBouncerFound[]
  /** What listens on the port a pool was refused, when the agent could tell. */
  portHolder?: PortHolder
}

/** The process listening on a port (tunnel.PortHolder). */
export interface PortHolder {
  port: number
  process: string
  unit?: string
  pid?: number
}

/** One of a PgBouncer's [databases] and how a pool carries it. */
export interface PgBouncerDatabase {
  name: string
  host?: string
  port: number
  dbname?: string
  /** each-database: PgBouncer's "*" to this server, carried as every database here by name. */
  carry: 'any-user' | 'each-database' | 'skip'
  why?: string
}

/** A PgBouncer on this server (tunnel.PgBouncerFound). No password. */
export interface PgBouncerFound {
  config: string
  port: number
  socket?: string
  poolMode?: string
  authType?: string
  authUser?: string
  unit?: string
  running: boolean
  enabled: boolean
  databases: PgBouncerDatabase[]
  notes?: string[]
  /** The port of Argus's pool in its place, after a cutover. */
  replaced?: number
  /** Until when the agent puts PgBouncer back by itself if the pool stops answering. */
  watchUntil?: string
  /** The steps of a replacement that runs now or ended in the last ten minutes. */
  progress?: PgBouncerProgress
}

/** How one step of a replacement stands (tunnel.PgBouncerStep). */
export interface PgBouncerStep {
  id: string
  text: string
  state: 'waiting' | 'running' | 'done' | 'skipped' | 'failed'
  detail?: string
  started?: string
}

/** A replacement's steps (tunnel.PgBouncerProgress). No finished: it still runs. */
export interface PgBouncerProgress {
  op: string
  steps: PgBouncerStep[]
  started: string
  finished?: string
  error?: string
}

/** Where a rehearsal runs unless told otherwise. */
export const DBPROXY_REHEARSE_PORT = 16432
/** The lookup role Argus makes itself when it replaces a PgBouncer (tunnel.DBProxyOwnLookupRole). */
export const DBPROXY_OWN_LOOKUP_ROLE = 'argus_pool_lookup'
/** How long after a cutover the agent watches the pool. */
export const PGBOUNCER_WATCH_MINUTES = 15

/** ok: the agent answered, and result says how it went. */
export interface DBProxyAnswer {
  state: 'ok' | 'offline' | 'unsupported' | 'failed'
  error?: string
  result?: DBProxyResult
}

/** The role a pool checks applications against Postgres with (tunnel.DBProxyLookup). */
export interface DBProxyLookup {
  role: string
  port?: number
  database?: string
}

/** The role a lookup role must be a member of (tunnel.PoolerAuthRole). */
export const POOLER_AUTH_ROLE = 'argus_pgbouncer'

/** Hosts that are this server itself: an any-user database must be on one. */
export const isLoopback = (host: string) => /^(127\.\d+\.\d+\.\d+|::1|localhost)$/.test(host.trim())

export type SSLMode = 'disable' | 'require' | 'verify-ca' | 'verify-full'

/** A database to add or change; on a change only what changes is set. */
export interface DBProxyRouteInput {
  name: string
  host?: string
  port?: number
  database?: string
  role?: string
  anyUser?: boolean
  sslmode?: SSLMode
  caCert?: string
  maxConns?: number
  replicas?: string[]
  replicasSet?: boolean
  readName?: string
  readMaxConns?: number
}

export type DBProxyRequest =
  | { op: 'create'; port: number; maxClients: number; clientTls?: boolean; replication?: number; socket?: boolean }
  | { op: 'delete'; port: number }
  | { op: 'route.add'; port: number; route: DBProxyRouteInput; password?: string }
  | { op: 'lookup.set'; port: number; lookup: DBProxyLookup; password: string }
  | { op: 'lookup.clear'; port: number }
  | { op: 'pgbouncer.rehearse' | 'pgbouncer.replace'; bouncer: string; port: number; maxClients?: number; lookup?: DBProxyLookup; password?: string }
  | { op: 'pgbouncer.cutover'; bouncer: string; port: number }
  | { op: 'pgbouncer.rollback'; bouncer: string }
  | { op: 'pgbouncer.retire'; bouncer: string }
  | { op: 'pool.adopt'; port: number; from: number; anyUser?: boolean }
  | { op: 'settings'; port: number; maxClients: number }
  | { op: 'route.edit'; port: number; route: DBProxyRouteInput; password?: string }
  | { op: 'route.remove'; port: number; route: { name: string } }

/** The answer's error in words, or null when it went through. */
export function answerError(a: DBProxyAnswer): string | null {
  if (a.state !== 'ok') return a.error ?? 'the agent did not answer'
  if (!a.result?.ok) return a.result?.error ?? 'the agent did not say why'
  return null
}

/** Limits the control plane holds a request to (tunnel/dbproxy.go). */
export const DBPROXY_MAX_ROUTES = 64
export const DBPROXY_MAX_REPLICAS = 15
export const DBPROXY_PORT_DEFAULT = 6432

/** The read name a database gets unless one is given. */
export const readNameOf = (name: string) => `${name}_ro`

/** A plain name, as applications type it for the database. */
export const DBPROXY_NAME = /^[A-Za-z_][A-Za-z0-9_-]{0,62}$/

/** host:port per line or comma, as typed; empty lines dropped. */
export function parseReplicas(text: string): { replicas: string[]; error?: string } {
  const replicas = text.split(/[\n,]/).map((s) => s.trim()).filter(Boolean)
  if (replicas.length > DBPROXY_MAX_REPLICAS) return { replicas, error: `at most ${DBPROXY_MAX_REPLICAS} servers` }
  for (const r of replicas) {
    if (!/^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+)(:\d{1,5})?$/.test(r)) return { replicas, error: `“${r}”: write host or host:port` }
  }
  return { replicas }
}

/** What each TLS mode does, and what it costs the proxy. */
export const SSL_MODES: { value: SSLMode; label: string; note: string }[] = [
  { value: 'require', label: 'Encrypted', note: 'Encrypted, without checking whose certificate it is. The default.' },
  { value: 'verify-ca', label: 'Encrypted, certificate checked', note: 'The server’s certificate must come from the CA below, or a public one.' },
  { value: 'verify-full', label: 'Encrypted, certificate and name checked', note: 'As above, and the certificate must name the server.' },
  { value: 'disable', label: 'Not encrypted', note: 'Only on a private network you trust. Saves the proxy about half its CPU per query.' },
]

const path = (assetId: string) => `/api/v1/assets/${encodeURIComponent(assetId)}/dbproxy`

export async function dbProxies(assetId: string): Promise<DBProxyAnswer> {
  return get(path(assetId))
}

export async function changeDBProxy(assetId: string, req: DBProxyRequest): Promise<DBProxyAnswer> {
  return send('POST', path(assetId), req)
}
