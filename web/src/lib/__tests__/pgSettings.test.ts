import { describe, expect, it } from 'vitest'
import { SYSTEM_SETTINGS, settingsDoneWords, systemSettings } from '~/lib/pgSettings'
import { TUNED, applyChanges, applySql, undoChanges, undoSql, type TuningAdvice, type TuningSetting } from '~/lib/pgTuning'

describe('systemSettings', () => {
  // The Performance panel's fix for track_io_timing was refused with 42501 at
  // DBA: ALTER SYSTEM needs a superuser. It must read as one settings.set.
  it('reads the Performance fixes as settings changes', () => {
    expect(systemSettings("ALTER SYSTEM SET track_io_timing = on;\nSELECT pg_reload_conf();"))
      .toEqual([{ name: 'track_io_timing', value: 'on' }])
    expect(systemSettings("ALTER SYSTEM SET log_min_duration_statement = '1s';\nSELECT pg_reload_conf();"))
      .toEqual([{ name: 'log_min_duration_statement', value: '1s' }])
    expect(systemSettings("ALTER SYSTEM SET shared_buffers = '2GB';  -- about a quarter\nALTER SYSTEM SET effective_cache_size = '6GB';\n-- restart"))
      .toEqual([{ name: 'shared_buffers', value: '2GB' }, { name: 'effective_cache_size', value: '6GB' }])
    expect(systemSettings('alter system reset work_mem')).toEqual([{ name: 'work_mem', reset: true }])
  })

  it('refuses anything that is not only settings Argus may change', () => {
    expect(systemSettings("ALTER SYSTEM SET archive_command = 'rm -rf /'; SELECT pg_reload_conf();")).toBeNull()
    expect(systemSettings("ALTER SYSTEM SET shared_preload_libraries = 'pg_stat_statements';")).toBeNull()
    expect(systemSettings("ALTER SYSTEM SET work_mem = '64MB'; DROP TABLE t;")).toBeNull()
    expect(systemSettings("ALTER SYSTEM SET work_mem = 'x y';")).toBeNull()
    expect(systemSettings("ALTER SYSTEM SET work_mem = '4MB'; ALTER SYSTEM SET work_mem = '8MB';")).toBeNull()
    expect(systemSettings('SELECT pg_reload_conf();')).toBeNull()
    expect(systemSettings('')).toBeNull()
  })

  it('covers every setting the Tuning panel advises on', () => {
    for (const name of TUNED) expect(SYSTEM_SETTINGS.has(name)).toBe(true)
  })

  it('says when a restart is still needed', () => {
    const c = [{ name: 'shared_buffers', value: '2GB' }, { name: 'work_mem', value: '8MB' }]
    expect(settingsDoneWords(c, { sql: '', restart: ['shared_buffers'] })).toMatch(/Restart Postgres for shared_buffers/)
    expect(settingsDoneWords(c, { sql: '' })).toMatch(/using them now/)
  })
})

describe('applyChanges and undoChanges', () => {
  const settings: TuningSetting[] = [
    { name: 'shared_buffers', setting: '16384', unit: '8kB', context: 'postmaster', source: 'default', sourcefile: '' },
    { name: 'work_mem', setting: '8192', unit: 'kB', context: 'user', source: 'configuration file', sourcefile: '/var/lib/postgresql/data/postgresql.auto.conf' },
  ]
  const advice: TuningAdvice[] = [
    { name: 'shared_buffers', current: '128 MB', recommended: '2GB', why: '', restart: true },
    { name: 'work_mem', current: '8 MB', recommended: '16MB', why: '', restart: false },
  ]
  // Applied as the postgres account, they must mean what the editor's text says.
  it('match the statements opened in the editor', () => {
    expect(systemSettings(applySql(advice))).toEqual(applyChanges(advice))
    expect(systemSettings(undoSql(advice, settings))).toEqual(undoChanges(advice, settings))
    expect(undoChanges(advice, settings)).toEqual([{ name: 'shared_buffers', reset: true }, { name: 'work_mem', value: '8192' }])
  })
})
