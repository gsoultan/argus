import { describe, expect, it } from 'vitest'
import { isAlterRole, roleAlter } from '~/lib/pgRoleAlter'

/*
A DBA ran ALTER ROLE on an application's role in the editor and Postgres
refused it (42501 "permission denied to alter role"): since Postgres 16 the
DBA level role's CREATEROLE covers only roles it holds ADMIN OPTION on. The
refusal told them Argus could not help, though Roles & access makes the same
change as postgres. These are the statements the refusal may now hand to
role.alter, and the ones it must not.
*/

describe('ALTER ROLE read as role.alter', () => {
  it.each([
    ['ALTER ROLE app WITH LOGIN', { name: 'app', login: true }],
    ['alter user App nologin;', { name: 'app', login: false }],
    ['ALTER ROLE "App" CREATEDB NOCREATEROLE NOINHERIT', { name: 'App', createdb: true, createrole: false, inherit: false }],
    ['ALTER ROLE app CONNECTION LIMIT -1', { name: 'app', connLimit: -1 }],
    ["ALTER ROLE app VALID UNTIL '2027-01-31'", { name: 'app', validUntil: '2027-01-31' }],
    ["ALTER ROLE app WITH PASSWORD 'it''s secret' LOGIN", { name: 'app', password: "it's secret", login: true }],
    ["ALTER ROLE app ENCRYPTED PASSWORD 's3cret'", { name: 'app', password: 's3cret' }],
    ['ALTER ROLE app PASSWORD NULL', { name: 'app', noPassword: true }],
    ['ALTER ROLE app RENAME TO app2', { name: 'app', rename: 'app2' }],
    ['-- give it back\nALTER ROLE app LOGIN;\n', { name: 'app', login: true }],
  ])('%s', (sql, spec) => {
    expect(roleAlter(sql)).toEqual(spec)
    expect(isAlterRole(sql)).toBe(true)
  })

  it.each([
    "ALTER ROLE app SET search_path = 'x'",
    'ALTER ROLE app IN DATABASE db SET work_mem = 1',
    'ALTER ROLE ALL SET work_mem = 1',
    'ALTER ROLE CURRENT_USER LOGIN',
    'ALTER ROLE app',
    'ALTER ROLE app LOGIN NOLOGIN',
    "ALTER ROLE app PASSWORD E'a\\\\b'",
    "ALTER ROLE app PASSWORD 'SCRAM-SHA-256$4096:abc$def:ghi'",
    "ALTER ROLE app PASSWORD 'md5d41d8cd98f00b204e9800998ecf8427e'",
    'ALTER ROLE app LOGIN; DROP TABLE t',
    "ALTER ROLE app PASSWORD 'unterminated",
    'ALTER TABLE app OWNER TO x',
  ])('leaves %s to the person', (sql) => {
    expect(roleAlter(sql)).toBeNull()
  })

  it('knows ALTER ROLE it cannot carry is still ALTER ROLE', () => {
    expect(isAlterRole("ALTER ROLE app SET search_path = 'x'")).toBe(true)
    expect(isAlterRole('ALTER TABLE t ADD c int')).toBe(false)
  })
})
