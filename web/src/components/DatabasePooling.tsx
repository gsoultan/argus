import { Suspense, lazy, useCallback, useEffect, useRef, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Checkbox, Code, Group, Loader, NumberInput, PasswordInput, ScrollArea, SegmentedControl, Skeleton, Stack, Table, Text,
  Textarea, TextInput, Tooltip,
} from '@mantine/core'
import { IconPencil, IconPlus, IconRefresh, IconTrash } from '@tabler/icons-react'
import { AnchorLink } from '~/components/links'
import { FS, SP } from '~/theme'
import { PanelFrame, SAFE, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { NOT_A_SIGN_IN } from '~/lib/autofill'
import { ServerPoolForDatabase, useServerPools } from '~/components/ServerPoolForDatabase'

// The charts share the server Metrics tab's drawing, which this panel's
// chunk need not carry until a pool is there to chart.
const PoolerMetricsView = lazy(() => import('~/components/PoolerMetrics').then((m) => ({ default: m.PoolerMetricsView })))

/*
The Pooling panel for Postgres: argus-dbproxy pools on this database's
server, live, and setting one up or removing one. Each pool is one role on
one port; applications connect to it with the role's usual password and
reach Postgres as that role, through at most "server connections" real
connections however many of them connect.

Setup, edit and remove are admin operations (pooling.setup, pooling.edit,
pooling.remove): recorded before they run, with the password redacted. The
agent proves the password before it writes anything, and signs in through
the new pool before it calls it done; a pool that does not work is taken
away again, and an edit that does not take is put back.

Session pinning keeps a client on its server connection while it holds
session state (an advisory lock, LISTEN, SET, a temporary table), so that a
migration tool works through a transaction pool. It is on by default; the
table shows how many connections pinned clients hold, and the list under it
who, why and on which backend, for pg_stat_activity.

The sizes are suggested from what the agent reads on the server (sizing):
its cores, and the connections Postgres has free. Each suggestion keeps its
reason under the field, so a person can see why before they change it.
*/

export interface PGPool {
  port: number
  database: string
  role: string
  maxConns: number
  maxClients: number
  /** Replication connections (CDC) passed through, each on a Postgres connection of its own; 0 refuses them. */
  replication?: number
  createdBy?: string
  createdAt?: string
  running: boolean
  error?: string
  clients: number
  waiting: number
  total: number
  idle: number
  inUse: number
  acquires: number
  waitedMs: number
  timeouts: number
  startedAt?: string
  /** The pool takes a new server connection count live; one from an older agent is restarted instead. */
  reloadable?: boolean
  /** Session pinning as configured; the default (on, automatic cap) is {}. */
  pinning?: PGPinning
  /** The running pool reports pinning; one from an older agent neither pins nor reports. */
  pinningKnown?: boolean
  pinned?: number
  maxPinned?: number
  pinsRefused?: number
  pinnedClients?: PGPinnedClient[]
}

/** tunnel.PGPinning. */
export interface PGPinning {
  off?: boolean
  /** 0 is automatic: a quarter of the server connections. */
  maxPinned?: number
  always?: PGSessionRule[]
}

export interface PGSessionRule {
  user?: string
  applicationName?: string
}

/** tunnel.PGPinnedClient. */
export interface PGPinnedClient {
  user: string
  applicationName?: string
  address?: string
  since: string
  reasons: string[]
  backendPid?: number
  overCap?: boolean
}

/** The proxy's own default cap for a pool of maxConns (pgproxy Pinning.limit). */
export function autoMaxPinned(maxConns: number): number {
  let n = Math.max(1, Math.floor(maxConns / 4))
  if (maxConns > 1) n = Math.min(n, maxConns - 1)
  return Math.max(1, n)
}

/** Always-session rules as typed, one per line: "role:migrate", "app:flyway*", or both. */
export function formatRules(rules: PGSessionRule[] = []): string {
  return rules.map((r) => [r.user && `role:${r.user}`, r.applicationName && `app:${r.applicationName}`].filter(Boolean).join(' ')).join('\n')
}

export function parseRules(text: string): { rules: PGSessionRule[]; error?: string } {
  const rules: PGSessionRule[] = []
  for (const line of text.split('\n').map((l) => l.trim()).filter(Boolean)) {
    const r: PGSessionRule = {}
    for (const word of line.split(/\s+/)) {
      const m = /^(role|app):(.+)$/.exec(word)
      if (!m) return { rules, error: `“${word}”: write role:NAME, app:NAME or both on a line` }
      if (m[1] === 'role') r.user = m[2]
      else r.applicationName = m[2]
    }
    if (r.applicationName && r.applicationName.slice(0, -1).includes('*')) return { rules, error: `“${r.applicationName}”: * only at the end` }
    if (r.user && !SAFE.test(r.user)) return { rules, error: `“${r.user}”: a plain role name` }
    rules.push(r)
  }
  if (rules.length > POOL_MAX_SESSION_RULES) return { rules, error: `at most ${POOL_MAX_SESSION_RULES} rules` }
  return { rules }
}

export const POOL_MAX_SESSION_RULES = 20

const sameRules = (a: PGSessionRule[] = [], b: PGSessionRule[] = []) =>
  a.length === b.length && a.every((r, i) => (r.user ?? '') === (b[i]?.user ?? '') && (r.applicationName ?? '') === (b[i]?.applicationName ?? ''))

/** Whether two pinning settings say the same. */
export function samePinning(a: PGPinning = {}, b: PGPinning = {}): boolean {
  return !!a.off === !!b.off && (a.maxPinned ?? 0) === (b.maxPinned ?? 0) && sameRules(a.always, b.always)
}

/** The pinning to send: only what is set. */
function pinningSpec(off: boolean, maxPinned: number, rules: PGSessionRule[]): PGPinning {
  return { ...(off ? { off: true } : {}), ...(maxPinned > 0 ? { maxPinned } : {}), ...(rules.length ? { always: rules } : {}) }
}

/** A reason a cap would be refused, for a pool of maxConns. */
export function maxPinnedError(maxPinned: number, maxConns: number): string | undefined {
  if (maxPinned < 0) return 'zero or more'
  if (maxConns > 1 && maxPinned >= maxConns) return `fewer than the ${maxConns} server connections, so one is left to share`
  return undefined
}

/** What the agent read to suggest sizes from (tunnel.PGPoolSizing). */
export interface PGPoolSizing {
  cpus: number
  maxConnections: number
  /** superuser_reserved_connections plus reserved_connections. */
  reserved: number
  /** Client connections to the whole server now, and to this database. */
  inUse: number
  onDatabase: number
}

export interface PGPooling {
  supported: boolean
  why?: string
  /** Why it cannot run, as a code (tunnel.Pooling*); an older agent sends why alone. */
  reason?: PoolingReason
  pools: PGPool[]
  /** Absent from an older agent, or when Postgres would not say. */
  sizing?: PGPoolSizing
}

export type PoolingReason = 'not_linux' | 'no_systemd' | 'not_root' | 'no_program' | 'elsewhere'

/**
 * What a person can do about each reason. A reason with nothing to do
 * on this server says so, rather than leaving them to look for a switch.
 */
export const POOLING_FIX: Record<PoolingReason, { fix: string; server: boolean }> = {
  not_linux: { fix: 'argus-dbproxy runs on Linux servers. Keep the pooler this server has, or put the database on a Linux server.', server: false },
  no_systemd: { fix: 'argus-dbproxy runs as a systemd service. A server without systemd, such as a container, cannot run it.', server: false },
  not_root: { fix: 'Run the agent as root, as its packaged service does, then read again.', server: true },
  no_program: { fix: 'Update or reinstall the agent from the server’s page, then read again.', server: true },
  elsewhere: { fix: 'A pool here runs on the database’s own server. Add that server’s Postgres to Argus and set the pool up there, or pool it from another server through that server’s Pooling tab.', server: false },
}

export interface PoolingPanelProps extends AdminPanelProps {
  /** The server's name, for the connection string applications use. */
  hostname: string
  database: string
  /** Postgres's own port, which a pool cannot take. */
  pgPort: number
  /** The PgBouncer Argus reaches this database through, 0 for none: its port is taken too. */
  poolerPort?: number
  /** The database's server, for the fixes that are made on its page. */
  assetId?: string
}

/** The next port from 6432 that neither Postgres, a PgBouncer nor a pool has. */
export function nextPoolPort(pgPort: number, pools: PGPool[], poolerPort = 0): number {
  const taken = new Set([pgPort, poolerPort, ...pools.map((p) => p.port)])
  let port = 6432
  while (taken.has(port)) port++
  return port
}

export const POOL_MAX_CONNS = 500
export const POOL_MAX_CLIENTS = 20000
export const POOL_MAX_REPLICATION = 64

/** Connections Postgres has left for anyone who is not a superuser. */
export function freeConnections(z: PGPoolSizing): number {
  return Math.max(0, z.maxConnections - z.reserved - z.inUse)
}

export interface PoolSuggestion {
  maxConns: number
  maxClients: number
  connsWhy: string
  clientsWhy: string
}

const clamp = (n: number, lo: number, hi: number) => Math.min(hi, Math.max(lo, n))

/**
 * Suggested sizes and why. Server connections: two per core, which keeps
 * every core busy while some connections wait on disk or the network, held
 * to half of what Postgres has free so other applications keep room.
 * Application connections: three times the connections to this database
 * now, rounded up to a hundred, for restarts and growth; at least 100.
 */
export function suggestPool(z: PGPoolSizing, database: string): PoolSuggestion {
  const free = freeConnections(z)
  const perCore = 2 * Math.max(1, z.cpus)
  const half = Math.floor(free / 2)
  const maxConns = clamp(Math.min(perCore, half), 1, POOL_MAX_CONNS)
  const room = `Postgres has ${free} free (${z.maxConnections} max, ${z.reserved} reserved, ${z.inUse} in use)`
  const connsWhy = perCore <= half
    ? `2 per CPU core: this server has ${z.cpus}. ${room}, so ${maxConns} leaves plenty for other applications.`
    : `2 per CPU core would be ${perCore}, but ${room}, so this is held to half of that.`
  const triple = 3 * z.onDatabase
  const maxClients = clamp(Math.max(100, Math.ceil(triple / 100) * 100), 1, POOL_MAX_CLIENTS)
  const clientsWhy = triple > 100
    ? `3 × the ${z.onDatabase} connections to ${database} now, rounded up, for restarts and growth.`
    : `At least 100: ${database} has ${z.onDatabase} connection${z.onDatabase === 1 ? '' : 's'} now, and applications open more when they restart.`
  return { maxConns, maxClients, connsWhy, clientsWhy }
}

/**
 * A warning when a pool would take more server connections than Postgres
 * has free. grown is what the pool adds: all of it for a new pool, the
 * difference for an edit.
 */
export function connsWarning(grown: number, z?: PGPoolSizing): string | undefined {
  if (!z || grown <= 0) return undefined
  const free = freeConnections(z)
  if (grown <= free) return undefined
  return `Postgres has only ${free} connections free. Past that, the pool and other applications are refused with “too many clients”.`
}

export function PoolingPanel(props: PoolingPanelProps) {
  const { narrow, onBack, admin, level, hostname, database, pgPort, poolerPort = 0, assetId } = props
  const [data, setData] = useState<PGPooling | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [adding, setAdding] = useState(false)
  const [editing, setEditing] = useState<number | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  // Once the server has a pool of its own, databases are pooled there: this
  // panel shows where, and moves the pools it still has into it.
  const servers = useServerPools(assetId)

  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await admin<PGPooling>({ kind: 'pooling.list' })
    if (!alive.current) return
    setBusy(false)
    if (r.error || !r.data) { setError(r.error?.error ?? 'the agent did not answer'); return }
    setError(null)
    setData(r.data)
  }, [admin])
  useEffect(() => { void refresh() }, [refresh])
  // Live counts, while the panel is open.
  useEffect(() => {
    if (!data?.pools.length) return
    const t = setInterval(() => { void refresh() }, 10_000)
    return () => clearInterval(t)
  }, [data?.pools.length, refresh])

  const remove = async (port: number) => {
    setBusy(true)
    const r = await admin<PGPooling>({ kind: 'pooling.remove', pool: { port } })
    setBusy(false)
    if (r.error || !r.data) { setError(r.error?.error ?? 'failed'); return }
    setData(r.data)
  }

  return (
    <PanelFrame title="Pooling" narrow={narrow} onBack={onBack}
      blurb="Connection pools in front of this database, run by the agent on its server. Applications connect to a pool's port as usual; Postgres sees only a few real connections."
      right={(
        <Tooltip label="Read again" withArrow>
          <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Read again"><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
      )}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Stack gap="md" p="md" maw={1100}>
          {level !== 'dba' && (
            <Text size={FS.meta} c="dimmed">Pools are DBA work: this session can see none.</Text>
          )}
          {error && (
            <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
              <Text size={FS.body} fw={600}>{error}</Text>
              <Text size={FS.meta} mt={4}>
                An agent from before pooling cannot answer this. If that is this server’s,{' '}
                {assetId ? <AnchorLink to="/assets/$assetId" params={{ assetId }} size={FS.meta}>update it from the server’s page</AnchorLink> : 'update it from the server’s page'}.
              </Text>
            </Box>
          )}
          {!data && !error ? (
            <Group gap="xs"><Loader size={16} /><Text size={FS.meta} c="dimmed">Asking the agent…</Text></Group>
          ) : data && !data.supported ? (
            <Unavailable why={data.why} reason={data.reason} assetId={assetId} />
          ) : data && (
            <>
              {poolerPort > 0 && (
                <Text size={FS.meta} c="dimmed">
                  Argus reaches {database} through PgBouncer on port {poolerPort}. A pool set up here runs beside it on a port of
                  its own, and applications move to it only when you point them at it.
                </Text>
              )}
              {data.pools.length === 0 && !adding && (
                <Text size={FS.body} c="dimmed">No pool runs in front of {database} yet.</Text>
              )}
              {assetId && servers.length > 0 ? (
                <ServerPoolForDatabase assetId={assetId} hostname={hostname} database={database} pools={data.pools} servers={servers} />
              ) : (
                <Text size={FS.meta} c="dimmed" data-testid="pooling-server-wide">
                  To pool every database on this server with one pool, in PgBouncer’s place, use{' '}
                  {assetId
                    ? <AnchorLink to="/assets/$assetId" params={{ assetId }} search={{ tab: 'dbproxy' }} size={FS.meta}>the server’s Pooling tab</AnchorLink>
                    : 'the server’s Pooling tab'}.
                </Text>
              )}
              {data.pools.length > 0 && (
                <PoolTable pools={data.pools} hostname={hostname} narrow={narrow} busy={busy} onRemove={remove}
                  onEdit={level === 'dba' ? (port) => { setEditing(port); setAdding(false) } : undefined} />
              )}
              <PinnedClients pools={data.pools} narrow={narrow} />
              {assetId && data.pools.length > 0 && <PoolCharts assetId={assetId} ports={data.pools.map((p) => p.port)} />}
              {editing !== null && data.pools.some((p) => p.port === editing) && (
                <EditForm key={editing} admin={admin} pool={data.pools.find((p) => p.port === editing)!} sizing={data.sizing}
                  onDone={(d) => { setData(d); setEditing(null) }} onCancel={() => setEditing(null)} />
              )}
              {servers.length > 0 && !adding ? null : adding ? (
                <SetupForm admin={admin} pgPort={pgPort} poolerPort={poolerPort} pools={data.pools} database={database} sizing={data.sizing}
                  onDone={(d) => { setData(d); setAdding(false) }} onCancel={() => setAdding(false)} />
              ) : (
                <Group>
                  <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => { setAdding(true); setEditing(null) }} disabled={level !== 'dba'}>Set up a pool</Button>
                </Group>
              )}
            </>
          )}
        </Stack>
      </ScrollArea>
    </PanelFrame>
  )
}

/** The charts of one pool at a time: its own resources and what it carries. */
function PoolCharts({ assetId, ports }: { assetId: string; ports: number[] }) {
  const [picked, setPicked] = useState(ports[0]!)
  const port = ports.includes(picked) ? picked : ports[0]!
  return (
    <Stack gap="xs">
      {ports.length > 1 && (
        <SegmentedControl size="xs" value={String(port)} onChange={(v) => setPicked(Number(v))} aria-label="Pool"
          data={ports.map((p) => ({ value: String(p), label: `Port ${p}` }))} style={{ alignSelf: 'flex-start' }} />
      )}
      <Suspense fallback={<Skeleton h={200} />}>
        <PoolerMetricsView assetId={assetId} port={port} what="pool" />
      </Suspense>
    </Stack>
  )
}

/** Why pooling cannot run here, and what can be done about it. */
function Unavailable({ why, reason, assetId }: { why?: string; reason?: PoolingReason; assetId?: string }) {
  const fix = reason ? POOLING_FIX[reason] : undefined
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
      <Stack gap={4}>
        <Text size={FS.body} fw={600}>Pooling can’t run for this database</Text>
        {why && <Text size={FS.body}>{why.charAt(0).toUpperCase() + why.slice(1)}.</Text>}
        {fix && <Text size={FS.meta} c="dimmed">{fix.fix}</Text>}
        {fix?.server && assetId && (
          <AnchorLink to="/assets/$assetId" params={{ assetId }} size={FS.meta}>Open the server</AnchorLink>
        )}
      </Stack>
    </Box>
  )
}

function PoolTable({ pools, hostname, narrow, busy, onRemove, onEdit }: {
  pools: PGPool[]; hostname: string; narrow: boolean; busy: boolean; onRemove: (port: number) => void; onEdit?: (port: number) => void
}) {
  const [confirm, setConfirm] = useState<number | null>(null)
  return (
    <Table verticalSpacing={6} fz={FS.meta}>
      <Table.Thead>
        <Table.Tr>
          <Table.Th>Pool</Table.Th>
          <Table.Th>State</Table.Th>
          <Table.Th>Applications</Table.Th>
          <Table.Th>Server connections</Table.Th>
          {!narrow && <Table.Th>Session pinning</Table.Th>}
          <Table.Th />
        </Table.Tr>
      </Table.Thead>
      <Table.Tbody>
        {pools.map((p) => (
          <Table.Tr key={p.port}>
            <Table.Td>
              <Text size={FS.meta} fw={600}>{p.role} on port {p.port}</Text>
              {!narrow && <Code fz={FS.micro}>postgres://{p.role}@{hostname}:{p.port}/{p.database}</Code>}
              {(p.replication ?? 0) > 0 && <Text size={FS.micro} c="dimmed">passes up to {p.replication} replication connections (CDC)</Text>}
            </Table.Td>
            <Table.Td>
              {p.running
                ? (p.waiting > 0
                  ? <Badge size="sm" variant="light" color="amber">{p.waiting} waiting</Badge>
                  : <Badge size="sm" variant="light" color="teal">running</Badge>)
                : <Tooltip label={p.error} withArrow multiline w={280}><Badge size="sm" variant="light" color="rose">not running</Badge></Tooltip>}
            </Table.Td>
            <Table.Td>{p.running ? `${p.clients} of up to ${p.maxClients}` : '—'}</Table.Td>
            <Table.Td>{p.running ? `${p.inUse} busy, ${p.idle} idle, of ${p.maxConns}` : `up to ${p.maxConns}`}</Table.Td>
            {!narrow && <Table.Td><PinningCell pool={p} /></Table.Td>}
            <Table.Td>
              {confirm === p.port ? (
                <Group gap={4} wrap="nowrap">
                  <Button size="compact-xs" color="rose" loading={busy} onClick={() => { setConfirm(null); onRemove(p.port) }}>Remove</Button>
                  <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep</Button>
                </Group>
              ) : (
                <Group gap={2} wrap="nowrap">
                  {onEdit && (
                    <Tooltip label="Change its sizes, session pinning or the role’s password" withArrow>
                      <ActionIcon variant="subtle" aria-label={`Edit the pool on port ${p.port}`} onClick={() => onEdit(p.port)}><IconPencil size={14} /></ActionIcon>
                    </Tooltip>
                  )}
                  <Tooltip label="Stop this pool and remove it from the server. Applications using its port lose their connection." withArrow multiline w={260}>
                    <ActionIcon variant="subtle" color="rose" aria-label={`Remove the pool on port ${p.port}`} onClick={() => setConfirm(p.port)}><IconTrash size={14} /></ActionIcon>
                  </Tooltip>
                </Group>
              )}
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  )
}

/** How many connections pinned clients hold, of how many they may, and what was refused. */
function PinningCell({ pool: p }: { pool: PGPool }) {
  if (p.pinning?.off) return <Text size={FS.meta} c="dimmed">off</Text>
  if (!p.running) return <Text size={FS.meta} c="dimmed">on</Text>
  if (!p.pinningKnown) {
    return (
      <Tooltip label="Started by an agent from before session pinning. Restart it (edit it, or update the agent) to pin." withArrow multiline w={260}>
        <Text size={FS.meta} c="dimmed">not yet</Text>
      </Tooltip>
    )
  }
  return (
    <Group gap={4} wrap="nowrap">
      <Text size={FS.meta}>{p.pinned ?? 0} of {p.maxPinned ?? 0} pinned</Text>
      {(p.pinsRefused ?? 0) > 0 && (
        <Tooltip label="Statements refused at the cap since the pool started (SQLSTATE 53300). Raise the cap, or end a session that holds a connection." withArrow multiline w={260}>
          <Badge size="sm" variant="light" color="amber">{p.pinsRefused} refused</Badge>
        </Tooltip>
      )}
    </Group>
  )
}

/** The clients each pool holds a server connection for, oldest first, with why. */
function PinnedClients({ pools, narrow }: { pools: PGPool[]; narrow: boolean }) {
  const rows = pools.flatMap((p) => (p.pinnedClients ?? []).map((c) => ({ pool: p, c })))
  if (rows.length === 0) return null
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>Pinned applications</Text>
        <Text size={FS.meta} c="dimmed">
          Each holds one server connection until its session state is gone or it disconnects. The backend PID is what
          pg_stat_activity and pg_terminate_backend take.
        </Text>
        <Table verticalSpacing={6} fz={FS.meta}>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Application</Table.Th>
              <Table.Th>Why</Table.Th>
              <Table.Th>Since</Table.Th>
              {!narrow && <Table.Th>Backend PID</Table.Th>}
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map(({ pool, c }) => (
              <Table.Tr key={`${pool.port}-${c.address}-${c.since}`}>
                <Table.Td>
                  <Text size={FS.meta} fw={600}>{c.user}{c.applicationName ? ` · ${c.applicationName}` : ''}</Text>
                  {!narrow && <Text size={FS.micro} c="dimmed">{c.address} on port {pool.port}</Text>}
                </Table.Td>
                <Table.Td>
                  <Group gap={4}>
                    <Text size={FS.meta}>{c.reasons.join(', ')}</Text>
                    {c.overCap && (
                      <Tooltip label="Pinned past the cap: the statement had already gone to Postgres when it was read." withArrow multiline w={260}>
                        <Badge size="sm" variant="light" color="amber">over cap</Badge>
                      </Tooltip>
                    )}
                  </Group>
                </Table.Td>
                <Table.Td>{new Date(c.since).toLocaleString()}</Table.Td>
                {!narrow && <Table.Td>{c.backendPid ?? '—'}</Table.Td>}
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Stack>
    </Box>
  )
}

/** Session pinning's settings, in setup and edit alike. */
function PinningFields({ off, setOff, maxPinned, setMaxPinned, rules, setRules, maxConns, rulesError, note }: {
  off: boolean; setOff: (b: boolean) => void; maxPinned: number; setMaxPinned: (n: number) => void
  rules: string; setRules: (s: string) => void; maxConns: number; rulesError?: string; note?: React.ReactNode
}) {
  return (
    <Stack gap={SP.tight}>
      <Checkbox size="xs" label="Session pinning" checked={!off} onChange={(e) => setOff(!e.currentTarget.checked)} />
      <Text size={FS.micro} c="dimmed">
        A client that takes a session advisory lock, LISTENs, SETs a setting, or creates a temporary table keeps its server
        connection until that is gone, so migration tools such as Flyway and Liquibase work through the pool.
        {note && <> {note}</>}
      </Text>
      {!off && (
        <Group gap="md" align="flex-start" wrap="wrap">
          <Stack gap={4} w={300}>
            <NumberInput size="xs" label="Pinned server connections at most" value={maxPinned} onChange={(v) => setMaxPinned(Number(v) || 0)}
              min={0} max={POOL_MAX_CONNS} allowDecimal={false} error={maxPinnedError(maxPinned, maxConns)} />
            <Text size={FS.micro} c="dimmed">
              0 is automatic: {autoMaxPinned(maxConns)} for {maxConns} server connections. Past it, a statement that would pin
              is refused with SQLSTATE 53300 and the application can retry.
            </Text>
          </Stack>
          <Stack gap={4} w={300}>
            <Textarea size="xs" label="Always a session for" value={rules} onChange={(e) => setRules(e.currentTarget.value)}
              autosize minRows={2} maxRows={6} placeholder={'app:flyway*\nrole:migrate'} error={rulesError} />
            <Text size={FS.micro} c="dimmed">
              One per line: role:NAME, app:NAME (application_name, * at the end for a prefix), or both. For what the proxy
              cannot see, such as a SET inside a function.
            </Text>
          </Stack>
        </Group>
      )}
    </Stack>
  )
}

function SetupForm({ admin, pgPort, poolerPort, pools, database, sizing, onDone, onCancel }: {
  admin: AdminPanelProps['admin']; pgPort: number; poolerPort: number; pools: PGPool[]; database: string
  sizing?: PGPoolSizing; onDone: (d: PGPooling) => void; onCancel: () => void
}) {
  const [suggested] = useState(() => (sizing ? suggestPool(sizing, database) : undefined))
  const [role, setRole] = useState('')
  const [password, setPassword] = useState('')
  const [port, setPort] = useState<number>(() => nextPoolPort(pgPort, pools, poolerPort))
  const [maxConns, setMaxConns] = useState<number>(suggested?.maxConns ?? 20)
  const [maxClients, setMaxClients] = useState<number>(suggested?.maxClients ?? 1000)
  const [replication, setReplication] = useState(0)
  const [pinOff, setPinOff] = useState(false)
  const [maxPinned, setMaxPinned] = useState(0)
  const [rulesText, setRulesText] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const roleOk = SAFE.test(role)
  const parsed = parseRules(rulesText)
  const pinOk = pinOff || (!parsed.error && !maxPinnedError(maxPinned, maxConns))
  const ready = roleOk && password !== '' && port >= 1024 && port <= 65535 && port !== pgPort && port !== poolerPort && maxConns >= 1 && maxClients >= 1 && pinOk &&
    replication >= 0 && replication <= POOL_MAX_REPLICATION

  const submit = async () => {
    setBusy(true)
    setErr(null)
    const pinning = pinOff ? { off: true } : pinningSpec(false, maxPinned, parsed.rules)
    const r = await admin<PGPooling>({
      kind: 'pooling.setup',
      pool: {
        port, role, password, maxConns, maxClients,
        ...(replication > 0 ? { replication } : {}),
        ...(samePinning(pinning, {}) ? {} : { pinning }),
      },
    })
    setBusy(false)
    if (r.error || !r.data) { setErr(r.error?.error ?? 'failed'); return }
    setPassword('')
    onDone(r.data)
  }

  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>A pool for {database}</Text>
        <Text size={FS.meta} c="dimmed">
          Applications connect as this role, with its usual password, to the new port. The pool signs in to Postgres as the same
          role, so permissions and the audit trail still see the application. Argus checks the password before it installs anything.
        </Text>
        <Group gap="md" align="flex-start" wrap="wrap">
          <TextInput label="Role" size="xs" w={200} value={role} onChange={(e) => setRole(e.currentTarget.value)} {...NOT_A_SIGN_IN}
            error={role !== '' && !roleOk ? 'a plain role name: lowercase letters, digits, _' : undefined} />
          <PasswordInput label="Its password" size="xs" w={200} value={password} onChange={(e) => setPassword(e.currentTarget.value)}
            autoComplete="new-password" />
          <NumberInput label="Port" size="xs" w={110} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1024} max={65535} allowDecimal={false} {...NOT_A_SIGN_IN}
            error={port === pgPort ? 'Postgres’s own port' : port === poolerPort ? 'PgBouncer’s port' : undefined} />
        </Group>
        <Group gap="md" align="flex-start" wrap="wrap">
          <SizeInput label="Server connections" value={maxConns} onChange={setMaxConns} max={POOL_MAX_CONNS}
            suggested={suggested?.maxConns} why={suggested?.connsWhy} warning={connsWarning(maxConns, sizing)} />
          <SizeInput label="Application connections" value={maxClients} onChange={setMaxClients} max={POOL_MAX_CLIENTS}
            suggested={suggested?.maxClients} why={suggested?.clientsWhy} />
          <ReplicationInput value={replication} onChange={setReplication} />
        </Group>
        <PinningFields off={pinOff} setOff={setPinOff} maxPinned={maxPinned} setMaxPinned={setMaxPinned}
          rules={rulesText} setRules={setRulesText} maxConns={maxConns} rulesError={parsed.error} />
        <Text size={FS.micro} c="dimmed">
          The pool listens on every interface of the server. Applications on other machines also need the port open: see Network.
          {!suggested && ' Keep server connections well under Postgres’s max_connections.'}
        </Text>
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Group gap="xs">
          <Button size="xs" onClick={() => void submit()} loading={busy} disabled={!ready}>Set up</Button>
          <Button size="xs" variant="default" onClick={onCancel} disabled={busy}>Cancel</Button>
        </Group>
      </Stack>
    </Box>
  )
}

/** A size with its suggestion: the reason stays under it, and a value typed over it is marked as the person's own. */
function SizeInput({ label, value, onChange, max, suggested, why, warning, note }: {
  label: string; value: number; onChange: (n: number) => void; max: number
  suggested?: number; why?: string; warning?: string; note?: React.ReactNode
}) {
  return (
    <Stack gap={4} w={300}>
      <NumberInput size="xs" value={value} onChange={(v) => onChange(Number(v) || 0)} min={1} max={max} allowDecimal={false}
        label={(
          <Group gap={6} component="span" wrap="nowrap">
            <span>{label}</span>
            {suggested !== undefined && value === suggested && <Badge size="xs" variant="light">Suggested</Badge>}
          </Group>
        )}
        error={warning} />
      {why && (
        <Text size={FS.micro} c="dimmed">
          {value !== suggested && suggested !== undefined ? `Suggested ${suggested}. ` : ''}{why}
        </Text>
      )}
      {note && <Text size={FS.micro} c="dimmed">{note}</Text>}
    </Stack>
  )
}

/**
 * Replication connections: a CDC consumer's replication=database stream,
 * which no transaction pool can carry, passed through on a Postgres
 * connection of its own. Zero refuses them.
 */
function ReplicationInput({ value, onChange, note }: { value: number; onChange: (n: number) => void; note?: React.ReactNode }) {
  return (
    <Stack gap={4} w={300}>
      <NumberInput size="xs" label="Replication connections (CDC)" value={value} onChange={(v) => onChange(Number(v) || 0)}
        min={0} max={POOL_MAX_REPLICATION} allowDecimal={false} />
      <Text size={FS.micro} c="dimmed">
        {value > 0
          ? <>For change data capture, such as Hermod. The role needs the REPLICATION attribute, each one holds one of Postgres’s max_wal_senders, and anyone who can sign in to this pool can read the WAL the role may.</>
          : <>0 refuses them. Set it for change data capture, which cannot go through a transaction pool.</>}
        {note && <> {note}</>}
      </Text>
    </Stack>
  )
}

/**
 * Change a pool in place. A new server connection count is applied live on
 * a pool that can reload; application connections and a new password
 * restart it, because they are the listener's and the service's start-up
 * credentials. Only what changed is sent.
 */
function EditForm({ admin, pool, sizing, onDone, onCancel }: {
  admin: AdminPanelProps['admin']; pool: PGPool; sizing?: PGPoolSizing
  onDone: (d: PGPooling) => void; onCancel: () => void
}) {
  const [suggested] = useState(() => (sizing ? suggestPool(sizing, pool.database) : undefined))
  const [maxConns, setMaxConns] = useState(pool.maxConns)
  const [maxClients, setMaxClients] = useState(pool.maxClients)
  const [replication, setReplication] = useState(pool.replication ?? 0)
  const [password, setPassword] = useState('')
  const [pinOff, setPinOff] = useState(!!pool.pinning?.off)
  const [maxPinned, setMaxPinned] = useState(pool.pinning?.maxPinned ?? 0)
  const [rulesText, setRulesText] = useState(() => formatRules(pool.pinning?.always))
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const parsed = parseRules(rulesText)
  const pinning = pinOff ? { off: true } : pinningSpec(false, maxPinned, parsed.rules)
  const connsChanged = maxConns !== pool.maxConns
  const clientsChanged = maxClients !== pool.maxClients
  const replicationChanged = replication !== (pool.replication ?? 0)
  const pinningChanged = !samePinning(pinning, pool.pinning)
  const restarts = clientsChanged || replicationChanged || password !== '' || ((connsChanged || pinningChanged) && !pool.reloadable)
  const pinOk = pinOff || (!parsed.error && !maxPinnedError(maxPinned, maxConns))
  const valid = maxConns >= 1 && maxConns <= POOL_MAX_CONNS && maxClients >= 1 && maxClients <= POOL_MAX_CLIENTS && pinOk &&
    replication >= 0 && replication <= POOL_MAX_REPLICATION
  const ready = valid && (connsChanged || clientsChanged || replicationChanged || pinningChanged || password !== '')

  const changes = [
    connsChanged && `server connections ${pool.maxConns} → ${maxConns}`,
    clientsChanged && `application connections ${pool.maxClients} → ${maxClients}`,
    replicationChanged && `replication connections ${pool.replication ?? 0} → ${replication}`,
    pinningChanged && (pinOff ? 'session pinning off' : 'session pinning settings'),
    password !== '' && 'the role’s new password',
  ].filter(Boolean).join(', ')

  const submit = async () => {
    setBusy(true)
    setErr(null)
    const r = await admin<PGPooling>({
      kind: 'pooling.edit',
      pool: {
        port: pool.port,
        ...(connsChanged ? { maxConns } : {}),
        ...(clientsChanged ? { maxClients } : {}),
        ...(replicationChanged ? { replication } : {}),
        ...(pinningChanged ? { pinning } : {}),
        ...(password ? { password } : {}),
      },
    })
    setBusy(false)
    if (r.error || !r.data) { setErr(r.error?.error ?? 'failed'); return }
    setPassword('')
    onDone(r.data)
  }

  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>Edit the pool on port {pool.port}</Text>
        <Group gap="md" align="flex-start" wrap="wrap">
          <SizeInput label="Server connections" value={maxConns} onChange={setMaxConns} max={POOL_MAX_CONNS}
            suggested={suggested?.maxConns} why={suggested?.connsWhy} warning={connsWarning(maxConns - pool.maxConns, sizing)}
            note={pool.reloadable
              ? <>Was {pool.maxConns}. <b>Applied live</b>: no application is disconnected. Lowering it takes effect as connections come free.</>
              : <>Was {pool.maxConns}. This pool was started by an older agent, so the change <b>restarts it</b> once; after that, changes apply live.</>} />
          <SizeInput label="Application connections" value={maxClients} onChange={setMaxClients} max={POOL_MAX_CLIENTS}
            suggested={suggested?.maxClients} why={suggested?.clientsWhy}
            note={<>Was {pool.maxClients}. Changing this <b>restarts the pool</b>: connected applications reconnect, about a second.</>} />
          <ReplicationInput value={replication} onChange={setReplication}
            note={<>Was {pool.replication ?? 0}. Changing this restarts the pool.</>} />
          <Stack gap={4} w={240}>
            <PasswordInput label="New password for the role" size="xs" value={password} onChange={(e) => setPassword(e.currentTarget.value)}
              autoComplete="new-password" placeholder="unchanged" />
            <Text size={FS.micro} c="dimmed">Only after the role’s password changed in Postgres. Argus checks it first, then restarts the pool.</Text>
          </Stack>
        </Group>
        <PinningFields off={pinOff} setOff={setPinOff} maxPinned={maxPinned} setMaxPinned={setMaxPinned}
          rules={rulesText} setRules={setRulesText} maxConns={maxConns} rulesError={parsed.error}
          note={pool.reloadable ? <b>Applied live.</b> : undefined} />
        {ready && (
          <Text size={FS.meta}>
            Will apply: {changes}, {restarts ? 'with a restart of the pool' : 'live'}. Recorded in the audit trail before it runs.
          </Text>
        )}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Group gap="xs">
          <Button size="xs" onClick={() => void submit()} loading={busy} disabled={!ready}>Save</Button>
          <Button size="xs" variant="default" onClick={onCancel} disabled={busy}>Cancel</Button>
        </Group>
      </Stack>
    </Box>
  )
}
