import { useState } from 'react'
import {
  Alert, Anchor, Badge, Box, Button, Checkbox, Code, Drawer, Group, Loader, Modal, Paper, Progress, SegmentedControl, Select, SimpleGrid, Stack, Table, Tabs,
  Text, Textarea, TextInput,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconArrowBackUp, IconLock, IconRefresh, IconTool } from '@tabler/icons-react'
import { AloneOr } from '~/components/ApproveOwn'
import { bytes, relTime } from '~/components/primitives'
import { TimeLeft } from '~/components/TimeLeft'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  AUTOVACUUM_OPTIONS, KIND_WORDS, SEVERITY_WORDS, STATE_COLOR, STATE_WORDS, WEIGHT_WORDS, autovacuumOptions, isActive, maintenanceQuery, optionWords,
  progressFraction, progressWords, runRefusal, savedWords, surveyRefusal, targetFor, useCancelMaint, useRunMaint, useSurveyMaint,
  type MaintAction, type MaintDue, type MaintKind, type MaintKindName, type MaintRun, type MaintTarget, type MaintView,
} from '~/lib/maintApi'
import { FS, INK } from '~/theme'
import type { Database, DBLevel } from '~/types/domain'

const MONO = { input: { fontFamily: 'var(--mantine-font-family-monospace)' } }

/** What a Run button hands the form: Performance's finding or a Due item. */
export interface MaintSeed { kind: MaintKindName; target: MaintTarget; options?: Record<string, string> }

type MaintTab = 'due' | 'running' | 'history'

/*
Maintenance on a Postgres database (internal/control/maint_runs.go): one
statement at a time, built by Argus from a kind and a target and run by the
agent on the server, with its progress read from Postgres. Everyone with
access sees what ran; running one is DBA level, and a heavy one on a
database whose writes wait for approval waits for someone else first.

Due is what the latest survey of the database's statistics says it needs
(internal/control/maint_due.go), each with the run that fixes it.
*/
export function MaintenancePanel({ database, level, narrow, seed, onSeedUsed }: {
  database: Database; level?: DBLevel; narrow?: boolean; seed?: MaintSeed | null; onSeedUsed?: () => void
}) {
  const { data, isLoading, error } = useQuery(maintenanceQuery(database.id))
  const [asking, setAsking] = useState(false)
  const [fromDue, setFromDue] = useState<MaintSeed | null>(null)
  const [openId, setOpenId] = useState<string | null>(null)
  const [picked, setPicked] = useState<MaintTab | null>(null)
  const refusal = runRefusal(level, data)
  const runs = data?.runs ?? []
  const due = data?.due ?? []
  const active = runs.filter((r) => isActive(r) || r.state === 'waiting')
  const history = runs.filter((r) => !isActive(r) && r.state !== 'waiting')
  const tab: MaintTab = picked ?? (active.length > 0 ? 'running' : 'due')
  const open = runs.find((r) => r.id === openId)
  const formSeed = fromDue ?? seed ?? undefined
  const asked = asking || Boolean(formSeed)
  const close = () => { setAsking(false); setFromDue(null); onSeedUsed?.() }
  const started = (r: MaintRun) => { close(); setPicked('running'); setOpenId(r.id) }
  return (
    <Box p="md" data-testid="maintenance">
      <Group justify="space-between" align="flex-start" mb="sm" wrap="nowrap" gap="md">
        <Text size={FS.meta} c="dimmed" maw={640}>
          Vacuum, analyze, rebuild indexes and tune autovacuum on {database.dbname}, one run at a time, by the agent on {database.hostname}. Due is
          what the latest survey of its statistics says it needs; progress comes from Postgres, and a cancel stops the statement and drops whatever a
          stopped rebuild left.
        </Text>
        <Button size="xs" disabled={Boolean(refusal)} title={refusal ?? undefined} onClick={() => setAsking(true)} style={{ flexShrink: 0 }}>
          Run maintenance
        </Button>
      </Group>
      {error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
      {isLoading ? <Loader size={16} /> : (
        <Tabs value={tab} onChange={(v) => v && setPicked(v as MaintTab)} keepMounted={false}>
          <Tabs.List mb="sm">
            <Tabs.Tab value="due">Due{due.length > 0 ? ` (${due.length})` : ''}</Tabs.Tab>
            <Tabs.Tab value="running">Running{active.length > 0 ? ` (${active.length})` : ''}</Tabs.Tab>
            <Tabs.Tab value="history">History</Tabs.Tab>
          </Tabs.List>
          <Tabs.Panel value="due">
            {data && <DueList database={database} view={data} level={level} refusal={refusal} onRun={(a) => setFromDue(a)} />}
          </Tabs.Panel>
          <Tabs.Panel value="running">
            {active.length === 0
              ? <Text size={FS.meta} c="dimmed">Nothing runs or waits on {database.dbname} now.</Text>
              : <RunTable runs={active} narrow={Boolean(narrow)} onOpen={setOpenId} />}
          </Tabs.Panel>
          <Tabs.Panel value="history">
            {history.length === 0
              ? <Text size={FS.meta} c="dimmed">No maintenance was run on {database.dbname} from Argus yet.</Text>
              : <RunTable runs={history} narrow={Boolean(narrow)} onOpen={setOpenId} />}
          </Tabs.Panel>
        </Tabs>
      )}
      {asked && data && (
        <RunForm key={JSON.stringify(formSeed ?? null)} database={database} kinds={data.kinds} seed={formSeed} refusal={refusal} onClose={close}
          onStarted={started} />
      )}
      {open && (
        <RunDrawer database={database} run={open} level={level} narrow={Boolean(narrow)} refusal={refusal} onClose={() => setOpenId(null)}
          onStarted={started} />
      )}
    </Box>
  )
}

/** What the latest survey says the database needs, and asking for a new one. */
function DueList({ database, view, level, refusal, onRun }: {
  database: Database; view: MaintView; level?: DBLevel; refusal: string | null; onRun: (seed: MaintSeed) => void
}) {
  const survey = useSurveyMaint()
  const cannot = surveyRefusal(level, view)
  const ask = async () => {
    try {
      await survey.mutateAsync({ id: database.id })
      notifyOk('Surveying', `Reading the statistics of ${database.dbname}; Due follows in a minute or two.`)
    } catch (err) {
      notifyError('Not surveyed', err)
    }
  }
  const seedOf = (a: MaintAction): MaintSeed => ({ kind: a.kind, target: a.target, ...(a.options ? { options: a.options } : {}) })
  return (
    <Stack gap="sm" data-testid="maint-due">
      <Group justify="space-between" wrap="nowrap" gap="sm" align="flex-start">
        <Text size={FS.micro} c="dimmed">
          {view.surveying
            ? <><Loader size={8} mr={6} />Reading the statistics of {database.dbname}…</>
            : view.surveyedAt
              ? `Read ${relTime(view.surveyedAt)} from Postgres’s statistics, and again every ${view.surveyEvery === '6h' ? '6 hours' : view.surveyEvery}.`
              : `Argus reads ${database.dbname}’s statistics every ${view.surveyEvery === '6h' ? '6 hours' : view.surveyEvery}; the first read comes within minutes of its agent connecting.`}
        </Text>
        <Button size="compact-xs" variant="default" leftSection={<IconRefresh size={12} />} disabled={Boolean(cannot)} title={cannot ?? undefined}
          loading={survey.isPending} onClick={() => void ask()} style={{ flexShrink: 0 }}>
          Survey now
        </Button>
      </Group>
      {view.surveyError && (
        <Alert color="amber" variant="light" p="xs">
          <Text size={FS.meta}>
            The last survey{view.surveyTriedAt ? `, ${relTime(view.surveyTriedAt)},` : ''} failed: {view.surveyError}.
            {view.surveyedAt ? ' What follows is from the one before.' : ''}
          </Text>
        </Alert>
      )}
      {view.surveyedAt && view.due.length === 0 && <Text size={FS.meta} c="dimmed">Nothing is due on {database.dbname}.</Text>}
      {view.due.map((d) => <DueCard key={d.id} d={d} refusal={refusal} onRun={(a) => onRun(seedOf(a))} />)}
    </Stack>
  )
}

function DueCard({ d, refusal, onRun }: { d: MaintDue; refusal: string | null; onRun: (a: MaintAction) => void }) {
  const sev = SEVERITY_WORDS[d.severity]
  return (
    <Paper withBorder p="sm" radius="md" style={{ borderLeft: `3px solid var(--mantine-color-${sev.color}-6)` }} data-testid="maint-due-item">
      <Group gap={6} wrap="nowrap" align="flex-start">
        <Badge size="sm" variant="light" radius="sm" color={sev.color} style={{ flexShrink: 0 }}>{sev.label}</Badge>
        {d.estimate && (
          <Badge size="sm" variant="outline" radius="sm" color="slate" style={{ flexShrink: 0 }}
            title="Worked out from the statistics ANALYZE keeps, not measured: good for ranking, not a promise">Estimate</Badge>
        )}
        <Text size={FS.body} fw={650} style={{ minWidth: 0, overflowWrap: 'anywhere' }}>{d.title}</Text>
      </Group>
      <Text size={FS.meta} mt={6}>{d.why}</Text>
      <Box component="ul" m={0} mt={4} pl={18} style={{ listStyle: 'disc' }}>
        {d.evidence.map((e, i) => <Text key={i} component="li" size={FS.meta} c="dimmed" style={{ overflowWrap: 'anywhere' }}>{e}</Text>)}
      </Box>
      {(d.action || (d.also?.length ?? 0) > 0) && (
        <Group gap="xs" mt={8}>
          {[d.action, ...(d.also ?? [])].filter((a): a is MaintAction => Boolean(a)).map((a, i) => (
            <Button key={a.kind + i} size="compact-xs" variant={i === 0 && d.action ? 'light' : 'default'} leftSection={<IconTool size={12} />}
              disabled={Boolean(refusal)} title={refusal ?? undefined} onClick={() => onRun(a)}
              rightSection={a.weight !== 'light' ? <Badge size="xs" variant="light" radius="sm" color={WEIGHT_WORDS[a.weight].color}>{WEIGHT_WORDS[a.weight].label}</Badge> : undefined}>
              {a.label}
            </Button>
          ))}
        </Group>
      )}
    </Paper>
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
  const [typed, setTyped] = useState<Record<string, string>>(seed?.options ?? {})
  const [sure, setSure] = useState(false)
  const [schema, setSchema] = useState(seed?.target.schema ?? 'public')
  const [name, setName] = useState(seed?.target.index ?? seed?.target.table ?? '')
  const [of, setOf] = useState<'table' | 'index'>(seed?.target.index ? 'index' : 'table')
  const [reason, setReason] = useState('')
  const k = kinds.find((x) => x.kind === kind)
  const words = KIND_WORDS[kind]
  const { target, why } = targetFor(kind, schema, name, of === 'index')
  const settings = kind === 'pg.autovacuum' ? autovacuumOptions(typed) : null
  // Locking a table and dropping an index are said out loud before they run.
  const confirm = kind === 'pg.vacuum_full' || kind === 'pg.drop_invalid'
  const named = `${schema.trim()}.${name.trim()}`
  const ready = Boolean(target) && !settings?.why && (!confirm || sure)
  const submit = async () => {
    if (!target || !ready) return
    try {
      const r = await run.mutateAsync({ id: database.id, kind, target, ...(settings?.options ? { options: settings.options } : {}),
        reason: reason.trim() || undefined })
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
        <Select label="What to run" value={kind} onChange={(v) => { if (v) { setKind(v as MaintKindName); setSure(false) } }} allowDeselect={false}
          data={kinds.map((x) => ({ value: x.kind, label: `${KIND_WORDS[x.kind].label} · ${WEIGHT_WORDS[x.weight].label}` }))}
          description={words.what} />
        {words.target === 'index-or-table' && (
          <SegmentedControl size="xs" value={of} onChange={(v) => setOf(v as 'table' | 'index')} w="fit-content"
            data={[{ value: 'index', label: 'One index' }, { value: 'table', label: 'Every index of a table' }]} />
        )}
        <Group grow align="flex-start">
          <TextInput label="Schema" value={schema} onChange={(e) => setSchema(e.currentTarget.value)} styles={MONO} maxLength={63} />
          <TextInput label={(kind === 'pg.reindex' && of === 'index') || words.target === 'index' ? 'Index' : 'Table'} value={name} styles={MONO}
            maxLength={63} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }}
            placeholder={words.target === 'table' ? 'Leave empty for every table' : undefined} />
        </Group>
        {why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {kind === 'pg.autovacuum' && (
          <Stack gap={4}>
            <Text size={FS.micro} c="dimmed">Leave a setting empty to leave it as it is. The run keeps what each was, and Undo in its record puts them back.</Text>
            <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="xs" verticalSpacing={6}>
              {AUTOVACUUM_OPTIONS.map((o) => (
                <TextInput key={o.key} label={o.label} description={o.hint} size="xs" styles={MONO} value={typed[o.key] ?? ''}
                  inputMode="decimal" aria-label={o.key} onChange={(e) => { const v = e.currentTarget.value; setTyped((t) => ({ ...t, [o.key]: v })) }} />
              ))}
            </SimpleGrid>
            {settings?.why && Object.values(typed).some((v) => v.trim()) && <Text size={FS.micro} c={INK.denied}>{settings.why}.</Text>}
          </Stack>
        )}
        {kind === 'pg.vacuum_full' && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              VACUUM FULL holds the strongest lock there is: nobody can read or write {named} until it ends, which on a big table can be a long time.
              Run it in a quiet hour. Cancelling it gives everything back as it was.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`I understand ${named} is locked while it runs`} />
          </Alert>
        )}
        {kind === 'pg.drop_invalid' && target && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>Argus checks {named} is still invalid just before it drops it, and refuses if it is valid now.</Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)} label={`Drop ${named}`} />
          </Alert>
        )}
        {k?.approval && (
          <>
            <Textarea label="Why (approvers see this)" value={reason} onChange={(e) => setReason(e.currentTarget.value)} autosize minRows={2}
              maxLength={500} placeholder="Dead rows doubled after last night’s import" />
            <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
              <Text size={FS.meta}>Needs an approver: {approvalWhy(k.weight, kind, database.dbname)}.</Text>
            </Alert>
          </>
        )}
        {refusal && <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>{refusal}.</Text></Alert>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={run.isPending} disabled={!ready || Boolean(refusal)}>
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

/** Why a run waits for someone else, in words. */
function approvalWhy(weight: MaintKind['weight'], kind: MaintKindName, dbname: string): string {
  if (weight === 'locks') return 'it locks a table, which always waits for someone else'
  if (weight === 'drops') return 'it drops an index, which always waits for someone else'
  if (kind === 'pg.autovacuum') return `${dbname} is a database whose changes wait for someone else, and this changes a table’s settings`
  return `${dbname} is a database whose changes wait for someone else, and this is heavy work on it`
}

/** One run: what it is doing now, or how it ended, stopping it, and undoing a setting. */
export function RunDrawer({ database, run: r, level, narrow, refusal, onClose, onStarted }: {
  database: Database; run: MaintRun; level?: DBLevel; narrow: boolean; refusal?: string | null; onClose: () => void; onStarted?: (r: MaintRun) => void
}) {
  const cancel = useCancelMaint()
  const again = useRunMaint()
  const canUndo = r.kind === 'pg.autovacuum' && r.state === 'done' && r.undo && Object.keys(r.undo).length > 0
  const undo = async () => {
    if (!r.undo) return
    try {
      const n = await again.mutateAsync({ id: database.id, kind: 'pg.autovacuum', target: r.target, options: r.undo,
        reason: `Undo of run ${r.id.slice(0, 8)}` })
      notifyOk(n.state === 'waiting' ? 'Sent to approvers' : 'Undoing', n.statement)
      onStarted?.(n)
    } catch (err) {
      notifyError('Not undone', err)
    }
  }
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
        {r.undo && Object.keys(r.undo).length > 0 && (
          <Box>
            <Text size={FS.meta}>Before this run:</Text>
            <Box component="ul" m={0} pl={18} style={{ listStyle: 'disc' }}>
              {optionWords(r.undo).map((w) => <Text key={w} component="li" size={FS.meta} ff="monospace">{w}</Text>)}
            </Box>
          </Box>
        )}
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
        {canUndo && level === 'dba' && (
          <Group>
            <Button size="xs" variant="light" leftSection={<IconArrowBackUp size={14} />} loading={again.isPending}
              disabled={Boolean(refusal)} title={refusal ?? undefined} onClick={() => void undo()}>
              Undo: put these settings back
            </Button>
          </Group>
        )}
      </Stack>
    </Drawer>
  )
}
