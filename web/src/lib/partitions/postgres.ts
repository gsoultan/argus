/*
Postgres's partitions for the Partitions page, read with ordinary recorded
statements as the person's own role: the catalogs show every table and its
partitions at any level. Changes run as the level role, so they need the
table's owner, which Owner and DBA are for what Argus made (and DBA for what
a superuser made).

Postgres cannot turn a table into a partitioned one in place. Splitting an
existing table is one transaction: rename it out of the way, create the
partitioned table under its name with the same columns, copy the rows, put
back its keys, indexes, foreign keys, grants and sequences, commit. The old
table stays, renamed, until someone drops it; nothing is dropped for them.
What the copy cannot carry over (a foreign key pointing at the table, a view
on it) stops it before anything runs.

A dropped partition is a DROP TABLE, so it goes to Argus's Trash for 7 days
with its parent and bound, and Trash attaches it back.
*/

import { pgIdent, pgQualified } from '~/lib/indexes/postgres'
import {
  BIG_COPY, commonNotes, listLiteral, manyNotes, ranges as layRanges, refuse, sizePhrase, sortNotes, specProblem, valueKind,
  type Plan, type Pt, type PtMethod, type PtReport, type PtSpec, type PtTable, type Range, type Step,
} from '~/lib/partitions/model'
import { may, must, num, split, type Collected, type PtAction, type PtDialect, type PtFacts } from '~/lib/partitions/dialect'
import { bytes } from '~/lib/pgPerformance'

type Row = (string | null)[]

const SCHEMAS = `n.nspname NOT IN ('pg_catalog', 'information_schema', 'argus_trash', 'argus_trash_fn', 'argus_auth') AND n.nspname NOT LIKE 'pg\\_%'`

export const PG_PT_SQL = {
  version: `SELECT current_setting('server_version_num')`,

  /** Every table and partitioned table; leaf partitions are read with their parent. */
  tables: `SELECT n.nspname, c.relname, c.relkind::text,
  CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) END,
  CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(greatest(x.reltuples, 0)), 0)::bigint::text FROM pg_partition_tree(c.oid) pt JOIN pg_class x ON x.oid = pt.relid WHERE pt.isleaf)
    ELSE greatest(c.reltuples, 0)::bigint::text END,
  CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(pg_total_relation_size(pt.relid)), 0)::text FROM pg_partition_tree(c.oid) pt)
    ELSE pg_total_relation_size(c.oid)::text END,
  (SELECT i.inhparent::regclass::text FROM pg_inherits i WHERE i.inhrelid = c.oid AND c.relispartition LIMIT 1),
  (SELECT format_type(a.atttypid, a.atttypmod) FROM pg_partitioned_table p JOIN pg_attribute a ON a.attrelid = p.partrelid AND a.attnum = p.partattrs[0] WHERE p.partrelid = c.oid)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND NOT (c.relispartition AND c.relkind = 'r') AND ${SCHEMAS}
ORDER BY 1, 2 LIMIT 3000`,

  /** Every partition with its parent, bound, rows and size. */
  partitions: `SELECT pn.nspname, p.relname, cn.nspname, c.relname, pg_get_expr(c.relpartbound, c.oid), c.relkind::text,
  CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(greatest(x.reltuples, 0)), 0)::bigint::text FROM pg_partition_tree(c.oid) pt JOIN pg_class x ON x.oid = pt.relid WHERE pt.isleaf)
    ELSE greatest(c.reltuples, 0)::bigint::text END,
  CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(pg_total_relation_size(pt.relid)), 0)::text FROM pg_partition_tree(c.oid) pt)
    ELSE pg_total_relation_size(c.oid)::text END,
  coalesce(ts.spcname, '')
FROM pg_inherits i
JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_namespace cn ON cn.oid = c.relnamespace
JOIN pg_class p ON p.oid = i.inhparent JOIN pg_namespace pn ON pn.oid = p.relnamespace
LEFT JOIN pg_tablespace ts ON ts.oid = c.reltablespace
WHERE p.relkind = 'p' AND c.relispartition AND ${SCHEMAS.replace(/n\.nspname/g, 'pn.nspname')}
ORDER BY 1, 2, 4 LIMIT 20000`,

  /** A table's columns: type, NOT NULL, generated, identity, the sequence a serial owns. */
  columns: `SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull::text, (a.attgenerated <> '')::text, (a.attidentity <> '')::text,
  coalesce(pg_get_serial_sequence($1, a.attname), '')
FROM pg_attribute a WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`,

  /** A table's indexes: definition, unique, primary, the constraint they back, key columns, how many key parts. */
  indexes: `SELECT c.relname, pg_get_indexdef(i.indexrelid), i.indisunique::text, i.indisprimary::text,
  coalesce((SELECT k.contype::text FROM pg_constraint k WHERE k.conindid = i.indexrelid AND k.conrelid = i.indrelid LIMIT 1), ''),
  coalesce((SELECT string_agg(a.attname, E'\\x1f' ORDER BY x.n) FROM unnest(i.indkey::int2[]) WITH ORDINALITY x(k, n)
     JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = x.k WHERE x.n <= i.indnkeyatts), ''),
  coalesce((SELECT pg_get_constraintdef(k.oid) FROM pg_constraint k WHERE k.conindid = i.indexrelid AND k.conrelid = i.indrelid LIMIT 1), ''),
  i.indnkeyatts::text
FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = $1::regclass ORDER BY 1`,

  /** What a copy could not carry over, or must carry over by hand. */
  facts: `SELECT
  (SELECT string_agg(k.conrelid::regclass::text || ' (' || k.conname || ')', E'\\x1f') FROM pg_constraint k WHERE k.contype = 'f' AND k.confrelid = c.oid AND k.conrelid <> c.oid),
  (SELECT string_agg(DISTINCT v.oid::regclass::text, E'\\x1f') FROM pg_depend d JOIN pg_rewrite r ON r.oid = d.objid JOIN pg_class v ON v.oid = r.ev_class
     WHERE d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid AND v.oid <> c.oid),
  (SELECT string_agg(t.tgname, E'\\x1f') FROM pg_trigger t WHERE t.tgrelid = c.oid AND NOT t.tgisinternal),
  (SELECT count(*) FROM pg_policy p WHERE p.polrelid = c.oid)::text,
  (SELECT string_agg(p.pubname, E'\\x1f') FROM pg_publication_rel pr JOIN pg_publication p ON p.oid = pr.prpubid WHERE pr.prrelid = c.oid),
  (SELECT string_agg(i.inhparent::regclass::text, E'\\x1f') FROM pg_inherits i WHERE i.inhrelid = c.oid),
  (SELECT count(*) FROM pg_inherits i WHERE i.inhparent = c.oid)::text,
  c.relowner::regrole::text, pg_has_role(current_user, c.relowner, 'MEMBER')::text,
  greatest(c.reltuples, 0)::bigint::text, pg_total_relation_size(c.oid)::text, c.relkind::text, current_user::text,
  (SELECT string_agg(k.conname || E'\\x1e' || pg_get_constraintdef(k.oid), E'\\x1f') FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'f'),
  c.relrowsecurity::text
FROM pg_class c WHERE c.oid = $1::regclass`,

  /** The table's grants to others than its owner. */
  grants: `SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE a.grantee::regrole::text END, a.privilege_type, a.is_grantable::text
FROM pg_class c, aclexplode(c.relacl) a WHERE c.oid = $1::regclass AND a.grantee <> c.relowner`,
}

const lit = (v: string) => `'${v.replace(/'/g, "''")}'`
const b = (v: string | null | undefined) => v === 'true' || v === 't'

/** The longest name Postgres keeps: 63 bytes, cut on a character. */
export function pgName(s: string): string {
  const enc = new TextEncoder()
  let out = s
  while (enc.encode(out).length > 63) out = out.slice(0, -1)
  return out
}

/** "RANGE (created_at)" as its method and key. */
export function parsePartKey(def: string): { method?: PtMethod; keyText?: string; columns?: string[] } {
  const m = /^(RANGE|LIST|HASH)\s*\((.*)\)\s*$/is.exec(def.trim())
  if (!m) return {}
  const keyText = m[2]!.trim()
  const parts = keyText.split(',').map((x) => x.trim())
  const plain = parts.every((p) => /^(?:"(?:[^"]|"")+"|[a-z_][a-z0-9_$]*)$/.test(p))
  return {
    method: m[1]!.toLowerCase() as PtMethod, keyText,
    ...(plain ? { columns: parts.map((p) => (p.startsWith('"') ? p.slice(1, -1).replace(/""/g, '"') : p)) } : {}),
  }
}

/** One literal of a bound, without its quotes or cast; MINVALUE and MAXVALUE are open. */
function boundValue(v: string): string | undefined {
  const s = v.trim()
  if (/^(MINVALUE|MAXVALUE)$/i.test(s)) return undefined
  const q = /^'((?:[^']|'')*)'(?:::[\w\s."]+)?$/.exec(s)
  return q ? q[1]!.replace(/''/g, "'") : s
}

/** Splits a bound's list on commas outside quotes. */
function listItems(s: string): string[] {
  const out: string[] = []
  let cur = '', q = false
  for (const c of s) {
    if (c === "'") q = !q
    if (c === ',' && !q) { out.push(cur.trim()); cur = '' } else cur += c
  }
  if (cur.trim()) out.push(cur.trim())
  return out
}

/** pg_get_expr of a partition bound as the page's fields. */
export function parseBound(bound: string): Pick<Pt, 'from' | 'to' | 'values' | 'catchAll'> {
  const s = bound.trim()
  if (/^DEFAULT$/i.test(s)) return { catchAll: true }
  const r = /^FOR VALUES FROM \((.*)\) TO \((.*)\)$/is.exec(s)
  if (r) {
    const a = listItems(r[1]!), z = listItems(r[2]!)
    // A key of several columns keeps its bound whole.
    if (a.length > 1 || z.length > 1) return { from: r[1], to: r[2] }
    return { from: boundValue(a[0] ?? ''), to: boundValue(z[0] ?? '') }
  }
  const l = /^FOR VALUES IN \((.*)\)$/is.exec(s)
  if (l) return { values: listItems(l[1]!).map((v) => boundValue(v) ?? v) }
  return {}
}

export function pgTables(tables: Row[], parts: Row[]): PtTable[] {
  const by = new Map<string, PtTable>()
  const key = (s: string, t: string) => `${s}.${t}`
  for (const r of tables) {
    const k = parsePartKey(r[3] ?? '')
    const t: PtTable = {
      key: key(r[0] ?? '', r[1] ?? ''), schema: r[0] ?? '', name: r[1] ?? '',
      ...(r[2] === 'p' ? { method: k.method ?? 'range', keyText: k.keyText, columns: k.columns, keyType: r[7] ?? undefined } : {}),
      rows: num(r[4]), bytes: num(r[5]), partitions: [], ...(r[6] ? { partitionOf: r[6] } : {}),
    }
    by.set(t.key, t)
  }
  for (const r of parts) {
    const t = by.get(key(r[0] ?? '', r[1] ?? ''))
    if (!t) continue
    const name = r[2] === r[0] ? r[3] ?? '' : `${r[2]}.${r[3]}`
    t.partitions.push({
      name, bound: r[4] ?? '', ...parseBound(r[4] ?? ''), sub: r[5] === 'p', rows: num(r[6]), bytes: num(r[7]),
      ...(r[8] ? { storage: r[8] } : {}),
    })
  }
  for (const t of by.values()) t.partitions.sort(byBound)
  return [...by.values()]
}

/** Ranges in order, then lists by name, the catch-all last. */
function byBound(a: Pt, b: Pt): number {
  if (a.catchAll !== b.catchAll) return a.catchAll ? 1 : -1
  if (a.to !== undefined || b.to !== undefined || a.from !== undefined || b.from !== undefined) {
    if (a.from === undefined && b.from !== undefined) return -1
    if (b.from === undefined && a.from !== undefined) return 1
    const x = Number(a.from), y = Number(b.from)
    if (Number.isFinite(x) && Number.isFinite(y) && a.from !== '' && b.from !== '') return x - y
    return (a.from ?? '').localeCompare(b.from ?? '')
  }
  return a.name.localeCompare(b.name)
}

export function analyzePg(tables: Row[], parts: Row[], version?: number, now = new Date()): PtReport {
  const ts = pgTables(tables, parts)
  const pt = ts.filter((t) => t.method)
  return {
    engine: 'postgres', tables: ts, version,
    notes: sortNotes([...commonNotes(pt, now), ...manyNotes(pt, 1000, 'Postgres plans a query over every partition it cannot rule out, so past about a thousand planning and locks get slow.')]),
    truncated: tables.length >= 3000 || parts.length >= 20000,
  }
}

export async function readPgPartitions(collect: Collected): Promise<PtReport> {
  const tables = await must(collect, PG_PT_SQL.tables, 'Postgres refused to list the tables', 3000)
  const parts = await must(collect, PG_PT_SQL.partitions, 'Postgres refused to list the partitions', 20000)
  const v = await may(collect, PG_PT_SQL.version, 1)
  return analyzePg(tables, parts, v?.[0] ? Math.floor(num(v[0][0]) / 10000) : undefined)
}

// ---- Statements ----

const q = (t: { schema?: string; name: string }) => pgQualified(t.schema, t.name)
/** A partition's own name, which may carry its schema. */
const qp = (t: PtTable, p: Pt) => (p.name.includes('.') && !p.name.startsWith('"') ? p.name.split('.').map(pgIdent).join('.') : pgQualified(t.schema, p.name))

/** A bound literal: numbers bare when the key is a number, anything else quoted. */
function boundLit(v: string, type: string | undefined): string {
  return valueKind(type) === 'number' && Number.isFinite(Number(v)) && v.trim() !== '' ? v : lit(v)
}

function rangeSteps(t: { schema?: string; name: string; keyType?: string }, rs: Range[]): Step[] {
  return rs.map((r) => ({
    title: `Partition for ${r.from} up to ${r.to}`,
    sql: `CREATE TABLE ${pgQualified(t.schema, pgName(`${t.name}_${r.suffix}`))} PARTITION OF ${q(t)} FOR VALUES FROM (${boundLit(r.from, t.keyType)}) TO (${boundLit(r.to, t.keyType)});`,
  }))
}

const defaultStep = (t: { schema?: string; name: string }): Step => ({
  title: 'Default partition, for every row no other partition takes',
  sql: `CREATE TABLE ${pgQualified(t.schema, pgName(`${t.name}_default`))} PARTITION OF ${q(t)} DEFAULT;`,
})

/** The warning every add carries when a default partition holds rows. */
function defaultWarning(t: PtTable): string[] {
  const d = t.partitions.find((p) => p.catchAll)
  if (!d) return []
  return [`${t.name} has a default partition${d.rows ? ` holding about ${d.rows.toLocaleString()} rows` : ''}. Postgres reads it to check that none of its rows belongs in a new partition, and refuses if one does: move those rows first.`]
}

function addRanges(t: PtTable, rs: Range[]): Plan {
  if (t.method !== 'range') return refuse(`${t.name} is split by ${t.method}, not by range.`)
  if (t.columns?.length !== 1) return refuse(`${t.name}’s key is ${t.keyText}; ranges of a key of several columns or an expression are added in a query tab.`)
  return { steps: rangeSteps(t, rs), warnings: defaultWarning(t) }
}

function addList(t: PtTable, name: string, values: string[]): Plan {
  if (t.method !== 'list') return refuse(`${t.name} is split by ${t.method}, not by lists of values.`)
  const vals = values.map((v) => listLiteral(v, lit, valueKind(t.keyType) === 'number')).join(', ')
  return {
    steps: [{ title: `Partition for ${values.join(', ')}`, sql: `CREATE TABLE ${pgQualified(t.schema, pgName(name))} PARTITION OF ${q(t)} FOR VALUES IN (${vals});` }],
    warnings: defaultWarning(t),
  }
}

function addCatchAll(t: PtTable): Plan {
  if (t.method === 'hash') return refuse('A table split by hash has no default partition: every row has a bucket.')
  if (t.partitions.some((p) => p.catchAll)) return refuse(`${t.name} already has a default partition.`)
  return { steps: [defaultStep(t)] }
}

function partitionActions(t: PtTable, p: Pt): PtAction[] {
  const out: PtAction[] = [{
    key: 'detach', label: 'Detach',
    hint: 'becomes an ordinary table',
    plan: {
      why: `${p.name} leaves ${t.name} with its rows and stays as an ordinary table, which can be attached again. ${t.name} is locked for a moment.`,
      steps: [{ title: `Detach ${p.name}`, sql: `ALTER TABLE ${q(t)} DETACH PARTITION ${qp(t, p)};` }],
    },
  }]
  if (!p.sub) out.push({
    key: 'truncate', label: 'Empty', hint: 'copy kept in Trash', danger: true,
    plan: {
      destructive: true,
      why: `Every row of ${p.name} goes. A copy goes to Trash for 7 days (up to 1 GB), and Trash puts it back.`,
      steps: [{ title: `Empty ${p.name}`, sql: `TRUNCATE TABLE ${qp(t, p)};` }],
    },
  })
  out.push({
    key: 'drop', label: 'Drop', hint: 'kept in Trash 7 days', danger: true,
    plan: {
      destructive: true,
      why: `${p.name} and its ${p.rows ? `${p.rows.toLocaleString()} ` : ''}rows leave ${t.name}. The partition goes to Trash for 7 days with its bound, and Trash attaches it back.`,
      steps: [{ title: `Drop ${p.name}`, sql: `DROP TABLE ${qp(t, p)};` }],
    },
  })
  return out
}

/** Attaches an existing table as a partition, with the bound given. */
export function pgAttach(t: PtTable, table: string, bound: { from?: string; to?: string; values?: string[]; catchAll?: boolean }): Plan {
  const name = table.trim()
  if (!name) return refuse('Name the table to attach.')
  const qn = name.split('.').map((x) => pgIdent(x.replace(/^"|"$/g, ''))).join('.')
  let spec = ''
  if (bound.catchAll) spec = 'DEFAULT'
  else if (t.method === 'range') {
    if (!bound.from || !bound.to) return refuse('Give where its range starts and ends.')
    spec = `FOR VALUES FROM (${boundLit(bound.from, t.keyType)}) TO (${boundLit(bound.to, t.keyType)})`
  } else if (t.method === 'list') {
    if (!bound.values?.length) return refuse('Give the values it holds.')
    spec = `FOR VALUES IN (${bound.values.map((v) => listLiteral(v, lit, valueKind(t.keyType) === 'number')).join(', ')})`
  } else return refuse('A hash bucket is attached in a query tab, with its modulus and remainder.')
  return {
    why: `Postgres reads every row of ${name} to check it belongs in this partition, and refuses if one does not. A CHECK constraint that already says so skips the read.`,
    steps: [{ title: `Attach ${name}`, sql: `ALTER TABLE ${q(t)} ATTACH PARTITION ${qn} ${spec};` }],
    warnings: defaultWarning(t),
  }
}

// ---- Splitting an existing table ----

interface PgIndex { name: string; def: string; unique: boolean; primary: boolean; contype: string; columns: string[]; keyParts: number; condef: string }
interface PgColumnFacts { name: string; type: string; notNull: boolean; generated: boolean; identity: boolean; serial: string }
interface PgExtra {
  columns: PgColumnFacts[]
  indexes: PgIndex[]
  foreignKeys: { name: string; def: string }[]
  grants: { grantee: string; privilege: string; grantable: boolean }[]
  owner: string
  canOwn: boolean
  user: string
  rows: number
  bytes: number
  publications: string[]
}

export async function readPgFacts(collect: Collected, t: PtTable): Promise<PtFacts> {
  const name = q(t)
  const cols = await must(collect, PG_PT_SQL.columns, 'Could not read the columns', 2000, [name])
  const ix = await must(collect, PG_PT_SQL.indexes, 'Could not read the indexes', 500, [name])
  const f = (await must(collect, PG_PT_SQL.facts, 'Could not read the table', 1, [name]))[0] ?? []
  const g = await may(collect, PG_PT_SQL.grants, 500, [name])
  return pgFacts(t, cols, ix, f, g)
}

/** The facts from the four reads; pure, for tests. */
export function pgFacts(t: PtTable, cols: Row[], ix: Row[], f: Row, grants: Row[] | undefined): PtFacts {
  const columns: PgColumnFacts[] = cols.map((r) => ({ name: r[0] ?? '', type: r[1] ?? '', notNull: b(r[2]), generated: b(r[3]), identity: b(r[4]), serial: r[5] ?? '' }))
  const indexes: PgIndex[] = ix.map((r) => ({
    name: r[0] ?? '', def: r[1] ?? '', unique: b(r[2]), primary: b(r[3]), contype: r[4] ?? '', columns: split(r[5]), condef: r[6] ?? '', keyParts: num(r[7]),
  }))
  const refusals: string[] = [], warnings: string[] = []
  const incoming = split(f[0]), views = split(f[1]), triggers = split(f[2]), policies = num(f[3]), pubs = split(f[4]), parents = split(f[5]), children = num(f[6])
  if (f[11] === 'p') refusals.push(`${t.name} is already partitioned.`)
  if (parents.length) refusals.push(`${t.name} inherits from ${parents.join(', ')}. Split the parent instead, or end the inheritance first.`)
  if (children) refusals.push(`${children} ${children === 1 ? 'table inherits' : 'tables inherit'} from ${t.name}. Old-style inheritance and partitioning do not mix; end it first.`)
  if (incoming.length) refusals.push(`Foreign keys in other tables point at ${t.name}: ${incoming.join(', ')}. They would go on pointing at the old table. Drop them first and add them again after.`)
  if (views.length) refusals.push(`${views.join(', ')} ${views.length === 1 ? 'reads' : 'read'} ${t.name}, and would go on reading the old table. Drop ${views.length === 1 ? 'it' : 'them'} first and create ${views.length === 1 ? 'it' : 'them'} again after.`)
  if (indexes.some((i) => i.contype === 'x')) refusals.push(`${t.name} has an exclusion constraint, which a partitioned table can only have when it includes the key. Change it in a query tab.`)
  if (triggers.length) warnings.push(`Its triggers are not copied: ${triggers.join(', ')}. Create them again on the new table.`)
  if (policies || b(f[14])) warnings.push(`Row-level security${policies ? ` and its ${policies} ${policies === 1 ? 'policy' : 'policies'}` : ''} are not copied. Enable them again on the new table.`)
  if (pubs.length) warnings.push(`It is published in ${pubs.join(', ')}. Add the new table to ${pubs.length === 1 ? 'that publication' : 'those publications'} after, with publish_via_partition_root if subscribers expect one table.`)
  const rows = num(f[9]), size = num(f[10])
  if (size >= BIG_COPY) warnings.push(`It holds ${sizePhrase({ rows, bytes: size })}. The copy needs about ${bytes(size)} of free disk again, and every read and write of ${t.name} waits until it commits.`)
  const owner = f[7] ?? '', user = f[12] ?? ''
  const extra: PgExtra = {
    columns, indexes, owner, canOwn: b(f[8]), user, rows, bytes: size, publications: pubs,
    foreignKeys: split(f[13]).map((x) => { const [name, def] = x.split('\u001e'); return { name: name ?? '', def: def ?? '' } }),
    grants: (grants ?? []).map((r) => ({ grantee: r[0] ?? '', privilege: r[1] ?? '', grantable: b(r[2]) })),
  }
  if (owner && owner !== user && !extra.canOwn) warnings.push(`It belongs to ${owner}; the new table will belong to ${user}, which is not a member of ${owner} and cannot give it back.`)
  if (!grants) warnings.push('Its grants could not be read, so they are not copied.')
  return { columns: columns.map((c) => ({ name: c.name, type: c.type, notNull: c.notNull })), refusals, warnings, extra }
}

/** Adds a column to the first parenthesised list of a definition: PRIMARY KEY (id) → PRIMARY KEY (id, day). */
export function extendFirstList(def: string, col: string): string {
  const open = def.indexOf('(')
  if (open < 0) return def
  let depth = 0
  for (let i = open; i < def.length; i++) {
    const c = def[i]
    if (c === '(') depth++
    else if (c === ')' && --depth === 0) return `${def.slice(0, i)}, ${col}${def.slice(i)}`
  }
  return def
}

/** An index definition moved onto another table, under the name given, or none so Postgres picks a free one. */
export function moveIndexDef(def: string, onto: string, name?: string): string {
  return def.replace(/^CREATE (UNIQUE )?INDEX (?:"(?:[^"]|"")+"|\S+) ON (?:ONLY )?.+? USING /s, (_m, u: string | undefined) => `CREATE ${u ?? ''}INDEX ${name ? `${pgIdent(name)} ` : ''}ON ${onto} USING `)
}

/** What an index of the old table is renamed to, so its name is free for the new one. */
export const oldIndexName = (name: string, i: number) => name.length <= 49 ? `${name}_unpartitioned` : pgName(`${name.slice(0, 40)}_${i}_unpartitioned`)

function partitionBy(s: PtSpec): string {
  const col = pgIdent(s.column)
  return `PARTITION BY ${s.method === 'list' ? 'LIST' : s.method === 'hash' ? 'HASH' : 'RANGE'} (${col})`
}

/** The partitions a spec asks for, on a table of that name. */
function specPartitions(t: { schema?: string; name: string }, s: PtSpec): Step[] {
  const tt = { ...t, keyType: s.columnType }
  if (s.method === 'hash') {
    return Array.from({ length: s.buckets }, (_, i) => ({
      title: `Bucket ${i + 1} of ${s.buckets}`,
      sql: `CREATE TABLE ${pgQualified(t.schema, pgName(`${t.name}_h${i}`))} PARTITION OF ${q(t)} FOR VALUES WITH (MODULUS ${s.buckets}, REMAINDER ${i});`,
    }))
  }
  const out: Step[] = []
  if (s.method === 'list') {
    const numeric = valueKind(s.columnType) === 'number'
    for (const l of s.lists) {
      out.push({ title: `Partition for ${l.values.join(', ')}`, sql: `CREATE TABLE ${pgQualified(t.schema, pgName(`${t.name}_${l.name}`))} PARTITION OF ${q(t)} FOR VALUES IN (${l.values.map((v) => listLiteral(v, lit, numeric)).join(', ')});` })
    }
  } else {
    const rs = layRanges(s.from, s.count, s.unit, s.step)
    if (s.before && rs[0]) out.push({ title: `Everything before ${rs[0].from}`, sql: `CREATE TABLE ${pgQualified(t.schema, pgName(`${t.name}_before`))} PARTITION OF ${q(t)} FOR VALUES FROM (MINVALUE) TO (${boundLit(rs[0].from, s.columnType)});` })
    out.push(...rangeSteps(tt, rs))
  }
  if (s.after) out.push(defaultStep(t))
  return out
}

function methodProblem(m: PtMethod, type: string): string {
  const k = valueKind(type)
  if (m === 'range' && k !== 'date' && k !== 'time' && k !== 'number') return `Ranges here are laid out by date or number; ${type} is neither. Split it by list or hash, or write the ranges in a query tab.`
  return ''
}

function convert(t: PtTable, s: PtSpec, f: PtFacts): Plan {
  const x = f.extra as PgExtra
  if (f.refusals.length) return refuse(f.refusals.join(' '), f.warnings)
  const problem = specProblem(s) || methodProblem(s.method, s.columnType ?? '')
  if (problem) return refuse(problem, f.warnings)
  const col = x.columns.find((c) => c.name === s.column)
  if (!col) return refuse(`${t.name} has no column ${s.column}.`)
  if (col.generated) return refuse(`${s.column} is a generated column; Postgres cannot split by one.`)
  const warnings = [...f.warnings]
  const keys = x.indexes.filter((i) => i.unique && !i.columns.includes(s.column))
  if (keys.length && !s.extendKeys) {
    return refuse(`A primary key or unique index on a partitioned table must include ${s.column}, and ${keys.map((k) => k.name).join(', ')} ${keys.length === 1 ? 'does' : 'do'} not. Allow adding it, or pick a column they include.`, warnings)
  }
  if (keys.some((k) => k.keyParts !== k.columns.length)) return refuse(`${keys.find((k) => k.keyParts !== k.columns.length)!.name} is unique on an expression, which a partitioned table cannot enforce. Change it in a query tab.`, warnings)
  if (keys.length) warnings.push(`${keys.map((k) => k.name).join(', ')} will be unique on ${s.column} too: two rows may then share ${keys.map((k) => `(${k.columns.join(', ')})`).join(', ')} if their ${s.column} differs.`)
  if (!col.notNull && !s.after) warnings.push(`${s.column} may be NULL, and a row with NULL there fits no range or list. With no default partition the copy stops on the first one.`)

  const oldName = pgName(`${t.name}_unpartitioned`)
  const old = pgQualified(t.schema, oldName)
  const nu = q(t)
  const steps: Step[] = [
    { title: 'Start one transaction: all of it holds, or none', sql: 'BEGIN;' },
    { title: 'Wait at most 5 s for the table’s lock, so other queries are never held up longer', sql: "SET LOCAL lock_timeout = '5s';" },
    { title: `Rename the table out of the way, to ${oldName}`, sql: `ALTER TABLE ${nu} RENAME TO ${pgIdent(oldName)};` },
    // Index names are unique in a schema: the old table's give theirs up, so the new ones keep them.
    ...x.indexes.map((i, n) => ({ title: `Rename the old ${i.name} out of the way`, sql: `ALTER INDEX ${pgQualified(t.schema, i.name)} RENAME TO ${pgIdent(oldIndexName(i.name, n))};` })),
    { title: `Create the partitioned ${t.name} with the same columns, defaults and checks`, sql: `CREATE TABLE ${nu} (LIKE ${old} INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING GENERATED INCLUDING IDENTITY INCLUDING STORAGE INCLUDING COMMENTS) ${partitionBy(s)};` },
    ...specPartitions(t, s),
  ]
  const copied = x.columns.filter((c) => !c.generated).map((c) => pgIdent(c.name)).join(', ')
  const overriding = x.columns.some((c) => c.identity) ? ' OVERRIDING SYSTEM VALUE' : ''
  steps.push({ title: `Copy every row${x.rows ? `, about ${x.rows.toLocaleString()}` : ''}`, sql: `INSERT INTO ${nu} (${copied})${overriding} SELECT ${copied} FROM ${old};` })
  const extend = (cols: string[], def: string) => (cols.includes(s.column) ? def : extendFirstList(def, pgIdent(s.column)))
  for (const i of x.indexes) {
    if (i.contype === 'p' || i.contype === 'u') {
      steps.push({ title: `${i.primary ? 'Primary key' : 'Unique constraint'} ${i.name}`, sql: `ALTER TABLE ${nu} ADD CONSTRAINT ${pgIdent(i.name)} ${extend(i.columns, i.condef)};` })
    } else {
      const def = moveIndexDef(i.def, nu, i.name)
      steps.push({ title: `Index ${i.name}`, sql: `${i.unique ? extend(i.columns, def) : def};` })
    }
  }
  for (const k of x.foreignKeys) steps.push({ title: `Foreign key ${k.name}`, sql: `ALTER TABLE ${nu} ADD CONSTRAINT ${pgIdent(k.name)} ${k.def};` })
  for (const c of x.columns) {
    if (c.serial && !c.identity) steps.push({ title: `Keep ${c.serial} with the new table, so dropping the old one leaves it`, sql: `ALTER SEQUENCE ${c.serial} OWNED BY ${nu}.${pgIdent(c.name)};` })
    if (c.identity) steps.push({ title: `Start ${c.name}’s numbering after the copied rows`, sql: `SELECT setval(pg_get_serial_sequence(${lit(nu)}, ${lit(c.name)}), coalesce(max(${pgIdent(c.name)}), 0) + 1, false) FROM ${nu};` })
  }
  for (const g of x.grants) steps.push({ title: `Grant ${g.privilege} to ${g.grantee} as before`, sql: `GRANT ${g.privilege} ON ${nu} TO ${g.grantee}${g.grantable ? ' WITH GRANT OPTION' : ''};` })
  if (x.owner && x.owner !== x.user && x.canOwn) steps.push({ title: `Give it to ${x.owner}, who owned the old one`, sql: `ALTER TABLE ${nu} OWNER TO ${x.owner};` })
  steps.push({ title: 'Commit', sql: 'COMMIT;' })
  return {
    why: `${t.name} keeps its name and its rows; the table as it is now stays beside it as ${oldName} until you drop it. If any step fails, everything is rolled back.`,
    steps, undo: ['ROLLBACK;'], warnings,
  }
}

function create(schema: string | undefined, name: string, columns: string[], s: PtSpec): Plan {
  const problem = specProblem(s) || (s.columnType ? methodProblem(s.method, s.columnType) : '')
  if (problem) return refuse(problem)
  if (!name.trim()) return refuse('Name the table.')
  if (!columns.length) return refuse('Add its columns, one a line: a name and a type.')
  const t = { schema, name: name.trim() }
  return {
    steps: [
      { title: 'Start one transaction', sql: 'BEGIN;' },
      { title: `Create ${t.name}, split by ${s.method}`, sql: `CREATE TABLE ${q(t)} (\n  ${columns.join(',\n  ')}\n) ${partitionBy(s)};` },
      ...specPartitions(t, s),
      { title: 'Commit', sql: 'COMMIT;' },
    ],
    undo: ['ROLLBACK;'],
    warnings: s.method !== 'hash' && !s.after ? ['With no default partition, a row outside every partition is refused.'] : [],
  }
}

export const pgPtDialect: PtDialect = {
  engine: 'postgres',
  catchWord: 'default partition',
  names: true,
  methods: [
    { value: 'range', label: 'Range', hint: 'By date or number: a partition a month, a year, a million ids. Old ranges are dropped whole.' },
    { value: 'list', label: 'List', hint: 'By value: a partition for each region, tenant or status.' },
    { value: 'hash', label: 'Hash', hint: 'Spread evenly over a fixed number of partitions. The number cannot change later without another copy.' },
  ],
  listDefault: true, extendsKeys: true,
  addRanges, addList, addCatchAll, partitionActions,
  tableActions: () => [],
  readFacts: readPgFacts,
  convert, create, methodProblem,
}
