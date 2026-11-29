import { describe, expect, it } from 'vitest'
import { applySql, memValue, recommend, toBytes, TUNING_SQL, type TuningSetting, undoSql } from '~/lib/pgTuning'

const GB = 1024 ** 3

// What a freshly installed Postgres 16 reports, in pg_settings' own units.
function stock(overrides: Partial<Record<string, Partial<TuningSetting>>> = {}): TuningSetting[] {
  const base: [string, string, string, string][] = [
    ['shared_buffers', '16384', '8kB', 'postmaster'],
    ['effective_cache_size', '524288', '8kB', 'user'],
    ['maintenance_work_mem', '65536', 'kB', 'user'],
    ['work_mem', '4096', 'kB', 'user'],
    ['wal_buffers', '512', '8kB', 'postmaster'],
    ['checkpoint_completion_target', '0.9', '', 'sighup'],
    ['min_wal_size', '80', 'MB', 'sighup'],
    ['max_wal_size', '1024', 'MB', 'sighup'],
    ['random_page_cost', '4', '', 'user'],
    ['effective_io_concurrency', '1', '', 'user'],
    ['default_statistics_target', '100', '', 'user'],
    ['max_worker_processes', '8', '', 'postmaster'],
    ['max_parallel_workers', '8', '', 'user'],
    ['max_parallel_workers_per_gather', '2', '', 'user'],
    ['max_parallel_maintenance_workers', '2', '', 'user'],
    ['max_connections', '100', '', 'postmaster'],
    ['huge_pages', 'try', '', 'postmaster'],
  ]
  return base.map(([name, setting, unit, context]) => ({
    name, setting, unit, context, source: 'default', sourcefile: '', ...overrides[name],
  }))
}

const host = { memoryBytes: 16 * GB, cpus: 8, storage: 'ssd' as const }
const names = (s: TuningSetting[]) => recommend(host, s).map((a) => a.name)

describe('recommend', () => {
  it('sizes memory from the server: a quarter for shared_buffers, three quarters assumed cached', () => {
    const advice = recommend(host, stock())
    const by = Object.fromEntries(advice.map((a) => [a.name, a]))
    expect(by.shared_buffers?.recommended).toBe('4GB')
    expect(by.shared_buffers?.current).toBe('128 MB')
    expect(by.shared_buffers?.restart).toBe(true)
    expect(by.effective_cache_size?.recommended).toBe('12GB')
    expect(by.effective_cache_size?.restart).toBe(false)
    expect(by.maintenance_work_mem?.recommended).toBe('1GB')
    expect(by.random_page_cost?.recommended).toBe('1.1')
  })

  // Churning a working server for a few percent is not advice: a value
  // already near its recommendation is left out.
  it('leaves alone what is already close enough', () => {
    const tuned = stock({
      shared_buffers: { setting: String((4 * GB) / 8192) },
      random_page_cost: { setting: '1' },
      checkpoint_completion_target: { setting: '0.85' },
    })
    expect(names(tuned)).not.toContain('shared_buffers')
    expect(names(tuned)).not.toContain('random_page_cost')
    expect(names(tuned)).not.toContain('checkpoint_completion_target')
  })

  it('caps maintenance_work_mem at 2 GB however large the server', () => {
    const big = recommend({ ...host, memoryBytes: 256 * GB }, stock())
    expect(big.find((a) => a.name === 'maintenance_work_mem')?.recommended).toBe('2GB')
  })

  // Spinning disks really do pay for random reads; telling the planner
  // otherwise would make it choose index scans that thrash.
  it('keeps random_page_cost on spinning disks', () => {
    expect(recommend({ ...host, storage: 'hdd' }, stock()).map((a) => a.name)).not.toContain('random_page_cost')
  })

  // work_mem is per sort, per connection: sizing it from memory alone lets
  // a busy server run itself out of memory.
  it('sizes work_mem so every connection fits in memory', () => {
    const wm = (conns: string) => recommend(host, stock({ max_connections: { setting: conns } }))
      .find((a) => a.name === 'work_mem')
    expect(wm('100')?.recommended).toBe('10MB')
    expect(wm('1000')).toBeUndefined() // the 4 MB floor is what it already has
  })

  it('recommends nothing when the server size is unknown', () => {
    expect(recommend({ memoryBytes: 0, cpus: 0, storage: 'ssd' }, stock())).toEqual([])
  })
})

describe('applySql and undoSql', () => {
  it('sets, reloads, and says which settings wait for a restart', () => {
    const advice = recommend(host, stock()).filter((a) => ['shared_buffers', 'work_mem'].includes(a.name))
    expect(applySql(advice)).toBe([
      "ALTER SYSTEM SET shared_buffers = '4GB';",
      "ALTER SYSTEM SET work_mem = '10MB';",
      'SELECT pg_reload_conf();',
      '-- Restart Postgres for shared_buffers to take effect.',
    ].join('\n'))
  })

  // Undo must restore what the server ran before, not the default: a value
  // an earlier ALTER SYSTEM set goes back, one from postgresql.conf is
  // reached again by RESET, and a hidden source file pins the old value.
  it('puts each setting back where it came from', () => {
    const settings = stock({
      shared_buffers: { setting: '65536', source: 'configuration file', sourcefile: '/etc/postgresql/16/main/postgresql.auto.conf' },
      effective_cache_size: { setting: '262144', source: 'configuration file', sourcefile: '/etc/postgresql/16/main/postgresql.conf' },
      maintenance_work_mem: { setting: '131072', source: 'configuration file', sourcefile: '' },
    })
    const advice = recommend(host, settings).filter((a) =>
      ['shared_buffers', 'effective_cache_size', 'maintenance_work_mem', 'work_mem'].includes(a.name))
    expect(undoSql(advice, settings)).toBe([
      "ALTER SYSTEM SET shared_buffers = '65536';",
      'ALTER SYSTEM RESET effective_cache_size;',
      "ALTER SYSTEM SET maintenance_work_mem = '131072';",
      'ALTER SYSTEM RESET work_mem;',
      'SELECT pg_reload_conf();',
    ].join('\n'))
  })

  it('is empty when there is nothing to do', () => {
    expect(applySql([])).toBe('')
    expect(undoSql([], [])).toBe('')
  })
})

describe('units', () => {
  it('reads pg_settings units and writes ALTER SYSTEM values', () => {
    expect(toBytes({ name: '', setting: '16384', unit: '8kB', context: '', source: '', sourcefile: '' })).toBe(128 * 1024 ** 2)
    expect(memValue(4 * GB)).toBe('4GB')
    expect(memValue(1.5 * GB)).toBe('1536MB')
    expect(TUNING_SQL).toContain("'shared_buffers'")
  })
})
