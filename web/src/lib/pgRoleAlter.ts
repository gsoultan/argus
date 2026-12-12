/*
ALTER ROLE typed in the editor, read back as the role.alter operation the
Roles & access panel sends (internal/tunnel/pgroles.go).

The DBA level role has CREATEROLE, but since Postgres 16 that only covers
roles it holds ADMIN OPTION on: the ones it created. An application's role,
made by postgres or by whoever set the server up, is refused with 42501
"permission denied to alter role". The panel changes it through the agent's
helper, the server's postgres account; the refusal in the editor offers the
same, for a statement that says nothing role.alter cannot say.

Anything else returns null, so only a statement that means exactly role.alter
is offered as one: ALTER ROLE ... SET, IN DATABASE, ALL, CURRENT_USER and the
like are left to the person. The agent's helper checks again, refusing roles
Argus manages and Postgres's own.
*/

import type { AdminOp } from '~/components/DatabaseAdmin'

export type RoleSpec = NonNullable<AdminOp['role']>

type Tok = { t: 'word'; v: string } | { t: 'ident'; v: string } | { t: 'str'; v: string } | { t: 'num'; v: number } | { t: 'null' }

/** Splits one statement into words, quoted names, string literals and numbers. Null on anything it does not know. */
function tokens(sql: string): Tok[] | null {
  const out: Tok[] = []
  let i = 0
  const s = sql
  while (i < s.length) {
    const c = s[i]!
    if (/\s/.test(c)) { i++; continue }
    if (c === '-' && s[i + 1] === '-') { while (i < s.length && s[i] !== '\n') i++; continue }
    if (c === ';') {
      // One statement only: whatever follows a semicolon must be blank.
      if (tokens(s.slice(i + 1))?.length !== 0) return null
      break
    }
    if (c === '"' || c === "'") {
      let v = ''
      i++
      for (;;) {
        if (i >= s.length) return null
        if (s[i] === c) {
          if (s[i + 1] === c) { v += c; i += 2; continue }
          i++
          break
        }
        v += s[i++]
      }
      out.push(c === '"' ? { t: 'ident', v } : { t: 'str', v })
      continue
    }
    const num = /^-?\d+/.exec(s.slice(i))
    if (num) { out.push({ t: 'num', v: Number(num[0]) }); i += num[0].length; continue }
    const word = /^[A-Za-z_][A-Za-z0-9_$]*/.exec(s.slice(i))
    if (!word) return null
    // An E'...' literal reads backslashes differently; leave it to the person.
    if (s[i + word[0].length] === "'") return null
    out.push(word[0].toUpperCase() === 'NULL' ? { t: 'null' } : { t: 'word', v: word[0] })
    i += word[0].length
  }
  return out
}

const FLAGS: Record<string, [keyof RoleSpec, boolean]> = {
  LOGIN: ['login', true], NOLOGIN: ['login', false],
  SUPERUSER: ['superuser', true], NOSUPERUSER: ['superuser', false],
  CREATEDB: ['createdb', true], NOCREATEDB: ['createdb', false],
  CREATEROLE: ['createrole', true], NOCREATEROLE: ['createrole', false],
  INHERIT: ['inherit', true], NOINHERIT: ['inherit', false],
  REPLICATION: ['replication', true], NOREPLICATION: ['replication', false],
  BYPASSRLS: ['bypassrls', true], NOBYPASSRLS: ['bypassrls', false],
}

/** A password Postgres stores as given: a SCRAM verifier or an md5 hash. */
const HASHED = /^(SCRAM-SHA-256\$|md5[0-9a-f]{32}$)/

/** Names Postgres reads as something other than a role. */
const NOT_A_ROLE = new Set(['ALL', 'CURRENT_USER', 'CURRENT_ROLE', 'SESSION_USER', 'PUBLIC'])

/** A role name as Postgres reads it: a plain name is folded to lower case. */
function roleName(tok: Tok | undefined): string | null {
  if (tok?.t === 'ident') return tok.v
  if (tok?.t === 'word' && !NOT_A_ROLE.has(tok.v.toUpperCase())) return tok.v.toLowerCase()
  return null
}

const kw = (tok: Tok | undefined, ...words: string[]) => tok?.t === 'word' && words.includes(tok.v.toUpperCase())

/** Whether a statement is ALTER ROLE or ALTER USER, whatever follows. */
export function isAlterRole(sql: string): boolean {
  return /^\s*(?:--[^\n]*\n\s*)*ALTER\s+(?:ROLE|USER)\s/i.test(sql)
}

/**
 * The role.alter a statement means, when it is a single ALTER ROLE (or ALTER
 * USER) that changes attributes, the password, the connection limit, the
 * expiry, or the name. Null for anything else.
 */
export function roleAlter(sql: string): RoleSpec | null {
  const ts = tokens(sql)
  if (!ts || !kw(ts[0], 'ALTER') || !kw(ts[1], 'ROLE', 'USER')) return null
  const name = roleName(ts[2])
  if (!name) return null
  const spec: RoleSpec = { name }
  let i = 3
  if (kw(ts[i], 'RENAME')) {
    const rename = kw(ts[i + 1], 'TO') ? roleName(ts[i + 2]) : null
    return rename && ts.length === i + 3 ? { name, rename } : null
  }
  if (kw(ts[i], 'WITH')) i++
  const seen = new Set<string>()
  const once = (k: string) => { if (seen.has(k)) return false; seen.add(k); return true }
  while (i < ts.length) {
    const tok = ts[i]!
    if (tok.t !== 'word') return null
    const word = tok.v.toUpperCase()
    const flag = FLAGS[word]
    if (flag) {
      if (!once(flag[0])) return null
      ;(spec as Record<string, unknown>)[flag[0]] = flag[1]
      i++
    } else if (word === 'CONNECTION' && kw(ts[i + 1], 'LIMIT') && ts[i + 2]?.t === 'num' && once('connLimit')) {
      spec.connLimit = (ts[i + 2] as { v: number }).v
      i += 3
    } else if (word === 'VALID' && kw(ts[i + 1], 'UNTIL') && ts[i + 2]?.t === 'str' && once('validUntil')) {
      spec.validUntil = (ts[i + 2] as { v: string }).v
      i += 3
    } else if (word === 'PASSWORD' || (word === 'ENCRYPTED' && kw(ts[i + 1], 'PASSWORD'))) {
      if (word === 'ENCRYPTED') i++
      const p = ts[i + 1]
      if (!once('password')) return null
      if (p?.t === 'null') spec.noPassword = true
      // A verifier or md5 hash would be hashed again as if it were the password.
      else if (p?.t === 'str' && p.v !== '' && !HASHED.test(p.v)) spec.password = p.v
      else return null
      i += 2
    } else return null
  }
  return seen.size > 0 ? spec : null
}
