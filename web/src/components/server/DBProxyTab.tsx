import { useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Card, Checkbox, Code, Group, NumberInput, PasswordInput, ScrollArea, SegmentedControl, Select, Skeleton,
  Stack, Table, Text, Textarea, TextInput, Tooltip,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconPencil, IconPlus, IconTrash } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { PoolerMetricsView } from '~/components/PoolerMetrics'
import { POOLING_FIX, POOL_MAX_CLIENTS, POOL_MAX_CONNS, POOL_MAX_REPLICATION } from '~/components/DatabasePooling'
import { SAFE } from '~/components/DatabaseAdmin'
import {
  DBPROXY_MAX_ROUTES, DBPROXY_NAME, DBPROXY_PORT_DEFAULT, DBPROXY_REHEARSE_PORT, PGBOUNCER_WATCH_MINUTES, POOLER_AUTH_ROLE, SSL_MODES, isLoopback, parseReplicas, readNameOf,
  answerError, type DBProxy, type DBProxyRequest, type PgBouncerFound, type PortHolder, type DBProxyRoute, type DBProxyRouteInput, type DBProxyServer, type SSLMode,
} from '~/lib/dbProxyApi'
import { dbProxyQuery, useChangeDBProxy } from '~/lib/dbProxyQueries'
import { isConfigured } from '~/lib/live'
import { FS, SP } from '~/theme'
import type { Asset } from '~/types/domain'
import { NOT_A_SIGN_IN } from '~/lib/autofill'
import { ReplacePgBouncer, pgBouncerAnchor } from '~/components/server/ReplacePgBouncer'

/**
 * Pooling on this server: argus-dbproxy as one pool for the whole server,
 * in front of this server's own Postgres databases, Postgres databases on
 * other servers and their replicas, or both. A database here can take any
 * user: each application signs in as its own role, checked against Postgres
 * through the pool's lookup role, as PgBouncer's auth_user does. Each database has a name
 * applications ask for, which always reaches whichever server is its primary
 * now, and with replicas a read name spread over them. Adding, changing or
 * removing a database is applied without dropping a connection.
 *
 * Admins only, like adding a database. The role's password is typed here,
 * sent once, and kept by the proxy's server alone.
 */
export function DBProxyTab({ asset }: { asset: Asset }) {
  const { data: ans, isLoading, error } = useQuery(dbProxyQuery(asset.id))

  if (!isConfigured()) {
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          A database proxy runs through this server&apos;s agent, from a control plane. Connect this console to Argus to set one up.
        </Text>
      </Card>
    )
  }
  if (error) {
    return (
      <Alert color="rose" title="The database proxy could not be read">
        <Text size={FS.body}>{error instanceof Error ? error.message : String(error)}</Text>
      </Alert>
    )
  }
  if (isLoading || !ans) return <Skeleton h={240} />
  if (ans.state !== 'ok' || !ans.result) {
    return (
      <Alert color="amber" title="The agent could not be asked" data-testid="dbproxy-unreachable">
        <Text size={FS.body}>{ans.error}</Text>
        {ans.state === 'failed' && (
          <Text size={FS.meta} mt={SP.tight}>An agent from before the database proxy cannot answer this: update it from the Agent tab.</Text>
        )}
      </Alert>
    )
  }
  const res = ans.result
  if (!res.supported) {
    const fix = res.reason ? POOLING_FIX[res.reason] : undefined
    return (
      <Card padding="md" data-testid="dbproxy-unsupported">
        <Stack gap={SP.tight}>
          <Text size={FS.body} fw={600}>A database proxy can’t run on this server</Text>
          {res.why && <Text size={FS.body}>{res.why.charAt(0).toUpperCase() + res.why.slice(1)}.</Text>}
          {fix && res.reason !== 'elsewhere' && <Text size={FS.meta} c="dimmed">{fix.fix}</Text>}
        </Stack>
      </Card>
    )
  }
  return <Proxies asset={asset} proxies={res.proxies} bouncers={res.pgbouncers ?? []} />
}

function Proxies({ asset, proxies, bouncers }: { asset: Asset; proxies: DBProxy[]; bouncers: PgBouncerFound[] }) {
  const [creating, setCreating] = useState(false)
  return (
    <Stack gap="md">
      {bouncers.map((b) => <ReplacePgBouncer key={b.config} asset={asset} bouncer={b} proxies={proxies} />)}
      <SectionCard
        title="Pooling"
        description={
          'One pool for the whole server, in PgBouncer’s place: this server’s own databases and databases on other servers. ' +
          'Applications connect here and name a database; a database’s name reaches whichever of its servers is the primary now, ' +
          'and its read name spreads over its replicas.'
        }
        action={!creating && (
          <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setCreating(true)}>
            {proxies.length ? 'Another pool' : 'Set up pooling'}
          </Button>
        )}
      >
        <Stack gap="sm">
          {proxies.length === 0 && !creating && (
            <Text size={FS.body} c="dimmed" data-testid="dbproxy-none">No pool runs on this server yet.</Text>
          )}
          {creating && <CreateForm asset={asset} taken={proxies.map((p) => p.port)} bouncers={bouncers} onDone={() => setCreating(false)} />}
          <Text size={FS.micro} c="dimmed">
            Each query crosses one more network hop: about 0.1 to 0.5 ms within one zone. For several proxies behind one address,
            put a TCP load balancer in front of them.
          </Text>
        </Stack>
      </SectionCard>
      {proxies.map((p) => <ProxyCard key={p.port} asset={asset} proxy={p} />)}
    </Stack>
  )
}

/* ── One proxy ───────────────────────────────────────────────────────────── */

function ProxyCard({ asset, proxy: p }: { asset: Asset; proxy: DBProxy }) {
  const change = useChangeDBProxy(asset.id)
  const [adding, setAdding] = useState(false)
  const [editing, setEditing] = useState<string | null>(null)
  const [confirm, setConfirm] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const run = (req: DBProxyRequest) => {
    setErr(null)
    change.mutate(req, { onSuccess: (a) => setErr(answerError(a)), onError: (e) => setErr(e.message) })
  }
  const full = p.routes.length >= DBPROXY_MAX_ROUTES
  return (
    <SectionCard
      title={`Pool on port ${p.port}`}
      badge={<ProxyState proxy={p} />}
      description={
        `${p.running ? `${p.clients} of up to ${p.maxClients}` : `Up to ${p.maxClients}`} application connections` +
        `${p.clientTls ? ', TLS offered' : ''}` +
        `${p.socket ? `, also on ${p.socket}` : ''}` +
        `${(p.replication ?? 0) > 0 ? `, ${p.replication} replication connections (CDC) passed through` : ''}.`
      }
      action={
        <Group gap={SP.tight} wrap="nowrap">
          {!adding && (
            <Tooltip label={full ? `At most ${DBPROXY_MAX_ROUTES} databases on one pool` : 'Add a database on this server or another'} withArrow>
              <Button size="xs" variant="default" leftSection={<IconPlus size={14} />} disabled={full}
                onClick={() => { setAdding(true); setEditing(null) }}>
                Add a database
              </Button>
            </Tooltip>
          )}
          {confirm ? (
            <>
              <Button size="compact-xs" color="rose" loading={change.isPending}
                onClick={() => { setConfirm(false); run({ op: 'delete', port: p.port }) }}>
                Remove
              </Button>
              <Button size="compact-xs" variant="default" onClick={() => setConfirm(false)}>Keep</Button>
            </>
          ) : (
            <Tooltip label="Stop this pool and remove it. Applications connected to it lose their connection." withArrow multiline w={260}>
              <ActionIcon variant="subtle" color="rose" aria-label={`Remove the pool on port ${p.port}`} onClick={() => setConfirm(true)}>
                <IconTrash size={14} />
              </ActionIcon>
            </Tooltip>
          )}
        </Group>
      }
    >
      <Stack gap="sm">
        {p.error && !p.running && p.routes.length > 0 && <Text size={FS.meta} c="rose">{p.error}</Text>}
        {p.routes.length === 0 && !adding && (
          <Text size={FS.body} c="dimmed">No database yet. The pool starts with the first one you add.</Text>
        )}
        <LookupPanel asset={asset} proxy={p} />
        <Limits asset={asset} proxy={p} />
        {p.routes.length > 0 && (
          <RouteTable proxy={p} hostname={asset.hostname} busy={change.isPending}
            onEdit={(name) => { setEditing(name); setAdding(false) }}
            onRemove={(name) => run({ op: 'route.remove', port: p.port, route: { name } })} />
        )}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        {editing !== null && p.routes.some((r) => r.name === editing) && (
          <RouteForm key={editing} asset={asset} proxy={p} route={p.routes.find((r) => r.name === editing)} onDone={() => setEditing(null)} />
        )}
        {adding && <RouteForm asset={asset} proxy={p} onDone={() => setAdding(false)} />}
        {p.routes.length > 0 && <PoolerMetricsView assetId={asset.id} port={p.port} what="proxy" />}
      </Stack>
    </SectionCard>
  )
}

function ProxyState({ proxy: p }: { proxy: DBProxy }) {
  if (p.routes.length === 0) return <Badge size="sm" variant="light" color="slate">waiting for a database</Badge>
  if (!p.running) {
    return (
      <Tooltip label={p.error} withArrow multiline w={280} disabled={!p.error}>
        <Badge size="sm" variant="light" color="rose">not running</Badge>
      </Tooltip>
    )
  }
  const waiting = p.routes.reduce((n, r) => n + r.waiting + (r.read?.waiting ?? 0), 0)
  return waiting > 0
    ? <Badge size="sm" variant="light" color="amber">{waiting} waiting</Badge>
    : <Badge size="sm" variant="light" color="teal">running</Badge>
}

export { answerError }

const SSL_LABEL: Record<SSLMode, string> = Object.fromEntries(SSL_MODES.map((m) => [m.value, m.label])) as Record<SSLMode, string>

function RouteTable({ proxy: p, hostname, busy, onEdit, onRemove }: {
  proxy: DBProxy; hostname: string; busy: boolean; onEdit: (name: string) => void; onRemove: (name: string) => void
}) {
  const [confirm, setConfirm] = useState<string | null>(null)
  return (
    <ScrollArea type="auto">
      <Table verticalSpacing={6} fz={FS.meta} miw={760}>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>Database</Table.Th>
            <Table.Th>Servers</Table.Th>
            <Table.Th>Server connections</Table.Th>
            <Table.Th>Encryption</Table.Th>
            <Table.Th />
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {p.routes.map((r) => (
            <Table.Tr key={r.name} data-testid={`dbproxy-route-${r.name}`}>
              <Table.Td>
                <Group gap={SP.tight} wrap="nowrap">
                  <Text size={FS.meta} fw={600}>{r.name}</Text>
                  {r.anyUser && (
                    <Tooltip label="Each application signs in as its own role, checked against Postgres" withArrow>
                      <Badge size="xs" variant="light" color="azure">any user</Badge>
                    </Tooltip>
                  )}
                </Group>
                <Code fz={FS.micro}>postgres://{r.anyUser ? '<role>' : r.role}@{hostname}:{p.port}/{r.name}</Code>
                {r.anyUser && p.running && (r.users ?? 0) > 0 && (
                  <Text size={FS.micro} c="dimmed">{r.users} {r.users === 1 ? 'role' : 'roles'} connected so far</Text>
                )}
                {r.readName && (
                  <Text size={FS.micro} c="dimmed">reads: <Code fz={FS.micro}>{r.readName}</Code></Text>
                )}
                {r.database !== r.name && <Text size={FS.micro} c="dimmed">{r.database} on the server</Text>}
              </Table.Td>
              <Table.Td><Servers route={r} /></Table.Td>
              <Table.Td>
                <Text size={FS.meta}>{p.running ? `${r.inUse} busy, ${r.idle} idle, of ${r.maxConns}` : `up to ${r.maxConns}`}</Text>
                {r.readName && (
                  <Text size={FS.micro} c="dimmed">
                    reads: {p.running && r.read ? `${r.read.inUse} busy, ${r.read.idle} idle, of ${r.readMaxConns}` : `up to ${r.readMaxConns}`}
                  </Text>
                )}
              </Table.Td>
              <Table.Td>
                <Text size={FS.meta} c={r.sslmode === 'disable' ? 'amber' : undefined}>{SSL_LABEL[r.sslmode] ?? r.sslmode}</Text>
                {r.hasCa && <Text size={FS.micro} c="dimmed">with its own CA</Text>}
              </Table.Td>
              <Table.Td>
                {confirm === r.name ? (
                  <Group gap={SP.tight} wrap="nowrap">
                    <Button size="compact-xs" color="rose" loading={busy} onClick={() => { setConfirm(null); onRemove(r.name) }}>Remove</Button>
                    <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep</Button>
                  </Group>
                ) : (
                  <Group gap={SP.hair} wrap="nowrap">
                    <Tooltip label="Change its servers, connections, encryption or the role’s password" withArrow>
                      <ActionIcon variant="subtle" aria-label={`Edit ${r.name}`} onClick={() => onEdit(r.name)}><IconPencil size={14} /></ActionIcon>
                    </Tooltip>
                    <Tooltip label="Remove this database from the proxy. Applications using its name lose their connection." withArrow multiline w={260}>
                      <ActionIcon variant="subtle" color="rose" aria-label={`Remove ${r.name}`} onClick={() => setConfirm(r.name)}><IconTrash size={14} /></ActionIcon>
                    </Tooltip>
                  </Group>
                )}
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </ScrollArea>
  )
}

/** Each server of a database with what the proxy last learnt of it. */
function Servers({ route: r }: { route: DBProxyRoute }) {
  const known = new Map((r.servers ?? []).map((s) => [s.address, s]))
  const all = [`${r.host}:${r.port}`, ...(r.replicas ?? [])]
  return (
    <Stack gap={SP.hair}>
      {all.map((a) => (
        <Group key={a} gap={SP.tight} wrap="nowrap">
          <Text size={FS.meta} ff="monospace">{isLoopback(r.host) && a === `${r.host}:${r.port}` ? `this server, port ${r.port}` : a}</Text>
          <ServerBadge server={known.get(a)} />
        </Group>
      ))}
    </Stack>
  )
}

function ServerBadge({ server: s }: { server?: DBProxyServer }) {
  if (!s) return null
  if (s.down) return <Badge size="xs" variant="light" color="rose">down</Badge>
  if (s.role === 'primary') return <Badge size="xs" variant="light" color="teal">primary</Badge>
  if (s.role === 'standby') return <Badge size="xs" variant="light" color="azure">replica</Badge>
  return <Badge size="xs" variant="light" color="slate">not reached yet</Badge>
}

/* ── Limits ──────────────────────────────────────────────────────────────── */

/**
 * What the pool may open: application connections, which the pool's
 * listener holds (a change restarts it), and the server connections its
 * databases on this server may open to the local Postgres in all.
 */
function Limits({ asset, proxy: p }: { asset: Asset; proxy: DBProxy }) {
  const change = useChangeDBProxy(asset.id)
  const [open, setOpen] = useState(false)
  const [maxClients, setMaxClients] = useState(p.maxClients)
  const [err, setErr] = useState<string | null>(null)
  const local = p.routes.filter((r) => isLoopback(r.host))
  const fixed = local.filter((r) => !r.anyUser).reduce((n, r) => n + r.maxConns + (r.readMaxConns ?? 0), 0)
  const perRole = local.filter((r) => r.anyUser).reduce((n, r) => n + r.maxConns, 0)
  const save = () => {
    setErr(null)
    change.mutate({ op: 'settings', port: p.port, maxClients }, {
      onSuccess: (a) => { const e = answerError(a); setErr(e); if (!e) setOpen(false) },
      onError: (e) => setErr(e.message),
    })
  }
  return (
    <Box data-testid="dbproxy-limits">
      <Group gap={SP.tight} wrap="wrap">
        <Text size={FS.meta} fw={600}>Limits</Text>
        <Text size={FS.meta} c="dimmed">
          Up to {p.maxClients} application connections.
          {local.length > 0 && ` To this server’s Postgres: up to ${fixed > 0 ? `${fixed} server connections` : ''}` +
            `${fixed > 0 && perRole > 0 ? ', plus ' : ''}${perRole > 0 ? `${perRole} for each role signed in` : ''}.`}
        </Text>
        {!open && <Button size="compact-xs" variant="default" onClick={() => setOpen(true)}>Change</Button>}
      </Group>
      {open && (
        <Stack gap={SP.cozy} mt={SP.tight}>
          <NumberInput label="Application connections" size="xs" w={220} value={maxClients} onChange={(v) => setMaxClients(Number(v) || 0)}
            min={1} max={POOL_MAX_CLIENTS} allowDecimal={false} />
          <Text size={FS.micro} c="amber">The pool restarts to take it: applications connected now reconnect, as after a PgBouncer restart.</Text>
          {err && <Text size={FS.meta} c="rose">{err}</Text>}
          <Group gap="xs">
            <Button size="xs" loading={change.isPending} disabled={maxClients < 1 || maxClients > POOL_MAX_CLIENTS || maxClients === p.maxClients}
              onClick={save}>Save and restart</Button>
            <Button size="xs" variant="default" onClick={() => setOpen(false)} disabled={change.isPending}>Cancel</Button>
          </Group>
        </Stack>
      )}
    </Box>
  )
}

/* ── Who may sign in ─────────────────────────────────────────────────────── */

/**
 * The pool's lookup role: how a database that takes any user checks each
 * application against Postgres, as PgBouncer's auth_user does. The role must
 * be a member of argus_pgbouncer, which may run argus_auth.pgbouncer_lookup;
 * that answers only for the people Argus made and the application roles it
 * was told of.
 */
function LookupPanel({ asset, proxy: p }: { asset: Asset; proxy: DBProxy }) {
  const change = useChangeDBProxy(asset.id)
  const [open, setOpen] = useState(false)
  const [role, setRole] = useState(p.lookup?.role ?? '')
  const [port, setPort] = useState(p.lookup?.port ?? 5432)
  const [database, setDatabase] = useState(p.lookup?.database ?? 'postgres')
  const [password, setPassword] = useState('')
  const [err, setErr] = useState<string | null>(null)
  const needed = p.routes.some((r) => r.anyUser)
  const run = (req: DBProxyRequest) => {
    setErr(null)
    change.mutate(req, {
      onSuccess: (a) => { const e = answerError(a); setErr(e); if (!e) { setPassword(''); setOpen(false) } },
      onError: (e) => setErr(e.message),
    })
  }
  const roleErr = role === '' || SAFE.test(role) ? undefined : 'a plain role name: lowercase letters, digits, _'
  return (
    <Box data-testid="dbproxy-lookup">
      <Group gap={SP.tight} wrap="wrap">
        <Text size={FS.meta} fw={600}>Who may sign in</Text>
        <Text size={FS.meta} c="dimmed">
          {p.lookup
            ? `Any user, checked against Postgres on port ${p.lookup.port ?? 5432} as ${p.lookup.role}.`
            : 'Only the role each database names. Set a lookup role to let every application sign in as itself.'}
        </Text>
        {!open && (
          <Button size="compact-xs" variant="default" onClick={() => setOpen(true)}>{p.lookup ? 'Change' : 'Set a lookup role'}</Button>
        )}
        {!open && p.lookup && (
          <Tooltip label={needed ? 'A database here takes any user and needs it' : 'Only the role each database names may sign in'} withArrow>
            <Button size="compact-xs" variant="subtle" color="rose" disabled={needed} loading={change.isPending}
              onClick={() => run({ op: 'lookup.clear', port: p.port })}>Clear</Button>
          </Tooltip>
        )}
      </Group>
      {open && (
        <Stack gap={SP.cozy} mt={SP.tight}>
          <Text size={FS.micro} c="dimmed">
            A login role that is a member of <Code fz={FS.micro}>{POOLER_AUTH_ROLE}</Code>, in a database where Argus set up PgBouncer sign-in
            (<Code fz={FS.micro}>GRANT {POOLER_AUTH_ROLE} TO {role || 'pool_lookup'};</Code>). PgBouncer’s auth_user works as it is.
            The lookup answers only for the people Argus made and the application roles it knows.
          </Text>
          <Group gap="md" align="flex-start" wrap="wrap">
            <TextInput label="Lookup role" size="xs" w={200} value={role} onChange={(e) => setRole(e.currentTarget.value)} error={roleErr} {...NOT_A_SIGN_IN} />
            <PasswordInput label="Lookup role’s password" size="xs" w={220} value={password} onChange={(e) => setPassword(e.currentTarget.value)}
              autoComplete="new-password" />
            <NumberInput label="Postgres port" size="xs" w={120} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1} max={65535} allowDecimal={false} />
            <TextInput label="Database with the lookup" size="xs" w={200} value={database} onChange={(e) => setDatabase(e.currentTarget.value)} {...NOT_A_SIGN_IN} />
          </Group>
          {err && <Text size={FS.meta} c="rose">{err}</Text>}
          <Group gap="xs">
            <Button size="xs" loading={change.isPending} disabled={!role || !!roleErr || !password || !database.trim() || port < 1}
              onClick={() => run({ op: 'lookup.set', port: p.port, lookup: { role, port, database: database.trim() }, password })}>
              Check and save
            </Button>
            <Button size="xs" variant="default" onClick={() => setOpen(false)} disabled={change.isPending}>Cancel</Button>
          </Group>
        </Stack>
      )}
      {!open && err && <Text size={FS.meta} c="rose">{err}</Text>}
    </Box>
  )
}

/* ── Forms ───────────────────────────────────────────────────────────────── */

function CreateForm({ asset, taken, bouncers, onDone }: { asset: Asset; taken: number[]; bouncers: PgBouncerFound[]; onDone: () => void }) {
  const change = useChangeDBProxy(asset.id)
  const [port, setPort] = useState(() => {
    let n = DBPROXY_PORT_DEFAULT
    while (taken.includes(n)) n++
    return n
  })
  const [maxClients, setMaxClients] = useState(1000)
  const [clientTls, setClientTls] = useState(true)
  const [replication, setReplication] = useState(0)
  const [socket, setSocket] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const portErr = port < 1024 || port > 65535 ? 'between 1024 and 65535' : taken.includes(port) ? 'a proxy has it' : undefined
  // A PgBouncer on this port is replaced through its own card, which keeps
  // it serving until the cutover and keeps a way back.
  const bouncer = bouncers.find((b) => b.port === port && !b.replaced)
  const ready = !portErr && !bouncer && maxClients >= 1 && maxClients <= POOL_MAX_CLIENTS && replication >= 0 && replication <= POOL_MAX_REPLICATION
  const submit = () => {
    setErr(null)
    change.mutate(
      { op: 'create', port, maxClients, ...(clientTls ? { clientTls } : {}), ...(replication > 0 ? { replication } : {}), ...(socket ? { socket } : {}) },
      { onSuccess: (a) => { const e = answerError(a); setErr(e ? portAdvice(e, a.result?.portHolder) : null); if (!e) onDone() }, onError: (e) => setErr(e.message) },
    )
  }
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>A pool on this server</Text>
        <Group gap="md" align="flex-start" wrap="wrap">
          <NumberInput label="Port" size="xs" w={110} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1024} max={65535}
            allowDecimal={false} error={portErr} />
          <Stack gap={SP.tight} w={240}>
            <NumberInput label="Application connections" size="xs" value={maxClients} onChange={(v) => setMaxClients(Number(v) || 0)}
              min={1} max={POOL_MAX_CLIENTS} allowDecimal={false} />
            <Text size={FS.micro} c="dimmed">Across every database on it. Each costs the proxy a few kilobytes.</Text>
          </Stack>
          <Stack gap={SP.tight} w={240}>
            <NumberInput label="Replication connections (CDC)" size="xs" value={replication} onChange={(v) => setReplication(Number(v) || 0)}
              min={0} max={POOL_MAX_REPLICATION} allowDecimal={false} />
            <Text size={FS.micro} c="dimmed">0 refuses them. Each goes to the primary on a connection of its own.</Text>
          </Stack>
        </Group>
        <Checkbox size="xs" label="Offer TLS to applications" checked={clientTls} onChange={(e) => setClientTls(e.currentTarget.checked)}
          description="With a certificate the agent makes for this pool. Applications on other machines should use it." />
        <Checkbox size="xs" label="Also listen on Postgres’s socket" checked={socket} onChange={(e) => setSocket(e.currentTarget.checked)}
          description={`/run/postgresql/.s.PGSQL.${port || 'port'}, where applications on this server find PgBouncer today. Only when this server runs Postgres.`} />
        <Text size={FS.micro} c="dimmed">
          The pool listens on every interface. Applications on other machines also need the port open: see Firewall.
        </Text>
        {bouncer && (
          <Alert color="azure" title={`PgBouncer serves port ${port}`} data-testid="dbproxy-port-pgbouncer">
            <Stack gap={SP.tight}>
              <Text size={FS.meta}>
                The pool takes its place from the PgBouncer card above. Rehearse starts the pool beside PgBouncer on port {DBPROXY_REHEARSE_PORT};
                Cut over then lets PgBouncer finish its transactions, stops it, and moves the pool onto port {port}
                {bouncer.socket ? ' and its socket' : ''}. For {PGBOUNCER_WATCH_MINUTES} minutes Argus puts PgBouncer back if the pool stops
                answering, and Roll back does the same at any time.
              </Text>
              <Group gap="xs">
                <Button size="xs" onClick={() => { onDone(); document.getElementById(pgBouncerAnchor(port))?.scrollIntoView({ behavior: 'smooth' }) }}>
                  Replace PgBouncer
                </Button>
                <Text size={FS.micro} c="dimmed">Or choose another port for a pool beside it.</Text>
              </Group>
            </Stack>
          </Alert>
        )}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Group gap="xs">
          <Button size="xs" onClick={submit} loading={change.isPending} disabled={!ready}>Set up</Button>
          <Button size="xs" variant="default" onClick={onDone} disabled={change.isPending}>Cancel</Button>
        </Group>
      </Stack>
    </Box>
  )
}

/** A refused port, with what to do about what holds it. */
function portAdvice(err: string, h?: PortHolder): string {
  if (!h) return err
  if (h.process === 'pgbouncer') {
    return `${err}. Argus could not read that PgBouncer’s configuration, so it cannot replace it step by step: stop it with ` +
      `“systemctl disable --now ${h.unit || 'pgbouncer'}”, then set up the pool here, or choose another port.`
  }
  if (h.process.startsWith('argus-dbproxy')) return `${err}. An Argus pool already has it: see Database › Pooling, or choose another port.`
  return `${err}. Stop it first, or choose another port.`
}

/**
 * Add a database, or change one: only what changed is sent. Every server is
 * checked from this server before anything is written, and the change is
 * applied without dropping a connection.
 */
function RouteForm({ asset, proxy, route, onDone }: { asset: Asset; proxy: DBProxy; route?: DBProxyRoute; onDone: () => void }) {
  const change = useChangeDBProxy(asset.id)
  const editing = !!route
  // Where the database is: this server's own Postgres, or another server.
  const [here, setHere] = useState(route ? isLoopback(route.host) : true)
  // On this server, every application may sign in as itself.
  const [anyUser, setAnyUser] = useState(route ? !!route.anyUser : !!proxy.lookup)
  const [name, setName] = useState(route?.name ?? '')
  const [host, setHost] = useState(route?.host ?? '')
  const [port, setPort] = useState(route?.port ?? 5432)
  const [database, setDatabase] = useState(route?.database ?? '')
  const [role, setRole] = useState(route?.role ?? '')
  const [password, setPassword] = useState('')
  const [replicasText, setReplicasText] = useState((route?.replicas ?? []).join('\n'))
  const [readName, setReadName] = useState(route?.readName ?? '')
  const [maxConns, setMaxConns] = useState(route?.maxConns ?? 20)
  const [readMaxConns, setReadMaxConns] = useState(route?.readMaxConns ?? 0)
  const [sslmode, setSSLMode] = useState<SSLMode>(route?.sslmode ?? (here ? 'disable' : 'require'))
  const where = (v: string) => {
    const h = v === 'here'
    setHere(h)
    setHost(h ? '127.0.0.1' : '')
    setSSLMode(h ? 'disable' : 'require')
    if (!h) setAnyUser(false)
    else setAnyUser(!!proxy.lookup)
  }
  const hostNow = here && !editing ? '127.0.0.1' : host.trim()
  const asAny = here && anyUser
  const [caCert, setCACert] = useState('')
  const [err, setErr] = useState<string | null>(null)

  const replicas = parseReplicas(replicasText)
  const names = new Set(proxy.routes.filter((r) => r.name !== route?.name).flatMap((r) => [r.name, r.readName ?? '']))
  const shownRead = readName.trim() || (name ? readNameOf(name.trim()) : '')
  const nameErr = editing || name === '' ? undefined
    : !DBPROXY_NAME.test(name.trim()) ? 'letters, digits, _ and -, starting with a letter or _'
      : names.has(name.trim()) ? 'this proxy has that name' : undefined
  const readErr = replicas.replicas.length === 0 || readName === '' ? undefined
    : !DBPROXY_NAME.test(readName.trim()) || readName.trim() === name.trim() ? 'a plain name, not the database’s own'
      : names.has(readName.trim()) ? 'this proxy has that name' : undefined
  const roleErr = editing || asAny || role === '' || SAFE.test(role) ? undefined : 'a plain role name: lowercase letters, digits, _'
  const caErr = caCert.trim() && !caCert.includes('-----BEGIN CERTIFICATE-----') ? 'a PEM certificate' : undefined

  const sameReplicas = (route?.replicas ?? []).join('\n') === replicas.replicas.join('\n')
  const spec: DBProxyRouteInput = editing
    ? {
        name: route.name,
        ...(hostNow !== route.host ? { host: hostNow } : {}),
        ...(port !== route.port ? { port } : {}),
        ...(database.trim() !== route.database ? { database: database.trim() } : {}),
        ...(sslmode !== route.sslmode ? { sslmode } : {}),
        ...(caCert.trim() ? { caCert: caCert.trim() } : {}),
        ...(maxConns !== route.maxConns ? { maxConns } : {}),
        ...(!sameReplicas ? { replicas: replicas.replicas, replicasSet: true } : {}),
        ...(readName.trim() !== (route.readName ?? '') && readName.trim() ? { readName: readName.trim() } : {}),
        ...(readMaxConns !== (route.readMaxConns ?? 0) && readMaxConns > 0 ? { readMaxConns } : {}),
      }
    : {
        name: name.trim(), host: hostNow, port, database: database.trim(), sslmode, maxConns,
        ...(asAny ? { anyUser: true } : { role }),
        ...(caCert.trim() ? { caCert: caCert.trim() } : {}),
        ...(replicas.replicas.length ? { replicas: replicas.replicas } : {}),
        ...(readName.trim() ? { readName: readName.trim() } : {}),
        ...(readMaxConns > 0 ? { readMaxConns } : {}),
      }
  const changed = Object.keys(spec).length > 1 || password !== ''
  const valid = !nameErr && !readErr && !roleErr && !caErr && !replicas.error && port >= 1 && port <= 65535 &&
    maxConns >= 1 && maxConns <= POOL_MAX_CONNS && readMaxConns >= 0 && readMaxConns <= POOL_MAX_CONNS && hostNow !== '' && database.trim() !== ''
  const ready = valid && (editing ? changed : name.trim() !== '' && (asAny || (role !== '' && password !== '')))

  const submit = () => {
    setErr(null)
    const req: DBProxyRequest = editing
      ? { op: 'route.edit', port: proxy.port, route: spec, ...(password ? { password } : {}) }
      : { op: 'route.add', port: proxy.port, route: spec, ...(asAny ? {} : { password }) }
    change.mutate(req, {
      onSuccess: (a) => { const e = answerError(a); setErr(e); if (!e) { setPassword(''); onDone() } },
      onError: (e) => setErr(e.message),
    })
  }
  const mode = SSL_MODES.find((m) => m.value === sslmode)

  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }} data-testid="dbproxy-route-form">
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>{editing ? `Change ${route.name}` : `A database behind port ${proxy.port}`}</Text>
        {!editing && (
          <Group gap="md" align="flex-start" wrap="wrap">
            <Stack gap={SP.hair}>
              <Text size={FS.meta} fw={500}>Where it is</Text>
              <SegmentedControl size="xs" value={here ? 'here' : 'other'} onChange={where}
                data={[{ value: 'here', label: 'This server' }, { value: 'other', label: 'Another server' }]} />
            </Stack>
            {here && (
              <Stack gap={SP.hair}>
                <Text size={FS.meta} fw={500}>Who signs in</Text>
                <SegmentedControl size="xs" value={anyUser ? 'any' : 'one'} onChange={(v) => setAnyUser(v === 'any')}
                  data={[{ value: 'any', label: 'Any user', disabled: !proxy.lookup }, { value: 'one', label: 'One role' }]} />
              </Stack>
            )}
          </Group>
        )}
        {!editing && (
          <Text size={FS.meta} c="dimmed">
            {asAny
              ? 'Each application signs in as its own role with its usual password, as with PgBouncer; Postgres checks it through the ' +
                'pool’s lookup role, and the pool signs in as that same role. Argus never sees an application’s password.'
              : 'Applications connect as this role, with its usual password, and ask for the name below. The pool signs in to Postgres as ' +
                'the same role. Argus checks every server from here before it changes anything.'}
          </Text>
        )}
        {!editing && here && !proxy.lookup && (
          <Text size={FS.micro} c="dimmed">Any user needs the pool’s lookup role first: set it under “Who may sign in” above.</Text>
        )}
        <Group gap="md" align="flex-start" wrap="wrap">
          <TextInput label="Name applications use" size="xs" w={200} value={name} onChange={(e) => setName(e.currentTarget.value)} {...NOT_A_SIGN_IN}
            disabled={editing} error={nameErr} />
          {(!here || editing) && (
            <TextInput label="Server" size="xs" w={240} value={host} onChange={(e) => setHost(e.currentTarget.value)} {...NOT_A_SIGN_IN}
              placeholder="10.0.0.5 or db1.internal" description="The primary, or any one of its servers" disabled={editing && !!route.anyUser} />
          )}
          <NumberInput label="Port" size="xs" w={110} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1} max={65535} allowDecimal={false} />
          <TextInput label="Database on it" size="xs" w={200} value={database} onChange={(e) => setDatabase(e.currentTarget.value)} {...NOT_A_SIGN_IN} />
        </Group>
        <Group gap="md" align="flex-start" wrap="wrap">
          {!asAny && !route?.anyUser && (
            <>
              <TextInput label="Role" size="xs" w={200} value={role} onChange={(e) => setRole(e.currentTarget.value)} disabled={editing} error={roleErr} {...NOT_A_SIGN_IN}
                description={editing ? 'To use another role, remove the database and add it again' : undefined} />
              <PasswordInput label={editing ? 'New password for the role' : 'Its password'} size="xs" w={240} value={password}
                onChange={(e) => setPassword(e.currentTarget.value)} autoComplete="new-password" placeholder={editing ? 'unchanged' : undefined}
                description={editing ? 'Only after it changed in Postgres. Every database of this role gets it.' : 'Every database of this role on this pool uses one password'} />
            </>
          )}
          <NumberInput label="Server connections" size="xs" w={200} value={maxConns} onChange={(v) => setMaxConns(Number(v) || 0)}
            min={1} max={POOL_MAX_CONNS} allowDecimal={false}
            description={asAny || route?.anyUser ? 'For each role that signs in' : undefined} />
        </Group>
        <Group gap="md" align="flex-start" wrap="wrap">
          <Stack gap={SP.tight} w={260}>
            <Textarea label="Replicas and failover servers" size="xs" autosize minRows={2} maxRows={6} value={replicasText}
              onChange={(e) => setReplicasText(e.currentTarget.value)} placeholder={'10.0.0.6:5432\n10.0.0.7:5432'} error={replicas.error} />
            <Text size={FS.micro} c="dimmed">
              One host:port a line. The proxy asks each server whether it is the primary, so the name follows a failover.
            </Text>
          </Stack>
          {replicas.replicas.length > 0 && (
            <>
              <TextInput label="Read name" size="xs" w={200} value={readName} onChange={(e) => setReadName(e.currentTarget.value)}
                placeholder={shownRead} error={readErr} description="Reads spread over the replicas; the primary when none answers" />
              <NumberInput label="Read connections" size="xs" w={200} value={readMaxConns} onChange={(v) => setReadMaxConns(Number(v) || 0)}
                min={0} max={POOL_MAX_CONNS} allowDecimal={false} description={`0 is ${maxConns}, as for writes`} />
            </>
          )}
        </Group>
        <Group gap="md" align="flex-start" wrap="wrap">
          <Stack gap={SP.tight} w={300}>
            <Select label="Encryption to the server" size="xs" value={sslmode} allowDeselect={false}
              data={SSL_MODES.map((m) => ({ value: m.value, label: m.label }))} onChange={(v) => v && setSSLMode(v as SSLMode)} />
            {mode && <Text size={FS.micro} c={sslmode === 'disable' ? 'amber' : 'dimmed'}>{mode.note}</Text>}
          </Stack>
          {sslmode !== 'disable' && sslmode !== 'require' && (
            <Textarea label="CA certificate" size="xs" w={300} autosize minRows={2} maxRows={6} value={caCert}
              onChange={(e) => setCACert(e.currentTarget.value)} error={caErr}
              placeholder={route?.hasCa ? 'unchanged' : '-----BEGIN CERTIFICATE-----'}
              description="For a server whose certificate is not from a public authority; empty uses the system’s." />
          )}
        </Group>
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Group gap="xs">
          <Button size="xs" onClick={submit} loading={change.isPending} disabled={!ready}>{editing ? 'Save' : 'Add'}</Button>
          <Button size="xs" variant="default" onClick={onDone} disabled={change.isPending}>Cancel</Button>
        </Group>
      </Stack>
    </Box>
  )
}
