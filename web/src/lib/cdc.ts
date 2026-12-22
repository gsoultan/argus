import { bytes, relTime } from '~/components/primitives'
import { isLogCDC, isMSCDC, type CDCServer, type CDCSettings, type CDCSlot, type CDCView } from '~/types/domain'

/*
What the Change capture panel makes of the watch's reading
(internal/control/cdc_watch.go, plans/cdc-watch/design.md): a status for each
slot, who can fix it, and the server's other problems. The control plane
rings the bell from the same reading; these are the words for the page.
*/

export type FixKind = 'argus' | 'approval' | 'you'

export interface SlotStatus {
  label: string
  color: 'teal' | 'amber' | 'rose' | 'slate'
  fix?: FixKind
}

/** Reading-but-behind starts here: a reader 1 GB behind is not keeping up. */
const BEHIND_BYTES = 1024 ** 3

export function durationWords(ms: number): string {
  const m = Math.max(1, Math.floor(ms / 60_000))
  if (m < 60) return `${m} min`
  const h = Math.floor(m / 60)
  if (h < 48) return m % 60 ? `${h} h ${m % 60} m` : `${h} h`
  return `${Math.floor(h / 24)} days`
}

export function hoursWords(h: number): string {
  if (h < 1) return `${Math.max(1, Math.round(h * 60))} min`
  if (h < 48) return `${Math.round(h)} h`
  return `${Math.round(h / 24)} days`
}

/** How long a slot has had no reader, or 0 while read. */
export function idleMs(s: CDCSlot, now: number): number {
  return !s.active && s.idleSince ? Math.max(0, now - Date.parse(s.idleSince)) : 0
}

export function quieted(s: CDCSlot, now: number): boolean {
  return Boolean(s.quietUntil && Date.parse(s.quietUntil) > now)
}

/**
 * Readings in a row with a new connection and nothing confirmed before a
 * reader counts as starting over: cdcLoopRestarts in
 * internal/control/cdc_catchup.go, which rings the bell at the same count.
 */
export const LOOP_RESTARTS = 3

/** The reader keeps reconnecting without confirming, so its catch-up starts over every time. */
export function looping(s: CDCSlot): boolean {
  return !s.goneAt && !s.replica && (s.restarts ?? 0) >= LOOP_RESTARTS
}

/** A slot's status, and who can fix it when something is wrong. */
export function slotStatus(s: CDCSlot, set: CDCSettings, now: number): SlotStatus {
  if (s.goneAt) return { label: 'Gone', color: 'slate' }
  if (s.walStatus === 'lost') return { label: 'Lost · can’t resume', color: 'rose', fix: 'approval' }
  if (looping(s)) return { label: 'Starting over', color: 'rose', fix: 'you' }
  if (s.active && s.catchUp && !s.replica) {
    return { label: `Catching up · ${bytes(s.catchUp.leftBytes)} left`, color: s.retainedBytes >= set.keepGb * 1024 ** 3 ? 'amber' : 'teal' }
  }
  if (!s.active) {
    const idle = idleMs(s, now)
    const late = idle >= set.idleMin * 60_000
    if (s.replica) return { label: `Replica away · ${durationWords(idle)}`, color: late ? 'amber' : 'slate' }
    return { label: `No reader · ${durationWords(idle)}`, color: late ? 'rose' : 'amber', fix: late ? 'approval' : 'you' }
  }
  if (s.replica) return { label: 'Streaming', color: 'teal' }
  if (s.lagBytes >= BEHIND_BYTES || s.retainedBytes >= set.keepGb * 1024 ** 3) {
    return { label: 'Falling behind', color: 'amber', fix: 'you' }
  }
  return { label: s.lagBytes > 0 ? `Reading · ${bytes(s.lagBytes)} behind` : 'Reading', color: 'teal' }
}

/** The reader in words: the Argus server, else the application and address. */
/*
The tool that reads a slot, from its reader's application_name: the same
table as internal/control/cdc_reader.go, so the page and the bell agree.
*/
const READER_TOOLS: [RegExp, string][] = [
  [/debezium/, 'Debezium'],
  [/hermod/, 'Hermod'],
  [/^pg_\d+_sync_\d+_\d+$/, 'Postgres subscription (copying a table)'],
  [/pg_recvlogical/, 'pg_recvlogical'],
  [/pg_receivewal|pg_receivexlog/, 'pg_receivewal'],
  [/pg_basebackup/, 'pg_basebackup'],
  [/kafka.?connect|connect-cluster/, 'Kafka Connect'],
  [/airbyte/, 'Airbyte'],
  [/fivetran/, 'Fivetran'],
  [/striim/, 'Striim'],
  [/estuary|flow-capture/, 'Estuary Flow'],
  [/peerdb/, 'PeerDB'],
  [/materialize/, 'Materialize'],
  [/sequin/, 'Sequin'],
  [/electric/, 'ElectricSQL'],
  [/maxwell/, 'Maxwell'],
  [/flink/, 'Flink CDC'],
  [/aws.?dms|(^|[^a-z])dms([^a-z]|$)/, 'AWS DMS'],
  [/datastream/, 'Google Datastream'],
  [/goldengate/, 'Oracle GoldenGate'],
  [/qlik|attunity/, 'Qlik Replicate'],
  [/pglogical/, 'pglogical'],
  [/walreceiver|^standby/, 'Streaming standby'],
]

/** The tool that reads a slot; empty when nothing is known. */
export function readerTool(app: string | undefined, slot: string, type: string, plugin?: string): string {
  const a = (app ?? '').trim().toLowerCase()
  if (a) for (const [re, name] of READER_TOOLS) if (re.test(a)) return name
  if (a && plugin === 'pgoutput' && a === slot.toLowerCase()) return 'Postgres subscription'
  if (a) return (app ?? '').trim()
  return type === 'physical' ? 'Streaming standby' : ''
}

/** The tool, with the application name beside it when the two differ: "Hermod (hermod-cdc)". */
export function readerName(app: string | undefined, slot: string, type: string, plugin?: string): string {
  const tool = readerTool(app, slot, type, plugin)
  const a = (app ?? '').trim()
  return !a || a.toLowerCase() === tool.toLowerCase() ? tool : `${tool} (${a})`
}

export function readerWords(s: CDCSlot, opts: { besideName?: boolean } = {}): { who: string; note: string } {
  const where = s.readerHost || s.readerAddr || ''
  // A subscription's table-copy worker reads as its own slot's name; where the
  // name is already in the next column, saying it twice is all the row shows.
  const sameAsSlot = opts.besideName && (s.readerApp ?? '').trim().toLowerCase() === s.name.toLowerCase()
  const app = !(s.readerApp || s.readerAddr) ? ''
    : sameAsSlot ? readerTool(s.readerApp, s.name, s.type, s.plugin) || s.name
    : readerName(s.readerApp, s.name, s.type, s.plugin)
  const who = s.replica ? `Streaming replica${where ? ` ${where}` : ''}`
    : [app, where].filter(Boolean).join(' at ') || (s.lastReadAt ? 'a reader with no name' : 'Unknown, never seen reading')
  const note = s.replica ? 'made by Argus'
    : !s.active && s.lastReadAt ? `last read ${relTime(s.lastReadAt)}`
    : s.readerUser ? `as ${s.readerUser}` : ''
  return { who, note }
}

/** The slot's WAL trend in words. */
export function trendWords(s: CDCSlot): string {
  if (s.walStatus === 'lost') return 'WAL already removed'
  if (s.growthBph > 1024 ** 2) return `growing ${bytes(s.growthBph)}/h`
  if (s.growthBph < -(1024 ** 2)) return `shrinking ${bytes(-s.growthBph)}/h`
  return 'steady'
}

/** The statement that gives a reader's role a longer wal_sender_timeout;
 *  none when the role is not known, rather than one naming a made-up role. */
export function timeoutSQL(role: string | undefined, timeout: string): string | undefined {
  if (!role) return undefined
  const r = /^[a-z_][a-z0-9_]*$/.test(role) ? role : `"${role.replaceAll('"', '""')}"`
  return `ALTER ROLE ${r} SET wal_sender_timeout = '${timeout}';`
}

/** The same setting in a connection string, URL form and key=value form. */
export function timeoutOption(timeout: string): { url: string; kv: string } {
  return { url: `options=-c%20wal_sender_timeout%3D${timeout}`, kv: `options='-c wal_sender_timeout=${timeout}'` }
}

export interface Problem {
  key: string
  title: string
  detail: string
  /** Who fixes it here; none when the fix is another panel's (Tuning). */
  fix?: FixKind
  /** The statement that fixes it, when there is one, and the database it runs on. */
  sql?: string
  database?: string
}

const pgMajor = (v?: string) => Number((v ?? '').split('.')[0]) || 0

/** The server's problems that are not one slot's: each with its fix. */
export function serverProblems(srv: CDCServer): Problem[] {
  const out: Problem[] = []
  for (const u of srv.unkeyed) {
    const at = u.indexOf(': ')
    const database = at > 0 ? u.slice(0, at) : srv.database
    const table = at > 0 ? u.slice(at + 2) : u
    out.push({
      key: 'unkeyed:' + u, fix: 'approval', database,
      title: `${table} is published without a key${database !== srv.database ? ` (in ${database})` : ''}`,
      detail: 'UPDATE and DELETE on it fail for the application as soon as the publication covers updates. A primary key fixes it for good; REPLICA IDENTITY FULL fixes it now, at the cost of sending whole rows.',
      sql: `ALTER TABLE ${table} REPLICA IDENTITY FULL;`,
    })
  }
  const stranded = srv.slots.filter((s) => !s.goneAt && s.type === 'logical' && s.failover === false && s.walStatus !== 'lost')
  if (pgMajor(srv.version) >= 17 && srv.standbys > 0 && stranded.length > 0) {
    out.push({
      key: 'failover', fix: 'you',
      title: `${stranded.length} logical slot${stranded.length === 1 ? '' : 's'} will not survive a failover`,
      detail: `A standby can take over, but ${stranded.map((s) => s.name).join(', ')} stay${stranded.length === 1 ? 's' : ''} behind. Its reader can make it again with failover = true, or alter it over a replication connection.`,
    })
  }
  const live = srv.slots.filter((s) => !s.goneAt).length
  if (srv.maxSlots > 0 && live >= srv.maxSlots - 1) {
    out.push({
      key: 'max-slots',
      title: `${live} of ${srv.maxSlots} replication slots are in use`,
      detail: 'A new subscription or connector cannot make its slot once all are taken. Raise max_replication_slots under Tuning; it needs a restart.',
    })
  }
  if (srv.keepLimitBytes < 0 && live > 0 && srv.walLevel === 'logical' && pgMajor(srv.version) >= 13) {
    out.push({
      key: 'keep-limit',
      title: 'Nothing stops a slot keeping WAL until the disk is full',
      detail: 'max_slot_wal_keep_size is unlimited. Setting it caps what a forgotten slot can keep; past it the slot is lost instead of Postgres stopping. Set it under Tuning.',
    })
  }
  return out
}

/**
 * The slot to name in the banner: the one keeping the most WAL, since that
 * is what fills the disk; then a lost one, then the longest without a reader.
 */
export function worstSlot(srv: CDCServer, now: number): CDCSlot | undefined {
  const bad = srv.slots.filter((s) => slotStatus(s, srv.settings, now).color === 'rose')
  return bad.sort((a, b) => b.retainedBytes - a.retainedBytes
    || Number(b.walStatus === 'lost') - Number(a.walStatus === 'lost') || idleMs(b, now) - idleMs(a, now))[0]
}

/** The rail's count: the problems, red when a slot is lost or the disk fills within the bell's limit. */
export function cdcCount(srv: CDCView | undefined, now = Date.now()): { text: string; tone?: 'pending' | 'denied' } | undefined {
  if (!srv) return undefined
  if (isLogCDC(srv)) {
    const n = srv.problems.filter((p) => p.severity !== 'info').length
    return n ? { text: String(n), tone: srv.problems.some((p) => p.severity === 'critical') ? 'denied' : 'pending' } : undefined
  }
  if (isMSCDC(srv)) {
    const n = srv.problems.length
    return n ? { text: String(n), tone: srv.problems.some((p) => p.severity === 'critical') ? 'denied' : 'pending' } : undefined
  }
  const slotFixes = srv.slots.filter((s) => slotStatus(s, srv.settings, now).fix && !quieted(s, now)).length
  const n = slotFixes + serverProblems(srv).filter((p) => p.fix === 'approval' && p.key.startsWith('unkeyed')).length
  if (n === 0) return undefined
  const red = srv.slots.some((s) => !s.goneAt && s.walStatus === 'lost')
    || (srv.hoursLeft !== undefined && srv.hoursLeft < srv.settings.fullH)
    || srv.slots.some((s) => slotStatus(s, srv.settings, now).color === 'rose' && !quieted(s, now))
  return { text: String(n), tone: red ? 'denied' : 'pending' }
}
