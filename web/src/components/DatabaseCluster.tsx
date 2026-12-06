import { useState } from 'react'
import {
  Alert, Badge, Box, Button, Checkbox, Code, CopyButton, Group, Loader, NumberInput, ScrollArea, Select, Stack, Table, Text, TextInput,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconArrowsShuffle, IconCopy, IconPackage, IconPlayerPlay, IconRefreshAlert } from '@tabler/icons-react'
import { FS, SP } from '~/theme'
import { TimeLeft } from '~/components/TimeLeft'
import { absTime, bytes, relTime } from '~/components/primitives'
import { PanelFrame, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { ButtonLink } from '~/components/links'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  CLUSTER_STATE, canStart, clusterQuery, lagWords, memberHealth, primaryDown, switchRefusal, upgradeQuery, upgradeStepWords, useClusterAction,
  validWindow, type ClusterMember, type ClusterSettings, type DatabaseCluster, type UpgradeStep,
} from '~/lib/clusterApi'
import type { Database } from '~/types/domain'

/*
A cluster: this database's server and its replicas, failing over to one
another (db_cluster*.go). On Postgres the replicas are ones Argus made; on
MySQL and MariaDB, servers Argus knows that replicate from it by GTID; on
SQL Server, the other replicas of its availability group (CLUSTER_TYPE =
NONE). Argus and every
member's agent vote; when a majority lose the primary for long enough, and
automatic failover is on, the most advanced replica is promoted, the old
primary is stopped first, and the other replicas follow the new one. A
switchover moves the primary on purpose without losing anything; a former
primary rejoins as a replica. All of it is DBA work, and recorded.
*/

export interface ClusterPanelProps extends AdminPanelProps {
  database: Database
}

/** The words a cluster of engine's servers is described in. */
function clusterWords(engine: string) {
  switch (engine) {
    case 'mysql':
      return {
        server: 'MySQL', fence: 'makes it read only and stops it',
        blurb: 'A primary and the servers replicating from it by GTID, failing over to one another: Argus and each server’s agent vote, and the primary stops taking writes before a replica takes over.',
        what: 'A cluster is this server and the servers Argus knows that replicate from it by GTID. Each gets a replication account of its own, so any can follow any other after a failover. Argus probes each every few seconds and, when it is told to, promotes the most advanced replica if the primary is lost. Each server must run MySQL 8.0 or MariaDB 10.5 or later under a systemd service, so Argus can stop it.',
      }
    case 'mssql':
      return {
        server: 'SQL Server', fence: 'takes its availability group offline there',
        blurb: 'An availability group’s primary and its secondaries, failing over to one another: Argus and each server’s agent vote, and the primary’s group goes offline before a secondary takes over.',
        what: 'A cluster is this database’s availability group, with CLUSTER_TYPE = NONE, and its other replicas that Argus knows. Argus probes each every few seconds and, when it is told to, fails the group over to the most advanced secondary if the primary is lost. A failover moves every database in the group. Groups run by Windows Server Failover Clustering or Pacemaker fail over by themselves, so Argus leaves them alone.',
      }
  }
  return {
    server: 'Postgres', fence: 'stops Postgres there',
    blurb: 'A primary and its streaming replicas, failing over to one another: Argus and each server\'s agent vote, and the primary is stopped before a replica takes over.',
    what: 'A cluster is this server and the streaming replicas Argus made of it. Argus probes each every few seconds and, when it is told to, promotes the most advanced replica if the primary is lost. Each server\'s Postgres must be version 13 or later and run by a systemd service, so Argus can stop it.',
  }
}

export function ClusterPanel({ narrow, onBack, level, database }: ClusterPanelProps) {
  const { data, isLoading, error, refetch } = useQuery(clusterQuery(database.id, ['postgres', 'mysql', 'mssql'].includes(database.engine)))
  const words = clusterWords(database.engine)
  const act = useClusterAction(database.id)
  const c = data?.cluster ?? null
  const run = async (what: string, a: Parameters<typeof act.mutateAsync>[0], done: string) => {
    try {
      await act.mutateAsync(a)
      notifyOk(what, done)
    } catch (err) {
      notifyError(`${what}: not done`, err)
    }
    void refetch()
  }
  const dba = level === 'dba'
  return (
    <PanelFrame title="Cluster" narrow={narrow} onBack={onBack}
      blurb={words.blurb}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Stack gap="md" p="md" maw={1100}>
          {error && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
          {isLoading ? <Group gap="xs"><Loader size={16} /><Text size={FS.meta} c="dimmed">Reading…</Text></Group>
            : !c ? (
              <NoCluster database={database} what={words.what} dba={dba} why={data?.candidate?.eligible ? undefined : data?.candidate?.why}
                replicas={data?.candidate?.replicas.map((r) => r.hostname) ?? []} busy={act.isPending}
                onCreate={() => void run('Cluster made', { kind: 'create' }, 'Argus watches it now. Automatic failover is off until you turn it on.')} />
            ) : (
              <>
                <Summary c={c} />
                <Members c={c} engine={database.engine} narrow={narrow} dba={dba} busy={act.isPending}
                  onSwitch={(m) => void run('Switching over', { kind: 'switchover', to: m.name }, `${m.hostname} becomes the primary once it has everything.`)}
                  onFailover={(m) => void run('Failed over', { kind: 'failover', to: m.name }, `${m.hostname} is the primary.`)}
                  onRejoin={(m) => void run('Rejoining', { kind: 'rejoin', member: m.name }, `${m.hostname} becomes a replica of the primary.`)}
                  onStart={() => void run('Started', { kind: 'start' }, 'The primary runs again.')} />
                {c.connect && <Connect c={c} />}
                <Upgrade c={c} database={database} server={words.server} dba={dba} busy={act.isPending}
                  onStart={() => void run('Upgrade started', { kind: 'upgrade' }, 'One member at a time; the steps show here as they go.')} />
                {dba && <Settings c={c} engine={database.engine} fence={words.fence} busy={act.isPending}
                  onSave={(s) => void run('Settings saved', { kind: 'settings', settings: s }, 'The watch uses them from its next round.')} />}
                {dba && <Remove c={c} busy={act.isPending}
                  onRemove={() => void run('No longer a cluster', { kind: 'remove' }, 'The servers go on as a primary and its replicas.')} />}
              </>
            )}
        </Stack>
      </ScrollArea>
    </PanelFrame>
  )
}

function NoCluster({ database, what, dba, why, replicas, busy, onCreate }: {
  database: Database; what: string; dba: boolean; why?: string; replicas: string[]; busy: boolean; onCreate: () => void
}) {
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>{database.hostname} is not in a cluster.</Text>
      <Text size={FS.meta} c="dimmed" maw={680}>{what}</Text>
      {why ? <Text size={FS.meta}>{why}.</Text> : (
        <Group gap="md">
          <Text size={FS.meta}>With {replicas.join(', ')}.</Text>
          <Button size="xs" loading={busy} disabled={!dba} title={dba ? undefined : 'Making a cluster is DBA work'} onClick={onCreate}>
            Make a cluster
          </Button>
        </Group>
      )}
    </Stack>
  )
}

function Summary({ c }: { c: DatabaseCluster }) {
  const st = CLUSTER_STATE[c.state]
  return (
    <Stack gap={4} data-testid="cluster-summary">
      <Group gap="xs">
        <Badge color={st.color} variant="light" leftSection={c.busySince ? <Loader size={8} color="azure" /> : undefined}>{st.words}</Badge>
        <Text size={FS.meta}>Term {c.term}</Text>
        <Text size={FS.meta} c="dimmed">· automatic failover {c.autoFailover ? `on, after ${c.failoverAfterS} s` : 'off'}</Text>
        {c.autoFailover && c.leaseUntil && <Text size={FS.meta} c="dimmed">· lease until {absTime(c.leaseUntil)}</Text>}
      </Group>
      {c.reason && <Text size={FS.meta} c={c.state === 'refused' ? 'rose' : undefined}>{c.reason}</Text>}
      {c.decidedAt && <Text size={FS.micro} c="dimmed">Since {relTime(c.decidedAt)}.</Text>}
    </Stack>
  )
}

function Members({ c, engine, narrow, dba, busy, onSwitch, onFailover, onRejoin, onStart }: {
  c: DatabaseCluster; engine: string; narrow: boolean; dba: boolean; busy: boolean
  onSwitch: (m: ClusterMember) => void; onFailover: (m: ClusterMember) => void; onRejoin: (m: ClusterMember) => void; onStart: () => void
}) {
  const [confirm, setConfirm] = useState<string | null>(null)
  const down = primaryDown(c)
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>Members</Text>
      <Table verticalSpacing={6} fz={FS.meta} striped>
        <Table.Thead>
          <Table.Tr><Table.Th>Server</Table.Th><Table.Th>Role</Table.Th><Table.Th>Now</Table.Th>{!narrow && <Table.Th>Priority</Table.Th>}<Table.Th /></Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {c.members.map((m) => {
            const h = memberHealth(m, bytes, engine)
            const isPrimary = m.databaseId === c.primaryDatabaseId
            const refusal = switchRefusal(c, m)
            const key = `fo:${m.name}`
            return (
              <Table.Tr key={m.databaseId} data-testid="cluster-member">
                <Table.Td>
                  <Text size={FS.meta} fw={600}>{m.hostname}</Text>
                  <Text size={FS.micro} c="dimmed" ff="monospace">{m.address}:{m.port} · {m.name}</Text>
                </Table.Td>
                <Table.Td>
                  <Group gap={4}>
                    <Badge size="sm" variant={isPrimary ? 'filled' : 'light'} color={m.role === 'fenced' ? 'rose' : isPrimary ? 'azure' : 'slate'}>{m.role}</Badge>
                    {m.preferred && <Badge size="sm" variant="outline" color="slate">preferred</Badge>}
                  </Group>
                </Table.Td>
                <Table.Td>
                  <Text size={FS.meta} c={h.color === 'teal' ? undefined : h.color}>{h.words}</Text>
                  {m.probedAt && <Text size={FS.micro} c="dimmed">as of {relTime(m.probedAt)}</Text>}
                </Table.Td>
                {!narrow && <Table.Td>{m.priority < 0 ? 'never automatic' : m.priority}</Table.Td>}
                <Table.Td ta="right">
                  <Group gap={4} justify="flex-end" wrap="nowrap">
                    {dba && isPrimary && canStart(c) && (
                      <Button size="compact-xs" variant="light" leftSection={<IconPlayerPlay size={12} />} loading={busy} onClick={onStart}>Start again</Button>
                    )}
                    {dba && m.role === 'fenced' && !c.busySince && (
                      <Button size="compact-xs" variant="light" loading={busy} onClick={() => onRejoin(m)}>Rejoin as a replica</Button>
                    )}
                    {dba && m.role === 'replica' && !down && (
                      <Button size="compact-xs" variant="default" leftSection={<IconArrowsShuffle size={12} />} loading={busy}
                        disabled={Boolean(refusal)} title={refusal} onClick={() => onSwitch(m)}>Make primary</Button>
                    )}
                    {dba && m.role === 'replica' && down && !c.busySince && (confirm === key ? (
                      <Button size="compact-xs" color="rose" leftSection={<IconRefreshAlert size={12} />} loading={busy}
                        onClick={() => { setConfirm(null); onFailover(m) }}>
                        Confirm: {m.lagBytes > 0 ? `lose up to ${lagWords(engine, m.lagBytes, bytes)}` : 'fail over'}
                      </Button>
                    ) : (
                      <Button size="compact-xs" color="rose" variant="light" onClick={() => setConfirm(key)}>Fail over to it</Button>
                    ))}
                    <ButtonLink to="/databases/$dbId" params={{ dbId: m.databaseId }} size="compact-xs" variant="subtle">Open</ButtonLink>
                  </Group>
                </Table.Td>
              </Table.Tr>
            )
          })}
        </Table.Tbody>
      </Table>
      {dba && down && !c.busySince && (
        <Text size={FS.micro} c="dimmed">
          Failing over by hand stops the old primary first if its agent answers. If it does not, make sure that server is off before you confirm:
          two primaries cannot be merged afterwards.
        </Text>
      )}
    </Stack>
  )
}

function Connect({ c }: { c: DatabaseCluster }) {
  return (
    <Stack gap={4}>
      <Text size={FS.body} fw={600}>Connecting</Text>
      <Text size={FS.meta} c="dimmed">
        A client that lists every member and asks for a server that takes writes always reaches the primary, whichever it is.
      </Text>
      <Group gap="xs" wrap="nowrap">
        <Code fz={FS.micro} style={{ overflowX: 'auto', whiteSpace: 'nowrap' }} data-testid="cluster-connect">{c.connect}</Code>
        <CopyButton value={c.connect}>
          {({ copied, copy }) => (
            <Button size="compact-xs" variant="subtle" leftSection={<IconCopy size={12} />} onClick={copy}>{copied ? 'Copied' : 'Copy'}</Button>
          )}
        </CopyButton>
      </Group>
    </Stack>
  )
}

function Settings({ c, engine, fence, busy, onSave }: {
  c: DatabaseCluster; engine: string; fence: string; busy: boolean; onSave: (s: ClusterSettings) => void
}) {
  // MySQL and MariaDB positions are transaction counts; the rest are log bytes.
  const unit = engine === 'mysql' ? 1 : 1 << 20
  const [auto, setAuto] = useState(c.autoFailover)
  const [after, setAfter] = useState(c.failoverAfterS)
  const [lagMB, setLagMB] = useState(Math.round(c.maxLagBytes / unit))
  const [back, setBack] = useState(c.autoFailback)
  const [win, setWin] = useState(c.failbackWindow)
  const [pref, setPref] = useState<string | null>(c.members.find((m) => m.preferred)?.name ?? null)
  const okWindow = validWindow(win)
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>Failover</Text>
      <Checkbox label="Fail over automatically when the primary is lost" checked={auto} onChange={(e) => setAuto(e.currentTarget.checked)} />
      <Text size={FS.micro} c="dimmed" maw={720}>
        While this is on, the primary holds a lease that Argus renews every few seconds. If it loses Argus and every replica for longer than the
        lease ({after * 2} s), its agent {fence}, so a replica can be promoted without two servers taking writes.
        If only Argus is away and the replicas still {engine === 'postgres' ? 'stream' : 'replicate'}, nothing stops.
      </Text>
      <Group gap="md" align="flex-end">
        <NumberInput label="After the primary is lost for (s)" size="xs" w={200} value={after} min={10} max={240} allowDecimal={false}
          onChange={(v) => setAfter(Number(v) || 30)} />
        <NumberInput label={engine === 'mysql' ? 'Promote only within (transactions behind)' : 'Promote only within (MiB behind)'} size="xs" w={220}
          value={lagMB} min={0} allowDecimal={false}
          onChange={(v) => setLagMB(Number(v) || 0)} />
      </Group>
      <Checkbox label="Switch back to the preferred member once it has caught up" checked={back} onChange={(e) => setBack(e.currentTarget.checked)} />
      <Group gap="md" align="flex-end">
        <Select label="Preferred member" size="xs" w={220} value={pref} onChange={setPref} clearable
          data={c.members.map((m) => ({ value: m.name, label: m.hostname }))} />
        <TextInput label="Only between (UTC, HH:MM-HH:MM)" size="xs" w={220} value={win} placeholder="any time"
          onChange={(e) => setWin(e.currentTarget.value.trim())} error={okWindow ? undefined : 'like 02:00-04:00'} />
      </Group>
      <Group>
        <Button size="xs" loading={busy} disabled={!okWindow || (back && !pref)}
          title={back && !pref ? 'Switching back needs a preferred member' : undefined}
          onClick={() => onSave({ autoFailover: auto, failoverAfterS: after, maxLagBytes: lagMB * unit, autoFailback: back,
            failbackWindow: win, preferred: pref ?? '' })}>
          Save
        </Button>
      </Group>
    </Stack>
  )
}

function Remove({ c, busy, onRemove }: { c: DatabaseCluster; busy: boolean; onRemove: () => void }) {
  const [sure, setSure] = useState(false)
  return (
    <Box>
      <Group gap="xs">
        {sure ? (
          <Button size="xs" color="rose" loading={busy} disabled={Boolean(c.busySince)} onClick={() => { setSure(false); onRemove() }}>
            Confirm: stop treating these as a cluster
          </Button>
        ) : (
          <Button size="xs" variant="subtle" color="rose" onClick={() => setSure(true)}>Stop treating these as a cluster</Button>
        )}
      </Group>
      <Text size={FS.micro} c="dimmed">The servers keep running as they are; nothing is promoted or stopped by Argus after this.</Text>
    </Box>
  )
}

const STEP_COLOR: Record<UpgradeStep['state'], string> = {
  waiting: 'dimmed', running: 'azure', done: 'teal', failed: 'rose', skipped: 'dimmed',
}

function Steps({ steps }: { steps: UpgradeStep[] }) {
  return (
    <Stack gap={4} data-testid="cluster-upgrade-steps">
      {steps.map((s, i) => (
        <Group key={i} gap="xs" wrap="nowrap" align="flex-start">
          <Badge size="xs" variant="light" color={STEP_COLOR[s.state]} w={64}
            leftSection={s.state === 'running' ? <Loader size={8} color="azure" /> : undefined}>{s.state}</Badge>
          <Stack gap={0}>
            <Text size={FS.meta}>{upgradeStepWords(s)}</Text>
            {s.detail && <Text size={FS.micro} c={s.state === 'failed' ? 'rose' : 'dimmed'}>{s.detail}</Text>}
          </Stack>
        </Group>
      ))}
    </Stack>
  )
}

/**
 * A rolling upgrade of the members' server packages: the replicas, a
 * switchover, the old primary as a replica, and back. Each install is a
 * package run on the server, under the same approval policy as its Updates
 * tab.
 */
function Upgrade({ c, database, server, dba, busy, onStart }: {
  c: DatabaseCluster; database: Database; server: string; dba: boolean; busy: boolean; onStart: () => void
}) {
  const { data } = useQuery(upgradeQuery(database.id))
  const [sure, setSure] = useState(false)
  const u = data?.upgrade ?? c.upgrade
  const last = u?.steps?.length ? u : undefined
  const refusal = c.busySince ? 'Another change is running' : c.state !== 'healthy' ? 'Upgrade a healthy cluster' : undefined
  return (
    <Stack gap={SP.cozy} data-testid="cluster-upgrade">
      <Group gap="xs"><IconPackage size={16} /><Text size={FS.body} fw={600}>Rolling upgrade</Text></Group>
      <Text size={FS.micro} c="dimmed" maw={720}>
        Installs the {server} updates each server has waiting, one member at a time, so the database keeps taking writes: the replicas first,
        then a switchover, then the old primary as a replica. A new major version is not this: {server === 'Postgres'
          ? 'it is refused on a server in a cluster.'
          : 'it comes as a new package, which this never installs.'}
      </Text>
      {last && (
        <Stack gap={4}>
          <Text size={FS.meta}>
            {last.running ? 'Running' : last.error ? 'Stopped' : 'Finished'}
            {last.startedBy ? `, started by ${last.startedBy}` : ''}{last.startedAt ? ` ${relTime(last.startedAt)}` : ''}.
            {last.running && last.steps?.length ? (
              <> <TimeLeft size={FS.meta} startedAt={last.startedAt}
                fraction={last.steps.filter((s) => s.state === 'done' || s.state === 'skipped').length / last.steps.length} /></>
            ) : null}
          </Text>
          {last.error && <Text size={FS.meta} c="rose">{last.error}</Text>}
          <Steps steps={last.steps ?? []} />
        </Stack>
      )}
      {!u?.running && (data?.plan ? (
        <Stack gap={4}>
          <Text size={FS.meta}>What it would do now:</Text>
          <Steps steps={data.plan} />
          {dba && (
            <Group gap="xs">
              {sure ? (
                <Button size="xs" loading={busy} disabled={Boolean(refusal)} onClick={() => { setSure(false); onStart() }}>
                  Confirm: start the upgrade
                </Button>
              ) : (
                <Button size="xs" variant="light" disabled={Boolean(refusal)} title={refusal} onClick={() => setSure(true)}>
                  Upgrade the members
                </Button>
              )}
              <Text size={FS.micro} c="dimmed">Needs an admin of the organization, since it installs packages.</Text>
            </Group>
          )}
        </Stack>
      ) : data?.why ? <Text size={FS.meta} c="dimmed">{data.why}.</Text> : null)}
    </Stack>
  )
}
