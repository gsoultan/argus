import { Suspense, createContext, lazy, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { databasesQuery, meQuery } from '~/lib/queries'
import { databaseCDCQuery } from '~/lib/cdcApi'
import {
  ActionIcon, Anchor, Badge, Box, Button, CloseButton, Drawer, Group, Loader, Menu, ScrollArea, Stack, Tabs, Text,
  TextInput, Tooltip, UnstyledButton,
} from '@mantine/core'
import { useDisclosure, useMediaQuery } from '@mantine/hooks'
import {
  IconChevronDown, IconDownload, IconMenu2, IconPlayerPlay,
  IconPlayerStop, IconTable, IconEye, IconFunction, IconHash, IconActivity, IconUsersGroup, IconPuzzle,
  IconArrowsExchange, IconDatabaseShare, IconArchive, IconNetwork, IconShieldLock, IconDots, IconStar, IconIndentIncrease, IconTrash, IconHistory, IconTool,
  IconAdjustmentsHorizontal, IconPlugConnected, IconStack2, IconTopologyRing, IconClockHour4, IconSettings, IconGauge, IconShieldCheck, IconListTree, IconLayoutColumns, IconClock, IconCode, IconSchema,
} from '@tabler/icons-react'
import { DatabaseHeader, DatabaseRail, RailPicker, RailSettingsLink, useRailFold, type RailItem } from '~/components/DatabaseShell'
import { FS, SP, INK } from '~/theme'
import { factsTitle, objectFacts, ownerApart, serverTime } from '~/lib/objectFacts'
import type { CDCView, DBAccess, DBLevel, Database, DatabaseBackup } from '~/types/domain'
import { ResultsGrid } from '~/components/ResultsGrid'
import { useFrameHeight } from '~/components/useFrameHeight'
import { TREE_TRAIL, TreeChildren, TreeRow, treeGuide } from '~/components/TreeRow'
import type { SaveResult } from '~/components/RowEdits'
import type { Stmt } from '~/lib/rowEdit'
import { TrashNotice, TrashPanel, type TrashItem } from '~/components/DatabaseTrash'
import { QueryParams } from '~/components/QueryParams'
import { engineVersion } from '~/lib/engines'
import { SqlEditor, pgErrorOffset, type EditorError, type SqlEditorHandle } from '~/components/SqlEditor'
import { bindParams, originalOffset, paramNames, type Bound } from '~/lib/sqlParams'
import { catalogFrom, completeSQL, type SQLCatalog, type SQLColumn } from '~/lib/sqlComplete'
import {
  ActivityPanel, RolesPanel, type Admin, type AdminOp, type AdminResult, type Collect, type Collected, type RunSteps,
} from '~/components/DatabaseAdmin'
import { ExtensionsPanel } from '~/components/DatabaseExtensions'
import { RolesManager } from '~/components/DatabaseRoles'
import { NetworkPanel } from '~/components/DatabaseNetwork'
import { HBAPanel } from '~/components/DatabaseHBA'
import { ReplicationPanel } from '~/components/DatabaseReplication'
import { CDCPanel } from '~/components/DatabaseCDC'
import { MSSQLCDCPanel } from '~/components/DatabaseCDCMSSQL'
import { MySQLCDCPanel } from '~/components/DatabaseCDCLogs'
import { cdcCount } from '~/lib/cdc'
import { BackupsPanel } from '~/components/DatabaseBackups'
import { PerformancePanel } from '~/components/DatabasePerformance'
import { MaintenancePanel, type MaintSeed } from '~/components/DatabaseMaintenance'
import { TuningPanel } from '~/components/DatabaseTuning'
import { MySQLTuningPanel } from '~/components/DatabaseMySQLTuning'
import { MSSQLTuningPanel } from '~/components/DatabaseMSSQLTuning'
import { PoolingPanel } from '~/components/DatabasePooling'
import { ConnectionsPanel } from '~/components/DatabaseConnections'
import { isFullRefusal } from '~/lib/pgConns'
import { PITRPanel } from '~/components/DatabasePITR'
import { ClusterPanel } from '~/components/DatabaseCluster'
import { MySQLPerformancePanel } from '~/components/DatabaseMySQLPerformance'
import { MySQLActivityPanel } from '~/components/DatabaseMySQLActivity'
import { MySQLAccess } from '~/components/DatabaseMySQLAccess'
import { MySQLReplicationPanel } from '~/components/DatabaseMySQLReplication'
import { MySQLEventsPanel, MySQLIntegrityPanel } from '~/components/DatabaseMySQLIntegrity'
import { ClickHousePerformancePanel } from '~/components/DatabaseClickHousePerformance'
import { ExplainView, planSummary, type PlanRun } from '~/components/ExplainView'
import { SchemaDiagram } from '~/components/SchemaDiagram'
import { SqlIndexes } from '~/components/indexes/SqlIndexes'
import { SqlPartitions } from '~/components/partitions/SqlPartitions'
import type { IxFocus } from '~/lib/indexes/model'
import { WriteCheckDialog, dropFactsSQL, type PGCheck, type WriteCheckState } from '~/components/WriteCheck'
import { GUARD_DROP_DB, needsCheck, type PGGuard } from '~/lib/sqlClass'
import { splitSQL } from '~/lib/sqlSplit'
import { NO_COPY, readFacts, truncateFactsSQL, truncateSet, type TruncateSet } from '~/lib/bulkTruncate'
import { keyOf, recall, remember, typical } from '~/lib/eta'
import { TimeLeft } from '~/components/TimeLeft'
import { BulkTruncateDialog, NoRoomDialog, NO_ROOM, type BulkTruncateState, type NoRoomState } from '~/components/BulkTruncate'
import { grantedLess, noticeShort, warningsIn, type PGNotice } from '~/lib/pgNotices'
import { SaveQueryDialog, SavedQueriesList } from '~/components/SavedQueries'
import { explainSQL, explainable, parsePlan } from '~/lib/explainPlan'
import { engineWord, explainDialect, explainModes, explainRun, parseExplain } from '~/lib/explainOther'
import {
  MAX_TABS, blankTab, loadEditorHeight, loadTabs, mayWrite, nameFromSQL, newKey, saveEditorHeight, saveTabs, txAfter,
  type QueryTab,
} from '~/lib/workspaceTabs'
import { notifyWarn } from '~/lib/notify'
import type { SavedQuery } from '~/lib/live'
import { NEEDS_APPROVAL, useStatementApproval, type CheckStatement } from '~/components/StatementApproval'
import { ChangesWaitingBanner } from '~/components/ChangesWaiting'
import { writesNeedApproval, type CheckLike } from '~/lib/changeApproval'
import { ImportData, type ImportRun } from '~/components/ImportData'
import { ChangesPanel } from '~/components/DatabaseChanges'
import type { EditTarget } from '~/lib/rowEdit'
import {
  GenerateContext, NewObjectsBar, NewSchemaDialog, NewTableButton, ObjectGenMenu, SchemaGenMenu, TableDesigner, type GenAction, type GenContext,
} from '~/components/SqlGenerate'
import { ChangeOwnerDialog, type OwnerTarget } from '~/components/ChangeOwner'
import { useAsOwner } from '~/components/AskAsOwner'
import { SCHEMA_OWNERS_SQL, parseSchemaOwners, type SchemaOwner } from '~/lib/pgOwners'
import { DESIGN_SQL, blankColumn, ddlQuery, parseDesign, qualify, tableTemplate, type Design } from '~/lib/sqlGen'
import { TARGET_BY_NAME_SQL, parseTarget } from '~/lib/rowEdit'

// The query builder loads when it is first opened.
const QueryBuilder = lazy(() => import('~/components/QueryBuilder').then((m) => ({ default: m.QueryBuilder })))
const MSSQLAccess = lazy(() => import('~/components/DatabaseMSSQLAccess').then((m) => ({ default: m.MSSQLAccess })))
const msDBA = () => import('~/components/DatabaseMSSQLDBA')
const MSSQL_PANELS = {
  activity: lazy(() => msDBA().then((m) => ({ default: m.MSSQLActivity }))),
  performance: lazy(() => msDBA().then((m) => ({ default: m.MSSQLPerformance }))),
  indexes: lazy(() => msDBA().then((m) => ({ default: m.MSSQLIndexes }))),
  integrity: lazy(() => msDBA().then((m) => ({ default: m.MSSQLIntegrity }))),
  jobs: lazy(() => msDBA().then((m) => ({ default: m.MSSQLJobs }))),
  dbsettings: lazy(() => msDBA().then((m) => ({ default: m.MSSQLSettings }))),
  replication: lazy(() => import('~/components/DatabaseMSSQLRepl').then((m) => ({ default: m.MSSQLReplication }))),
}

/*
The query workspace: a left bar with the object tree, a SQL editor, and a
results grid, over one WebSocket to the control plane's relay.

Built to stay light on a laptop and usable on a phone:

- Rows arrive as binary batches in Postgres's own text format and are decoded
  into plain string arrays, never objects; the grid renders only the rows in
  view (windowed), so a 100,000-row result costs the strings and nothing per
  cell.
- The tree is loaded lazily per node, as the person's role, so it shows only
  what they may see and the first paint needs one small query.
- Narrow screens fold the tree into a drawer and stack editor over results.
- The editor's autocomplete reads names the same way as the tree, as the
  person's role: one "completion" answer for schemas, tables and functions,
  then a table's columns once a statement names it, kept for the session.
*/

export interface WorkspaceProps {
  database: Database
  access: DBAccess
  /** Fetches a ticket for one session; see LiveTerminal for why a callback. */
  getTicket: (level?: DBLevel) => Promise<{ ticket: string; role: string; level: DBLevel } | null>
  endpoint: string
  onAskForAccess?: () => void
  /** The person is an organization admin: the backups panel links them to Settings. */
  orgAdmin?: boolean
  /** A panel to open on, from a link: changes, trash or backups. */
  initialPanel?: string
  /** A Change capture slot to open, with initialPanel 'cdc'. */
  initialSlot?: string
}

type Col = { name: string; type: string; table?: number; attnum?: number }
type Cell = string | null
type Obj = { name: string; kind: string; detail?: string; count?: number; schema?: string; owner?: string; ownerViaSchema?: boolean; created?: string; altered?: string }

interface PGAnswer {
  /** The next piece of a value a row batch cut, for a run sent with whole. */
  part?: { row: number; col: number; text: string; last?: boolean }
  id: number
  type: 'ready' | 'cols' | 'done' | 'error' | 'schema' | 'closed' | 'admin' | 'check' | 'part'
  cols?: Col[]
  tag?: string
  rows?: number
  ms?: number
  // Another part of this answer follows.
  more?: boolean
  truncated?: boolean
  error?: string
  code?: string
  position?: number
  detail?: string
  hint?: string
  /** The text an approval is asked for, with a refusal that waits for one. */
  approve?: string
  objects?: Obj[]
  admin?: unknown
  role?: string
  level?: DBLevel
  version?: string
  session?: string
  via?: string
  /** Postgres refused the session's own connection with 53300: it opened for Connections only. */
  full?: boolean
  levels?: Partial<Record<DBLevel, string>>
  /** Why the agent stopped a statement before it ran. */
  guard?: PGGuard
  /** What a checked write would do. */
  check?: PGCheck
  /** What Postgres warned or noticed while the statement ran. */
  notices?: PGNotice[]
  /** What a DELETE, DROP or TRUNCATE put in the trash instead of losing. */
  trash?: TrashItem[]
}

type Panel = 'query' | 'activity' | 'roles' | 'extensions' | 'replication' | 'cdc' | 'network' | 'hba' | 'backups' | 'trash' | 'changes'
  | 'performance' | 'tuning' | 'pooling' | 'pitr' | 'cluster' | 'indexes' | 'partitions' | 'integrity' | 'jobs' | 'dbsettings' | 'events' | 'maintenance'
  | 'connections'
type ManagePanel = Exclude<Panel, 'query'>

interface Result {
  id: number
  sql: string
  cols: Col[]
  rows: Cell[][]
  /** Cells the agent cut at its size limit, as `row:col`: shown, not editable. */
  cut?: Set<string>
  done?: PGAnswer
  error?: PGAnswer
  startedAt: number
  /** What this statement took before, or its size times a learned rate (lib/eta). */
  expectedMs?: number | null
}

/**
 * A script: several statements run one after another on the session, each
 * its own request, so each is recorded, guarded and checked like any other.
 * `parts` holds a result per statement that has started.
 */
interface Script {
  parts: Result[]
  stmts: string[]
  state: 'running' | 'done' | 'stopped'
  /** 1-based statement being checked or run. */
  at: number
  note?: string
  /** When it started, and what each statement took here before: for the time left. */
  startedAt: number
  expects: (number | null)[]
}

/** What the person decided in a dialog that paused a script. */
type Gate = { go: boolean; confirm?: string; sql?: string; bytes?: number; stmts?: string[]; undo?: string }

/**
 * What a statement is expected to take, for its time left: what the same
 * statement took here before, or, for a TRUNCATE whose tables go to Trash,
 * their size times how fast Trash copied here before. Null when neither.
 */
export function expectFor(db: string, stmt: string, bytes?: number): number | null {
  const same = typical(recall(keyOf(db, 'sql', stmt)))
  if (same !== null) return same
  if (bytes && bytes > 0) {
    const rate = typical(recall(keyOf(db, 'trash-rate')))
    if (rate !== null) return bytes * rate
  }
  return null
}

/** Remembers what a statement took; `bytes` when Trash copied that much, to learn its rate. */
export function learnFrom(db: string, stmt: string, ms: number, bytes?: number) {
  remember(keyOf(db, 'sql', stmt), ms)
  if (bytes && bytes > 1024 * 1024) remember(keyOf(db, 'trash-rate'), ms / bytes)
}

/**
 * Whether a checked write in a script touches only this session's temp
 * tables (a script's own scratch tables), so it need not stop to ask. A
 * count with no table behind it is asked about: statistics may be off.
 */
function onlyTempTouched(c: PGCheck): boolean {
  if (c.guard) return false
  const ts = c.tables ?? []
  if (ts.length === 0) return c.rows === 0
  return ts.every((t) => /^pg_temp_\d+\./.test(t.name))
}

/** The request id a row batch belongs to: its first four bytes. */
function batchId(buf: ArrayBuffer): number {
  const b = new Uint8Array(buf)
  return ((b[0]! << 24) | (b[1]! << 16) | (b[2]! << 8) | b[3]!) >>> 0
}

/** Decodes one row batch: id, then cells as uvarint(len*2+cut+1) + bytes; 0 is NULL. */
function decodeBatch(buf: ArrayBuffer, ncols: number, dec: TextDecoder): { id: number; rows: Cell[][]; cut: [number, number][] } {
  const b = new Uint8Array(buf)
  const id = batchId(buf)
  let p = 4
  const rows: Cell[][] = []
  const cuts: [number, number][] = []
  while (p < b.length) {
    const row: Cell[] = new Array(ncols)
    for (let i = 0; i < ncols; i++) {
      let v = 0
      let shift = 0
      let byte: number
      do {
        byte = b[p++]!
        v += (byte & 0x7f) * 2 ** shift
        shift += 7
      } while (byte & 0x80)
      if (v === 0) {
        row[i] = null
        continue
      }
      const len = Math.floor((v - 1) / 2)
      const cut = (v - 1) % 2 === 1
      if (cut) cuts.push([rows.length, i])
      row[i] = dec.decode(b.subarray(p, p + len)) + (cut ? ' …' : '')
      p += len
    }
    rows.push(row)
  }
  return { id, rows, cut: cuts }
}

const KIND_ICON: Record<string, typeof IconTable> = {
  table: IconTable, view: IconEye, matview: IconEye, function: IconFunction, procedure: IconFunction,
  sequence: IconHash,
}

type Job =
  // text is what the person wrote; bound is what is sent (its :names as $n,
  // with their values); at is where text begins in the editor.
  | { tab: string; kind: 'run'; text: string; maxRows: number; confirm?: string; bound: Bound; at: number }
  // Each statement with where it starts in the editor, for error marks.
  | { tab: string; kind: 'script'; stmts: { sql: string; at: number }[]; maxRows: number; bulk?: TruncateSet }
  | { tab: string; kind: 'explain'; text: string; mode: PlanRun['mode']; bound: Bound }

const DEFAULT_H = { wide: 170, narrow: 110 }

/*
MySQL, MariaDB and SQL Server open this workspace too: the session speaks the
same frames, and Explain speaks each engine's own (explainOther.ts), as the
diagram reads each one's catalogue (lib/erd.ts). What is Postgres's alone --
generating SQL from the tree, the query builder, dry runs -- reads Postgres's catalogue or writes Postgres's
dialect, so it is left out for them rather than shown working wrongly. The tree quotes names with backticks on MySQL and
brackets on SQL Server. ClickHouse opens it as well, with backticks, its
Performance panel and Backups; its one schema is the entry's database, and it
has no diagram.
*/
type Dialect = 'postgres' | 'mysql' | 'mssql' | 'clickhouse'
const SQLDialect = createContext<Dialect>('postgres')

export function DatabaseWorkspace({ database, access, getTicket, endpoint, onAskForAccess, orgAdmin, initialPanel, initialSlot }: WorkspaceProps) {
  const dialect: Dialect = database.engine === 'mysql' ? 'mysql' : database.engine === 'mssql' ? 'mssql' : database.engine === 'clickhouse' ? 'clickhouse' : 'postgres'
  // notPg: an engine without Postgres's own parts of the workspace.
  const notPg = dialect !== 'postgres'
  const engineName = dialect === 'mysql' ? 'MySQL' : dialect === 'mssql' ? 'SQL Server' : dialect === 'clickhouse' ? 'ClickHouse' : 'Postgres'
  const narrow = useMediaQuery('(max-width: 48em)')
  const [treeOpen, tree] = useDisclosure(false)
  const wsRef = useRef<WebSocket | null>(null)
  const nextId = useRef(1)
  const dec = useMemo(() => new TextDecoder(), [])
  const [status, setStatus] = useState<'connecting' | 'ready' | 'closed'>('connecting')
  const [fatal, setFatal] = useState<string | null>(null)
  const [ready, setReady] = useState<PGAnswer | null>(null)
  const [history, setHistory] = useState<{ sql: string; at: number; ok: boolean }[]>([])
  const pending = useRef(new Map<number, (a: PGAnswer) => void>())
  // Requests made before the session is ready (the tree asks for schemas on
  // mount) wait here and go out together on 'ready'.
  const queue = useRef<string[]>([])
  // Statements the administration panels run: collected whole, by request
  // id, without touching the editor's result.
  const collectors = useRef(new Map<number, Collected>())
  const [panel, setPanel] = useState<Panel>((dialect === 'mssql' && MSSQL_MANAGE.some((m) => m.key === initialPanel)) || (initialPanel === 'network' && dialect !== 'clickhouse') || (!notPg && MANAGE.some((m) => m.key === initialPanel && (!m.only || m.only === 'postgres'))) || (dialect === 'mysql' && MANAGE.some((m) => m.key === initialPanel && (m.only === 'mysql' || m.key === 'indexes' || m.key === 'partitions'))) || (dialect === 'clickhouse' && railFor('clickhouse').some((m) => m.key === initialPanel)) ? initialPanel as Panel : 'query')
  const [view, setView] = useState<'query' | 'diagram'>('query')
  // Where the Indexes page opens when another panel sends the person there.
  const [ixFocus, setIxFocus] = useState<IxFocus | null>(null)
  // The slot Change capture opens on: the link's, or one picked on Replication.
  const [cdcSlot, setCdcSlot] = useState(initialSlot)
  const [maintSeed, setMaintSeed] = useState<MaintSeed | null>(null)
  const showIndexes = useCallback((t: IxFocus) => { setIxFocus(t); setView('query'); setPanel('indexes') }, [])

  // Tabs: each its own editor text, row limit, result and plan. Text is
  // kept in this browser per database; results never are.
  const initial = useMemo(() => loadTabs(database.id), [database.id])
  const [tabs, setTabs] = useState<QueryTab[]>(initial.tabs)
  const [active, setActive] = useState(initial.active)
  const activeRef = useRef(active)
  activeRef.current = active
  const tab = tabs.find((t) => t.key === active) ?? tabs[0]!
  const sql = tab.sql
  useEffect(() => { saveTabs(database.id, tabs, active) }, [database.id, tabs, active])
  const [results, setResults] = useState<Record<string, Result | null>>({})
  const [plans, setPlans] = useState<Record<string, PlanRun>>({})
  const [shown, setShown] = useState<Record<string, 'results' | 'plan' | 'raw'>>({})
  // What each running request belongs to, so a row batch finds its tab.
  const live = useRef(new Map<number, { tab: string; r: Result }>())
  // One statement at a time on the session: the rest wait their turn.
  const [running, setRunning] = useState<{ id: number; tab: string } | null>(null)
  const runningRef = useRef<{ id: number; tab: string } | null>(null)
  const waiting = useRef<Job[]>([])
  const [waitingTabs, setWaitingTabs] = useState<string[]>([])
  // Whether the person's own statements left a transaction open.
  const txOpen = useRef(false)
  const [renaming, setRenaming] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  const [writeCheck, setWriteCheck] = useState<WriteCheckState | null>(null)
  // A script per tab, while it runs and after; a single statement clears it.
  const [scripts, setScripts] = useState<Record<string, Script>>({})
  // A dialog that paused a script resolves this with the person's answer.
  const gate = useRef<((g: Gate) => void) | null>(null)
  const [bulk, setBulk] = useState<BulkTruncateState | null>(null)
  // Trash had no room for a TRUNCATE's copy: continue without one, or stop.
  const [noRoom, setNoRoom] = useState<NoRoomState | null>(null)
  const [gateStep, setGateStep] = useState<{ n: number; total: number } | undefined>(undefined)
  // Tabs whose script the person cancelled: it stops before the next statement.
  const scriptStop = useRef(new Set<string>())
  const tabsRef = useRef(tabs)
  tabsRef.current = tabs
  // Where Postgres said each tab's last statement failed, until it is edited.
  const [marks, setMarks] = useState<Record<string, EditorError | null>>({})
  const result = results[tab.key] ?? null
  const plan = plans[tab.key]
  const resultView = shown[tab.key] ?? 'results'
  const script = scripts[tab.key]
  // Answers the dialog a script is paused on; false if none is.
  const answerGate = (g: Gate) => {
    const f = gate.current
    if (!f) return false
    gate.current = null
    setGateStep(undefined)
    f(g)
    return true
  }

  const patchTab = useCallback((key: string, f: (t: QueryTab) => QueryTab) => {
    setTabs((ts) => ts.map((t) => (t.key === key ? f(t) : t)))
  }, [])
  const setSql = useCallback((v: string) => {
    patchTab(activeRef.current, (t) => ({ ...t, sql: v, name: t.named ? t.name : (nameFromSQL(v) ?? t.name) }))
    setMarks((m) => (m[activeRef.current] ? { ...m, [activeRef.current]: null } : m))
  }, [patchTab])

  const failPendingRef = useRef<() => void>(() => {})
  // One socket per mount; a dropped socket is a new session, by design.
  useEffect(() => {
    const failPending = () => failPendingRef.current()
    let ws: WebSocket | null = null
    let disposed = false
    void (async () => {
      const t = await getTicket()
      if (disposed) return
      if (!t) {
        setFatal('could not obtain authorisation for this session')
        setStatus('closed')
        return
      }
      const url = new URL(endpoint, window.location.href)
      url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
      url.searchParams.set('database', database.id)
      url.searchParams.set('principal', `${t.role}@${t.level}`)
      url.searchParams.set('ticket', t.ticket)
      ws = new WebSocket(url.toString())
      ws.binaryType = 'arraybuffer'
      wsRef.current = ws
      ws.onmessage = (ev) => {
        if (ev.data instanceof ArrayBuffer) {
          const bid = batchId(ev.data)
          const c = collectors.current.get(bid)
          if (c) {
            c.rows.push(...decodeBatch(ev.data, c.cols.length, dec).rows)
            return
          }
          const e = live.current.get(bid)
          if (!e) return
          const { rows, cut } = decodeBatch(ev.data, e.r.cols.length, dec)
          // Append in place and publish a new object once per batch, so React
          // re-renders per batch rather than per row.
          if (cut.length) {
            e.r.cut ??= new Set()
            for (const [ri, ci] of cut) e.r.cut.add(`${e.r.rows.length + ri}:${ci}`)
          }
          e.r.rows.push(...rows)
          setResults((prev) => ({ ...prev, [e.tab]: { ...e.r } }))
          return
        }
        const m = JSON.parse(ev.data as string) as { type: string; ans?: PGAnswer; data?: string }
        if (m.type === 'ready') {
          setStatus('ready')
          for (const frame of queue.current) ws?.send(frame)
          queue.current = []
          return
        }
        if (m.type === 'error') {
          setFatal(m.data ?? 'the session ended')
          setStatus('closed')
          failPending()
          return
        }
        const a = m.ans
        if (!a) return
        if (a.type === 'part' && a.part) {
          // The rest of a long value, after the batch that cut it.
          const e = live.current.get(a.id)
          const row = e?.r.rows[a.part.row]
          if (!e || !row) return
          row[a.part.col] = (row[a.part.col] ?? '') + a.part.text
          if (a.part.last) e.r.cut?.delete(`${a.part.row}:${a.part.col}`)
          setResults((prev) => ({ ...prev, [e.tab]: { ...e.r } }))
          return
        }
        if (a.type === 'ready') {
          setReady(a)
          // A full server: nothing else here can run, so open where the
          // way out is.
          if (a.full) { setView('query'); setPanel('connections') }
          return
        }
        if (a.type === 'closed') {
          setFatal(a.error ?? 'the session was closed')
          setStatus('closed')
          failPending()
          return
        }
        const cb = pending.current.get(a.id)
        if (cb) cb(a)
      }
      ws.onclose = () => {
        setStatus('closed')
        setFatal((f) => f ?? 'the session ended')
        failPending()
      }
    })()
    return () => {
      disposed = true
      ws?.close()
      wsRef.current = null
    }
    // getTicket is deliberately not a dependency: a new ticket is a new session.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [database.id, endpoint])

  const statusRef = useRef(status)
  statusRef.current = status
  // Everything waiting gets a closed answer, so no promise is left hanging.
  failPendingRef.current = () => {
    queue.current = []
    waiting.current = []
    setWaitingTabs([])
    for (const [id, cb] of pending.current) cb({ id, type: 'closed', error: 'the session ended' })
    pending.current.clear()
    collectors.current.clear()
  }
  const send = useCallback((req: Record<string, unknown>) => {
    const frame = JSON.stringify({ type: 'req', req })
    if (statusRef.current === 'closed') return false
    const ws = wsRef.current
    if (statusRef.current === 'ready' && ws && ws.readyState === WebSocket.OPEN) {
      ws.send(frame)
    } else {
      queue.current.push(frame)
    }
    return true
  }, [])

  const schema = useCallback((kind: string, schemaName?: string, object?: string) =>
    new Promise<Obj[]>((resolve) => {
      const id = nextId.current++
      // A long answer, such as a large database's catalogue, comes in parts.
      const parts: Obj[] = []
      pending.current.set(id, (a) => {
        if (a.type === 'schema') {
          parts.push(...(a.objects ?? []))
          if (a.more) return
        }
        pending.current.delete(id)
        resolve(a.type === 'schema' ? parts : [])
      })
      if (!send({ id, op: 'schema', kind, schema: schemaName, object })) {
        pending.current.delete(id)
        resolve([])
      }
    }), [send])

  // Before an ask, each statement is run once and rolled back, with the
  // first rows it changes, so the approver sees what it does.
  const checkForApproval: CheckStatement = useCallback((sql, params) => new Promise<CheckLike | null>((resolve) => {
    const id = nextId.current++
    pending.current.set(id, (a) => {
      pending.current.delete(id)
      resolve(a.type === 'check' && a.check ? { rows: a.check.rows, tables: a.check.tables, preview: a.check.preview ?? null } : null)
    })
    if (!send({ id, op: 'check', sql, params: params?.length ? params : undefined, preview: true })) {
      pending.current.delete(id)
      resolve(null)
    }
  }), [send])
  const { data: me } = useQuery(meQuery())
  const { ask: askApproval, dialog: approvalDialog } = useStatementApproval(database.id, database.dbname,
    { label: database.label, me: me?.email, check: notPg ? undefined : checkForApproval })

  // collect runs one statement for a panel and resolves with everything it
  // returned. Recorded like any other statement; it is one. onId hears the
  // request id, so a plan in progress can be cancelled.
  const collectWithId = useCallback((text: string, max = 1000, onId?: (id: number) => void, params?: (string | null)[], approval?: string, confirm?: string) => new Promise<Collected>((resolve) => {
    const id = nextId.current++
    onId?.(id)
    const c: Collected = { cols: [], rows: [] }
    collectors.current.set(id, c)
    pending.current.set(id, (a) => {
      if (a.type === 'cols') {
        c.cols = a.cols ?? []
        return
      }
      pending.current.delete(id)
      collectors.current.delete(id)
      if (a.type !== 'done') c.error = { error: a.error, code: a.code, ...(a.guard ? { guard: a.guard } : {}) }
      else { c.tag = a.tag; if (a.trash?.length) c.trashed = true }
      resolve(c)
    })
    if (!send({ id, op: 'run', sql: text, maxRows: max, params: params?.length ? params : undefined, approval, confirm, whole: true })) {
      pending.current.delete(id)
      collectors.current.delete(id)
      resolve({ cols: [], rows: [], error: { error: 'the session ended' } })
    }
  }), [send])
  // A panel's statement that changes a production database (a restore from
  // the trash, a grant) waits for approval and is sent again with it.
  const collect: Collect = useCallback(async (text, max, params) => {
    const r = await collectWithId(text, max, undefined, params)
    if (r.error?.code !== NEEDS_APPROVAL) return r
    const id = await askApproval([{ sql: text, params }], { why: r.error.error })
    return id ? collectWithId(text, max, undefined, params, id) : r
  }, [collectWithId, askApproval])

  // runSteps runs a panel's statements one after another, outside any
  // transaction (CREATE INDEX CONCURRENTLY refuses one), each recorded. Where
  // changes need approval, the first refusal asks once for every step and the
  // steps run again under that one approval. When a step fails nothing after
  // it runs, and cleanup undoes what a failed first step left behind.
  // opts.guarded says the person already confirmed these steps in the
  // panel (by typing what goes), so a step the agent's guard stops is sent
  // again with the phrase the guard named. opts.undo runs after a failure
  // at any step (a ROLLBACK of the transaction the steps opened).
  const runSteps: RunSteps = useCallback(async (steps, cleanup, opts) => {
    const attempt = async (approval?: string) => {
      for (let i = 0; i < steps.length; i++) {
        let r = await collectWithId(steps[i]!, 1, undefined, undefined, approval)
        const phrase = r.error?.guard?.confirm
        if (opts?.guarded && phrase && r.error?.code !== GUARD_DROP_DB) r = await collectWithId(steps[i]!, 1, undefined, undefined, approval, phrase)
        if (!r.error) continue
        // A refusal for approval comes at the first step that changes
        // anything: after a BEGIN it is the second. What ran before it is
        // undone, and all the steps run again under the approval.
        if (r.error.code === NEEDS_APPROVAL && !approval) {
          if (i > 0) for (const u of opts?.undo ?? []) await collectWithId(u, 1)
          return { ok: false as const, at: i, error: r.error.error ?? '', approve: true }
        }
        if (i === 0) for (const c of cleanup ?? []) await collectWithId(c, 1, undefined, undefined, approval)
        for (const u of opts?.undo ?? []) await collectWithId(u, 1, undefined, undefined, approval)
        return { ok: false as const, at: i, error: `${r.error.error ?? 'the server refused it'}${r.error.code ? ` (${r.error.code})` : ''}` }
      }
      return { ok: true as const }
    }
    const first = await attempt()
    if (first.ok || !('approve' in first)) return first
    const id = await askApproval(steps.map((sql) => ({ sql })), { why: first.error })
    if (!id) return { ok: false, at: 0, error: 'it needs approval on production, and none was given. Nothing ran.' }
    return attempt(id)
  }, [collectWithId, askApproval])

  // openGuard shows why the agent stopped a statement, and for a DROP or
  // TRUNCATE what it would take with it, read as the person's role.
  const openGuard = useCallback((stmt: string, key: string, guard: PGGuard) => {
    setWriteCheck({ kind: 'guard', sql: stmt, tab: key, guard, facts: guard.code === GUARD_DROP_DB || guard.verb === 'update' || guard.verb === 'delete' ? null : undefined })
    if (guard.code === GUARD_DROP_DB || guard.verb === 'update' || guard.verb === 'delete' || notPg) return
    const q = dropFactsSQL(guard)
    void (async () => {
      const facts: NonNullable<Extract<WriteCheckState, { kind: 'guard' }>['facts']> = { dependents: [] }
      if (q.size) {
        const r = await collect(q.size, 1)
        if (r.error) facts.error = r.error.error
        else if (r.rows[0]) { facts.rows = Number(r.rows[0][0] ?? 0); facts.bytes = Number(r.rows[0][1] ?? 0) }
      }
      if (q.tables) {
        const r = await collect(q.tables, 1)
        if (!r.error && r.rows[0]) facts.tables = Number(r.rows[0][0] ?? 0)
      }
      if (q.deps) {
        const r = await collect(q.deps, 50)
        if (!r.error) facts.dependents = r.rows.map((x) => x[0] ?? '').filter(Boolean)
      }
      setWriteCheck((w) => (w?.kind === 'guard' && w.sql === stmt ? { ...w, facts } : w))
    })()
  }, [collect])

  const startRef = useRef<(j: Job) => void>(() => {})
  const finished = useCallback(() => {
    runningRef.current = null
    setRunning(null)
    const next = waiting.current.shift()
    setWaitingTabs(waiting.current.map((j) => j.tab))
    if (next) startRef.current(next)
  }, [])

  const bindFor = useCallback((text: string, key: string) =>
    bindParams(text, tabsRef.current.find((x) => x.key === key)?.params ?? {}), [])
  // check asks the agent what a write would do: it runs it as the person's
  // role and rolls it back.
  const check = useCallback((text: string, key: string) => new Promise<PGAnswer>((resolve) => {
    const id = nextId.current++
    pending.current.set(id, (a) => {
      pending.current.delete(id)
      resolve(a)
    })
    const b = bindFor(text, key)
    if (!send({ id, op: 'check', sql: b.sql, params: b.params.length ? b.params : undefined })) {
      pending.current.delete(id)
      resolve({ id, type: 'closed', error: 'the session ended' })
    }
  }), [send, bindFor])

  // runPart runs one statement into the tab's result and resolves with its
  // final answer. It does not end the job: the caller does, after one
  // statement or after a script's last. `at` is where the statement starts
  // in the editor, so an error is marked where Postgres says.
  const runPart = useCallback((key: string, stmt: string, maxRows: number, at: number, confirm?: string, onStart?: (r: Result) => void, approval?: string, bytes?: number) =>
    new Promise<{ r: Result; a: PGAnswer }>((resolve) => {
      const id = nextId.current++
      const b = bindFor(stmt, key)
      const r: Result = { id, sql: stmt, cols: [], rows: [], startedAt: Date.now(), expectedMs: expectFor(database.id, stmt, bytes) }
      live.current.set(id, { tab: key, r })
      runningRef.current = { id, tab: key }
      setRunning(runningRef.current)
      setResults((prev) => ({ ...prev, [key]: r }))
      setShown((v) => ({ ...v, [key]: 'results' }))
      onStart?.(r)
      pending.current.set(id, (a) => {
        if (a.type === 'cols') {
          r.cols = a.cols ?? []
          setResults((prev) => ({ ...prev, [key]: { ...r } }))
          return
        }
        pending.current.delete(id)
        live.current.delete(id)
        if (a.type === 'done') r.done = a
        else r.error = a
        if (a.type === 'done') learnFrom(database.id, stmt, Date.now() - r.startedAt, a.trash?.length ? bytes : undefined)
        setResults((prev) => ({ ...prev, [key]: { ...r } }))
        if (a.type === 'error' && a.position) {
          const from = pgErrorOffset(b.sql, a.position, at, (o) => originalOffset(b, o))
          setMarks((m) => ({ ...m, [key]: { from, message: a.error ?? `${engineName} refused this` } }))
        }
        txOpen.current = txAfter(txOpen.current, stmt, a.type === 'done')
        setHistory((h) => [{ sql: stmt, at: Date.now(), ok: a.type === 'done' }, ...h].slice(0, 100))
        resolve({ r, a })
      })
      if (!send({ id, op: 'run', sql: b.sql, maxRows, confirm, approval, params: b.params.length ? b.params : undefined, whole: true })) {
        pending.current.delete(id)
        live.current.delete(id)
        const a: PGAnswer = { id, type: 'closed', error: 'the session ended' }
        r.error = a
        resolve({ r, a })
      }
    }), [send, bindFor, database.id])

  const startRun = useCallback((job: Extract<Job, { kind: 'run' }>) => {
    setScripts(({ [job.tab]: _s, ...rest }) => rest)
    void (async () => {
      let { a } = await runPart(job.tab, job.text, job.maxRows, job.at, job.confirm)
      if (a.type === 'error' && a.code === NEEDS_APPROVAL) {
        const b = bindFor(job.text, job.tab)
        const id = await askApproval([{ sql: b.sql, params: b.params }], { why: a.error })
        if (id) ({ a } = await runPart(job.tab, job.text, job.maxRows, job.at, job.confirm, undefined, id))
      }
      if (a.type === 'error' && a.guard) openGuard(job.text, job.tab, a.guard)
      if (a.type === 'error' && a.code === NO_ROOM && job.confirm && !job.confirm.endsWith(NO_COPY)) {
        setNoRoom({ tab: job.tab, sql: job.text, why: a.error ?? '', confirm: job.confirm, script: false })
      }
      finished()
    })()
  }, [runPart, finished, openGuard, bindFor, askApproval])

  // ask pauses a script on a dialog until the person answers it.
  const ask = useCallback((n: number, total: number, show: () => void) => new Promise<Gate>((resolve) => {
    gate.current = resolve
    setGateStep({ n, total })
    show()
  }), [])

  // askBulk shows the one check for a script that only empties tables,
  // with what they hold and what CASCADE reaches, read as the person's role.
  const askBulk = useCallback((tab: string, set: TruncateSet) => new Promise<Gate>((resolve) => {
    gate.current = resolve
    setBulk({ tab, set })
    const q = truncateFactsSQL(set)
    void collect(q.sql, 20000, q.params).then((r) => {
      setBulk((b) => (b?.set === set ? { ...b, facts: r.error ? (r.error.error ?? 'the look failed') : readFacts(r.rows) } : b))
    })
  }), [collect])

  // startScript runs a script's statements in order on this session and
  // stops at the first that fails, is refused, or that the person declines,
  // so nothing after a failure runs (a COMMIT least of all). A write is
  // checked first, as a single one would be; one that only fills the
  // script's own temp tables goes on without asking.
  const startScript = useCallback((start: Extract<Job, { kind: 'script' }>) => {
    let job = start
    const key = job.tab
    let total = job.stmts.length
    const sc: Script = { parts: [], stmts: job.stmts.map((x) => x.sql), state: 'running', at: 1, startedAt: Date.now(), expects: job.stmts.map((x) => expectFor(database.id, x.sql)) }
    const publish = () => setScripts((p) => ({ ...p, [key]: { ...sc, parts: [...sc.parts] } }))
    scriptStop.current.delete(key)
    runningRef.current = { id: -1, tab: key }
    setRunning(runningRef.current)
    publish()
    void (async () => {
      const open = () => (txOpen.current
        ? ' Your transaction is still open; nothing in it is kept until you COMMIT, and ROLLBACK ends it.'
        : '')
      let ran = 0
      // On production the first statement that needs approval asks for it
      // and the rest of the script at once, so the approver sees the whole
      // of what is left and the script waits once.
      let approval: string | undefined
      // A script that only empties tables is checked and confirmed once,
      // and runs as the one TRUNCATE the person confirmed.
      let preConfirm: string | undefined
      // What the tables to empty hold, so Trash's copy can be timed.
      let preBytes: number | undefined
      // MySQL's and SQL Server's sets run as a short script the person
      // confirmed as a whole: each TRUNCATE's own guard is answered with the
      // phrase it asks for, and undo runs if the script stops part way.
      let confirmed = false
      let undo: string | undefined
      if (job.bulk) {
        const g = await askBulk(key, job.bulk)
        if (!g.go || !g.sql) {
          sc.note = `Stopped before it ran, as you chose; none of the ${total} statements ran.${open()}`
          total = 0
        } else if (g.stmts) {
          const from = job.stmts[0]?.at ?? 0
          job = { ...job, stmts: g.stmts.map((sql) => ({ sql, at: from })) }
          total = g.stmts.length
          sc.stmts = g.stmts
          sc.expects = g.stmts.map((x) => expectFor(database.id, x))
          sc.startedAt = Date.now()
          confirmed = true
          undo = g.undo
          publish()
        } else {
          job = { ...job, stmts: [{ sql: g.sql, at: job.stmts[0]?.at ?? 0 }] }
          total = 1
          sc.stmts = [g.sql]
          sc.expects = [expectFor(database.id, g.sql, g.bytes)]
          sc.startedAt = Date.now()
          preConfirm = g.confirm
          preBytes = g.bytes
          publish()
        }
      }
      for (let i = 0; i < total; i++) {
        const n = i + 1
        const { sql: stmt, at } = job.stmts[i]!
        sc.at = n
        publish()
        if (scriptStop.current.has(key)) {
          sc.note = `Cancelled before statement ${n} of ${total}; it and the rest did not run.${open()}`
          break
        }
        let confirm: string | undefined = i === 0 ? preConfirm : undefined
        const bytes = i === 0 ? preBytes : undefined
        if (needsCheck(stmt)) {
          const c = await check(stmt, key)
          if (c.type === 'check' && c.check) {
            if (!onlyTempTouched(c.check)) {
              const g = await ask(n, total, () => setWriteCheck({ kind: 'checked', sql: stmt, tab: key, check: c.check! }))
              if (!g.go) {
                sc.note = `Stopped before statement ${n} of ${total}, as you chose; it and the rest did not run.${open()}`
                break
              }
              confirm = g.confirm
            }
          } else if (!(c.type === 'error' && /unknown operation/.test(c.error ?? ''))) {
            // An agent from before checks answers "unknown operation" and
            // runs as it always did, guard and all. Anything else failed.
            if (c.type === 'error' && c.position) {
              const b = bindFor(stmt, key)
              setMarks((m) => ({ ...m, [key]: { from: pgErrorOffset(b.sql, c.position!, at, (o) => originalOffset(b, o)), message: c.error ?? 'Postgres refused this' } }))
            }
            await ask(n, total, () => setWriteCheck({ kind: 'failed', sql: stmt, tab: key, error: c.error ?? 'the check failed', code: c.code }))
            sc.note = `Stopped at statement ${n} of ${total}: Postgres refused it while checking; it and the rest did not run.${open()}`
            break
          }
        }
        if (scriptStop.current.has(key)) {
          sc.note = `Cancelled before statement ${n} of ${total}; it and the rest did not run.${open()}`
          break
        }
        const onStart = (r: Result) => { sc.parts[i] = r; publish() }
        let res = await runPart(key, stmt, job.maxRows, at, confirm, onStart, approval, bytes)
        if (res.a.type === 'error' && res.a.guard && confirmed && res.a.guard.verb === 'truncate' && res.a.guard.confirm && !confirm) {
          confirm = res.a.guard.confirm
          res = await runPart(key, stmt, job.maxRows, at, confirm, onStart, approval, bytes)
        }
        if (res.a.type === 'error' && res.a.guard) {
          const guard = res.a.guard
          const g = await ask(n, total, () => openGuard(stmt, key, guard))
          if (g.go) { confirm = g.confirm; res = await runPart(key, stmt, job.maxRows, at, g.confirm, onStart, approval, bytes) }
          else {
            publish()
            sc.note = `Argus stopped statement ${n} of ${total} before it ran; it and the rest did not run.${open()}`
            break
          }
        }
        if (res.a.type === 'error' && res.a.code === NO_ROOM && confirm && !confirm.endsWith(NO_COPY)) {
          const why = res.a.error ?? ''
          const sure = confirm
          const g = await ask(n, total, () => setNoRoom({ tab: key, sql: stmt, why, confirm: sure, script: true }))
          if (g.go) { confirm = sure + NO_COPY; res = await runPart(key, stmt, job.maxRows, at, confirm, onStart, approval, bytes) }
          else {
            publish()
            sc.note = `Stopped at statement ${n} of ${total}, as you chose: Trash had no room for a copy, so nothing was emptied.${total > n ? ' The statements after it did not run.' : ''}${open()}`
            break
          }
        }
        if (res.a.type === 'error' && res.a.code === NEEDS_APPROVAL && !approval) {
          const items = job.stmts.slice(i).map((x) => { const b = bindFor(x.sql, key); return { sql: b.sql, params: b.params } })
          const id = await askApproval(items, { why: res.a.error })
          if (id) {
            approval = id
            res = await runPart(key, stmt, job.maxRows, at, confirm, onStart, approval, bytes)
          }
        }
        publish()
        if (res.a.type !== 'done') {
          const left = total - n
          const rest = left ? ` The ${left === 1 ? 'statement' : `${left} statements`} after it did not run.` : ''
          const why = scriptStop.current.has(key) ? 'cancelled' : res.a.type === 'closed' ? 'the session ended' : `${engineName} refused it`
          sc.note = `Stopped at statement ${n} of ${total}: ${why}.${rest}${open()}`
          break
        }
        ran++
      }
      if (undo && ran > 0 && ran < total) {
        // Put back what the set changed for the session: MySQL's key checks,
        // or SQL Server's transaction, which takes the emptied tables back.
        const u = await runPart(key, undo, job.maxRows, 0)
        if (/rollback/i.test(undo) && u.a.type === 'done') {
          txOpen.current = false
          sc.note = `${sc.note ?? ''} The transaction was rolled back, so no table was emptied.`
        } else if (u.a.type === 'done') sc.note = `${sc.note ?? ''} Foreign key checks are back as they were.`
      }
      sc.state = ran === total && total > 0 ? 'done' : 'stopped'
      if (ran === total && total > 0) sc.note = `All ${total} statements ran.${warnedNote(sc.parts)}${open()}`
      // Show the failure if there was one, otherwise the last answer with
      // columns: what a script usually ends by showing.
      const last = sc.state === 'stopped' ? sc.parts[sc.parts.length - 1] : [...sc.parts].reverse().find((p) => p.cols.length > 0) ?? sc.parts[sc.parts.length - 1]
      if (last) setResults((prev) => ({ ...prev, [key]: { ...last } }))
      publish()
      gate.current = null
      setGateStep(undefined)
      scriptStop.current.delete(key)
      finished()
    })()
  }, [runPart, check, ask, askBulk, openGuard, finished, bindFor, askApproval, database.id])

  const startExplain = useCallback((job: Extract<Job, { kind: 'explain' }>) => {
    const key = job.tab
    runningRef.current = { id: -1, tab: key }
    setRunning(runningRef.current)
    setPlans((p) => ({ ...p, [key]: { mode: job.mode, plan: null, running: true } }))
    setShown((v) => ({ ...v, [key]: 'plan' }))
    const done = (run: Omit<PlanRun, 'mode' | 'running'>) => {
      setPlans((p) => ({ ...p, [key]: { mode: job.mode, running: false, ...run } }))
      finished()
    }
    void (async () => {
      const track = (id: number) => {
        runningRef.current = { id, tab: key }
        setRunning(runningRef.current)
      }
      // ANALYZE runs the statement. One that may write runs inside a
      // transaction that is rolled back, so nothing it does stays; inside the
      // person's own transaction that would roll back their work too, so it
      // is refused instead.
      const wrap = job.mode !== 'plan' && mayWrite(job.text)
      if (wrap && txOpen.current) {
        done({ plan: null, error: 'You are inside a transaction of your own. Finish it with COMMIT or ROLLBACK first, or use Explain, which runs nothing.' })
        return
      }
      const xd = explainDialect(database.engine, ready?.version)
      const how = xd === 'postgres' ? null : explainRun(xd, job.bound.sql, job.mode)
      if (wrap) {
        const b = await collectWithId(how?.begin ?? 'BEGIN', 1, track)
        if (b.error) {
          done({ plan: null, error: b.error.error ?? 'could not start a transaction to roll back' })
          return
        }
      }
      // SQL Server's SET SHOWPLAN or STATISTICS PROFILE is a batch of its
      // own, and is turned off again whatever the statement did.
      if (how?.before) {
        const b = await collectWithId(how.before, 1, track)
        if (b.error) {
          if (wrap) await collectWithId(how.rollback, 1, track)
          done({ plan: null, error: `${engineWord(xd)} refused ${how.before}: ${b.error.error ?? 'unknown error'}` })
          return
        }
      }
      const stmt = how ? how.stmt : explainSQL(job.bound.sql, job.mode)
      const r = await collectWithId(stmt, 20000, track, job.bound.params)
      if (how?.after) await collectWithId(how.after, 1, track)
      if (wrap) await collectWithId(how?.rollback ?? 'ROLLBACK', 1, track)
      setHistory((h) => [{ sql: stmt, at: Date.now(), ok: !r.error }, ...h].slice(0, 100))
      if (r.error) {
        // Approval is Argus's rule, not the server's: ANALYZE runs a
        // statement that changes data, so on production it waits like it.
        const why = r.error.code === 'AR007'
          ? `${r.error.error ?? 'this needs approval'}. Explain with ANALYZE runs the statement; Explain alone shows the plan without running it.`
          : `${engineWord(xd)} refused this: ${r.error.error ?? 'unknown error'}${r.error.code ? ` (${r.error.code})` : ''}`
        done({ plan: null, error: why })
        return
      }
      try {
        done({ plan: how ? parseExplain(xd, r.cols.map((c) => c.name), r.rows) : parsePlan(r.rows.map((x) => x[0] ?? '')), rolledBack: wrap })
      } catch (e) {
        done({ plan: null, error: `could not read ${engineWord(xd)}'s plan: ${e instanceof Error ? e.message : String(e)}` })
      }
    })()
  }, [collectWithId, finished, database.engine, ready?.version])

  // saveEdits sends the grid's row edits as one transaction: each statement
  // must touch exactly one row (an UPDATE keyed on the primary key, which
  // matches nothing once someone else changed the row), or all of it is
  // rolled back. Inside the person's own transaction it uses a savepoint, so
  // a failed save leaves their transaction as it was. The session runs one
  // statement at a time, so this holds it the way a run does.
  const saveEdits = useCallback(async (stmts: Stmt[]): Promise<SaveResult> => {
    if (runningRef.current) return { ok: false, at: 0, error: 'another statement is running; wait for it to finish.' }
    const key = activeRef.current
    runningRef.current = { id: -1, tab: key }
    setRunning(runningRef.current)
    const track = (id: number) => {
      runningRef.current = { id, tab: key }
      setRunning(runningRef.current)
    }
    const inTx = txOpen.current
    const mark = 'argus_row_edit'
    const note = (sql: string, ok: boolean) => setHistory((h) => [{ sql, at: Date.now(), ok }, ...h].slice(0, 100))
    // On production the first statement comes back asking for approval;
    // then the whole save is asked for at once and sent again under it.
    const attempt = async (approval?: string): Promise<SaveResult & { approve?: string }> => {
      const b = await collectWithId(inTx ? `SAVEPOINT ${mark}` : 'BEGIN', 1, track)
      if (b.error) return { ok: false, at: 0, error: b.error.error ?? 'could not start a transaction' }
      const returned = []
      for (let i = 0; i < stmts.length; i++) {
        const s = stmts[i]!
        const r = await collectWithId(s.sql, 2, track, s.params, approval)
        // A DELETE has no RETURNING, so the trash can keep the row: its tag
        // says how many rows it removed.
        const one = !r.error && (s.deletes ? r.tag === 'DELETE 1' : r.rows.length === 1)
        note(s.sql, one)
        if (!one) {
          await collectWithId(inTx ? `ROLLBACK TO SAVEPOINT ${mark}` : 'ROLLBACK', 1, track)
          if (inTx) await collectWithId(`RELEASE SAVEPOINT ${mark}`, 1, track)
          const error = r.error
            ? `${r.error.error ?? 'Postgres refused it'}${r.error.code ? ` (${r.error.code})` : ''}`
            : r.rows.length === 0 || s.deletes
              ? 'the row is gone, or someone changed it since you read it. Run the query again to see it as it is now.'
              : 'it matched more than one row.'
          return { ok: false, at: i, error, approve: r.error?.code === NEEDS_APPROVAL && !approval && i === 0 ? r.error.error ?? '' : undefined }
        }
        returned.push(r)
      }
      const c = await collectWithId(inTx ? `RELEASE SAVEPOINT ${mark}` : 'COMMIT', 1, track)
      if (c.error) return { ok: false, at: stmts.length - 1, error: c.error.error ?? 'the commit failed' }
      return { ok: true, returned }
    }
    try {
      const first = await attempt()
      if (first.ok || first.approve === undefined) return first
      const id = await askApproval(stmts.map((s) => ({ sql: s.sql, params: s.params })),
        { why: first.approve, summary: { rows: stmts.length } })
      if (!id) return { ok: false, at: 0, error: 'it needs approval on production, and none was given. Nothing was saved.' }
      return await attempt(id)
    } finally {
      finished()
    }
  }, [collectWithId, finished, askApproval])

  // runImport sends an import's INSERT statements in one transaction (a
  // savepoint inside the person's own), and rolls all of it back at the first
  // that fails. On production the whole import is asked for at once.
  const runImport: ImportRun = useCallback(async (stmts, progress) => {
    if (runningRef.current) return { ok: false, at: 0, error: 'another statement is running; wait for it to finish.' }
    const key = activeRef.current
    runningRef.current = { id: -1, tab: key }
    setRunning(runningRef.current)
    const track = (id: number) => { runningRef.current = { id, tab: key }; setRunning(runningRef.current) }
    const inTx = txOpen.current
    const mark = 'argus_import'
    const undo = async () => {
      await collectWithId(inTx ? `ROLLBACK TO SAVEPOINT ${mark}` : 'ROLLBACK', 1, track)
      if (inTx) await collectWithId(`RELEASE SAVEPOINT ${mark}`, 1, track)
    }
    const attempt = async (approval?: string): Promise<{ ok: true; rows: number } | { ok: false; at: number; error: string; approve?: string }> => {
      const b = await collectWithId(inTx ? `SAVEPOINT ${mark}` : 'BEGIN', 1, track)
      if (b.error) return { ok: false, at: 0, error: b.error.error ?? 'could not start a transaction' }
      let rows = 0
      for (let i = 0; i < stmts.length; i++) {
        const s = stmts[i]!
        const r = await collectWithId(s.sql, 1, track, s.params, approval)
        setHistory((h) => [{ sql: s.sql.length > 2000 ? `${s.sql.slice(0, 2000)}…` : s.sql, at: Date.now(), ok: !r.error }, ...h].slice(0, 100))
        if (r.error) {
          await undo()
          return { ok: false, at: i, error: `${r.error.error ?? 'Postgres refused it'}${r.error.code ? ` (${r.error.code})` : ''}`,
            approve: r.error.code === NEEDS_APPROVAL && !approval && i === 0 ? r.error.error ?? '' : undefined }
        }
        rows += Number(/^INSERT \d+ (\d+)/.exec(r.tag ?? '')?.[1] ?? 0)
        progress(s.last - 1)
      }
      const c = await collectWithId(inTx ? `RELEASE SAVEPOINT ${mark}` : 'COMMIT', 1, track)
      if (c.error) return { ok: false, at: stmts.length - 1, error: c.error.error ?? 'the commit failed' }
      return { ok: true, rows }
    }
    try {
      const first = await attempt()
      if (first.ok || first.approve === undefined) return first
      const id = await askApproval(stmts.map((s) => ({ sql: s.sql, params: s.params })),
        { why: first.approve, summary: { import: true, rows: stmts.reduce((n, s) => n + (s.last - s.first + 1), 0) } })
      if (!id) return { ok: false, at: 0, error: 'it needs approval on production, and none was given' }
      return await attempt(id)
    } finally {
      finished()
    }
  }, [collectWithId, finished, askApproval])

  startRef.current = (j: Job) => (j.kind === 'run' ? startRun(j) : j.kind === 'script' ? startScript(j) : startExplain(j))
  const enqueue = useCallback((j: Job) => {
    if (runningRef.current) {
      // One waiting job per tab: pressing Run again replaces it.
      waiting.current = [...waiting.current.filter((w) => w.tab !== j.tab), j]
      setWaitingTabs(waiting.current.map((w) => w.tab))
      return
    }
    startRef.current(j)
  }, [])

  const run = useCallback((text: string, key = activeRef.current, confirm?: string, at = 0) => {
    const stmt = text.trim()
    if (!stmt) return
    const t = tabs.find((x) => x.key === key)
    at += text.length - text.trimStart().length
    enqueue({ tab: key, kind: 'run', text: stmt, maxRows: t?.maxRows ?? 1000, confirm, bound: bindFor(stmt, key), at })
  }, [enqueue, tabs, bindFor])

  // The person's Run: a write that may touch many rows is counted first;
  // everything else goes straight to the agent, whose guard stops a DROP,
  // TRUNCATE or an UPDATE/DELETE without WHERE and answers why.
  const checkAt = useRef(0)
  // A script of several statements runs them in turn (startScript), each
  // checked and guarded on its own.
  const runChecked = useCallback((text: string, key = activeRef.current, at = 0) => {
    const parts = splitSQL(text)
    if (parts.length === 0) return
    if (parts.length > 1) {
      const t = tabs.find((x) => x.key === key)
      // ClickHouse has no foreign keys, so a set of TRUNCATEs needs no order.
      const bulk = dialect === 'clickhouse' ? null : truncateSet(parts.map((x) => x.sql), dialect)
      enqueue({ tab: key, kind: 'script', stmts: parts.map((x) => ({ sql: x.sql, at: at + x.from })), maxRows: t?.maxRows ?? 1000, bulk: bulk ?? undefined })
      return
    }
    const stmt = parts[0]!.sql
    at += parts[0]!.from
    if (!needsCheck(stmt)) {
      run(stmt, key, undefined, at)
      return
    }
    checkAt.current = at
    setWriteCheck({ kind: 'checking', sql: stmt, tab: key })
    void check(stmt, key).then((a) => {
      if (a.type === 'check' && a.check) {
        setWriteCheck((w) => (w?.sql === stmt ? { kind: 'checked', sql: stmt, tab: key, check: a.check! } : w))
        return
      }
      if (a.type === 'error' && /unknown operation/.test(a.error ?? '')) {
        // An agent from before checks: run as it always did, guard and all.
        setWriteCheck(null)
        run(stmt, key, undefined, at)
        return
      }
      setWriteCheck((w) => (w?.sql === stmt ? { kind: 'failed', sql: stmt, tab: key, error: a.error ?? 'the check failed', code: a.code } : w))
      if (a.type === 'error' && a.position) {
        const b = bindFor(stmt, key)
        setMarks((m) => ({ ...m, [key]: { from: pgErrorOffset(b.sql, a.position!, at, (o) => originalOffset(b, o)), message: a.error ?? 'Postgres refused this' } }))
      }
    })
  }, [check, run, bindFor, enqueue, tabs, dialect])

  // admin sends one administrative operation to the agent's helper. The
  // agent records a mutation (redacted) before running it and refuses the
  // whole thing below dba, whatever this console asked.
  const adminOnce = useCallback(<T,>(op: AdminOp, approval?: string) => new Promise<AdminResult<T> & { approve?: string }>((resolve) => {
    const id = nextId.current++
    pending.current.set(id, (a) => {
      pending.current.delete(id)
      if (a.type === 'admin') resolve({ data: a.admin as T, tag: a.tag, ms: a.ms })
      else resolve({ error: { error: a.error, code: a.code, detail: a.detail, hint: a.hint }, approve: a.approve })
    })
    if (!send({ id, op: 'admin', admin: op, approval })) {
      pending.current.delete(id)
      resolve({ error: { error: 'the session ended' } })
    }
  }), [send])
  // An operation that waits for approval (a network change) is asked for
  // with the text the control plane names, and sent again under it.
  const admin = useCallback(async <T,>(op: AdminOp) => {
    const r = await adminOnce<T>(op)
    if (r.error?.code !== NEEDS_APPROVAL || !r.approve) return r
    const id = await askApproval([{ sql: r.approve }], { why: r.error.error, noCheck: true })
    return id ? adminOnce<T>(op, id) : r
  }, [adminOnce, askApproval]) as Admin

  const cancel = useCallback(() => {
    const r = runningRef.current
    // A script stops before its next statement, as well as this one.
    if (r) scriptStop.current.add(r.tab)
    if (r && r.id > 0) send({ id: r.id, op: 'cancel' })
    // What was waiting for this tab goes too.
    waiting.current = waiting.current.filter((w) => w.tab !== activeRef.current)
    setWaitingTabs(waiting.current.map((w) => w.tab))
  }, [send])

  const editorRef = useRef<SqlEditorHandle | null>(null)

  // Autocomplete. The catalogue is asked for once per session; an agent too
  // old to answer it leaves keywords and built-in functions, which need none.
  const [catalog, setCatalog] = useState<SQLCatalog | null>(null)
  useEffect(() => { void schema('completion').then((o) => setCatalog(catalogFrom(o))) }, [schema])
  // Columns by `schema.table`, loaded when a statement names the table.
  // Bounded: the keys come from the catalogue, but a long session can name
  // a great many tables.
  const columns = useRef(new Map<string, SQLColumn[] | 'loading'>())
  const [columnsVersion, setColumnsVersion] = useState(0)
  const columnsOf = useCallback((sch: string, name: string) => {
    const c = columns.current.get(`${sch}.${name}`)
    return c === 'loading' ? undefined : c
  }, [])
  const loadColumns = useCallback((sch: string, name: string) => {
    const key = `${sch}.${name}`
    if (columns.current.has(key)) return
    if (columns.current.size >= 500) columns.current.delete(columns.current.keys().next().value!)
    columns.current.set(key, 'loading')
    void schema('columns', sch, name).then((objs) => {
      columns.current.set(key, objs.filter((o) => !o.detail?.includes('hidden'))
        .map((o) => ({ name: o.name, type: (o.detail ?? '').split(' · ')[0]!.replace(/ not null$/, '') })))
      setColumnsVersion((v) => v + 1)
    })
  }, [schema])
  const completeHere = useCallback((text: string, cursor: number, explicit: boolean) => {
    const c = completeSQL(text, cursor, catalog, columnsOf, explicit)
    for (const n of c?.needs ?? []) loadColumns(n.schema, n.name)
    return c
  }, [catalog, columnsOf, loadColumns])
  const selectionAt = useCallback(() => editorRef.current?.selection() ?? { text: sql, from: 0 }, [sql])
  const selectionOrAll = useCallback(() => selectionAt().text, [selectionAt])
  const runSelectionOrAll = useCallback(() => {
    const s = selectionAt()
    runChecked(s.text, activeRef.current, s.from)
  }, [runChecked, selectionAt])
  const explain = useCallback((mode: PlanRun['mode']) => {
    const text = selectionOrAll().trim()
    if (!text) return
    if (!explainable(text)) {
      setPlans((p) => ({ ...p, [activeRef.current]: { mode, plan: null, running: false,
        error: 'EXPLAIN takes a SELECT, INSERT, UPDATE, DELETE, MERGE, VALUES or EXECUTE. Select just that statement and try again.' } }))
      setShown((v) => ({ ...v, [activeRef.current]: 'plan' }))
      return
    }
    enqueue({ tab: activeRef.current, kind: 'explain', text, mode, bound: bindFor(text, activeRef.current) })
  }, [enqueue, selectionOrAll, bindFor])

  const insert = (text: string) => { editorRef.current?.insert(text) }

  // Format lays the statement out; the formatter loads the first time.
  const format = useCallback(() => {
    const s = selectionAt()
    if (!s.text.trim()) return
    void import('sql-formatter').then(({ format: fmt }) => {
      try {
        editorRef.current?.replaceSelectionOrAll(fmt(s.text, { language: dialect === 'mysql' ? 'mysql' : dialect === 'mssql' ? 'transactsql' : dialect === 'clickhouse' ? 'clickhouse' : 'postgresql', keywordCase: 'preserve', paramTypes: { named: [':'], positional: true, numbered: ['$'] } }))
      } catch (e) {
        notifyWarn('Format could not read this statement', e instanceof Error ? (e.message.split('\n')[0] ?? '') : String(e))
      }
    })
  }, [selectionAt])

  const exportCsv = () => {
    const r = result
    if (!r || r.rows.length === 0) return
    const esc = (c: Cell) => {
      if (c === null) return ''
      // A cell that starts like a formula is quoted so a spreadsheet shows
      // it rather than runs it.
      const safe = /^[=+\-@\t\r]/.test(c) ? `'${c}` : c
      return /[",\n\r]/.test(safe) ? `"${safe.replace(/"/g, '""')}"` : safe
    }
    const lines = [r.cols.map((c) => esc(c.name)).join(',')]
    for (const row of r.rows) lines.push(row.map(esc).join(','))
    const blob = new Blob([lines.join('\n')], { type: 'text/csv' })
    const a = document.createElement('a')
    a.href = URL.createObjectURL(blob)
    a.download = `${database.dbname}-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-')}.csv`
    a.click()
    URL.revokeObjectURL(a.href)
  }

  /* Tabs */
  const openTab = useCallback((init?: Partial<QueryTab>) => {
    const ts = tabsRef.current
    if (ts.length >= MAX_TABS) {
      notifyWarn('Too many tabs', `Close one first; a database keeps up to ${MAX_TABS}.`)
      return ''
    }
    const t = { ...blankTab(ts, init?.sql ?? '', init?.name), ...init, key: newKey() }
    tabsRef.current = [...ts, t]
    setTabs(tabsRef.current)
    setActive(t.key)
    activeRef.current = t.key
    return t.key
  }, [])
  const closeTab = (key: string) => {
    if (running?.tab === key) return
    waiting.current = waiting.current.filter((w) => w.tab !== key)
    setWaitingTabs(waiting.current.map((w) => w.tab))
    setResults(({ [key]: _r, ...rest }) => rest)
    setScripts(({ [key]: _s, ...rest }) => rest)
    setPlans(({ [key]: _p, ...rest }) => rest)
    setTabs((ts) => {
      const i = ts.findIndex((t) => t.key === key)
      const left = ts.filter((t) => t.key !== key)
      const next = left.length ? left : [blankTab([])]
      if (key === activeRef.current) setActive(next[Math.max(0, Math.min(i, next.length - 1))]!.key)
      return next
    })
  }
  const openSaved = (q: SavedQuery) => {
    const had = tabs.find((t) => t.savedId && t.savedId === q.id)
    if (had) setActive(had.key)
    else openTab({ name: q.name, named: true, sql: q.sql, savedId: q.mine ? q.id : undefined, savedSql: q.mine ? q.sql : undefined })
    setPanel('query')
    setView('query')
    if (narrow) tree.close()
  }

  /* Editor height: dragged, double-click resets, kept in this browser. */
  const defaultH = narrow ? DEFAULT_H.narrow : DEFAULT_H.wide
  const [editorH, setEditorH] = useState(() => loadEditorHeight(defaultH))
  const area = useRef<HTMLDivElement | null>(null)
  const dragH = useRef<{ y: number; h: number } | null>(null)
  const [dragging, setDragging] = useState(false)
  const onGripDown = (e: React.PointerEvent) => {
    e.preventDefault()
    ;(e.currentTarget as Element).setPointerCapture(e.pointerId)
    dragH.current = { y: e.clientY, h: editorH }
    setDragging(true)
  }
  const onGripMove = (e: React.PointerEvent) => {
    const d = dragH.current
    if (!d) return
    const room = narrow ? window.innerHeight - 220 : (area.current?.clientHeight ?? 600) - 180
    setEditorH(Math.round(Math.max(80, Math.min(Math.max(120, room), d.h + e.clientY - d.y))))
  }
  const onGripUp = () => {
    if (!dragH.current) return
    dragH.current = null
    setDragging(false)
    saveEditorHeight(editorH)
  }
  const onGripKey = (e: React.KeyboardEvent) => {
    if (e.key === 'ArrowUp' || e.key === 'ArrowDown') {
      e.preventDefault()
      const h = Math.max(80, editorH + (e.key === 'ArrowUp' ? -20 : 20))
      setEditorH(h)
      saveEditorHeight(h)
    }
  }

  const [schemaNames, setSchemaNames] = useState<string[] | null>(null)
  useEffect(() => {
    if (view === 'diagram' && schemaNames === null) void schema('schemas').then((o) => setSchemaNames(o.map((s) => s.name)))
  }, [view, schemaNames, schema])

  const level = ready?.level ?? access.level

  // The tree's generators: what they write opens in a new tab, to be read and
  // run there. The catalogue is read as the person's role, like anything else.
  const [designer, setDesigner] = useState<Design | null>(null)
  const [designSchemas, setDesignSchemas] = useState<SchemaOwner[] | undefined>(undefined)
  const [changingOwner, setChangingOwner] = useState<OwnerTarget | null>(null)
  const [newSchema, setNewSchema] = useState(false)
  const [importing, setImporting] = useState<EditTarget | null>(null)
  const [building, setBuilding] = useState<{ start?: { schema: string; name: string } } | null>(null)
  const genAct = useCallback(async (a: GenAction) => {
    if (narrow) tree.close()
    const show = (text: string, name: string) => {
      if (openTab({ sql: text, name })) { setPanel('query'); setView('query') }
    }
    if (a.what === 'new-schema') { setNewSchema(true); return }
    if (a.what === 'indexes') { showIndexes({ table: `${a.schema}.${a.name}` }); return }
    if (a.what === 'owner') { setChangingOwner({ kind: a.kind, schema: a.schema, name: a.name, owner: a.owner }); return }
    if (a.what === 'new-table') {
      // Which schemas it may go in, and who owns each: the designer offers
      // the schema's owner as the new table's at DBA.
      const r = await collect(SCHEMA_OWNERS_SQL, 2000)
      const schemas = r.error ? undefined : parseSchemaOwners(r.rows)
      const schema = a.schema ?? schemas?.[0]?.schema ?? 'public'
      setDesignSchemas(schemas)
      setDesigner({ schema, name: 'new_table', columns: [{ ...blankColumn(1), name: 'id', type: 'bigint', default: 'GENERATED ALWAYS AS IDENTITY', pk: true, notNull: true }] })
      return
    }
    if (a.what === 'build') { setBuilding({ start: { schema: a.schema, name: a.name } }); return }
    const q = qualify(a.schema, a.name)
    if (a.what === 'ddl') {
      const dq = ddlQuery(a.kind, a.schema, a.name)
      if (!dq) return
      const r = await collect(dq.sql, 1, dq.params)
      if (r.error || !r.rows[0]?.[0]) {
        notifyWarn('No DDL', r.error?.error ?? `Postgres has nothing to show for ${q}.`)
        return
      }
      show(r.rows[0][0], `${a.name} DDL`)
      return
    }
    if (a.what === 'design') {
      const r = await collect(DESIGN_SQL, 2000, [q])
      if (r.error) { notifyWarn('Cannot read the table', r.error.error ?? 'Postgres refused it'); return }
      setDesignSchemas(undefined)
      setDesigner(parseDesign(a.schema, a.name, r.rows))
      return
    }
    const r = await collect(TARGET_BY_NAME_SQL, 2000, [q])
    const t = r.error ? null : parseTarget(0, r.rows)
    if (!t) { notifyWarn('Cannot read the table', r.error?.error ?? `${q} has no columns you may see.`); return }
    if (a.what === 'import') { setImporting(t); return }
    show(tableTemplate(t, a.what), `${a.what} ${a.name}`)
  }, [collect, openTab, narrow, tree, showIndexes])
  const ownerRole = (level === 'owner' || level === 'dba') ? ready?.levels?.owner : undefined
  const dba = level === 'dba'
  const gen: GenContext = useMemo(() => ({ act: (a) => void genAct(a), canWrite: Boolean(level) && level !== 'read', ownerRole, dba }), [genAct, level, ownerRole, dba])
  // Change owner… and a new table made as its schema's owner both go to
  // Argus as a pg.as_owner run, approved like one asked for from a refusal.
  const asOwner = useAsOwner(database.id)
  const levelRole = level ? ready?.levels?.[level] : undefined

  const bar = (
    <SQLDialect.Provider value={dialect}><GenerateContext.Provider value={notPg ? null : gen}><LeftBar
      database={database}
      schema={schema}
      onPick={(q) => { setView('query'); insert(q); if (narrow) tree.close() }}
      onRun={(q) => { setSql(q); setPanel('query'); setView('query'); run(q); if (narrow) tree.close() }}
      history={history}
      onOpenSaved={openSaved}
      orgAdmin={Boolean(orgAdmin)}
    /></GenerateContext.Provider></SQLDialect.Provider>
  )
  const adminProps = {
    collect, admin, level, levels: ready?.levels ?? {}, self: ready?.role ?? '', narrow,
    onAskForAccess, onShowIndexes: showIndexes, runSteps, writesNeedApproval: writesNeedApproval(database),
    onOpenSql: (text: string, name: string) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } },
  }
  const busyElsewhere = running !== null && running.tab !== tab.key
  const waitingHere = waitingTabs.includes(tab.key)
  const runningHere = running?.tab === tab.key
  const runningName = running ? tabs.find((t) => t.key === running.tab)?.name ?? 'another tab' : ''
  const dirty = Boolean(tab.savedId) && tab.sql !== tab.savedSql
  const canRun = status === 'ready' && Boolean(sql.trim()) && !runningHere

  const tabStrip = (
    <Group gap={2} px={narrow ? 6 : 'sm'} pt={6} wrap="nowrap" align="flex-end"
      style={{ borderBottom: '1px solid var(--color-line)', background: 'var(--color-void)', overflowX: 'auto', scrollbarWidth: 'none' }}
      role="tablist" aria-label="Query tabs">
      {tabs.map((t) => {
        const on = t.key === tab.key
        const r = results[t.key]
        const p = plans[t.key]
        const isRunning = running?.tab === t.key
        const failed = !isRunning && (Boolean(r?.error) || Boolean(p?.error))
        const changed = Boolean(t.savedId) && t.sql !== t.savedSql
        return (
          <Group key={t.key} gap={6} wrap="nowrap" role="tab" aria-selected={on} tabIndex={0}
            onClick={() => setActive(t.key)} onKeyDown={(e) => { if (e.key === 'Enter') setActive(t.key) }}
            onDoubleClick={() => setRenaming(t.key)}
            px={narrow ? 9 : 12} py={7}
            style={{ flexShrink: 0, maxWidth: narrow ? 160 : 230, cursor: 'pointer', borderRadius: '7px 7px 0 0',
              border: '1px solid', borderColor: on ? 'var(--color-line)' : 'transparent', borderBottom: 0,
              marginBottom: on ? -1 : 0, background: on ? 'var(--color-surface)' : undefined }}>
            {isRunning && <Box w={8} h={8} style={{ borderRadius: 4, background: 'var(--color-brand)', boxShadow: '0 0 0 3px var(--mantine-color-azure-light)', flexShrink: 0 }} aria-label="running" />}
            {!isRunning && waitingTabs.includes(t.key) && <Loader size={10} />}
            {failed && <Box w={8} h={8} style={{ borderRadius: 4, background: 'var(--mantine-color-rose-6)', flexShrink: 0 }} aria-label="failed" />}
            {renaming === t.key ? (
              <TextInput size="xs" autoFocus defaultValue={t.name} w={140} onClick={(e) => e.stopPropagation()}
                onBlur={(e) => { const v = e.currentTarget.value.trim(); if (v) patchTab(t.key, (x) => ({ ...x, name: v.slice(0, 60), named: true })); setRenaming(null) }}
                onKeyDown={(e) => { if (e.key === 'Enter') e.currentTarget.blur(); if (e.key === 'Escape') setRenaming(null) }}
                aria-label="Tab name" />
            ) : (
              <Text size={FS.meta} fw={on ? 500 : 400} c={on ? undefined : 'dimmed'} style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                title={narrow ? t.name : `${t.name} · double-click to rename`}>
                {t.name}{changed ? ' ●' : ''}
              </Text>
            )}
            {!narrow && r?.done && !isRunning && (
              <Badge size="xs" variant="light" color="slate" radius="xl" style={{ flexShrink: 0 }}>{r.rows.length.toLocaleString()}</Badge>
            )}
            {(on || !narrow) && tabs.length > 1 && (
              <CloseButton size="xs" aria-label={`Close ${t.name}`} disabled={isRunning}
                onClick={(e) => { e.stopPropagation(); closeTab(t.key) }} />
            )}
          </Group>
        )
      })}
      <Tooltip label={tabs.length >= MAX_TABS ? `Up to ${MAX_TABS} tabs` : 'New tab'} withArrow>
        <UnstyledButton onClick={() => openTab()} px={10} py={7} disabled={tabs.length >= MAX_TABS}
          style={{ flexShrink: 0, color: INK.brand, fontWeight: 600, fontSize: 13, position: narrow ? 'sticky' : undefined, right: 0,
            background: narrow ? 'var(--color-void)' : undefined, marginLeft: narrow ? 'auto' : undefined }}
          aria-label="New tab">
          {narrow ? '+' : '+ New tab'}
        </UnstyledButton>
      </Tooltip>
    </Group>
  )

  const rowLimit = (
    <select value={tab.maxRows} onChange={(e) => { const n = Number(e.currentTarget.value); patchTab(tab.key, (t) => ({ ...t, maxRows: n })) }}
      style={{ fontSize: 12, padding: '2px 6px', borderRadius: 6, border: '1px solid var(--color-line)', background: 'var(--color-surface)', color: 'inherit' }}
      aria-label="Row limit">
      {[100, 1000, 10000, 100000].map((n) => <option key={n} value={n}>{n.toLocaleString()} rows</option>)}
    </select>
  )
  const xDialect = explainDialect(database.engine, ready?.version)
  const xModes = explainModes(xDialect, ready?.version)
  const explainMenu = (
    <Menu position="bottom-start" withinPortal width={280}>
      <Menu.Target>
        <Button size="xs" variant="default" rightSection={<IconChevronDown size={12} />} disabled={status !== 'ready' || !sql.trim() || runningHere}>
          Explain
        </Button>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Item onClick={() => explain('plan')}>
          <Text size={FS.meta} fw={600}>Explain</Text>
          <Text size={FS.micro} c="dimmed">Shows the plan. Runs nothing.</Text>
        </Menu.Item>
        {xModes.includes('analyze') && (
          <Menu.Item onClick={() => explain('analyze')}>
            <Text size={FS.meta} fw={600}>Explain analyze</Text>
            <Text size={FS.micro} c="dimmed">{xDialect === 'mssql' ? 'Runs it to count the rows each step read. ' : 'Runs it to time each step. '}A statement that writes is rolled back.</Text>
          </Menu.Item>
        )}
        {xModes.includes('buffers') && (
          <Menu.Item onClick={() => explain('buffers')}>
            <Text size={FS.meta} fw={600}>Explain analyze, buffers</Text>
            <Text size={FS.micro} c="dimmed">Also shows cache hits and disk reads.</Text>
          </Menu.Item>
        )}
      </Menu.Dropdown>
    </Menu>
  )
  const names = useMemo(() => paramNames(sql), [sql])
  const runLabel = runningHere ? 'Running…' : busyElsewhere ? (waitingHere ? `Waiting for ${runningName}` : `Run after ${runningName}`) : 'Run'

  const toolbar = (
    <Group gap="xs" px={narrow ? 'sm' : 'md'} py={SP.cozy} wrap={narrow ? 'nowrap' : 'wrap'} style={{ borderBottom: '1px solid var(--color-line)' }}>
      <Button size="xs" leftSection={runningHere ? <Loader size={12} color="white" /> : <IconPlayerPlay size={14} />} onClick={runSelectionOrAll}
        disabled={!canRun} style={narrow ? { flex: 1, minWidth: 0 } : undefined}
        styles={{ label: { overflow: 'hidden', textOverflow: 'ellipsis' } }}>
        {runLabel}
      </Button>
      {explainMenu}
      {narrow ? (
        <>
          <ActionIcon size={30} variant="default" onClick={() => setSaving(true)} disabled={!sql.trim()} aria-label="Save query">
            <IconStar size={14} />
          </ActionIcon>
          <Menu position="bottom-end" withinPortal>
            <Menu.Target>
              <ActionIcon size={30} variant="default" aria-label="More"><IconDots size={14} /></ActionIcon>
            </Menu.Target>
            <Menu.Dropdown>
              <Menu.Item leftSection={<IconPlayerStop size={14} />} onClick={cancel} disabled={!runningHere && !waitingHere}>Cancel</Menu.Item>
              <Menu.Item leftSection={<IconIndentIncrease size={14} />} onClick={format} disabled={!sql.trim()}>Format</Menu.Item>
              <Menu.Item leftSection={<IconAdjustmentsHorizontal size={14} />} onClick={() => setBuilding({})}>Build a query</Menu.Item>
              <Menu.Item leftSection={<IconDownload size={14} />} onClick={exportCsv} disabled={!result || result.rows.length === 0}>Export CSV</Menu.Item>
              <Menu.Divider />
              <Box px="sm" py={6}><Group gap={6}><Text size={FS.micro} c="dimmed">Show up to</Text>{rowLimit}</Group></Box>
            </Menu.Dropdown>
          </Menu>
        </>
      ) : (
        <>
          <Box w={1} h={20} mx={2} style={{ background: 'var(--color-line)' }} />
          <Tooltip label={dirty ? 'Save changes to the saved query (⌘/Ctrl+S)' : 'Save the query (⌘/Ctrl+S)'} withinPortal>
            <ActionIcon size={30} variant={dirty ? 'light' : 'subtle'} color={dirty ? 'azure' : 'slate'} onClick={() => setSaving(true)} disabled={!sql.trim()}
              aria-label={dirty ? 'Save changes' : 'Save'}>
              <IconStar size={15} />
            </ActionIcon>
          </Tooltip>
          <Tooltip label="Format (Shift+Alt+F)" withinPortal>
            <ActionIcon size={30} variant="subtle" color="slate" onClick={format} disabled={!sql.trim()} aria-label="Format">
              <IconIndentIncrease size={15} />
            </ActionIcon>
          </Tooltip>
          <Tooltip label="Build a query by picking tables and columns" withinPortal>
            <ActionIcon size={30} variant="subtle" color="slate" onClick={() => setBuilding({})} aria-label="Build">
              <IconAdjustmentsHorizontal size={15} />
            </ActionIcon>
          </Tooltip>
          <Tooltip label="Cancel the running statement" withinPortal>
            <ActionIcon size={30} variant="subtle" color="slate" onClick={cancel} disabled={!runningHere && !waitingHere} aria-label="Cancel">
              <IconPlayerStop size={15} />
            </ActionIcon>
          </Tooltip>
          <Box w={1} h={20} mx={2} style={{ background: 'var(--color-line)' }} />
          <Group gap={4} wrap="nowrap">
            <Text size={FS.micro} c="dimmed">Show up to</Text>
            {rowLimit}
          </Group>
          {busyElsewhere && (
            <Group gap={6} wrap="nowrap">
              <Loader size={12} />
              <Text size={FS.micro} c={INK.brand}>{runningName} is running</Text>
            </Group>
          )}
          <Button size="xs" variant="subtle" ml="auto" leftSection={<IconDownload size={14} />} onClick={exportCsv}
            disabled={!result || result.rows.length === 0}>
            Export CSV
          </Button>
        </>
      )}
    </Group>
  )

  const grip = (
    <Box role="separator" aria-orientation="horizontal" aria-label="Resize the editor" tabIndex={0}
      onPointerDown={onGripDown} onPointerMove={onGripMove} onPointerUp={onGripUp} onPointerCancel={onGripUp}
      onDoubleClick={() => { setEditorH(defaultH); saveEditorHeight(null) }} onKeyDown={onGripKey}
      title="Drag to resize · double-click to reset"
      style={{ height: narrow ? 16 : 9, flexShrink: 0, cursor: 'row-resize', touchAction: 'none', display: 'flex', alignItems: 'center', justifyContent: 'center',
        background: dragging ? 'var(--mantine-color-azure-light)' : 'var(--color-void)', borderBottom: '1px solid var(--color-line)' }}>
      <Box w={36} h={3} style={{ borderRadius: 2, background: dragging ? 'var(--color-brand)' : 'var(--mantine-color-dimmed)', opacity: dragging ? 1 : 0.6 }} />
    </Box>
  )

  const resultTabs = plan && (
    <Group gap="md" px={narrow ? 'sm' : 'md'} wrap="nowrap" style={{ borderBottom: '1px solid var(--color-line)' }}>
      {(['results', 'plan', 'raw'] as const).map((v) => (
        <UnstyledButton key={v} onClick={() => setShown((s) => ({ ...s, [tab.key]: v }))} py={8}
          style={{ borderBottom: resultView === v ? '2px solid var(--color-brand)' : '2px solid transparent', marginBottom: -1 }}>
          <Text size={FS.meta} fw={resultView === v ? 600 : 400} c={resultView === v ? undefined : 'dimmed'}>
            {v === 'results' ? 'Results' : v === 'plan' ? 'Plan' : 'Raw'}
          </Text>
        </UnstyledButton>
      ))}
      <Text size={FS.micro} c="dimmed" ml="auto" style={{ whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' }}>
        {plan.running ? 'Asking for the plan…' : planSummary(plan)}
      </Text>
    </Group>
  )

  // The list of databases already carries each one's newest backup, so the
  // rail can show its age without asking the server anything new.
  const { data: all } = useQuery({ ...databasesQuery(), staleTime: 60_000 })
  // The rail's counts: a few cheap reads when the session opens and each time
  // the person changes section. A count that fails (no right to read it) is
  // simply not shown.
  const [counts, setCounts] = useState<RailCounts>({})
  const railKeyForCounts = view === 'diagram' ? 'diagram' : panel
  useEffect(() => {
    if (status !== 'ready') return
    let live = true
    void (async () => {
      const next: RailCounts = {}
      for (const c of railCountQueries(dialect, level)) {
        const r = await collectWithId(c.sql, 1)
        if (r.error || !r.rows[0]) continue
        const v = c.read(r.rows[0])
        if (v) next[c.key] = v
      }
      if (live) setCounts(next)
    })()
    return () => { live = false }
  }, [status, dialect, level, railKeyForCounts, collectWithId])
  const { data: cdc } = useQuery({ ...databaseCDCQuery(database.id, dialect === 'postgres' || dialect === 'mssql' || dialect === 'mysql'), refetchInterval: 300_000 })
  const railItems = withCounts(withCDCCount(withBackupAge(railFor(dialect), all?.lastBackups?.[database.id]), cdc), counts)
  const railKey = view === 'diagram' ? 'diagram' : panel
  const onWork = railKey === 'query' || railKey === 'diagram'
  const [railOpen, toggleRail] = useRailFold(onWork)
  // The frame fills the window below wherever it starts. A fixed allowance for
  // the bar above it was 20px too much, which left a strip under the page that
  // the folded rail's icons spilled into.
  const frame = useRef<HTMLDivElement>(null)
  const frameHeight = useFrameHeight(frame, Boolean(narrow), 'calc(100dvh - var(--app-shell-header-offset, 60px) - 45px)')
  const pick = (key: string) => {
    setIxFocus(null)
    if (key === 'diagram') { setView('diagram'); setPanel('query'); return }
    setView('query')
    setPanel(key as Panel)
  }
  const where = database.hostname
  const detail = [ready?.version ? engineVersion(database.engine, ready.version) : '', ready?.via === 'pgbouncer' ? 'via PgBouncer' : ''].filter(Boolean).join(' · ')

  return (
    <Box ref={frame} style={{ display: 'flex', flexDirection: 'column', minHeight: 480, height: frameHeight }}>
      <DatabaseHeader database={database} narrow={Boolean(narrow)} level={level} status={status} where={where} detail={detail || undefined}
        canAsk={Boolean((access.approvable || onAskForAccess) && level === 'read')} onAskForAccess={onAskForAccess}
        settings={orgAdmin}
        left={narrow && railKey === 'query' ? (
          <ActionIcon variant="subtle" onClick={tree.open} aria-label="Open the object tree"><IconMenu2 size={18} /></ActionIcon>
        ) : undefined} />
      {narrow && <RailPicker items={railItems} active={railKey} level={level} onPick={pick} />}
      <Box style={{ display: 'flex', flex: 1, minHeight: 0 }}>
      {narrow ? (
        <Drawer opened={treeOpen} onClose={tree.close} size="85%" padding="xs" title={database.dbname}>
          {bar}
        </Drawer>
      ) : (
        <>
          <DatabaseRail items={railItems} active={railKey} level={level} open={railOpen} onPick={pick} onToggle={toggleRail}
            footer={orgAdmin ? <RailSettingsLink dbId={database.id} /> : undefined} />
          {railKey === 'query' && (
            <Box w={296} style={{ flexShrink: 0, borderRight: '1px solid var(--color-line)', overflow: 'hidden', background: 'var(--color-surface)' }}>
              <ScrollArea h="100%" type="auto" scrollbarSize={6} offsetScrollbars="y">{bar}</ScrollArea>
            </Box>
          )}
        </>
      )}

      <Box ref={area} style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
        {writesNeedApproval(database) && <ChangesWaitingBanner database={database} me={me?.email} />}
        {fatal && (
          <Box px="md" py={SP.cozy} style={{ background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.meta}>{fatal}</Text>
            {isFullRefusal(fatal) && (
              <Text size={FS.meta} mt={4}>
                This is not pg_hba.conf: the server has no connections left. Someone with DBA access to {database.dbname} can open it now,
                for Connections only, and end what holds them.
                {onAskForAccess && <> <Anchor component="button" size={FS.meta} onClick={onAskForAccess}>Ask for DBA access</Anchor></>}
              </Text>
            )}
          </Box>
        )}
        {ready?.full && panel !== 'connections' && (
          <Box px="md" py={SP.cozy} style={{ background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.meta}>
              Postgres has no connections left, so this session opened for Connections only.{' '}
              <Anchor component="button" size={FS.meta} onClick={() => { setView('query'); setPanel('connections') }}>Open Connections</Anchor>
            </Text>
          </Box>
        )}

        {view === 'diagram' && dialect !== 'clickhouse' && (
          <Box style={{ flex: 1, minHeight: narrow ? 0 : 0 }}>
            {schemaNames === null ? <Loader size={14} m="md" /> : (
              <SchemaDiagram dialect={dialect} databaseId={database.id} schemas={schemaNames} collect={collect} narrow={narrow}
                onQuery={(text, name) => { const k = openTab({ sql: text, name, named: true }); setView('query'); if (k) run(text, k) }}
                onShowIndexes={showIndexes} />
            )}
          </Box>
        )}
        {view === 'query' && panel === 'activity' && dialect === 'postgres' && <ActivityPanel {...adminProps} />}
        {view === 'query' && panel === 'activity' && dialect === 'mysql' && <MySQLActivityPanel {...adminProps} />}
        {view === 'query' && panel === 'performance' && dialect === 'postgres' && (
          <PerformancePanel {...adminProps} database={database.dbname} viaPooler={ready?.via === 'pgbouncer'}
            onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }}
            onRunMaint={level === 'dba' ? (seed) => { setMaintSeed(seed); setPanel('maintenance') } : undefined} />
        )}
        {view === 'query' && panel === 'maintenance' && (dialect === 'postgres' || dialect === 'mssql' || dialect === 'mysql' || dialect === 'clickhouse') && (
          <MaintenancePanel database={database} level={level || undefined} narrow={narrow} seed={maintSeed} onSeedUsed={() => setMaintSeed(null)} />
        )}
        {view === 'query' && panel === 'pitr' && dialect === 'postgres' && <PITRPanel {...adminProps} pgPort={database.port} />}
        {view === 'query' && panel === 'cluster' && (dialect === 'postgres' || dialect === 'mysql' || dialect === 'mssql') && <ClusterPanel {...adminProps} database={database} />}
        {view === 'query' && panel === 'connections' && dialect === 'postgres' && (
          <ConnectionsPanel {...adminProps} fullSession={ready?.full} />
        )}
        {view === 'query' && panel === 'pooling' && dialect === 'postgres' && (
          <PoolingPanel {...adminProps} hostname={database.hostname} database={database.dbname} pgPort={database.port}
            poolerPort={database.poolerPort} assetId={database.assetId} />
        )}
        {view === 'query' && panel === 'tuning' && dialect === 'mysql' && (
          <MySQLTuningPanel {...adminProps} assetId={database.assetId}
            onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />
        )}
        {view === 'query' && panel === 'tuning' && dialect === 'mssql' && (level === 'dba'
          ? <MSSQLTuningPanel {...adminProps} assetId={database.assetId}
            onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />
          : <NeedsDBA what="Tuning" onAskForAccess={onAskForAccess} />)}
        {view === 'query' && panel === 'tuning' && dialect === 'postgres' && (
          <TuningPanel {...adminProps} assetId={database.assetId} />
        )}
        {view === 'query' && panel === 'performance' && dialect === 'mysql' && (
          <MySQLPerformancePanel {...adminProps} database={database.dbname}
            onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />
        )}
        {view === 'query' && panel === 'performance' && dialect === 'clickhouse' && (
          <ClickHousePerformancePanel {...adminProps} database={database.dbname}
            onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />
        )}
        {view === 'query' && panel === 'indexes' && (dialect === 'postgres' || dialect === 'mysql') && (
          <SqlIndexes {...adminProps} engine={dialect === 'mysql' ? 'mysql' : 'postgres'} focus={ixFocus} database={database} />
        )}
        {view === 'query' && panel === 'partitions' && <SqlPartitions {...adminProps} engine={dialect} statementLimitS={database.policy?.statementTimeoutS} />}
        {view === 'query' && dialect === 'mssql' && panel in MSSQL_PANELS && (() => {
          const P = MSSQL_PANELS[panel as keyof typeof MSSQL_PANELS]
          if (level === 'dba' && panel === 'indexes') {
            const I = MSSQL_PANELS.indexes
            return <Suspense fallback={<Loader size={16} m="md" />}><I {...adminProps} focus={ixFocus} /></Suspense>
          }
          return level === 'dba'
            ? <Suspense fallback={<Loader size={16} m="md" />}><P {...adminProps} /></Suspense>
            : <NeedsDBA what={MSSQL_MANAGE.find((m) => m.key === panel)!.label} onAskForAccess={onAskForAccess} />
        })()}
        {view === 'query' && panel === 'roles' && dialect === 'mssql' && (level === 'dba'
          ? <Suspense fallback={<Loader size={16} m="md" />}><MSSQLAccess {...adminProps} /></Suspense>
          : <NeedsDBA what="Logins & access" onAskForAccess={onAskForAccess} />)}
        {view === 'query' && panel === 'roles' && dialect === 'mysql' && <MySQLAccess {...adminProps} />}
        {view === 'query' && panel === 'roles' && dialect === 'postgres' && (level === 'dba' ? <RolesManager {...adminProps} /> : <RolesPanel {...adminProps} />)}
        {view === 'query' && panel === 'extensions' && <ExtensionsPanel {...adminProps} />}
        {view === 'query' && panel === 'cdc' && dialect === 'postgres' && <CDCPanel {...adminProps} database={database} initialSlot={cdcSlot} />}
        {view === 'query' && panel === 'cdc' && dialect === 'mssql' && <MSSQLCDCPanel {...adminProps} database={database} />}
        {view === 'query' && panel === 'cdc' && dialect === 'mysql' && <MySQLCDCPanel {...adminProps} database={database} />}
        {view === 'query' && panel === 'replication' && dialect === 'mysql' && <MySQLReplicationPanel {...adminProps} />}
        {view === 'query' && panel === 'integrity' && dialect === 'mysql' && <MySQLIntegrityPanel {...adminProps} />}
        {view === 'query' && panel === 'events' && dialect === 'mysql' && <MySQLEventsPanel {...adminProps} />}
        {view === 'query' && panel === 'replication' && dialect === 'postgres' && <ReplicationPanel {...adminProps} database={database}
          onOpenSlot={dialect === 'postgres' ? (name) => { setCdcSlot(name); setPanel('cdc') } : undefined}
          onOpenSql={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />}
        {view === 'query' && panel === 'network' && dialect !== 'clickhouse' && <NetworkPanel {...adminProps} assetId={database.assetId} engine={dialect} />}
        {view === 'query' && panel === 'hba' && dialect === 'postgres' && <HBAPanel {...adminProps} />}
        {view === 'query' && panel === 'trash' && <TrashPanel collect={collect} level={level} narrow={narrow} />}
        {view === 'query' && panel === 'changes' && <ChangesPanel databaseId={database.id} narrow={Boolean(narrow)} />}
        {view === 'query' && panel === 'backups' && <BackupsPanel database={database} level={level} narrow={narrow} admin={Boolean(orgAdmin)} />}
        {view === 'query' && panel === 'query' && <>
        {tabStrip}
        <Box style={{ flexShrink: 0 }}>
          <SqlEditor
            ref={editorRef}
            value={sql}
            onChange={setSql}
            complete={completeHere}
            refresh={columnsVersion}
            onRun={runSelectionOrAll}
            onSave={() => { if (tabsRef.current.find((x) => x.key === activeRef.current)?.sql.trim()) setSaving(true) }}
            onFormat={format}
            error={marks[tab.key] ?? null}
            height={editorH}
            narrow={narrow}
            placeholder={narrow ? 'SELECT …' : 'SELECT … (⌘/Ctrl+Enter runs; select part of it to run only that; Ctrl+Space suggests; ⌘/Ctrl+F finds; Shift+Alt+F formats; :name adds a parameter)'}
          />
        </Box>
        <QueryParams names={names} values={tab.params ?? {}} narrow={narrow}
          onChange={(v) => patchTab(tab.key, (t) => ({ ...t, params: v }))} />
        {grip}
        {toolbar}

        <Box style={{ flex: 1, minHeight: narrow ? 320 : 0, display: 'flex', flexDirection: 'column' }}>
          {resultTabs}
          {plan && resultView !== 'results'
            ? <ExplainView run={plan} raw={resultView === 'raw'} narrow={narrow} engine={engineWord(xDialect)} />
            : <>
              {script && <ScriptSteps script={script} shownId={result?.id} narrow={narrow}
                onPick={(r) => setResults((prev) => ({ ...prev, [tab.key]: { ...r } }))} />}
              {result?.done?.trash && result.done.trash.length > 0 && (
                <TrashNotice key={result.id} items={result.done.trash} collect={collect} canRestore={level !== 'read'} busy={running !== null} />
              )}
              <ResultsGrid result={result} narrow={narrow} collect={collect}
                level={level} canAsk={Boolean(access.approvable || onAskForAccess)}
                admin={dialect === 'postgres' && level === 'dba' ? admin : undefined}
                databaseId={dialect === 'postgres' && level === 'dba' ? database.id : undefined}
                onAddToQuery={(text, params) => { const k = openTab({ sql: text, params }); if (k) setView('query') }}
                edit={level && level !== 'read' ? { allowed: true, busy: running !== null, inTransaction: txOpen.current, cut: result?.cut, save: saveEdits } : undefined}
                onRows={(rows) => setResults((prev) => {
                  const r = prev[tab.key]
                  return r ? { ...prev, [tab.key]: { ...r, rows } } : prev
                })} />
            </>}
        </Box>
        </>}
      </Box>
      </Box>
      {approvalDialog}
      {importing && <ImportData target={importing} narrow={Boolean(narrow)} onClose={() => setImporting(null)} run={runImport} />}
      {building && (
        <Suspense fallback={null}>
          {/* ClickHouse quotes and escapes as MySQL does: backticks, and a backslash in a string. */}
          <QueryBuilder collect={collect} dialect={dialect === 'clickhouse' ? 'mysql' : dialect} start={building.start} narrow={Boolean(narrow)} onClose={() => setBuilding(null)}
            onOpen={(text, name) => { setBuilding(null); if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />
        </Suspense>
      )}
      {designer && <TableDesigner start={designer} narrow={narrow} onClose={() => setDesigner(null)}
        schemas={designSchemas} levelRole={levelRole}
        onAskAsOwner={dba && !notPg ? async (text) => { const why = await asOwner.ask(text); if (!why) setDesigner(null); return why } : undefined}
        onOpen={(text, name) => { setDesigner(null); if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />}
      {changingOwner && <ChangeOwnerDialog target={changingOwner} collect={collect} onContinue={asOwner.ask} onClose={() => setChangingOwner(null)} />}
      {asOwner.dialog}
      {newSchema && ownerRole && <NewSchemaDialog ownerRole={ownerRole} onClose={() => setNewSchema(false)}
        onOpen={(text, name) => { if (openTab({ sql: text, name })) { setPanel('query'); setView('query') } }} />}
      <NoRoomDialog state={noRoom} label={database.label} needsApproval={writesNeedApproval(database)} databaseId={database.id} canBackup={level === 'owner' || level === 'dba'}
        onStop={() => { const s = noRoom; setNoRoom(null); if (s?.script) answerGate({ go: false }) }}
        onContinue={() => {
          const s = noRoom
          setNoRoom(null)
          if (!s) return
          if (s.script) answerGate({ go: true })
          else run(s.sql, s.tab, s.confirm + NO_COPY)
        }} />
      <BulkTruncateDialog state={bulk} db={database.dbname} label={database.label} engine={engineName} inTx={txOpen.current} needsApproval={writesNeedApproval(database)} databaseId={database.id} canBackup={level === 'owner' || level === 'dba'}
        onClose={() => { setBulk(null); answerGate({ go: false }) }}
        onRun={(text, confirm, bytes, script) => { setBulk(null); answerGate({ go: true, confirm, sql: text, bytes, stmts: script?.stmts, undo: script?.undo }) }} />
      <WriteCheckDialog state={writeCheck} label={database.label} step={gateStep} databaseId={database.id} canBackup={level === 'owner' || level === 'dba'}
        onClose={() => { setWriteCheck(null); answerGate({ go: false }) }}
        onBackups={() => { setWriteCheck(null); answerGate({ go: false }); setView('query'); setPanel('backups') }}
        onRun={(confirm) => {
          const w = writeCheck
          setWriteCheck(null)
          if (!answerGate({ go: true, confirm }) && w) run(w.sql, w.tab, confirm, checkAt.current)
        }} />
      {saving && (
        <SaveQueryDialog opened={saving} onClose={() => setSaving(false)} databaseId={database.id} databaseName={database.dbname}
          initial={{ id: tab.savedId, name: tab.name, sql: tab.sql, shared: false }}
          onSaved={(q) => patchTab(tab.key, (t) => ({ ...t, name: q.name, named: true, savedId: q.id, savedSql: q.sql }))} />
      )}
    </Box>
  )
}

/* ── Results ────────────────────────────────────────────────────────────── */

/**
 * The part of a finished script's note that says which statements Postgres
 * warned about: "All 3 statements ran" is not the whole story when two of
 * them were GRANTs that granted nothing.
 */
function warnedNote(parts: Result[]): string {
  const at = parts.flatMap((p, i) => (warningsIn(p?.done?.notices).length > 0 ? [i + 1] : []))
  if (at.length === 0) return ''
  const list = at.length === 1 ? `statement ${at[0]}` : `statements ${at.slice(0, -1).join(', ')} and ${at[at.length - 1]}`
  const granted = parts.filter((p) => grantedLess(p?.done?.notices)).length
  const what = granted === at.length ? (granted === 1 ? '; it granted less than it names' : '; they granted less than they name') : ''
  return ` Postgres warned on ${list}${what}. Pick one to read why.`
}

/**
 * A script's statements in a row: each one's place, what Postgres said, and
 * a click to show its result below. The note says where it stopped and
 * whether a transaction is still open.
 */
function ScriptSteps({ script, shownId, narrow, onPick }: {
  script: Script
  shownId?: number
  narrow: boolean
  onPick: (r: Result) => void
}) {
  const total = script.stmts.length
  return (
    <Box px={narrow ? 'sm' : 'md'} py={6} style={{ borderBottom: '1px solid var(--color-line)' }}>
      <Group gap={6} wrap="nowrap" mb={4}>
        <Text size={FS.meta} fw={600} style={{ whiteSpace: 'nowrap' }}>Script</Text>
        <Text size={FS.meta} c={script.state === 'stopped' ? 'rose' : script.parts.some((p) => warningsIn(p.done?.notices).length > 0) ? 'amber' : 'dimmed'} style={{ minWidth: 0 }} lineClamp={2}>
          {script.state === 'running'
            ? `Running statement ${script.at} of ${total}…`
            : script.note}
        </Text>
        {script.state === 'running' && <ScriptTimeLeft script={script} />}
      </Group>
      <ScrollArea type="auto" scrollbarSize={6} offsetScrollbars="x">
        <Group gap={4} wrap="nowrap" pb={2}>
          {script.stmts.map((stmt, i) => {
            const r = script.parts[i]
            const failed = Boolean(r?.error)
            const warned = warningsIn(r?.done?.notices).length > 0
            const label = r?.done
              ? `${r.done.tag ?? 'done'}${r.cols.length ? ` · ${r.rows.length.toLocaleString()}` : ''}${warned ? ` · ${noticeShort(r.done.notices)}` : ''}`
              : failed ? 'failed' : r ? 'running…' : 'not run'
            const here = r !== undefined && r.id === shownId
            return (
              <Tooltip key={i} label={stmt.length > 300 ? stmt.slice(0, 300) + '…' : stmt} multiline maw={420}
                styles={{ tooltip: { fontFamily: 'var(--font-mono)', fontSize: 11, whiteSpace: 'pre-wrap' } }} openDelay={300}>
                <UnstyledButton disabled={!r} onClick={() => r && onPick(r)} aria-label={`Statement ${i + 1}: ${label}`}
                  style={{
                    flexShrink: 0, padding: '2px 8px', borderRadius: 6, whiteSpace: 'nowrap',
                    border: `1px solid ${here ? 'var(--color-brand)' : 'var(--color-line)'}`,
                    background: failed ? 'var(--mantine-color-rose-light)' : warned ? 'var(--mantine-color-amber-light)' : here ? 'var(--color-raised)' : undefined,
                    opacity: r ? 1 : 0.5, cursor: r ? 'pointer' : 'default',
                  }}>
                  <Text size={FS.micro} ff="monospace" c={failed ? 'rose' : warned ? 'amber' : undefined}>
                    <Text span size={FS.micro} c="dimmed">{i + 1}</Text> {label}
                  </Text>
                </UnstyledButton>
              </Tooltip>
            )
          })}
        </Group>
      </ScrollArea>
    </Box>
  )
}

/**
 * A script's time left: what is left of the statement running now, plus
 * each statement after it, by what it took before or, failing that, by
 * the average of the statements this run has finished. Until one has, and
 * where nothing ran before, by the count of statements done.
 */
function ScriptTimeLeft({ script }: { script: Script }) {
  const total = script.stmts.length
  const i = Math.min(script.at, total) - 1
  const cur = script.parts[i]
  const took = script.parts.slice(0, i).map((p) => p?.done?.ms).filter((ms): ms is number => ms !== undefined)
  const avg = took.length ? took.reduce((x, y) => x + y, 0) / took.length : null
  let expect: number | null = 0
  for (let k = i; k < total && expect !== null; k++) {
    const v = (k === i ? cur?.expectedMs : script.expects[k]) ?? avg
    expect = v === null ? null : expect + v
  }
  if (expect !== null && cur) return <TimeLeft startedAt={cur.startedAt} expectedMs={expect} prefix="· " />
  return <TimeLeft startedAt={script.startedAt} fraction={total ? i / total : null} prefix="· " />
}

/* ── Left bar ───────────────────────────────────────────────────────────── */

function LeftBar({ database, schema, onPick, onRun, history, onOpenSaved, orgAdmin }: {
  database: Database
  schema: (kind: string, schemaName?: string, object?: string) => Promise<Obj[]>
  onPick: (text: string) => void
  onRun: (sql: string) => void
  history: { sql: string; at: number; ok: boolean }[]
  onOpenSaved: (q: SavedQuery) => void
  orgAdmin: boolean
}) {
  const [schemas, setSchemas] = useState<Obj[] | null>(null)
  useEffect(() => { void schema('schemas').then(setSchemas) }, [schema])
  const usual = usualOwner(schemas)
  const [tab, setTab] = useState<string | null>('objects')

  return (
    <Stack gap={SP.tight} p="xs">
      <Tabs value={tab} onChange={setTab} variant="pills" radius="sm">
        <Tabs.List grow>
          <Tabs.Tab value="objects" fz={FS.meta}>Objects</Tabs.Tab>
          <Tabs.Tab value="saved" fz={FS.meta}>Saved</Tabs.Tab>
          <Tabs.Tab value="history" fz={FS.meta}>History</Tabs.Tab>
        </Tabs.List>
      </Tabs>
      {tab === 'saved' && <SavedQueriesList databaseId={database.id} onOpen={onOpenSaved} admin={orgAdmin} />}
      {tab === 'objects' && (
        <Box>
          <NewObjectsBar />
          <Group gap={4} wrap="nowrap" pl={8} pr={2} pt={4} pb={usual ? 0 : 4}>
            <Text size={FS.micro} c="dimmed" tt="uppercase" fw={650} style={{ letterSpacing: '.07em' }}>Schemas</Text>
            {schemas && schemas.length > 0 && <Text size={FS.micro} c="dimmed" style={{ fontVariantNumeric: 'tabular-nums' }}>{schemas.length}</Text>}
            <Box style={{ flex: 1 }} />
          </Group>
          {usual && (
            <Text size={FS.micro} c="dimmed" px={8} pb={6} truncate title={`Every schema is owned by ${usual} unless its row names another owner`}>
              Owner <Text span ff="monospace" inherit>{usual}</Text> unless shown
            </Text>
          )}
          {schemas === null && <Loader size={14} ml="sm" />}
          {schemas?.length === 0 && <Text size={FS.meta} c="dimmed" px="xs">Nothing your access can see.</Text>}
          {schemas?.map((s) => (
            <SchemaNode key={s.name} s={s} usualOwner={usual} schema={schema} onPick={onPick} onRun={onRun} />
          ))}
        </Box>
      )}
      {tab === 'history' && (
        <Stack gap={2}>
          {history.length === 0 && <Text size={FS.meta} c="dimmed" px="xs">Statements you run this session appear here.</Text>}
          {history.map((h, i) => (
            <UnstyledButton key={i} onClick={() => onPick(h.sql)} px="xs" py={4} style={{ borderRadius: 6 }}>
              <Text size={FS.micro} ff="monospace" c={h.ok ? undefined : 'rose'} lineClamp={2}>{h.sql}</Text>
              <Text size={FS.micro} c="dimmed">{new Date(h.at).toLocaleTimeString()}</Text>
            </UnstyledButton>
          ))}
        </Stack>
      )}
    </Stack>
  )
}

/**
 * The owner most schemas share, said once above the tree so that each row
 * names an owner only when it is a different one. Undefined when no owner is
 * known or no two schemas share one.
 */
export function usualOwner(schemas: Obj[] | null): string | undefined {
  const n = new Map<string, number>()
  for (const s of schemas ?? []) if (s.detail) n.set(s.detail, (n.get(s.detail) ?? 0) + 1)
  let best: string | undefined
  let most = 0
  for (const [o, c] of n) if (c > most) { best = o; most = c }
  return most >= 2 || (schemas?.length === 1 && best) ? best : undefined
}

function plural(n: number, one: string): string { return `${n.toLocaleString()} ${one}${n === 1 ? '' : 's'}` }

function SchemaNode({ s, usualOwner, schema, onPick, onRun }: {
  s: Obj
  usualOwner?: string
  schema: (kind: string, schemaName?: string, object?: string) => Promise<Obj[]>
  onPick: (t: string) => void
  onRun: (q: string) => void
}) {
  const dialect = useContext(SQLDialect)
  const [open, setOpen] = useState(s.name === 'public' || s.name === 'dbo' || dialect === 'mysql' || dialect === 'clickhouse')
  const [objs, setObjs] = useState<Obj[] | null>(null)
  useEffect(() => {
    if (open && objs === null) void schema('objects', s.name).then(setObjs)
  }, [open, objs, s.name, schema])
  const groups = useMemo(() => {
    const g = new Map<string, Obj[]>()
    for (const o of objs ?? []) {
      const k = o.kind === 'procedure' ? 'function' : o.kind
      g.set(k, [...(g.get(k) ?? []), o])
    }
    return g
  }, [objs])
  const order = ['table', 'view', 'matview', 'function', 'sequence']
  const names: Record<string, string> = { table: 'Tables', view: 'Views', matview: 'Materialized views', function: 'Functions', sequence: 'Sequences' }
  const other = s.detail && s.detail !== usualOwner ? s.detail : undefined

  return (
    <Box>
      <TreeRow depth={0} open={open} strong={open} label={s.name} onClick={() => setOpen((o) => !o)} ariaExpanded={open}
        meta={other ? `owner ${other}` : undefined}
        count={s.count || undefined} countLabel={s.count ? plural(s.count, 'table') : undefined}
        title={[s.name, s.detail && `owner ${s.detail}`, s.count ? plural(s.count, 'table') : ''].filter(Boolean).join(' · ')}
        actions={<><NewTableButton schema={s.name} /><SchemaGenMenu schema={s.name} owner={s.detail} /></>} />
      {open && (
        <TreeChildren depth={0}>
          {objs === null && <Loader size={12} ml={treeGuide(1)} my={6} />}
          {order.filter((k) => groups.has(k)).map((k) => (
            <KindGroup key={k} label={names[k] ?? k} items={groups.get(k)!} schemaName={s.name} schemaOwner={s.detail} schema={schema} onPick={onPick} onRun={onRun} />
          ))}
          {objs?.length === 0 && <TreeRow depth={1} label={<Text span c="dimmed" inherit>Empty, or nothing you may see</Text>} small />}
        </TreeChildren>
      )}
    </Box>
  )
}

function KindGroup({ label, items, schemaName, schemaOwner, schema, onPick, onRun }: {
  label: string; items: Obj[]; schemaName: string; schemaOwner?: string
  schema: (kind: string, schemaName?: string, object?: string) => Promise<Obj[]>
  onPick: (t: string) => void; onRun: (q: string) => void
}) {
  const [open, setOpen] = useState(label === 'Tables')
  const [limit, setLimit] = useState(50)
  return (
    <Box>
      <TreeRow depth={1} open={open} label={<Text span c="var(--color-ink-soft)" fw={500} inherit>{label}</Text>}
        onClick={() => setOpen((o) => !o)} ariaExpanded={open} count={items.length} />
      {open && (
        <TreeChildren depth={1}>
          {items.slice(0, limit).map((o) => (
            <ObjectNode key={o.name} o={o} schemaName={schemaName} schemaOwner={schemaOwner} schema={schema} onPick={onPick} onRun={onRun} />
          ))}
          {items.length > limit && (
            <TreeRow depth={2} small onClick={() => setLimit((l) => l + 200)}
              label={<Text span c="var(--color-brand)" inherit>Show {Math.min(200, items.length - limit)} more</Text>}
              count={items.length - limit} countLabel={`${items.length - limit} not shown`} />
          )}
        </TreeChildren>
      )}
    </Box>
  )
}

/** An estimated row count, short enough for the tree: 940, 12k, 1.2M. */
export function compactCount(n: number): string {
  if (n < 1000) return String(Math.round(n))
  const [d, u] = n < 999_500 ? [1e3, 'k'] : n < 999_500_000 ? [1e6, 'M'] : [1e9, 'B']
  const v = n / d
  return `${v < 10 ? Math.round(v * 10) / 10 : Math.round(v)}${u}`
}

/** The hover text for an object: its size and estimated rows for a table. */
function objectTitle(o: Obj, qualified: string, dialect: Dialect): string {
  const facts = factsTitle(dialect, o)
  if (o.kind === 'function' || o.kind === 'procedure') return [o.detail ? `${o.name}(${o.detail})` : qualified, facts].join(' · ')
  const parts = [qualified]
  if (o.detail) parts.push(o.detail)
  if (o.count && (o.kind === 'table' || o.kind === 'matview')) parts.push(`about ${o.count.toLocaleString()} rows`)
  parts.push(facts)
  return parts.join(' · ')
}

/** Owner, Created and Last altered, under an opened object before its columns. */
function ObjectFacts({ o, dialect }: { o: Obj; dialect: Dialect }) {
  return (
    <Box mx={4} my={4} px={8} py={5} style={{ borderRadius: 6, background: 'var(--color-raised)', border: '1px solid var(--color-line)' }}>
      {objectFacts(dialect, o).map((f) => (
        <Text key={f.label} size={FS.micro} style={{ lineHeight: 1.6 }}>
          <Text span c="dimmed" inherit>{f.label} </Text>
          {f.missing
            ? <Text span c="dimmed" fs="italic" inherit>{f.value}</Text>
            : <Text span ff={f.label === 'Owner' ? 'monospace' : undefined} fw={500} inherit>{f.value}</Text>}
          {f.note && <Text span c="dimmed" inherit> · {f.note}</Text>}
        </Text>
      ))}
    </Box>
  )
}

function ObjectNode({ o, schemaName, schemaOwner, schema, onPick, onRun }: {
  o: Obj; schemaName: string; schemaOwner?: string
  schema: (kind: string, schemaName?: string, object?: string) => Promise<Obj[]>
  onPick: (t: string) => void; onRun: (q: string) => void
}) {
  const [open, setOpen] = useState(false)
  const [cols, setCols] = useState<Obj[] | null>(null)
  const Icon = KIND_ICON[o.kind] ?? IconTable
  const dialect = useContext(SQLDialect)
  const q = (n: string) => (/^[a-z_][a-z0-9_]*$/.test(n) ? n
    : dialect === 'mysql' ? `\`${n.replace(/`/g, '``')}\``
      : dialect === 'clickhouse' ? `\`${n.replace(/[\\`]/g, '\\$&')}\``
      : dialect === 'mssql' ? `[${n.replace(/]/g, ']]')}]`
        : `"${n.replace(/"/g, '""')}"`)
  // A MySQL or ClickHouse session is in its database already; the name alone is enough.
  const qualified = dialect === 'mysql' || dialect === 'clickhouse' ? q(o.name) : `${q(schemaName)}.${q(o.name)}`
  const expandable = o.kind === 'table' || o.kind === 'view' || o.kind === 'matview'
  const routine = o.kind === 'function' || o.kind === 'procedure'
  const apart = ownerApart(o, schemaOwner)
  const rows = (o.kind === 'table' || o.kind === 'matview') && o.count && o.count > 0 ? o.count : 0
  useEffect(() => {
    if (open && expandable && cols === null) void schema('columns', schemaName, o.name).then(setCols)
  }, [open, expandable, cols, schemaName, o.name, schema])
  // A table's size and a routine's arguments are in the hover text; the row
  // keeps to what differs from its neighbours.
  const meta = apart
    ? <span aria-label={`owned by ${apart}, not the schema's owner`}>owner {apart}</span>
    : routine && o.created ? `made ${serverTime(o.created, false)}`
      : !routine && !rows && o.detail ? o.detail : undefined
  return (
    <Box>
      <TreeRow depth={2} open={expandable ? open : undefined} mono label={o.name}
        icon={<Icon size={13} stroke={1.75} />}
        onClick={() => expandable && setOpen((v) => !v)} onDoubleClick={() => onPick(qualified)}
        ariaExpanded={expandable ? open : undefined} title={objectTitle(o, qualified, dialect)}
        meta={meta} metaTone={apart ? 'pending' : undefined}
        count={rows ? `≈${compactCount(rows)}` : undefined} countLabel={rows ? `about ${rows.toLocaleString()} rows` : undefined}
        actions={(
          <>
            {expandable && (
              <Tooltip label="Select the first 100 rows" withArrow>
                <ActionIcon size="xs" variant="subtle" aria-label={`Select from ${o.name}`}
                  onClick={() => onRun(`SELECT * FROM ${qualified} LIMIT 100;`)}>
                  <IconPlayerPlay size={11} />
                </ActionIcon>
              </Tooltip>
            )}
            <ObjectGenMenu kind={o.kind} schema={schemaName} name={o.name} owner={o.owner ?? schemaOwner} />
          </>
        )} />
      {open && (
        <TreeChildren depth={2}>
          <Box pl={treeGuide(2) + 10} pr={TREE_TRAIL}>
            <ObjectFacts o={o} dialect={dialect} />
          </Box>
          {cols === null && <Loader size={10} ml={treeGuide(3)} my={4} />}
          {cols?.map((c) => (
            <TreeRow key={c.name} depth={3} small mono label={c.name} meta={c.detail} title={c.detail} onClick={() => onPick(q(c.name))} />
          ))}
        </TreeChildren>
      )}
    </Box>
  )
}

/* ── The rail ───────────────────────────────────────────────────────────── */

/*
Every panel of the workspace is one item of the rail (DatabaseShell): the
editor and the diagram under Work, the administration panels under Look
after and DBA. Each engine lists only the panels it has.
*/
const MANAGE: { key: ManagePanel; label: string; icon: typeof IconTable; hint: string; dba?: boolean; group: 'care' | 'dba'; only?: Dialect }[] = [
  { key: 'activity', label: 'Activity & locks', icon: IconActivity, hint: 'What is running on this database now, and what waits on what', group: 'care' },
  { key: 'activity', label: 'Activity & locks', icon: IconActivity, hint: 'Every connection here, who waits on whose lock, and stopping a statement or a connection', dba: true, group: 'care', only: 'mysql' },
  { key: 'performance', label: 'Performance', icon: IconGauge, hint: 'Why this database is slow or heavy, and what to change, PgBouncer included', group: 'care', only: 'postgres' },
  { key: 'performance', label: 'Performance', icon: IconGauge, hint: 'Why this database is slow or heavy, and what to change: costly queries, indexes, InnoDB settings', dba: true, group: 'care', only: 'mysql' },
  { key: 'indexes', label: 'Indexes', icon: IconListTree, hint: 'Every index, table by table: its columns, size, how often it is read, and what to change', group: 'care' },
  { key: 'partitions', label: 'Partitions', icon: IconLayoutColumns, hint: 'Partitioned tables and their partitions, the tables worth partitioning and how, and splitting one', group: 'care' },
  { key: 'performance', label: 'Performance', icon: IconGauge, hint: 'Why this database is slow or heavy, and what to change: costly queries, parts and merges, mutations, replicas, memory and disks', dba: true, group: 'care', only: 'clickhouse' },
  { key: 'integrity', label: 'Integrity', icon: IconShieldCheck, hint: 'CHECK TABLE on the tables you pick, and what the server found', dba: true, group: 'care', only: 'mysql' },
  { key: 'maintenance', label: 'Maintenance', icon: IconTool, hint: 'Statistics, histograms, OPTIMIZE online and CHECK TABLE, one at a time, with plans that run in a window', group: 'care', only: 'mysql' },
  { key: 'maintenance', label: 'Maintenance', icon: IconTool, hint: 'Merge partitions with too many parts, apply a TTL, kill failing mutations and drop detached parts, with plans that run in a window', group: 'care', only: 'clickhouse' },
  { key: 'maintenance', label: 'Maintenance', icon: IconTool, hint: 'Vacuum, analyze and rebuild indexes, one at a time, with progress, cancel and history', group: 'care', only: 'postgres' },
  { key: 'cdc', label: 'Change capture', icon: IconDatabaseShare, hint: 'Replication slots and who reads them: a slot nobody reads keeps WAL until the disk is full', group: 'care', only: 'postgres' },
  { key: 'cdc', label: 'Change capture', icon: IconDatabaseShare, hint: 'Who reads the binary log, and how long one that went away has before it loses its place', group: 'care', only: 'mysql' },
  { key: 'backups', label: 'Backups', icon: IconArchive, hint: 'Backups of this database, and putting one back', group: 'care' },
  { key: 'pitr', label: 'Point-in-time', icon: IconClockHour4, hint: 'Restore this Postgres server as it was at any moment, as a copy beside the live one', dba: true, group: 'care', only: 'postgres' },
  { key: 'changes', label: 'Data changes', icon: IconHistory, hint: 'Who inserted, updated or deleted what, from the console', group: 'care' },
  { key: 'trash', label: 'Trash', icon: IconTrash, hint: 'Deleted rows, dropped tables and schemas, kept so they can be put back', group: 'care' },
  { key: 'tuning', label: 'Tuning', icon: IconAdjustmentsHorizontal, hint: 'What memory, write-ahead log, planner and parallel settings suit this server, with the statements to set and undo them', dba: true, group: 'dba', only: 'postgres' },
  { key: 'tuning', label: 'Tuning', icon: IconAdjustmentsHorizontal, hint: 'What InnoDB buffer pool, redo log, I/O and temporary table settings suit this server, with the statements to set and undo them', dba: true, group: 'dba', only: 'mysql' },
  { key: 'connections', label: 'Connections', icon: IconPlugConnected, hint: 'Who holds this server’s connections, ending the ones that should go, and keeping slots so Argus can always get in', dba: true, group: 'dba', only: 'postgres' },
  { key: 'pooling', label: 'Pooling', icon: IconStack2, hint: 'Connection pools in front of this database, run by the agent on its server: set one up, watch it, remove it', dba: true, group: 'dba', only: 'postgres' },
  { key: 'roles', label: 'Roles & access', icon: IconUsersGroup, hint: 'Create and change roles, grant and revoke privileges, and see what each role can do', dba: true, group: 'dba', only: 'postgres' },
  { key: 'roles', label: 'Roles & access', icon: IconUsersGroup, hint: 'Who holds this database’s privileges: accounts, roles, grant and revoke', dba: true, group: 'dba', only: 'mysql' },
  { key: 'extensions', label: 'Extensions', icon: IconPuzzle, hint: 'Installed and available extensions; install, update, remove', dba: true, group: 'dba' },
  { key: 'replication', label: 'Replication', icon: IconArrowsExchange, hint: 'Publications, subscriptions, and standby and failover nodes of this server', dba: true, group: 'dba', only: 'postgres' },
  { key: 'replication', label: 'Replication', icon: IconArrowsExchange, hint: 'The binary log and the replicas reading it; the sources this server replicates from, with lag and errors', dba: true, group: 'dba', only: 'mysql' },
  { key: 'events', label: 'Events', icon: IconClock, hint: 'Scheduled events in this database: what each runs and when, and turning one on or off', dba: true, group: 'dba', only: 'mysql' },
  { key: 'cluster', label: 'Cluster', icon: IconTopologyRing, hint: 'This server and its replicas failing over to one another: who is primary, failover, switchover, rejoin', dba: true, group: 'dba', only: 'postgres' },
  { key: 'cluster', label: 'Cluster', icon: IconTopologyRing, hint: 'This server and the servers replicating from it by GTID, failing over to one another: who is primary, failover, switchover, rejoin', dba: true, group: 'dba', only: 'mysql' },
  { key: 'network', label: 'Network', icon: IconNetwork, hint: 'Which machines can connect: where it listens, pg_hba.conf on Postgres, and the server’s firewall', dba: true, group: 'dba' },
  { key: 'hba', label: 'Sign-in rules', icon: IconShieldLock, hint: 'pg_hba.conf, rule by rule: who may sign in, from where and how; add, change, reorder and remove rules, then reload', dba: true, group: 'dba', only: 'postgres' },
]

/** SQL Server's administration panels. Each runs as the admin login, so each is DBA's. */
const MSSQL_MANAGE: typeof MANAGE = [
  { key: 'activity', label: 'Activity & blocking', icon: IconActivity, hint: 'Who is connected, what each runs and waits on, and who blocks whom', dba: true, group: 'care' },
  { key: 'performance', label: 'Performance', icon: IconGauge, hint: 'Why this database is slow or heavy, and what to change: waits, costly queries, indexes, memory and settings', dba: true, group: 'care' },
  { key: 'indexes', label: 'Indexes', icon: IconListTree, hint: 'Every index, table by table: size, fragmentation, use, rebuild and reorganize; statistics; the indexes SQL Server asked for', dba: true, group: 'care' },
  { key: 'partitions', label: 'Partitions', icon: IconLayoutColumns, hint: 'Partitioned tables, their functions, schemes and partitions, the tables worth partitioning and how, and splitting one', group: 'care' },
  { key: 'integrity', label: 'Integrity', icon: IconShieldCheck, hint: 'DBCC CHECKDB, and pages found damaged', dba: true, group: 'care' },
  { key: 'maintenance', label: 'Maintenance', icon: IconTool, hint: 'Statistics, index reorganize and resumable rebuilds, CHECKDB and msdb upkeep, with plans that run in a window', group: 'care' },
  { key: 'cdc', label: 'Change capture', icon: IconDatabaseShare, hint: 'Change data capture and who reads it: the capture and cleanup jobs, readers that stay away, columns not captured', group: 'care' },
  { key: 'backups', label: 'Backups', icon: IconArchive, hint: 'Backups of this database, and putting one back', group: 'care' },
  { key: 'jobs', label: 'Agent jobs', icon: IconClock, hint: 'SQL Server Agent jobs that work on this database', dba: true, group: 'dba' },
  { key: 'replication', label: 'Replication', icon: IconArrowsExchange, hint: 'Availability group replicas and lag, publications and subscribers, log shipping', dba: true, group: 'dba' },
  { key: 'cluster', label: 'Cluster', icon: IconTopologyRing, hint: 'This database’s availability group failing over between its replicas: who is primary, failover, switchover, rejoin', dba: true, group: 'dba' },
  { key: 'roles', label: 'Logins & access', icon: IconUsersGroup, hint: 'Users and roles, grant, revoke and deny, and what each can do', dba: true, group: 'dba' },
  { key: 'dbsettings', label: 'Settings', icon: IconSettings, hint: 'Recovery model, compatibility and other options; files; server options', dba: true, group: 'dba' },
  { key: 'network', label: 'Network', icon: IconNetwork, hint: 'Which machines can connect: the address SQL Server listens on and the server’s firewall', dba: true, group: 'dba' },
  { key: 'tuning', label: 'Tuning', icon: IconAdjustmentsHorizontal, hint: 'What max server memory, parallelism, the plan cache and backup compression should be on this server, with the statements to set and undo them', dba: true, group: 'dba' },
]

/** What a Manage panel says to someone below DBA. */
function NeedsDBA({ what, onAskForAccess }: { what: string; onAskForAccess?: () => void }) {
  return (
    <Box p="md">
      <Text size={FS.body} fw={600}>{what} needs DBA access</Text>
      <Text size={FS.meta} c="dimmed" mt={4}>It runs as the server’s admin login, so it is open to sessions at the DBA level only.</Text>
      {onAskForAccess && <Button size="xs" mt="sm" variant="default" onClick={onAskForAccess}>Ask for access</Button>}
    </Box>
  )
}

const WORK_SQL: RailItem[] = [
  { key: 'query', label: 'Query', icon: IconCode, hint: 'Write and run statements', group: 'work' },
]
const WORK_DIAGRAM: RailItem = { key: 'diagram', label: 'Diagram', icon: IconSchema, hint: 'Tables and how they link', group: 'work' }

/**
 * The rail of one SQL engine. MySQL and MariaDB have the panels the agent
 * answers for them (Activity, Performance, Tuning, Change capture), and the
 * shared Indexes, Backups and Network; the rest read Postgres's own catalogs.
 */
export type RailCounts = Record<string, NonNullable<RailItem['count']>>

const n = (v: string | null | undefined) => Number(v ?? 0) || 0

/**
 * The reads behind the rail's counts, one row each. Replication is read only
 * for a DBA, who is the one person who can open it.
 */
export function railCountQueries(dialect: Dialect, level: DBLevel | ''): { key: string; sql: string; read: (row: (string | null)[]) => RailItem['count'] | undefined }[] {
  const dba = level === 'dba' || level === 'owner'
  if (dialect === 'postgres') {
    const out: ReturnType<typeof railCountQueries> = [{
      key: 'activity',
      sql: `SELECT count(*) FILTER (WHERE cardinality(pg_blocking_pids(pid)) > 0)::text, count(*) FILTER (WHERE state = 'idle in transaction')::text FROM pg_stat_activity WHERE datname = current_database()`,
      read: ([w, i]) => n(w) ? { text: `${n(w)} waiting`, tone: 'denied' } : n(i) ? { text: `${n(i)} idle in tx`, tone: 'pending' } : undefined,
    }]
    if (dba) out.push({
      key: 'replication',
      sql: `SELECT (SELECT count(*) FROM pg_publication)::text, (SELECT count(*) FROM pg_subscription WHERE subdbid = (SELECT oid FROM pg_database WHERE datname = current_database()))::text, (SELECT count(*) FROM pg_subscription WHERE subdbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND NOT subenabled)::text, (SELECT count(*) FROM pg_stat_replication)::text`,
      read: ([p, s, off, r]) => {
        const total = n(p) + n(s) + n(r)
        if (n(off)) return { text: `${n(off)} off`, tone: 'denied' }
        return total ? { text: String(total) } : undefined
      },
    })
    return out
  }
  if (dialect === 'mssql' && dba) return [{
    key: 'activity',
    sql: `SELECT CAST(count(*) AS varchar(12)) FROM sys.dm_exec_requests WHERE blocking_session_id <> 0 AND database_id = DB_ID()`,
    read: ([w]) => (n(w) ? { text: `${n(w)} waiting`, tone: 'denied' } : undefined),
  }]
  return []
}

/** True for a statement the rail sends for its counts, not one the person ran. */
export function isRailCount(sql: string): boolean {
  return (['postgres', 'mssql'] as const).some((d) => railCountQueries(d, 'dba').some((q) => q.sql === sql))
}

export function withCounts(items: RailItem[], counts: RailCounts): RailItem[] {
  return items.map((i) => (counts[i.key] && !i.count ? { ...i, count: counts[i.key] } : i))
}

/** Puts the change capture watch's problem count beside Change capture. */
export function withCDCCount(items: RailItem[], srv: CDCView | undefined, now = Date.now()): RailItem[] {
  const count = cdcCount(srv, now)
  return count ? items.map((i) => (i.key === 'cdc' ? { ...i, count } : i)) : items
}

/** Puts the newest backup's age beside Backups; a failed or day-old one is flagged. */
export function withBackupAge(items: RailItem[], b: DatabaseBackup | undefined, now = Date.now()): RailItem[] {
  if (!b) return items
  const at = Date.parse(b.finishedAt ?? b.startedAt)
  const old = now - at > 26 * 3600_000
  const count: RailItem['count'] = b.state === 'failed' || b.state === 'missed'
    ? { text: b.state, tone: 'denied' }
    : { text: ago(now - at), tone: old ? 'pending' : undefined }
  return items.map((i) => (i.key === 'backups' ? { ...i, count } : i))
}

function ago(ms: number): string {
  const m = Math.max(0, Math.round(ms / 60_000))
  if (m < 60) return `${m}m ago`
  const h = Math.round(m / 60)
  return h < 48 ? `${h}h ago` : `${Math.round(h / 24)}d ago`
}

export function railFor(dialect: Dialect): RailItem[] {
  const manage = dialect === 'mssql'
    ? MSSQL_MANAGE
    : dialect === 'mysql'
      ? MANAGE.filter((m) => m.only === 'mysql' || m.key === 'network' || m.key === 'indexes' || m.key === 'partitions' || m.key === 'backups')
      : dialect === 'clickhouse'
        ? MANAGE.filter((m) => m.only === 'clickhouse' || m.key === 'partitions' || m.key === 'backups')
        : MANAGE.filter((m) => !m.only || m.only === 'postgres')
  return [
    ...WORK_SQL,
    ...(dialect === 'clickhouse' ? [] : [WORK_DIAGRAM]),
    ...manage.map((m) => ({ key: m.key, label: m.label, icon: m.icon, hint: m.hint, dba: m.dba, group: m.group })),
  ]
}
