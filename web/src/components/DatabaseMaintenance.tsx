import { useState } from 'react'
import {
  Alert, Anchor, Badge, Box, Button, Checkbox, Code, Drawer, Group, Loader, Modal, Paper, Progress, ScrollArea, SegmentedControl, Select, SimpleGrid, Stack, Switch, Table,
  Tabs, Text, Textarea, TextInput,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconArrowBackUp, IconCalendarTime, IconLock, IconPlus, IconRefresh, IconTool } from '@tabler/icons-react'
import { AloneOr } from '~/components/ApproveOwn'
import { PanelFrame } from '~/components/DatabaseAdmin'
import { DayPicker, START_TIMES } from '~/components/PackageUpdateSettings'
import { absTime, bytes, relTime } from '~/components/primitives'
import { TimeLeft } from '~/components/TimeLeft'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  AUTOVACUUM_OPTIONS, KIND_WORDS, OWNER_INDEX_KINDS, OWNER_KINDS, actsAs, SEVERITY_WORDS, STATE_COLOR, STATE_WORDS, WEIGHT_WORDS, autovacuumOptions, changesWait, isActive, isOpen,
  maintenanceQuery, chOptions, msOptions, myOptions, rdOptions, optionWords, planChangeRefusal, planRefusal, planRuleLabel, planRulesFor, progressFraction, progressWords, runRefusal, savedWords, surveyRefusal, targetFor,
  useCancelMaint, useDeletePlan, useRunMaint, useSavePlan, useSurveyMaint, windowWords,
  type MaintAction, type MaintDue, type MaintKind, type MaintKindName, type MaintPlan, type MaintPlanSpec, type MaintRun, type MaintTarget, type MaintView,
} from '~/lib/maintApi'
import { FS, INK } from '~/theme'
import type { Database, DBLevel } from '~/types/domain'

const MONO = { input: { fontFamily: 'var(--mantine-font-family-monospace)' } }

/** What a Run button hands the form: Performance's finding or a Due item. */
export interface MaintSeed { kind: MaintKindName; target: MaintTarget; options?: Record<string, string> }

type MaintTab = 'due' | 'running' | 'plans' | 'history'

/*
Maintenance on a database of any engine with it
(internal/control/maint_runs.go): one statement at a time, built by Argus
from a kind and a target and run by the agent on the server, with its
progress read from the engine. Everyone with
access sees what ran; running one is DBA level, and a heavy one on a
database whose writes wait for approval waits for someone else first.

Due is what the latest survey of the database's statistics says it needs
(internal/control/maint_due.go), each with the run that fixes it.
*/
/** MongoDB's Maintenance, which opens over the collections as its other panels do. */
export function MongoMaintenance({ database, level, opened, onClose, narrow }: {
  database: Database; level: DBLevel | ''; opened: boolean; onClose: () => void; narrow: boolean
}) {
  return (
    <Modal opened={opened} onClose={onClose} size="xl" fullScreen={narrow} withCloseButton={false} padding={0}>
      <Box style={{ display: 'flex', flexDirection: 'column', height: narrow ? '100dvh' : '85dvh' }}>
        <PanelFrame title="Maintenance" narrow={narrow} onBack={onClose}
          blurb="Validate, compact a member at a time, rebuild indexes and clear the plan cache, with plans that run in a window.">
          <ScrollArea style={{ flex: 1 }} type="auto">
            <MaintenancePanel database={database} level={level || undefined} narrow={narrow} />
          </ScrollArea>
        </PanelFrame>
      </Box>
    </Modal>
  )
}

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
  const active = runs.filter(isOpen)
  const history = runs.filter((r) => !isOpen(r))
  // It opens on a run going now; one waiting for approval or a window can wait.
  const tab: MaintTab = picked ?? (runs.some(isActive) ? 'running' : 'due')
  const open = runs.find((r) => r.id === openId)
  const formSeed = fromDue ?? seed ?? undefined
  const asked = asking || Boolean(formSeed)
  const close = () => { setAsking(false); setFromDue(null); onSeedUsed?.() }
  const started = (r: MaintRun) => { close(); setPicked('running'); setOpenId(r.id) }
  return (
    <Box p="md" data-testid="maintenance">
      <Group justify="space-between" align="flex-start" mb="sm" wrap="nowrap" gap="md">
        <Text size={FS.meta} c="dimmed" maw={640}>
          {database.engine === 'redis'
            ? <>Rewrite the append-only file, defragment memory and give empty pages back on the server behind db {database.dbname}, one run at a
              time, by the agent on {database.hostname}. Everything here is the whole server’s, whichever db it is opened from. Due is what the
              latest INFO and MEMORY DOCTOR say it needs; progress comes from INFO, and a cancel turns defragmenting off at once.</>
            : database.engine === 'clickhouse'
            ? <>Merge partitions with too many parts, apply a changed TTL, kill a mutation that keeps failing and drop the detached parts ClickHouse
              set aside on {database.dbname}, one run at a time, by the agent on {database.hostname}. Due is what the latest survey of its parts,
              mutations and detached parts says it needs; progress comes from system.merges and system.mutations, and a cancel stops the merge or
              kills the mutation.</>
            : database.engine === 'mongodb'
            ? <>Validate collections, give back the space deleted documents left with compact, a member at a time, rebuild indexes and clear the
              plan cache on {database.dbname}, one run at a time, by the agent on {database.hostname}. Due is what the latest survey of its storage
              and TTL indexes says it needs; progress comes from MongoDB’s current operations, and a cancel stops the operation (killOp).</>
            : database.engine === 'mysql'
            ? <>Update statistics and histograms, give back the space deleted rows left with OPTIMIZE, and check tables on {database.dbname}, one run
              at a time, by the agent on {database.hostname}. Due is what the latest survey of its tables says they need; progress comes from the
              server where it keeps it, and a cancel stops the statement (KILL QUERY), which throws away what it did.</>
            : database.engine === 'mssql'
            ? <>Update statistics, reorganize and rebuild indexes, run CHECKDB and keep msdb and the error log in hand on {database.dbname}, one run
              at a time, by the agent on {database.hostname}. Due is what the latest survey of its indexes, statistics and checks says it needs;
              progress comes from SQL Server, and a cancel stops the statement, or pauses a resumable rebuild so it can carry on later.</>
            : <>Vacuum, analyze, rebuild indexes and tune autovacuum on {database.dbname}, one run at a time, by the agent on {database.hostname}. Due is
              what the latest survey of its statistics says it needs; progress comes from Postgres, and a cancel stops the statement and drops whatever a
              stopped rebuild left.</>}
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
            <Tabs.Tab value="plans">Plans{(data?.plans.length ?? 0) > 0 ? ` (${data!.plans.length})` : ''}</Tabs.Tab>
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
          <Tabs.Panel value="plans">
            {data && <PlansTab database={database} view={data} level={level} narrow={Boolean(narrow)} />}
          </Tabs.Panel>
          <Tabs.Panel value="history">
            {history.length === 0
              ? <Text size={FS.meta} c="dimmed">No maintenance was run on {database.dbname} from Argus yet.</Text>
              : <RunTable runs={history} narrow={Boolean(narrow)} onOpen={setOpenId} />}
          </Tabs.Panel>
        </Tabs>
      )}
      {asked && data && (
        <RunForm key={JSON.stringify(formSeed ?? null)} database={database} kinds={data.kinds.filter((x) => !OWNER_KINDS.includes(x.kind))} seed={formSeed} refusal={refusal}
          nextWindow={data.nextWindow} server={data.server} onClose={close}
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
              ? `Read ${relTime(view.surveyedAt)} from ${database.engine === 'mssql' ? 'SQL Server’s catalog' : database.engine === 'mysql' ? 'the server’s catalog' : database.engine === 'mongodb' ? 'MongoDB’s storage statistics' : database.engine === 'clickhouse' ? 'ClickHouse’s system tables' : database.engine === 'redis' ? 'the server’s INFO and MEMORY DOCTOR' : 'Postgres’s statistics'}, and again every ${view.surveyEvery === '6h' ? '6 hours' : view.surveyEvery}.`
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
  // A paused rebuild ended without finishing, whether its time limit or a cancel stopped it.
  if (r.stage === 'paused' && !isOpen(r)) return <Badge size="sm" variant="light" radius="sm" color="violet">paused</Badge>
  return (
    <Badge size="sm" variant="light" radius="sm" color={STATE_COLOR[r.state]}
      leftSection={r.state === 'running' ? <Loader size={8} color="azure" /> : undefined}>{STATE_WORDS[r.state]}</Badge>
  )
}

function rowWords(r: MaintRun): string {
  if (r.state === 'scheduled') return r.windowStart ? `starts in the window ${relTime(r.windowStart)}` : 'waits for the next window'
  if (r.state === 'running') return r.progress?.waiting ? `waiting for ${r.progress.waiting}` : progressWords(r.progress)
  if (r.stage === 'paused') return r.state === 'done' ? 'paused at its time limit; Due offers to resume it' : 'paused; Due offers to resume it'
  if (r.state === 'done') return savedWords(r, bytes) ?? (r.finishedAt ? `finished ${relTime(r.finishedAt)}` : '')
  if (r.state === 'cancelled' && r.cleanedUp.length > 0) return `dropped what it left: ${r.cleanedUp.join(', ')}`
  return r.error ?? ''
}

function RunForm({ database, kinds, seed, refusal, nextWindow, server, onClose, onStarted }: {
  database: Database; kinds: MaintKind[]; seed?: MaintSeed; refusal: string | null; nextWindow?: string; server?: MaintView['server']
  onClose: () => void; onStarted: (r: MaintRun) => void
}) {
  const ms = database.engine === 'mssql'
  const my = database.engine === 'mysql'
  const mo = database.engine === 'mongodb'
  const ch = database.engine === 'clickhouse'
  const rd = database.engine === 'redis'
  const pg = !ms && !my && !mo && !ch && !rd
  const [when, setWhen] = useState<'now' | 'window'>('now')
  const run = useRunMaint()
  const [kind, setKind] = useState<MaintKindName>(seed?.kind ?? kinds[0]?.kind ?? 'pg.analyze')
  const [typed, setTyped] = useState<Record<string, string>>(seed?.options ?? {})
  const [sure, setSure] = useState(false)
  const [schema, setSchema] = useState(my || mo || ch ? database.dbname : seed?.target.schema ?? (ms ? 'dbo' : 'public'))
  const [name, setName] = useState((pg ? seed?.target.index ?? seed?.target.table : seed?.target.table) ?? '')
  const [index, setIndex] = useState(ms || mo ? seed?.target.index ?? '' : '')
  const [of, setOf] = useState<'table' | 'index'>(seed?.target.index ? 'index' : 'table')
  const [msOpts, setMsOpts] = useState({ sample: seed?.options?.sample ?? 'default', resumable: seed?.options?.resumable === 'on',
    physicalOnly: seed?.options?.physicalOnly === 'on', days: seed?.options?.days ?? '90' })
  const [myOpts, setMyOpts] = useState({ local: seed?.options?.local === 'on', persistent: seed?.options?.persistent === 'on',
    columns: seed?.options?.columns ?? '', buckets: seed?.options?.buckets ?? '', mode: seed?.options?.mode ?? '' })
  const [chOpts, setChOpts] = useState({ partition: seed?.options?.partition ?? '', mutation: seed?.options?.mutation ?? '',
    parts: seed?.options?.parts ?? '' })
  const [rdMinutes, setRdMinutes] = useState(seed?.options?.maxMinutes ?? '')
  const [reason, setReason] = useState('')
  const k = kinds.find((x) => x.kind === kind)
  const words = KIND_WORDS[kind]
  const { target, why } = targetFor(kind, schema, name, of === 'index', index)
  const settings = kind === 'pg.autovacuum' ? autovacuumOptions(typed) : ms ? msOptions(kind, msOpts, index) : my ? myOptions(kind, myOpts) : ch ? chOptions(kind, chOpts) : rd ? rdOptions(kind, rdMinutes) : null
  // Locking a table and dropping an index are said out loud before they run.
  const confirm = kind === 'pg.vacuum_full' || kind === 'pg.drop_invalid' || kind === 'ms.rebuild_offline' || kind === 'my.rebuild_offline' || kind === 'my.check'
    || kind === 'mo.compact_primary' || kind === 'mo.rebuild_index' || kind === 'ch.optimize_final' || kind === 'ch.kill_mutation' || kind === 'ch.drop_detached'
  const named = `${schema.trim()}.${name.trim()}`
  const ready = Boolean(target) && !settings?.why && (!confirm || sure)
  const submit = async () => {
    if (!target || !ready) return
    try {
      const r = await run.mutateAsync({ id: database.id, kind, target, ...(settings?.options ? { options: settings.options } : {}),
        reason: reason.trim() || undefined, ...(when === 'window' ? { when } : {}) })
      if (r.state === 'scheduled') notifyOk('Sent to the next window', `It starts ${relTime(r.windowStart ?? null)}, before the plans’ own work.`)
      else if (r.state === 'waiting' && when === 'window') notifyOk('Sent to approvers', 'Once approved, it waits for the next window.')
      else if (r.state === 'waiting') notifyOk('Sent to approvers', `Nothing runs on ${database.dbname} until someone else approves it in Approvals.`)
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
        {ms && words.target !== 'none' && (
          <Group grow align="flex-start">
            <TextInput label="Schema" value={schema} onChange={(e) => setSchema(e.currentTarget.value)} styles={MONO} maxLength={128} />
            <TextInput label="Table" value={name} styles={MONO} maxLength={128} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }} />
            <TextInput label={kind === 'ms.stats' ? 'Statistics' : 'Index'} value={index} styles={MONO} maxLength={128}
              onChange={(e) => { setIndex(e.currentTarget.value); setSure(false) }}
              placeholder={words.target === 'ms-index' ? undefined : kind === 'ms.stats' ? 'Empty: all of them' : 'Empty: every index'} />
          </Group>
        )}
        {ms && words.target === 'none' && kind !== 'ms.checkdb' && <Text size={FS.micro} c="dimmed">This runs on the whole server, not only {database.dbname}.</Text>}
        {kind === 'ms.stats' && (
          <Group gap="xs" align="flex-end">
            <SegmentedControl size="xs" value={['default', 'fullscan'].includes(msOpts.sample) ? msOpts.sample : 'percent'} aria-label="Sample"
              onChange={(v) => setMsOpts((o) => ({ ...o, sample: v === 'percent' ? '10' : v }))}
              data={[{ value: 'default', label: 'SQL Server’s sample' }, { value: 'percent', label: 'A percent' }, { value: 'fullscan', label: 'Every row' }]} />
            {!['default', 'fullscan'].includes(msOpts.sample) && (
              <TextInput size="xs" w={90} aria-label="Percent" value={msOpts.sample} rightSection="%" inputMode="numeric"
                onChange={(e) => { const v = e.currentTarget.value; setMsOpts((o) => ({ ...o, sample: v })) }} />
            )}
          </Group>
        )}
        {kind === 'ms.rebuild' && (
          <Checkbox size="xs" checked={msOpts.resumable} disabled={server ? !server.resumable : false}
            onChange={(e) => { const v = e.currentTarget.checked; setMsOpts((o) => ({ ...o, resumable: v })) }}
            label="Resumable: a cancel pauses it and keeps what it built"
            description={server && !server.resumable ? `${server.edition} cannot pause a rebuild (SQL Server 2017 Enterprise or Developer can).` : 'One index at a time.'} />
        )}
        {kind === 'ms.rebuild' && server && !server.online && (
          <Alert color="amber" variant="light" p="xs"><Text size={FS.meta}>{server.edition} rebuilds offline only, so this run would fail. Reorganize instead, or rebuild offline in a quiet hour.</Text></Alert>
        )}
        {kind === 'ms.checkdb' && (
          <Checkbox size="xs" checked={msOpts.physicalOnly} label="Pages only (PHYSICAL_ONLY): much faster, finds damage on disk"
            onChange={(e) => { const v = e.currentTarget.checked; setMsOpts((o) => ({ ...o, physicalOnly: v })) }} />
        )}
        {kind === 'ms.history' && (
          <TextInput size="xs" w={200} label="Days of history to keep" value={msOpts.days} inputMode="numeric"
            onChange={(e) => { const v = e.currentTarget.value; setMsOpts((o) => ({ ...o, days: v })) }} />
        )}
        {ms && settings?.why && <Text size={FS.micro} c={INK.denied}>{settings.why}.</Text>}
        {ms && why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {kind === 'ms.rebuild_offline' && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              An offline rebuild locks {named}: nobody can read or write it until the rebuild ends, and a cancel rolls the whole rebuild back. Run it in a
              quiet hour, or reorganize instead, which never locks the table.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`I understand ${named} is locked while it runs`} />
          </Alert>
        )}
        {my && (
          <Group grow align="flex-start">
            <TextInput label="Database" value={schema} styles={MONO} readOnly description="Maintenance runs in this database only" />
            <TextInput label="Table" value={name} styles={MONO} maxLength={64} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }} />
          </Group>
        )}
        {kind === 'my.histogram' && (
          <Group grow align="flex-start">
            <TextInput label="Columns" description="Comma-separated; columns without an index gain most" value={myOpts.columns} styles={MONO}
              onChange={(e) => { const v = e.currentTarget.value; setMyOpts((o) => ({ ...o, columns: v })) }} placeholder="status, country" />
            <TextInput label="Buckets" description="1 to 1024; empty is 100" value={myOpts.buckets} inputMode="numeric" maw={160}
              onChange={(e) => { const v = e.currentTarget.value; setMyOpts((o) => ({ ...o, buckets: v })) }} />
          </Group>
        )}
        {kind === 'my.histogram' && server && !server.histograms && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>
              {server.mariadb ? 'MariaDB builds histograms with Update statistics, ticking “Every column”.' : `${server.edition} has no histograms; they came with MySQL 8.0.`} This run would fail.
            </Text>
          </Alert>
        )}
        {kind === 'my.analyze' && (!server || server.mariadb) && (
          <Checkbox size="xs" checked={myOpts.persistent} label="Every column (PERSISTENT FOR ALL): MariaDB’s column statistics and histograms too; reads the whole table"
            onChange={(e) => { const v = e.currentTarget.checked; setMyOpts((o) => ({ ...o, persistent: v })) }} />
        )}
        {(kind === 'my.analyze' || kind === 'my.histogram' || kind === 'my.optimize') && (
          <Checkbox size="xs" checked={myOpts.local} label="This server only (NO_WRITE_TO_BINLOG): replicas do not run it too"
            onChange={(e) => { const v = e.currentTarget.checked; setMyOpts((o) => ({ ...o, local: v })) }} />
        )}
        {kind === 'my.check' && (
          <SegmentedControl size="xs" w="fit-content" aria-label="How thorough" value={myOpts.mode || 'medium'}
            onChange={(v) => setMyOpts((o) => ({ ...o, mode: v === 'medium' ? '' : v }))}
            data={[{ value: 'quick', label: 'Quick' }, { value: 'medium', label: 'Normal' }, { value: 'extended', label: 'Every row (EXTENDED)' }]} />
        )}
        {my && settings?.why && <Text size={FS.micro} c={INK.denied}>{settings.why}.</Text>}
        {my && why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {(kind === 'my.rebuild_offline' || kind === 'my.check') && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              {kind === 'my.check'
                ? `CHECK TABLE holds writes to ${named} while it reads it; reads go on. On a big table run it in a quiet hour.`
                : `This copies ${named}: reads go on, but every write to it waits until the copy ends, which on a big table can be a long time. A cancel throws the copy away. Use Optimize online instead wherever it can run.`}
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`I understand writes to ${named} wait while it runs`} />
          </Alert>
        )}
        {mo && (
          <Group grow align="flex-start">
            <TextInput label="Database" value={schema} styles={MONO} readOnly description="Maintenance runs in this database only" />
            <TextInput label="Collection" value={name} styles={MONO} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }} />
            {words.target === 'mo-index' && (
              <TextInput label="Index" value={index} styles={MONO} onChange={(e) => { setIndex(e.currentTarget.value); setSure(false) }} />
            )}
          </Group>
        )}
        {mo && why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {kind === 'mo.compact' && server?.replicaSet && !server.secondaries && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>
              The replica set {server.replicaSet} has no healthy secondary to compact, and Argus does not compact a primary in place, which slows every
              operation on it. This run would be refused.
            </Text>
          </Alert>
        )}
        {kind === 'mo.compact_primary' && server && !server.replicaSet && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>This is a standalone server: there is no primary to step down. Compact covers it, and this run would be refused.</Text>
          </Alert>
        )}
        {kind === 'mo.compact_primary' && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              The primary steps down for {60} seconds: writes stop for the moment an election takes, and drivers retry them on the new primary. It is
              then compacted as a secondary. Compact the secondaries first, so the member that takes over is compacted already.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label="I understand the primary steps down" />
          </Alert>
        )}
        {kind === 'mo.rebuild_index' && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              {index.trim()} is dropped and built again on every member at once. Until it is built, queries that used it read the whole collection.
              A cancel is honoured only before the drop: after it, the build runs to the end, so the collection is not left without the index.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`Drop and rebuild ${index.trim()} on ${named}`} />
          </Alert>
        )}
        {ch && (
          <Group grow align="flex-start">
            <TextInput label="Database" value={schema} styles={MONO} readOnly description="Maintenance runs in this database only" />
            <TextInput label="Table" value={name} styles={MONO} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }} />
          </Group>
        )}
        {(kind === 'ch.optimize' || kind === 'ch.optimize_final' || kind === 'ch.materialize_ttl') && (
          <TextInput label="Partition ID" value={chOpts.partition} styles={MONO} maw={260}
            description={kind === 'ch.optimize' ? 'The partition_id in system.parts; all, for a table with no partition key' : 'Empty: the whole table'}
            onChange={(e) => { const v = e.currentTarget.value; setChOpts((o) => ({ ...o, partition: v })); setSure(false) }} />
        )}
        {kind === 'ch.kill_mutation' && (
          <TextInput label="Mutation ID" value={chOpts.mutation} styles={MONO} maw={260} description="The mutation_id in system.mutations"
            onChange={(e) => { const v = e.currentTarget.value; setChOpts((o) => ({ ...o, mutation: v })); setSure(false) }} />
        )}
        {kind === 'ch.drop_detached' && (
          <Textarea label="Detached parts" value={chOpts.parts} styles={MONO} autosize minRows={2} maxRows={6}
            description="Names from system.detached_parts, separated by commas or lines; at most 100"
            onChange={(e) => { const v = e.currentTarget.value; setChOpts((o) => ({ ...o, parts: v })); setSure(false) }} />
        )}
        {ch && settings?.why && <Text size={FS.micro} c={INK.denied}>{settings.why}.</Text>}
        {ch && why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
        {kind === 'ch.optimize_final' && target && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              FINAL rewrites {chOpts.partition.trim() ? `partition ${chOpts.partition.trim()} of ${named}` : `all of ${named}`}, however few parts it has.
              Nothing is locked, but on a large table the merge takes hours of disk and CPU, and it needs room for a second copy while it runs.
              A cancel stops the table’s merges for a moment, which aborts it; the parts stay as they were.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`Rewrite ${chOpts.partition.trim() ? `partition ${chOpts.partition.trim()}` : 'every partition'} of ${named}`} />
          </Alert>
        )}
        {kind === 'ch.kill_mutation' && target && settings?.options && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              The mutation stops and is forgotten: the parts it already rewrote stay rewritten, the rest stay as they were. To finish the change it was
              making, run the ALTER again once its cause is fixed.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`Kill mutation ${chOpts.mutation.trim()} on ${named}`} />
          </Alert>
        )}
        {kind === 'ch.drop_detached' && target && settings?.options && (
          <Alert color="rose" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>
              The parts are deleted from the disk and cannot be attached again. A part someone detached on purpose is theirs; drop only parts you are
              sure nobody wants back.
            </Text>
            <Checkbox mt={6} size="xs" checked={sure} onChange={(e) => setSure(e.currentTarget.checked)}
              label={`Delete ${countWords((settings.options.parts ?? '').split(',').length, 'detached part')} of ${named}`} />
          </Alert>
        )}
        {rd && <Text size={FS.micro} c="dimmed">This runs on the whole server, not only db {database.dbname}.</Text>}
        {kind === 'rd.defrag' && (
          <TextInput size="xs" w={200} label="Time limit, minutes" value={rdMinutes} inputMode="numeric"
            description="1 to 240; empty is 30. It ends sooner once the server finds nothing more to move"
            onChange={(e) => setRdMinutes(e.currentTarget.value)} />
        )}
        {rd && settings?.why && <Text size={FS.micro} c={INK.denied}>{settings.why}.</Text>}
        {kind === 'rd.aof_rewrite' && server && !server.aof && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>This server keeps no append-only file (appendonly no), so there is nothing to rewrite. This run would be refused.</Text>
          </Alert>
        )}
        {(kind === 'rd.defrag' || kind === 'rd.memory_purge') && server && !server.jemalloc && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>
              This server was not built with jemalloc, which defragmenting and MEMORY PURGE need. This run would be refused; a restart, or a failover
              to a replica, gives fragmented memory back.
            </Text>
          </Alert>
        )}
        {kind === 'rd.defrag' && server?.activeDefrag && (
          <Alert color="amber" variant="light" p="xs">
            <Text size={FS.meta}>activedefrag is on already, so the server defragments on its own as it needs to. This run would be refused.</Text>
          </Alert>
        )}
        {kind === 'rd.aof_rewrite' && server?.aof && (
          <Text size={FS.micro} c="dimmed">A rewrite cannot be stopped once it has started: a cancel after that lets it run to its end.</Text>
        )}
        {pg && words.target === 'index-or-table' && (
          <SegmentedControl size="xs" value={of} onChange={(v) => setOf(v as 'table' | 'index')} w="fit-content"
            data={[{ value: 'index', label: 'One index' }, { value: 'table', label: 'Every index of a table' }]} />
        )}
        {pg && <Group grow align="flex-start">
          <TextInput label="Schema" value={schema} onChange={(e) => setSchema(e.currentTarget.value)} styles={MONO} maxLength={63} />
          <TextInput label={(kind === 'pg.reindex' && of === 'index') || words.target === 'index' ? 'Index' : 'Table'} value={name} styles={MONO}
            maxLength={63} onChange={(e) => { setName(e.currentTarget.value); setSure(false) }}
            placeholder={words.target === 'table' ? 'Leave empty for every table' : undefined} />
        </Group>}
        {pg && why && name && <Text size={FS.micro} c={INK.denied}>{why}.</Text>}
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
        {nextWindow && (
          <Box>
            <SegmentedControl size="xs" value={when} onChange={(v) => setWhen(v as 'now' | 'window')} w="fit-content"
              data={[{ value: 'now', label: 'Run now' }, { value: 'window', label: 'In the next window' }]} aria-label="When" />
            {when === 'window' && (
              <Text size={FS.micro} c="dimmed" mt={4}>
                The next window opens {relTime(nextWindow)} ({absTime(nextWindow)}). It runs first in it, and is cancelled if the window closes first.
              </Text>
            )}
          </Box>
        )}
        {refusal && when === 'now' && <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>{refusal}.</Text></Alert>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={run.isPending} disabled={!ready || (Boolean(refusal) && when === 'now')}>
              {k?.approval ? 'Ask to run' : when === 'window' ? 'Send to the window' : 'Run now'}
            </Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          {k?.approval && <Text size={FS.micro} c="dimmed"><AloneOr kind="requests" what="the run">Approvers · 120 min to decide</AloneOr></Text>}
        </Group>
      </Stack>
    </Modal>
  )
}

/** The database's plans, when their windows next open, and changing them. */
function PlansTab({ database, view, level, narrow }: { database: Database; view: MaintView; level?: DBLevel; narrow: boolean }) {
  const [editing, setEditing] = useState<MaintPlan | 'new' | null>(null)
  const remove = useDeletePlan()
  const save = useSavePlan()
  const cannot = planChangeRefusal(level)
  const wait = changesWait(view)
  const drop = async (p: MaintPlan) => {
    try {
      await remove.mutateAsync({ id: database.id, plan: p.id })
      notifyOk('Plan deleted', `${p.name} starts nothing more. What it ran stays in History.`)
    } catch (err) {
      notifyError('Not deleted', err)
    }
  }
  const turnOff = async (p: MaintPlan) => {
    try {
      await save.mutateAsync({ id: database.id, plan: p.id, spec: { ...specOf(p), enabled: false } })
      notifyOk('Plan turned off', `${p.name} starts nothing until it is turned on again.`)
    } catch (err) {
      notifyError('Not turned off', err)
    }
  }
  return (
    <Stack gap="sm" data-testid="maint-plans">
      <Group justify="space-between" wrap="nowrap" gap="sm" align="flex-start">
        <Text size={FS.micro} c="dimmed" maw={640}>
          A plan runs the fixes of the Due items it takes on by itself, one at a time, inside its window on {database.hostname}’s clock
          {view.nextWindow ? `; the next window opens ${relTime(view.nextWindow)}` : ''}. Saving a plan is its approval
          {wait ? `; on ${database.dbname} a change waits for someone else, but turning one off never does` : ''}. Nothing that locks a table runs from a plan.
        </Text>
        <Button size="compact-xs" variant="light" leftSection={<IconPlus size={12} />} disabled={Boolean(cannot)} title={cannot ?? undefined}
          onClick={() => setEditing('new')} style={{ flexShrink: 0 }}>
          New plan
        </Button>
      </Group>
      {view.plans.length === 0 && <Text size={FS.meta} c="dimmed">No plans on {database.dbname} yet. Due work waits for someone to run it.</Text>}
      {view.plans.map((p) => (
        <Paper key={p.id} withBorder p="sm" radius="md" data-testid="maint-plan">
          <Group gap={6} wrap="wrap" align="center">
            <Text size={FS.body} fw={650} style={{ overflowWrap: 'anywhere' }}>{p.name}</Text>
            <Badge size="sm" variant="light" radius="sm" color={p.version === 0 ? 'amber' : p.enabled ? 'teal' : 'slate'}>
              {p.version === 0 ? 'waiting for approval' : p.enabled ? (p.inWindow ? 'in its window' : 'on') : 'off'}
            </Badge>
            {p.version > 0 && <Text size={FS.micro} c="dimmed">version {p.version}{p.approvedBy ? `, approved by ${p.approvedBy}` : `, by ${p.changedBy}`}</Text>}
          </Group>
          <Text size={FS.meta} mt={4}>{windowWords(p)}{p.enabled && p.nextWindow && !p.inWindow ? ` · opens ${relTime(p.nextWindow)}` : ''}</Text>
          <Box component="ul" m={0} mt={4} pl={18} style={{ listStyle: 'disc' }}>
            {p.work.map((w) => <Text key={w.rule} component="li" size={FS.meta} c="dimmed">{planRuleLabel(database.engine, w.rule)}</Text>)}
          </Box>
          {p.pending && p.version > 0 && (
            <Alert color="amber" variant="light" p="xs" mt={6} icon={<IconLock size={14} />}>
              <Text size={FS.meta}>
                A change by {p.pending.by} waits for approval in <Anchor href="/approvals" size={FS.meta}>Approvals</Anchor>: {windowWords(p.pending)},
                {' '}{p.pending.work.map((w) => planRuleLabel(database.engine, w.rule).toLowerCase()).join(', ')}
                {p.pending.enabled ? '' : ', off'}. Version {p.version} goes on until it is decided.
              </Text>
            </Alert>
          )}
          {!cannot && (
            <Group gap="xs" mt={8}>
              <Button size="compact-xs" variant="default" disabled={Boolean(p.pending)} title={p.pending ? 'A change already waits for approval' : undefined}
                onClick={() => setEditing(p)}>Edit</Button>
              {p.enabled && p.version > 0 && (
                <Button size="compact-xs" variant="default" disabled={Boolean(p.pending)} loading={save.isPending} onClick={() => void turnOff(p)}>Turn off</Button>
              )}
              <Button size="compact-xs" variant="subtle" color="rose" loading={remove.isPending} onClick={() => void drop(p)}>Delete</Button>
            </Group>
          )}
        </Paper>
      ))}
      {editing && (
        <PlanForm database={database} plan={editing === 'new' ? undefined : editing} wait={wait} narrow={narrow} onClose={() => setEditing(null)} />
      )}
    </Stack>
  )
}

const specOf = (p: MaintPlanSpec): MaintPlanSpec =>
  ({ name: p.name, enabled: p.enabled, windowDays: p.windowDays, windowStart: p.windowStart, windowLen: p.windowLen, work: p.work })

const NEW_PLAN: MaintPlanSpec = { name: 'Nightly upkeep', enabled: true, windowDays: [0], windowStart: 120, windowLen: 180,
  work: [{ rule: 'stale-stats' }, { rule: 'dead-rows' }, { rule: 'wraparound' }] }

const NEW_MY_PLAN: MaintPlanSpec = { name: 'Nightly upkeep', enabled: true, windowDays: [0, 1, 2, 3, 4, 5, 6], windowStart: 120, windowLen: 180,
  work: [{ rule: 'stale-stats' }, { rule: 'data-free' }] }

const NEW_MO_PLAN: MaintPlanSpec = { name: 'Weekly upkeep', enabled: true, windowDays: [0], windowStart: 120, windowLen: 240,
  work: [{ rule: 'validate' }, { rule: 'free-space' }] }

const NEW_CH_PLAN: MaintPlanSpec = { name: 'Nightly upkeep', enabled: true, windowDays: [0, 1, 2, 3, 4, 5, 6], windowStart: 120, windowLen: 180,
  work: [{ rule: 'parts' }] }

const NEW_RD_PLAN: MaintPlanSpec = { name: 'Nightly upkeep', enabled: true, windowDays: [0, 1, 2, 3, 4, 5, 6], windowStart: 180, windowLen: 60,
  work: [{ rule: 'aof' }, { rule: 'fragmentation' }] }

const NEW_MS_PLAN: MaintPlanSpec = { name: 'Weekly upkeep', enabled: true, windowDays: [0], windowStart: 60, windowLen: 300,
  work: [{ rule: 'stale-stats' }, { rule: 'fragmented-index' }, { rule: 'resumable' }, { rule: 'checkdb' }] }

function PlanForm({ database, plan, wait, narrow, onClose }: {
  database: Database; plan?: MaintPlan; wait: boolean; narrow: boolean; onClose: () => void
}) {
  const save = useSavePlan()
  const [spec, setSpec] = useState<MaintPlanSpec>(plan ? specOf(plan) : database.engine === 'mssql' ? NEW_MS_PLAN : database.engine === 'mysql' ? NEW_MY_PLAN
    : database.engine === 'mongodb' ? NEW_MO_PLAN : database.engine === 'clickhouse' ? NEW_CH_PLAN
    : database.engine === 'redis' ? NEW_RD_PLAN : NEW_PLAN)
  const ruleList = planRulesFor(database.engine)
  const [reason, setReason] = useState('')
  const set = (p: Partial<MaintPlanSpec>) => setSpec((s) => ({ ...s, ...p }))
  const refusal = planRefusal(spec)
  // Turning a plan off never waits; anything else does where changes do.
  const waits = wait && !(plan && !spec.enabled && JSON.stringify({ ...specOf(plan), enabled: false }) === JSON.stringify(spec))
  const submit = async () => {
    try {
      const out = await save.mutateAsync({ id: database.id, plan: plan?.id, spec, reason: reason.trim() || undefined })
      if (out.pending) notifyOk('Sent to approvers', `Nothing changes on ${database.dbname} until someone else approves it in Approvals.`)
      else notifyOk(plan ? 'Plan saved' : 'Plan added', `${out.name}, version ${out.version}: ${windowWords(out)}.`)
      onClose()
    } catch (err) {
      notifyError('Not saved', err)
    }
  }
  const rules = new Set(spec.work.map((w) => w.rule))
  return (
    <Modal opened onClose={onClose} title={plan ? `Edit ${plan.name}` : `New maintenance plan on ${database.dbname}`} centered size="lg"
      fullScreen={narrow}>
      <Stack gap="sm">
        <TextInput label="Name" value={spec.name} maxLength={80} onChange={(e) => set({ name: e.currentTarget.value })} />
        <DayPicker label="Window days" days={spec.windowDays} canEdit onChange={(windowDays) => set({ windowDays })} />
        <Group grow align="flex-start">
          <Select label="Starts (server time)" allowDeselect={false} data={START_TIMES} value={String(spec.windowStart - (spec.windowStart % 30))}
            onChange={(v) => v && set({ windowStart: Number(v) })} />
          <Select label="Lasts" allowDeselect={false} value={String(spec.windowLen)} onChange={(v) => v && set({ windowLen: Number(v) })}
            data={[...new Set([30, 60, 120, 180, 240, 300, 360, 480, 720, spec.windowLen])].sort((a, b) => a - b).map((m) => ({ value: String(m), label: m < 60 ? `${m} minutes` : `${m / 60} hour${m === 60 ? '' : 's'}` }))} />
        </Group>
        <Text size={FS.micro} c="dimmed">
          {windowWords(spec)}. A run still going when the window closes is cancelled{database.engine === 'mssql' ? ' (a resumable rebuild is paused, and stops itself 5 minutes before the end)' : ''}, and
          a run starts only with 10 minutes of the window left.
        </Text>
        <Checkbox.Group label="What it does" value={[...rules]} onChange={(v) => set({ work: ruleList.filter((r) => v.includes(r.rule)).map((r) => ({ rule: r.rule })) })}>
          <Stack gap={6} mt={4}>
            {ruleList.map((r) => <Checkbox key={r.rule} value={r.rule} label={r.label} description={r.what} size="xs" />)}
          </Stack>
        </Checkbox.Group>
        <Switch label="On" description="Off keeps the plan but starts nothing." checked={spec.enabled} onChange={(e) => set({ enabled: e.currentTarget.checked })} size="sm" />
        {waits && (
          <>
            <Textarea label="Why (approvers see this)" value={reason} onChange={(e) => setReason(e.currentTarget.value)} autosize minRows={2} maxLength={500} />
            <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
              <Text size={FS.meta}>
                Needs an approver: changes to {database.dbname} wait for someone else. {plan ? `Version ${plan.version} goes on until it is decided.` : 'The plan starts nothing until it is approved.'}
              </Text>
            </Alert>
          </>
        )}
        {refusal && <Text size={FS.micro} c={INK.denied}>{refusal}.</Text>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={save.isPending} disabled={Boolean(refusal)}>{waits ? 'Ask to save' : 'Save plan'}</Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          {waits && <Text size={FS.micro} c="dimmed"><AloneOr kind="requests" what="the plan">Approvers · 120 min to decide</AloneOr></Text>}
        </Group>
      </Stack>
    </Modal>
  )
}

/** n things, in words: "1 detached part", "3 detached parts". */
const countWords = (n: number, what: string) => `${n} ${what}${n === 1 ? '' : 's'}`

/** Why a run waits for someone else, in words. */
function approvalWhy(weight: MaintKind['weight'], kind: MaintKindName, dbname: string): string {
  if (kind === 'mo.compact_primary') return 'it steps the primary down, which always waits for someone else'
  if (kind === 'ch.optimize_final') return 'it rewrites the whole table or partition, which always waits for someone else'
  if (kind === 'ch.kill_mutation') return 'it kills a mutation, which always waits for someone else'
  if (kind === 'ch.drop_detached') return 'it deletes detached parts, which always waits for someone else'
  if (kind === 'pg.as_owner') return 'Argus runs it as another role, the owner of what it changes, which always waits for someone else'
  if (weight === 'locks') return 'it locks a table, which always waits for someone else'
  if (weight === 'drops') return 'it drops an index, which always waits for someone else'
  if (kind === 'pg.autovacuum') return `${dbname} is a database whose changes wait for someone else, and this changes a table’s settings`
  if (kind === 'pg.create_index') return `${dbname} is a database whose changes wait for someone else, and this adds an index`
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
  const canStop = level === 'dba' && (r.state === 'running' || r.state === 'queued' || r.state === 'waiting' || r.state === 'scheduled')
  const stop = async () => {
    try {
      await cancel.mutateAsync({ id: database.id, run: r.id })
      const before = r.state === 'waiting' || r.state === 'scheduled'
      notifyOk(before ? 'Withdrawn' : 'Stopping', before
        ? 'Taken back; nothing ran.'
        : database.engine === 'redis'
          ? 'Defragmenting is turned off at once. A rewrite of the append-only file cannot be stopped once it has started, so it runs to its end.'
          : database.engine === 'clickhouse'
          ? 'ClickHouse is told to stop: a merge is aborted and its parts stay as they were; a TTL’s mutation is killed, keeping the parts it rewrote.'
          : database.engine === 'mongodb'
          ? 'MongoDB is told to stop the operation (killOp). A compact keeps what it did; a rebuild past its drop runs to the end.'
          : database.engine === 'mysql'
          ? 'The server is told to stop the statement (KILL QUERY); what it did so far is thrown away.'
          : database.engine === 'mssql'
          ? 'SQL Server is told to stop the statement; a resumable rebuild is paused instead, keeping what it built.'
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
            <TimeLeft startedAt={r.startedAt ?? null} fraction={frac}
              unknown={database.engine === 'redis' ? 'Redis does not say how far this is (it counts a rewrite only from version 7), so there is no estimate.' : database.engine === 'clickhouse' ? 'ClickHouse has no merge running for it yet, so there is no estimate.' : database.engine === 'mongodb' ? 'MongoDB counts only an index build’s documents, so there is no estimate for this.' : database.engine === 'mysql' ? 'The server does not say how far this is (MySQL counts only with performance_schema’s stage events on), so there is no estimate.' : database.engine === 'mssql' ? 'SQL Server does not say how far this is, so there is no estimate.' : 'Postgres does not count this phase, so there is no estimate.'} />
            {r.progress?.pid && (database.engine === 'mssql' || database.engine === 'mysql' || database.engine === 'mongodb'
              ? <Text size={FS.micro} c="dimmed">{database.engine === 'mongodb' ? 'Operation' : database.engine === 'mysql' ? 'Connection' : 'Session'} {r.progress.pid}</Text>
              : <Text size={FS.micro} c="dimmed">Backend {r.progress.pid}, application_name argus-maint:{r.id.slice(0, 8)}…</Text>)}
          </Box>
        )}
        {r.state === 'scheduled' && (
          <Alert color="violet" variant="light" p="xs" icon={<IconCalendarTime size={14} />}>
            <Text size={FS.meta}>
              Waits for the maintenance window that opens {relTime(r.windowStart ?? null)}{r.windowStart ? ` (${absTime(r.windowStart)})` : ''}. It runs
              first in it, and is cancelled if the window closes before it ends.
            </Text>
          </Alert>
        )}
        {r.state === 'waiting' && (
          <Alert color="amber" variant="light" p="xs" icon={<IconLock size={14} />}>
            <Text size={FS.meta}>Waiting for someone else to approve it in <Anchor href="/approvals" size={FS.meta}>Approvals</Anchor>. Nothing runs until then.</Text>
          </Alert>
        )}
        {r.stage === 'paused' && (
          <Alert color="violet" variant="light" p="xs">
            <Text size={FS.meta}>
              {r.state === 'done' ? 'It reached its time limit and paused.' : 'The cancel paused it.'} SQL Server keeps what it built, and every write keeps
              that copy up to date. Due offers to resume it, or to abandon it; a plan that resumes paused rebuilds carries on in its next window.
            </Text>
          </Alert>
        )}
        {r.state === 'done' && r.stage !== 'paused' && <Text size={FS.meta} c={INK.verified}>Finished {r.finishedAt ? relTime(r.finishedAt) : ''}{saved ? ` · ${saved}` : ''}.</Text>}
        {r.error && r.state !== 'done' && <Text size={FS.meta} c={r.state === 'failed' || r.state === 'denied' ? INK.denied : 'dimmed'}>{r.error}</Text>}
        {r.cleanedUp.length > 0 && (
          <Text size={FS.meta}>
            {r.kind === 'pg.create_index' ? 'Dropped the invalid index the unfinished build left: ' : r.kind === 'pg.drop_index' ? 'Finished dropping the index the stopped drop had left invalid: ' : 'Dropped what the stopped rebuild left: '}
            <Text span ff="monospace" size={FS.meta}>{r.cleanedUp.join(', ')}</Text>.
          </Text>
        )}
        {r.cleanupError && <Text size={FS.meta} c={INK.denied}>Could not drop what it left: {r.cleanupError}</Text>}
        <Stack gap={2}>
          <Text size={FS.micro} c="dimmed">{r.planId || r.requestedBy.startsWith('plan ') ? 'Started by' : 'Asked by'} {r.requestedBy} · {relTime(r.createdAt)}</Text>
          {r.windowEnd && r.state !== 'scheduled' && <Text size={FS.micro} c="dimmed">In the window that closed or closes {relTime(r.windowEnd)}</Text>}
          {r.decidedBy && <Text size={FS.micro} c="dimmed">{r.state === 'denied' ? 'Denied' : 'Approved'} by {r.decidedBy}</Text>}
          {OWNER_INDEX_KINDS.includes(r.kind) && <Text size={FS.micro} c="dimmed">Run by Argus as the server’s admin account, not as {r.requestedBy}’s role</Text>}
          {r.kind === 'pg.as_owner' && (
            <Text size={FS.micro} c="dimmed">
              {!r.ranAs ? `Runs as ${actsAs(r.target)}` : r.target.object === 'role' ? `Ran as ${r.ranAs} itself` : `Ran as ${r.ranAs}, ${actsAs(r.target)}`}, not as {r.requestedBy}’s role
            </Text>
          )}
          {r.cancelledBy && <Text size={FS.micro} c="dimmed">Cancelled by {r.cancelledBy}</Text>}
          {r.startedAt && <Text size={FS.micro} c="dimmed">Started {relTime(r.startedAt)}{r.finishedAt ? ` · ended ${relTime(r.finishedAt)}` : ''}</Text>}
          <Text size={FS.micro} c="dimmed">Each step is in the audit log under db.maint.</Text>
        </Stack>
        {canStop && (
          <Group>
            <Button size="xs" variant="light" color="rose" loading={cancel.isPending} onClick={() => void stop()}>
              {r.state === 'waiting' || r.state === 'scheduled' ? 'Withdraw' : 'Cancel run'}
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
