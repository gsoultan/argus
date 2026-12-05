/*
Explain for MySQL, MariaDB and SQL Server, read into the same Plan the
Postgres plan view draws (explainPlan.ts).

  - MySQL 8 has EXPLAIN FORMAT=TREE, and from 8.0.18 EXPLAIN ANALYZE, whose
    text is laid out like Postgres's: "-> step  (cost=c rows=r) (actual
    time=a..b rows=r loops=l)", four spaces a level.
  - MariaDB, and MySQL 5.7, give a plan as EXPLAIN FORMAT=JSON; MariaDB runs
    it as ANALYZE FORMAT=JSON, which adds r_rows, r_loops and times. MariaDB
    10's plans carry no costs, so the bars show estimated rows.
  - SQL Server gives its estimated plan as rows under SET SHOWPLAN_ALL ON,
    which runs nothing, and the plan with what each step did under SET
    STATISTICS PROFILE ON, after the statement's own results. Each SET is a
    batch of its own and is always turned off after.

Nothing here runs anything: the workspace sends what explainRun says.
*/
import { findingsOf, type Plan, type PlanNode, type PlanWords } from '~/lib/explainPlan'

export type ExplainDialect = 'postgres' | 'mysql' | 'mysql57' | 'mariadb' | 'mssql'
export type ExplainMode = 'plan' | 'analyze' | 'buffers'

/** Which way of explaining a server takes, from its engine and version. */
export function explainDialect(engine: string, version?: string): ExplainDialect {
  if (engine === 'mssql') return 'mssql'
  if (engine !== 'mysql') return 'postgres'
  const v = (version ?? '').toLowerCase()
  if (v.includes('mariadb')) return 'mariadb'
  const [major, minor, patch] = v.split(/[.-]/).map((x) => Number(x) || 0)
  if (major! < 8 || (major === 8 && minor === 0 && patch! < 16)) return 'mysql57'
  return 'mysql'
}

/** The modes a dialect has; MySQL before 8.0.18 has no EXPLAIN ANALYZE. */
export function explainModes(d: ExplainDialect, version?: string): ExplainMode[] {
  switch (d) {
    case 'postgres': return ['plan', 'analyze', 'buffers']
    case 'mysql57': return ['plan']
    case 'mysql': {
      const [, , patch] = (version ?? '').split(/[.-]/).map((x) => Number(x) || 0)
      return (version ?? '').startsWith('8.0.') && patch! < 18 ? ['plan'] : ['plan', 'analyze']
    }
    default: return ['plan', 'analyze']
  }
}

/** The engine's name, as the plan view says it. */
export const engineWord = (d: ExplainDialect) => (d === 'mssql' ? 'SQL Server' : d === 'mariadb' ? 'MariaDB' : d === 'postgres' ? 'Postgres' : 'MySQL')

export interface ExplainRun {
  /** Sent alone before the statement, and undone by after whatever happens. */
  before?: string
  stmt: string
  after?: string
  /** The transaction an analyze that writes runs in, and its rollback. */
  begin: string
  rollback: string
}

/** What to send to explain stmt, for a dialect other than Postgres's. */
export function explainRun(d: ExplainDialect, stmt: string, mode: ExplainMode): ExplainRun {
  const body = stmt.trim().replace(/;+\s*$/, '')
  const tx = d === 'mssql' ? { begin: 'BEGIN TRANSACTION', rollback: 'ROLLBACK TRANSACTION' } : { begin: 'START TRANSACTION', rollback: 'ROLLBACK' }
  switch (d) {
    case 'mysql': return { ...tx, stmt: mode === 'plan' ? `EXPLAIN FORMAT=TREE ${body}` : `EXPLAIN ANALYZE ${body}` }
    case 'mariadb': return { ...tx, stmt: mode === 'plan' ? `EXPLAIN FORMAT=JSON ${body}` : `ANALYZE FORMAT=JSON ${body}` }
    case 'mysql57': return { ...tx, stmt: `EXPLAIN FORMAT=JSON ${body}` }
    case 'mssql': return mode === 'plan'
      ? { ...tx, before: 'SET SHOWPLAN_ALL ON', stmt: body, after: 'SET SHOWPLAN_ALL OFF' }
      : { ...tx, before: 'SET STATISTICS PROFILE ON', stmt: body, after: 'SET STATISTICS PROFILE OFF' }
    default: return { ...tx, stmt: body }
  }
}

const MYSQL_WORDS: PlanWords = {
  engine: 'MySQL',
  fullScan: (node) => node.type === 'Table scan' && !node.relation?.startsWith('<'),
  statsFix: (table) => `ANALYZE TABLE ${table};`,
}

/** Reads a plan from what the explain statement returned. */
export function parseExplain(d: ExplainDialect, cols: string[], rows: (string | null)[][]): Plan {
  switch (d) {
    case 'mysql': return parseMySQLTree(rows.map((r) => r[0] ?? '').join('\n'))
    case 'mariadb':
    case 'mysql57': return parseMySQLJSON(rows.map((r) => r[0] ?? '').join(''), d)
    case 'mssql': return parseShowplan(cols, rows)
    default: throw new Error('a Postgres plan is read by parsePlan')
  }
}

function finish(plan: Plan, words: PlanWords): Plan {
  for (const node of plan.nodes) {
    if (node.totalMs === undefined) continue
    const all = node.totalMs * (node.loops || 1)
    const kids = node.children.reduce((s, c) => s + (c.totalMs ?? 0) * (c.loops || 1), 0)
    node.selfMs = Math.max(0, all - kids)
  }
  if (plan.executionMs === undefined && plan.root?.totalMs !== undefined) plan.executionMs = plan.root.totalMs * (plan.root.loops || 1)
  plan.findings = findingsOf(plan, words)
  return plan
}

/* ── MySQL 8: EXPLAIN FORMAT=TREE and EXPLAIN ANALYZE ─────────────────────── */

const MY_NODE = /^(\s*)-> (.+?)(?:\s+\(cost=([\d.e+-]+)(?:\.\.([\d.e+-]+))? rows=([\d.e+-]+)\))?(?:\s+\((?:actual time=([\d.e+-]+)\.\.([\d.e+-]+) rows=([\d.e+-]+) loops=(\d+)|(never executed))\))?\s*$/

function mySplit(label: string): { type: string; target: string; relation?: string } {
  const colon = /^([A-Za-z][\w -]*?):\s*(.*)$/.exec(label)
  if (colon) return { type: colon[1]!, target: colon[2]! }
  const on = /^(.*?) on (\S+)(.*)$/.exec(label)
  if (on) return { type: on[1]!.replace(/^./, (c) => c.toUpperCase()), target: `on ${on[2]}${on[3]}`, relation: on[2]!.replace(/`/g, '') }
  return { type: label, target: '' }
}

/** MySQL 8's tree, from EXPLAIN FORMAT=TREE or EXPLAIN ANALYZE. */
export function parseMySQLTree(text: string): Plan {
  const nodes: PlanNode[] = []
  const stack: { indent: number; node: PlanNode }[] = []
  let root: PlanNode | null = null
  let analyzed = false
  for (const line of text.split('\n')) {
    const m = MY_NODE.exec(line.replace(/\s+$/, ''))
    if (!m) {
      const owner = stack[stack.length - 1]?.node
      if (owner && line.trim()) owner.details.push(line.trim())
      continue
    }
    const indent = m[1]!.length
    const { type, target, relation } = mySplit(m[2]!.trim())
    const node: PlanNode = { type, target, relation, depth: 0, cost: Number(m[4] ?? m[3] ?? 0), estRows: Number(m[5] ?? 0), details: [], children: [] }
    if (type === 'Filter') node.details.push(`Filter: ${target}`)
    if (m[6] !== undefined) {
      analyzed = true
      node.totalMs = Number(m[7])
      node.rows = Number(m[8])
      node.loops = Number(m[9])
    } else if (m[10]) {
      analyzed = true
      node.neverExecuted = true
      node.rows = 0
      node.loops = 0
      node.totalMs = 0
    }
    while (stack.length && stack[stack.length - 1]!.indent >= indent) stack.pop()
    const parent = stack[stack.length - 1]?.node
    if (parent) {
      node.depth = parent.depth + 1
      parent.children.push(node)
      // A scan under a filter is what the filter checks every row of.
      if (parent.type === 'Filter' && relation) node.details.push(`Filter: ${parent.target}`)
    } else if (!root) root = node
    else { node.depth = 1; root.children.push(node) }
    stack.push({ indent, node })
    nodes.push(node)
  }
  // A step without a cost of its own (a sort, a temporary table) costs what
  // is under it.
  for (const node of [...nodes].reverse()) {
    if (!node.cost) node.cost = node.children.reduce((s, c) => s + c.cost, 0)
    if (!node.estRows && node.children.length) node.estRows = node.children[0]!.estRows
  }
  return finish({ engine: 'MySQL', root, nodes, analyzed, findings: [], text }, MYSQL_WORDS)
}

/* ── MariaDB and MySQL 5.7: FORMAT=JSON ──────────────────────────────────── */

type J = Record<string, unknown>
const isObj = (v: unknown): v is J => typeof v === 'object' && v !== null && !Array.isArray(v)
const num = (v: unknown) => (typeof v === 'number' ? v : typeof v === 'string' && v !== '' && !Number.isNaN(Number(v)) ? Number(v) : undefined)

const ACCESS: Record<string, string> = {
  ALL: 'Table scan', index: 'Index scan', range: 'Index range scan', ref: 'Index lookup', eq_ref: 'Single-row index lookup',
  const: 'Single-row lookup', system: 'Single-row lookup', ref_or_null: 'Index lookup', index_merge: 'Index merge',
  fulltext: 'Full-text lookup', hash_ALL: 'Hash join scan', hash_range: 'Hash join range scan',
}

const STEP: Record<string, string> = {
  filesort: 'Sort', temporary_table: 'Temporary table', 'block-nl-join': 'Block nested loop join', nested_loop: 'Nested loop',
  ordering_operation: 'Sort', grouping_operation: 'Group', duplicates_removal: 'Remove duplicates', union_result: 'Union',
  materialized: 'Materialize', 'window_functions_computation': 'Window functions', read_sorted_file: 'Read sorted file',
}

/** MariaDB's EXPLAIN or ANALYZE FORMAT=JSON, or MySQL 5.7's EXPLAIN FORMAT=JSON. */
export function parseMySQLJSON(text: string, d: 'mariadb' | 'mysql57' = 'mariadb'): Plan {
  const doc = JSON.parse(text) as J
  const nodes: PlanNode[] = []
  let analyzed = false
  const add = (node: PlanNode, parent: PlanNode | null) => {
    if (parent) { node.depth = parent.depth + 1; parent.children.push(node) }
    nodes.push(node)
    return node
  }
  const step = (type: string, target = ''): PlanNode => ({ type, target, depth: 0, cost: 0, estRows: 0, details: [], children: [] })

  const table = (t: J, parent: PlanNode | null) => {
    const name = String(t.table_name ?? '')
    const access = String(t.access_type ?? '')
    const key = t.key ? ` using ${String(t.key)}` : ''
    const node = step(ACCESS[access] ?? (access || 'Read'), `on ${name}${key}`)
    node.relation = name
    node.estRows = num(t.rows) ?? num(t.rows_examined_per_scan) ?? 0
    const cost = isObj(t.cost_info) ? num((t.cost_info as J).prefix_cost) : num(t.cost)
    node.cost = cost ?? node.estRows
    if (t.attached_condition) node.details.push(`Filter: ${String(t.attached_condition)}`)
    if (t.filtered !== undefined) node.details.push(`Filtered: ${String(t.filtered)}%`)
    if (t.possible_keys) node.details.push(`Possible keys: ${(t.possible_keys as string[]).join(', ')}`)
    if (t.r_rows !== undefined) {
      analyzed = true
      node.loops = num(t.r_loops) ?? 1
      node.rows = num(t.r_rows) ?? 0
      const ms = (num(t.r_table_time_ms) ?? 0) + (num(t.r_other_time_ms) ?? 0)
      node.totalMs = node.loops ? ms / node.loops : ms
      if (node.loops === 0) node.neverExecuted = true
    }
    add(node, parent)
    for (const [k, v] of Object.entries(t)) if (k !== 'table_name' && (isObj(v) || Array.isArray(v))) walk(k, v, node)
    return node
  }

  const walk = (key: string, v: unknown, parent: PlanNode | null) => {
    if (Array.isArray(v)) {
      const holder = STEP[key] ? add(step(STEP[key]!), parent) : parent
      for (const x of v) walk('', x, holder)
      return
    }
    if (!isObj(v)) return
    if (key === 'table') { table(v, parent); return }
    if (key === 'query_block' || 'select_id' in v) {
      const node = add(step(`Select #${String(v.select_id ?? 1)}`), parent)
      const t = num(v.r_total_time_ms)
      if (t !== undefined) { analyzed = true; node.totalMs = t; node.loops = num(v.r_loops) ?? 1; node.rows = undefined }
      for (const [k, x] of Object.entries(v)) walk(k, x, node)
      return
    }
    let here = parent
    if (STEP[key]) {
      here = add(step(STEP[key]!, v.sort_key ? String(v.sort_key) : ''), parent)
      if (v.attached_condition) here.details.push(`Filter: ${String(v.attached_condition)}`)
      if (v.r_sort_mode) here.details.push(`Sort mode: ${String(v.r_sort_mode)}`)
    }
    for (const [k, x] of Object.entries(v)) walk(k, x, here)
  }

  walk('', doc, null)
  // A step without numbers of its own is the sum of what is under it.
  for (const node of [...nodes].reverse()) {
    if (node.children.length && !node.relation) {
      if (!node.cost) node.cost = node.children.reduce((s, c) => s + c.cost, 0)
      if (!node.estRows) node.estRows = Math.max(...node.children.map((c) => c.estRows))
      if (analyzed && node.totalMs === undefined) {
        node.loops = 1
        node.totalMs = node.children.reduce((s, c) => s + (c.totalMs ?? 0) * (c.loops || 1), 0)
      }
    }
  }
  const root = nodes.find((n) => n.depth === 0) ?? null
  const q = isObj(doc.query_block) ? num((doc.query_block as J).r_total_time_ms) : undefined
  const words = d === 'mariadb' ? { ...MYSQL_WORDS, engine: 'MariaDB' } : MYSQL_WORDS
  const noCost = !nodes.some((n) => n.relation && n.cost !== n.estRows)
  return finish({ engine: words.engine, noCost, root, nodes, analyzed, executionMs: q, findings: [], text: JSON.stringify(doc, null, 2) }, words)
}

/* ── SQL Server: SHOWPLAN_ALL and STATISTICS PROFILE ─────────────────────── */

const MSSQL_WORDS: PlanWords = {
  engine: 'SQL Server',
  fullScan: (node) => node.type === 'Table Scan' || node.type === 'Clustered Index Scan',
  statsFix: (table) => `UPDATE STATISTICS ${table};`,
}

/**
 * SQL Server's plan rows. Under STATISTICS PROFILE the statement's own
 * results come first; the plan is the rows as wide as its columns.
 */
export function parseShowplan(cols: string[], rows: (string | null)[][]): Plan {
  const at = (name: string) => cols.indexOf(name)
  const [iNode, iParent, iPhys, iArg, iEst, iCost, iType, iRows, iExec] =
    ['NodeId', 'Parent', 'PhysicalOp', 'Argument', 'EstimateRows', 'TotalSubtreeCost', 'Type', 'Rows', 'Executes'].map(at)
  const analyzed = iRows! >= 0
  const byId = new Map<string, PlanNode>()
  const parents: [PlanNode, string][] = []
  const nodes: PlanNode[] = []
  const text: string[] = []
  for (const r of rows) {
    if (r.length !== cols.length || iNode! < 0) continue
    text.push(r[at('StmtText')] ?? '')
    const physical = r[iPhys!]
    if (!physical || physical === 'NULL') continue // the statement's own row
    const arg = r[iArg!] ?? ''
    const obj = /OBJECT:\(\[[^\]]*\]\.\[([^\]]*)\]\.\[([^\]]*)\]/.exec(arg)
    const node: PlanNode = {
      type: physical, target: obj ? `on ${obj[1]}.${obj[2]}` : '', relation: obj ? `${obj[1]}.${obj[2]}` : undefined,
      depth: 0, cost: Number(r[iCost!] ?? 0), estRows: Number(r[iEst!] ?? 0), details: arg ? [arg] : [], children: [],
    }
    if (analyzed) {
      node.loops = Number(r[iExec!] ?? 0)
      node.rows = node.loops ? Number(r[iRows!] ?? 0) / node.loops : 0
      node.neverExecuted = node.loops === 0
      node.estRows = Number(r[iEst!] ?? 0)
    }
    byId.set(r[iNode!] ?? '', node)
    parents.push([node, r[iParent!] ?? ''])
    nodes.push(node)
    void iType
  }
  let root: PlanNode | null = null
  for (const [node, parent] of parents) {
    const p = byId.get(parent)
    if (p) p.children.push(node)
    else if (!root) root = node
    else root.children.push(node)
  }
  const ordered: PlanNode[] = []
  const visit = (n: PlanNode, depth: number) => { n.depth = depth; ordered.push(n); n.children.forEach((c) => visit(c, depth + 1)) }
  if (root) visit(root, 0)
  for (const n of nodes) if (!ordered.includes(n)) ordered.push(n)
  // STATISTICS PROFILE gives rows, not times: the view shows cost shares.
  const plan: Plan = { engine: 'SQL Server', root, nodes: ordered, analyzed: false, findings: [], text: text.join('\n') }
  plan.findings = findingsOf(plan, MSSQL_WORDS)
  if (analyzed) {
    // Rows actually read, against the estimate, are still worth a finding.
    for (const n of ordered) {
      if (n.rows === undefined || n.neverExecuted) continue
      const actual = n.rows * (n.loops || 1)
      const est = n.estRows * Math.max(1, n.loops ?? 1)
      const ratio = Math.max(actual, est) / Math.max(1, Math.min(actual, est))
      if (Math.max(actual, est) >= 100 && ratio >= 10 && n.relation && plan.findings.length < 6) {
        plan.findings.push({
          severity: ratio >= 100 ? 'high' : 'medium',
          title: `Row estimate ${Math.round(ratio)}× too ${actual > est ? 'low' : 'high'} on ${n.type} on ${n.relation}`,
          detail: `SQL Server expected ${Math.round(est).toLocaleString()} rows and got ${actual.toLocaleString()}. Its statistics on ${n.relation} may be stale.`,
          fix: MSSQL_WORDS.statsFix(n.relation), node: n,
        })
      }
    }
  }
  return plan
}
