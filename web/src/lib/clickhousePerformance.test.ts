import { describe, expect, it } from 'vitest'
import captured from './clickhousePerformance.fixture.json'
import {
  analyzeClickHouse, chIdent, diagnoseQuery, explainQuery, memoryLimit, queries, queryTable, tables,
  type ClickHousePerf,
} from '~/lib/clickhousePerformance'
import type { PoolerTable } from '~/lib/pgPerformance'

// captured is what the agent's clickhouse.perf answered from a real
// ClickHouse 24.8 (TestClickHousePerfIsDBAOnly in
// internal/agent/clickhouse_test.go builds it, and writes it again with
// ARGUS_CH_PERF_FIXTURE set): an items table of 41 parts for 43 rows, from one
// insert per row with merges stopped.
const real = captured as ClickHousePerf

const DAY = 86400
function perf(over: Partial<ClickHousePerf> = {}): ClickHousePerf {
  return {
    version: '24.8.14', uptime: 30 * DAY,
    metrics: { MemoryTracking: String(1024 ** 3), OSMemoryTotal: String(16 * 1024 ** 3), Query: '1' },
    events: {},
    settings: { max_server_memory_usage: '0', max_server_memory_usage_to_ram_ratio: '0.9', log_queries: '1', async_insert: '0',
      'merge_tree.parts_to_delay_insert': '1000', 'merge_tree.parts_to_throw_insert': '3000' },
    ...over,
  }
}
const table = (cols: string[], ...rows: (string | number)[][]): PoolerTable => ({ cols, rows: rows.map((r) => r.map(String)) })
const ids = (p: ClickHousePerf) => analyzeClickHouse(p).findings.map((f) => f.id)
const TABLE_COLS = ['table', 'engine', 'rows', 'bytes', 'parts', 'partitions', 'compressed', 'uncompressed', 'sorting_key', 'primary_key', 'partition_key']
const QUERY_COLS = ['query', 'calls', 'total_ms', 'avg_ms', 'max_ms', 'read_rows', 'read_bytes', 'result_rows', 'written_rows', 'max_memory', 'failed', 'kind', 'last_seen']

describe('reading what the agent sends', () => {
  it('reads columns by name, and shares the time between statements', () => {
    const qs = queries(real)
    expect(qs.length).toBeGreaterThan(0)
    expect(qs.reduce((a, q) => a + q.share, 0)).toBeCloseTo(1)
    const items = tables(real).find((t) => t.name === 'items')!
    expect(items.parts).toBe(41)
    expect(items.rows).toBe(43)
    expect(items.sortingKey).toBe('id')
  })
  it('takes the MergeTree limit, not the obsolete query setting of the same name', () => {
    // system.settings also has a parts_to_delay_insert, always 0; read as the
    // limit it would call every table crowded.
    expect(real.settings.parts_to_delay_insert).toBe('0')
    expect(analyzeClickHouse(real).findings.some((f) => f.id.startsWith('ch-parts-'))).toBe(false)
  })
  it('works the memory limit out of the RAM ratio when no limit is set', () => {
    expect(memoryLimit(perf())).toBeCloseTo(16 * 1024 ** 3 * 0.9)
    expect(memoryLimit(perf({ settings: { max_server_memory_usage: '1000' } }))).toBe(1000)
  })
})

describe('analysis of a real server', () => {
  it('finds the tiny inserts that made 41 parts of 43 rows', () => {
    const f = analyzeClickHouse(real).findings.find((x) => x.id === 'ch-small-inserts')
    expect(f).toBeDefined()
    expect(f!.evidence[0]).toContain('items: 41 parts for 43 rows')
    expect(f!.sql).toBe('OPTIMIZE TABLE items')
    // The statement used to carry ALTER USER app, a user no server has.
    expect(f!.fix).toContain('ALTER USER')
  })
  it('says nothing serious about a healthy disk and memory', () => {
    const r = analyzeClickHouse(real)
    expect(r.findings.filter((f) => f.severity === 'high')).toEqual([])
  })
})

describe('rules', () => {
  it('stays quiet when async_insert batches small inserts already', () => {
    const p = perf({ tables: table(TABLE_COLS, ['t', 'MergeTree', 100, 1000, 50, 1, 0, 0, 'id', 'id', '']) })
    expect(ids(p)).toContain('ch-small-inserts')
    expect(ids({ ...p, settings: { ...p.settings, async_insert: '1' } })).not.toContain('ch-small-inserts')
  })
  it('flags a crowded partition, high near parts_to_delay_insert', () => {
    const cols = ['table', 'partition_id', 'parts', 'rows', 'oldest']
    const medium = analyzeClickHouse(perf({ partitions: table(cols, ['events', '202611', 400, 1e6, '']) })).findings[0]!
    expect(medium.severity).toBe('medium')
    expect(medium.sql).toBe("OPTIMIZE TABLE events PARTITION ID '202611'")
    const high = analyzeClickHouse(perf({ partitions: table(cols, ['events', '202611', 900, 1e6, '']) })).findings[0]!
    expect(high.severity).toBe('high')
  })
  it('says when inserts were refused', () => {
    const f = analyzeClickHouse(perf({ events: { RejectedInserts: '3', DelayedInserts: '10' } })).findings[0]!
    expect(f.id).toBe('ch-inserts-throttled')
    expect(f.severity).toBe('high')
  })
  it('offers to kill a mutation that keeps failing, quoted', () => {
    const cols = ['table', 'mutation_id', 'command', 'created', 'parts_to_do', 'is_done', 'fail_reason', 'failed_at']
    const f = analyzeClickHouse(perf({ mutations: table(cols, ["o'rders", 'mutation_7.txt', 'UPDATE x = 1 WHERE 1', '2026-12-01 00:00:00', 12, 0, 'Cannot parse', '']) })).findings[0]!
    expect(f.severity).toBe('high')
    expect(f.sql).toBe("KILL MUTATION WHERE database = currentDatabase() AND table = 'o\\'rders' AND mutation_id = 'mutation_7.txt'")
  })
  it('flags a read-only replica and one far behind', () => {
    const cols = ['table', 'is_readonly', 'is_session_expired', 'absolute_delay', 'queue_size', 'inserts_in_queue', 'merges_in_queue', 'total_replicas', 'active_replicas', 'exception']
    const p = perf({ replicas: table(cols, ['a', 1, 0, 0, 0, 0, 0, 2, 1, ''], ['b', 0, 0, 7200, 5, 0, 0, 2, 2, '']) })
    const r = analyzeClickHouse(p).findings
    expect(r.find((f) => f.id === 'ch-replica-ro-a')?.severity).toBe('high')
    expect(r.find((f) => f.id === 'ch-replica-lag-b')?.severity).toBe('high')
  })
  it('flags memory near the limit and a nearly full disk', () => {
    const p = perf({
      metrics: { MemoryTracking: String(14 * 1024 ** 3), OSMemoryTotal: String(16 * 1024 ** 3) },
      disks: table(['name', 'path', 'free_space', 'total_space'], ['default', '/var/lib/clickhouse/', 5, 100]),
    })
    expect(ids(p)).toEqual(expect.arrayContaining(['ch-memory', 'ch-disk-default']))
  })
  it('flags a large table with no sorting key, and a partition key too fine', () => {
    const p = perf({ tables: table(TABLE_COLS, ['raw', 'MergeTree', 5e6, 1e9, 10, 1, 0, 0, '', '', ''], ['ev', 'MergeTree', 1e6, 1e8, 2000, 2000, 0, 0, 'id', 'id', 'toDate(ts)']) })
    expect(ids(p)).toEqual(expect.arrayContaining(['ch-nokey-raw', 'ch-partitions-ev']))
  })
  it('finds a query that reads millions of rows to return a few, and explains it', () => {
    const p = perf({
      tables: table(TABLE_COLS, ['hits', 'MergeTree', 1e8, 1e10, 20, 1, 0, 0, 'CounterID, EventDate', 'CounterID', '']),
      queries: table(QUERY_COLS, ['SELECT count() FROM hits WHERE URL LIKE {p1:String}', 10, 40000, 4000, 6000, 1e9, 1e11, 10, 0, 1e8, 0, 'Select', '']),
    })
    const f = analyzeClickHouse(p).findings.find((x) => x.area === 'queries')!
    expect(f.severity).toBe('high')
    expect(f.fix).toContain('CounterID, EventDate')
    expect(f.sql).toBe('EXPLAIN indexes = 1\nSELECT count() FROM hits WHERE URL LIKE {p1:String}')
    expect(f.target).toEqual({ table: 'hits' })
  })
  it('says when queries are not logged', () => {
    expect(ids(perf({ settings: { log_queries: '0' } }))).toContain('ch-no-query-log')
  })
})

describe('helpers', () => {
  it('quotes only what needs it, backslashes too', () => {
    expect(chIdent('events')).toBe('events')
    expect(chIdent('my table')).toBe('`my table`')
    expect(chIdent('a`b\\c')).toBe('`a\\`b\\\\c`')
  })
  it('names the table a statement reads, with or without its database', () => {
    expect(queryTable('SELECT * FROM db.`my t` WHERE 1')).toBe('my t')
    expect(queryTable('INSERT INTO events VALUES')).toBe('events')
    expect(queryTable('SELECT 1')).toBeUndefined()
  })
  it('explains small inserts as the cause of parts', () => {
    const q = queries(perf({ queries: table(QUERY_COLS, ['INSERT INTO t VALUES', 500, 500, 1, 2, 500, 5000, 500, 500, 1000, 0, 'Insert', '']) }))[0]!
    expect(diagnoseQuery(q).fixes.join(' ')).toContain('async_insert')
    expect(explainQuery({ ...q, text: 'SELECT 1;' })).toBe('EXPLAIN indexes = 1\nSELECT 1')
  })
})
