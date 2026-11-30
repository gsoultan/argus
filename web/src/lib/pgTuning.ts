/*
Postgres tuning: what each memory, write-ahead log, planner and parallelism
setting should be on this server, from its memory, processors and disks, and
the statements that set it and put it back.

Pure and tested (lib/__tests__/pgTuning.test.ts). Nothing here runs anything:
the Tuning panel shows the advice, and Apply opens the statements in an editor
tab, where the guard, the approval rules and the recording apply as to anything
typed. ALTER SYSTEM needs a superuser or, on Postgres 15 and later, a role
granted ALTER SYSTEM on that parameter; the panel says so rather than offering
something that would fail.

The arithmetic is the widely used one (25% of memory for shared_buffers, 75%
assumed cached, and so on) and every recommendation says why. A setting within
a fifth of its recommendation is left alone: churning a working server for a
few percent is not advice.
*/

import type { SettingChange } from '~/lib/pgSettings'

export type Workload = 'web' | 'mixed' | 'reporting'
export type Storage = 'ssd' | 'hdd'

export interface TuningHost {
  memoryBytes: number
  cpus: number
  storage: Storage
}

/** One row of pg_settings, as TUNING_SQL reads it. */
export interface TuningSetting {
  name: string
  /** In the setting's own unit (unit says which), as pg_settings gives it. */
  setting: string
  unit: string
  /** postmaster: needs a restart; sighup: a reload. */
  context: string
  /** Where the value came from: default, configuration file, ALTER SYSTEM… */
  source: string
  /** The file that set it, when this role may see it; postgresql.auto.conf is ALTER SYSTEM's. */
  sourcefile: string
}

export interface TuningAdvice {
  name: string
  /** The value now, in words: "128 MB". */
  current: string
  /** The value to set, in the form ALTER SYSTEM takes: "4GB". */
  recommended: string
  why: string
  /** A restart is needed before it takes effect. */
  restart: boolean
}

export const TUNED = [
  'shared_buffers', 'effective_cache_size', 'maintenance_work_mem', 'work_mem', 'wal_buffers',
  'checkpoint_completion_target', 'min_wal_size', 'max_wal_size', 'random_page_cost', 'effective_io_concurrency',
  'default_statistics_target', 'max_worker_processes', 'max_parallel_workers', 'max_parallel_workers_per_gather',
  'max_parallel_maintenance_workers', 'max_connections', 'huge_pages',
] as const

/** Reads the settings tuning looks at. Any level can read pg_settings. */
export const TUNING_SQL = `SELECT name, setting, coalesce(unit, ''), context, source, coalesce(sourcefile, '')
FROM pg_settings WHERE name IN (${TUNED.map((n) => `'${n}'`).join(', ')}) ORDER BY name`

export function parseSetting(r: (string | null)[]): TuningSetting {
  return { name: r[0] ?? '', setting: r[1] ?? '', unit: r[2] ?? '', context: r[3] ?? '', source: r[4] ?? '', sourcefile: r[5] ?? '' }
}

const KB = 1024
const MB = 1024 * KB
const GB = 1024 * MB

/** A setting's value in bytes, for one measured in memory units. */
export function toBytes(s: TuningSetting): number {
  const n = Number(s.setting)
  if (!Number.isFinite(n)) return NaN
  const unit: Record<string, number> = { '8kB': 8 * KB, kB: KB, MB, '16MB': 16 * MB, B: 1 }
  return n * (unit[s.unit] ?? 1)
}

/** Bytes as ALTER SYSTEM takes them, rounded down to a whole MB or GB. */
export function memValue(bytes: number): string {
  if (bytes >= GB && bytes % GB === 0) return `${bytes / GB}GB`
  return `${Math.max(1, Math.floor(bytes / MB))}MB`
}

/** Bytes in words. */
export function memWords(bytes: number): string {
  if (!Number.isFinite(bytes)) return '?'
  if (bytes >= GB) return `${+(bytes / GB).toFixed(1)} GB`
  if (bytes >= MB) return `${Math.round(bytes / MB)} MB`
  return `${Math.round(bytes / KB)} kB`
}

function roundMB(bytes: number): number {
  return Math.floor(bytes / MB) * MB
}

/** True when a and b are within a fifth of each other. */
function close(a: number, b: number): boolean {
  if (a === b) return true
  if (!Number.isFinite(a) || !Number.isFinite(b) || b === 0) return false
  return Math.abs(a - b) / b <= 0.2
}

/**
 * What to change, for this server and these settings. Only what differs
 * enough to matter, each with why and whether it needs a restart.
 */
export function recommend(host: TuningHost, settings: TuningSetting[], workload: Workload = 'mixed'): TuningAdvice[] {
  const by = new Map(settings.map((s) => [s.name, s]))
  const out: TuningAdvice[] = []
  const mem = host.memoryBytes
  if (!(mem > 0) || !(host.cpus > 0)) return out

  const memAdvice = (name: string, want: number, why: string) => {
    const s = by.get(name)
    if (!s) return
    const have = toBytes(s)
    if (close(have, want)) return
    out.push({ name, current: memWords(have), recommended: memValue(want), why, restart: s.context === 'postmaster' })
  }
  const numAdvice = (name: string, want: number, why: string) => {
    const s = by.get(name)
    if (!s || close(Number(s.setting), want)) return
    out.push({ name, current: s.setting, recommended: String(want), why, restart: s.context === 'postmaster' })
  }

  const connections = Number(by.get('max_connections')?.setting ?? 100) || 100
  // A quarter of memory, less on a small machine where the OS and the
  // connections need what is left.
  const sb = roundMB(mem < 1 * GB ? mem * 0.15 : mem * 0.25)
  memAdvice('shared_buffers', sb,
    `A quarter of this server's ${memWords(mem)} for Postgres's own cache; the operating system caches the rest.`)
  memAdvice('effective_cache_size', roundMB(mem * 0.75),
    'How much the planner may assume is cached in total. It reserves nothing; too low makes it avoid indexes.')
  memAdvice('maintenance_work_mem', Math.min(2 * GB, roundMB(mem / 16)),
    'Memory for VACUUM, CREATE INDEX and adding foreign keys; more makes them faster.')
  // Per sort or hash, and one query may use several: what is left after the
  // cache, spread over every connection, a few each, and over parallel workers.
  const gather = Math.min(4, Math.max(1, Math.ceil(host.cpus / 2)))
  const perOp = { web: 4, mixed: 3, reporting: 2 }[workload]
  const wm = Math.max(4 * MB, roundMB((mem - sb) / (connections * perOp) / gather))
  memAdvice('work_mem', wm,
    `Memory each sort or hash may use before spilling to disk, sized so ${connections} connections cannot run the server out of memory.`)
  memAdvice('wal_buffers', Math.min(16 * MB, Math.max(64 * KB, roundMB(sb * 0.03))),
    'Write-ahead log kept in memory before it is written; 16 MB is enough for nearly every server.')
  numAdvice('checkpoint_completion_target', 0.9,
    'Spreads each checkpoint\'s writes over most of the interval instead of a burst.')
  memAdvice('min_wal_size', 1 * GB, 'Keeps that much log around for reuse rather than creating new files.')
  memAdvice('max_wal_size', (workload === 'reporting' ? 8 : 4) * GB,
    'Lets checkpoints come from time rather than from the log filling, which writes the same pages less often.')
  if (host.storage === 'ssd') {
    numAdvice('random_page_cost', 1.1,
      'On SSDs a random read costs about the same as a sequential one; the default 4 makes the planner avoid indexes.')
    numAdvice('effective_io_concurrency', 200, 'SSDs serve many reads at once; this lets bitmap scans ask for them.')
  }
  numAdvice('default_statistics_target', workload === 'reporting' ? 500 : 100,
    workload === 'reporting' ? 'Finer statistics for the large, varied queries of reporting.' : 'The standard sample for planning.')
  numAdvice('max_worker_processes', Math.max(8, host.cpus), `One background worker per processor (${host.cpus}).`)
  numAdvice('max_parallel_workers', host.cpus, `Parallel query may use every processor (${host.cpus}).`)
  numAdvice('max_parallel_workers_per_gather', gather, 'Up to half the processors, at most 4, for one query.')
  numAdvice('max_parallel_maintenance_workers', gather, 'Parallel workers for CREATE INDEX and VACUUM.')
  if (sb >= 8 * GB) {
    const hp = by.get('huge_pages')
    if (hp && hp.setting === 'off') {
      out.push({ name: 'huge_pages', current: 'off', recommended: 'try', restart: hp.context === 'postmaster',
        why: 'With a shared_buffers this large, huge pages cut memory overhead; "try" falls back if the kernel has none.' })
    }
  }
  return out
}

/** The statements that apply advice: ALTER SYSTEM for each, then a reload. */
export function applySql(advice: TuningAdvice[]): string {
  if (advice.length === 0) return ''
  const lines = advice.map((a) => `ALTER SYSTEM SET ${a.name} = '${a.recommended.replace(/'/g, "''")}';`)
  const restart = advice.filter((a) => a.restart).map((a) => a.name)
  lines.push('SELECT pg_reload_conf();')
  if (restart.length) lines.push(`-- Restart Postgres for ${restart.join(', ')} to take effect.`)
  return lines.join('\n')
}

/**
 * The statements that put the settings back as they were before applySql.
 * A value an earlier ALTER SYSTEM set is set again; any other is reset, so
 * postgresql.conf or the default applies as before. When the file is hidden
 * from this role and the value is not the default, the old value is set
 * explicitly: the server behaves as before, though it is now pinned.
 *
 * A bare number is in the setting's own unit (8kB blocks for shared_buffers),
 * which is how pg_settings reports it, so the old value goes back unchanged.
 */
export function undoSql(advice: TuningAdvice[], settings: TuningSetting[]): string {
  if (advice.length === 0) return ''
  const lines = undoChanges(advice, settings).map((c) => c.reset
    ? `ALTER SYSTEM RESET ${c.name};`
    : `ALTER SYSTEM SET ${c.name} = '${(c.value ?? '').replace(/'/g, "''")}';`)
  lines.push('SELECT pg_reload_conf();')
  return lines.join('\n')
}

/** What undoSql does, as changes for settings.set (lib/pgSettings). */
export function undoChanges(advice: TuningAdvice[], settings: TuningSetting[]): SettingChange[] {
  const by = new Map(settings.map((s) => [s.name, s]))
  return advice.map((a) => {
    const s = by.get(a.name)
    if (!s || s.source === 'default' || s.source === '') return { name: a.name, reset: true }
    const auto = s.sourcefile.endsWith('postgresql.auto.conf')
    if (s.sourcefile !== '' && !auto) return { name: a.name, reset: true }
    return { name: a.name, value: s.setting }
  })
}

/** What applySql does, as changes for settings.set. */
export function applyChanges(advice: TuningAdvice[]): SettingChange[] {
  return advice.map((a) => ({ name: a.name, value: a.recommended }))
}
