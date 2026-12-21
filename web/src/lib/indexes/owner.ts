/*
Creating and dropping a Postgres index through Argus, as the table's owner
(internal/tunnel/maint_index.go). Postgres lets only a table's owner index
it, so a DBA whose role does not own an application's table cannot. Instead
the index is sent as a maintenance run: approved where the database's
changes wait (a drop always), then run by the agent as the server's admin
account, recorded under Maintenance and in the audit log.

The control plane builds the statement from these options; this file
mirrors it for the preview, quoting the same way, and owner.test.ts holds
the same texts as the Go test so the two cannot drift apart unseen.
*/

import type { Ix, IxTable } from '~/lib/indexes/model'
import type { IxSpec } from '~/lib/indexes/statements'

/** The access methods Argus builds as the owner (tunnel.MaintIndexMethods). */
export const OWNER_METHODS = ['btree', 'hash', 'gin', 'gist', 'brin', 'spgist']

const KEYWORDS = new Set(`all analyse analyze and any array as asc asymmetric authorization binary both case
cast check collate collation column concurrently constraint create cross current_catalog current_date
current_role current_schema current_time current_timestamp current_user default deferrable desc distinct
do else end except false fetch for foreign freeze from full grant group having ilike in initially inner
intersect into is isnull join lateral leading left like limit localtime localtimestamp natural not
notnull null offset on only or order outer overlaps placing primary references returning right select
session_user similar some symmetric system_user table tablesample then to trailing true union unique
user using variadic verbose when where window with`.split(/\s+/))

/** tunnel.PGIndexIdent: bare when lower case and not reserved, quoted otherwise. */
export const ownerIdent = (n: string) => (/^[a-z_][a-z0-9_]*$/.test(n) && !KEYWORDS.has(n) ? n : `"${n.replace(/"/g, '""')}"`)

const nameWhy = (n: string) => {
  if (!n) return 'A name is empty'
  if (new TextEncoder().encode(n).length > 63) return `${n} is longer than 63 bytes`
  if (/[\r\n\0]/.test(n)) return `${n} has a line break in it`
  return null
}

/** The run's options for a new index, or why Argus cannot build it as the owner. */
export function ownerCreate(t: IxTable, s: IxSpec): { options?: Record<string, string>; target?: { schema: string; table: string; index: string }; why?: string } {
  if (!s.columns.length) return { why: 'Pick at least one column for the key' }
  if (s.where.trim()) return { why: 'Argus does not build a partial index as the owner: its WHERE would run as the server’s admin account. Make it as your own role instead' }
  if (s.columns.some((c) => c.expr || c.special)) return { why: 'Argus does not build an index on an expression as the owner: the expression would run as the server’s admin account. Make it as your own role instead' }
  if (!s.online) return { why: 'Argus always builds without blocking writes (CONCURRENTLY)' }
  const method = s.kind || 'btree'
  if (!OWNER_METHODS.includes(method)) return { why: `${method} is not an index method Argus builds` }
  if (method !== 'btree' && s.unique) return { why: 'Only a B-tree index can be unique' }
  if (method !== 'btree' && s.columns.some((c) => c.desc)) return { why: 'Only a B-tree index can sort a column descending' }
  if (s.include.length && !['btree', 'gist', 'spgist'].includes(method)) return { why: 'Only B-tree, GiST and SP-GiST indexes can carry included columns' }
  if (s.columns.length + s.include.length > 32) return { why: 'An index has at most 32 columns' }
  const schema = t.schema ?? 'public'
  for (const n of [schema, t.name, s.name.trim(), ...s.columns.map((c) => c.name), ...s.include]) {
    const why = nameWhy(n)
    if (why) return { why }
  }
  const options: Record<string, string> = { columns: JSON.stringify(s.columns.map((c) => (c.desc ? { name: c.name, desc: true } : { name: c.name }))) }
  if (s.include.length) options.include = JSON.stringify(s.include)
  if (method !== 'btree') options.method = method
  if (s.unique) options.unique = 'true'
  return { options, target: { schema, table: t.name, index: s.name.trim() } }
}

/** The statement Argus runs for a new index: what the approver sees. */
export function ownerCreateSQL(t: IxTable, s: IxSpec): string {
  const keys = s.columns.map((c) => `${ownerIdent(c.name)}${c.desc ? ' DESC' : ''}`).join(', ')
  const include = s.include.length ? ` INCLUDE (${s.include.map(ownerIdent).join(', ')})` : ''
  return `CREATE ${s.unique ? 'UNIQUE ' : ''}INDEX CONCURRENTLY ${ownerIdent(s.name.trim())} ON ${ownerIdent(t.schema ?? 'public')}.${ownerIdent(t.name)} USING ${s.kind || 'btree'} (${keys})${include}`
}

/** The target of a drop, and its statement. */
export function ownerDrop(t: IxTable, i: Ix): { target: { schema: string; index: string }; sql: string } {
  const schema = t.schema ?? 'public'
  return { target: { schema, index: i.name }, sql: `DROP INDEX CONCURRENTLY ${ownerIdent(schema)}.${ownerIdent(i.name)}` }
}

/** Postgres's refusal of a statement because the role does not own the table. */
export const notOwner = (error: string | null | undefined) => !!error && /must be (the )?owner of|42501/i.test(error)
