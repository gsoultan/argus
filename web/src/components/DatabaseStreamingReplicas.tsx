import { useMemo, useState } from 'react'
import { Alert, Anchor, Badge, Box, Button, Checkbox, Group, Loader, Modal, Paper, Radio, Select, Stack, Table, Text, Textarea, TextInput } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconLock, IconPlayerPause, IconPlayerPlay } from '@tabler/icons-react'
import { ButtonLink } from '~/components/links'
import { AloneOr } from '~/components/ApproveOwn'
import { absTime, bytes, relTime } from '~/components/primitives'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  assetsQuery, databaseReplicasQuery, meQuery, readEndpointQuery, useAskReplica, useRemoveReadEndpoint, useSetReadEndpoint,
} from '~/lib/queries'
import { standbyReplayQuery, useChangeReplica, usePauseStandby } from '~/lib/standbyQueries'
import { clusterQuery, type ClusterView } from '~/lib/clusterApi'
import {
  DELAY_CHOICES, REPLICA_STATE_COLOR, canRecover, delayWords, endpointStatus, isIP, purposeLabel, replicaNameFor, replicaRefusal, replicaStage,
  serverAddresses, standbyHealth, targetRefusal, validReplicaName,
} from '~/lib/managedReplicas'
import { assetName } from '~/lib/assetType'
import { AGENT_LINK_COLOR, agentDownSentence, agentLinkOf } from '~/lib/reach'
import { FS } from '~/theme'
import { TimeLeft } from '~/components/TimeLeft'
import { expectFromRuns } from '~/lib/eta'
import { canSee } from '~/lib/roles'
import type { Database, DatabaseReplica, ReadEndpoint, ReadEndpointAsk, ReadEndpointChoice, ReplicaPurpose } from '~/types/domain'
import { serverPicker } from '~/components/serverPicker'

const MONO = { input: { fontFamily: 'var(--mantine-font-family-monospace)' } }

/*
Nodes of this database's Postgres on other servers Argus manages (mockup 08,
the managed-server half; db_replica.go, db_replica_purpose.go). A node copies
the whole server and streams every change; writes stay on the primary. Each
is for one thing: a standby takes reads and is never promoted, and may apply
changes late so a mistake on the primary can still be read on it; a failover
node is in the database's cluster, which Argus may promote. Asking is DBA
level and waits for an approver; the run then goes across both servers'
agents and adds the node to Argus.
*/

export function StreamingReplicas({ database, narrow }: { database: Database; narrow: boolean }) {
  const refusal = replicaRefusal(database)
  const { data, isLoading, error } = useQuery(databaseReplicasQuery(database.id, database.engine === 'postgres'))
  const endpoint = useQuery(readEndpointQuery(database.id, database.engine === 'postgres'))
  const [asking, setAsking] = useState(false)
  const [recovering, setRecovering] = useState<DatabaseReplica | null>(null)
  const [changing, setChanging] = useState<DatabaseReplica | null>(null)
  const rows = data ?? []
  const ep = endpoint.data?.endpoint ?? null
  return (
    <Box p="md">
      <Group justify="space-between" align="flex-start" mb="sm" wrap={narrow ? 'wrap' : 'nowrap'} gap="md">
        <Text size={FS.meta} c="dimmed" maw={680}>
          A copy of this whole Postgres server on another server, streaming every change from {database.hostname}. A <b>standby</b> takes
          reads, and can apply changes late so a table dropped or rows updated by mistake can still be read on it. A <b>failover</b> node
          is in the cluster and can take over if {database.hostname} is lost. Argus never restarts {database.hostname}.
        </Text>
        <Button size="xs" disabled={Boolean(refusal)} title={refusal ?? undefined} onClick={() => setAsking(true)} style={{ flexShrink: 0 }}>
          Add a node
        </Button>
      </Group>
      {refusal && <Alert color="slate" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{refusal}.</Text></Alert>}
      {error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
      {(ep || rows.some((r) => r.state === 'done')) && (
        <ReadEndpointSection database={database} narrow={narrow} endpoint={ep} choices={endpoint.data?.choices ?? []} pending={endpoint.data?.pending} />
      )}
      {isLoading ? <Loader size={16} /> : rows.length === 0 ? (
        <Text size={FS.meta} c="dimmed">No nodes of {database.hostname} were made from Argus yet.</Text>
      ) : narrow ? (
        <Stack gap="xs">
          {rows.map((r) => <NodeCard key={r.id} r={r} endpoint={ep} expectedMs={r.state === 'running' ? expectFromRuns(r, rows) : null}
            onRecover={() => setRecovering(r)} onChange={() => setChanging(r)} />)}
        </Stack>
      ) : (
        <Table verticalSpacing={6} fz={12} striped>
          <Table.Thead>
            <Table.Tr><Table.Th>Node</Table.Th><Table.Th>Where it is</Table.Th><Table.Th>Asked</Table.Th><Table.Th></Table.Th></Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map((r) => <ReplicaRow key={r.id} r={r} endpoint={ep} expectedMs={r.state === 'running' ? expectFromRuns(r, rows) : null}
              onRecover={() => setRecovering(r)} onChange={() => setChanging(r)} />)}
          </Table.Tbody>
        </Table>
      )}
      {asking && <AskReplica database={database} replicas={rows} onClose={() => setAsking(false)} />}
      {recovering && <RecoverData database={database} replica={rows.find((r) => r.id === recovering.id) ?? recovering} onClose={() => setRecovering(null)} />}
      {changing && <ChangeNode database={database} replica={changing} onClose={() => setChanging(null)} />}
    </Box>
  )
}

type NodeProps = {
  r: DatabaseReplica; endpoint: ReadEndpoint | null; expectedMs: number | null; onRecover: () => void; onChange: () => void
}

function ReplicaRow({ r, endpoint, expectedMs, onRecover, onChange }: NodeProps) {
  return (
    <Table.Tr data-testid="streaming-replica">
      <Table.Td>
        <Text size={FS.meta} fw={600}>{r.hostname}</Text>
        <Group gap={4} my={2} wrap="nowrap"><NodeBadges r={r} /></Group>
        <Text size={FS.micro} c="dimmed" ff="monospace" style={{ whiteSpace: 'nowrap' }}>{r.name}</Text>
        <Text size={FS.micro} c="dimmed" ff="monospace">{r.replicaAddress}</Text>
      </Table.Td>
      <Table.Td>
        <Group gap={6} wrap="nowrap" align="flex-start">
          <StateBadge r={r} />
          <NodeStatus r={r} endpoint={endpoint} expectedMs={expectedMs} />
        </Group>
      </Table.Td>
      <Table.Td>
        <Text size={FS.micro}>{r.requestedBy} · {relTime(r.createdAt)}</Text>
        <Text size={FS.micro} c="dimmed" lineClamp={1}>{r.reason}</Text>
      </Table.Td>
      <Table.Td ta="right">
        <Stack gap={4} align="flex-end"><NodeActions r={r} onRecover={onRecover} onChange={onChange} /></Stack>
      </Table.Td>
    </Table.Tr>
  )
}

// On a phone the table would be wider than the screen, so each node is a
// card: name and state on top, what it is doing under it, buttons last.
function NodeCard({ r, endpoint, expectedMs, onRecover, onChange }: NodeProps) {
  return (
    <Paper withBorder radius="md" p="sm" data-testid="streaming-replica">
      <Group justify="space-between" align="flex-start" wrap="nowrap" gap="xs">
        <Box miw={0}>
          <Text size={FS.body} fw={600} truncate>{r.hostname}</Text>
          <Text size={FS.micro} c="dimmed" ff="monospace" truncate>{r.name} · {r.replicaAddress}</Text>
        </Box>
        <StateBadge r={r} />
      </Group>
      <Group gap={4} mt={6}><NodeBadges r={r} /></Group>
      <Box mt={6}><NodeStatus r={r} endpoint={endpoint} expectedMs={expectedMs} /></Box>
      <Group gap="xs" mt="sm"><NodeActions r={r} onRecover={onRecover} onChange={onChange} /></Group>
    </Paper>
  )
}

function NodeBadges({ r }: { r: DatabaseReplica }) {
  return (
    <>
      <Badge size="sm" variant="outline" color="slate" radius="sm" tt="none" data-testid="replica-purpose">{purposeLabel(r)}</Badge>
      {r.pausedAt && <Badge size="sm" variant="light" color="amber" radius="sm" tt="none">Paused</Badge>}
    </>
  )
}

function StateBadge({ r }: { r: DatabaseReplica }) {
  return (
    <Badge size="sm" variant="light" radius="sm" color={REPLICA_STATE_COLOR[r.state]} style={{ flexShrink: 0 }}
      leftSection={r.state === 'running' ? <Loader size={8} color="azure" /> : undefined}>{r.state}</Badge>
  )
}

function NodeStatus({ r, endpoint, expectedMs }: { r: DatabaseReplica; endpoint: ReadEndpoint | null; expectedMs: number | null }) {
  const words = r.state === 'running' && r.detail ? `${replicaStage(r)} · ${r.detail}` : replicaStage(r)
  const health = standbyHealth(r)
  const inEndpoint = endpointStatus(r, endpoint)
  return (
    <Box>
      {!health && <Text size={FS.meta} lineClamp={2}>{words}</Text>}
      {r.state === 'running' && (
        <TimeLeft startedAt={r.startedAt} expectedMs={expectedMs}
          unknown="No replica of this database has finished being made yet, so there is nothing to go by." />
      )}
      {health && (
        <Text size={FS.meta} c={health.color === 'teal' ? undefined : health.color} fw={health.color === 'teal' ? undefined : 600}>
          {health.words}{r.watchedAt ? ` · as of ${relTime(r.watchedAt)}` : ''}
        </Text>
      )}
      {health && !r.streaming && r.retainedBytes !== undefined && r.retainedBytes > 0 && (
        <Text size={FS.micro} c="amber">Its slot keeps {bytes(r.retainedBytes)} of WAL on {r.primaryHostname}, growing until the replica is back.</Text>
      )}
      {inEndpoint && <Text size={FS.micro} c={inEndpoint.color} data-testid="replica-endpoint">{inEndpoint.words}</Text>}
      {r.state === 'done' && r.watchError && <Text size={FS.micro} c="dimmed">Last check failed: {r.watchError}</Text>}
      {r.state === 'done' && r.detail && <Text size={FS.micro} c="dimmed">{r.detail}</Text>}
      {r.error && <Text size={FS.micro} c={r.state === 'failed' ? 'rose' : 'dimmed'}>{r.error}</Text>}
    </Box>
  )
}

function NodeActions({ r, onRecover, onChange }: { r: DatabaseReplica; onRecover: () => void; onChange: () => void }) {
  return (
    <>
      {canRecover(r) && <Button size="compact-xs" variant="light" onClick={onRecover}>Recover data</Button>}
      {r.state === 'done' && r.replicaDatabaseId && <Button size="compact-xs" variant="subtle" onClick={onChange}>Change</Button>}
      {r.replicaDatabaseId && (
        <ButtonLink to="/databases/$dbId" params={{ dbId: r.replicaDatabaseId }} size="compact-xs" variant="subtle">Open</ButtonLink>
      )}
    </>
  )
}

/*
The read endpoint (cloud scaling 8c-2; db_read_endpoint.go): a target group
of a network load balancer that Argus keeps to the primary, if asked, and
the replicas that are not behind. Setting it is an admin's, on top of DBA
access to the database; the server says no to anyone else as well.
*/
function ReadEndpointSection({ database, narrow, endpoint, choices, pending }: {
  database: Database; narrow: boolean; endpoint: ReadEndpoint | null; choices: ReadEndpointChoice[]; pending?: ReadEndpointAsk
}) {
  const { data: me } = useQuery(meQuery())
  const admin = canSee(me?.role, 'admin')
  const remove = useRemoveReadEndpoint()
  const [editing, setEditing] = useState(false)
  const usable = choices.filter((c) => !c.problem)
  const why = !admin ? 'Setting a read endpoint needs the admin or owner role'
    : pending ? 'A change to it already waits for approval'
    : usable.length === 0 ? `No target group in a connected account takes TCP on port ${database.port} to instances` : undefined
  const drop = async () => {
    try {
      await remove.mutateAsync({ id: database.id })
      notifyOk('Read endpoint removed', `What Argus put in ${endpoint!.targetName} came out; anything put in by hand stays.`)
    } catch (err) {
      notifyError('Not removed', err)
    }
  }
  const primaryHealth = endpoint?.primaryInstance ? endpoint.health[endpoint.primaryInstance] : undefined
  return (
    <Paper withBorder p="sm" mb="sm" radius="md" data-testid="read-endpoint">
      <Group justify="space-between" align="flex-start" wrap={narrow ? 'wrap' : 'nowrap'} gap={narrow ? 'xs' : 'md'}>
        <Box>
          <Text size={FS.body} fw={600}>Read endpoint</Text>
          {pending && (
            <Alert color="amber" variant="light" p="xs" my={4} icon={<IconLock size={14} />} data-testid="read-endpoint-pending">
              <Text size={FS.meta}>Waiting for approval: {pending.summary}.</Text>
              <Text size={FS.micro} c="dimmed">
                Asked by {pending.requestedBy} · {relTime(pending.requestedAt)}{pending.reason ? ` · ${pending.reason}` : ''}.
                Someone else approves it in <Anchor href="/approvals" size={FS.micro}>Approvals</Anchor>; nothing goes in until then.
              </Text>
            </Alert>
          )}
          {endpoint ? (
            <>
              <Text size={FS.meta}>
                Target group <Text span fw={600} size={FS.meta}>{endpoint.targetName}</Text> in {endpoint.accountName} {endpoint.region}, kept by Argus.
                A replica more than a minute behind for five minutes is taken out, and put back when it catches up.
              </Text>
              <Text size={FS.micro} c={endpoint.note ? 'rose' : 'dimmed'}>
                {endpoint.includePrimary
                  ? endpoint.primaryInstance
                    ? `${database.hostname} (the primary) is in${primaryHealth ? ` · ${primaryHealth}` : ''}.`
                    : `${database.hostname} (the primary) is not in${endpoint.note ? `: ${endpoint.note}` : ' yet'}.`
                  : `${database.hostname} (the primary) is left out; writes never go through this endpoint either way.`}
              </Text>
              {!endpoint.includePrimary && endpoint.note && <Text size={FS.micro} c="rose">{endpoint.note}</Text>}
              <Text size={FS.micro} c="dimmed">Set by {endpoint.setBy} · {relTime(endpoint.setAt)}. A DNS name for it is not made by Argus.</Text>
            </>
          ) : (
            <Text size={FS.meta} c="dimmed" maw={640}>
              Send reads to one address: pick a network load balancer’s target group on port {database.port}, and Argus keeps the replicas
              that are not behind in it. Make the target group under Cloud first if there is none.
            </Text>
          )}
        </Box>
        <Group gap="xs" wrap="nowrap" style={{ flexShrink: 0 }}>
          {endpoint && admin && (
            <Button size="xs" variant="subtle" color="rose" loading={remove.isPending} onClick={() => void drop()}>Remove</Button>
          )}
          <Button size="xs" variant={endpoint ? 'default' : 'light'} disabled={Boolean(why)} title={why} onClick={() => setEditing(true)}>
            {endpoint ? 'Change' : 'Set a read endpoint'}
          </Button>
        </Group>
      </Group>
      {editing && <SetReadEndpoint database={database} endpoint={endpoint} choices={choices} onClose={() => setEditing(false)} />}
    </Paper>
  )
}

const choiceKey = (c: Pick<ReadEndpointChoice, 'accountId' | 'region' | 'targetGroup'>) => `${c.accountId}|${c.region}|${c.targetGroup}`

function SetReadEndpoint({ database, endpoint, choices, onClose }: {
  database: Database; endpoint: ReadEndpoint | null; choices: ReadEndpointChoice[]; onClose: () => void
}) {
  const set = useSetReadEndpoint()
  const [key, setKey] = useState<string | null>(endpoint ? choiceKey(endpoint) : null)
  const [primary, setPrimary] = useState(endpoint?.includePrimary ?? true)
  const [reason, setReason] = useState('')
  const picked = choices.find((c) => choiceKey(c) === key)
  const moving = endpoint && picked && choiceKey(endpoint) !== key
  const submit = async () => {
    if (!picked) return
    try {
      const out = await set.mutateAsync({ id: database.id, accountId: picked.accountId, region: picked.region,
        targetGroup: picked.targetGroup, includePrimary: primary, reason: reason.trim() || undefined })
      if ('state' in out) {
        notifyOk('Sent to approvers', `${picked.accountName} is ${out.environment}: nothing goes in ${picked.name} until someone else approves it in Approvals.`)
      } else {
        notifyOk('Read endpoint set', out.note ? out.note : `Argus keeps ${out.targetName} from now on.`)
      }
      onClose()
    } catch (err) {
      notifyError('Not set', err)
    }
  }
  return (
    <Modal opened onClose={onClose} title={`Read endpoint for ${database.dbname}`} centered size="lg">
      <Stack gap="sm">
        <Select label="Target group" placeholder="Pick a target group" value={key} onChange={setKey} searchable
          description={`A network load balancer’s target group: TCP, instance targets, port ${database.port}.`}
          nothingFoundMessage={`No target group on port ${database.port}`}
          data={choices.map((c) => ({
            value: choiceKey(c),
            label: `${c.name}${c.balancer ? ` (${c.balancer})` : ''} · ${c.accountName} ${c.region}${c.problem ? ` · ${c.problem}` : ''}`,
            disabled: Boolean(c.problem),
          }))} />
        <Checkbox label={`Include ${database.hostname}, the primary`} checked={primary} onChange={(e) => setPrimary(e.currentTarget.checked)}
          description="It takes reads too, and is never taken out for lag. Leave it out to keep reads off it entirely." />
        <Box>
          <Text size={FS.body} fw={600} mb={4}>What Argus does</Text>
          <Stack gap={2}>
            <Text size={FS.meta}>1 · Puts in each replica of {database.dbname} whose server is an instance in the same account and region{primary ? `, and ${database.hostname}` : ''}.</Text>
            <Text size={FS.meta}>2 · Every minute, after the lag check: takes out a replica that has been behind for five minutes, and puts it back once it catches up.</Text>
            <Text size={FS.meta}>3 · Only ever takes out what it put in. Targets added by hand stay. In the cloud it runs as argus-replicas.</Text>
          </Stack>
        </Box>
        <Textarea label="Why (approvers see this on production)" value={reason} onChange={(e) => setReason(e.currentTarget.value)}
          autosize minRows={1} maxLength={500} placeholder="Send the hourly reports to the replicas" />
        <Text size={FS.micro} c="dimmed">On a production account this waits for someone else in Approvals before anything goes in.</Text>
        {moving && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>What Argus put in {endpoint!.targetName} comes out first.</Text>
          </Alert>
        )}
        <Group gap="xs">
          <Button onClick={() => void submit()} loading={set.isPending} disabled={!picked || Boolean(picked.problem)}>
            {endpoint ? 'Save' : 'Set read endpoint'}
          </Button>
          <Button variant="default" onClick={onClose}>Cancel</Button>
        </Group>
        <Text size={FS.micro} c="dimmed">Writes still go to {database.hostname} directly. Argus does not make a DNS name for the endpoint.</Text>
      </Stack>
    </Modal>
  )
}

export function AskReplica({ database, replicas, onClose }: { database: Database; replicas: DatabaseReplica[]; onClose: () => void }) {
  const assets = useQuery(assetsQuery())
  const ask = useAskReplica()
  const all = assets.data ?? []
  const primary = all.find((a) => a.id === database.assetId)
  const options = useMemo(() => all
    .filter((a) => (a.kind ?? 'server') === 'server' && a.id !== database.assetId)
    .map((a) => ({ a, why: targetRefusal(a, database, replicas) }))
    .sort((x, y) => Number(Boolean(x.why)) - Number(Boolean(y.why)) || assetName(x.a).localeCompare(assetName(y.a))),
  [all, database, replicas])
  const [targetId, setTargetId] = useState<string | null>(null)
  const target = all.find((a) => a.id === targetId)
  const [purpose, setPurpose] = useState<ReplicaPurpose>('standby')
  const [delay, setDelay] = useState(0)
  const cluster = useQuery(clusterQuery(database.id, purpose === 'failover'))
  const [name, setName] = useState('')
  const [named, setNamed] = useState(false)
  const [replicaAddr, setReplicaAddr] = useState('')
  const [primaryAddr, setPrimaryAddr] = useState('')
  const [reason, setReason] = useState('')

  const pick = (id: string | null) => {
    setTargetId(id)
    const t = all.find((a) => a.id === id)
    if (!t) return
    if (!named) setName(replicaNameFor(t.hostname))
    setReplicaAddr(serverAddresses(t)[0] ?? '')
  }
  const primaryDefault = primary ? serverAddresses(primary)[0] ?? primary.address : ''
  const primaryAt = primaryAddr.trim() || primaryDefault
  const nameError = name && !validReplicaName(name) ? 'A lowercase letter, then lowercase letters, digits and _, up to 40' : undefined
  const replicaError = replicaAddr.trim() && !isIP(replicaAddr.trim()) ? `An IP address, as ${database.hostname} sees ${target?.hostname ?? 'the replica'}` : undefined
  const ok = Boolean(target) && !targetRefusal(target!, database, replicas) && validReplicaName(name) && isIP(replicaAddr.trim())
    && Boolean(primaryAt) && reason.trim().length > 0

  const submit = async () => {
    try {
      await ask.mutateAsync({ id: database.id, assetId: targetId!, name, replicaAddress: replicaAddr.trim(),
        primaryAddress: primaryAddr.trim() || undefined, reason: reason.trim(), purpose, applyDelayS: purpose === 'standby' ? delay : 0 })
      notifyOk('Sent to approvers', `Nothing changes on ${database.hostname} or ${target!.hostname} until an approver says yes. Progress shows here.`)
      onClose()
    } catch (err) {
      notifyError('Not asked', err)
    }
  }

  return (
    <Modal opened onClose={onClose} title={`Add a node to ${database.dbname}`} centered size="lg">
      <Stack gap="sm">
        <Text size={FS.meta} c="dimmed">Postgres on {database.hostname}. The new node copies the whole server, every database on it, and streams every change; writes stay on {database.hostname}.</Text>
        <PurposePicker database={database} purpose={purpose} onPurpose={setPurpose} delay={delay} onDelay={setDelay}
          clusterWords={failoverWords(database, cluster.data)} />
        <Select label="Server for the new node" placeholder={assets.isPending ? 'Reading servers…' : 'Pick a server'} searchable value={targetId} onChange={pick}
          description="An Argus server with the same Postgres major version installed and nothing of its own in it yet."
          nothingFoundMessage="No other servers"
          {...serverPicker(options.map(({ a, why }) => ({ ...a, why })), { suffix: (a) => a.why ? ` · ${a.why}` : undefined, disabled: (a) => Boolean(a.why) })} />
        <Group grow align="flex-start">
          <TextInput label="Node name" value={name} styles={MONO} error={nameError} maxLength={40}
            description={name && validReplicaName(name) ? `Role argus_repl_${name}, slot argus_replica_${name}` : undefined}
            onChange={(e) => { setName(e.currentTarget.value.toLowerCase()); setNamed(true) }} />
          <AddressInput label={`The node’s address, as ${database.hostname} sees it`} value={replicaAddr} onChange={setReplicaAddr}
            choices={target ? serverAddresses(target) : []} error={replicaError} />
        </Group>
        <AddressInput label={`${database.hostname}’s address, as the node reaches it`} value={primaryAddr} onChange={setPrimaryAddr}
          placeholder={primaryDefault} choices={primary ? serverAddresses(primary) : []}
          description={primaryAddr ? undefined : `Leave empty for ${primaryDefault || 'the address Argus has'}`} />
        <Textarea label="Why (approvers see this)" value={reason} onChange={(e) => setReason(e.currentTarget.value)} autosize minRows={2}
          maxLength={500} placeholder={purpose === 'failover' ? 'Keep orders writable if orders-db-01 goes down'
            : delay ? 'A safety copy an hour behind, in case a table is dropped by mistake' : 'Reports read the whole orders table every hour; take those reads off the primary'} />

        <Box>
          <Text size={FS.body} fw={600} mb={4}>What happens, once approved</Text>
          <Stack gap={2}>
            <Text size={FS.meta}>1 · Argus checks {database.hostname}: wal_level, free WAL senders and slots, listen_addresses. One that needs a restart stops it here, with the value to set.</Text>
            <Text size={FS.meta}>2 · The agent on {target?.hostname ?? 'the replica server'} checks its Postgres is the same major version and holds nothing of its own.</Text>
            <Text size={FS.meta}>3 · On {database.hostname}: replication role <Text span ff="monospace" size={FS.meta}>argus_repl_{name || '…'}</Text> and slot <Text span ff="monospace" size={FS.meta}>argus_replica_{name || '…'}</Text>, and one pg_hba.conf line with a reload if no rule lets the replica in.</Text>
            <Text size={FS.meta}>4 · {target?.hostname ?? 'The replica server'} stops its Postgres, keeps its empty data directory aside, copies with pg_basebackup and starts as a replica.</Text>
            <Text size={FS.meta}>5 · It is added to Argus as {database.dbname} on {target?.hostname ?? 'that server'}, with {database.dbname}’s access made read.</Text>
            <Text size={FS.meta}>6 · {purpose === 'failover' ? failoverStep(database, cluster.data)
              : delay ? `It is set to apply changes ${delayWords(delay)} late (recovery_min_apply_delay, a reload), and kept out of the read endpoint.`
              : 'It stays a standby: it takes reads and is never promoted.'}</Text>
          </Stack>
        </Box>
        <Alert color="teal" variant="light" p="xs" title="No password stored">
          <Text size={FS.meta}>The replication password is made on the replica server and stays there. {database.hostname} only gets its SCRAM verifier, and Argus keeps neither.</Text>
        </Alert>
        <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
          <Text size={FS.meta}>Needs an approver: it changes {database.hostname} and replaces {target?.hostname ?? 'the replica server'}’s Postgres data. If it fails, the role, slot and pg_hba.conf line come off {database.hostname} again.</Text>
        </Alert>
        {target && !target.tunnelConnected && <Alert color={AGENT_LINK_COLOR[agentLinkOf(target)]} variant="light" p="xs">{agentDownSentence(target)}</Alert>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={ask.isPending} disabled={!ok}>Ask to add the node</Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          <Text size={FS.micro} c="dimmed"><AloneOr kind="requests" what="the replica">Approvers · 60 min to decide</AloneOr></Text>
        </Group>
      </Stack>
    </Modal>
  )
}

function AddressInput({ label, value, onChange, choices, error, placeholder, description }: {
  label: string; value: string; onChange: (v: string) => void; choices: string[]; error?: string; placeholder?: string; description?: string
}) {
  return (
    <Box>
      <TextInput label={label} value={value} onChange={(e) => onChange(e.currentTarget.value)} styles={MONO} error={error}
        placeholder={placeholder} description={description} />
      {choices.length > 1 && (
        <Group gap={4} mt={4}>
          {choices.slice(0, 4).map((c) => (
            <Button key={c} size="compact-xs" variant={c === value ? 'light' : 'subtle'} ff="monospace" onClick={() => onChange(c)}>{c}</Button>
          ))}
        </Group>
      )}
    </Box>
  )
}


/** What the database's cluster is, in a sentence about a failover node joining it. */
function failoverWords(database: Database, view: ClusterView | undefined): string {
  const c = view?.cluster
  if (c) {
    const others = c.members.filter((m) => m.role !== 'primary').map((m) => m.hostname)
    return `Joins the cluster of ${database.hostname}${others.length ? ` and ${others.join(', ')}` : ''}. Argus may promote it if ${database.hostname} is lost.`
  }
  return `Makes a cluster of ${database.hostname} and this node. Automatic failover stays off until you turn it on under Cluster.`
}

function failoverStep(database: Database, view: ClusterView | undefined): string {
  return view?.cluster
    ? `Argus checks it answers as a replica, and adds it to ${database.dbname}’s cluster.`
    : `Argus makes a cluster of ${database.hostname} and it; automatic failover stays off until it is turned on under Cluster.`
}

/*
What a node is for, asked first: it decides what Argus does once the node
streams. A failover node is never delayed: one that is behind on purpose
cannot take over.
*/
function PurposePicker({ database, purpose, onPurpose, delay, onDelay, clusterWords }: {
  database: Database; purpose: ReplicaPurpose; onPurpose: (p: ReplicaPurpose) => void; delay: number; onDelay: (s: number) => void; clusterWords: string
}) {
  return (
    <Radio.Group label="What is the new node for?" value={purpose} onChange={(v) => onPurpose(v as ReplicaPurpose)}>
      <Stack gap={6} mt={4}>
        <Radio.Card value="standby" radius="md" p="sm" data-testid="purpose-standby">
          <Group wrap="nowrap" align="flex-start" gap="sm">
            <Radio.Indicator mt={2} />
            <Box style={{ minWidth: 0, flex: 1 }}>
              <Text fw={600} size={FS.body}>Standby</Text>
              <Text size={FS.meta} c="dimmed">A copy that takes reads and is never made the primary.</Text>
            </Box>
          </Group>
        </Radio.Card>
        <Radio.Card value="failover" radius="md" p="sm" data-testid="purpose-failover">
          <Group wrap="nowrap" align="flex-start" gap="sm">
            <Radio.Indicator mt={2} />
            <Box style={{ minWidth: 0 }}>
              <Text fw={600} size={FS.body}>Failover</Text>
              <Text size={FS.meta} c="dimmed">Applies changes as they come, to take over if {database.hostname} is lost.</Text>
              {purpose === 'failover' && <Text size={FS.micro} c="dimmed" mt={4}>{clusterWords}</Text>}
            </Box>
          </Group>
        </Radio.Card>
      </Stack>
      {purpose === 'standby' && (
        <Box mt="xs" data-testid="standby-delay">
          <Select size="xs" w={200} label="Apply changes late" value={String(delay)} allowDeselect={false}
            onChange={(v) => onDelay(Number(v ?? 0))} data={DELAY_CHOICES.map((c) => ({ value: String(c.value), label: c.label }))} />
          <Text size={FS.micro} c="dimmed" mt={4}>
            {delay
              ? `A table dropped or rows updated by mistake on ${database.hostname} reach this copy only ${delayWords(delay)} later. Pause it before then and copy what you need back. It is kept out of the read endpoint, since what it shows is old on purpose.`
              : 'For protection against mistakes on the primary, pick a delay: the copy then lags by that much on purpose.'}
          </Text>
        </Box>
      )}
    </Radio.Group>
  )
}

/*
Getting back what a mistake on the primary changed, from a standby that
applies changes late: pause it before the mistake reaches it, read the rows
off it, write them back on the primary, resume. Where it is comes from the
standby itself, every ten seconds while this is open.
*/
export function RecoverData({ database, replica, onClose }: { database: Database; replica: DatabaseReplica; onClose: () => void }) {
  const replay = useQuery(standbyReplayQuery(database.id, replica.id))
  const pause = usePauseStandby()
  const st = replay.data?.replay
  const paused = st?.paused ?? Boolean(replica.pausedAt)
  const delay = st?.applyDelayS ?? replica.applyDelayS ?? 0
  const act = async (p: boolean) => {
    try {
      await pause.mutateAsync({ id: database.id, replicaId: replica.id, pause: p })
      await replay.refetch()
      notifyOk(p ? 'Paused' : 'Resumed', p
        ? `${replica.hostname} applies nothing more until you resume it. Changes keep arriving and wait on its disk.`
        : `${replica.hostname} applies the waiting changes${delay ? `, catching up to ${delayWords(delay)} behind` : ''}.`)
    } catch (err) {
      notifyError(p ? 'Not paused' : 'Not resumed', err)
    }
  }
  return (
    <Modal opened onClose={onClose} title={`Recover data from ${replica.hostname}`} centered size="lg">
      <Stack gap="sm">
        {replay.error && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>{String((replay.error as Error).message ?? replay.error)}</Text></Alert>}
        <Paper withBorder p="sm" radius="md" data-testid="standby-now">
          <Group justify="space-between" wrap="nowrap" align="flex-start">
            <Box>
              <Group gap={6}>
                <Text size={FS.body} fw={600}>{paused ? 'Paused' : delay ? `Applying changes ${delayWords(delay)} late` : 'Applying changes as they come'}</Text>
                {replay.isFetching && <Loader size={10} />}
              </Group>
              <Text size={FS.meta}>
                {st?.replayedAt
                  ? <>It shows {database.hostname} as it was at <b>{absTime(st.replayedAt)}</b> ({relTime(st.replayedAt)}).</>
                  : replay.isPending ? 'Asking the standby…' : 'It has applied nothing since it last started, so it shows the moment it started from.'}
              </Text>
              <Text size={FS.micro} c="dimmed">
                {paused
                  ? `Nothing more is applied until it is resumed${replica.pausedBy ? ` · paused by ${replica.pausedBy}` : ''}${replica.pausedAt ? ` ${relTime(replica.pausedAt)}` : ''}.`
                  : delay ? `A mistake made on ${database.hostname} now reaches it in about ${delayWords(delay)}.` : 'With no delay, a mistake reaches it within seconds: pause it at once.'}
              </Text>
            </Box>
            {paused ? (
              <Button size="xs" leftSection={<IconPlayerPlay size={14} />} loading={pause.isPending} onClick={() => void act(false)}>Resume</Button>
            ) : (
              <Button size="xs" color="amber" leftSection={<IconPlayerPause size={14} />} loading={pause.isPending} onClick={() => void act(true)}>Pause now</Button>
            )}
          </Group>
        </Paper>
        <Box>
          <Text size={FS.body} fw={600} mb={4}>Getting rows back</Text>
          <Stack gap={2}>
            <Text size={FS.meta}>1 · Pause it before the mistake reaches it. Check the time above is before the mistake.</Text>
            <Text size={FS.meta}>2 · Open {database.dbname} on {replica.hostname} and read what was lost: it is read only, and holds the rows as they were.</Text>
            <Text size={FS.meta}>3 · Write them back on {database.hostname}, from its own query workspace.</Text>
            <Text size={FS.meta}>4 · Resume. It then applies everything it held back, the mistake too, and is {delay ? `${delayWords(delay)} behind` : 'current'} again.</Text>
          </Stack>
        </Box>
        <Alert color="amber" variant="light" p="xs">
          <Text size={FS.meta}>While it is paused, changes from {database.hostname} wait on {replica.hostname}’s disk and its lag grows: the lag bell stays quiet for a pause made here.</Text>
        </Alert>
        <Group gap="xs">
          {replica.replicaDatabaseId && (
            <ButtonLink to="/databases/$dbId" params={{ dbId: replica.replicaDatabaseId }} size="xs" variant="light">Open {database.dbname} on {replica.hostname}</ButtonLink>
          )}
          <Button variant="default" size="xs" onClick={onClose}>Close</Button>
        </Group>
        <Text size={FS.micro} c="dimmed">Older than the delay? Point-in-time recovery makes a copy of {database.hostname} as of any moment its WAL archive covers.</Text>
      </Stack>
    </Modal>
  )
}

/** Changes what a finished node is for, or a standby's delay. */
export function ChangeNode({ database, replica, onClose }: { database: Database; replica: DatabaseReplica; onClose: () => void }) {
  const change = useChangeReplica()
  const [purpose, setPurpose] = useState<ReplicaPurpose>(replica.purpose ?? 'standby')
  const [delay, setDelay] = useState(replica.applyDelayS ?? 0)
  const cluster = useQuery(clusterQuery(database.id))
  const was = replica.purpose ?? 'standby'
  const same = purpose === was && (purpose === 'failover' || delay === (replica.applyDelayS ?? 0))
  const save = async () => {
    try {
      const out = await change.mutateAsync({ id: database.id, replicaId: replica.id, purpose, applyDelayS: purpose === 'standby' ? delay : 0 })
      notifyOk('Saved', `${replica.hostname} is ${purposeLabel(out).toLowerCase()} now.`)
      onClose()
    } catch (err) {
      notifyError('Not changed', err)
    }
  }
  return (
    <Modal opened onClose={onClose} title={`What ${replica.hostname} is for`} centered size="lg">
      <Stack gap="sm">
        <PurposePicker database={database} purpose={purpose} onPurpose={setPurpose} delay={delay} onDelay={setDelay}
          clusterWords={failoverWords(database, cluster.data)} />
        {was === 'standby' && purpose === 'failover' && (replica.applyDelayS || replica.pausedAt) && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>Its {replica.pausedAt ? 'pause and ' : ''}delay come off first, so it catches up with {database.hostname} before it joins the cluster.</Text>
          </Alert>
        )}
        {was === 'failover' && purpose === 'standby' && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>It leaves the cluster and is never promoted. The cluster’s last replica cannot leave: stop the cluster under Cluster instead.</Text>
          </Alert>
        )}
        <Group gap="xs">
          <Button onClick={() => void save()} loading={change.isPending} disabled={same}>Save</Button>
          <Button variant="default" onClick={onClose}>Cancel</Button>
        </Group>
        <Text size={FS.micro} c="dimmed">Recorded in the audit log. The delay is set on {replica.hostname} with a reload, never a restart.</Text>
      </Stack>
    </Modal>
  )
}
