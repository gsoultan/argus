/*
Why a ClickHouse database is heavy, and what to change: the analysis behind
the Performance panel for the clickhouse engine. Pure, so it is tested without
a server. The facts come from the agent's clickhouse.perf (read as the
server's administrator, DBA only; see internal/agent/clickhouse_perf.go),
because the person's own user has, and must have, no access to
system.query_log, system.parts across the server, or its metrics.

ClickHouse is slow for other reasons than a row store. What hurts it most is
how data arrives (many small inserts make many parts, and past
parts_to_delay_insert the server slows inserts down, then refuses them), how
it is laid out (a sorting key that queries do not filter on makes every query
read the whole table), mutations that never finish, replicas that fall behind
or go read-only, and memory and disk. Each finding says what was seen, why it
matters and what to change, as the Postgres and MySQL ones do
(lib/pgPerformance), and stays quiet on numbers too small to mean anything.
*/

import { bytes, count, duration, ms, type Finding, type PoolerTable, type Severity } from '~/lib/pgPerformance'

/** What the agent answers (tunnel.ClickHousePerf). */
export interface ClickHousePerf {
  version: string
  uptime: number
  metrics: Record<string, string>
  events: Record<string, string>
  settings: Record<string, string>
  queries?: PoolerTable
  tables?: PoolerTable
  partitions?: PoolerTable
  merges?: PoolerTable
  mutations?: PoolerTable
  replicas?: PoolerTable
  processes?: PoolerTable
  disks?: PoolerTable
  missing?: string[]
}

export interface CHQuery {
  text: string
  kind: string
  calls: number
  totalMs: number
  avgMs: number
  maxMs: number
  readRows: number
  readBytes: number
  resultRows: number
  writtenRows: number
  maxMemory: number
  failed: number
  /** Of the time every statement listed took. */
  share: number
}

export interface CHTable {
  name: string
  engine: string
  rows: number
  bytes: number
  parts: number
  partitions: number
  compressed: number
  uncompressed: number
  sortingKey: string
  partitionKey: string
}

export interface CHPartition { table: string; id: string; parts: number; rows: number }
export interface CHMutation { table: string; id: string; command: string; created: string; partsToDo: number; failReason: string }
export interface CHReplica { table: string; readonly: boolean; expired: boolean; delay: number; queue: number; total: number; active: number; exception: string }
export interface CHDisk { name: string; path: string; free: number; total: number }

export interface CHReport {
  findings: Finding[]
  countingS: number
  queries: CHQuery[]
  tables: CHTable[]
  memory: { used: number; limit: number }
  parts: number
}

const n = (s: string | undefined) => {
  const v = Number((s ?? '').replace(/^'|'$/g, ''))
  return Number.isFinite(v) ? v : 0
}
const truthy = (v: string | undefined) => ['1', 'true'].includes((v ?? '').toLowerCase())
const pct = (x: number) => `${(x * 100).toFixed(x < 0.1 ? 1 : 0)}%`
/** A name as ClickHouse quotes it: bare when it can be, else in backticks. */
export const chIdent = (s: string) => (/^[A-Za-z_][A-Za-z0-9_]*$/.test(s) ? s : `\`${s.replace(/[\\`]/g, '\\$&')}\``)
const chString = (s: string) => `'${s.replace(/[\\']/g, '\\$&')}'`

/** A table's rows as objects, by the column names the agent sends. */
function objects(t: PoolerTable | undefined): Record<string, string>[] {
  if (!t) return []
  return t.rows.map((r) => Object.fromEntries(t.cols.map((c, i) => [c, r[i] ?? ''])))
}

export function queries(p: ClickHousePerf): CHQuery[] {
  const qs = objects(p.queries).map((r) => ({
    text: r.query ?? '', kind: r.kind ?? '', calls: n(r.calls), totalMs: n(r.total_ms), avgMs: n(r.avg_ms), maxMs: n(r.max_ms),
    readRows: n(r.read_rows), readBytes: n(r.read_bytes), resultRows: n(r.result_rows), writtenRows: n(r.written_rows),
    maxMemory: n(r.max_memory), failed: n(r.failed), share: 0,
  }))
  const total = qs.reduce((a, q) => a + q.totalMs, 0)
  for (const q of qs) q.share = total > 0 ? q.totalMs / total : 0
  return qs
}

export function tables(p: ClickHousePerf): CHTable[] {
  return objects(p.tables).map((r) => ({
    name: r.table ?? '', engine: r.engine ?? '', rows: n(r.rows), bytes: n(r.bytes), parts: n(r.parts), partitions: n(r.partitions),
    compressed: n(r.compressed), uncompressed: n(r.uncompressed), sortingKey: r.sorting_key ?? '', partitionKey: r.partition_key ?? '',
  }))
}

export function partitions(p: ClickHousePerf): CHPartition[] {
  return objects(p.partitions).map((r) => ({ table: r.table ?? '', id: r.partition_id ?? '', parts: n(r.parts), rows: n(r.rows) }))
}

export function mutations(p: ClickHousePerf): CHMutation[] {
  return objects(p.mutations).map((r) => ({
    table: r.table ?? '', id: r.mutation_id ?? '', command: r.command ?? '', created: r.created ?? '',
    partsToDo: n(r.parts_to_do), failReason: r.fail_reason ?? '',
  }))
}

export function replicas(p: ClickHousePerf): CHReplica[] {
  return objects(p.replicas).map((r) => ({
    table: r.table ?? '', readonly: truthy(r.is_readonly), expired: truthy(r.is_session_expired), delay: n(r.absolute_delay),
    queue: n(r.queue_size), total: n(r.total_replicas), active: n(r.active_replicas), exception: r.exception ?? '',
  }))
}

export function disks(p: ClickHousePerf): CHDisk[] {
  return objects(p.disks).map((r) => ({ name: r.name ?? '', path: r.path ?? '', free: n(r.free_space), total: n(r.total_space) }))
}

/** The MergeTree setting, or the server's default for it. */
function partsLimits(p: ClickHousePerf): { delay: number; throw: number } {
  const s = p.settings
  return { delay: n(s['merge_tree.parts_to_delay_insert']) || 1000, throw: n(s['merge_tree.parts_to_throw_insert']) || 3000 }
}

/** The server's memory ceiling: max_server_memory_usage, else the ratio of RAM. */
export function memoryLimit(p: ClickHousePerf): number {
  const set = n(p.settings.max_server_memory_usage)
  if (set > 0) return set
  const ram = n(p.metrics.OSMemoryTotal)
  return ram * (n(p.settings.max_server_memory_usage_to_ram_ratio) || 0.9)
}

/** One statement: why it costs what it does. */
export function diagnoseQuery(q: CHQuery, t?: CHTable): { reasons: string[]; fixes: string[] } {
  const reasons: string[] = []
  const fixes: string[] = []
  const per = Math.max(1, q.calls)
  if (q.share >= 0.2 && q.calls > 0) reasons.push(`It alone takes ${pct(q.share)} of the time statements spent in this database over the last day.`)
  if (q.avgMs >= 1000) reasons.push(`Each run takes ${ms(q.avgMs)} on average (${ms(q.maxMs)} at most).`)
  const readPer = q.readRows / per
  if (q.kind === 'Select' && readPer >= 1_000_000 && (q.resultRows === 0 || q.readRows / Math.max(1, q.resultRows) >= 1000)) {
    reasons.push(`Each run reads about ${count(readPer)} rows (${bytes(q.readBytes / per)}) to answer ${count(q.resultRows / per)}.`)
    fixes.push(t && t.sortingKey
      ? `Filter on the start of the table's sorting key (${t.sortingKey}) so ClickHouse skips the granules it does not need; a data skipping index or a projection helps for other columns.`
      : 'Filter on the start of the table\'s sorting key so ClickHouse skips the granules it does not need; a data skipping index or a projection helps for other columns.')
  }
  if (q.maxMemory >= 4 * 1024 ** 3) {
    reasons.push(`A run used up to ${bytes(q.maxMemory)} of memory.`)
    fixes.push('A GROUP BY or JOIN that holds that much spills to disk with max_bytes_before_external_group_by or join_algorithm = \'grace_hash\', rather than failing at the memory limit.')
  }
  if (q.kind === 'Insert' && q.calls >= 20 && q.writtenRows / per < 1000) {
    reasons.push(`It inserts ${count(q.writtenRows / per)} rows at a time, ${count(q.calls)} times: each insert makes a new part on disk.`)
    fixes.push('Batch inserts to thousands of rows or more, or turn on async_insert so the server batches them.')
  }
  if (q.failed > 0 && q.failed / per >= 0.2) reasons.push(`${count(q.failed)} of ${count(q.calls)} runs failed.`)
  if (reasons.length === 0 && q.share >= 0.05) reasons.push(`It takes ${pct(q.share)} of the statement time here, over ${count(q.calls)} runs.`)
  return { reasons, fixes }
}

/** EXPLAIN of a statement from the log, to see which parts and granules it reads. */
export function explainQuery(q: CHQuery): string {
  return `EXPLAIN indexes = 1\n${q.text.trim().replace(/;\s*$/, '')}`
}

/** The table a statement reads or writes first, by name. */
export function queryTable(text: string): string | undefined {
  const m = /\b(?:FROM|INTO|TABLE)\s+(?:(?:`[^`]+`|[A-Za-z_][A-Za-z0-9_]*)\s*\.\s*)?(`[^`]+`|[A-Za-z_][A-Za-z0-9_]*)/i.exec(text)
  return m?.[1]?.replace(/^`|`$/g, '')
}

const ORDER: Record<Severity, number> = { high: 0, medium: 1, low: 2 }

export function analyzeClickHouse(p: ClickHousePerf): CHReport {
  const out: Finding[] = []
  const add = (f: Finding) => out.push(f)
  const ev = p.events
  const countingS = p.uptime
  const counting = `The server has been counting for ${duration(countingS)}.`
  const qs = queries(p)
  const ts = tables(p)
  const byName = new Map(ts.map((t) => [t.name, t]))
  const limits = partsLimits(p)

  /* Parts: how data arrives */
  const crowded = partitions(p).filter((x) => x.parts >= Math.max(50, limits.delay * 0.3))
  for (const x of crowded.slice(0, 5)) {
    const high = x.parts >= limits.delay * 0.8
    add({
      id: `ch-parts-${x.table}-${x.id}`, severity: high ? 'high' : 'medium', area: 'tables',
      title: `${x.table} has too many parts in one partition`,
      why: `Every insert writes a new part, and background merges join them. Past parts_to_delay_insert (${limits.delay}) parts in one partition ClickHouse slows inserts down, and past parts_to_throw_insert (${limits.throw}) it refuses them with "Too many parts".`,
      evidence: [`Partition ${x.id} holds ${count(x.parts)} active parts for ${count(x.rows)} rows.`],
      fix: 'Insert in fewer, larger batches (thousands of rows or more each), or set async_insert = 1 for the application so the server batches small inserts. A partition key finer than a month or a day also makes many partitions to merge.',
      sql: `OPTIMIZE TABLE ${chIdent(x.table)} PARTITION ID ${chString(x.id)}`,
      target: { table: x.table },
    })
  }
  const asyncOn = truthy(p.settings.async_insert)
  const tiny = ts.filter((t) => t.parts >= 20 && t.rows / Math.max(1, t.parts) < 1000 && !crowded.some((c) => c.table === t.name))
  if (tiny.length && !asyncOn) {
    const inserts = qs.filter((q) => q.kind === 'Insert' && q.calls >= 20 && q.writtenRows / Math.max(1, q.calls) < 1000)
    add({
      id: 'ch-small-inserts', severity: 'medium', area: 'tables', title: 'Inserts arrive in tiny batches',
      why: 'ClickHouse is built for few large inserts. Each insert is a new part on disk that merges have to rewrite, so many small ones cost far more than one large one, and the parts pile up.',
      evidence: [
        ...tiny.slice(0, 3).map((t) => `${t.name}: ${count(t.parts)} parts for ${count(t.rows)} rows, about ${count(t.rows / t.parts)} rows per part.`),
        ...inserts.slice(0, 2).map((q) => `${count(q.calls)} inserts in the last day wrote ${count(q.writtenRows / Math.max(1, q.calls))} rows each.`),
      ],
      fix: 'Batch inserts in the application, or turn on async_insert (and wait_for_async_insert) for its user, so the server collects small inserts into one part.',
      sql: `-- For the application's user (it needs ALTER USER):\n-- ALTER USER app SETTINGS async_insert = 1, wait_for_async_insert = 1\nOPTIMIZE TABLE ${chIdent(tiny[0]!.name)}`,
      target: { table: tiny[0]!.name },
    })
  }
  const delayed = n(ev.DelayedInserts)
  const rejected = n(ev.RejectedInserts)
  if (delayed > 0 || rejected > 0) {
    add({
      id: 'ch-inserts-throttled', severity: rejected > 0 ? 'high' : 'medium', area: 'tables',
      title: rejected > 0 ? 'Inserts have been refused for too many parts' : 'Inserts have been slowed for too many parts',
      why: 'When a partition holds more parts than merges keep up with, ClickHouse first delays each insert, then refuses it. The application sees slow writes, then errors.',
      evidence: [`${count(delayed)} inserts delayed (${ms(n(ev.DelayedInsertsMilliseconds))} in all), ${count(rejected)} refused. ${counting}`],
      fix: 'Insert in larger batches or with async_insert; look for a partition key that splits data too finely.',
    })
  }

  /* Layout */
  for (const t of ts) {
    if (t.partitions >= 1000) {
      add({
        id: `ch-partitions-${t.name}`, severity: t.partitions >= 5000 ? 'high' : 'medium', area: 'tables',
        title: `${t.name} is split into too many partitions`,
        why: 'A partition is a unit of data management, not of filtering. Each one holds its own parts, which never merge across partitions, so thousands of them mean thousands of small parts and slow inserts and startup.',
        evidence: [`${count(t.partitions)} partitions by ${t.partitionKey || 'its partition key'}, ${count(t.parts)} active parts.`],
        fix: 'Partition by month (toYYYYMM) or by day at most, and put finer columns in the sorting key instead.',
        target: { table: t.name },
      })
    }
    if (/MergeTree/.test(t.engine) && (t.sortingKey === '' || t.sortingKey === 'tuple()') && t.rows >= 1_000_000) {
      add({
        id: `ch-nokey-${t.name}`, severity: 'medium', area: 'indexes', title: `${t.name} has no sorting key`,
        why: 'The sorting key is ClickHouse\'s primary index: it lets a query skip the granules it does not need. With ORDER BY tuple() every query reads the whole table.',
        evidence: [`${count(t.rows)} rows, ${bytes(t.bytes)}, ordered by nothing.`],
        fix: 'Make a new table ORDER BY the columns queries filter on most, low cardinality first, and INSERT ... SELECT the data into it.',
        target: { table: t.name },
      })
    }
  }

  /* Mutations */
  const ms_ = mutations(p)
  const failing = ms_.filter((m) => m.failReason)
  for (const m of failing.slice(0, 3)) {
    add({
      id: `ch-mutation-${m.table}-${m.id}`, severity: 'high', area: 'maintenance', title: `A mutation on ${m.table} keeps failing`,
      why: 'An ALTER UPDATE or DELETE rewrites parts in the background. One that fails is retried forever, holds back merges on the parts it has not done, and every later mutation of the table waits behind it.',
      evidence: [`${m.id}: ${m.command}`, `It fails with: ${m.failReason}`, `${count(m.partsToDo)} parts still to do, since ${m.created}.`],
      fix: 'Fix what it fails on, or kill it and run a corrected one.',
      sql: `KILL MUTATION WHERE database = currentDatabase() AND table = ${chString(m.table)} AND mutation_id = ${chString(m.id)}`,
      target: { table: m.table },
    })
  }
  const pendingCount = ms_.length - failing.length
  if (pendingCount >= 5) {
    add({
      id: 'ch-mutations-queued', severity: 'medium', area: 'maintenance', title: `${pendingCount} mutations are waiting`,
      why: 'Every ALTER UPDATE or DELETE rewrites whole parts. Many of them at once compete with merges and inserts for disk and CPU.',
      evidence: ms_.filter((m) => !m.failReason).slice(0, 3).map((m) => `${m.table} ${m.id}: ${m.command} (${count(m.partsToDo)} parts to do)`),
      fix: 'Change rows in fewer, larger mutations; for deletes, lightweight DELETE FROM is cheaper, and a TTL or dropping a partition cheaper still.',
    })
  }

  /* Merges */
  for (const m of objects(p.merges).filter((r) => n(r.elapsed_s) >= 3600).slice(0, 3)) {
    add({
      id: `ch-merge-${m.table}`, severity: 'low', area: 'maintenance', title: `A merge on ${m.table} has run for ${duration(n(m.elapsed_s))}`,
      why: 'A long merge holds its parts and disk space until it ends; while it runs, the parts it joins stay as they are.',
      evidence: [`${count(n(m.parts))} parts, ${bytes(n(m.bytes))}, ${pct(n(m.progress))} done${truthy(m.is_mutation) ? ', for a mutation' : ''}.`],
      fix: 'Usually nothing: large parts take long to merge. If it repeats, look at max_bytes_to_merge_at_max_space_in_pool and the disk\'s speed.',
      target: { table: m.table ?? '' },
    })
  }

  /* Replicas */
  for (const r of replicas(p)) {
    if (r.readonly || r.expired) {
      add({
        id: `ch-replica-ro-${r.table}`, severity: 'high', area: 'setup', title: `${r.table} is read-only on this replica`,
        why: 'A replicated table goes read-only when it loses ClickHouse Keeper (or ZooKeeper): inserts into it fail until the session comes back.',
        evidence: [r.expired ? 'Its Keeper session has expired.' : 'It is read-only.', ...(r.exception ? [`Last error: ${r.exception}`] : [])],
        fix: 'Check that ClickHouse Keeper is up and reachable from this server, then SYSTEM RESTART REPLICA if it does not recover on its own.',
        sql: `SYSTEM RESTART REPLICA ${chIdent(r.table)}`,
        target: { table: r.table },
      })
    } else if (r.delay >= 300 || r.queue >= 100) {
      add({
        id: `ch-replica-lag-${r.table}`, severity: r.delay >= 3600 ? 'high' : 'medium', area: 'setup', title: `${r.table} is behind on this replica`,
        why: 'A replica that is behind answers with old data, and its queue of fetches and merges keeps growing while it catches up.',
        evidence: [`${duration(r.delay)} behind, ${count(r.queue)} tasks queued, ${r.active} of ${r.total} replicas active.`, ...(r.exception ? [`Last error: ${r.exception}`] : [])],
        fix: 'Look at system.replication_queue for what is stuck, and at the network and disk between the replicas.',
        target: { table: r.table },
      })
    }
  }

  /* Memory and disks */
  const used = n(p.metrics.MemoryTracking)
  const limit = memoryLimit(p)
  if (limit > 0 && used / limit >= 0.8) {
    add({
      id: 'ch-memory', severity: used / limit >= 0.9 ? 'high' : 'medium', area: 'memory', title: 'The server is close to its memory limit',
      why: 'Past max_server_memory_usage ClickHouse refuses queries with MEMORY_LIMIT_EXCEEDED rather than swapping.',
      evidence: [`${bytes(used)} of ${bytes(limit)} in use (${pct(used / limit)}).`],
      fix: 'Find the queries holding the most memory (system.processes), and cap them with max_memory_usage per query or user; let large GROUP BY and JOIN spill to disk.',
    })
  }
  const oom = n(ev.QueryMemoryLimitExceeded)
  if (oom > 0) {
    add({
      id: 'ch-oom', severity: 'medium', area: 'memory', title: 'Queries have run out of memory',
      why: 'A query past max_memory_usage, or the server past its limit, fails with MEMORY_LIMIT_EXCEEDED.',
      evidence: [`${count(oom)} queries failed for memory. ${counting}`],
      fix: 'Set max_bytes_before_external_group_by and max_bytes_before_external_sort to half of max_memory_usage so large queries spill to disk instead of failing.',
    })
  }
  for (const d of disks(p).filter((x) => x.total > 0 && x.free / x.total < 0.2)) {
    const left = d.free / d.total
    add({
      id: `ch-disk-${d.name}`, severity: left < 0.1 ? 'high' : 'medium', area: 'setup', title: `Disk ${d.name} is running out of space`,
      why: 'Merges need free space as large as the parts they join. Without it they stop, parts pile up, and inserts are refused.',
      evidence: [`${bytes(d.free)} free of ${bytes(d.total)} (${pct(left)}) at ${d.path}.`],
      fix: 'Free space or add a disk; a TTL that drops old data keeps it from coming back.',
    })
  }

  /* Statements */
  for (const q of qs.filter((x) => x.kind === 'Select' && x.calls > 0).slice(0, 25)) {
    const t = byName.get(queryTable(q.text) ?? '')
    const dx = diagnoseQuery(q, t)
    const heavy = q.share >= 0.2 && q.avgMs >= 500
    const scans = q.readRows / Math.max(1, q.calls) >= 1_000_000 && q.avgMs >= 200
    if (!heavy && !scans) continue
    add({
      id: `ch-query-${out.length}`, severity: heavy && q.avgMs >= 2000 ? 'high' : 'medium', area: 'queries',
      title: 'A query reads far more than it returns',
      why: 'ClickHouse reads only the granules the sorting key and skipping indexes let it skip to; a filter on other columns reads them all.',
      evidence: [q.text.length > 200 ? `${q.text.slice(0, 199)}…` : q.text, ...dx.reasons],
      fix: dx.fixes[0] ?? 'Look at EXPLAIN indexes = 1 for which parts and granules it reads.',
      sql: explainQuery(q),
      ...(t ? { target: { table: t.name } } : {}),
    })
  }
  const failed = qs.filter((q) => q.calls >= 5 && q.failed / q.calls >= 0.5)
  if (failed.length) {
    add({
      id: 'ch-failing-queries', severity: 'low', area: 'queries', title: 'Some statements fail more often than not',
      why: 'A statement that keeps failing costs the server work for nothing and usually means an application error someone has not seen.',
      evidence: failed.slice(0, 3).map((q) => `${count(q.failed)} of ${count(q.calls)} failed: ${q.text.slice(0, 120)}`),
      fix: 'Look at system.query_log\'s exception column for these statements.',
    })
  }

  /* Setup */
  if (p.settings.log_queries !== undefined && !truthy(p.settings.log_queries)) {
    add({
      id: 'ch-no-query-log', severity: 'low', area: 'setup', title: 'Queries are not logged',
      why: 'With log_queries off, system.query_log stays empty, so this panel cannot say which statements are costly.',
      evidence: ['log_queries = 0'],
      fix: 'Turn log_queries on in the default profile (users.xml or a SETTINGS PROFILE); its cost is small.',
    })
  }

  out.sort((a, b) => ORDER[a.severity] - ORDER[b.severity])
  return {
    findings: out, countingS, queries: qs, tables: ts, memory: { used, limit },
    parts: ts.reduce((a, t) => a + t.parts, 0),
  }
}
