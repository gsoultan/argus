import { describe, expect, it } from 'vitest'
import { applySql, canPersist, recommend, undoSql, VARIABLES_SQL, type MySQLServer } from '~/lib/mysqlTuning'

const MB = 1024 ** 2
const GB = 1024 ** 3

// What a fresh MySQL 8.0 reports.
function mysql8(over: Record<string, string> = {}, persisted: string[] = []): MySQLServer {
  return {
    version: '8.0.36',
    variables: {
      innodb_buffer_pool_size: String(128 * MB), innodb_buffer_pool_instances: '1', innodb_redo_log_capacity: String(100 * MB),
      innodb_log_file_size: String(48 * MB), innodb_io_capacity: '200', innodb_io_capacity_max: '2000', innodb_flush_neighbors: '0',
      tmp_table_size: String(16 * MB), max_heap_table_size: String(16 * MB), table_open_cache: '4000', max_connections: '151', ...over,
    },
    persisted: new Set(persisted),
  }
}

// What a fresh MariaDB 10.11 reports: no redo capacity, no instances.
function mariadb(): MySQLServer {
  return {
    version: '10.11.6-MariaDB-0+deb12u1',
    variables: {
      innodb_buffer_pool_size: String(128 * MB), innodb_log_file_size: String(96 * MB), innodb_io_capacity: '200',
      innodb_io_capacity_max: '2000', innodb_flush_neighbors: '1', tmp_table_size: String(16 * MB), max_heap_table_size: String(16 * MB),
      table_open_cache: '2000',
    },
    persisted: new Set(),
  }
}

const host: { memoryBytes: number; cpus: number; storage: 'ssd' | 'hdd' } = { memoryBytes: 16 * GB, cpus: 8, storage: 'ssd' }
const by = (s: MySQLServer, h = host) => Object.fromEntries(recommend(h, s).map((a) => [a.name, a]))

describe('recommend', () => {
  it('gives InnoDB most of the memory, rounded to its chunk', () => {
    const a = by(mysql8())
    expect(a.innodb_buffer_pool_size?.recommended).toBe(String(Math.floor((16 * GB * 0.7) / (128 * MB)) * 128 * MB))
    expect(a.innodb_buffer_pool_size?.words).toBe('11.1 GB')
    expect(a.innodb_buffer_pool_instances?.recommended).toBe('8')
    expect(a.innodb_buffer_pool_instances?.restart).toBe(true)
    // Half on a small server.
    expect(by(mysql8(), { ...host, memoryBytes: 2 * GB }).innodb_buffer_pool_size?.recommended).toBe(String(GB))
  })

  it('sizes the redo log the way the version does, and I/O for the disks', () => {
    const a = by(mysql8())
    expect(a.innodb_redo_log_capacity?.recommended).toBe(String(2 * GB))
    expect(a.innodb_log_file_size).toBeUndefined()
    expect(a.innodb_io_capacity?.recommended).toBe('2000')
    expect(a.innodb_io_capacity_max?.recommended).toBe('4000')
    const m = by(mariadb())
    expect(m.innodb_log_file_size?.restart).toBe(true)
    expect(m.innodb_buffer_pool_instances).toBeUndefined()
    expect(m.innodb_flush_neighbors?.recommended).toBe('0')
    expect(by(mysql8(), { ...host, storage: 'hdd' }).innodb_io_capacity).toBeUndefined()
  })

  it('leaves alone what is already close', () => {
    const tuned = mysql8({ innodb_buffer_pool_size: String(11 * GB), innodb_buffer_pool_instances: '8', innodb_redo_log_capacity: String(2 * GB),
      innodb_io_capacity: '2000', innodb_io_capacity_max: '4000', tmp_table_size: String(64 * MB), max_heap_table_size: String(64 * MB) })
    expect(recommend(host, tuned)).toEqual([])
  })

  it('raises the I/O ceiling before the capacity, so neither statement is refused', () => {
    const names = recommend(host, mysql8({ innodb_io_capacity_max: '2000' })).map((a) => a.name)
    expect(names.indexOf('innodb_io_capacity_max')).toBeLessThan(names.indexOf('innodb_io_capacity'))
  })
})

describe('the statements', () => {
  it('persists on MySQL 8, and undoes to exactly what was read', () => {
    const s = mysql8({}, ['tmp_table_size'])
    const advice = recommend(host, s)
    const apply = applySql(advice, s)
    expect(apply).toContain(`SET PERSIST innodb_buffer_pool_size = ${advice[0]?.recommended};`)
    expect(apply).toContain('SET PERSIST_ONLY innodb_buffer_pool_instances = 8;')
    expect(apply).toContain('Restart the server for innodb_buffer_pool_instances')
    const undo = undoSql(advice, s)
    expect(undo).toContain(`RESET PERSIST IF EXISTS innodb_buffer_pool_size;\nSET GLOBAL innodb_buffer_pool_size = ${128 * MB};`)
    expect(undo).toContain(`SET PERSIST tmp_table_size = ${16 * MB};`)
    expect(undo).toContain('RESET PERSIST IF EXISTS innodb_buffer_pool_instances;')
    expect(undo).not.toContain('SET GLOBAL innodb_buffer_pool_instances')
  })

  it('sets for now on MariaDB, and says what goes in the config file', () => {
    const s = mariadb()
    const advice = recommend(host, s)
    const apply = applySql(advice, s)
    expect(apply).not.toContain('PERSIST')
    expect(apply).toContain('SET GLOBAL innodb_flush_neighbors = 0;')
    expect(apply).not.toContain('SET GLOBAL innodb_log_file_size')
    expect(apply).toMatch(/take effect only from a restart[\s\S]*innodb_log_file_size = /)
    expect(undoSql(advice, s)).toContain('SET GLOBAL innodb_flush_neighbors = 1;')
  })

  it('knows which servers persist', () => {
    expect(canPersist('8.0.36')).toBe(true)
    expect(canPersist('8.4.3')).toBe(true)
    expect(canPersist('5.7.44-log')).toBe(false)
    expect(canPersist('11.4.2-MariaDB')).toBe(false)
    expect(VARIABLES_SQL).toMatch(/^SHOW GLOBAL VARIABLES WHERE Variable_name IN \('innodb_buffer_pool_size'/)
  })
})
