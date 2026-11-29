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
*/

/** The most tables a TRUNCATE's phrase names one by one (tunnel.ManyTables). */
export const MANY_TABLES = 3

/** The largest table the trash keeps a copy of, and the most in one go. */
export const KEEP_TABLE_MAX = 1024 ** 3
export const KEEP_TOTAL_MAX = 4 * 1024 ** 3

const IDENT = String.raw`(?:"(?:[^"]|"")+"|[\p{L}_][\p{L}\p{N}_$]*)`
const NAME = String.raw`${IDENT}(?:\s*\.\s*${IDENT})?`
const STMT = new RegExp(String.raw`^\s*truncate\s+(?:table\s+)?(${NAME}(?:\s*,\s*${NAME})*)(\s+cascade)?\s*;?\s*$`, 'iu')
const NAME_ONE = new RegExp(NAME, 'gu')

export interface TruncateSet {
  /** As typed, without spaces around dots; each table once. */
  names: string[]
  cascade: boolean
  /** How many statements the script had. */
  statements: number
}

/** A script of two or more plain TRUNCATEs, all with or all without CASCADE, as one set; null otherwise. */
export function truncateSet(stmts: string[]): TruncateSet | null {
  if (stmts.length < 2) return null
  const names: string[] = []
  const seen = new Set<string>()
  let cascade: boolean | null = null
  for (const s of stmts) {
    const m = STMT.exec(s)
    if (!m) return null
    const c = Boolean(m[2])
    if (cascade !== null && c !== cascade) return null
    cascade = c
    for (const raw of m[1]!.match(NAME_ONE) ?? []) {
      const name = raw.replace(/\s*\.\s*/, '.')
      const key = name.split('.').map((p) => (p.startsWith('"') ? p : p.toLowerCase())).join('.')
      if (seen.has(key)) continue
      seen.add(key)
      names.push(name)
    }
  }
  return { names, cascade: Boolean(cascade), statements: stmts.length }
}

/** The one TRUNCATE that empties them. */
export function truncateSQL(names: string[], cascade: boolean): string {
  return `TRUNCATE ${names.join(', ')}${cascade ? ' CASCADE' : ''}`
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
  // What CASCADE reaches from what is left, or what a plain TRUNCATE would
  // trip over.
  const out = new Set(kept)
  for (let grew = true; grew;) {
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
  const big = emptied.filter(tooBigToKeep).sort((a, b) => b.bytes - a.bytes)
  if (big.length === 1) p.noRoom.push(`${big[0]!.name} is over 1 GB, too big for Trash to keep a copy of.`)
  else if (big.length > 1) p.noRoom.push(`${big.length} tables are over 1 GB, too big for Trash to keep a copy of: ${big.slice(0, 3).map((t) => t.name).join(', ')}${big.length > 3 ? ', …' : ''}.`)
  if (p.bytes > KEEP_TOTAL_MAX) p.noRoom.push('Together they are more than 4 GB, more than Trash keeps from one statement.')
  if (p.run.length === 0 && p.blocked.length === 0 && p.settle.length === 0) p.blocked.push('Nothing is left to empty.')
  return p
}
