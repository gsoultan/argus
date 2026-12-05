/*
SQL Server tuning: what its memory and parallelism settings should be on
this server, from its memory and processors, and the statements that set
them and put them back.

Pure and tested (lib/__tests__/mssqlTuning.test.ts), like pgTuning and
mysqlTuning: nothing here runs anything. The Tuning panel shows the advice,
and Apply opens the statements in an editor tab, where the guard, approvals
and the recording apply as to anything typed.

Every setting here is an sp_configure option that RECONFIGURE applies at
once, with no restart. Most are advanced options, which sp_configure only
changes while 'show advanced options' is 1, so the statements turn it on
first and put it back after when it was off. Changing them needs ALTER
SETTINGS (sysadmin and serveradmin hold it). A setting within a fifth of its
recommendation is left alone.
*/

export type Workload = 'web' | 'mixed' | 'reporting'

export interface TuningHost {
  memoryBytes: number
  cpus: number
}

/** The server: its version, edition and sp_configure options in use. */
export interface MSSQLServer {
  /** SERVERPROPERTY('ProductVersion'): "16.0.4135.4". */
  version: string
  /** SERVERPROPERTY('EngineEdition'): 4 is Express. */
  edition: number
  /** value_in_use by option name, as sys.configurations spells it. */
  options: Record<string, number>
}

export interface TuningAdvice {
  name: string
  current: string
  recommended: number
  /** The recommendation in words: "12 GB". */
  words: string
  why: string
  /** Changed only while 'show advanced options' is 1. */
  advanced: boolean
}

export const TUNED = [
  'max server memory (MB)', 'max degree of parallelism', 'cost threshold for parallelism',
  'optimize for ad hoc workloads', 'backup compression default', 'show advanced options',
] as const

/** Reads the options tuning looks at. Any login can read sys.configurations. */
export const OPTIONS_SQL = `SELECT name, CONVERT(bigint, value_in_use) FROM sys.configurations WHERE name IN (${TUNED.map((n) => `N'${n}'`).join(', ')})`
export const SERVER_SQL = `SELECT CONVERT(nvarchar(64), SERVERPROPERTY('ProductVersion')), CONVERT(int, SERVERPROPERTY('EngineEdition'))`

/** What max server memory is until someone sets it: no limit. */
export const UNLIMITED_MB = 2147483647

const MB = 1024 * 1024
const GB = 1024 * MB

export function mbWords(mb: number): string {
  if (!Number.isFinite(mb)) return '?'
  if (mb >= UNLIMITED_MB) return 'no limit'
  if (mb >= 1024) return `${+(mb / 1024).toFixed(1)} GB`
  return `${mb} MB`
}

function close(a: number, b: number): boolean {
  if (a === b) return true
  if (!Number.isFinite(a) || !Number.isFinite(b) || b === 0) return false
  return Math.abs(a - b) / b <= 0.2
}

/**
 * The memory to leave the system and everything outside the buffer pool:
 * 1 GB, then 1 GB for every 4 GB from 4 to 16 GB, and 1 GB for every 8 GB
 * above that. A server with 4 GB or less keeps a quarter.
 */
export function osReserveMB(memoryBytes: number): number {
  const gb = memoryBytes / GB
  if (gb <= 4) return Math.ceil((memoryBytes / MB) / 4)
  const reserve = 1 + Math.min(gb - 4, 12) / 4 + Math.max(gb - 16, 0) / 8
  return Math.ceil(reserve * 1024)
}

/** What to change, for this server and these options. */
export function recommend(host: TuningHost, server: MSSQLServer, workload: Workload = 'mixed'): TuningAdvice[] {
  const o = server.options
  const out: TuningAdvice[] = []
  const mem = host.memoryBytes
  if (!(mem > 0) || !(host.cpus > 0)) return out
  const add = (name: string, want: number, words: string, why: string, advanced = true) => {
    if (!(name in o)) return
    const have = o[name]!
    if (close(have, want)) return
    out.push({ name, current: name === 'max server memory (MB)' ? mbWords(have) : String(have), recommended: want, words, why, advanced })
  }
  const flag = (name: string, want: 0 | 1, why: string, advanced = true) => {
    if (!(name in o) || o[name] === want) return
    out.push({ name, current: o[name] ? 'on' : 'off', recommended: want, words: want ? 'on' : 'off', why, advanced })
  }

  const memMB = Math.floor(mem / MB)
  const maxMem = Math.max(1024, memMB - osReserveMB(mem))
  add('max server memory (MB)', maxMem, mbWords(maxMem),
    `Leaves ${mbWords(memMB - maxMem)} of this server's ${mbWords(memMB)} to the system; with no limit SQL Server takes memory until the system has to page.`)
  if (host.cpus > 1) {
    const dop = Math.min(8, host.cpus)
    add('max degree of parallelism', dop, String(dop),
      `At most ${dop} processors for one query, so one large query cannot hold every processor while others wait.`)
  }
  const threshold = workload === 'reporting' ? 30 : 50
  add('cost threshold for parallelism', threshold, String(threshold),
    'The default of 5 lets small queries go parallel, which costs more than it saves on today’s processors.')
  if (workload !== 'reporting') {
    flag('optimize for ad hoc workloads', 1,
      'Keeps only a stub of a plan used once, so queries run one time do not fill the plan cache.')
  }
  if (server.edition !== 4) {
    flag('backup compression default', 1,
      'Compressed backups are smaller and usually faster, for a little processor time. Argus’s own backups compress either way.', false)
  }
  return out
}

/** The statements that apply advice on this server. */
export function applySql(advice: TuningAdvice[], server: MSSQLServer): string {
  return statements(advice.map((a) => [a.name, a.recommended, a.advanced]), server)
}

/** The statements that put the options back as they were when read. */
export function undoSql(advice: TuningAdvice[], server: MSSQLServer): string {
  return statements(advice.map((a) => [a.name, server.options[a.name] ?? 0, a.advanced]), server)
}

function statements(sets: [string, number, boolean][], server: MSSQLServer): string {
  if (sets.length === 0) return ''
  const hidden = sets.some(([, , adv]) => adv) && server.options['show advanced options'] === 0
  const lines: string[] = []
  if (hidden) lines.push("EXEC sp_configure N'show advanced options', 1;", 'RECONFIGURE;')
  for (const [name, v] of sets) lines.push(`EXEC sp_configure N'${name.replace(/'/g, "''")}', ${Math.trunc(v)};`)
  lines.push('RECONFIGURE;')
  if (hidden) lines.push("EXEC sp_configure N'show advanced options', 0;", 'RECONFIGURE;')
  return lines.join('\n')
}
