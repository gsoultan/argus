/*
A script that only empties tables, checked and confirmed once.

A pasted script of many `TRUNCATE x CASCADE;` statements would otherwise stop
on every one for its typed phrase, and running them one by one cannot work
anyway: tables that point at each other must be emptied by one TRUNCATE. So
the console reads such a script as one set, shows what it would empty (and
what CASCADE would reach), leaves out what Argus will not empty, and sends a
single TRUNCATE whose phrase is the count: "<db>/<n> tables". The agent still
decides: its guard compares the phrase, its trash keeps a copy of every table
and refuses an extension's table.

When Trash cannot keep a copy (a table over 1 GB, all of it over 4 GB, or not
enough room on the database server's disk), the person may go on without one
or stop. Going on is its own phrase, "<phrase> without a copy", and the
console takes a fresh backup first. Where changes wait for approval the
control plane refuses it: an approver approves the text, which does not say
that nothing is kept.

Only plain statements qualify: TRUNCATE [TABLE] name[, name…] [CASCADE].
Anything else in the script (ONLY, RESTART IDENTITY, a comment, another
statement) runs as before, one statement at a time.

MySQL, MariaDB and SQL Server empty one table per TRUNCATE and have no
CASCADE, and Argus keeps no Trash for them. The set is still read and
confirmed once, then runs as a short script (truncateScript), each statement
passing the agent's guard with its own phrase. Foreign keys decide what can
run: MySQL will not empty a table another table points at unless its checks
are off, so a set that holds both ends of every key runs with them off for
the session and put back after; SQL Server will not empty a table any key
points at, so such a set is refused. SQL Server runs the set in one
transaction, every table or none; MySQL commits each TRUNCATE at once.
*/

/** The engines whose scripts of TRUNCATEs are read as one set. */
export type TruncateDialect = 'postgres' | 'mysql' | 'mssql'

/** The most tables a TRUNCATE's phrase names one by one (tunnel.ManyTables). */
export const MANY_TABLES = 3

/** The largest table the trash keeps a copy of, and the most in one go. */
export const KEEP_TABLE_MAX = 1024 ** 3
export const KEEP_TOTAL_MAX = 4 * 1024 ** 3

// Identifiers as each engine quotes them: "x" in Postgres, `x` in MySQL,
// [x] or "x" in SQL Server. Plain strings, since a backtick escaped inside
// a unicode regex is a syntax error.
const IDENT: Record<TruncateDialect, string> = {
  postgres: '(?:"(?:[^"]|"")+"|[\\p{L}_][\\p{L}\\p{N}_$]*)',
  mysql: '(?:`(?:[^`]|``)+`|[\\p{L}_$][\\p{L}\\p{N}_$]*)',
  mssql: '(?:\\[(?:[^\\]]|\\]\\])+\\]|"(?:[^"]|"")+"|[\\p{L}_][\\p{L}\\p{N}_$#@]*)',
}
const NAME = (d: TruncateDialect) => `${IDENT[d]}(?:\\s*\\.\\s*${IDENT[d]})?`
const STMT: Record<TruncateDialect, RegExp> = {
  postgres: new RegExp(`^\\s*truncate\\s+(?:table\\s+)?(${NAME('postgres')}(?:\\s*,\\s*${NAME('postgres')})*)(\\s+cascade)?\\s*;?\\s*$`, 'iu'),
  // One table each, no CASCADE; SQL Server needs the word TABLE.
  mysql: new RegExp(`^\\s*truncate\\s+(?:table\\s+)?(${NAME('mysql')})()\\s*;?\\s*$`, 'iu'),
  mssql: new RegExp(`^\\s*truncate\\s+table\\s+(${NAME('mssql')})()\\s*;?\\s*$`, 'iu'),
}
const NAME_ONE = (d: TruncateDialect) => new RegExp(NAME(d), 'gu')
const IDENT_ONE = (d: TruncateDialect) => new RegExp(IDENT[d], 'gu')

/** One identifier without its quotes. */
function unquote(p: string): string {
  if (p.startsWith('"')) return p.slice(1, -1).replace(/""/g, '"')
  if (p.startsWith('`')) return p.slice(1, -1).replace(/``/g, '`')
  if (p.startsWith('[')) return p.slice(1, -1).replace(/\]\]/g, ']')
  return p
}

/** A name as typed, split into its schema (empty when it has none) and table, unquoted. */
export function splitName(name: string, d: TruncateDialect): { schema: string; table: string } {
  const parts = (name.match(IDENT_ONE(d)) ?? []).map(unquote)
  return parts.length > 1 ? { schema: parts[0]!, table: parts[1]! } : { schema: '', table: parts[0] ?? '' }
}

export interface TruncateSet {
  /** As typed, without spaces around dots; each table once. */
  names: string[]
  cascade: boolean
  /** How many statements the script had. */
  statements: number
  /** The engine; Postgres when absent. */
  dialect?: TruncateDialect
}

/** A script of two or more plain TRUNCATEs, all with or all without CASCADE, as one set; null otherwise. */
export function truncateSet(stmts: string[], d: TruncateDialect = 'postgres'): TruncateSet | null {
  if (stmts.length < 2) return null
  const names: string[] = []
  const seen = new Set<string>()
  let cascade: boolean | null = null
  for (const s of stmts) {
    const m = STMT[d].exec(s)
    if (!m) return null
    const c = Boolean(m[2])
    if (cascade !== null && c !== cascade) return null
    cascade = c
    for (const raw of m[1]!.match(NAME_ONE(d)) ?? []) {
      const name = raw.replace(/\s*\.\s*/, '.')
      const key = d === 'postgres'
        ? name.split('.').map((p) => (p.startsWith('"') ? p : p.toLowerCase())).join('.')
        : (({ schema, table }) => `${schema}.${table}`.toLowerCase())(splitName(name, d))
      if (seen.has(key)) continue
      seen.add(key)
      names.push(name)
    }
  }
  return { names, cascade: Boolean(cascade), statements: stmts.length, ...(d === 'postgres' ? {} : { dialect: d }) }
}

/** The one TRUNCATE that empties them. */
export function truncateSQL(names: string[], cascade: boolean): string {
  return `TRUNCATE ${names.join(', ')}${cascade ? ' CASCADE' : ''}`
}

/**
 * What runs on MySQL or SQL Server: one TRUNCATE per table, and undo, which
 * runs when the script stops part way. fkOff turns MySQL's foreign key
 * checks off around them, for a set that holds both ends of every key, and
 * puts back what the session had. tx runs SQL Server's in one transaction;
 * not when the person already has one open, which then holds them.
 */
export function truncateScript(names: string[], d: 'mysql' | 'mssql', o: { fkOff?: boolean; tx?: boolean } = {}): { stmts: string[]; undo?: string } {
  const each = names.map((n) => `TRUNCATE TABLE ${n}`)
  if (d === 'mysql' && o.fkOff) {
    const back = 'SET FOREIGN_KEY_CHECKS = @argus_fk_checks'
    return { stmts: ['SET @argus_fk_checks = @@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS = 0', ...each, back], undo: back }
  }
  if (d === 'mssql' && o.tx) {
    return { stmts: ['BEGIN TRANSACTION', ...each, 'COMMIT TRANSACTION'], undo: 'IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION' }
  }
  return { stmts: each }
}

/** The phrase the agent asks for (tunnel.GuardSQL). */
export function truncatePhrase(db: string, names: string[]): string {
  return names.length > MANY_TABLES ? `${db}/${names.length} tables` : `${db}/${names.join(', ')}`
}

/** A text[] parameter. */
export function textArray(xs: string[]): string {
  return `{${xs.map((x) => `"${x.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`).join(',')}}`
}

/**
 * What the set would empty, read as the person's role: each table, and the
 * foreign keys CASCADE would follow from them. $1 is the names as typed.
 * Rows: kind ('table' | 'edge' | 'name' | 'missing'), key (regclass text), name as
 * typed, row estimate, bytes, owning extension, may truncate, and for an
 * edge the table it points at.
 */
export const TRUNCATE_FACTS_SQL = `WITH RECURSIVE n AS (
  SELECT x.name, to_regclass(x.name) AS t FROM unnest($1::text[]) AS x(name)
), e(child, parent) AS (
  SELECT k.conrelid, k.confrelid FROM pg_constraint k
   WHERE k.contype = 'f' AND k.conrelid <> k.confrelid AND k.confrelid IN (SELECT t FROM n WHERE t IS NOT NULL)
  UNION
  SELECT k.conrelid, k.confrelid FROM pg_constraint k JOIN e ON k.confrelid = e.child
   WHERE k.contype = 'f' AND k.conrelid <> k.confrelid
), rel AS (
  SELECT t FROM n WHERE t IS NOT NULL UNION SELECT child FROM e
)
SELECT 'table', r.t::regclass::text, (SELECT min(n.name) FROM n WHERE n.t = r.t),
  greatest(c.reltuples, 0)::int8::text, pg_total_relation_size(r.t)::text,
  (SELECT x.extname::text FROM pg_depend d JOIN pg_extension x ON x.oid = d.refobjid
    WHERE d.classid = 'pg_class'::regclass AND d.objid = r.t AND d.refclassid = 'pg_extension'::regclass AND d.deptype = 'e' LIMIT 1),
  has_table_privilege(r.t, 'TRUNCATE')::text, NULL::text
  FROM rel r JOIN pg_class c ON c.oid = r.t
UNION ALL
SELECT 'edge', e.child::regclass::text, NULL, NULL, NULL, NULL, NULL, e.parent::regclass::text FROM e
UNION ALL
SELECT CASE WHEN n.t IS NULL THEN 'missing' ELSE 'name' END, n.t::regclass::text, n.name, NULL, NULL, NULL, NULL, NULL FROM n`

/** A string literal: MySQL also reads a backslash as an escape; SQL Server's is N'…'. */
function lit(v: string, d: 'mysql' | 'mssql'): string {
  return d === 'mysql' ? `'${v.replace(/\\/g, '\\\\').replace(/'/g, "''")}'` : `N'${v.replace(/'/g, "''")}'`
}

const MYSQL_FACTS = (names: string) => `WITH n (name, s, t) AS (${names}),
x AS (
  SELECT n.name, t.TABLE_SCHEMA AS sch, t.TABLE_NAME AS tab, t.TABLE_ROWS AS est, COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0) AS size
    FROM n LEFT JOIN information_schema.TABLES t
      ON t.TABLE_SCHEMA = IF(n.s = '', DATABASE(), n.s) AND t.TABLE_NAME = n.t AND t.TABLE_TYPE = 'BASE TABLE'
)
SELECT DISTINCT 'table', CONCAT(sch, '.', tab), NULL, CAST(COALESCE(est, 0) AS CHAR), CAST(size AS CHAR), NULL, 'true', NULL FROM x WHERE tab IS NOT NULL
UNION ALL
SELECT DISTINCT 'edge', CONCAT(r.CONSTRAINT_SCHEMA, '.', r.TABLE_NAME), NULL, NULL, NULL, NULL, NULL, CONCAT(x.sch, '.', x.tab)
  FROM information_schema.REFERENTIAL_CONSTRAINTS r JOIN x ON r.UNIQUE_CONSTRAINT_SCHEMA = x.sch AND r.REFERENCED_TABLE_NAME = x.tab
 WHERE NOT (r.CONSTRAINT_SCHEMA = x.sch AND r.TABLE_NAME = x.tab)
UNION ALL
SELECT CASE WHEN tab IS NULL THEN 'missing' ELSE 'name' END, CONCAT(sch, '.', tab), name, NULL, NULL, NULL, NULL, NULL FROM x`

// TRUNCATE needs ALTER on the table, so that is the permission asked about.
const MSSQL_FACTS = (names: string) => `WITH n (name, s, t) AS (SELECT name, s, t FROM (VALUES ${names}) v (name, s, t)),
x AS (
  SELECT n.name, o.object_id AS id FROM n
    LEFT JOIN sys.tables o ON o.object_id = OBJECT_ID(QUOTENAME(CASE WHEN n.s = N'' THEN SCHEMA_NAME() ELSE n.s END) + N'.' + QUOTENAME(n.t))
)
SELECT N'table', SCHEMA_NAME(o.schema_id) + N'.' + o.name, NULL,
  CAST((SELECT COALESCE(SUM(p.rows), 0) FROM sys.partitions p WHERE p.object_id = o.object_id AND p.index_id IN (0, 1)) AS nvarchar(40)),
  CAST((SELECT COALESCE(SUM(a.total_pages), 0) * 8192 FROM sys.partitions p JOIN sys.allocation_units a ON a.container_id = p.partition_id WHERE p.object_id = o.object_id) AS nvarchar(40)),
  NULL, CASE WHEN HAS_PERMS_BY_NAME(QUOTENAME(SCHEMA_NAME(o.schema_id)) + N'.' + QUOTENAME(o.name), N'OBJECT', N'ALTER') = 1 THEN N'true' ELSE N'false' END, NULL
  FROM sys.tables o WHERE o.object_id IN (SELECT id FROM x)
UNION ALL
SELECT DISTINCT N'edge', OBJECT_SCHEMA_NAME(f.parent_object_id) + N'.' + OBJECT_NAME(f.parent_object_id), NULL, NULL, NULL, NULL, NULL,
  OBJECT_SCHEMA_NAME(f.referenced_object_id) + N'.' + OBJECT_NAME(f.referenced_object_id)
  FROM sys.foreign_keys f WHERE f.referenced_object_id IN (SELECT id FROM x) AND f.parent_object_id <> f.referenced_object_id
UNION ALL
SELECT CASE WHEN x.id IS NULL THEN N'missing' ELSE N'name' END, OBJECT_SCHEMA_NAME(x.id) + N'.' + OBJECT_NAME(x.id), x.name, NULL, NULL, NULL, NULL, NULL FROM x`

/**
 * The look at a set's tables, as TRUNCATE_FACTS_SQL's rows: for Postgres
 * that statement with the names as its parameter; for MySQL and SQL Server
 * their own catalogues, the names written in as literals. Their edges are
 * only the keys that point straight at a named table: with no CASCADE,
 * nothing further is reached.
 */
export function truncateFactsSQL(set: TruncateSet): { sql: string; params?: string[] } {
  const d = set.dialect ?? 'postgres'
  if (d === 'postgres') return { sql: TRUNCATE_FACTS_SQL, params: [textArray(set.names)] }
  const rows = set.names.map((name) => {
    const { schema, table } = splitName(name, d)
    return [name, schema, table].map((v) => lit(v, d)).join(', ')
  })
  return d === 'mysql'
    ? { sql: MYSQL_FACTS(rows.map((r) => `SELECT ${r}`).join(' UNION ALL ')) }
    : { sql: MSSQL_FACTS(rows.map((r) => `(${r})`).join(', ')) }
}

export interface TableFact {
  key: string
  /** As typed, for a table the script names; the catalogue's name otherwise. */
  name: string
  named: boolean
  rows: number
  bytes: number
  extension?: string
  mayTruncate: boolean
}

export interface TruncateFacts {
  tables: TableFact[]
  /** child → the tables it points at. */
  edges: { child: string; parent: string }[]
  missing: string[]
  /** Each name as typed → the table it resolved to. */
  resolved: Record<string, string>
}

type Cell = string | null

/** Reads TRUNCATE_FACTS_SQL's rows. */
export function readFacts(rows: Cell[][]): TruncateFacts {
  const f: TruncateFacts = { tables: [], edges: [], missing: [], resolved: {} }
  for (const r of rows) {
    if (r[0] === 'table' && r[1]) {
      f.tables.push({ key: r[1], name: r[2] ?? r[1], named: r[2] !== null, rows: Number(r[3] ?? 0), bytes: Number(r[4] ?? 0),
        extension: r[5] ?? undefined, mayTruncate: r[6] === 'true' })
    } else if (r[0] === 'edge' && r[1] && r[7]) f.edges.push({ child: r[1], parent: r[7] })
    else if (r[0] === 'name' && r[1] && r[2]) f.resolved[r[2]] = r[1]
    else if (r[0] === 'missing' && r[2]) f.missing.push(r[2])
  }
  return f
}

/** Why Argus will not empty a table at all, or null. */
export function cannotEmpty(t: TableFact): string | null {
  if (t.extension) return `the ${t.extension} extension owns it and needs what is in it`
  if (!t.mayTruncate) return 'your level may not empty it'
  return null
}

/** Whether Trash can keep a copy of a table this big. */
export function tooBigToKeep(t: TableFact): boolean {
  return t.bytes > KEEP_TABLE_MAX
}

/** Whether a key joins two tables the plan empties: MySQL then runs them with its checks off. */
export function keysInside(plan: TruncatePlan, f: TruncateFacts): boolean {
  const kept = new Set(plan.run.map((n) => f.resolved[n]))
  return f.edges.some((e) => kept.has(e.parent) && kept.has(e.child))
}

/** Ends the phrase when the tables go without a copy (tunnel.NoCopy). */
export const NO_COPY = ' without a copy'

export interface TruncatePlan {
  /** Named tables that will be emptied, as typed. */
  run: string[]
  /** Tables CASCADE also empties, with the table each points at. */
  reached: { table: TableFact; via: string }[]
  /** Named tables left out: an extension's, always; the rest when the person agrees. */
  leftOut: { name: string; why: string }[]
  /** Named tables Argus will not empty that wait for the person to leave them out. */
  settle: { name: string; why: string }[]
  /**
   * Why Trash cannot keep a copy of what would be emptied: tables over
   * 1 GB, all of it over 4 GB. The person may empty them without a copy, or
   * stop. Empty when a copy fits.
   */
  noRoom: string[]
  /** What stops it whatever the person chooses. */
  blocked: string[]
  rows: number
  bytes: number
}

/**
 * What would run. leaveOut is whether the person agreed to leave out the
 * tables Argus will not empty (other than an extension's, which always are).
 *
 * A table the script names but CASCADE reaches anyway is never "left out":
 * Postgres empties it with the table it points at, so it is counted as
 * reached, and if Argus will not empty it that blocks the statement.
 */
export function planTruncate(set: TruncateSet, f: TruncateFacts, leaveOut: boolean): TruncatePlan {
  const byKey = new Map(f.tables.map((t) => [t.key, t]))
  const p: TruncatePlan = { run: [], reached: [], leftOut: [], settle: [], noRoom: [], blocked: [], rows: 0, bytes: 0 }
  const kept = new Set<string>()
  const outByKey = new Map<string, string>()
  for (const name of set.names) {
    const t = byKey.get(f.resolved[name] ?? '')
    if (t && kept.has(t.key)) continue
    if (!t) {
      const why = 'it does not exist'
      if (leaveOut) p.leftOut.push({ name, why }); else p.settle.push({ name, why })
      continue
    }
    const why = cannotEmpty(t)
    if (why) outByKey.set(t.key, name)
    if (why && t.extension) p.leftOut.push({ name, why })
    else if (why && leaveOut) p.leftOut.push({ name, why })
    else if (why) p.settle.push({ name, why })
    else { p.run.push(name); kept.add(t.key) }
  }
  const d = set.dialect ?? 'postgres'
  if (d !== 'postgres') {
    // No CASCADE: a key pointing at a table to empty either holds both ends
    // in the set (MySQL, with its checks off) or stops it.
    for (const e of f.edges) {
      if (!kept.has(e.parent)) continue
      const parent = byKey.get(e.parent)?.name ?? e.parent
      const child = byKey.get(e.child)?.name ?? e.child
      if (d === 'mssql') p.blocked.push(`${child} has a foreign key to ${parent}, and SQL Server will not TRUNCATE a table a foreign key points at, even when both are emptied. Use DELETE, or drop the key first.`)
      else if (!kept.has(e.child)) p.blocked.push(`${child} points at ${parent}, so MySQL will not empty ${parent} while ${child} keeps its rows. Add ${child} to the script.`)
    }
    p.blocked = [...new Set(p.blocked)]
  }
  // What CASCADE reaches from what is left, or what a plain TRUNCATE would
  // trip over.
  const out = new Set(kept)
  for (let grew = d === 'postgres'; grew;) {
    grew = false
    for (const e of f.edges) {
      if (!out.has(e.parent) || out.has(e.child)) continue
      const child = byKey.get(e.child)
      const parent = byKey.get(e.parent)?.name ?? e.parent
      if (!set.cascade) {
        p.blocked.push(`${child?.name ?? e.child} points at ${parent}, so Postgres will not empty one without the other. Add CASCADE, or add it to the script.`)
        out.add(e.child)
        continue
      }
      out.add(e.child)
      grew = true
      if (!child) continue
      const named = outByKey.get(child.key)
      if (named !== undefined) {
        p.leftOut = p.leftOut.filter((o) => o.name !== named)
        p.settle = p.settle.filter((o) => o.name !== named)
      }
      const why = cannotEmpty(child)
      if (why) p.blocked.push(`CASCADE reaches ${child.name}${named !== undefined ? ', so it cannot be left out,' : ''} and Argus will not empty it: ${why}. Leave out ${parent}, or the tables that lead to it.`)
      else p.reached.push({ table: child, via: parent })
    }
  }
  const emptied = [...[...kept].map((k) => byKey.get(k)!), ...p.reached.map((r) => r.table)]
  for (const t of emptied) { p.rows += t.rows; p.bytes += t.bytes }
  // Trash keeps Postgres's tables only, so only there can it run out of room.
  const big = d === 'postgres' ? emptied.filter(tooBigToKeep).sort((a, b) => b.bytes - a.bytes) : []
  if (big.length === 1) p.noRoom.push(`${big[0]!.name} is over 1 GB, too big for Trash to keep a copy of.`)
  else if (big.length > 1) p.noRoom.push(`${big.length} tables are over 1 GB, too big for Trash to keep a copy of: ${big.slice(0, 3).map((t) => t.name).join(', ')}${big.length > 3 ? ', …' : ''}.`)
  if (d === 'postgres' && p.bytes > KEEP_TOTAL_MAX) p.noRoom.push('Together they are more than 4 GB, more than Trash keeps from one statement.')
  if (p.run.length === 0 && p.blocked.length === 0 && p.settle.length === 0) p.blocked.push('Nothing is left to empty.')
  return p
}
