import { useState } from 'react'
import {
  Alert, Anchor, Badge, Box, Button, Code, Drawer, Group, Loader, Modal, Progress, SegmentedControl, Select, Stack, Table, Text, Textarea, TextInput,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconLock } from '@tabler/icons-react'
import { AloneOr } from '~/components/ApproveOwn'
import { bytes, relTime } from '~/components/primitives'
import { TimeLeft } from '~/components/TimeLeft'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  KIND_WORDS, STATE_COLOR, STATE_WORDS, WEIGHT_WORDS, isActive, maintenanceQuery, progressFraction, progressWords, runRefusal, savedWords, targetFor,
  useCancelMaint, useRunMaint, type MaintKind, type MaintKindName, type MaintRun, type MaintTarget,
} from '~/lib/maintApi'
import { FS, INK } from '~/theme'
import type { Database, DBLevel } from '~/types/domain'

const MONO = { input: { fontFamily: 'var(--mantine-font-family-monospace)' } }

/** What Performance hands over when its Run button is pressed. */
export interface MaintSeed { kind: MaintKindName; target: MaintTarget }

/*
Maintenance on a Postgres database (internal/control/maint_runs.go): one
statement at a time, built by Argus from a kind and a target and run by the
agent on the server, with its progress read from Postgres. Everyone with
access sees what ran; running one is DBA level, and a heavy one on a
database whose writes wait for approval waits for someone else first.
*/
export function MaintenancePanel({ database, level, narrow, seed, onSeedUsed }: {
  database: Database; level?: DBLevel; narrow?: boolean; seed?: MaintSeed | null; onSeedUsed?: () => void
}) {
  const { data, isLoading, error } = useQuery(maintenanceQuery(database.id))
  const [asking, setAsking] = useState(false)
  const [openId, setOpenId] = useState<string | null>(null)
  const refusal = runRefusal(level, data)
  const runs = data?.runs ?? []
  const active = runs.filter((r) => isActive(r) || r.state === 'waiting')
  const history = runs.filter((r) => !isActive(r) && r.state !== 'waiting')
  const open = runs.find((r) => r.id === openId)
  const asked = asking || Boolean(seed)
  const close = () => { setAsking(false); onSeedUsed?.() }
  return (
    <Box p="md" data-testid="maintenance">
      <Group justify="space-between" align="flex-start" mb="sm" wrap="nowrap" gap="md">
        <Text size={FS.meta} c="dimmed" maw={640}>
          Vacuum, analyze and rebuild indexes on {database.dbname}, one at a time, run by the agent on {database.hostname}. Reads and writes go on while
          each runs; progress comes from Postgres, and a cancel stops the statement and drops whatever a stopped rebuild left.
        </Text>
        <Button size="xs" disabled={Boolean(refusal)} title={refusal ?? undefined} onClick={() => setAsking(true)} style={{ flexShrink: 0 }}>
          Run maintenance
        </Button>
      </Group>
      {error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
      {isLoading ? <Loader size={16} /> : (
        <Stack gap="md">
          <Box>
            <Text size={FS.body} fw={600} mb={4}>Running</Text>
            {active.length === 0
              ? <Text size={FS.meta} c="dimmed">Nothing runs or waits on {database.dbname} now.</Text>
              : <RunTable runs={active} narrow={Boolean(narrow)} onOpen={setOpenId} />}
          </Box>
          <Box>
            <Text size={FS.body} fw={600} mb={4}>History</Text>
            {history.length === 0
              ? <Text size={FS.meta} c="dimmed">No maintenance was run on {database.dbname} from Argus yet.</Text>
              : <RunTable runs={history} narrow={Boolean(narrow)} onOpen={setOpenId} />}
          </Box>
        </Stack>
      )}
      {asked && data && (
        <RunForm database={database} kinds={data.kinds} seed={seed ?? undefined} refusal={refusal} onClose={close}
          onStarted={(r) => { close(); setOpenId(r.id) }} />
      )}
      {open && <RunDrawer database={database} run={open} level={level} narrow={Boolean(narrow)} onClose={() => setOpenId(null)} />}
    </Box>
  )
}

function RunTable({ runs, narrow, onOpen }: { runs: MaintRun[]; narrow: boolean; onOpen: (id: string) => void }) {
  return (
    <Table verticalSpacing={6} fz={12} striped highlightOnHover>
      <Table.Thead>
        <Table.Tr><Table.Th>Statement</Table.Th>{!narrow && <Table.Th>State</Table.Th>}{!narrow && <Table.Th>Asked</Table.Th>}<Table.Th></Table.Th></Table.Tr>
      </Table.Thead>
      <Table.Tbody>
        {runs.map((r) => (
          <Table.Tr key={r.id} data-testid="maint-run">
            <Table.Td>
              <Text size={FS.meta} ff="monospace" style={{ overflowWrap: 'anywhere' }}>{r.statement}</Text>
              <Badge size="xs" variant="outline" radius="sm" color={WEIGHT_WORDS[r.weight].color}>{WEIGHT_WORDS[r.weight].label}</Badge>
              {narrow && <Box mt={4}><RunState r={r} /></Box>}
            </Table.Td>
            {!narrow && <Table.Td><RunState r={r} /></Table.Td>}
            {!narrow && <Table.Td><Text size={FS.micro}>{r.requestedBy} · {relTime(r.createdAt)}</Text></Table.Td>}
            <Table.Td ta="right"><Button size="compact-xs" variant="light" onClick={() => onOpen(r.id)}>Open</Button></Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  )
}

function RunState({ r }: { r: MaintRun }) {
  return (
    <>
      <StateBadge r={r} />
      <Text size={FS.micro} c={r.state === 'failed' ? INK.denied : 'dimmed'} lineClamp={2}>{rowWords(r)}</Text>
    </>
  )
}

function StateBadge({ r }: { r: MaintRun }) {
  return (
    <Badge size="sm" variant="light" radius="sm" color={STATE_COLOR[r.state]}
      leftSection={r.state === 'running' ? <Loader size={8} color="azure" /> : undefined}>{STATE_WORDS[r.state]}</Badge>
  )
}

function rowWords(r: MaintRun): string {
  if (r.state === 'running') return r.progress?.waiting ? `waiting for ${r.progress.waiting}` : progressWords(r.progress)
  if (r.state === 'done') return savedWords(r, bytes) ?? (r.finishedAt ? `finished ${relTime(r.finishedAt)}` : '')
  if (r.state === 'cancelled' && r.cleanedUp.length > 0) return `dropped what it left: ${r.cleanedUp.join(', ')}`
  return r.error ?? ''
}

function RunForm({ database, kinds, seed, refusal, onClose, onStarted }: {
  database: Database; kinds: MaintKind[]; seed?: MaintSeed; refusal: string | null; onClose: () => void; onStarted: (r: MaintRun) => void
}) {
  const run = useRunMaint()
  const [kind, setKind] = useState<MaintKindName>(seed?.kind ?? 'pg.analyze')
  const [schema, setSchema] = useState(seed?.target.schema ?? 'public')
  const [name, setName] = useState(seed?.target.index ?? seed?.target.table ?? '')
  const [of, setOf] = useState<'table' | 'index'>(seed?.target.index ? 'index' : 'table')
  const [reason, setReason] = useState('')
  const k = kinds.find((x) => x.kind === kind)
  const words = KIND_WORDS[kind]
  const { target, why } = targetFor(kind, schema, name, of === 'index')
  const submit = async () => {
    if (!target) return
    try {
      const r = await run.mutateAsync({ id: database.id, kind, target, reason: reason.trim() || undefined })
      if (r.state === 'waiting') notifyOk('Sent to approvers', `Nothing runs on ${database.dbname} until someone else approves it in Approvals.`)
      else notifyOk('Started', r.statement)
      onStarted(r)
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  return (
    <Modal opened onClose={onClose} title={`Run maintenance on ${database.dbname}`} centered size="lg">
      <Stack gap="sm">
        <Select label="What to run" value={kind} onChange={(v) => v && setKind(v as MaintKindName)} allowDeselect={false}
          data={kinds.map((x) => ({ value: x.kind, label: `${KIND_WORDS[x.kind].label} · ${WEIGHT_WORDS[x.weight].label}` }))}
          description={words.what} />
        {words.target === 'index-or-table' && (
          <SegmentedControl size="xs" value={of} onChange={(v) => setOf(v as 'table' | 'index')} w="fit-content"
            data={[{ value: 'index', label: 'One index' }, { value: 'table', label: 'Every index of a table' }]} />
        )}
        <Group grow align="flex-start">
          <TextInput label="Schema" value={schema} onChange={(e) => setSchema(e.currentTarget.value)} styles={MONO} maxLength={63} />
          <TextInput label={kind === 'pg.reindex' && of === 'index' ? 'Index' : 'Table'} value={name} styles={MONO} maxLength={63}
            onChange={(e) => setName(e.currentTarget.value)}
            placeholder={kind === 'pg.reindex' ? undefined : 'Leave empty for every table'} />
        </Group>
        {why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {k?.approval && (
          <>
            <Textarea label="Why (approvers see this)" value={reason} onChange={(e) => setReason(e.currentTarget.value)} autosize minRows={2}
              maxLength={500} placeholder="Dead rows doubled after last night’s import" />
            <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
              <Text size={FS.meta}>Needs an approver: {database.dbname} is a database whose changes wait for someone else, and this is heavy work on it.</Text>
            </Alert>
          </>
        )}
        {refusal && <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>{refusal}.</Text></Alert>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={run.isPending} disabled={!target || Boolean(refusal)}>
              {k?.approval ? 'Ask to run' : 'Run now'}
            </Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          {k?.approval && <Text size={FS.micro} c="dimmed"><AloneOr kind="requests" what="the run">Approvers · 120 min to decide</AloneOr></Text>}
        </Group>
      </Stack>
    </Modal>
  )
}

/** One run: what it is doing now, or how it ended, and stopping it. */
export function RunDrawer({ database, run: r, level, narrow, onClose }: {
  database: Database; run: MaintRun; level?: DBLevel; narrow: boolean; onClose: () => void
}) {
  const cancel = useCancelMaint()
  const frac = progressFraction(r.progress)
  const canStop = level === 'dba' && (r.state === 'running' || r.state === 'queued' || r.state === 'waiting')
  const stop = async () => {
    try {
      await cancel.mutateAsync({ id: database.id, run: r.id })
      notifyOk(r.state === 'waiting' ? 'Withdrawn' : 'Stopping', r.state === 'waiting'
        ? 'The request was taken back; nothing ran.'
        : 'Postgres is told to cancel the statement; a stopped rebuild’s leftovers are dropped.')
    } catch (err) {
      notifyError('Not stopped', err)
    }
  }
  const saved = savedWords(r, bytes)
  return (
    <Drawer opened onClose={onClose} position="right" size={narrow ? '100%' : 560} padding="md"
      title={<Group gap="xs"><Text fw={650}>{KIND_WORDS[r.kind].label}</Text><StateBadge r={r} /></Group>}>
      <Stack gap="sm" data-testid="maint-drawer">
        <Code block style={{ fontSize: 12, whiteSpace: 'pre-wrap' }}>{r.statement}</Code>
        {r.state === 'running' && (
          <Box>
            <Text size={FS.meta}>{progressWords(r.progress)}</Text>
            {frac !== null && <Progress value={frac * 100} size="sm" mt={4} aria-label={`${Math.round(frac * 100)}% done`} />}
            {r.progress?.waiting && (
              <Alert color="amber" variant="light" p="xs" mt="xs">
                <Text size={FS.meta}>Waiting for {r.progress.waiting}. It goes on by itself once they finish; nothing is blocked meanwhile.</Text>
              </Alert>
            )}
            <TimeLeft startedAt={r.startedAt ?? null} fraction={frac} unknown="Postgres does not count this phase, so there is no estimate." />
            {r.progress?.pid && <Text size={FS.micro} c="dimmed">Backend {r.progress.pid}, application_name argus-maint:{r.id.slice(0, 8)}…</Text>}
          </Box>
        )}
        {r.state === 'waiting' && (
          <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>Waiting for someone else to approve it in <Anchor href="/approvals" size={FS.meta}>Approvals</Anchor>. Nothing runs until then.</Text>
          </Alert>
        )}
        {r.state === 'done' && <Text size={FS.meta} c={INK.verified}>Finished {r.finishedAt ? relTime(r.finishedAt) : ''}{saved ? ` · ${saved}` : ''}.</Text>}
        {r.error && r.state !== 'done' && <Text size={FS.meta} c={r.state === 'failed' || r.state === 'denied' ? INK.denied : 'dimmed'}>{r.error}</Text>}
        {r.cleanedUp.length > 0 && (
          <Text size={FS.meta}>Dropped what the stopped rebuild left: <Text span ff="monospace" size={FS.meta}>{r.cleanedUp.join(', ')}</Text>.</Text>
        )}
        {r.cleanupError && <Text size={FS.meta} c={INK.denied}>Could not drop what it left: {r.cleanupError}</Text>}
        <Stack gap={2}>
          <Text size={FS.micro} c="dimmed">Asked by {r.requestedBy} · {relTime(r.createdAt)}</Text>
          {r.decidedBy && <Text size={FS.micro} c="dimmed">Decided by {r.decidedBy}</Text>}
          {r.cancelledBy && <Text size={FS.micro} c="dimmed">Cancelled by {r.cancelledBy}</Text>}
          {r.startedAt && <Text size={FS.micro} c="dimmed">Started {relTime(r.startedAt)}{r.finishedAt ? ` · ended ${relTime(r.finishedAt)}` : ''}</Text>}
          <Text size={FS.micro} c="dimmed">Each step is in the audit log under db.maint.</Text>
        </Stack>
        {canStop && (
          <Group>
            <Button size="xs" variant="light" color="rose" loading={cancel.isPending} onClick={() => void stop()}>
              {r.state === 'waiting' ? 'Withdraw' : 'Cancel run'}
            </Button>
          </Group>
        )}
      </Stack>
    </Drawer>
  )
}
