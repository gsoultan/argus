/**
 * Who owns an object in the tree and when it was made, as each engine records
 * it. Where the engine keeps nothing the line says so in words rather than
 * staying blank: Postgres records no creation time for anything, and MySQL
 * and ClickHouse tables have no owner. ClickHouse's date is when the table's
 * definition last changed (metadata_modification_time).
 */

export type FactsDialect = 'postgres' | 'mssql' | 'mysql' | 'clickhouse'

export interface ObjectMeta {
  kind: string
  owner?: string
  ownerViaSchema?: boolean
  created?: string
  altered?: string
}

export interface Fact {
  label: string
  value: string
  /** The engine does not record it; shown dimmed and in italics. */
  missing?: boolean
  /** Said after the value, dimmed. */
  note?: string
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec']

/**
 * A server's local time, YYYY-MM-DDTHH:MM:SS, as "3 Mar 2025, 14:02". Read
 * as written, not converted: the server sends no zone.
 */
export function serverTime(s: string | undefined, withTime = true): string {
  const m = /^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2}))?/.exec(s ?? '')
  if (!m) return ''
  const date = `${Number(m[3])} ${MONTHS[Number(m[2]) - 1]} ${m[1]}`
  return withTime && m[4] ? `${date}, ${m[4]}:${m[5]}` : date
}

const ENGINE: Record<FactsDialect, string> = { postgres: 'Postgres', mssql: 'SQL Server', mysql: 'MySQL', clickhouse: 'ClickHouse' }

/** The lines shown under an opened object, before its columns. */
export function objectFacts(dialect: FactsDialect, o: ObjectMeta): Fact[] {
  const out: Fact[] = []
  if (dialect === 'mysql') {
    out.push({ label: 'Owner', value: o.kind === 'table' || o.kind === 'view' ? 'MySQL tables have no owner' : 'MySQL has no owners', missing: true })
  } else if (dialect === 'clickhouse') {
    out.push({ label: 'Owner', value: 'ClickHouse has no owners', missing: true })
  } else if (o.owner) {
    out.push({ label: 'Owner', value: o.owner, note: o.ownerViaSchema ? 'through its schema' : undefined })
  }
  const made = serverTime(o.created)
  out.push(made ? { label: 'Created', value: made } : { label: 'Created', value: `not recorded by ${ENGINE[dialect]}`, missing: true })
  const altered = serverTime(o.altered)
  if (altered && o.altered !== o.created) out.push({ label: 'Last altered', value: altered })
  return out
}

/**
 * The owner to show on the object's own row, when it differs from its
 * schema's: the one worth noticing without opening every table.
 */
export function ownerApart(o: ObjectMeta, schemaOwner: string | undefined): string | undefined {
  if (!o.owner || !schemaOwner || o.ownerViaSchema) return undefined
  return o.owner === schemaOwner ? undefined : o.owner
}

/** The hover text's owner and date part, joined with " · ". */
export function factsTitle(dialect: FactsDialect, o: ObjectMeta): string {
  return objectFacts(dialect, o).map((f) => `${f.label.toLowerCase()} ${f.value}`).join(' · ')
}
