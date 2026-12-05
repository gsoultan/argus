/*
The visual query builder's model, and the SELECT it describes.

A query is a table, the tables joined to it along their foreign keys, the
columns (or keys inside a JSON column) to show, filters, an optional
summary (group by what is shown, with counts and sums), a sort and a limit.
Filter values become :name parameters, so they are fields under the editor
and travel as bind parameters, never as SQL. Identifiers come from the
catalogue and are quoted; nothing the person types is put into the SQL but
a value, and those only as parameters.

The same model writes MySQL, MariaDB and SQL Server: each quotes names its
own way, reads a JSON key with its own function, and SQL Server says
TOP (n) where the others say LIMIT n and groups by expressions, not by
position. The catalogue reads differ too; `catalogue(dialect)` has them.
*/

import { ident, literal } from '~/lib/resultView'
import { jsonKeyComment, type JsonKeySource } from '~/lib/rowEdit'

export interface BTable { schema: string; name: string }

/** The SQL a query is written in. MariaDB writes as MySQL. */
export type BuilderDialect = 'postgres' | 'mysql' | 'mssql'

export interface BColumn {
  name: string
  type: string
  /** Part of the table's primary key. */
  pk?: boolean
}

/** A foreign key between two tables, from the catalogue. */
export interface ForeignKeyRef {
  name: string
  from: BTable
  fromCols: string[]
  to: BTable
  toCols: string[]
}

export interface BJoin {
  /** The alias of the table it joins to: t0 for the base. */
  on: string
  fk: ForeignKeyRef
  /** The join follows the key from its referencing side (true) or back to it. */
  forward: boolean
  kind: 'inner' | 'left'
  alias: string
}

/** A column, or a key inside a JSON column, of one of the query's tables. */
export interface BRef {
  alias: string
  column: string
  /** A key inside a json or jsonb column; dots go deeper (address.city). */
  key?: string
}

export type Aggregate = 'count' | 'count distinct' | 'sum' | 'avg' | 'min' | 'max'

export interface BMeasure { fn: Aggregate; ref?: BRef }

export type FilterOp = '=' | '<>' | '<' | '<=' | '>' | '>=' | 'contains' | 'starts with' | 'is null' | 'is not null'

export interface BFilter { ref: BRef; op: FilterOp; param: string }

export interface BSort { by: number; desc: boolean }

export interface BQuery {
  base: BTable
  joins: BJoin[]
  columns: BRef[]
  /** With measures, the columns are what the rows are grouped by. */
  measures: BMeasure[]
  filters: BFilter[]
  /** Index into the output: columns, then measures. */
  sort: BSort[]
  limit: number
  /**
   * Keep rows editable: each table's primary key is added when it is not
   * picked, and JSON key columns say where they came from, so the results
   * grid can write a change back. A summary cannot be edited.
   */
  editable?: boolean
  /** Postgres when not given. */
  dialect?: BuilderDialect
}

/** A name, quoted as the dialect quotes one. */
export function quoteName(n: string, d: BuilderDialect = 'postgres'): string {
  if (d === 'mysql') return `\`${n.replace(/`/g, '``')}\``
  if (d === 'mssql') return `[${n.replace(/]/g, ']]')}]`
  return ident(n)
}

/** A string literal as the dialect reads one: MySQL reads a backslash as an escape, SQL Server wants N'' for Unicode. */
export function quoteText(v: string, d: BuilderDialect = 'postgres'): string {
  if (d === 'mysql') return `'${v.replace(/\\/g, '\\\\').replace(/'/g, "''")}'`
  if (d === 'mssql') return `N${literal(v)}`
  return literal(v)
}

export const tableName = (t: BTable, d: BuilderDialect = 'postgres') => `${quoteName(t.schema, d)}.${quoteName(t.name, d)}`

/** A JSON path to a key: $."address"."city". */
const jsonPath = (keys: string[]) => `$${keys.map((k) => `."${k.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`).join('')}`

/** An expression for a ref: the column, or down to a JSON key as text. */
export function refSQL(r: BRef, d: BuilderDialect = 'postgres'): string {
  const col = `${r.alias}.${quoteName(r.column, d)}`
  if (!r.key) return col
  const path = r.key.split('.').filter(Boolean)
  if (d === 'mysql') return `JSON_UNQUOTE(JSON_EXTRACT(${col}, ${quoteText(jsonPath(path), d)}))`
  if (d === 'mssql') return `JSON_VALUE(${col}, ${quoteText(jsonPath(path), d)})`
  return path.reduce((e, k, i) => `${e}${i === path.length - 1 ? '->>' : '->'}${literal(k)}`, col)
}

/** The name a ref shows as in the result. */
export function refLabel(r: BRef): string {
  return r.key ? `${r.column}_${r.key.replace(/\./g, '_')}` : r.column
}

const measureLabel = (m: BMeasure) => (m.ref ? `${m.fn.replace(' ', '_')}_${refLabel(m.ref)}` : 'count')

// A JSON key comes out as text; a sum or an average of it needs a number.
// MySQL turns text into a number by itself.
function asNumber(e: string, d: BuilderDialect): string {
  if (d === 'mysql') return e
  if (d === 'mssql') return `TRY_CAST(${e} AS decimal(38, 10))`
  return `(${e})::numeric`
}

function measureSQL(m: BMeasure, d: BuilderDialect): string {
  if (!m.ref) return 'count(*)'
  const e = refSQL(m.ref, d)
  const num = m.ref.key && (m.fn === 'sum' || m.fn === 'avg') ? asNumber(e, d) : e
  switch (m.fn) {
    case 'count': return `count(${num})`
    case 'count distinct': return `count(DISTINCT ${num})`
    default: return `${m.fn}(${num})`
  }
}

function joinSQL(j: BJoin, d: BuilderDialect): string {
  const other = j.forward ? j.fk.to : j.fk.from
  const mine = j.forward ? j.fk.fromCols : j.fk.toCols
  const theirs = j.forward ? j.fk.toCols : j.fk.fromCols
  const cond = mine.map((c, i) => `${j.alias}.${quoteName(theirs[i]!, d)} = ${j.on}.${quoteName(c, d)}`).join(' AND ')
  return `${j.kind === 'left' ? 'LEFT JOIN' : 'JOIN'} ${tableName(other, d)} ${j.alias} ON ${cond}`
}

// contains and starts with, ignoring case. MySQL's and SQL Server's usual
// collations already ignore it.
function likeSQL(e: string, p: string, contains: boolean, d: BuilderDialect): string {
  if (d === 'mysql') return `CAST(${e} AS CHAR) LIKE CONCAT(${contains ? "'%', " : ''}${p}, '%')`
  if (d === 'mssql') return `CAST(${e} AS nvarchar(max)) LIKE ${contains ? "N'%' + " : ''}${p} + N'%'`
  return contains ? `${e}::text ILIKE '%' || ${p} || '%'` : `${e}::text ILIKE ${p} || '%'`
}

function filterSQL(f: BFilter, d: BuilderDialect): string {
  const e = refSQL(f.ref, d)
  const p = `:${f.param}`
  switch (f.op) {
    case 'is null': return `${e} IS NULL`
    case 'is not null': return `${e} IS NOT NULL`
    case 'contains': return likeSQL(e, p, true, d)
    case 'starts with': return likeSQL(e, p, false, d)
    default: return `${e} ${f.op} ${p}`
  }
}

/** Whether the results can be kept editable: the grid writes changes back on Postgres only. */
export const canEdit = (q: BQuery) => Boolean(q.editable) && (q.dialect ?? 'postgres') === 'postgres'

/** Each alias of a query and its table: t0 for the base, then the joins. */
export function queryAliases(q: BQuery): { alias: string; table: BTable }[] {
  return [{ alias: 't0', table: q.base }, ...q.joins.map((j) => ({ alias: j.alias, table: j.forward ? j.fk.to : j.fk.from }))]
}

/**
 * The key columns a query adds to keep its rows editable, for tables whose
 * primary key is known (`pks`, by schema.name) and not already picked. Only
 * tables with a column shown count: a table only joined through is not
 * edited. Nothing is added to a summary, or when every column is shown.
 */
export function addedKeys(q: BQuery, pks: Record<string, string[]>): BRef[] {
  if (!canEdit(q) || q.measures.length > 0 || q.columns.length === 0) return []
  const out: BRef[] = []
  for (const { alias, table } of queryAliases(q)) {
    if (!q.columns.some((c) => c.alias === alias)) continue
    for (const k of pks[`${table.schema}.${table.name}`] ?? []) {
      if (!q.columns.some((c) => c.alias === alias && c.column === k && !c.key)) out.push({ alias, column: k })
    }
  }
  return out
}

/**
 * Where each JSON key column came from, by output name, for the comment
 * that lets the results grid write a change back into its document.
 */
export function jsonKeySources(q: BQuery): Record<string, JsonKeySource> {
  if (!canEdit(q) || q.measures.length > 0) return {}
  const tables = new Map(queryAliases(q).map((a) => [a.alias, a.table]))
  const o: Record<string, JsonKeySource> = {}
  for (const r of q.columns) {
    const t = tables.get(r.alias)
    if (r.key && t) o[refLabel(r)] = { table: tableName(t), column: r.column, path: r.key.split('.').filter(Boolean) }
  }
  return o
}

/** The SELECT the builder describes. `pks` are known primary keys, by schema.name. */
export function buildSQL(q: BQuery, pks: Record<string, string[]> = {}): string {
  const d = q.dialect ?? 'postgres'
  const out: string[] = []
  const grouped = q.measures.length > 0
  const shown = [...q.columns, ...addedKeys(q, pks)]
  const cols = shown.map((r) => {
    const e = refSQL(r, d)
    const label = refLabel(r)
    return r.key || label !== r.column || q.joins.length || d !== 'postgres' ? `${e} AS ${quoteName(label, d)}` : e
  })
  const all = [...cols, ...q.measures.map((m) => `${measureSQL(m, d)} AS ${quoteName(measureLabel(m), d)}`)]
  // The note goes after SELECT: a script's leading comments are left out
  // of the statement the grid is shown.
  const note = jsonKeyComment(jsonKeySources(q))
  const top = d === 'mssql' && q.limit > 0 ? `TOP (${Math.floor(q.limit)}) ` : ''
  out.push(`SELECT ${top}${note ? `${note}\n       ` : ''}${all.length ? all.join(',\n       ') : `t0.*`}`)
  out.push(`FROM ${tableName(q.base, d)} t0`)
  for (const j of q.joins) out.push(joinSQL(j, d))
  if (q.filters.length) out.push(`WHERE ${q.filters.map((f) => filterSQL(f, d)).join('\n  AND ')}`)
  // SQL Server cannot group by position.
  if (grouped && q.columns.length) out.push(`GROUP BY ${q.columns.map((r, i) => (d === 'mssql' ? refSQL(r, d) : `${i + 1}`)).join(', ')}`)
  const sorts = q.sort.filter((s) => s.by >= 0 && s.by < all.length)
  if (sorts.length) out.push(`ORDER BY ${sorts.map((s) => `${s.by + 1}${s.desc ? ' DESC' : ''}`).join(', ')}`)
  if (q.limit > 0 && d !== 'mssql') out.push(`LIMIT ${Math.floor(q.limit)}`)
  return `${out.join('\n')};`
}

/** A :name for a filter on ref that no other filter has. */
export function paramFor(q: BQuery, r: BRef): string {
  const base = refLabel(r).replace(/[^A-Za-z0-9_]/g, '_').replace(/^(\d)/, '_$1') || 'value'
  const used = new Set(q.filters.map((f) => f.param))
  let name = base
  for (let i = 2; used.has(name); i++) name = `${base}_${i}`
  return name
}

/** The next free table alias. */
export const nextAlias = (q: BQuery) => `t${q.joins.length + 1}`

/**
 * Whether a type holds JSON whose keys can be picked. MariaDB keeps JSON as
 * longtext, so its columns do not show as JSON.
 */
export const isJSON = (type: string, d: BuilderDialect = 'postgres') => type === 'json' || (d === 'postgres' && type === 'jsonb')

/*
Catalogue reads for the builder, run as the person's role.
*/

/** Tables and views the person may read. */
export const TABLES_SQL = `SELECT n.nspname::text, c.relname::text, c.relkind::text
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\\_%'
  AND n.nspname NOT LIKE 'argus\\_trash%' AND has_table_privilege(c.oid, 'SELECT')
ORDER BY n.nspname = 'public' DESC, 1, 2
LIMIT 2000`

/** A table's columns. $1 is schema.name. */
export const COLUMNS_SQL = `SELECT a.attname::text, format_type(a.atttypid, a.atttypmod),
  EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = a.attrelid AND i.indisprimary AND a.attnum = ANY(i.indkey))::text
FROM pg_attribute a WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`

/** The foreign keys from and to a table. $1 is schema.name. */
export const FKS_SQL = `SELECT k.conname::text,
  fn.nspname::text, fc.relname::text, (SELECT array_to_json(array_agg(a.attname ORDER BY x.n))::text FROM unnest(k.conkey) WITH ORDINALITY x(attnum, n) JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = x.attnum),
  tn.nspname::text, tc.relname::text, (SELECT array_to_json(array_agg(a.attname ORDER BY x.n))::text FROM unnest(k.confkey) WITH ORDINALITY x(attnum, n) JOIN pg_attribute a ON a.attrelid = k.confrelid AND a.attnum = x.attnum)
FROM pg_constraint k
JOIN pg_class fc ON fc.oid = k.conrelid JOIN pg_namespace fn ON fn.oid = fc.relnamespace
JOIN pg_class tc ON tc.oid = k.confrelid JOIN pg_namespace tn ON tn.oid = tc.relnamespace
WHERE k.contype = 'f' AND (k.conrelid = $1::regclass OR k.confrelid = $1::regclass)
ORDER BY 1`

/** The keys found in a JSON column, from the first 1,000 rows. $1 is schema.name; the column is quoted in. */
export function jsonKeysSQL(t: BTable, column: string): string {
  const c = ident(column)
  return `SELECT k, count(*)::text FROM (SELECT ${c}::jsonb AS j FROM ${tableName(t)} WHERE ${c} IS NOT NULL LIMIT 1000) s,
  jsonb_object_keys(CASE WHEN jsonb_typeof(s.j) = 'object' THEN s.j END) k
GROUP BY k ORDER BY count(*) DESC, k LIMIT 200`
}

/*
MySQL and MariaDB: a schema is a database, and information_schema shows
only what the person has a privilege on. JSON arrays are built by hand
because JSON_ARRAYAGG keeps no order.
*/

const MY_TABLES = `SELECT TABLE_SCHEMA, TABLE_NAME, CASE TABLE_TYPE WHEN 'VIEW' THEN 'v' ELSE 'r' END
FROM information_schema.TABLES
WHERE TABLE_SCHEMA NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
ORDER BY TABLE_SCHEMA = DATABASE() DESC, 1, 2
LIMIT 2000`

const MY_COLUMNS = `SELECT COLUMN_NAME, COLUMN_TYPE, CASE WHEN COLUMN_KEY = 'PRI' THEN 'true' ELSE 'false' END
FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = $1 AND TABLE_NAME = $2
ORDER BY ORDINAL_POSITION`

const MY_FKS = `SELECT k.CONSTRAINT_NAME, k.TABLE_SCHEMA, k.TABLE_NAME,
  CONCAT('[', GROUP_CONCAT(JSON_QUOTE(k.COLUMN_NAME) ORDER BY k.ORDINAL_POSITION SEPARATOR ','), ']'),
  k.REFERENCED_TABLE_SCHEMA, k.REFERENCED_TABLE_NAME,
  CONCAT('[', GROUP_CONCAT(JSON_QUOTE(k.REFERENCED_COLUMN_NAME) ORDER BY k.ORDINAL_POSITION SEPARATOR ','), ']')
FROM information_schema.KEY_COLUMN_USAGE k
WHERE k.REFERENCED_TABLE_NAME IS NOT NULL
  AND ((k.TABLE_SCHEMA = $1 AND k.TABLE_NAME = $2) OR (k.REFERENCED_TABLE_SCHEMA = $1 AND k.REFERENCED_TABLE_NAME = $2))
GROUP BY k.CONSTRAINT_SCHEMA, k.CONSTRAINT_NAME, k.TABLE_SCHEMA, k.TABLE_NAME, k.REFERENCED_TABLE_SCHEMA, k.REFERENCED_TABLE_NAME
ORDER BY 1`

/*
SQL Server: sys.objects shows what the person may see; HAS_PERMS_BY_NAME
keeps to what they may read. FOR XML PATH builds the column lists in order
on 2016, which has no STRING_AGG.
*/

const MS_TABLES = `SELECT TOP (2000) s.name, o.name, CASE o.type WHEN 'V' THEN 'v' ELSE 'r' END
FROM sys.objects o JOIN sys.schemas s ON s.schema_id = o.schema_id
WHERE o.type IN ('U', 'V') AND o.is_ms_shipped = 0
  AND HAS_PERMS_BY_NAME(QUOTENAME(s.name) + N'.' + QUOTENAME(o.name), N'OBJECT', N'SELECT') = 1
ORDER BY CASE WHEN s.name = N'dbo' THEN 0 ELSE 1 END, s.name, o.name`

const MS_COLUMNS = `SELECT c.name, TYPE_NAME(c.user_type_id),
  CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
    WHERE i.object_id = c.object_id AND i.is_primary_key = 1 AND ic.column_id = c.column_id) THEN 'true' ELSE 'false' END
FROM sys.columns c WHERE c.object_id = OBJECT_ID(QUOTENAME($1) + N'.' + QUOTENAME($2))
ORDER BY c.column_id`

const msCols = (obj: string, col: string) => `N'[' + ISNULL(STUFF((SELECT N',"' + STRING_ESCAPE(c.name, 'json') + N'"'
    FROM sys.foreign_key_columns x JOIN sys.columns c ON c.object_id = x.${obj} AND c.column_id = x.${col}
    WHERE x.constraint_object_id = fk.object_id ORDER BY x.constraint_column_id FOR XML PATH(''), TYPE).value('.', 'nvarchar(max)'), 1, 1, N''), N'') + N']'`

const MS_FKS = `SELECT fk.name, fs.name, ft.name,
  ${msCols('parent_object_id', 'parent_column_id')},
  ts.name, tt.name,
  ${msCols('referenced_object_id', 'referenced_column_id')}
FROM sys.foreign_keys fk
JOIN sys.objects ft ON ft.object_id = fk.parent_object_id JOIN sys.schemas fs ON fs.schema_id = ft.schema_id
JOIN sys.objects tt ON tt.object_id = fk.referenced_object_id JOIN sys.schemas ts ON ts.schema_id = tt.schema_id
WHERE OBJECT_ID(QUOTENAME($1) + N'.' + QUOTENAME($2)) IN (fk.parent_object_id, fk.referenced_object_id)
ORDER BY fk.name`

/** A catalogue read and its bind parameters. */
export interface CatalogueRead { sql: string; params?: string[] }

/** The builder's catalogue reads in a dialect, each as the person's role. */
export interface Catalogue {
  tables: CatalogueRead
  columns: (t: BTable) => CatalogueRead
  fks: (t: BTable) => CatalogueRead
  jsonKeys: (t: BTable, column: string) => CatalogueRead
}

export function catalogue(d: BuilderDialect = 'postgres'): Catalogue {
  const both = (t: BTable) => [t.schema, t.name]
  if (d === 'mysql') {
    return {
      tables: { sql: MY_TABLES },
      columns: (t) => ({ sql: MY_COLUMNS, params: both(t) }),
      fks: (t) => ({ sql: MY_FKS, params: both(t) }),
      jsonKeys: (t, c) => ({ sql: myJsonKeysSQL(t, c) }),
    }
  }
  if (d === 'mssql') {
    return {
      tables: { sql: MS_TABLES },
      columns: (t) => ({ sql: MS_COLUMNS, params: both(t) }),
      fks: (t) => ({ sql: MS_FKS, params: both(t) }),
      jsonKeys: (t, c) => ({ sql: msJsonKeysSQL(t, c) }),
    }
  }
  return {
    tables: { sql: TABLES_SQL },
    columns: (t) => ({ sql: COLUMNS_SQL, params: [tableName(t)] }),
    fks: (t) => ({ sql: FKS_SQL, params: [tableName(t)] }),
    jsonKeys: (t, c) => ({ sql: jsonKeysSQL(t, c) }),
  }
}

/** MySQL 8.0 and later: the keys of the objects in the first 1,000 rows. */
function myJsonKeysSQL(t: BTable, column: string): string {
  const c = quoteName(column, 'mysql')
  return `SELECT jt.k, CAST(count(*) AS CHAR) FROM (SELECT ${c} AS j FROM ${tableName(t, 'mysql')} WHERE JSON_TYPE(${c}) = 'OBJECT' LIMIT 1000) s,
  JSON_TABLE(JSON_KEYS(s.j), '$[*]' COLUMNS (k VARCHAR(512) PATH '$')) jt
GROUP BY jt.k ORDER BY count(*) DESC, jt.k LIMIT 200`
}

/** SQL Server: the keys of the objects in the first 1,000 rows. */
function msJsonKeysSQL(t: BTable, column: string): string {
  const c = `CAST(${quoteName(column, 'mssql')} AS nvarchar(max))`
  return `SELECT TOP (200) k.[key], CAST(count(*) AS nvarchar(20))
FROM (SELECT TOP (1000) ${c} AS j FROM ${tableName(t, 'mssql')} WHERE ISJSON(${c}) = 1 AND LEFT(LTRIM(${c}), 1) = N'{') s
CROSS APPLY OPENJSON(s.j) k
GROUP BY k.[key] ORDER BY count(*) DESC, k.[key]`
}

export function parseFks(rows: (string | null)[][]): ForeignKeyRef[] {
  const arr = (s: string | null) => { try { return JSON.parse(s ?? '[]') as string[] } catch { return [] } }
  return rows.map((r) => ({
    name: r[0] ?? '', from: { schema: r[1] ?? '', name: r[2] ?? '' }, fromCols: arr(r[3] ?? null),
    to: { schema: r[4] ?? '', name: r[5] ?? '' }, toCols: arr(r[6] ?? null),
  }))
}
