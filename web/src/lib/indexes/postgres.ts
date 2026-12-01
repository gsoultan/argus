/*
Postgres's indexes for the Indexes page, read with ordinary recorded
statements as the person's own role: the catalogs show every index, and
pg_stat_user_indexes its scans, at any level. Statements here are only ever
put in a query tab, where they are checked, approved and recorded like
anything typed.
*/

import { commonNotes, explainUnused, sortNotes, type Ix, type IxColumn, type IxNote, type IxReport, type IxTable, type UnusedFacts } from '~/lib/indexes/model'

type Row = (string | null)[]

const SEP = '\u001f'

export const PG_IX_SQL = {
  /** Every user table, with its rows and size: tables with no index are listed too. */
  tables: `SELECT n.nspname, c.relname, greatest(c.reltuples, 0)::bigint::text, pg_relation_size(c.oid)::text
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'm') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\\_%'
ORDER BY 1, 2 LIMIT 2000`,

  /** Every index: its key in order (DESC and INCLUDE marked), kind, flags, size and scans. */
  indexes: `SELECT n.nspname, t.relname, c.relname, am.amname,
  i.indisprimary::text, i.indisunique::text, i.indisvalid::text,
  coalesce(pg_get_expr(i.indpred, i.indrelid, true), ''),
  pg_relation_size(c.oid)::text, coalesce(s.idx_scan, 0)::text,
  (SELECT string_agg(pg_get_indexdef(i.indexrelid, k, true)
      || CASE WHEN k <= i.indnkeyatts AND (i.indoption[k - 1] & 1) = 1 THEN ' DESC' ELSE '' END
      || CASE WHEN k > i.indnkeyatts THEN ' INCLUDE' ELSE '' END, E'\\x1f' ORDER BY k)
   FROM generate_series(1, i.indnatts) k),
  EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.indexrelid)::text,
  pg_get_indexdef(i.indexrelid)
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_class t ON t.oid = i.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
JOIN pg_am am ON am.oid = c.relam
LEFT JOIN pg_stat_user_indexes s ON s.indexrelid = i.indexrelid
WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\\_%'
ORDER BY 1, 2, 3 LIMIT 5000`,

  /** Foreign keys whose columns lead no index on the referencing table. */
  foreignKeys: `SELECT n.nspname, t.relname, c.conname,
  (SELECT string_agg(quote_ident(a.attname), ', ' ORDER BY x.n) FROM unnest(c.conkey) WITH ORDINALITY x(k, n)
     JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = x.k),
  c.confrelid::regclass::text
FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
WHERE c.contype = 'f' AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.conrelid
    AND (string_to_array(i.indkey::text, ' ')::int2[])[1:cardinality(c.conkey)] @> c.conkey)
LIMIT 200`,

  /** Every foreign key, for whether a never-read index still backs one. */
  allForeignKeys: `SELECT n.nspname || '.' || t.relname, c.conname,
  (SELECT string_agg(a.attname, E'\\x1f' ORDER BY x.n) FROM unnest(c.conkey) WITH ORDINALITY x(k, n)
     JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = x.k)
FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
WHERE c.contype = 'f' AND n.nspname NOT IN ('pg_catalog', 'information_schema')
LIMIT 2000`,

  /** Whether this server is a standby, and how many standbys read from it. */
  replicas: `SELECT pg_is_in_recovery()::text, (SELECT count(*) FROM pg_stat_replication)::text`,

  /** This database's recorded statements, most called first; fails when pg_stat_statements is not installed. */
  statements: `SELECT query, calls::text FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
ORDER BY calls DESC LIMIT 1000`,

  /** Since when the scan counts run, in seconds. */
  counting: `SELECT extract(epoch FROM now() - coalesce(d.stats_reset, pg_postmaster_start_time()))::bigint::text
FROM pg_stat_database d WHERE d.datname = current_database()`,
}

export const pgIdent = (name: string) => (/^[a-z_][a-z0-9_$]*$/.test(name) ? name : `"${name.replace(/"/g, '""')}"`)
export const pgQualified = (schema: string | undefined, name: string) => (schema ? `${pgIdent(schema)}.${pgIdent(name)}` : pgIdent(name))
const n = (v: string | null | undefined) => Number(v ?? 0) || 0
const b = (v: string | null | undefined) => v === 'true' || v === 't'

/** One key part as pg_get_indexdef wrote it, DESC and INCLUDE marked by the statement. */
export function pgColumn(part: string): IxColumn {
  let name = part
  const include = name.endsWith(' INCLUDE')
  if (include) name = name.slice(0, -' INCLUDE'.length)
  const desc = name.endsWith(' DESC')
  if (desc) name = name.slice(0, -' DESC'.length)
  return { name, ...(desc ? { desc } : {}), ...(include ? { include } : {}) }
}

export function pgTables(tables: Row[], indexes: Row[]): IxTable[] {
  const by = new Map<string, IxTable>()
  const key = (s: string, t: string) => `${s}.${t}`
  for (const r of tables) {
    const t: IxTable = { key: key(r[0] ?? '', r[1] ?? ''), schema: r[0] ?? '', name: r[1] ?? '', rows: n(r[2]), dataBytes: n(r[3]), indexes: [] }
    by.set(t.key, t)
  }
  for (const r of indexes) {
    const k = key(r[0] ?? '', r[1] ?? '')
    let t = by.get(k)
    if (!t) { t = { key: k, schema: r[0] ?? '', name: r[1] ?? '', indexes: [] }; by.set(k, t) }
    const ix: Ix = {
      name: r[2] ?? '', kind: r[3] ?? '', primary: b(r[4]), unique: b(r[5]), invalid: !b(r[6]),
      where: r[7] || undefined, bytes: n(r[8]), reads: n(r[9]),
      columns: (r[10] ?? '').split(SEP).filter(Boolean).map(pgColumn), constraint: b(r[11]), def: r[12] ?? undefined,
    }
    t.indexes.push(ix)
  }
  return [...by.values()]
}

export const pgDrop = (t: IxTable, i: Ix) => `-- ${i.def ?? i.name}\nDROP INDEX CONCURRENTLY ${pgQualified(t.schema, i.name)};`

/** Foreign keys with no index, as notes on the referencing table. */
export function pgForeignKeyNotes(rows: Row[]): IxNote[] {
  return rows.map((r) => {
    const table = `${r[0]}.${r[1]}`
    return {
      id: `fk:${table}:${r[2]}`, table, severity: 'low' as const,
      title: `Foreign key ${r[2]} (${r[3]}) has no index`,
      why: `Deleting or changing a row in ${r[4]} has to find the rows here that point at it. Without an index on (${r[3]}) each one reads the whole table, and joins on it are slow too.`,
      sql: `CREATE INDEX CONCURRENTLY ON ${pgQualified(r[0] ?? '', r[1] ?? '')} (${r[3]});`,
      create: { columns: (r[3] ?? '').split(', ').map((c) => (/^".*"$/.test(c) ? c.slice(1, -1).replace(/""/g, '"') : c)) },
    }
  })
}

export function pgInvalidNotes(tables: IxTable[]): IxNote[] {
  const out: IxNote[] = []
  for (const t of tables) for (const i of t.indexes) {
    if (!i.invalid) continue
    out.push({
      id: `invalid:${t.key}:${i.name}`, table: t.key, index: i.name, severity: 'medium',
      title: `${i.name} is invalid`,
      why: 'A CREATE INDEX CONCURRENTLY that failed leaves this behind: no query uses it, but every write still updates it. Rebuild it, or drop it and create it again.',
      sql: `REINDEX INDEX CONCURRENTLY ${pgQualified(t.schema, i.name)};`,
    })
  }
  return out
}

export function analyzePgIndexes(tables: Row[], indexes: Row[], fks: Row[], countingS?: number): IxReport {
  const ts = pgTables(tables, indexes)
  return {
    engine: 'postgres', tables: ts, countingS,
    notes: sortNotes([...pgInvalidNotes(ts), ...pgForeignKeyNotes(fks), ...commonNotes(ts, { drop: pgDrop }, countingS)]),
    truncated: indexes.length >= 5000,
  }
}

type Collect = (sql: string, maxRows?: number) => Promise<{ rows: Row[]; error?: { error?: string } }>

/** Reads it all, one recorded statement at a time. */
export async function readPgIndexes(collect: Collect): Promise<IxReport> {
  const ix = await collect(PG_IX_SQL.indexes, 5000)
  if (ix.error) throw new Error(ix.error.error ?? 'Postgres refused to list the indexes')
  const tables = await collect(PG_IX_SQL.tables, 2000)
  const fks = await collect(PG_IX_SQL.foreignKeys, 200)
  const c = await collect(PG_IX_SQL.counting, 1)
  const countingS = c.error || !c.rows[0] ? undefined : n(c.rows[0][0])
  const r = analyzePgIndexes(tables.error ? [] : tables.rows, ix.rows, fks.error ? [] : fks.rows, countingS)
  if (!r.notes.some((x) => x.id.startsWith('unused:'))) return r
  return explainUnused(r, pgUnusedFacts(
    await collect(PG_IX_SQL.allForeignKeys, 2000), await collect(PG_IX_SQL.replicas, 1), await collect(PG_IX_SQL.statements, 1000)))
}

type Answer = { rows: Row[]; error?: unknown }

/** What the never-read checks need, from three reads; a read that failed is left out, not guessed. */
export function pgUnusedFacts(fks: Answer, rep: Answer, st: Answer): UnusedFacts {
  const r = rep.error ? undefined : rep.rows[0]
  return {
    replicaWord: 'standby',
    ...(fks.error ? {} : { foreignKeys: fks.rows.map((x) => ({ table: x[0] ?? '', name: x[1] ?? '', columns: (x[2] ?? '').split(SEP).filter(Boolean) })) }),
    ...(r ? { isReplica: b(r[0]), replicas: n(r[1]) } : {}),
    ...(st.error ? {} : { statements: st.rows.filter((x) => x[0] && !x[0].startsWith('<insufficient')).map((x) => ({ text: x[0]!, calls: n(x[1]) })) }),
  }
}
