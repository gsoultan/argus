/**
 * What the MySQL and MariaDB Roles & access panel says about a reading of
 * the agent's mysql.accounts: how an account is written, which ones the
 * panel may change, and what an account holds here through its roles. Pure,
 * so it is tested without a server.
 */
import type { MyRef } from '~/components/DatabaseAdmin'

export interface MyTableGrant { table: string; privileges: string[]; grant?: boolean }
export interface MyRoleHeld { role: MyRef; admin?: boolean; default?: boolean }

export interface MyAccount extends MyRef {
  role?: boolean
  locked?: boolean
  argus?: boolean
  database?: string[]
  databaseGrant?: boolean
  tables?: MyTableGrant[]
  global?: string[]
  elsewhere?: string[]
  memberOf?: MyRoleHeld[]
  members?: MyRef[]
}

export interface MyAccounts {
  flavor: 'mysql' | 'mariadb'
  version?: string
  roles: boolean
  accounts: MyAccount[]
  others: MyRef[]
  truncated?: boolean
  missing?: string[]
  roleUseBug?: boolean
}

/** Privileges a grant can give, as the agent takes them (tunnel/mysqlaccess.go). */
export const MY_PRIVILEGES: Record<'database' | 'table', string[]> = {
  database: ['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'EXECUTE', 'SHOW VIEW', 'CREATE', 'ALTER', 'DROP', 'INDEX',
    'REFERENCES', 'CREATE VIEW', 'CREATE ROUTINE', 'ALTER ROUTINE', 'CREATE TEMPORARY TABLES', 'LOCK TABLES',
    'TRIGGER', 'EVENT', 'ALL PRIVILEGES'],
  table: ['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'SHOW VIEW', 'CREATE', 'ALTER', 'DROP', 'INDEX', 'REFERENCES',
    'TRIGGER', 'CREATE VIEW', 'ALL PRIVILEGES'],
}

/** The privileges shown before "All privileges" is asked for. */
export const MY_COMMON = ['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'EXECUTE', 'SHOW VIEW']

/** An account as MySQL writes it: ana@%, or a MariaDB role's bare name. */
export const myName = (a: MyRef) => (a.host ? `${a.user}@${a.host}` : a.user)

/** A stable key for an account. */
export const myKey = (a: MyRef) => `${a.user}\u0000${a.host ?? ''}`

export const sameAccount = (a: MyRef, b: MyRef) => a.user === b.user && (a.host ?? '') === (b.host ?? '')

/** A ref without the reading's extra fields, as an operation takes it. */
export const myRef = (a: MyRef): MyRef => (a.host ? { user: a.user, host: a.host } : { user: a.user })

/**
 * Why the panel will not change, lock or drop this account or role, or ''
 * when it may: Argus's own, or holding privileges past this database.
 */
export function outOfReach(a: MyAccount): string {
  if (a.argus) return 'Argus’s own: people’s levels are set from the database’s settings'
  if (a.global?.length) return `It holds ${a.global.join(', ')} on every database`
  if (a.elsewhere?.length) return `It also holds privileges on ${a.elsewhere.join(', ')}`
  return ''
}

/** Everything an account holds on the database, directly and through each role it holds. */
export function throughRoles(a: MyAccount, all: MyAccount[]): { via?: string; privileges: string[] }[] {
  const out: { via?: string; privileges: string[] }[] = []
  if (a.database?.length) out.push({ privileges: a.database })
  for (const h of a.memberOf ?? []) {
    const r = all.find((x) => sameAccount(x, h.role))
    if (r?.database?.length) out.push({ via: myName(h.role), privileges: r.database })
  }
  return out
}

/** Accounts first by kind (people's accounts, roles, then Argus's), then by name. */
export function sortAccounts(list: MyAccount[]): MyAccount[] {
  const rank = (a: MyAccount) => (a.argus ? 2 : a.role ? 1 : 0)
  return [...list].sort((a, b) => rank(a) - rank(b) || myName(a).localeCompare(myName(b)))
}
