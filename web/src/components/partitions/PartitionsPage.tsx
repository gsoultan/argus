import { useEffect, useMemo, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Group, Loader, Menu, Paper, ScrollArea, SegmentedControl, Stack, Table, Text, TextInput, Tooltip, UnstyledButton,
} from '@mantine/core'
import { IconArrowLeft, IconDots, IconPlus, IconRefresh, IconSearch } from '@tabler/icons-react'
import { FS, INK, SP } from '~/theme'
import { PanelFrame } from '~/components/DatabaseAdmin'
import { bytes, count } from '~/lib/pgPerformance'
import { METHOD_WORD, tableLine, totals, type Pt, type PtNote, type PtReport, type PtSpec, type PtTable, type Plan } from '~/lib/partitions/model'
import type { PtAction, PtDialect } from '~/lib/partitions/dialect'
import { AddForm, AttachForm, Evidence, PlanReview, SplitForm, type FormCommon, type RunPlan } from '~/components/partitions/PartitionForms'

/*
The Partitions page, the same on every SQL engine: the tables on the left
(partitioned ones, the ones worth partitioning, all), the chosen table on the
right with its partitions, what wants a look, and what can be done. Each
engine's workspace reads its own report (lib/partitions/<engine>) and hands
it here with its dialect, which writes every statement.

Every change is shown as its statements before it runs, and runs through
the session as the person's own role: recorded, waiting for approval where
the database's changes need it. Dropping or emptying a partition asks for
its name to be typed first, and the agent's guard holds it until then.
*/

export interface PartitionsPageProps {
  report: PtReport | null
  error?: string | null
  busy: boolean
  asOf?: Date | null
  onRefresh: () => void
  narrow: boolean
  onBack?: () => void
  blurb: string
  dialect: PtDialect
  /** Suggestions from the tables' usage; null while they are read. */
  advice: PtNote[] | null
  /** Why this session cannot change partitions, or '' when it can. */
  readOnly: string
  needsApproval: boolean
  run: RunPlan
  collect: Parameters<PtDialect['readFacts']>[0]
  onOpenSql?: (sql: string, name: string) => void
  /** The schema a new table goes in. */
  schema?: string
  onAskForAccess?: () => void
}

type Dialog =
  | { kind: 'plan'; title: string; plan: Plan; verb: string; confirmWord?: string }
  | { kind: 'add'; t: PtTable }
  | { kind: 'attach'; t: PtTable }
  | { kind: 'split'; t?: PtTable; initial?: Partial<PtSpec> }

type Show = 'partitioned' | 'suggested' | 'all'

const SEV: Record<PtNote['severity'], string> = { medium: 'var(--mantine-color-amber-6)', low: 'var(--mantine-color-slate-4)', info: 'var(--mantine-color-sky-6)' }
const mono = { fontFamily: 'var(--font-mono)' }
const stickyHead = { position: 'sticky' as const, top: 0, background: 'var(--color-raised)', zIndex: 1 }

/** The tables a view lists, partitioned and suggested first. */
export function listed(r: PtReport, advice: PtNote[], show: Show, q: string): PtTable[] {
  const suggested = new Set(advice.map((a) => a.table))
  const match = (t: PtTable) => !q || t.key.toLowerCase().includes(q) || t.partitions.some((p) => p.name.toLowerCase().includes(q))
  const rank = (t: PtTable) => (t.method ? 0 : suggested.has(t.key) ? 1 : 2)
  return r.tables
    .filter((t) => (show === 'all' || (show === 'partitioned' ? !!t.method : suggested.has(t.key))) && match(t))
    .sort((a, b) => rank(a) - rank(b) || a.key.localeCompare(b.key))
}

export function PartitionsPage(p: PartitionsPageProps) {
  const { report, narrow, dialect } = p
  const advice = useMemo(() => p.advice ?? [], [p.advice])
  const [filter, setFilter] = useState('')
  const [show, setShow] = useState<Show>('all')
  const [picked, setPicked] = useState<string | null>(null)
  const [listOnPhone, setListOnPhone] = useState(true)
  const [dialog, setDialog] = useState<Dialog | null>(null)

  const partitioned = report?.tables.filter((t) => t.method).length ?? 0
  useEffect(() => {
    if (!report) return
    setShow((s) => (s === 'all' && partitioned ? 'partitioned' : s))
    setPicked((cur) => (cur && report.tables.some((t) => t.key === cur) ? cur
      : report.notes[0]?.table ?? report.tables.find((t) => t.method)?.key ?? advice[0]?.table ?? report.tables[0]?.key ?? null))
  }, [report, partitioned, advice])

  const notes = useMemo(() => [...(report?.notes ?? []), ...advice], [report, advice])
  const tables = report ? listed(report, advice, show, filter.trim().toLowerCase()) : []
  const table = report?.tables.find((t) => t.key === picked) ?? null
  const pick = (k: string) => { setPicked(k); setListOnPhone(false) }

  const look = new Map<string, number>()
  for (const n of report?.notes ?? []) if (n.severity !== 'info') look.set(n.table, (look.get(n.table) ?? 0) + 1)
  const suggested = new Set(advice.map((a) => a.table))

  const list = (
    <Box style={{ display: 'flex', flexDirection: 'column', minHeight: 0, height: '100%', background: 'var(--color-surface)' }}>
      <Stack gap={SP.cozy} p="xs" style={{ borderBottom: '1px solid var(--color-line)' }}>
        <TextInput size="xs" value={filter} onChange={(e) => setFilter(e.currentTarget.value)} leftSection={<IconSearch size={12} />}
          placeholder="Find a table or partition" aria-label="Find a table or partition" />
        <SegmentedControl size="xs" fullWidth value={show} onChange={(v) => setShow(v as Show)} data={[
          { value: 'partitioned', label: `Partitioned ${partitioned}` },
          { value: 'suggested', label: p.advice === null ? 'Suggested…' : `Suggested ${advice.length}` },
          { value: 'all', label: `All ${report?.tables.length ?? ''}`.trim() },
        ]} />
      </Stack>
      <ScrollArea style={{ flex: 1 }} type="auto">
        {tables.map((t) => {
          const on = t.key === picked
          const c = look.get(t.key)
          return (
            <UnstyledButton key={t.key} onClick={() => pick(t.key)} w="100%" px="sm" py={6} aria-current={on || undefined}
              style={{ display: 'block', borderBottom: '1px solid var(--color-line)', background: on ? 'var(--mantine-color-azure-light)' : undefined,
                boxShadow: on ? 'inset 3px 0 0 var(--color-brand)' : undefined }}>
              <Group gap={6} wrap="nowrap">
                <Text size={FS.meta} fw={600} style={{ ...mono, flex: 1, minWidth: 0 }} truncate title={t.key}>{t.key}</Text>
                {c ? <Badge size="xs" variant="light" color="amber">{c} to look at</Badge> : null}
                {!t.method && suggested.has(t.key) ? <Badge size="xs" variant="light" color="sky">suggested</Badge> : null}
              </Group>
              <Text size={FS.micro} c="dimmed">{tableLine(t.method ? { ...t, ...totals(t) } : t)}</Text>
            </UnstyledButton>
          )
        })}
        {report && tables.length === 0 && (
          <Text size={FS.meta} c="dimmed" p="sm">
            {filter ? 'Nothing matches.' : show === 'partitioned' ? 'No table here is partitioned yet.' : show === 'suggested' ? (p.advice === null ? 'Reading how the tables are used…' : 'No table is big enough, with a date to split by, for partitioning to pay.') : 'No tables.'}
          </Text>
        )}
      </ScrollArea>
    </Box>
  )

  const common: FormCommon = { needsApproval: p.needsApproval, onRun: p.run, onDone: p.onRefresh, onClose: () => setDialog(null), onOpenSql: p.onOpenSql, narrow }
  const open = (d: Dialog) => setDialog(d)
  const detail = table ? (
    <TableDetail {...p} t={table} notes={notes.filter((n) => n.table === table.key)} open={open}
      onBackToList={narrow ? () => setListOnPhone(true) : undefined} />
  ) : null

  return (
    <PanelFrame title="Partitions" narrow={narrow} onBack={p.onBack} blurb={p.blurb}
      right={(
        <Group gap="xs" wrap="nowrap">
          {p.asOf && !narrow && <Text size={FS.micro} c="dimmed">as of {p.asOf.toLocaleTimeString()}</Text>}
          <Tooltip label="Read again" withArrow>
            <ActionIcon variant="subtle" onClick={p.onRefresh} loading={p.busy} aria-label="Read the partitions again"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
          {!p.readOnly && <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => open({ kind: 'split' })}>{narrow ? 'New' : 'New partitioned table'}</Button>}
        </Group>
      )}>
      {p.error ? (
        <Box p="md">
          <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.body} fw={600}>Could not read the partitions: {p.error}</Text>
          </Box>
        </Box>
      ) : !report ? (
        <Group gap="xs" p="md"><Loader size={16} /><Text size={FS.meta} c="dimmed">Reading the tables and their partitions…</Text></Group>
      ) : narrow ? (
        <Box style={{ flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' }}>{listOnPhone || !detail ? list : detail}</Box>
      ) : (
        <Box style={{ flex: 1, minHeight: 0, display: 'flex' }}>
          <Box w={290} style={{ flexShrink: 0, borderRight: '1px solid var(--color-line)', minHeight: 0 }}>{list}</Box>
          <Box style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
            {detail ?? <Text size={FS.meta} c="dimmed" p="md">Pick a table on the left.</Text>}
          </Box>
        </Box>
      )}
      {dialog?.kind === 'plan' && <PlanReview {...common} title={dialog.title} plan={dialog.plan} verb={dialog.verb} confirmWord={dialog.confirmWord} />}
      {dialog?.kind === 'add' && <AddForm {...common} t={dialog.t} dialect={dialect} />}
      {dialog?.kind === 'attach' && <AttachForm {...common} t={dialog.t} />}
      {dialog?.kind === 'split' && <SplitForm {...common} t={dialog.t} dialect={dialect} collect={p.collect} initial={dialog.initial} schema={p.schema} />}
    </PanelFrame>
  )
}

/** Opens one action's plan, asking for the partition's name when it removes rows. */
const actionDialog = (t: PtTable, p: Pt | null, a: PtAction): Dialog => {
  // A SQL Server partition is a number and a ClickHouse one a value: the table names them.
  const bare = p && p.number === undefined && t.engine === undefined
  return {
    kind: 'plan', title: `${a.label}: ${p ? (bare ? p.name : `${t.name} partition ${p.name}`) : t.name}`, plan: a.plan,
    verb: a.label, confirmWord: a.plan.destructive ? (p ? (bare ? p.name : `${t.name}/${p.name}`) : t.name) : undefined,
  }
}

function TableDetail(p: PartitionsPageProps & { t: PtTable; notes: PtNote[]; open: (d: Dialog) => void; onBackToList?: () => void }) {
  const { t, dialect, narrow } = p
  const tot = t.method ? totals(t) : { rows: t.rows, bytes: t.bytes }
  const can = !p.readOnly
  const meta = [
    t.method ? `split by ${METHOD_WORD[t.method]} on ${t.keyText}` : t.partitionOf ? `a partition of ${t.partitionOf}` : 'not partitioned',
    tot.rows !== undefined ? `${count(tot.rows)} rows` : '', tot.bytes !== undefined ? bytes(tot.bytes) : '',
    t.fn ? `function ${t.fn}, scheme ${t.scheme}${t.rangeRight ? ', boundaries to the right' : ', boundaries to the left'}` : '',
  ].filter(Boolean).join(' · ')
  const addable = t.method && t.method !== 'expression' && (t.method === 'range' ? !!dialect.addRanges : t.method === 'list' ? !!dialect.addList : !!dialect.addBuckets)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Stack gap="sm" p={narrow ? 'sm' : 'md'}>
        {p.onBackToList && (
          <Button size="compact-xs" variant="subtle" w="fit-content" leftSection={<IconArrowLeft size={12} />} onClick={p.onBackToList}>All tables</Button>
        )}
        <Group gap="sm" align="flex-start" wrap="wrap">
          <Box style={{ flex: 1, minWidth: 200 }}>
            <Text fw={650} size={FS.body} style={{ ...mono, fontSize: 15 }}>{t.key}</Text>
            <Text size={FS.meta} c="dimmed" mt={2}>{meta}</Text>
          </Box>
          {can && t.method && (
            <Group gap={6} wrap="wrap">
              {dialect.tableActions(t).map((a) => <Button key={a.key} size="xs" variant="default" onClick={() => p.open(actionDialog(t, null, a))}>{a.label}</Button>)}
              {dialect.engine === 'postgres' && <Button size="xs" variant="default" onClick={() => p.open({ kind: 'attach', t })}>Attach a table</Button>}
              {addable && <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => p.open({ kind: 'add', t })}>Add partitions</Button>}
            </Group>
          )}
        </Group>

        {p.readOnly && <Text size={FS.micro} c="dimmed">{p.readOnly}</Text>}
        {p.notes.map((n) => <NoteCard key={n.id} n={n} {...p} />)}

        {!t.method ? <NotPartitioned {...p} /> : t.partitions.length === 0 ? (
          <Paper withBorder p="sm" radius="md">
            <Text size={FS.body} fw={600}>No partitions yet</Text>
            <Text size={FS.meta} c="dimmed" mt={2}>
              {dialect.engine === 'clickhouse' ? 'ClickHouse makes a partition when the first row for it arrives.' : `Every insert into ${t.name} is refused until it has a partition to go to.`}
            </Text>
          </Paper>
        ) : <PartitionList {...p} />}
        {t.method && dialect.engine === 'clickhouse' && !t.partitions.some((x) => x.detached) && (
          <Text size={FS.micro} c="dimmed">ClickHouse makes each partition when its first row arrives; there is nothing to add by hand.</Text>
        )}
      </Stack>
    </ScrollArea>
  )
}

function NotPartitioned(p: PartitionsPageProps & { t: PtTable; notes: PtNote[]; open: (d: Dialog) => void }) {
  const { t } = p
  const advised = p.notes.find((n) => n.fix === 'partition')
  return (
    <Paper withBorder p="sm" radius="md">
      <Text size={FS.body} fw={600}>{t.partitionOf ? `${t.name} is a partition of ${t.partitionOf}` : `${t.name} is not partitioned`}</Text>
      <Text size={FS.meta} c="dimmed" mt={2}>
        {t.partitionOf ? 'Open its parent to change it.'
          : t.cannot ? t.cannot
            : advised ? 'The suggestion above has the column and size of range to start from; every statement is shown before it runs.'
              : 'Partitioning pays on a big table whose rows have a time: old ones drop a partition at a time, and a query for a period reads only its partitions. On a small table it only adds work.'}
      </Text>
      {!t.partitionOf && !t.cannot && !p.readOnly && !advised && (
        <Button size="xs" mt="sm" variant="default" onClick={() => p.open({ kind: 'split', t })}>Partition this table…</Button>
      )}
    </Paper>
  )
}

function NoteCard({ n, t, open, dialect, readOnly }: PartitionsPageProps & { n: PtNote; t: PtTable; open: (d: Dialog) => void }) {
  let button: React.ReactNode = null
  if (!readOnly) {
    if (n.fix === 'partition') button = <Button size="compact-xs" onClick={() => open({ kind: 'split', t, initial: n.spec })}>Partition it like this…</Button>
    else if (n.fix === 'add-next' && t.method === 'range' && dialect.addRanges) button = <Button size="compact-xs" variant="default" onClick={() => open({ kind: 'add', t })}>Add the next partitions</Button>
    else if (n.fix === 'add-catch-all' && dialect.addCatchAll) {
      const plan = dialect.addCatchAll(t)
      if (!plan.refusal) button = <Button size="compact-xs" variant="default" onClick={() => open({ kind: 'plan', title: `Add a ${dialect.catchWord} to ${t.name}`, plan, verb: 'Add' })}>Add one</Button>
    } else if (n.partition && n.id.startsWith('parts:')) {
      const a = dialect.partitionActions(t, t.partitions.find((x) => x.name === n.partition)!).find((x) => x.key === 'optimize')
      if (a) button = <Button size="compact-xs" variant="default" onClick={() => open(actionDialog(t, t.partitions.find((x) => x.name === n.partition)!, a))}>Merge it</Button>
    }
  }
  return (
    <Paper withBorder radius="md" p="sm" style={{ borderLeft: `3px solid ${n.fix === 'partition' ? 'var(--mantine-color-sky-6)' : SEV[n.severity]}` }}>
      <Group gap="sm" align="flex-start" wrap="wrap">
        <Box style={{ flex: 1, minWidth: 220 }}>
          <Group gap={6}>
            <Text size={FS.body} fw={600}>{n.title}</Text>
            {n.fix === 'partition' && <Badge size="xs" variant="light" color="sky">suggested</Badge>}
          </Group>
          <Text size={FS.meta} c="dimmed" mt={2}>{n.why}</Text>
          {n.evidence && <Evidence lines={n.evidence} />}
        </Box>
        {button}
      </Group>
    </Paper>
  )
}

function PartitionList(p: PartitionsPageProps & { t: PtTable; open: (d: Dialog) => void }) {
  const { t, narrow, dialect } = p
  const max = Math.max(1, ...t.partitions.map((x) => x.bytes ?? x.rows ?? 0))
  const parts = t.partitions.some((x) => x.parts !== undefined)
  const where = t.partitions.some((x) => x.storage)
  const menu = (x: Pt) => {
    const acts = p.readOnly ? [] : dialect.partitionActions(t, x)
    if (!acts.length) return null
    return (
      <Menu position="bottom-end" withinPortal shadow="md">
        <Menu.Target><ActionIcon variant="subtle" size="sm" aria-label={`More for ${x.name}`}><IconDots size={14} /></ActionIcon></Menu.Target>
        <Menu.Dropdown>
          {acts.map((a, i) => (
            <Box key={a.key}>
              {a.danger && i > 0 && !acts[i - 1]!.danger && <Menu.Divider />}
              <Menu.Item color={a.danger ? 'rose' : undefined} onClick={() => p.open(actionDialog(t, x, a))}
                rightSection={a.hint ? <Text size={FS.micro} c="dimmed">{a.hint}</Text> : undefined}>{a.label}…</Menu.Item>
            </Box>
          ))}
        </Menu.Dropdown>
      </Menu>
    )
  }
  const bar = (x: Pt) => (
    <Box mt={4} w={90} h={4} style={{ borderRadius: 2, background: 'var(--color-raised)', overflow: 'hidden' }}>
      <Box h={4} w={`${Math.round(100 * ((x.bytes ?? x.rows ?? 0) / max))}%`} style={{ background: x.detached ? 'var(--mantine-color-slate-4)' : 'var(--color-brand)' }} />
    </Box>
  )
  const name = (x: Pt) => (
    <Group gap={4} wrap="wrap">
      <Text size={FS.meta} fw={600} style={mono}>{dialect.engine === 'mssql' ? `#${x.name}` : x.name}</Text>
      {x.catchAll && <Badge size="xs" variant="default">{dialect.catchWord}</Badge>}
      {x.sub && <Badge size="xs" variant="default">partitioned</Badge>}
      {x.detached && <Badge size="xs" variant="light" color="amber">detached</Badge>}
    </Group>
  )
  const holds = (x: Pt) => x.values ? x.values.join(', ') : x.from !== undefined || x.to !== undefined
    ? `${x.from ?? 'the start'} → ${x.to ?? 'the end'}` : x.bound || '—'
  if (narrow) {
    return (
      <Paper withBorder radius="md">
        {t.partitions.map((x) => (
          <Box key={x.name} p="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
            <Group gap={4} justify="space-between" wrap="nowrap" align="flex-start">{name(x)}{menu(x)}</Group>
            <Text size={FS.micro} style={mono} mt={2}>{holds(x)}</Text>
            <Text size={FS.micro} c="dimmed" mt={2}>{[x.rows !== undefined ? `${count(x.rows)} rows` : '', x.bytes !== undefined ? bytes(x.bytes) : '', x.parts !== undefined ? `${x.parts} parts` : ''].filter(Boolean).join(' · ')}</Text>
          </Box>
        ))}
      </Paper>
    )
  }
  return (
    <Paper withBorder radius="md" style={{ overflowX: 'auto' }}>
      <Table verticalSpacing={6} fz={12} highlightOnHover>
        <Table.Thead style={stickyHead}><Table.Tr>
          <Table.Th>Partition</Table.Th><Table.Th>Holds</Table.Th><Table.Th>Rows</Table.Th><Table.Th>Size</Table.Th>
          {parts && <Table.Th>Parts</Table.Th>}{where && <Table.Th>Stored on</Table.Th>}<Table.Th />
        </Table.Tr></Table.Thead>
        <Table.Tbody>
          {t.partitions.map((x) => (
            <Table.Tr key={`${x.name}${x.detached ? '-d' : ''}`} style={{ verticalAlign: 'top' }}>
              <Table.Td>{name(x)}</Table.Td>
              <Table.Td style={{ ...mono, fontSize: 11.5, maxWidth: 360, wordBreak: 'break-word' }}>{holds(x)}</Table.Td>
              <Table.Td style={{ whiteSpace: 'nowrap' }}>{x.rows !== undefined ? count(x.rows) : '—'}</Table.Td>
              <Table.Td style={{ whiteSpace: 'nowrap' }}>{x.bytes !== undefined ? bytes(x.bytes) : '—'}{bar(x)}</Table.Td>
              {parts && <Table.Td style={{ color: (x.parts ?? 0) >= 300 ? INK.denied : (x.parts ?? 0) >= 100 ? INK.pending : undefined }}>{x.parts ?? ''}</Table.Td>}
              {where && <Table.Td>{x.storage ?? ''}</Table.Td>}
              <Table.Td style={{ textAlign: 'right' }}>{menu(x)}</Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Paper>
  )
}

/** The words for a session that may only look. */
export function readOnlyWhy(level: string, engine: string): string {
  if (level === 'owner' || level === 'dba') return ''
  return `Your level here is ${level ? level.toUpperCase() : 'not known yet'}: you can see every partition. Changing them needs Owner or DBA${engine === 'mssql' ? '' : ', which own the tables'}.`
}

