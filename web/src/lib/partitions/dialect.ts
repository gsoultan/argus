/*
What the Partitions page asks of each engine: how to read a table's facts
before it is split, and the statements for every change. Each engine's file
(postgres, mysql, mssql, clickhouse) has one of these. The page never writes
SQL itself, so what it shows is what runs.
*/

import type { Plan, Pt, PtEngine, PtMethod, PtSpec, PtTable, Range } from '~/lib/partitions/model'

/** A column of a table, as the forms offer it. */
export interface PtColumn { name: string; type: string; notNull?: boolean }

/** What was read about one table before splitting it: its columns, and what stops or should slow the change. */
export interface PtFacts {
  columns: PtColumn[]
  /** Reasons it cannot be split from here at all. */
  refusals: string[]
  /** What to know first, whatever the spec. */
  warnings: string[]
  /** The engine's own facts, for its convert(). */
  extra?: unknown
}

/** One change offered on a partition or a table. */
export interface PtAction {
  key: string
  label: string
  hint?: string
  danger?: boolean
  plan: Plan
}

export interface PtDialect {
  engine: PtEngine
  /** What a table is split by, the default first. */
  methods: { value: PtMethod; label: string; hint: string }[]
  /** The engine's words for the catch-all partition. */
  catchWord: string
  /** Names a new partition after its table and range; SQL Server and ClickHouse name none. */
  names: boolean
  /** Adds ranges after the last one; absent where the engine makes partitions itself (ClickHouse). */
  addRanges?: (t: PtTable, rs: Range[]) => Plan
  /** Adds one list partition. */
  addList?: (t: PtTable, name: string, values: string[]) => Plan
  /** Adds the catch-all partition. */
  addCatchAll?: (t: PtTable) => Plan
  /** Adds (or with a negative n removes) hash buckets. */
  addBuckets?: (t: PtTable, n: number) => Plan
  /** Detach, empty, drop, merge, and the rest, for one partition. */
  partitionActions: (t: PtTable, p: Pt) => PtAction[]
  /** Changes to the whole partitioned table. */
  tableActions: (t: PtTable) => PtAction[]
  /** Reads a table's facts before it is split. */
  readFacts: (collect: Collected, t: PtTable) => Promise<PtFacts>
  /** Splits an existing table. */
  convert: (t: PtTable, s: PtSpec, f: PtFacts) => Plan
  /** Creates a new partitioned table from column lines. */
  create: (schema: string | undefined, name: string, columns: string[], s: PtSpec, extra?: { orderBy?: string }) => Plan
  /** A list split can have a partition for every other value: Postgres's DEFAULT, MariaDB's DEFAULT; not MySQL's. */
  listDefault?: boolean
  /** Splitting an existing table can add the key column to unique keys that lack it. */
  extendsKeys?: boolean
  /** What creating a table asks for beyond its columns: ClickHouse's ORDER BY. */
  orderBy?: boolean
  /** Why a method cannot be used on a column type, or ''. */
  methodProblem?: (m: PtMethod, type: string) => string
}

type Row = (string | null)[]
/** The workspace's collect, as the dialects use it. */
export type Collected = (sql: string, maxRows?: number, params?: (string | null)[]) => Promise<{ rows: Row[]; error?: { error?: string } }>

/** A read that must work, or the reason it did not. */
export async function must(collect: Collected, sql: string, what: string, max = 2000, params?: (string | null)[]): Promise<Row[]> {
  const r = await collect(sql, max, params)
  if (r.error) throw new Error(`${what}: ${r.error.error ?? 'refused'}`)
  return r.rows
}

/** A read that may fail (a catalog the level cannot see); undefined then. */
export async function may(collect: Collected, sql: string, max = 2000, params?: (string | null)[]): Promise<Row[] | undefined> {
  const r = await collect(sql, max, params)
  return r.error ? undefined : r.rows
}

export const num = (v: string | null | undefined) => Number(v ?? 0) || 0
export const SEP = '\u001f'
export const split = (v: string | null | undefined) => (v ? v.split(SEP).filter(Boolean) : [])
