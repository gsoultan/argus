/*
Server settings Argus changes for a DBA through the agent's helper, the
server's postgres account (settings.set; internal/tunnel/pgsettings.go). The
DBA level role is not a superuser, so ALTER SYSTEM typed in the editor is
refused with 42501; the Tuning and Performance panels, and that refusal, offer
to apply the same change this way instead.

The list mirrors PGSystemSettings: what the panels advise on, never a setting
that runs a program, loads code, names a file or decides who may sign in.
The agent checks it again; this copy only decides what to offer.
*/

export const SYSTEM_SETTINGS = new Set([
  'autovacuum', 'autovacuum_analyze_scale_factor', 'autovacuum_max_workers', 'autovacuum_naptime',
  'autovacuum_vacuum_cost_limit', 'autovacuum_vacuum_scale_factor',
  'checkpoint_completion_target', 'checkpoint_timeout',
  'default_statistics_target', 'effective_cache_size', 'effective_io_concurrency',
  'huge_pages', 'idle_in_transaction_session_timeout', 'jit',
  'log_min_duration_statement', 'maintenance_work_mem', 'max_connections',
  'max_parallel_maintenance_workers', 'max_parallel_workers', 'max_parallel_workers_per_gather',
  'max_wal_size', 'max_worker_processes', 'min_wal_size',
  'random_page_cost', 'seq_page_cost', 'shared_buffers', 'statement_timeout',
  'track_activity_query_size', 'track_io_timing', 'wal_buffers', 'work_mem',
])

export interface SettingChange { name: string; value?: string; reset?: boolean }

const VALUE = /^-?[A-Za-z0-9_.]{1,32}$/

/** Strips -- comments, keeping the statements. */
function code(sql: string): string {
  return sql.split('\n').map((l) => l.replace(/--.*$/, '')).join('\n')
}

/**
 * The settings a script changes, when it is nothing but ALTER SYSTEM SET or
 * RESET of settings Argus may change, and an optional pg_reload_conf(). Null
 * for anything else, so only a script that means exactly settings.set is
 * offered as one.
 */
export function systemSettings(sql: string): SettingChange[] | null {
  const stmts = code(sql).split(';').map((s) => s.trim().replace(/\s+/g, ' ')).filter(Boolean)
  const out: SettingChange[] = []
  for (const s of stmts) {
    if (/^SELECT pg_reload_conf\(\s*\)$/i.test(s)) continue
    const set = /^ALTER SYSTEM SET ([a-z_]+) (?:=|TO) (?:'([^']*)'|([^\s']+))$/i.exec(s)
    const reset = /^ALTER SYSTEM RESET ([a-z_]+)$/i.exec(s)
    if (set) {
      const name = set[1]!.toLowerCase()
      const value = set[2] ?? set[3] ?? ''
      if (!SYSTEM_SETTINGS.has(name) || !VALUE.test(value)) return null
      out.push({ name, value })
    } else if (reset) {
      const name = reset[1]!.toLowerCase()
      if (!SYSTEM_SETTINGS.has(name)) return null
      out.push({ name, reset: true })
    } else return null
  }
  if (out.length === 0 || new Set(out.map((c) => c.name)).size !== out.length) return null
  return out
}

/** What settings.set answers. */
export interface SettingsDone { sql: string; tag?: string; restart?: string[] }

/** What to say once settings are changed. */
export function settingsDoneWords(changes: SettingChange[], done?: SettingsDone): string {
  const names = changes.map((c) => c.name).join(', ')
  const restart = done?.restart ?? []
  return restart.length
    ? `Changed ${names} and reloaded. Restart Postgres for ${restart.join(', ')} to take effect.`
    : `Changed ${names}; Postgres reloaded and is using ${changes.length === 1 ? 'it' : 'them'} now.`
}
