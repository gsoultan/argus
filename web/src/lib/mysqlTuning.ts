/*
MySQL and MariaDB tuning: what the InnoDB memory, redo log and I/O settings,
and the in-memory temporary table limits, should be on this server, from its
memory and disks, and the statements that set them and put them back.

Pure and tested (lib/__tests__/mysqlTuning.test.ts), like pgTuning: nothing
here runs anything. The Tuning panel shows the advice and Apply opens the
statements in an editor tab, where the guard, approvals and the recording
apply as to anything typed.

How a setting is made to last differs:

- MySQL 8.0 and later: SET PERSIST changes it now and in mysqld-auto.cnf;
  SET PERSIST_ONLY writes a setting that takes a restart. Undo is RESET
  PERSIST, or SET PERSIST of the old value when that was persisted too.
- MariaDB and MySQL 5.7: SET GLOBAL changes it until the next restart, and
  a comment says the line to put in the server's config file under
  [mysqld]. A setting that takes a restart is only that comment.

Both need SYSTEM_VARIABLES_ADMIN or SUPER. A setting within a fifth of its
recommendation is left alone.
*/

export type Workload = 'web' | 'mixed' | 'reporting'
export type Storage = 'ssd' | 'hdd'

export interface TuningHost {
  memoryBytes: number
  cpus: number
  storage: Storage
}

/** The server: its version and what it says about its variables. */
export interface MySQLServer {
  /** SELECT VERSION(): "8.0.36", "10.11.6-MariaDB-0+deb12u1". */
  version: string
  /** Variable values by name, as SHOW GLOBAL VARIABLES gives them. */
  variables: Record<string, string>
  /** Names whose value came from SET PERSIST (MySQL 8's variables_info). */
  persisted: Set<string>
}

export interface TuningAdvice {
  name: string
  current: string
  /** As the statement takes it: bytes for sizes, a word for an enum. */
  recommended: string
  /** The recommendation in words: "11 GB". */
  words: string
  why: string
  restart: boolean
}

export const TUNED = [
  'innodb_buffer_pool_size', 'innodb_buffer_pool_instances', 'innodb_redo_log_capacity', 'innodb_log_file_size',
  'innodb_io_capacity', 'innodb_io_capacity_max', 'innodb_flush_neighbors', 'innodb_flush_method',
  'tmp_table_size', 'max_heap_table_size', 'table_open_cache', 'max_connections',
] as const

/** Reads the variables tuning looks at. Any account can. */
export const VARIABLES_SQL = `SHOW GLOBAL VARIABLES WHERE Variable_name IN (${TUNED.map((n) => `'${n}'`).join(', ')})`
export const VERSION_SQL = 'SELECT VERSION()'
/** MySQL 8: which were set with SET PERSIST. Refused on MariaDB, which has no SET PERSIST. */
export const PERSISTED_SQL = `SELECT VARIABLE_NAME FROM performance_schema.variables_info
WHERE VARIABLE_SOURCE = 'PERSISTED' AND VARIABLE_NAME IN (${TUNED.map((n) => `'${n}'`).join(', ')})`

/** Set only at startup: the rest change at once with SET GLOBAL. */
const RESTART = new Set(['innodb_buffer_pool_instances', 'innodb_log_file_size', 'innodb_flush_method'])

const MB = 1024 * 1024
const GB = 1024 * MB

export function isMariaDB(version: string): boolean {
  return /mariadb/i.test(version)
}

/** Whether the server has SET PERSIST: MySQL 8.0 and later. */
export function canPersist(version: string): boolean {
  if (isMariaDB(version)) return false
  const major = Number(/^(\d+)/.exec(version)?.[1] ?? 0)
  return major >= 8
}

export function bytesWords(n: number): string {
  if (!Number.isFinite(n)) return '?'
  if (n >= GB) return `${+(n / GB).toFixed(1)} GB`
  if (n >= MB) return `${Math.round(n / MB)} MB`
  return `${n} bytes`
}

function close(a: number, b: number): boolean {
  if (a === b) return true
  if (!Number.isFinite(a) || !Number.isFinite(b) || b === 0) return false
  return Math.abs(a - b) / b <= 0.2
}

/** What to change, for this server and these variables. */
export function recommend(host: TuningHost, server: MySQLServer, workload: Workload = 'mixed'): TuningAdvice[] {
  const v = server.variables
  const out: TuningAdvice[] = []
  const mem = host.memoryBytes
  if (!(mem > 0) || !(host.cpus > 0)) return out
  const size = (name: string, want: number, why: string) => {
    if (!(name in v)) return
    const have = Number(v[name])
    if (close(have, want)) return
    out.push({ name, current: bytesWords(have), recommended: String(want), words: bytesWords(want), why, restart: RESTART.has(name) })
  }
  const num = (name: string, want: number, why: string) => {
    if (!(name in v) || close(Number(v[name]), want)) return
    out.push({ name, current: v[name] ?? '', recommended: String(want), words: String(want), why, restart: RESTART.has(name) })
  }

  // The buffer pool is InnoDB's cache of tables and indexes; the server
  // rounds it to a multiple of its chunk size times the instances.
  const share = mem < 4 * GB ? 0.5 : 0.7
  const chunk = 128 * MB
  const pool = Math.max(chunk, Math.floor((mem * share) / chunk) * chunk)
  size('innodb_buffer_pool_size', pool,
    `${share * 100}% of this server's ${bytesWords(mem)} for InnoDB's cache of tables and indexes; the rest is for connections and the system.`)
  if (pool >= 8 * GB && !isMariaDB(server.version)) {
    num('innodb_buffer_pool_instances', 8, 'Splits a large buffer pool so connections contend less for it.')
  }
  // The redo log: big enough that checkpoints come from time, not from it
  // filling. MySQL 8.0.30 sizes it as one capacity, older ones per file.
  const redo = (workload === 'reporting' ? 2 : pool >= 8 * GB ? 2 : 1) * GB
  if ('innodb_redo_log_capacity' in v) {
    size('innodb_redo_log_capacity', redo, 'Room for writes between checkpoints, so InnoDB flushes the same pages less often.')
  } else {
    size('innodb_log_file_size', isMariaDB(server.version) ? redo : redo / 2,
      'Room for writes between checkpoints, so InnoDB flushes the same pages less often.')
  }
  if (host.storage === 'ssd') {
    num('innodb_io_capacity_max', 4000, 'The most background writes per second InnoDB may use when it falls behind.')
    num('innodb_io_capacity', 2000, 'SSDs take many more writes per second than the default assumes, so flushing keeps up.')
    num('innodb_flush_neighbors', 0, 'Flushing neighbouring pages together only helps spinning disks.')
  } else {
    num('innodb_io_capacity', 200, 'About what a spinning disk sustains.')
  }
  const tmp = (workload === 'reporting' ? 256 : workload === 'mixed' ? 64 : 32) * MB
  size('tmp_table_size', tmp, 'How large an internal temporary table may grow in memory before it goes to disk.')
  size('max_heap_table_size', tmp, 'The same limit for MEMORY tables; the smaller of the two applies, so they move together.')
  num('table_open_cache', 4000, 'Tables kept open between queries; too few means reopening them all the time.')
  return order(out)
}

/**
 * innodb_io_capacity may not go above innodb_io_capacity_max: when both
 * rise, the ceiling goes first; when both fall, it goes last.
 */
function order(advice: TuningAdvice[]): TuningAdvice[] {
  const cap = advice.find((a) => a.name === 'innodb_io_capacity')
  const max = advice.find((a) => a.name === 'innodb_io_capacity_max')
  if (!cap || !max) return advice
  const rest = advice.filter((a) => a !== cap && a !== max)
  const i = advice.indexOf(cap) < advice.indexOf(max) ? advice.indexOf(cap) : advice.indexOf(max)
  const rising = Number(max.recommended) >= Number(cap.current)
  rest.splice(i, 0, ...(rising ? [max, cap] : [cap, max]))
  return rest
}

function value(a: TuningAdvice): string {
  return /^\d+$/.test(a.recommended) ? a.recommended : `'${a.recommended.replace(/'/g, "''")}'`
}

function oldValue(v: string): string {
  return /^\d+$/.test(v) ? v : `'${v.replace(/'/g, "''")}'`
}

/** The statements that apply advice on this server. */
export function applySql(advice: TuningAdvice[], server: MySQLServer): string {
  if (advice.length === 0) return ''
  const persist = canPersist(server.version)
  const lines: string[] = []
  const later: string[] = []
  for (const a of advice) {
    if (persist) {
      lines.push(`SET ${a.restart ? 'PERSIST_ONLY' : 'PERSIST'} ${a.name} = ${value(a)};`)
    } else if (a.restart) {
      later.push(`--   ${a.name} = ${a.recommended}`)
    } else {
      lines.push(`SET GLOBAL ${a.name} = ${value(a)};`)
    }
  }
  if (!persist) {
    lines.push('-- SET GLOBAL lasts until the next restart. To keep these, add under [mysqld] in the server\'s config file:')
    for (const a of advice) if (!a.restart) lines.push(`--   ${a.name} = ${a.recommended}`)
    if (later.length) lines.push('-- These take effect only from a restart, so they go there too:', ...later)
  }
  const restart = advice.filter((a) => a.restart).map((a) => a.name)
  if (persist && restart.length) lines.push(`-- Restart the server for ${restart.join(', ')} to take effect.`)
  return lines.join('\n')
}

/** The statements that put the settings back as they were when read. */
export function undoSql(advice: TuningAdvice[], server: MySQLServer): string {
  if (advice.length === 0) return ''
  const persist = canPersist(server.version)
  const lines: string[] = []
  for (const a of advice) {
    const old = server.variables[a.name] ?? ''
    if (!persist) {
      lines.push(a.restart ? `-- ${a.name} was ${old}: take it out of the config file if you added it.` : `SET GLOBAL ${a.name} = ${oldValue(old)};`)
      continue
    }
    if (server.persisted.has(a.name)) {
      lines.push(`SET ${a.restart ? 'PERSIST_ONLY' : 'PERSIST'} ${a.name} = ${oldValue(old)};`)
      continue
    }
    lines.push(`RESET PERSIST IF EXISTS ${a.name};`)
    if (!a.restart) lines.push(`SET GLOBAL ${a.name} = ${oldValue(old)};`)
  }
  return lines.join('\n')
}
