/*
Who may own what, as the tree's Change owner… and the table designer ask
it. Read as the person's role through the session, like any catalogue read.

"Lendable" mirrors the agent's check on a pg.as_owner owner and on the role
a hand-over gives an object to (internal/agent/maint_owner.go): not a
superuser, not one of Postgres's own roles, no server file or program
access, not one of Argus's own (argus-managed) roles. The agent checks
again when it runs; this only keeps the console from offering what it would
refuse after someone had approved it.
*/

import { ident } from '~/lib/resultView'

const lendable = (r: string) => String.raw`(NOT ${r}.rolsuper AND ${r}.oid >= 16384 AND ${r}.rolname NOT LIKE 'pg\_%'
  AND NOT EXISTS (SELECT 1 FROM pg_roles g WHERE g.rolname IN ('pg_execute_server_program', 'pg_write_server_files', 'pg_read_server_files')
                  AND pg_has_role(${r}.oid, g.oid, 'MEMBER'))
  AND coalesce(shobj_description(${r}.oid, 'pg_authid'), '') NOT LIKE 'argus-managed%')`

/** Roles an object may be handed to: name, and whether it signs in. */
export const OWNER_ROLES_SQL = `SELECT r.rolname, r.rolcanlogin::text FROM pg_roles r
WHERE ${lendable('r')}
ORDER BY r.rolcanlogin DESC, r.rolname`

/**
 * Each schema a table could go in, who acts as its owner (public's
 * pg_database_owner is the database's owner) and whether Argus would make a
 * table as that role.
 */
export const SCHEMA_OWNERS_SQL = String.raw`SELECT n.nspname, r.rolname, (${lendable('r')})::text
FROM pg_namespace n JOIN pg_roles o ON o.oid = n.nspowner
JOIN pg_database d ON d.datname = current_database()
JOIN pg_roles r ON r.oid = CASE WHEN o.rolname = 'pg_database_owner' THEN d.datdba ELSE n.nspowner END
WHERE n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema' AND n.nspname <> 'argus_auth' AND n.nspname NOT LIKE 'argus\_trash%'
ORDER BY n.nspname = 'public' DESC, n.nspname`

export interface SchemaOwner {
  schema: string
  /** The role a table made as the schema's owner would belong to. */
  owner: string
  /** Argus would make a table as that role. */
  lendable: boolean
}

export function parseSchemaOwners(rows: (string | null)[][]): SchemaOwner[] {
  return rows.filter((r) => r[0]).map((r) => ({ schema: r[0]!, owner: r[1] ?? '', lendable: r[2] === 'true' }))
}

/** What the tree calls a kind, as ALTER names it. */
const ALTER_WORD: Record<string, string> = {
  table: 'TABLE', 'partitioned table': 'TABLE', view: 'VIEW', matview: 'MATERIALIZED VIEW', sequence: 'SEQUENCE', schema: 'SCHEMA',
}

/** Kinds Change owner… is offered on. */
export const OWNABLE = new Set(Object.keys(ALTER_WORD))

/** The ALTER … OWNER TO that hands an object to role. */
export function ownerChange(kind: string, schema: string, name: string, role: string): string {
  const word = ALTER_WORD[kind] ?? 'TABLE'
  const what = kind === 'schema' ? ident(schema) : `${ident(schema)}.${ident(name)}`
  return `ALTER ${word} ${what} OWNER TO ${ident(role)};`
}
