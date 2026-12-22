/*
pg_hba.conf as rules, for the Sign-in rules panel. The reading mirrors
internal/tunnel/pghba.go so the panel says beforehand what the agent will
refuse; the agent, the helper and then Postgres itself (pg_hba_file_rules)
check again, and theirs are the checks that count.
*/

export interface HBARule {
  type: string
  database?: string
  user?: string
  address?: string
  mask?: string
  method?: string
  options?: string[]
  /** An include directive's file or directory. */
  target?: string
}

export interface HBAEntry {
  line: number
  text: string
  comment?: string
  rule: HBARule
  error?: string
}

export interface HBASignIn {
  what: string
  line?: number
  method?: string
  known: boolean
  ok: boolean
}

export interface PGHBAView {
  file: string
  base: string
  version?: string
  ssl: boolean
  method: string
  entries: HBAEntry[] | null
  argus?: string[]
  errors?: string[]
  admin?: HBASignIn
  session?: HBASignIn
  backup?: string
  changed?: boolean
  loaded?: number
}

/** One rule of the panel's draft: where it came from, and its text now. */
export interface HBAItem {
  key: string
  from?: number
  text: string
  rule: HBARule
  comment?: string
}

export const HBA_TYPES = ['local', 'host', 'hostssl', 'hostnossl', 'hostgssenc', 'hostnogssenc'] as const
export const HBA_INCLUDES = ['include', 'include_if_exists', 'include_dir'] as const
export const HBA_METHODS = ['scram-sha-256', 'md5', 'password', 'peer', 'ident', 'trust', 'reject', 'cert', 'ldap', 'radius', 'pam', 'gss', 'sspi', 'bsd', 'oauth'] as const
export const HBA_MARKER = '# argus'
export const MAX_HBA_RULES = 400
export const MAX_HBA_RULE_TEXT = 400

const isHost = (t: string) => t !== 'local' && (HBA_TYPES as readonly string[]).includes(t)
const isInclude = (t: string) => (HBA_INCLUDES as readonly string[]).includes(t)

/** Fields of an entry: whitespace between, quotes kept, # outside quotes ends it. */
export function hbaTokens(line: string): { fields: string[]; error?: string } {
  const fields: string[] = []
  let cur = ''
  let quoted = false
  let inField = false
  const flush = () => { if (inField) { fields.push(cur); cur = ''; inField = false } }
  for (const c of line) {
    if (c === '"') { quoted = !quoted; cur += c; inField = true } else if (quoted) cur += c
    else if (c === '#') { flush(); return { fields } } else if (c === ' ' || c === '\t' || c === '\r') flush()
    else { cur += c; inField = true }
  }
  if (quoted) return { fields: [], error: 'a quote is not closed' }
  flush()
  return { fields }
}

/** Splits a comma list outside quotes. */
export function hbaSplit(s: string): string[] {
  const out: string[] = []
  let cur = ''
  let quoted = false
  for (const c of s) {
    if (c === '"') quoted = !quoted
    if (c === ',' && !quoted) { out.push(cur); cur = ''; continue }
    cur += c
  }
  out.push(cur)
  return out
}

function parseV4(s: string): number[] | null {
  const p = s.split('.')
  if (p.length !== 4) return null
  const n = p.map((x) => (/^\d{1,3}$/.test(x) ? Number(x) : -1))
  return n.every((x) => x >= 0 && x <= 255) ? n : null
}

function isV6(s: string): boolean {
  return s.includes(':') && /^[0-9a-fA-F:.]+$/.test(s) && (s.match(/::/g)?.length ?? 0) <= 1
}

const isIP = (s: string) => parseV4(s) !== null || isV6(s)

function maskBits(m: string): number {
  const v4 = parseV4(m)
  if (!v4) return -1
  let bits = 0
  let done = false
  for (const b of v4) {
    for (let i = 7; i >= 0; i--) {
      const one = ((b >> i) & 1) === 1
      if (one && done) return -1
      if (one) bits++
      else done = true
    }
  }
  return bits
}

/** Whether a v4 range has bits set past its mask, and the range it means. */
function v4Masked(ip: number[], bits: number): string | null {
  const n = ((ip[0]! << 24) | (ip[1]! << 16) | (ip[2]! << 8) | ip[3]!) >>> 0
  const mask = bits === 0 ? 0 : (0xffffffff << (32 - bits)) >>> 0
  const m = (n & mask) >>> 0
  if (m === n) return null
  return `${m >>> 24}.${(m >>> 16) & 255}.${(m >>> 8) & 255}.${m & 255}/${bits}`
}

const HOSTNAME = /^\.?[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$/

function checkAddress(addr: string, mask: string | undefined): string | null {
  if (addr === 'all' || addr === 'samehost' || addr === 'samenet') return null
  if (mask !== undefined) {
    if (parseV4(addr) && maskBits(mask) >= 0) return null
    return `${mask} is not a netmask for ${addr}`
  }
  if (addr.includes('/')) {
    const [ip, b] = addr.split('/')
    const bits = /^\d{1,3}$/.test(b ?? '') ? Number(b) : -1
    const v4 = parseV4(ip ?? '')
    if (v4 && bits >= 0 && bits <= 32) {
      const want = v4Masked(v4, bits)
      return want ? `${addr} has bits set past its mask; the range is ${want}` : null
    }
    if (isV6(ip ?? '') && bits >= 0 && bits <= 128) return null
    return `${addr} is not an address range`
  }
  if (HOSTNAME.test(addr) && /[A-Za-z]/.test(addr)) return null
  return `“${addr}” is not an address: an address range such as 10.0.0.0/8, all, samehost, samenet or a host name`
}

/** Reads one entry: the rule, or why Postgres would not take it. */
export function parseHBARule(line: string): { rule?: HBARule; error?: string } {
  if (line.includes('\n')) return { error: 'a rule is one line' }
  const { fields: f, error } = hbaTokens(line)
  if (error) return { error }
  if (f.length === 0) return { error: 'the rule is empty' }
  const type = f[0]!
  if (isInclude(type)) {
    if (f.length !== 2) return { error: `${type} takes one file` }
    return { rule: { type, target: f[1] } }
  }
  const local = type === 'local'
  if (!local && !isHost(type)) return { error: `“${type}” is not a connection type: local, host, hostssl, hostnossl, hostgssenc or hostnogssenc` }
  if (f.length < (local ? 4 : 5)) {
    return { error: local ? 'a local rule has a database, a user and a method' : 'a host rule has a database, a user, an address and a method' }
  }
  const rule: HBARule = { type, database: f[1], user: f[2] }
  for (const [v, what] of [[rule.database!, 'database'], [rule.user!, 'user']] as const) {
    if (hbaSplit(v).some((e) => e === '' || e === '""')) return { error: `the ${what} field has an empty name` }
  }
  let rest = f.slice(3)
  if (!local) {
    rule.address = rest[0]
    rest = rest.slice(1)
    if (isIP(rule.address!)) {
      if (rest.length < 2) return { error: `${rule.address} needs a mask after it, or write it as ${rule.address}/32` }
      rule.mask = rest[0]
      rest = rest.slice(1)
    }
    const bad = checkAddress(rule.address!, rule.mask)
    if (bad) return { error: bad }
  }
  rule.method = rest[0]
  if (!(HBA_METHODS as readonly string[]).includes(rule.method!)) return { error: `“${rule.method}” is not an authentication method Postgres knows` }
  if (!local && rule.method === 'peer') return { error: 'peer is only for local connections; ident is its TCP form' }
  const opts = rest.slice(1)
  const badOpt = opts.find((o) => !/^[a-z_]+=\S+$/.test(o))
  if (badOpt) return { error: `“${badOpt}” is not an option: options are name=value` }
  rule.options = opts
  return { rule }
}

/** The rule as one line, in the sample file's columns, as tunnel.HBARule.Text writes it. */
export function hbaText(r: HBARule): string {
  if (isInclude(r.type)) return `${r.type} ${r.target ?? ''}`
  const pad = (s: string, n: number) => (s.length >= n ? `${s} ` : s + ' '.repeat(n - s.length))
  let out = pad(r.type, 8) + pad(r.database ?? '', 16) + pad(r.user ?? '', 16)
  out += pad(r.type === 'local' ? '' : [r.address, r.mask].filter(Boolean).join(' '), 24)
  out += r.method ?? ''
  for (const o of r.options ?? []) out += ` ${o}`
  return out.trimEnd()
}

/** The fields joined by single spaces: what an approval names, and how two rules compare. */
export function hbaCanon(text: string): string {
  return hbaTokens(text).fields.join(' ')
}

/** A rule's address as [ip, bits], or null for a keyword or a host name. */
function prefixOf(r: HBARule): [string, number] | null {
  if (!r.address) return null
  if (r.mask) return [r.address, maskBits(r.mask)]
  if (!r.address.includes('/')) return null
  const [ip, b] = r.address.split('/')
  return [ip!, Number(b)]
}

/** The rule can let in a machine other than this server. */
export function offServer(r: HBARule): boolean {
  if (!isHost(r.type)) return false
  if (r.address === 'samehost' || r.address === 'localhost') return false
  const p = prefixOf(r)
  if (p) {
    const [ip, bits] = p
    const v4 = parseV4(ip)
    const loop = v4 ? v4[0] === 127 && bits >= 8 : ip === '::1' && bits === 128
    return !loop
  }
  return true
}

/** The rule lets the whole internet try to sign in. */
export function fromAnywhere(r: HBARule): boolean {
  return isHost(r.type) && (r.address === 'all' || r.address === '0.0.0.0/0' || r.address === '::/0' ||
    (r.address === '0.0.0.0' && r.mask === '0.0.0.0'))
}

export type HBATone = 'denied' | 'pending' | 'verified' | 'neutral'

/** What a rule's method means to someone signing in, in a few words. */
export function methodSays(r: HBARule): { text: string; tone: HBATone } {
  const off = offServer(r)
  switch (r.method) {
    case 'trust': return off ? { text: 'no password, from other machines', tone: 'denied' } : { text: 'no password', tone: 'pending' }
    case 'reject': return { text: 'refused', tone: 'neutral' }
    case 'scram-sha-256': return { text: 'password (SCRAM)', tone: 'verified' }
    case 'md5': return { text: 'password (MD5 or SCRAM)', tone: 'neutral' }
    case 'password': return { text: 'password sent in clear text', tone: off ? 'denied' : 'pending' }
    case 'peer': return { text: 'the server account of the same name', tone: 'neutral' }
    case 'ident': return { text: 'the client’s ident server says who', tone: 'pending' }
    case 'cert': return { text: 'TLS client certificate', tone: 'verified' }
  }
  return { text: r.method ?? '', tone: 'neutral' }
}

export function itemsOf(v: PGHBAView): HBAItem[] {
  return (v.entries ?? []).map((e) => ({ key: `l${e.line}`, from: e.line, text: e.text, rule: e.rule, comment: e.comment }))
}

/** What a draft changes, rule by rule, against the file as read. */
export interface HBADiff {
  added: HBAItem[]
  changed: HBAItem[]
  removed: HBAEntry[]
  moved: boolean
  same: boolean
}

export function hbaDiff(v: PGHBAView, draft: HBAItem[]): HBADiff {
  const entries = v.entries ?? []
  const byLine = new Map(entries.map((e) => [e.line, e]))
  const kept = new Set(draft.filter((d) => d.from !== undefined).map((d) => d.from!))
  const added = draft.filter((d) => d.from === undefined)
  const changed = draft.filter((d) => d.from !== undefined && hbaCanon(byLine.get(d.from)?.text ?? '') !== hbaCanon(d.text))
  const removed = entries.filter((e) => !kept.has(e.line))
  const order = draft.filter((d) => d.from !== undefined).map((d) => d.from!)
  const was = entries.map((e) => e.line).filter((l) => kept.has(l))
  const moved = order.some((l, i) => l !== was[i])
  return { added, changed, removed, moved, same: !added.length && !changed.length && !removed.length && !moved }
}

/** The approval's text for a draft, as tunnel.PGHBAText writes it. */
export function hbaApprovalText(base: string, draft: HBAItem[]): string {
  const lines = [`PG_HBA FROM sha256:${base}`]
  draft.forEach((d, i) => lines.push(`PG_HBA ${i + 1} ${hbaCanon(d.text)}`))
  if (draft.length === 0) lines.push('PG_HBA NO RULES BUT ARGUS\'S')
  lines.push('RELOAD POSTGRES')
  return lines.join('\n')
}

/** What stops a draft from being sent at all, as tunnel.ValidatePGHBA refuses it. */
export function hbaBlocked(draft: HBAItem[]): string | null {
  if (draft.length > MAX_HBA_RULES) return `at most ${MAX_HBA_RULES} rules`
  for (const [i, d] of draft.entries()) {
    const t = d.text.trim()
    if (t.length > MAX_HBA_RULE_TEXT) return `rule ${i + 1} is longer than ${MAX_HBA_RULE_TEXT} characters`
    if (t.endsWith(HBA_MARKER) || t.includes(`${HBA_MARKER} `)) return `rule ${i + 1} ends with “${HBA_MARKER}”, which marks the Network panel’s lines`
    const p = parseHBARule(t)
    if (p.error) return `rule ${i + 1}: ${p.error}`
  }
  return null
}

/** Rules in a draft that let other machines in with no password: they always wait for a second person. */
export function trustOffServer(draft: HBAItem[]): HBAItem[] {
  return draft.filter((d) => d.rule.method === 'trust' && offServer(d.rule))
}

/** Things worth saying about a draft before it is saved; none of them stops it. */
export function hbaWarnings(v: PGHBAView, draft: HBAItem[]): string[] {
  const out: string[] = []
  for (const [i, d] of draft.entries()) {
    const r = d.rule
    const n = i + 1
    if (r.method === 'trust' && offServer(r)) out.push(`Rule ${n} lets ${fromAnywhere(r) ? 'any machine' : `machines from ${r.address}`} sign in with no password. It waits for someone else’s approval on every database.`)
    else if (r.method === 'password' && offServer(r)) out.push(`Rule ${n} takes passwords in clear text from other machines${v.ssl ? ' unless they use TLS' : ', and TLS is off'}. scram-sha-256 sends no password at all.`)
    if (fromAnywhere(r) && r.method !== 'reject' && r.method !== 'trust') out.push(`Rule ${n} lets every address try to sign in${v.ssl ? '' : ', with TLS off'}. The firewall still decides who reaches the port (Network).`)
  }
  const lineOf = (line?: number) => draft.findIndex((d) => d.from === line)
  for (const s of [v.admin, v.session]) {
    if (!s?.line || !s.ok || !s.known) continue
    const at = lineOf(s.line)
    const e = (v.entries ?? []).find((x) => x.line === s.line)
    if (at < 0) out.push(`Line ${s.line} is the rule that lets in ${s.what}, and this removes it. The agent refuses a change that would leave Argus unable to sign in.`)
    else if (e && hbaCanon(draft[at]!.text) !== hbaCanon(e.text)) out.push(`Line ${s.line} is the rule that lets in ${s.what}, and this changes it. The agent refuses a change that would leave Argus unable to sign in.`)
  }
  return out
}

let seq = 0
export function newKey(): string { return `n${++seq}` }
