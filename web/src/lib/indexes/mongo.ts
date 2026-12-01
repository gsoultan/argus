/*
MongoDB's indexes for the Indexes page. At DBA the agent's perf read
($collStats and $indexStats, internal/agent/mongo_perf.go) gives every
collection's indexes with their sizes and uses in one answer. Below DBA the
person's own user lists a collection's indexes with getIndexes() when the
collection is opened; sizes and uses then need DBA, and the page says so.
Fixes are mongosh commands for the command line, never run from the page.
*/

import { coll, type MongoPerf } from '~/lib/mongoPerformance'
import { commonNotes, explainUnused, sortNotes, type Ix, type IxColumn, type IxReport, type IxTable } from '~/lib/indexes/model'
import { bytes } from '~/lib/pgPerformance'
import type { UnusedFacts } from '~/lib/indexes/model'

type Doc = Record<string, unknown>

/** A number out of plain or Extended JSON. */
export function num(v: unknown): number | undefined {
  if (typeof v === 'number') return v
  if (v && typeof v === 'object') {
    const d = v as Doc
    for (const k of ['$numberInt', '$numberLong', '$numberDouble']) if (k in d) return Number(d[k])
  }
  return undefined
}

function date(v: unknown): string | undefined {
  if (typeof v === 'string') return v
  if (v && typeof v === 'object' && '$date' in (v as Doc)) {
    const d = (v as Doc).$date
    if (typeof d === 'string') return d
    const n = num(d)
    return n !== undefined ? new Date(n).toISOString() : undefined
  }
  return undefined
}

/** An index key document as columns, in order. */
export function mongoColumns(key: unknown): IxColumn[] {
  if (!key || typeof key !== 'object') return []
  return Object.entries(key as Doc).map(([name, d]) => {
    const n = num(d)
    if (n !== undefined) return { name, ...(n < 0 ? { desc: true } : {}) }
    return { name, special: String(d) }
  })
}

/** One index spec as getIndexes() answers it. */
export function mongoSpec(d: Doc): Ix {
  const ttl = num(d.expireAfterSeconds)
  return {
    name: String(d.name ?? ''), columns: mongoColumns(d.key), primary: d.name === '_id_',
    unique: d.unique === true, sparse: d.sparse === true, hidden: d.hidden === true,
    ...(ttl !== undefined ? { ttlS: ttl } : {}),
    ...(d.partialFilterExpression ? { where: JSON.stringify(d.partialFilterExpression) } : {}),
  }
}

export const mongoDrop = (t: IxTable, i: Ix) => `${coll(t.name)}.dropIndex(${JSON.stringify(i.name)})`

/** The perf answer as tables: every collection with its indexes, sizes and uses. */
export function mongoTablesFromPerf(p: MongoPerf): IxTable[] {
  return p.collections.map((c) => ({
    key: c.name, name: c.name, rows: c.count, dataBytes: c.size,
    indexes: c.indexes.map((i): Ix => ({
      name: i.name, columns: mongoColumns(i.key), primary: i.name === '_id_', unique: i.unique,
      ...(i.ttl ? { ttlS: 0 } : {}), ...(i.partial ? { where: 'partial' } : {}),
      bytes: num(c.indexSize?.[i.name]) ?? 0, reads: num(i.accesses?.ops) ?? 0, lastUsed: date(i.accesses?.since),
    })),
  }))
}

/** Seconds the uses were counted over: since the oldest counter started, which is mongod's start. */
export function mongoCounting(tables: IxTable[], now = Date.now()): number | undefined {
  let oldest = Infinity
  for (const t of tables) for (const i of t.indexes) {
    const s = i.lastUsed ? Date.parse(i.lastUsed) : NaN
    if (Number.isFinite(s) && s < oldest) oldest = s
  }
  return Number.isFinite(oldest) ? Math.max(0, (now - oldest) / 1000) : undefined
}

export function analyzeMongoIndexes(p: MongoPerf, now = Date.now()): IxReport {
  const ts = mongoTablesFromPerf(p)
  const counting = mongoCounting(ts, now)
  // Each index counts from its own "since": one made yesterday has not had
  // the week the unused rule needs, whatever the server's uptime.
  const young = new Set<string>()
  for (const t of ts) for (const i of t.indexes) {
    const s = i.lastUsed ? Date.parse(i.lastUsed) : NaN
    if (Number.isFinite(s) && now - s < 7 * 86400_000) young.add(`unused:${t.key}:${i.name}`)
    delete i.lastUsed
  }
  const notes = commonNotes(ts, { drop: mongoDrop }, counting).filter((x) => !young.has(x.id))
  for (const t of ts) {
    const ib = t.indexes.reduce((a, i) => a + (i.bytes ?? 0), 0)
    if (ib >= 1024 ** 3 && ib > (t.dataBytes ?? 0)) {
      notes.push({
        id: `heavy:${t.key}`, table: t.key, severity: 'low', title: 'Its indexes are bigger than its data',
        why: `${bytes(ib)} of indexes for ${bytes(t.dataBytes ?? 0)} of documents. Indexes compete with documents for the cache; drop unused and covered ones, and merge overlapping ones into one compound index.`,
      })
    }
  }
  return explainUnused(
    { engine: 'mongodb', tables: ts, notes: sortNotes(notes), countingS: counting, readsNote: 'Uses since mongod started, or since the index was made.' },
    mongoUnusedFacts(p),
  )
}

/** Below DBA: the collections are known, each one's indexes once opened. */
export function mongoShallow(names: { name: string; count?: number }[]): IxReport {
  return {
    engine: 'mongodb', notes: [],
    tables: names.map((c) => ({ key: c.name, name: c.name, rows: c.count, indexes: [] })),
    readsNote: 'Sizes and uses need DBA; each collection’s indexes are read when you open it.',
  }
}

/** $indexStats counts on each member: a secondary that serves reads keeps its own. */
export function mongoUnusedFacts(p: MongoPerf): UnusedFacts {
  const repl = (p.server as { repl?: { hosts?: unknown[]; secondary?: boolean } } | undefined)?.repl
  if (p.server && !repl) return { replicaWord: 'secondary', countedSince: 'since mongod started', replicas: 0 }
  if (!repl || !Array.isArray(repl.hosts)) return { replicaWord: 'secondary', countedSince: 'since mongod started' }
  return { replicaWord: 'secondary', countedSince: 'since mongod started', isReplica: repl.secondary === true, replicas: Math.max(0, repl.hosts.length - 1) }
}
