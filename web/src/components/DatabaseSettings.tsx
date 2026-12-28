import {
  ActionIcon, Alert, Badge, Box, Button, Checkbox, Code, CopyButton, Group, NumberInput, SegmentedControl,
  Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useQuery } from '@tanstack/react-query'
import { Navigate, useNavigate } from '@tanstack/react-router'
import { IconCheck, IconCopy, IconInfoCircle, IconPlus, IconTrash, IconUser, IconUsersGroup } from '@tabler/icons-react'
import { lazy, Suspense, useState } from 'react'
import { ApprovalBadge, EnvBadge } from '~/components/ChangeImpact'
import { ApprovalsCard, GiveAccess } from '~/components/DatabaseApprovals'
import { writesNeedApproval } from '~/lib/changeApproval'
import { BackupSettings } from '~/components/DatabaseBackups'
import { PageBody, PageHeader, SectionCard } from '~/components/page'
import { ButtonLink } from '~/components/links'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  databasePoolerSetupQuery, databaseQuery, dbAssignmentsQuery, teamsQuery, useDeleteDatabase, useRemoveDBAssignment,
  useUpdateDatabase, usersQuery,
} from '~/lib/queries'
import { FS } from '~/theme'
import { engineOf, isBroker, isSQLEngine, levelName } from '~/lib/engines'
import type { SettingsTab } from '~/lib/settingsSearch'

const RedisPermissions = lazy(() => import('~/components/redis/RedisPermissions').then((m) => ({ default: m.RedisPermissions })))
import type { DBLabel, DBLevel, DBPolicy, Database } from '~/types/domain'

/**
 * Who can connect to one database or broker, and its safety settings. Admin
 * only. The same page sits under Databases (/databases/$dbId/settings) and
 * under Brokers (/brokers/$brokerId/settings), so the menu says where you are;
 * a broker opened under Databases is sent to its Brokers address.
 *
 * Levels are plain words; Argus turns them into Postgres roles. Giving access
 * says in plain words what the person will be able to do and what waits;
 * whether changes wait is the database's own switch, under Safety, and
 * session approval is a stricter option on each grant.
 */
type Tab = SettingsTab
type NumKey = 'statementTimeoutS' | 'idleTxTimeoutS' | 'maxRows' | 'idleTimeoutS' | 'maxSessionS' | 'keysLimit'

const LEVELS_ALL: DBLevel[] = ['read', 'write', 'owner', 'dba']

/** The levels, with what each one means on this engine. */
const DatabaseOwner = lazy(() => import('~/components/DatabaseOwner').then((m) => ({ default: m.DatabaseOwner })))

function levelsFor(db: Database): { value: DBLevel; label: string; blurb: string }[] {
  const info = engineOf(db.engine)
  return LEVELS_ALL.map((l) => ({ value: l, label: levelName(l, db.engine), blurb: info.levels[l] }))
}

export function DatabaseSettings({ dbId, initialTab, section }: {
  dbId: string
  initialTab?: SettingsTab
  /** Which menu the page is under. */
  section: 'databases' | 'brokers'
}) {
  const { data, error } = useQuery(databaseQuery(dbId))
  const { data: assignments } = useQuery(dbAssignmentsQuery(dbId))
  const { data: teams } = useQuery(teamsQuery())
  const { data: users } = useQuery(usersQuery())
  const remove = useRemoveDBAssignment()
  const del = useDeleteDatabase()
  const navigate = useNavigate()
  const [adding, add] = useDisclosure(false)
  const [tab, setTab] = useState<Tab>(initialTab ?? 'who')
  const crumbs = section === 'brokers' ? [{ label: 'Brokers', to: '/brokers' }] : [{ label: 'Databases', to: '/databases' }]

  if (error) {
    return (
      <Box><PageHeader title={section === 'brokers' ? 'Broker' : 'Database'} crumbs={crumbs} />
        <PageBody><Alert color="rose" variant="light">{(error as Error).message}</Alert></PageBody></Box>
    )
  }
  if (!data) return null
  const db = data.database
  const broker = isBroker(db.engine)
  if (broker !== (section === 'brokers')) {
    // Old links, and the database lists, name the Databases address.
    return broker
      ? <Navigate to="/brokers/$brokerId/settings" params={{ brokerId: dbId }} search={initialTab ? { tab: initialTab } : {}} replace />
      : <Navigate to="/databases/$dbId/settings" params={{ dbId }} search={initialTab ? { tab: initialTab } : {}} replace />
  }
  const info = engineOf(db.engine)
  const LEVELS = levelsFor(db)
  const title = db.engine === 'redis' ? `Redis · db ${db.dbname}` : db.engine === 'mysql' ? `MySQL · ${db.dbname}` : db.engine === 'mssql' ? `SQL Server · ${db.dbname}` : db.engine === 'clickhouse' ? `ClickHouse · ${db.dbname}` : db.engine === 'mongodb' ? `MongoDB · ${db.dbname}` : db.engine === 'rabbitmq' ? `RabbitMQ · ${db.dbname}` : db.engine === 'kafka' ? `Kafka · ${db.dbname === '*' ? 'every topic' : db.dbname}` : db.engine === 'nats' ? `NATS · ${db.dbname}` : db.dbname
  const names = new Map((users ?? []).map((u) => [u.email, u.displayName]))

  const onRemove = async (id: string, label: string) => {
    try {
      await remove.mutateAsync({ id: dbId, assignmentId: id })
      notifyOk('Removed', db.engine === 'postgres'
        ? `${label} can no longer open ${db.dbname}. Their Postgres role is locked at their next session end.`
        : `${label} can no longer open ${title}. A session already open keeps its user until it ends.`)
    } catch (err) {
      notifyError('Not removed', err)
    }
  }
  const onDelete = async () => {
    if (!window.confirm(`Remove ${title} from Argus? Sessions and recordings are kept; nobody can open it from here any more.`)) return
    try {
      await del.mutateAsync(dbId)
      notifyOk('Removed', `${title} is no longer in Argus.`)
      void navigate({ to: broker ? '/brokers' : '/databases' })
    } catch (err) {
      notifyError('Not removed', err)
    }
  }

  return (
    <Box>
      <PageHeader
        title={title}
        crumbs={crumbs}
        status={<Group gap={6}><EnvBadge label={db.label} />{writesNeedApproval(db) && <ApprovalBadge />}</Group>}
        description={db.engine === 'postgres'
          ? `On ${db.hostname}. Who can open this database, its safety settings, and how it is backed up.`
          : `${info.label} on ${db.hostname}. Who can open it and what they can do; each person gets their own ${info.label} user for the length of their session.`}
        actions={
          <Group gap="xs">
            {broker
              ? <ButtonLink to="/brokers/$brokerId" params={{ brokerId: dbId }} variant="default" size="sm">Open</ButtonLink>
              : <ButtonLink to="/databases/$dbId" params={{ dbId }} variant="default" size="sm">Open</ButtonLink>}
            <Button size="sm" leftSection={<IconPlus size={16} />} onClick={add.open}>Give access</Button>
          </Group>
        }
      />
      <PageBody>
        <Stack gap="md">
          <SegmentedControl value={tab} onChange={(v) => setTab(v as Tab)}
            data={[{ label: 'Who can connect', value: 'who' }, { label: 'Safety', value: 'safety' }, ...(db.engine === 'redis' ? [{ label: 'Permissions', value: 'permissions' }] : []), { label: 'Connection', value: 'connection' }, ...(['postgres', 'mssql', 'mysql', 'clickhouse', 'mongodb'].includes(db.engine) ? [{ label: 'Backups', value: 'backups' }] : [])]} w="fit-content" />

          {tab === 'who' && (
            <Stack gap="md">
              <SectionCard title="Teams and people" description="Admins can always open it at DBA, and that is audited like everyone else.">
                {(assignments?.length ?? 0) === 0 ? (
                  <Text size={FS.meta} c="dimmed">Only admins so far. Give a team Read to start.</Text>
                ) : (
                  <Table verticalSpacing="xs">
                    <Table.Thead><Table.Tr>
                      <Table.Th></Table.Th><Table.Th>Team or person</Table.Th><Table.Th>Access</Table.Th>
                      <Table.Th>Session</Table.Th><Table.Th></Table.Th>
                    </Table.Tr></Table.Thead>
                    <Table.Tbody>
                      {assignments?.map((g) => (
                        <Table.Tr key={g.id}>
                          <Table.Td w={40}>{g.teamId ? <IconUsersGroup size={16} /> : <IconUser size={16} />}</Table.Td>
                          <Table.Td>
                            <Text fw={600} size={FS.body}>{g.teamId ? g.teamName : names.get(g.userEmail ?? '') ?? g.userEmail}</Text>
                            <Text size={FS.micro} c="dimmed">{g.teamId ? 'Team' : g.userEmail}</Text>
                          </Table.Td>
                          <Table.Td><Badge variant="light" color={g.level === 'read' ? 'slate' : 'azure'} radius="sm">{g.level}</Badge></Table.Td>
                          <Table.Td>
                            {g.needsApproval
                              ? <Badge variant="light" color="amber" radius="sm">Needs approval to open a session</Badge>
                              : <Text size={FS.meta} c="dimmed">Opens straight away</Text>}
                          </Table.Td>
                          <Table.Td ta="right">
                            <Tooltip label="Remove" withArrow>
                              <ActionIcon variant="subtle" color="rose" aria-label="Remove"
                                onClick={() => void onRemove(g.id, g.teamName || g.userEmail || 'they')}>
                                <IconTrash size={16} />
                              </ActionIcon>
                            </Tooltip>
                          </Table.Td>
                        </Table.Tr>
                      ))}
                    </Table.Tbody>
                  </Table>
                )}
              </SectionCard>
              <SectionCard title="What each level means">
                <Table verticalSpacing="xs">
                  <Table.Tbody>
                    {LEVELS.map((l) => (
                      <Table.Tr key={l.value}>
                        <Table.Td w={90}><Badge variant="light" color={l.value === 'read' ? 'slate' : 'azure'} radius="sm">{l.label}</Badge></Table.Td>
                        <Table.Td><Text size={FS.meta} c="dimmed">{l.blurb}</Text></Table.Td>
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
              </SectionCard>
            </Stack>
          )}

          {tab === 'safety' && <Safety db={db} assignments={assignments ?? []} onAccess={() => setTab('who')} />}
          {tab === 'permissions' && db.engine === 'redis' && <Suspense fallback={null}><RedisPermissions db={db} /></Suspense>}
          {tab === 'connection' && (db.engine === 'postgres' ? <Connection db={db} /> : <StoreConnection db={db} />)}
          {tab === 'backups' && (['postgres', 'mssql', 'mysql', 'clickhouse', 'mongodb'].includes(db.engine)) && <BackupSettings db={db} />}

          <SectionCard title="Remove from Argus" description={db.engine === 'postgres'
            ? 'Sessions and recordings are kept. Nothing is changed in Postgres; locked roles stay locked.'
            : `Sessions and recordings are kept. Nothing is changed in ${info.label}.`}>
            <Button color="rose" variant="light" onClick={() => void onDelete()} loading={del.isPending}>Remove {title}</Button>
          </SectionCard>
        </Stack>
        <GiveAccess dbId={dbId} db={db} levels={LEVELS} opened={adding} onClose={add.close} onSafety={() => setTab('safety')}
          teams={(teams ?? []).map((t) => ({ value: t.id, label: t.name }))}
          people={(users ?? []).map((u) => ({ value: u.email, label: `${u.displayName} · ${u.email}` }))} />
      </PageBody>
    </Box>
  )
}

/**
 * Where sessions go. Postgres itself is fixed when the database is added; a
 * PgBouncer in front of it is optional, and the statements an admin runs once
 * so it can authenticate Argus roles come from the control plane, so what is
 * shown is exactly what the agent also makes sure of before each session.
 */
function Connection({ db }: { db: Database }) {
  const update = useUpdateDatabase()
  const [enabled, setEnabled] = useState(db.poolerPort > 0)
  const [host, setHost] = useState(db.poolerHost || '127.0.0.1')
  const [port, setPort] = useState<number | string>(db.poolerPort || 6432)
  const { data: setup } = useQuery({ ...databasePoolerSetupQuery(db.id), enabled: enabled })
  const wantPort = enabled ? Number(port) || 0 : 0
  const wantHost = enabled ? host.trim() : ''
  const dirty = wantPort !== db.poolerPort || (enabled && wantHost !== db.poolerHost)
  const save = async () => {
    try {
      await update.mutateAsync({ id: db.id, poolerHost: wantHost, poolerPort: wantPort })
      notifyOk('Saved', wantPort > 0
        ? `New sessions on ${db.dbname} go through PgBouncer at ${wantHost}:${wantPort}. If it refuses them, Argus falls back to Postgres itself and says so.`
        : `New sessions on ${db.dbname} go straight to Postgres.`)
    } catch (err) {
      notifyError('Not saved', err)
    }
  }
  const copy = (text: string) => (
    <CopyButton value={text}>{({ copied, copy }) => (
      <Tooltip label={copied ? 'Copied' : 'Copy'} withArrow>
        <ActionIcon variant="subtle" size="sm" onClick={copy} aria-label="Copy">{copied ? <IconCheck size={14} /> : <IconCopy size={14} />}</ActionIcon>
      </Tooltip>
    )}</CopyButton>
  )
  const block = (text: string) => (
    <Group align="flex-start" wrap="nowrap" gap={4}>
      <Code block fz="xs" style={{ whiteSpace: 'pre-wrap', flex: 1, minWidth: 0 }}>{text}</Code>
      {copy(text)}
    </Group>
  )
  return (
    <Stack gap="md">
      <SectionCard title="Postgres" description="The agent on the server opens it here. Provisioning of roles always goes this way, as the postgres account over the local socket.">
        <Text size={FS.body} ff="monospace">{db.host}:{db.port}/{db.dbname}</Text>
      </SectionCard>
      <Suspense fallback={null}><DatabaseOwner db={db} /></Suspense>
      <SectionCard title="PgBouncer" description="If applications on this server connect through PgBouncer, sessions from Argus can too. Transaction pooling is fine: every statement carries its own role and limits.">
        <Stack gap="sm">
          <Checkbox label="Sessions go through PgBouncer" checked={enabled} onChange={(e) => setEnabled(e.currentTarget.checked)} />
          {enabled && (
            <Group align="flex-end" gap="sm">
              <TextInput label="Address" description="On the server: a loopback address or a socket directory." value={host}
                onChange={(e) => setHost(e.currentTarget.value)} w={260} aria-label="PgBouncer address" />
              <NumberInput label="Port" value={port} onChange={setPort} min={1} max={65535} w={120} aria-label="PgBouncer port" />
            </Group>
          )}
          <Group><Button onClick={() => void save()} disabled={!dirty} loading={update.isPending}>Save</Button></Group>
        </Stack>
      </SectionCard>
      {enabled && (
        <SectionCard title="Set up PgBouncer once" description="PgBouncer authenticates each Argus role with an auth_query. Argus provides a lookup that answers only for roles it made, so PgBouncer learns nothing about anyone else's password. Nothing about your applications' users changes.">
          {!setup ? <Text size={FS.meta} c="dimmed">Loading…</Text> : (
            <Stack gap="sm">
              <Box>
                <Text size={FS.body} fw={600}>1. In Postgres, as the postgres account, in database {db.dbname}</Text>
                <Text size={FS.micro} c="dimmed" mb={4}>The agent also runs these before every session through PgBouncer; running them yourself first lets step 2 work before anyone connects.</Text>
                {block(setup.sql.map((q: string) => q.trimEnd() + ';').join('\n\n'))}
              </Box>
              <Box>
                <Text size={FS.body} fw={600}>2. Let PgBouncer's auth_user use the lookup</Text>
                <Text size={FS.micro} c="dimmed" mb={4}>Replace the placeholder with the role PgBouncer already uses as auth_user.</Text>
                {block(setup.grant)}
              </Box>
              <Box>
                <Text size={FS.body} fw={600}>3. In pgbouncer.ini</Text>
                <Text size={FS.micro} c="dimmed" mb={4}>
                  If PgBouncer already has an auth_query that reads pg_shadow, keep it: it finds Argus roles too. Otherwise point auth_query at the lookup. Clients must use scram-sha-256; a userlist.txt alone cannot know one-time passwords. Then reload PgBouncer.
                </Text>
                {block(setup.ini)}
              </Box>
            </Stack>
          )}
        </SectionCard>
      )}
    </Stack>
  )
}

/**
 * Where a MongoDB, a Redis, a RabbitMQ or a Kafka is, and how the agent signs
 * in as its admin there. Nothing here is a credential: for MongoDB, Redis and
 * Kafka it is the path of the file on the server that holds one.
 */
function StoreConnection({ db }: { db: Database }) {
  const update = useUpdateDatabase()
  const [host, setHost] = useState(db.host)
  const [port, setPort] = useState<number | string>(db.port)
  const [conf, setConf] = useState(db.configPath ?? '')
  const withConf = db.engine === 'redis' || db.engine === 'mysql' || db.engine === 'mssql' || db.engine === 'clickhouse' || db.engine === 'mongodb' || db.engine === 'kafka' || db.engine === 'nats'
  const dirty = host.trim() !== db.host || Number(port) !== db.port || (withConf && conf.trim() !== (db.configPath ?? ''))
  const save = async () => {
    try {
      await update.mutateAsync({ id: db.id, host: host.trim(), port: Number(port) || db.port,
        ...(withConf ? { configPath: conf.trim() } : {}) })
      notifyOk('Saved', 'New sessions go to the new address; open ones keep theirs.')
    } catch (err) {
      notifyError('Not saved', err)
    }
  }
  return (
    <Stack gap="md">
      <SectionCard title={db.engine === 'redis' ? 'Redis' : db.engine === 'mysql' ? 'MySQL' : db.engine === 'mssql' ? 'SQL Server' : db.engine === 'clickhouse' ? 'ClickHouse' : db.engine === 'mongodb' ? 'MongoDB' : db.engine === 'kafka' ? 'Kafka listener' : db.engine === 'nats' ? 'NATS server' : 'RabbitMQ management API'}
        description={db.engine === 'mssql' || db.engine === 'clickhouse'
          ? `On the server itself, on loopback: ${db.engine === 'mssql' ? 'SQL Server listens on TCP only' : 'ClickHouse’s native protocol, 9000 by default'}. The agent refuses anything else.`
          : db.engine === 'nats' ? 'On the server itself, on loopback: nats-server in operator mode. The agent refuses a server anyone can use without signing in.'
          : db.engine !== 'rabbitmq' && db.engine !== 'kafka'
          ? 'On the server itself: a loopback address or the path of its unix socket. The agent refuses anything else.'
          : db.engine === 'kafka' ? 'On the server itself, on loopback: a SASL listener with SCRAM. The agent refuses anything else, and a cluster with no authorizer.'
          : 'On the server itself, on loopback. The agent refuses anything else.'}>
        <Stack gap="sm">
          <Group align="flex-end" gap="sm">
            <TextInput label="Address" value={host} onChange={(e) => setHost(e.currentTarget.value)} w={280} aria-label="Address" />
            <NumberInput label="Port" value={port} onChange={setPort} min={1} max={65535} w={120} aria-label="Port" />
          </Group>
          {db.engine === 'mysql' && (
            <TextInput label="Option file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420} placeholder="none: root over the socket"
              description="Empty: the agent signs in as root over the server’s socket, as Debian, Ubuntu and MariaDB 10.4+ allow root to. Otherwise a .cnf on the server, private to root, whose [client] user and password may create users and grant. It is read there and never sent or stored." />
          )}
          {db.engine === 'mssql' && (
            <TextInput label="Admin file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420}
              placeholder="/etc/argus/mssql.conf"
              description="A file on the server, readable by root only, with user = and password = for a sysadmin login such as sa (or one with ALTER ANY LOGIN, ALTER ANY CONNECTION and db_owner here). The agent reads it only to give and take each person’s login. Empty means /etc/argus/mssql.conf." />
          )}
          {db.engine === 'clickhouse' && (
            <TextInput label="Admin file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420}
              placeholder="/etc/argus/clickhouse.conf"
              description="A file on the server, readable by root only, with user = and password = for a ClickHouse user that may create users and grant. Optional backup_disk = or backup_dir = say where backups go. Empty means /etc/argus/clickhouse.conf, and without that file the default user with no password." />
          )}
          {db.engine === 'redis' && (
            <TextInput label="Config file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420}
              description="The redis.conf or valkey.conf the agent reads requirepass from on the server to sign in as admin, only to give and take each person’s ACL user. If the default user has no password, nothing is read." />
          )}
          {db.engine === 'mongodb' && (
            <TextInput label="Admin file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420}
              placeholder="/etc/argus/mongodb.conf"
              description="A file on the server, readable by root only, with user = and password = for an account that may create users in this database. The agent reads it only to give and take each person’s user. Empty means /etc/argus/mongodb.conf." />
          )}
          {db.engine === 'kafka' && (
            <TextInput label="Admin file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420} placeholder="/etc/argus/kafka.conf"
              description="On the server, readable by root only: user = and password = (and mechanism = SCRAM-SHA-256 if not 512) for an account that may manage SCRAM users and ACLs. Empty means /etc/argus/kafka.conf." />
          )}
          {db.engine === 'nats' && (
            <TextInput label="Signing key file" value={conf} onChange={(e) => setConf(e.currentTarget.value)} w={420} placeholder="/etc/argus/nats.conf"
              description="On the server, readable by root only: account NAME = ACCOUNT_PUBLIC_KEY SIGNING_KEY_SEED for each account, and monitor = PORT if the monitoring port is not 8222. Empty means /etc/argus/nats.conf." />
          )}
          <Group><Button onClick={() => void save()} disabled={!dirty} loading={update.isPending}>Save</Button></Group>
        </Stack>
      </SectionCard>
      {(db.engine === 'mysql' || db.engine === 'mssql' || db.engine === 'clickhouse' || db.engine === 'mongodb') && <Suspense fallback={null}><DatabaseOwner db={db} /></Suspense>}
      <SectionCard title="How people sign in">
        <Text size={FS.meta} c="dimmed">
          {db.engine === 'mysql'
            ? 'Each person gets a MySQL user named argus-<login>-<level> with only the level’s privileges on this database. Between sessions it is locked; a session unlocks it with a one-time password, and the last one to close locks it again and ends its connections. Users are kept so views and routines they define keep working. MySQL 5.7 or MariaDB 10.4 and later. Argus never touches a user whose name does not start with argus-.'
            : db.engine === 'mssql'
            ? 'Each person gets a SQL Server login named argus-<login>-<level>-<tag> for this database, mapped to a user here with only the level’s roles. Between sessions it is disabled with a password nobody knows; a session enables it with a one-time password, and the last one to close disables it again and ends its connections. Logins and users are kept so what a person created keeps its owner. SQL Server 2016 or later. Argus never touches a login whose name does not start with argus-.'
            : db.engine === 'clickhouse'
            ? 'Each person gets a ClickHouse user named argus-<login>-<level> with only the level’s grants on this database, and nothing on *.*, so table functions such as url, file and s3 are refused. Between sessions it may sign in from nowhere with a password nobody knows; a session lets it in from this server with a one-time password, and the last one to close shuts it again and stops its queries. Users are kept. ClickHouse 22 or later, with access_management on for the admin user. Argus never touches a user whose name does not start with argus-.'
            : db.engine === 'mongodb'
            ? 'Each person gets a MongoDB user named argus-<login>-<level> in this database, with that level’s built-in roles on it and a one-time password for their session, and it is dropped when their last session closes. MongoDB 5.0 or later, with access control on: a server anyone can use without signing in is refused. Argus never touches a user whose name does not start with argus-.'
            : db.engine === 'redis'
            ? 'Each person gets a Redis ACL user named argus-<login>-<level> with a one-time password for their session, and it is deleted when their last session closes. Redis 6 or later, or Valkey. Argus never touches a user whose name does not start with argus-.'
            : db.engine === 'nats'
            ? 'Each session gets its own NATS user, signed by the agent with the account’s signing key: named argus-<login>-<level>, with publish and subscribe rules for the level, and gone when the session ends (it expires on its own soon after). Nothing is added to the server, and the key never leaves it.'
            : db.engine === 'kafka'
            ? 'Each person gets a SCRAM user named argus-<login>-<level> with a one-time password, and ACLs for their level on this entry’s topics only; the user and its ACLs are deleted when their last session closes. Argus never touches a user whose name does not start with argus-, and never changes another ACL.'
            : 'The agent runs rabbitmqctl on the server to add a user named argus-<login>-<level> with its tag and permissions on this vhost, the password on standard input, and deletes it when the last session closes. Argus never touches a user whose name does not start with argus-.'}
        </Text>
      </SectionCard>
    </Stack>
  )
}

function Safety({ db, assignments, onAccess }: { db: Database; assignments: { needsApproval: boolean }[]; onAccess: () => void }) {
  const update = useUpdateDatabase()
  const [label, setLabel] = useState<DBLabel>(db.label)
  const [policy, setPolicy] = useState<DBPolicy>(db.policy ?? {})
  const dirty = label !== db.label || JSON.stringify(policy) !== JSON.stringify(db.policy ?? {})
  const save = async () => {
    try {
      await update.mutateAsync({ id: db.id, label, policy })
      notifyOk('Saved', 'The new limits apply to the next session; running ones keep theirs.')
    } catch (err) {
      notifyError('Not saved', err)
    }
  }
  const num = (k: NumKey, label: string, hint: string, def: number, unit: string) => (
    <Group justify="space-between" wrap="nowrap" key={k}>
      <Box><Text size={FS.body} fw={600}>{label}</Text><Text size={FS.micro} c="dimmed">{hint}</Text></Box>
      <NumberInput w={140} value={policy[k] || ''} placeholder={`${def.toLocaleString()} ${unit}`} min={0} suffix={` ${unit}`}
        onChange={(v) => setPolicy({ ...policy, [k]: typeof v === 'number' ? v : 0 })} aria-label={label} />
    </Group>
  )
  return (
    <Stack gap="md">
      <Alert icon={<IconInfoCircle size={16} />} color="azure" variant="light">
        Every value has a safe default. A new {isBroker(db.engine) ? 'broker' : 'database'} is safe the moment it is added; change these only if this
        one needs something different.
      </Alert>
      <SectionCard title="Label" description={isSQLEngine(db.engine)
        ? 'Production starts with changes needing approval, and with session approval for Write and above when you give access.'
        : 'Production starts with session approval for Write and above when you give access.'}>
        <SegmentedControl value={label} onChange={(v) => setLabel(v as DBLabel)}
          data={[{ label: 'Production', value: 'production' }, { label: 'Staging', value: 'staging' }, { label: 'Development', value: 'development' }]} />
      </SectionCard>
      {(isSQLEngine(db.engine) || db.engine === 'redis') && (
        <ApprovalsCard db={db} policy={policy} label={label} setPolicy={setPolicy} assignments={assignments} onAccess={onAccess} />
      )}
      <SectionCard title="Limits">
        {isSQLEngine(db.engine) ? (
          <Stack gap="sm">
            {num('statementTimeoutS', 'Stop a statement after', 'A runaway query ends on its own.', 60, 's')}
            {db.engine === 'postgres' && num('idleTxTimeoutS', 'End a transaction left idle after', 'So a forgotten BEGIN does not hold locks.', 120, 's')}
            {num('maxRows', 'Rows a person can see per statement', 'They can always narrow with LIMIT.', 100000, 'rows')}
            {num('idleTimeoutS', 'End idle sessions after', '', 1800, 's')}
            {num('maxSessionS', 'Longest session', db.engine === 'mysql' ? 'The person’s user is locked again when it ends.' : 'The role’s one-time password expires with it.', 28800, 's')}
          </Stack>
        ) : (
          <Stack gap="sm">
            {num('statementTimeoutS', db.engine === 'mongodb' ? 'Stop a command after' : db.engine === 'redis' ? 'Stop waiting for a command after' : db.engine === 'kafka' ? 'Stop waiting for Kafka after' : 'Stop waiting for RabbitMQ after',
              db.engine === 'mongodb' ? 'MongoDB stops it on the server, so a runaway query ends on its own.' : 'The session then starts a fresh connection.', 60, 's')}
            {num('maxRows', db.engine === 'mongodb' ? 'Documents shown per command' : db.engine === 'redis' ? 'Items shown per value or reply' : db.engine === 'kafka' ? 'Messages read at once, at most' : 'Queues or messages shown at once', 'Larger answers are cut and say so.', db.engine === 'mongodb' ? 1000 : 10000, db.engine === 'mongodb' ? 'documents' : 'items')}
            {db.engine === 'redis' && num('keysLimit', 'Run KEYS only on dbs up to', 'KEYS stops Redis while it walks every key; past this, people use the key browser, which uses SCAN.', 10000, 'keys')}
            {num('idleTimeoutS', 'End idle sessions after', '', 1800, 's')}
            {num('maxSessionS', 'Longest session', 'The person’s user is removed when it ends.', 28800, 's')}
          </Stack>
        )}
      </SectionCard>
      {!isSQLEngine(db.engine) ? (
        <SectionCard title="Recording">
          <Group justify="space-between"><Box><Text size={FS.body} fw={600}>Commands</Text><Text size={FS.micro} c="dimmed">{db.engine === 'mongodb'
            ? 'Every command, and every collection opened in the browser, is recorded before it runs, in a hash chain the verifier checks. Commands the agent refused are recorded too.'
            : db.engine === 'redis'
            ? 'Every command, and every value read in the key browser, is recorded before it runs, in a hash chain the verifier checks. Commands the agent refused are recorded too.'
            : db.engine === 'nats'
            ? 'Every read of messages, live listen, publish (with its subject, headers and data), and every stream or consumer created, changed, purged or deleted is recorded before it runs, in a hash chain the verifier checks.'
            : db.engine === 'kafka'
            ? 'Every read of messages, publish (with its key, headers and value), and topic created or deleted is recorded before it runs, in a hash chain the verifier checks.'
            : 'Every peek, publish (with its payload), purge and change is recorded before it is sent, in a hash chain the verifier checks.'}</Text></Box>
            <Badge variant="light" color="teal" radius="sm">Always on</Badge></Group>
          <Group justify="space-between" mt="sm"><Box><Text size={FS.body} fw={600}>Replies</Text><Text size={FS.micro} c="dimmed">Never recorded. A SHA-256 of each reply is kept, so a replay can prove what came back without holding it.</Text></Box>
            <Badge variant="light" color="slate" radius="sm">Hash only</Badge></Group>
        </SectionCard>
      ) : (
      <SectionCard title="Recording">
        <Group justify="space-between"><Box><Text size={FS.body} fw={600}>Statements</Text><Text size={FS.micro} c="dimmed">Always recorded, before they run, in a hash chain the verifier checks.</Text></Box>
          <Badge variant="light" color="teal" radius="sm">Always on</Badge></Group>
        <Group justify="space-between" mt="sm"><Box><Text size={FS.body} fw={600}>Query results</Text><Text size={FS.micro} c="dimmed">Never recorded, so customer data stays out of recordings. The row count and a SHA-256 of each result are kept, so a replay can prove what a statement returned without holding it.</Text></Box>
          <Badge variant="light" color="slate" radius="sm">Rows and hash only</Badge></Group>
      </SectionCard>
      )}
      <Group><Button onClick={() => void save()} disabled={!dirty} loading={update.isPending}>Save</Button></Group>
    </Stack>
  )
}
