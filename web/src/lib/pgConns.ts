/*
A Postgres server's connections, and the slots kept so Argus's people can
always get in (internal/tunnel/pgconns.go). Postgres allows max_connections
client backends; the last superuser_reserved_connections are kept for
superusers and, from Postgres 16, the reserved_connections before those for
roles holding pg_use_reserved_connections. When the rest are taken, everyone
else is refused with SQLSTATE 53300, people opening the database through
Argus included. Pure, so the words and the thresholds are tested; the
thresholds are the same as the agent's and the watch's.
*/

export interface PGConnCount {
  versionNum: number
  max: number
  superuserReserved: number
  reserved: number
  inUse: number
  argusReserved?: boolean
}

export interface PGBackend {
  /** pid@backend_start: what connections.end names it by. */
  key: string
  pid: number
  role: string
  app?: string
  database?: string
  client?: string
  state?: string
  stateS: number
  ageS: number
  superuser?: boolean
}

export interface PGConns extends PGConnCount {
  reservedNext: number
  pendingRestart?: boolean
  backends: PGBackend[]
  more?: boolean
  sql?: string
  ended?: number
  service?: string
  restarted?: boolean
  restartError?: string
}

/** The first Postgres that can keep slots for roles other than superusers. */
export const RESERVE_VERSION = 160000
export const RESERVE_MAX = 20
/** The code Postgres refuses a connection with when only reserved slots are left. */
export const FULL_CODE = '53300'

/** The slots a role with no reserved slots may take. */
export function ordinary(c: PGConnCount): number {
  return Math.max(0, c.max - c.superuserReserved - c.reserved)
}

/** Nine in ten ordinary slots taken: the next few are an application's last. */
export function nearlyFull(c: PGConnCount): boolean {
  const o = ordinary(c)
  return o > 0 && c.inUse * 10 >= o * 9
}

/** Every ordinary slot taken: everyone but a superuser (or a reserved role) is refused. */
export function full(c: PGConnCount): boolean {
  return c.inUse >= ordinary(c)
}

/** A refusal or a session end that came from Postgres having no slot left. */
export function isFullRefusal(message: string | null | undefined): boolean {
  return !!message && message.includes(`SQLSTATE ${FULL_CODE}`)
}

/** Where keeping slots for Argus stands on this server. */
export type ReserveState = 'kept' | 'waiting' | 'offer' | 'old'

export function reserveState(c: PGConns): ReserveState {
  if (c.versionNum > 0 && c.versionNum < RESERVE_VERSION) return 'old'
  if (c.argusReserved && c.reserved > 0 && !c.pendingRestart) return 'kept'
  if (c.argusReserved && c.reservedNext > 0 && c.pendingRestart) return 'waiting'
  return 'offer'
}

/** Postgres 16.4 for 160004, 9.6 for 90624. */
export function versionWords(num: number): string {
  if (num >= 100000) return `${Math.floor(num / 10000)}.${num % 10000}`
  return `${Math.floor(num / 10000)}.${Math.floor(num / 100) % 100}`
}

/** One role and application's connections, for the summary. */
export interface BackendGroup {
  role: string
  app: string
  count: number
  idle: number
  idleInTx: number
  superuser: boolean
  /** The longest any of them has been in its state. */
  longestS: number
}

const idleInTx = (b: PGBackend) => (b.state ?? '').startsWith('idle in transaction')

/** The connections by role and application, most first. */
export function groupBackends(bs: PGBackend[]): BackendGroup[] {
  const m = new Map<string, BackendGroup>()
  for (const b of bs) {
    const k = `${b.role}\u0000${b.app ?? ''}`
    const g = m.get(k) ?? { role: b.role, app: b.app ?? '', count: 0, idle: 0, idleInTx: 0, superuser: !!b.superuser, longestS: 0 }
    g.count++
    if (b.state === 'idle') g.idle++
    if (idleInTx(b)) g.idleInTx++
    g.longestS = Math.max(g.longestS, b.stateS)
    m.set(k, g)
  }
  return [...m.values()].sort((a, b) => b.count - a.count || a.role.localeCompare(b.role))
}

/**
 * The connections that have sat idle (or idle in a transaction) for at
 * least `seconds`: the usual leak, and the safest to end. Never a
 * superuser's, which the agent will not end.
 */
export function idleFor(bs: PGBackend[], seconds: number): string[] {
  return bs.filter((b) => !b.superuser && (b.state === 'idle' || idleInTx(b)) && b.stateS >= seconds).map((b) => b.key)
}

/** 45s, 12m, 3h 5m, 2d 4h. */
export function durationWords(s: number): string {
  if (s < 60) return `${Math.max(0, Math.floor(s))}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 86400) {
    const m = Math.floor((s % 3600) / 60)
    return `${Math.floor(s / 3600)}h${m ? ` ${m}m` : ''}`
  }
  const h = Math.floor((s % 86400) / 3600)
  return `${Math.floor(s / 86400)}d${h ? ` ${h}h` : ''}`
}

/** The most a reserve may keep and still leave the applications ten slots. */
export function reserveCeiling(c: PGConnCount): number {
  return Math.max(0, Math.min(RESERVE_MAX, c.max - c.superuserReserved - 10))
}

/** What a finished keep says. */
export function reserveDoneWords(r: PGConns, asked: number): { ok: boolean; text: string } {
  if (r.restartError) {
    return { ok: false, text: `The setting is written, but Postgres was not restarted: ${r.restartError}. It takes effect at the next restart.` }
  }
  if (asked === 0) {
    return { ok: true, text: r.restarted ? 'Postgres restarted and keeps no slots for Argus now.' : 'No slots are kept for Argus from the next restart.' }
  }
  if (r.restarted || !r.pendingRestart) {
    return { ok: true, text: `${r.reserved} slots are kept for Argus now. When the server is full again, Argus’s people still get in.` }
  }
  return { ok: true, text: `${asked} slots will be kept for Argus from Postgres’s next restart. Until then, a full server still locks Argus’s people out.` }
}
