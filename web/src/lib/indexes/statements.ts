/*
What the Indexes page's forms write, one dialect per engine. The forms only
ever produce statements: they run through the session like a typed one
(recorded, approved where that database's changes need approval) or open in
a query tab. Nothing here talks to a server, so it is tested on its own.

No engine changes an index's columns in place, so an edit is steps:
Postgres builds the new index beside the old one, drops the old one and
renames; MySQL does it in one ALTER TABLE; SQL Server rebuilds it with
DROP_EXISTING; MongoDB builds the new one and drops the old.
*/

import { coll } from '~/lib/mongoPerformance'
import { myIdent } from '~/lib/mysqlPerformance'
import { columnsText, leads, sameKey, type Ix, type IxEngine, type IxTable } from '~/lib/indexes/model'
import { pgIdent, pgQualified } from '~/lib/indexes/postgres'

/** One key part: a column, or a MongoDB field with its kind. */
export interface SpecColumn {
  name: string
  desc?: boolean
  special?: string
  /** An expression from an existing index, such as lower(note): written as it is, never quoted. */
  expr?: boolean
}

/** An index as the form edits it. */
export interface IxSpec {
  name: string
  columns: SpecColumn[]
  include: string[]
  unique: boolean
  where: string
  kind: string
  online: boolean
  ttlS?: number
  sparse?: boolean
}

/** A table column the form offers to pick. */
export interface PickColumn { name: string; type?: string; pk?: boolean }

export interface Step { title: string; sql: string }

/** A change the page offers for an index or a table, as statements. */
export interface IxAction { key: string; label: string; hint?: string; steps: Step[] }

export interface IxDialect {
  engine: IxEngine
  /** Kinds to pick from; the first is the default. Empty: the engine has one kind. */
  kinds: { value: string; label: string; hint: string }[]
  /** Building without blocking writes: a switch with its words, or undefined when always so. */
  online?: { hint: string; on: boolean }
  where?: { placeholder: string }
  include: boolean
  /** MongoDB: TTL, sparse and per-field kinds. */
  mongo: boolean
  /** The engine can rename an index (MongoDB cannot). */
  renames: boolean
  defaultName: (t: IxTable, s: Pick<IxSpec, 'columns' | 'kind'>) => string
  create: (t: IxTable, s: IxSpec) => Step[]
  /** The steps from an index to the spec; cleanup runs when the first step fails. */
  edit: (t: IxTable, old: Ix, s: IxSpec) => { steps: Step[]; cleanup?: string[]; why: string }
  rename: (t: IxTable, i: Ix, name: string) => Step[]
  drop: (t: IxTable, i: Ix) => Step[]
  /** Upkeep and "try before dropping" for one index. */
  indexActions: (t: IxTable, i: Ix) => IxAction[]
  tableActions: (t: IxTable) => IxAction[]
}

const PLAIN = /^[\p{L}_][\p{L}\p{N}_$]*$/u

const unquote = (s: string) => {
  const m = /^"(.*)"$/s.exec(s) ?? /^\[(.*)\]$/s.exec(s) ?? /^`(.*)`$/s.exec(s)
  return m ? m[1]!.replace(/""/g, '"').replace(/]]/g, ']').replace(/``/g, '`') : s
}

/** What the form starts from when editing an existing index. */
export function specOf(i: Ix, kinds: IxDialect['kinds']): IxSpec {
  const kind = kinds.find((k) => k.value === (i.kind ?? '').toLowerCase())?.value ?? kinds[0]?.value ?? ''
  return {
    name: i.name,
    columns: i.columns.filter((c) => !c.include).map((c) => {
      const d = / DESC$/i.test(c.name)
      const raw = c.name.replace(/ (ASC|DESC)$/i, '')
      const expr = !PLAIN.test(raw) && !/^(".*"|\[.*\]|`.*`)$/s.test(raw)
      return { name: unquote(raw), ...(c.desc || d ? { desc: true } : {}), ...(c.special ? { special: c.special } : {}), ...(expr ? { expr } : {}) }
    }),
    include: i.columns.filter((c) => c.include).map((c) => unquote(c.name)),
    unique: !!i.unique, where: i.where && i.where !== 'partial' ? i.where : '', kind, online: true,
    ...(i.ttlS !== undefined ? { ttlS: i.ttlS } : {}), ...(i.sparse ? { sparse: true } : {}),
  }
}

/** The spec as an index, to compare with the table's own. */
export const asIx = (s: IxSpec): Ix => ({
  name: s.name, kind: s.kind || undefined, where: s.where || undefined, unique: s.unique,
  columns: [...s.columns.map((c) => ({ name: c.name.toLowerCase(), ...(c.desc ? { desc: true } : {}), ...(c.special ? { special: c.special } : {}) })),
    ...s.include.map((n) => ({ name: n.toLowerCase(), include: true }))],
})

/** Warnings as the form is filled: an index that already does the job, or one this would cover. */
export function overlaps(t: IxTable, s: IxSpec, editing?: Ix): { kind: 'same' | 'covered' | 'covers'; other: Ix; text: string }[] {
  if (!s.columns.length) return []
  const me = asIx(s)
  const norm = (i: Ix): Ix => ({ ...i, kind: i.kind?.toLowerCase(), columns: i.columns.map((c) => ({ ...c, name: unquote(c.name.replace(/ (ASC|DESC)$/i, '')).toLowerCase(), ...(/ DESC$/i.test(c.name) ? { desc: true } : {}) })) })
  const out: { kind: 'same' | 'covered' | 'covers'; other: Ix; text: string }[] = []
  for (const raw of t.indexes) {
    if (raw === editing || raw.name === editing?.name) continue
    const o = norm(raw)
    if (sameKey(me, o)) out.push({ kind: 'same', other: raw, text: `Same as ${raw.name}, which already indexes (${columnsText(raw)}). This one would add its size and a write per insert for nothing.` })
    else if (leads(me, o) && !s.unique) out.push({ kind: 'covered', other: raw, text: `${raw.name} (${columnsText(raw)}) already starts with these columns, so queries can use it.` })
    else if (leads(o, me) && !raw.primary && !raw.unique) out.push({ kind: 'covers', other: raw, text: `This one would cover ${raw.name} (${columnsText(raw)}), which you could then drop.` })
  }
  return out
}

const slug = (cols: SpecColumn[]) => cols.map((c) => c.name.replace(/[^\p{L}\p{N}_]+/gu, '_').replace(/^_+|_+$/g, '')).filter(Boolean).join('_')

// ---- Postgres ----

const pgCol = (c: SpecColumn) => `${!c.expr ? pgIdent(c.name) : /^[\p{L}_][\p{L}\p{N}_$.]*\(.*\)$/su.test(c.name) ? c.name : `(${c.name})`}${c.desc ? ' DESC' : ''}`

function pgCreate(t: IxTable, s: IxSpec, name = s.name): string {
  const include = s.include.length ? ` INCLUDE (${s.include.map((c) => pgIdent(c)).join(', ')})` : ''
  const where = s.where.trim() ? ` WHERE ${s.where.trim()}` : ''
  return `CREATE ${s.unique ? 'UNIQUE ' : ''}INDEX ${s.online ? 'CONCURRENTLY ' : ''}${pgIdent(name)}\n  ON ${pgQualified(t.schema, t.name)} USING ${s.kind || 'btree'} (${s.columns.map(pgCol).join(', ')})${include}${where};`
}

export const pgDialect: IxDialect = {
  engine: 'postgres',
  kinds: [
    { value: 'btree', label: 'B-tree', hint: '=, ranges, order' },
    { value: 'hash', label: 'Hash', hint: '= only' },
    { value: 'gin', label: 'GIN', hint: 'arrays, jsonb, full text' },
    { value: 'gist', label: 'GiST', hint: 'geometry, ranges, nearest' },
    { value: 'brin', label: 'BRIN', hint: 'huge tables in insert order' },
  ],
  online: { hint: 'CONCURRENTLY: slower, but the table keeps taking writes.', on: true },
  where: { placeholder: "status <> 'done'" },
  include: true, mongo: false, renames: true,
  defaultName: (t, s) => `${t.name}_${slug(s.columns)}_idx`.slice(0, 63),
  create: (t, s) => [{ title: 'Create it', sql: pgCreate(t, s) }],
  edit: (t, old, s) => {
    if (sameSpec(specOf(old, pgDialect.kinds), s)) return { steps: pgDialect.rename(t, old, s.name), why: 'Only the name changes, so it is just a rename.' }
    const tmp = `${s.name.slice(0, 59)}_new`
    const q = (n: string) => pgQualified(t.schema, n)
    const steps: Step[] = [
      { title: `Build the new one beside it${s.online ? ', without blocking writes' : ''}`, sql: pgCreate(t, s, tmp) },
      { title: 'Drop the old one once the new one is ready', sql: `DROP INDEX ${s.online ? 'CONCURRENTLY ' : ''}${q(old.name)};` },
      { title: s.name === old.name ? 'Give the new one the old name' : `Give the new one its name`, sql: `ALTER INDEX ${q(tmp)} RENAME TO ${pgIdent(s.name)};` },
    ]
    return { steps, cleanup: [`DROP INDEX ${s.online ? 'CONCURRENTLY ' : ''}IF EXISTS ${q(tmp)};`], why: 'Postgres can’t change an index in place, so Argus swaps it without a gap. If step 1 fails, nothing else runs and the half-built index is removed.' }
  },
  rename: (t, i, name) => [{ title: 'Rename it', sql: `ALTER INDEX ${pgQualified(t.schema, i.name)} RENAME TO ${pgIdent(name)};` }],
  drop: (t, i) => [{ title: 'Drop it, without blocking writes', sql: `DROP INDEX CONCURRENTLY ${pgQualified(t.schema, i.name)};` }],
  indexActions: (t, i) => [{ key: 'reindex', label: 'Reindex', hint: 'CONCURRENTLY', steps: [{ title: `Rebuild ${i.name} without blocking writes`, sql: `REINDEX INDEX CONCURRENTLY ${pgQualified(t.schema, i.name)};` }] }],
  tableActions: (t) => [{ key: 'reindex-table', label: 'Reindex table', steps: [{ title: `Rebuild every index on ${t.key} without blocking writes`, sql: `REINDEX TABLE CONCURRENTLY ${pgQualified(t.schema, t.name)};` }] }],
}

/** Everything but the name is the same. */
export function sameSpec(a: IxSpec, b: IxSpec): boolean {
  const cols = (s: IxSpec) => JSON.stringify([s.columns.map((c) => [c.name.toLowerCase(), !!c.desc, c.special ?? '']), s.include.map((x) => x.toLowerCase())])
  return cols(a) === cols(b) && a.unique === b.unique && a.where.trim() === b.where.trim() && (a.kind || '') === (b.kind || '')
    && (a.ttlS ?? -1) === (b.ttlS ?? -1) && !!a.sparse === !!b.sparse
}

// ---- MySQL and MariaDB ----

const myCol = (c: SpecColumn) => {
  const m = /^(.+)\((\d+)\)$/.exec(c.name)
  return `${m ? `${myIdent(m[1]!)}(${m[2]})` : myIdent(c.name)}${c.desc ? ' DESC' : ''}`
}
const myKind = (s: IxSpec) => (s.kind === 'fulltext' ? 'FULLTEXT ' : s.kind === 'spatial' ? 'SPATIAL ' : s.unique ? 'UNIQUE ' : '')
const myAdd = (s: IxSpec) => `ADD ${myKind(s)}INDEX ${myIdent(s.name)} (${s.columns.map(myCol).join(', ')})`
// FULLTEXT and SPATIAL cannot be built with LOCK=NONE.
const myOnline = (s: IxSpec) => (s.online && s.kind !== 'fulltext' && s.kind !== 'spatial' ? ', ALGORITHM=INPLACE, LOCK=NONE' : '')

export const myDialect: IxDialect = {
  engine: 'mysql',
  kinds: [
    { value: 'btree', label: 'B-tree', hint: '=, ranges, order' },
    { value: 'fulltext', label: 'Full text', hint: 'MATCH … AGAINST' },
    { value: 'spatial', label: 'Spatial', hint: 'geometry' },
  ],
  online: { hint: 'ALGORITHM=INPLACE, LOCK=NONE: the table keeps taking writes (not for full text or spatial).', on: true },
  include: false, mongo: false, renames: true,
  defaultName: (t, s) => `${t.name}_${slug(s.columns)}_idx`.slice(0, 64),
  create: (t, s) => [{ title: 'Create it', sql: `ALTER TABLE ${myIdent(t.name)} ${myAdd(s)}${myOnline(s)};` }],
  edit: (t, old, s) => {
    if (sameSpec(specOf(old, myDialect.kinds), s)) return { steps: myDialect.rename(t, old, s.name), why: 'Only the name changes, so it is just a rename.' }
    return {
      steps: [{ title: 'Drop the old one and add the new one, as one change', sql: `ALTER TABLE ${myIdent(t.name)} DROP INDEX ${myIdent(old.name)}, ${myAdd(s)}${myOnline(s)};` }],
      why: 'MySQL runs the drop and the add as one ALTER TABLE: queries never see the table without an index.',
    }
  },
  rename: (t, i, name) => [{ title: 'Rename it', sql: `ALTER TABLE ${myIdent(t.name)} RENAME INDEX ${myIdent(i.name)} TO ${myIdent(name)};` }],
  drop: (t, i) => [{ title: 'Drop it', sql: `ALTER TABLE ${myIdent(t.name)} DROP INDEX ${myIdent(i.name)};` }],
  indexActions: (t, i) => i.primary ? [] : [i.hidden
    ? { key: 'visible', label: 'Make visible', hint: 'MySQL 8', steps: [{ title: `Let queries use ${i.name} again`, sql: `ALTER TABLE ${myIdent(t.name)} ALTER INDEX ${myIdent(i.name)} VISIBLE;` }] }
    : { key: 'invisible', label: 'Make invisible to test', hint: 'MySQL 8', steps: [{ title: `Stop queries using ${i.name}, keep it up to date`, sql: `ALTER TABLE ${myIdent(t.name)} ALTER INDEX ${myIdent(i.name)} INVISIBLE;` }] }],
  tableActions: (t) => [
    { key: 'analyze', label: 'Analyze table', steps: [{ title: `Refresh ${t.name}’s index statistics`, sql: `ANALYZE TABLE ${myIdent(t.name)};` }] },
    { key: 'optimize', label: 'Rebuild table', hint: 'OPTIMIZE', steps: [{ title: `Rebuild ${t.name} and its indexes`, sql: `OPTIMIZE TABLE ${myIdent(t.name)};` }] },
  ],
}

// ---- SQL Server ----

const br = (s: string) => `[${s.replace(/]/g, ']]')}]`
const msTable = (t: IxTable) => `${br(t.schema ?? 'dbo')}.${br(t.name)}`
const msCreate = (t: IxTable, s: IxSpec, name: string, opts: string[]) => {
  const include = s.include.length ? ` INCLUDE (${s.include.map(br).join(', ')})` : ''
  const where = s.where.trim() ? ` WHERE ${s.where.trim()}` : ''
  const w = [...opts, ...(s.online ? ['ONLINE = ON'] : [])]
  return `CREATE ${s.unique ? 'UNIQUE ' : ''}${(s.kind || 'nonclustered').toUpperCase()} INDEX ${br(name)}\n  ON ${msTable(t)} (${s.columns.map((c) => `${br(c.name)}${c.desc ? ' DESC' : ''}`).join(', ')})${include}${where}${w.length ? ` WITH (${w.join(', ')})` : ''};`
}
const msRename = (t: IxTable, from: string, to: string) => `EXEC sp_rename N'${`${br(t.schema ?? 'dbo')}.${br(t.name)}.${br(from)}`.replace(/'/g, "''")}', N'${to.replace(/'/g, "''")}', N'INDEX';`

export const msDialect: IxDialect = {
  engine: 'mssql',
  kinds: [
    { value: 'nonclustered', label: 'Nonclustered', hint: 'a separate copy of the key' },
    { value: 'clustered', label: 'Clustered', hint: 'the table itself, in key order' },
  ],
  online: { hint: 'ONLINE = ON: the table stays usable. Enterprise and Developer only.', on: false },
  where: { placeholder: "[Status] <> 'done'" },
  include: true, mongo: false, renames: true,
  defaultName: (t, s) => `IX_${t.name}_${slug(s.columns)}`.slice(0, 128),
  create: (t, s) => [{ title: 'Create it', sql: msCreate(t, s, s.name, []) }],
  edit: (t, old, s) => {
    if (sameSpec(specOf(old, msDialect.kinds), s)) return { steps: msDialect.rename(t, old, s.name), why: 'Only the name changes, so it is just a rename.' }
    const steps: Step[] = [{ title: 'Rebuild it with the new key, in one statement', sql: msCreate(t, s, old.name, ['DROP_EXISTING = ON']) }]
    if (s.name !== old.name) steps.push({ title: 'Give it its new name', sql: msRename(t, old.name, s.name) })
    return { steps, why: 'SQL Server rebuilds the index in place with DROP_EXISTING: there is no moment without it.' }
  },
  rename: (t, i, name) => [{ title: 'Rename it', sql: msRename(t, i.name, name) }],
  drop: (t, i) => [{ title: 'Drop it', sql: `DROP INDEX ${br(i.name)} ON ${msTable(t)};` }],
  // Rebuild and Reorganize are SQL Server's own ms.* operations, kept on its page.
  indexActions: (t, i) => i.disabled || i.primary || (i.kind ?? '').toLowerCase() === 'clustered' ? [] : [
    { key: 'disable', label: 'Disable to test', hint: 'Rebuild enables it', steps: [{ title: `Stop using and updating ${i.name}; Rebuild brings it back`, sql: `ALTER INDEX ${br(i.name)} ON ${msTable(t)} DISABLE;` }] },
  ],
  tableActions: () => [],
}

// ---- MongoDB ----

const jq = (s: string) => JSON.stringify(s)
const mongoKey = (s: IxSpec) => `{ ${s.columns.map((c) => `${jq(c.name)}: ${c.special ? jq(c.special) : c.desc ? -1 : 1}`).join(', ')} }`
const mongoName = (cols: SpecColumn[]) => cols.map((c) => `${c.name}_${c.special ?? (c.desc ? -1 : 1)}`).join('_')
function mongoCreate(t: IxTable, s: IxSpec, name: string): string {
  const o: string[] = [`name: ${jq(name)}`]
  if (s.unique) o.push('unique: true')
  if (s.sparse) o.push('sparse: true')
  if (s.ttlS !== undefined && s.ttlS > 0) o.push(`expireAfterSeconds: ${Math.round(s.ttlS)}`)
  if (s.where.trim()) o.push(`partialFilterExpression: ${s.where.trim()}`)
  return `${coll(t.name)}.createIndex(${mongoKey(s)}, { ${o.join(', ')} })`
}

export const mongoDialect: IxDialect = {
  engine: 'mongodb',
  kinds: [],
  where: { placeholder: '{ status: { $eq: "open" } }' },
  include: false, mongo: true, renames: false,
  defaultName: (_t, s) => mongoName(s.columns),
  create: (t, s) => [{ title: 'Create it', sql: mongoCreate(t, s, s.name || mongoName(s.columns)) }],
  edit: (t, old, s) => {
    const name = mongoName(s.columns)
    const sameKeys = mongoKey(s) === mongoKey(specOf(old, []))
    if (sameKeys) {
      return {
        steps: [{ title: 'Drop the old one', sql: `${coll(t.name)}.dropIndex(${jq(old.name)})` }, { title: 'Build it again with the new options', sql: mongoCreate(t, s, old.name) }],
        why: 'MongoDB keeps one index per key, so the old one goes first: queries on these keys scan until the new one is built.',
      }
    }
    return {
      steps: [{ title: 'Build the new one', sql: mongoCreate(t, s, name) }, { title: 'Drop the old one once the new one is ready', sql: `${coll(t.name)}.dropIndex(${jq(old.name)})` }],
      why: 'MongoDB can’t change an index, and can’t rename one: the new one takes its name from its keys.',
    }
  },
  rename: () => [],
  drop: (t, i) => [{ title: 'Drop it', sql: `${coll(t.name)}.dropIndex(${jq(i.name)})` }],
  indexActions: (t, i) => i.primary ? [] : [i.hidden
    ? { key: 'unhide', label: 'Unhide', steps: [{ title: `Let queries use ${i.name} again`, sql: `${coll(t.name)}.unhideIndex(${jq(i.name)})` }] }
    : { key: 'hide', label: 'Hide to test', hint: 'MongoDB 4.4', steps: [{ title: `Stop queries using ${i.name}, keep it up to date`, sql: `${coll(t.name)}.hideIndex(${jq(i.name)})` }] }],
  tableActions: () => [],
}

export const DIALECTS: Record<IxEngine, IxDialect> = { postgres: pgDialect, mysql: myDialect, mssql: msDialect, mongodb: mongoDialect }

/** Why an index may not be dropped from here, or '' when it may. */
export function dropRefusal(i: Ix, engine: IxEngine): string {
  if (i.primary) return engine === 'mongodb' ? 'MongoDB keeps the _id index on every collection.' : 'It is the primary key. Drop the constraint instead, if you mean to.'
  if (i.constraint) return 'It backs a unique or exclusion constraint. Drop the constraint instead, if you mean to.'
  return ''
}

/** Statements the person typed nothing into: the catalog reads for the column picker. */
export const COLUMN_SQL = {
  postgres: `SELECT a.attname::text, format_type(a.atttypid, a.atttypmod),
  EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = a.attrelid AND i.indisprimary AND a.attnum = ANY(i.indkey))::text
FROM pg_attribute a WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`,
  mysql: (table: string) => `SELECT COLUMN_NAME, COLUMN_TYPE, (COLUMN_KEY = 'PRI') FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '${table.replace(/\\/g, '\\\\').replace(/'/g, "''")}' ORDER BY ORDINAL_POSITION`,
  mssql: (t: IxTable) => `SELECT c.name, TYPE_NAME(c.user_type_id),
  CASE WHEN EXISTS (SELECT 1 FROM sys.index_columns ic JOIN sys.indexes i ON i.object_id = ic.object_id AND i.index_id = ic.index_id
    WHERE i.is_primary_key = 1 AND ic.object_id = c.object_id AND ic.column_id = c.column_id) THEN 'true' ELSE 'false' END
FROM sys.columns c WHERE c.object_id = OBJECT_ID(N'${msTable(t).replace(/'/g, "''")}') ORDER BY c.column_id`,
}

export const pickColumns = (rows: (string | null)[][]): PickColumn[] =>
  rows.map((r) => ({ name: r[0] ?? '', type: r[1] ?? undefined, pk: r[2] === 'true' || r[2] === '1' || r[2] === 't' }))
