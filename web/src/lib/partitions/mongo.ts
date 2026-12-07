/*
MongoDB has no table partitions. A collection is split in one of two ways,
and this file reads and writes both as the person's own user:

- A time series collection buckets documents by their time field, and with
  expireAfterSeconds drops whole buckets once they are old: the same thing a
  dropped range partition does. It is made with createCollection, or filled
  from an existing collection with $out (MongoDB 7.0.3 and later).
- Sharding spreads a collection over several servers by a shard key. It
  needs a sharded cluster, reached through mongos, and a cluster admin:
  sh.shardCollection runs on the admin database, which an Argus session for
  one database cannot reach. So the command is written out for the person to
  hand over, never run.
*/

import { advise, type Candidate } from '~/lib/partitions/advice'
import { sortNotes, type PtNote } from '~/lib/partitions/model'

export type MongoDoc = Record<string, unknown>

const IDENT = /^[A-Za-z_][A-Za-z0-9_]*$/
const q = (s: string) => JSON.stringify(s)
/** db.name, or db.getCollection("name") when the name is not a plain identifier. */
export const mcoll = (name: string) => IDENT.test(name) ? `db.${name}` : `db.getCollection(${q(name)})`

export function asDoc(v: unknown): MongoDoc | null {
  const d = typeof v === 'string' ? (() => { try { return JSON.parse(v) as unknown } catch { return null } })() : v
  return d && typeof d === 'object' && !Array.isArray(d) ? d as MongoDoc : null
}

const numOf = (v: unknown): number | undefined => {
  if (typeof v === 'number') return v
  const d = asDoc(v)
  const n = d ? Number(d.$numberLong ?? d.$numberInt ?? d.$numberDouble) : Number(v)
  return Number.isFinite(n) ? n : undefined
}

/** Where this session is: a sharded cluster through mongos, a replica set, or one server. */
export type MongoTopology = 'sharded' | 'replica-set' | 'standalone'

export function topologyOf(hello: MongoDoc | null): MongoTopology {
  if (hello?.msg === 'isdbgrid') return 'sharded'
  if (typeof hello?.setName === 'string') return 'replica-set'
  return 'standalone'
}

export interface MongoSeries {
  name: string
  timeField: string
  metaField?: string
  granularity?: string
  bucketSpanS?: number
  expireS?: number
}

/** The time series collections in getCollectionInfos()' answer. */
export function seriesOf(infos: unknown[]): MongoSeries[] {
  const out: MongoSeries[] = []
  for (const raw of infos) {
    const d = asDoc(raw)
    if (!d || d.type !== 'timeseries') continue
    const o = asDoc(d.options) ?? {}
    const ts = asDoc(o.timeseries) ?? {}
    out.push({
      name: String(d.name ?? ''), timeField: String(ts.timeField ?? ''),
      ...(typeof ts.metaField === 'string' ? { metaField: ts.metaField } : {}),
      ...(typeof ts.granularity === 'string' ? { granularity: ts.granularity } : {}),
      ...(numOf(ts.bucketMaxSpanSeconds) !== undefined ? { bucketSpanS: numOf(ts.bucketMaxSpanSeconds) } : {}),
      ...(numOf(o.expireAfterSeconds) !== undefined ? { expireS: numOf(o.expireAfterSeconds) } : {}),
    })
  }
  return out.sort((a, b) => a.name.localeCompare(b.name))
}

/** The plain collections, the ones that could be copied into a time series. */
export function plainOf(infos: unknown[]): string[] {
  return infos.map(asDoc).filter((d): d is MongoDoc => !!d && (d.type === 'collection' || d.type === undefined))
    .map((d) => String(d.name ?? '')).filter((n) => n && !n.startsWith('system.')).sort()
}

/** A sharded collection, from collStats on mongos. */
export interface MongoSharded { name: string; sharded: boolean; shards: string[]; chunks?: number }

export function shardedOf(name: string, stats: MongoDoc | null): MongoSharded {
  const shards = asDoc(stats?.shards)
  return { name, sharded: stats?.sharded === true, shards: shards ? Object.keys(shards).sort() : [], ...(numOf(stats?.nchunks) !== undefined ? { chunks: numOf(stats?.nchunks) } : {}) }
}

/** Whether $out can write a time series: MongoDB 7.0.3 and later. */
export function outMakesSeries(version: string | undefined): boolean {
  const m = /^(\d+)\.(\d+)\.(\d+)/.exec(version ?? '')
  if (!m) return false
  const [a, b, c] = [Number(m[1]), Number(m[2]), Number(m[3])]
  return a > 7 || (a === 7 && (b > 0 || c >= 3))
}

export interface SeriesSpec {
  name: string
  timeField: string
  metaField: string
  granularity: string
  keepDays: number | string
}

const NAME_PROBLEM = (n: string) => !n ? 'Name the new collection.' : n.startsWith('system.') || n.includes('$') || n.length > 120 ? 'Not system., no $, at most 120 characters.' : ''
const FIELD_PROBLEM = (f: string, what: string) => !f ? `Name the ${what}.` : f.startsWith('$') ? `The ${what} cannot start with $.` : ''

/**
 * The commands that copy a collection into a new time series one: one $out
 * aggregation, then collMod for how long to keep documents. $out replaces a
 * collection of that name, so a name in use is refused here.
 */
export function copyToSeries(db: string, from: string, s: SeriesSpec, taken: string[]): { steps: string[]; problem: string } {
  const name = s.name.trim()
  const tf = s.timeField.trim()
  const mf = s.metaField.trim()
  const problem = NAME_PROBLEM(name) || FIELD_PROBLEM(tf, 'time field') || (mf && mf.startsWith('$') ? 'The meta field cannot start with $.' : '')
    || (mf && mf === tf ? 'The meta field cannot be the time field.' : '')
    || (taken.includes(name) ? `${name} already exists, and $out would replace it. Pick a new name.` : '')
    || (name === from ? 'Copy into a new collection; the old one stays as it is until you drop it.' : '')
  if (problem) return { steps: [], problem }
  const ts = [`timeField: ${q(tf)}`, ...(mf ? [`metaField: ${q(mf)}`] : []), ...(s.granularity ? [`granularity: ${q(s.granularity)}`] : [])]
  const steps = [`${mcoll(from)}.aggregate([{ $out: { db: ${q(db)}, coll: ${q(name)}, timeseries: { ${ts.join(', ')} } } }])`]
  if (Number(s.keepDays) > 0) steps.push(`db.runCommand({ collMod: ${q(name)}, expireAfterSeconds: ${Math.round(Number(s.keepDays) * 86400)} })`)
  return { steps, problem: '' }
}

export interface ShardSpec { fields: string[]; hashed: boolean }

/**
 * The command a cluster admin runs on mongos to shard a collection. A hashed
 * key spreads writes evenly; a ranged key keeps nearby values together, and a
 * key that only grows (a time, an ObjectId) sends every insert to one shard.
 */
export function shardLine(db: string, coll: string, s: ShardSpec): { line: string; warning: string } {
  const fields = s.fields.map((f) => f.trim()).filter(Boolean)
  if (!fields.length) return { line: '', warning: '' }
  const key = fields.map((f, i) => `${IDENT.test(f) ? f : q(f)}: ${s.hashed && i === 0 ? '"hashed"' : '1'}`).join(', ')
  const grows = !s.hashed && /^_id$|(^|_)(id|ts|at|on|time|timestamp|created|date|day)$/i.test(fields[0]!)
  return {
    line: `sh.shardCollection(${q(`${db}.${coll}`)}, { ${key} })`,
    warning: grows ? `A ranged key that only grows, such as ${fields[0]}, sends every insert to the last shard. Hash it, or lead with a field that spreads writes.` : '',
  }
}

/** The kind of a value in a sampled document, from its relaxed Extended JSON. */
export function fieldKind(v: unknown): string {
  if (v === null) return 'null'
  if (Array.isArray(v)) return 'array'
  if (typeof v !== 'object') return typeof v
  const k = Object.keys(v as object)[0] ?? ''
  return k === '$date' ? 'date' : k.startsWith('$') ? k.slice(1) : 'object'
}

/**
 * A suggestion for one big collection, from its size and count and the
 * fields of a sampled document: a date field named for when a document
 * happened makes it a time series candidate. Documents that are updated after
 * they are written do not suit one, which only the person knows, so the note
 * says so.
 */
export function mongoAdvice(cs: { name: string; count?: number; bytes?: number; sample: MongoDoc | null; indexed?: string[] }[], now = new Date()): PtNote[] {
  const notes: PtNote[] = []
  for (const c of cs) {
    if (!c.sample) continue
    const cand: Candidate = {
      table: c.name, name: c.name, ...(c.count !== undefined ? { rows: c.count } : {}), ...(c.bytes !== undefined ? { bytes: c.bytes } : {}),
      columns: Object.entries(c.sample).filter(([, v]) => fieldKind(v) === 'date').map(([name]) => ({ name, type: 'date', notNull: true, leadsIndex: c.indexed?.includes(name) ?? false })),
    }
    const n = advise(cand, now, ['month'])
    if (!n || !n.spec) continue
    const field = n.spec.column ?? ''
    notes.push({
      ...n, id: `advise:${c.name}`,
      title: `Make ${c.name} a time series on ${field}`,
      why: `It is big, and its documents carry a time in ${field}. In a time series collection documents are stored in buckets by time, take a fraction of the space, and old ones drop whole once they are past the keep time. It suits documents written once and rarely changed.`,
      evidence: [
        ...(n.evidence ?? []).filter((e) => !e.startsWith('Not read')).map((e) => e.replace(/ rows\b/g, ' documents').replace(' is never NULL', ' holds a date in the sampled document')),
        'Fields are read from one sampled document. Not read at this level: how fast it grows, and which fields queries filter on.',
      ],
    })
  }
  return sortNotes(notes)
}
