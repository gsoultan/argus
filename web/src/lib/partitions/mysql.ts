/*
MySQL's and MariaDB's partitions for the Partitions page, from
information_schema as the person's own user, so every table they may see is
listed at any level. Changes are ALTER TABLE statements run as the person's
user, which Owner and DBA may run.

MySQL changes partitioning in place: ALTER TABLE … PARTITION BY rebuilds
the table with its rows, keys and grants. What it refuses is checked first,
so the page says why instead of the server: a foreign key either way, a
unique key without the split column, a FULLTEXT or SPATIAL index.

Dropping or emptying a partition removes its rows and nothing keeps a copy
(no Trash on MySQL). The agent's guard stops both until the name is typed.
*/

import { myIdent } from '~/lib/mysqlPerformance'
import {
  BIG_COPY, commonNotes, listLiteral, manyNotes, ranges as layRanges, refuse, sizePhrase, sortNotes, specProblem, valueKind,
  type Plan, type Pt, type PtMethod, type PtReport, type PtSpec, type PtTable, type Range,
} from '~/lib/partitions/model'
import { may, must, num, type Collected, type PtAction, type PtDialect, type PtFacts } from '~/lib/partitions/dialect'
import { bytes } from '~/lib/pgPerformance'

type Row = (string | null)[]

export const MY_PT_SQL = {
  version: 'SELECT VERSION()',

  /** Every base table, one row per partition (one row with no name when it is not partitioned). */
  partitions: `SELECT p.TABLE_NAME, COALESCE(p.PARTITION_NAME, ''), COALESCE(p.PARTITION_METHOD, ''), COALESCE(p.PARTITION_EXPRESSION, ''),
  COALESCE(p.PARTITION_DESCRIPTION, ''), COALESCE(p.TABLE_ROWS, 0), COALESCE(p.DATA_LENGTH, 0) + COALESCE(p.INDEX_LENGTH, 0),
  COALESCE(p.SUBPARTITION_NAME, '')
FROM information_schema.PARTITIONS p
JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = p.TABLE_SCHEMA AND t.TABLE_NAME = p.TABLE_NAME
WHERE p.TABLE_SCHEMA = DATABASE() AND t.TABLE_TYPE = 'BASE TABLE'
ORDER BY p.TABLE_NAME, p.PARTITION_ORDINAL_POSITION, p.SUBPARTITION_ORDINAL_POSITION LIMIT 20000`,

  /** Every column's type, for the key's type and the forms. */
  columns: `SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, ORDINAL_POSITION LIMIT 20000`,
}

/** The facts of one table, by name as a literal. */
export const myFactsSQL = (table: string) => {
  const t = `'${table.replace(/\\/g, '\\\\').replace(/'/g, "''")}'`
  return {
    /** Unique keys and their columns; FULLTEXT and SPATIAL indexes. */
    indexes: `SELECT INDEX_NAME, NON_UNIQUE, COLUMN_NAME, INDEX_TYPE, COALESCE(SUB_PART, '') FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ${t} ORDER BY INDEX_NAME, SEQ_IN_INDEX`,
    /** Foreign keys from it and into it. */
    foreignKeys: `SELECT CONSTRAINT_NAME, TABLE_NAME, REFERENCED_TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS
WHERE CONSTRAINT_SCHEMA = DATABASE() AND (TABLE_NAME = ${t} OR REFERENCED_TABLE_NAME = ${t})`,
    table: `SELECT ENGINE, COALESCE(TABLE_ROWS, 0), COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0) FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ${t}`,
  }
}

const lit = (v: string) => `'${v.replace(/\\/g, '\\\\').replace(/'/g, "''")}'`
const unquote = (s: string) => s.trim().replace(/^`(.*)`$/s, '$1').replace(/``/g, '`')

/** A partition method as the page knows it. */
function methodOf(m: string): PtMethod | undefined {
  const x = m.toUpperCase()
  if (x.startsWith('RANGE')) return 'range'
  if (x.startsWith('LIST')) return 'list'
  if (x.includes('HASH')) return 'hash'
  if (x.includes('KEY')) return 'key'
  return undefined
}

/** The bare column of a key, when the key is one column. */
function keyColumn(expr: string): string | undefined {
  const parts = expr.split(',').map((p) => p.trim())
  if (parts.length !== 1) return undefined
  return /^`(?:[^`]|``)+`$|^[A-Za-z_][\w$]*$/.test(parts[0]!) ? unquote(parts[0]!) : undefined
}

/** One literal of a description: MAXVALUE is open, quotes come off. */
function descValue(v: string): string | undefined {
  const s = v.trim()
  if (/^MAXVALUE$/i.test(s)) return undefined
  const m = /^'((?:[^'\\]|\\.|'')*)'$/s.exec(s)
  return m ? m[1]!.replace(/''/g, "'").replace(/\\(.)/g, '$1') : s
}

function descItems(s: string): string[] {
  const out: string[] = []
  let cur = '', q = false
  for (const c of s) {
    if (c === "'") q = !q
    if (c === ',' && !q) { out.push(cur.trim()); cur = '' } else cur += c
  }
  if (cur.trim()) out.push(cur.trim())
  return out
}

export function myTables(rows: Row[], columns: Row[]): PtTable[] {
  const types = new Map<string, string>()
  for (const c of columns) types.set(`${c[0]}\u0000${c[1]}`, c[2] ?? '')
  const by = new Map<string, PtTable>()
  for (const r of rows) {
    const name = r[0] ?? ''
    let t = by.get(name)
    if (!t) {
      const method = methodOf(r[2] ?? '')
      const col = method ? keyColumn(r[3] ?? '') : undefined
      t = { key: name, name, partitions: [], rows: 0, bytes: 0 }
      if (method) {
        t.method = method
        t.keyText = `${r[2]}(${r[3]})`
        if (col) { t.columns = [col]; t.keyType = types.get(`${name}\u0000${col}`) }
      }
      by.set(name, t)
    }
    t.rows! += num(r[5])
    t.bytes! += num(r[6])
    if (!r[1]) continue
    // A subpartitioned partition is several rows: count it once.
    const prev = t.partitions[t.partitions.length - 1]
    if (r[7] && prev?.name === r[1]) { prev.rows! += num(r[5]); prev.bytes! += num(r[6]); continue }
    const desc = r[4] ?? ''
    const p: Pt = { name: r[1], bound: desc, rows: num(r[5]), bytes: num(r[6]), ...(r[7] ? { sub: true } : {}) }
    if (t.method === 'range') {
      const items = descItems(desc)
      p.to = items.length === 1 ? descValue(items[0]!) : (items.every((i) => /^MAXVALUE$/i.test(i)) ? undefined : desc)
      p.from = prev?.to
      if (p.to === undefined) p.catchAll = true
      p.bound = p.to === undefined ? 'VALUES LESS THAN MAXVALUE' : `VALUES LESS THAN (${desc})`
    } else if (t.method === 'list') {
      if (/^DEFAULT$/i.test(desc.trim())) { p.catchAll = true; p.bound = 'DEFAULT' } else {
        p.values = descItems(desc).map((v) => descValue(v) ?? v)
        p.bound = `VALUES IN (${desc})`
      }
    } else p.bound = ''
    t.partitions.push(p)
  }
  return [...by.values()]
}

export function analyzeMy(rows: Row[], columns: Row[], version = '', now = new Date()): PtReport {
  const ts = myTables(rows, columns)
  const pt = ts.filter((t) => t.method)
  const mariadb = /mariadb/i.test(version)
  return {
    engine: 'mysql', tables: ts, mariadb, version: num(version.split('.')[0]),
    notes: sortNotes([
      ...commonNotes(pt, now, mariadb ? 'catch-all partition' : 'MAXVALUE partition').filter((n) => !(n.id.startsWith('no-catch:') && !mariadb && pt.find((t) => t.key === n.table)?.method === 'list')),
      ...manyNotes(pt, 1000, 'Every open of the table opens each partition’s files, and the limit is 8,192.'),
    ]),
    truncated: rows.length >= 20000,
  }
}

export async function readMyPartitions(collect: Collected): Promise<PtReport> {
  const rows = await must(collect, MY_PT_SQL.partitions, 'MySQL refused to list the partitions', 20000)
  const cols = (await may(collect, MY_PT_SQL.columns, 20000)) ?? []
  const v = await may(collect, MY_PT_SQL.version, 1)
  return analyzeMy(rows, cols, v?.[0]?.[0] ?? '')
}

// ---- Statements ----

/** A range bound: numbers bare for a number key, anything else quoted. */
const boundLit = (v: string, type?: string) => (valueKind(type) === 'number' && Number.isFinite(Number(v)) && v.trim() !== '' ? v : lit(v))
const pName = (s: string) => myIdent(`p${s}`.slice(0, 64))

function rangeDefs(rs: Range[], type?: string): string[] {
  return rs.map((r) => `PARTITION ${pName(r.suffix)} VALUES LESS THAN (${boundLit(r.to, type)})`)
}

/** RANGE COLUMNS takes a date or a string; plain RANGE takes an integer. Both are written so MySQL reads them back the same. */
function addRanges(t: PtTable, rs: Range[]): Plan {
  if (t.method !== 'range') return refuse(`${t.name} is split by ${t.method}, not by range.`)
  if (!t.columns?.length) return refuse(`${t.name}’s key is ${t.keyText}; ranges of an expression are added in a query tab.`)
  const defs = rangeDefs(rs, t.keyType)
  const max = t.partitions.find((p) => p.catchAll)
  if (max) {
    return {
      why: `New ranges go before ${max.name}, the MAXVALUE partition, so MySQL rewrites ${max.name}${max.rows ? ` and moves its rows that fall in them (about ${max.rows.toLocaleString()} now)` : ''}.`,
      steps: [{ title: `Split ${max.name} into the new ranges and itself`, sql: `ALTER TABLE ${myIdent(t.name)} REORGANIZE PARTITION ${myIdent(max.name)} INTO (\n  ${[...defs, `PARTITION ${myIdent(max.name)} VALUES LESS THAN (MAXVALUE)`].join(',\n  ')}\n);` }],
    }
  }
  return { steps: [{ title: `Add ${rs.length} ${rs.length === 1 ? 'range' : 'ranges'}`, sql: `ALTER TABLE ${myIdent(t.name)} ADD PARTITION (\n  ${defs.join(',\n  ')}\n);` }] }
}

function addList(t: PtTable, name: string, values: string[]): Plan {
  if (t.method !== 'list') return refuse(`${t.name} is split by ${t.method}, not by lists of values.`)
  if (t.partitions.some((p) => p.catchAll)) return refuse(`${t.name} has a DEFAULT partition, so a new list is split out of it with REORGANIZE PARTITION in a query tab.`)
  const vals = values.map((v) => listLiteral(v, lit, valueKind(t.keyType) === 'number')).join(', ')
  return { steps: [{ title: `Partition for ${values.join(', ')}`, sql: `ALTER TABLE ${myIdent(t.name)} ADD PARTITION (PARTITION ${myIdent(name)} VALUES IN (${vals}));` }] }
}

function addCatchAllFor(mariadb: boolean) {
  return (t: PtTable): Plan => {
    if (t.partitions.some((p) => p.catchAll)) return refuse(`${t.name} already has one.`)
    if (t.method === 'range') return { steps: [{ title: 'A partition for everything after the last range', sql: `ALTER TABLE ${myIdent(t.name)} ADD PARTITION (PARTITION ${myIdent('p_max')} VALUES LESS THAN (MAXVALUE));` }] }
    if (t.method === 'list') {
      if (!mariadb) return refuse('MySQL has no default partition for a list: every value must be listed. MariaDB has one.')
      return { steps: [{ title: 'A partition for every value no list names', sql: `ALTER TABLE ${myIdent(t.name)} ADD PARTITION (PARTITION ${myIdent('p_other')} DEFAULT);` }] }
    }
    return refuse('A table split by hash or key has no catch-all: every row has a bucket.')
  }
}

function addBuckets(t: PtTable, n: number): Plan {
  if (t.method !== 'hash' && t.method !== 'key') return refuse(`${t.name} is not split by hash or key.`)
  if (n === 0) return refuse('Add or remove at least one.')
  if (n < 0 && t.partitions.length + n < 1) return refuse('A table keeps at least one partition.')
  return {
    why: `MySQL moves rows between the buckets, so it rewrites ${t.name}${t.bytes ? ` (${bytes(t.bytes)})` : ''}. Nothing is lost.`,
    steps: [{
      title: n > 0 ? `Add ${n} ${n === 1 ? 'bucket' : 'buckets'}` : `Merge away ${-n} ${n === -1 ? 'bucket' : 'buckets'}`,
      sql: n > 0 ? `ALTER TABLE ${myIdent(t.name)} ADD PARTITION PARTITIONS ${n};` : `ALTER TABLE ${myIdent(t.name)} COALESCE PARTITION ${-n};`,
    }],
  }
}

function partitionActions(t: PtTable, p: Pt): PtAction[] {
  const out: PtAction[] = [{
    key: 'truncate', label: 'Empty', hint: 'no copy kept', danger: true,
    plan: {
      destructive: true,
      why: `Every row of ${p.name} goes${p.rows ? `, about ${p.rows.toLocaleString()}` : ''}, and nothing keeps a copy. Check that a recent backup exists first.`,
      steps: [{ title: `Empty ${p.name}`, sql: `ALTER TABLE ${myIdent(t.name)} TRUNCATE PARTITION ${myIdent(p.name)};` }],
    },
  }]
  if (t.method === 'range' || t.method === 'list') out.push({
    key: 'drop', label: 'Drop', hint: 'no copy kept', danger: true,
    plan: {
      destructive: true,
      why: `${p.name} and its rows go${p.rows ? `, about ${p.rows.toLocaleString()}` : ''}, and nothing keeps a copy.${t.method === 'range' && !p.catchAll ? ' New rows in its range then go to the next partition up.' : ''}${t.method === 'list' ? ' Its values are then refused until another partition lists them.' : ''}`,
      steps: [{ title: `Drop ${p.name}`, sql: `ALTER TABLE ${myIdent(t.name)} DROP PARTITION ${myIdent(p.name)};` }],
    },
  })
  return out
}

function tableActions(t: PtTable): PtAction[] {
  if (!t.method) return []
  return [{
    key: 'remove', label: 'Remove partitioning', hint: 'keeps every row',
    plan: {
      why: `MySQL rewrites ${t.name}${t.bytes ? ` (${bytes(t.bytes)})` : ''} as one ordinary table with every row. Writes wait while it copies.`,
      steps: [{ title: 'Remove partitioning', sql: `ALTER TABLE ${myIdent(t.name)} REMOVE PARTITIONING;` }],
    },
  }]
}

// ---- Splitting ----

interface MyExtra { uniques: { name: string; columns: string[] }[]; engine: string; mariadb: boolean }

/** A unique key's parts as written in an index definition: plain columns quoted, prefixes as they are. */
const keyParts = (cols: string[]) => cols.map((c) => (/\(\d+\)$/.test(c) ? c : myIdent(c)))

/** Rewrites a unique key that lacks the split column to end with it, in the same ALTER TABLE. */
function extendKey(u: { name: string; columns: string[] }, col: string): string {
  const parts = [...keyParts(u.columns), myIdent(col)].join(', ')
  return u.name === 'PRIMARY' ? `DROP PRIMARY KEY, ADD PRIMARY KEY (${parts})` : `DROP INDEX ${myIdent(u.name)}, ADD UNIQUE KEY ${myIdent(u.name)} (${parts})`
}

export async function readMyFacts(collect: Collected, t: PtTable, mariadb = false): Promise<PtFacts> {
  const sql = myFactsSQL(t.name)
  const cols = await must(collect, `SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ${lit(t.name)} ORDER BY ORDINAL_POSITION`, 'Could not read the columns')
  const ix = await must(collect, sql.indexes, 'Could not read the indexes')
  const fks = await must(collect, sql.foreignKeys, 'Could not read the foreign keys')
  const info = (await must(collect, sql.table, 'Could not read the table', 1))[0] ?? []
  return myFacts(t, cols, ix, fks, info, mariadb)
}

export function myFacts(t: PtTable, cols: Row[], ix: Row[], fks: Row[], info: Row, mariadb = false): PtFacts {
  const refusals: string[] = [], warnings: string[] = []
  const uniques = new Map<string, string[]>()
  const special = new Set<string>()
  for (const r of ix) {
    if (r[3] === 'FULLTEXT' || r[3] === 'SPATIAL') special.add(`${r[0]} (${(r[3] ?? '').toLowerCase()})`)
    // An expression part (no column) or a prefix keeps its own words, so it is never rewritten here.
    if (r[1] === '0') uniques.set(r[0] ?? '', [...(uniques.get(r[0] ?? '') ?? []), r[2] == null ? '\u0000' : r[4] ? `${myIdent(r[2])}(${r[4]})` : r[2]])
  }
  if (fks.length) refusals.push(`InnoDB cannot partition a table with foreign keys, and ${t.name} has ${fks.map((f) => (f[1] === t.name ? `${f[0]} to ${f[2]}` : `${f[0]} from ${f[1]}`)).join(', ')}. Drop them first.`)
  if (special.size) refusals.push(`A partitioned table cannot have FULLTEXT or SPATIAL indexes: ${[...special].join(', ')}.`)
  const engine = info[0] ?? ''
  if (engine && !/^(InnoDB|MyISAM|Aria)$/i.test(engine)) refusals.push(`${t.name} uses ${engine}, which MySQL cannot partition.`)
  const size = num(info[2])
  if (size >= BIG_COPY) warnings.push(`It holds ${sizePhrase({ rows: num(info[1]), bytes: size })}. MySQL rewrites the whole table, which needs about ${bytes(size)} of free disk again, and writes wait until it finishes.`)
  else warnings.push('MySQL rewrites the table with its rows; writes wait until it finishes.')
  return {
    columns: cols.map((r) => ({ name: r[0] ?? '', type: r[1] ?? '', notNull: r[2] === 'NO' })),
    refusals, warnings,
    extra: { uniques: [...uniques].map(([name, columns]) => ({ name, columns })), engine, mariadb } satisfies MyExtra,
  }
}

/** The PARTITION BY clause and its partitions for a spec. */
function partitionClause(s: PtSpec, mariadb: boolean): string {
  const col = myIdent(s.column)
  const k = valueKind(s.columnType)
  if (s.method === 'hash' || s.method === 'key') {
    return k === 'number' && s.method === 'hash' ? `PARTITION BY HASH (${col}) PARTITIONS ${s.buckets}` : `PARTITION BY KEY (${col}) PARTITIONS ${s.buckets}`
  }
  const defs: string[] = []
  if (s.method === 'list') {
    for (const l of s.lists) defs.push(`PARTITION ${myIdent(l.name)} VALUES IN (${l.values.map((v) => listLiteral(v, lit, k === 'number')).join(', ')})`)
    if (s.after && mariadb) defs.push(`PARTITION ${myIdent('p_other')} DEFAULT`)
    return `PARTITION BY LIST COLUMNS (${col}) (\n  ${defs.join(',\n  ')}\n)`
  }
  const rs = layRanges(s.from, s.count, s.unit, s.step)
  if (s.before && rs[0]) defs.push(`PARTITION ${myIdent('p_before')} VALUES LESS THAN (${boundLit(rs[0].from, s.columnType)})`)
  defs.push(...rangeDefs(rs, s.columnType))
  if (s.after) defs.push(`PARTITION ${myIdent('p_max')} VALUES LESS THAN (MAXVALUE)`)
  return `PARTITION BY RANGE COLUMNS (${col}) (\n  ${defs.join(',\n  ')}\n)`
}

function methodProblemFor(mariadb: boolean) {
  return (m: PtMethod, type: string): string => {
    const t = type.toLowerCase()
    const k = valueKind(t)
    if (m === 'range') {
      if (/^timestamp/.test(t)) return 'MySQL splits a TIMESTAMP column by range only through UNIX_TIMESTAMP(), which this form does not write. Use a DATETIME or DATE column, or write it in a query tab.'
      if (k !== 'date' && k !== 'time' && k !== 'number') return `Ranges are laid out by date or number; ${type} is neither.`
    }
    if (m === 'list' && /^(timestamp|float|double|decimal|json|blob|text|.*text)/.test(t)) return `MySQL cannot split by a list of ${type} values.`
    if (m === 'hash' && k !== 'number') return `Hash takes an integer column; split ${type} by key instead.`
    if (!mariadb && m === 'list' && /^enum/.test(t)) return ''
    return ''
  }
}

function convertFor(mariadb: boolean) {
  return (t: PtTable, s: PtSpec, f: PtFacts): Plan => {
    if (f.refusals.length) return refuse(f.refusals.join(' '), f.warnings)
    const x = f.extra as MyExtra
    const problem = specProblem(s) || methodProblemFor(mariadb)(s.method, s.columnType ?? '')
    if (problem) return refuse(problem, f.warnings)
    const missing = x.uniques.filter((u) => !u.columns.includes(s.column))
    const lacking = (us: typeof missing) => us.map((u) => `${u.name === 'PRIMARY' ? 'the primary key' : u.name} (${u.columns.map((c) => (c === '\u0000' ? 'an expression' : c)).join(', ')})`).join(', ')
    if (missing.length && !s.extendKeys) {
      return refuse(`Every unique key of a partitioned table must include ${s.column}, and ${lacking(missing)} ${missing.length === 1 ? 'does' : 'do'} not. Allow adding it, or pick a column they include.`, f.warnings)
    }
    const odd = missing.filter((u) => u.columns.includes('\u0000'))
    if (odd.length) return refuse(`${lacking(odd)} ${odd.length === 1 ? 'is' : 'are'} unique on an expression, which cannot take ${s.column}. Change ${odd.length === 1 ? 'it' : 'them'} in a query tab.`, f.warnings)
    const warnings = [...f.warnings]
    if (s.method === 'list' && !mariadb) warnings.push('MySQL has no default partition for a list: a row whose value no list names is refused.')
    if (s.method === 'range' && !s.after) warnings.push('With no MAXVALUE partition, a row after the last range is refused.')
    const col = f.columns.find((c) => c.name === s.column)
    if (missing.length) warnings.push(`${missing.map((u) => (u.name === 'PRIMARY' ? 'The primary key' : u.name)).join(', ')} will be unique on ${s.column} too: two rows may then share ${missing.map((u) => `(${u.columns.join(', ')})`).join(', ')} if their ${s.column} differs.`)
    if (col && !col.notNull && missing.some((u) => u.name === 'PRIMARY')) warnings.push(`${s.column} joins the primary key, so it becomes NOT NULL; a row with NULL there stops the change, and nothing is altered.`)
    if (col && !col.notNull && s.method === 'range' && !s.before) warnings.push(`${s.column} may be NULL, and MySQL puts NULL below every range: without a partition for older rows, those rows are refused.`)
    return {
      why: `${t.name} keeps its name, rows, keys and grants; MySQL rewrites it split by ${s.method}.`,
      steps: [{ title: `Split ${t.name} by ${s.method} on ${s.column}`, sql: `ALTER TABLE ${myIdent(t.name)} ${missing.length ? `${missing.map((u) => extendKey(u, s.column)).join(',\n  ')}\n` : ''}${partitionClause(s, mariadb)};` }],
      warnings,
    }
  }
}

function createFor(mariadb: boolean) {
  return (_schema: string | undefined, name: string, columns: string[], s: PtSpec): Plan => {
    const problem = specProblem(s) || (s.columnType ? methodProblemFor(mariadb)(s.method, s.columnType) : '')
    if (problem) return refuse(problem)
    if (!name.trim()) return refuse('Name the table.')
    if (!columns.length) return refuse('Add its columns, one a line: a name and a type.')
    return {
      steps: [{ title: `Create ${name.trim()}, split by ${s.method}`, sql: `CREATE TABLE ${myIdent(name.trim())} (\n  ${columns.join(',\n  ')}\n) ${partitionClause(s, mariadb)};` }],
      warnings: ['Every primary key and unique key must include the split column.'],
    }
  }
}

export function myPtDialect(mariadb: boolean): PtDialect {
  return {
    engine: 'mysql',
    catchWord: mariadb ? 'catch-all partition' : 'MAXVALUE partition',
    names: true,
    methods: [
      { value: 'range', label: 'Range', hint: 'By date or number: a partition a month, a year, a million ids. Old ranges are dropped whole.' },
      { value: 'list', label: 'List', hint: mariadb ? 'By value: a partition for each region, tenant or status, and a DEFAULT for the rest.' : 'By value: a partition for each region, tenant or status. Every value must be listed.' },
      { value: 'hash', label: 'Hash', hint: 'An integer column spread evenly over a number of partitions.' },
      { value: 'key', label: 'Key', hint: 'Any column spread evenly by MySQL’s own hash.' },
    ],
    listDefault: mariadb, extendsKeys: true,
    addRanges, addList, addCatchAll: addCatchAllFor(mariadb), addBuckets, partitionActions, tableActions,
    readFacts: (c, t) => readMyFacts(c, t, mariadb),
    convert: convertFor(mariadb), create: createFor(mariadb), methodProblem: methodProblemFor(mariadb),
  }
}
