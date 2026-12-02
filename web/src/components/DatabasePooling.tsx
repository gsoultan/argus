import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Code, Group, Loader, NumberInput, PasswordInput, ScrollArea, Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { IconPlus, IconRefresh, IconTrash } from '@tabler/icons-react'
import { AnchorLink } from '~/components/links'
import { FS, SP } from '~/theme'
import { PanelFrame, SAFE, type AdminPanelProps } from '~/components/DatabaseAdmin'

/*
The Pooling panel for Postgres: argus-dbproxy pools on this database's
server, live, and setting one up or removing one. Each pool is one role on
one port; applications connect to it with the role's usual password and
reach Postgres as that role, through at most "server connections" real
connections however many of them connect.

Setup and remove are admin operations (pooling.setup, pooling.remove):
recorded before they run, with the password redacted. The agent proves the
password before it writes anything, and signs in through the new pool
before it calls it done; a pool that does not work is taken away again.
*/

export interface PGPool {
  port: number
  database: string
  role: string
  maxConns: number
  maxClients: number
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
}

export interface PGPooling {
  supported: boolean
  why?: string
  /** Why it cannot run, as a code (tunnel.Pooling*); an older agent sends why alone. */
  reason?: PoolingReason
  pools: PGPool[]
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
  elsewhere: { fix: 'A pool runs on the database’s own server. Add that server’s Postgres to Argus and set the pool up there.', server: false },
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

export function PoolingPanel(props: PoolingPanelProps) {
  const { narrow, onBack, admin, level, hostname, database, pgPort, poolerPort = 0, assetId } = props
  const [data, setData] = useState<PGPooling | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [adding, setAdding] = useState(false)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])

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
              {data.pools.length > 0 && <PoolTable pools={data.pools} hostname={hostname} narrow={narrow} busy={busy} onRemove={remove} />}
              {adding ? (
                <SetupForm admin={admin} pgPort={pgPort} poolerPort={poolerPort} pools={data.pools} database={database}
                  onDone={(d) => { setData(d); setAdding(false) }} onCancel={() => setAdding(false)} />
              ) : (
                <Group>
                  <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setAdding(true)} disabled={level !== 'dba'}>Set up a pool</Button>
                </Group>
              )}
            </>
          )}
        </Stack>
      </ScrollArea>
    </PanelFrame>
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

function PoolTable({ pools, hostname, narrow, busy, onRemove }: {
  pools: PGPool[]; hostname: string; narrow: boolean; busy: boolean; onRemove: (port: number) => void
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
          <Table.Th />
        </Table.Tr>
      </Table.Thead>
      <Table.Tbody>
        {pools.map((p) => (
          <Table.Tr key={p.port}>
            <Table.Td>
              <Text size={FS.meta} fw={600}>{p.role} on port {p.port}</Text>
              {!narrow && <Code fz={FS.micro}>postgres://{p.role}@{hostname}:{p.port}/{p.database}</Code>}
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
            <Table.Td>
              {confirm === p.port ? (
                <Group gap={4} wrap="nowrap">
                  <Button size="compact-xs" color="rose" loading={busy} onClick={() => { setConfirm(null); onRemove(p.port) }}>Remove</Button>
                  <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep</Button>
                </Group>
              ) : (
                <Tooltip label="Stop this pool and remove it from the server. Applications using its port lose their connection." withArrow multiline w={260}>
                  <ActionIcon variant="subtle" color="rose" aria-label={`Remove the pool on port ${p.port}`} onClick={() => setConfirm(p.port)}><IconTrash size={14} /></ActionIcon>
                </Tooltip>
              )}
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  )
}

function SetupForm({ admin, pgPort, poolerPort, pools, database, onDone, onCancel }: {
  admin: AdminPanelProps['admin']; pgPort: number; poolerPort: number; pools: PGPool[]; database: string
  onDone: (d: PGPooling) => void; onCancel: () => void
}) {
  const [role, setRole] = useState('')
  const [password, setPassword] = useState('')
  const [port, setPort] = useState<number>(() => nextPoolPort(pgPort, pools, poolerPort))
  const [maxConns, setMaxConns] = useState<number>(20)
  const [maxClients, setMaxClients] = useState<number>(1000)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const roleOk = SAFE.test(role)
  const ready = roleOk && password !== '' && port >= 1024 && port <= 65535 && port !== pgPort && port !== poolerPort && maxConns >= 1 && maxClients >= 1

  const submit = async () => {
    setBusy(true)
    setErr(null)
    const r = await admin<PGPooling>({ kind: 'pooling.setup', pool: { port, role, password, maxConns, maxClients } })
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
          <TextInput label="Role" size="xs" w={200} value={role} onChange={(e) => setRole(e.currentTarget.value)}
            error={role !== '' && !roleOk ? 'a plain role name: lowercase letters, digits, _' : undefined} />
          <PasswordInput label="Its password" size="xs" w={200} value={password} onChange={(e) => setPassword(e.currentTarget.value)}
            autoComplete="new-password" />
          <NumberInput label="Port" size="xs" w={110} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1024} max={65535} allowDecimal={false}
            error={port === pgPort ? 'Postgres’s own port' : port === poolerPort ? 'PgBouncer’s port' : undefined} />
          <NumberInput label="Server connections" size="xs" w={150} value={maxConns} onChange={(v) => setMaxConns(Number(v) || 0)} min={1} max={500} allowDecimal={false} />
          <NumberInput label="Application connections" size="xs" w={170} value={maxClients} onChange={(v) => setMaxClients(Number(v) || 0)} min={1} max={20000} allowDecimal={false} />
        </Group>
        <Text size={FS.micro} c="dimmed">
          The pool listens on every interface of the server. Applications on other machines also need the port open: see Network.
          Keep server connections well under Postgres’s max_connections.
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
