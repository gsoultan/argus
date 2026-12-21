import { useEffect, useMemo, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Code, Group, Loader, Menu, Paper, ScrollArea, SegmentedControl, Stack, Table, Text, TextInput,
  Tooltip, UnstyledButton,
} from '@mantine/core'
import {
  IconAlertTriangle, IconArrowLeft, IconCircleCheck, IconCode, IconDots, IconInfoCircle, IconPlus, IconRefresh, IconSearch,
} from '@tabler/icons-react'
import { DropReview, IndexForm, RenameForm, Review, type OwnerIx, type RunIx } from '~/components/indexes/IndexForms'
import { dropRefusal, specOf, type IxAction, type IxDialect, type IxSpec, type PickColumn } from '~/lib/indexes/statements'
import { FS, INK, SP } from '~/theme'
import { PanelFrame } from '~/components/DatabaseAdmin'
import { bytes, count } from '~/lib/pgPerformance'
import { days, indexBytes, tableLine, type Ix, type IxFocus, type IxNote, type IxReport, type IxTable } from '~/lib/indexes/model'

/*
The Indexes page, the same on every engine: the tables on the left, the
chosen table's indexes on the right, what wants a look first. Each engine's
workspace reads its own report (lib/indexes/<engine>) and hands it here,
with whatever its engine adds: SQL Server's Rebuild and statistics, a
MongoDB collection read when it is opened.

Every change (New, Edit, Rename, upkeep, Drop) is shown as its statements
before it runs, and runs through the session as the person's own role:
recorded, and waiting for approval where the database's changes need it.
"Open in Query" puts the same statements in a tab instead. SQL Server's
Rebuild and Reorganize keep their confirmation with the agent's preview.
*/

/** What the page needs to change indexes; without it the page only reads. */
export interface IxChanges {
  dialect: IxDialect
  loadColumns?: (t: IxTable) => Promise<PickColumn[] | string>
  run: RunIx
  needsApproval: boolean
  /** Postgres at DBA: Argus can make a new index or a drop as the table's owner. */
  owner?: OwnerIx
}

type Dialog =
  | { kind: 'new'; t: IxTable; initial?: Partial<IxSpec> }
  | { kind: 'edit'; t: IxTable; i: Ix }
  | { kind: 'rename'; t: IxTable; i: Ix }
  | { kind: 'drop'; t: IxTable; i: Ix; note?: IxNote }
  | { kind: 'action'; t: IxTable; a: IxAction }

export interface IndexesPageProps {
  report: IxReport | null
  error?: string | null
  busy: boolean
  onRefresh: () => void
  narrow: boolean
  onBack?: () => void
  blurb: string
  /** "table" or "collection". */
  tableWord?: string
  /** "rows" or "documents". */
  rowWord?: string
  focus?: IxFocus | null
  /** Puts a fix where it is run from; its button says where. */
  onOpenFix?: (sql: string, name: string) => void
  fixLabel?: string
  /** A table whose indexes are read when it is opened (MongoDB below DBA). */
  loadTable?: (t: IxTable) => Promise<Ix[] | string>
  rowActions?: (t: IxTable, i: Ix) => React.ReactNode
  tableActions?: (t: IxTable) => React.ReactNode
  tableExtra?: (t: IxTable) => React.ReactNode
  noteAction?: (n: IxNote, t: IxTable) => React.ReactNode
  asOf?: Date | null
  changes?: IxChanges
  /** An engine's own items for an index's menu, such as SQL Server's Rebuild. */
  rowMenu?: (t: IxTable, i: Ix) => { label: string; hint?: string; onClick: () => void }[]
}

interface DetailHandlers { open: (d: Dialog) => void }

const SEV: Record<IxNote['severity'], string> = { medium: 'var(--mantine-color-amber-6)', low: 'var(--mantine-color-slate-4)', info: 'var(--mantine-color-sky-6)' }
const mono = { fontFamily: 'var(--font-mono)' }
const stickyHead = { position: 'sticky' as const, top: 0, background: 'var(--color-raised)', zIndex: 1 }

/** The table to open first: the focused one, else the first with something to look at, else the first. */
export function firstTable(r: IxReport, focus?: IxFocus | null): string | null {
  if (focus && r.tables.some((t) => t.key === focus.table)) return focus.table
  if (focus) {
    const bare = r.tables.find((t) => t.name === focus.table || t.key.endsWith(`.${focus.table}`))
    if (bare) return bare.key
  }
  return r.notes[0]?.table ?? r.tables[0]?.key ?? null
}

export function IndexesPage(p: IndexesPageProps) {
  const { report, narrow, tableWord = 'table', rowWord = 'rows' } = p
  const [filter, setFilter] = useState('')
  const [only, setOnly] = useState<'all' | 'look'>('all')
  const [picked, setPicked] = useState<string | null>(null)
  const [listOnPhone, setListOnPhone] = useState(true)
  const [loaded, setLoaded] = useState<Record<string, Ix[] | string>>({})
  const [dialog, setDialog] = useState<Dialog | null>(null)

  useEffect(() => {
    if (!report) return
    setPicked((cur) => (cur && report.tables.some((t) => t.key === cur) && !p.focus ? cur : firstTable(report, p.focus)))
    if (p.focus) setListOnPhone(false)
  }, [report, p.focus])

  const noteCount = useMemo(() => {
    const m = new Map<string, number>()
    for (const n of report?.notes ?? []) if (n.severity !== 'info') m.set(n.table, (m.get(n.table) ?? 0) + 1)
    return m
  }, [report])

  const q = filter.trim().toLowerCase()
  const tables = (report?.tables ?? []).filter((t) => (only === 'all' || (report?.notes ?? []).some((n) => n.table === t.key))
    && (!q || t.key.toLowerCase().includes(q) || t.indexes.some((i) => i.name.toLowerCase().includes(q))))
  const lookCount = new Set((report?.notes ?? []).map((n) => n.table)).size

  const base = report?.tables.find((t) => t.key === picked) ?? null
  const extra = base ? loaded[base.key] : undefined
  const table = base && Array.isArray(extra) ? { ...base, indexes: extra } : base

  useEffect(() => {
    if (!base || !p.loadTable || base.indexes.length || loaded[base.key] !== undefined) return
    let live = true
    setLoaded((l) => ({ ...l, [base.key]: 'loading' }))
    void p.loadTable(base).then((r) => { if (live) setLoaded((l) => ({ ...l, [base.key]: r })) })
    return () => { live = false }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [base?.key])

  const pick = (k: string) => { setPicked(k); setListOnPhone(false) }
  const done = () => { setLoaded({}); p.onRefresh() }

  const list = (
    <Box style={{ display: 'flex', flexDirection: 'column', minHeight: 0, height: '100%', background: 'var(--color-surface)' }}>
      <Stack gap={SP.cozy} p="xs" style={{ borderBottom: '1px solid var(--color-line)' }}>
        <TextInput size="xs" value={filter} onChange={(e) => setFilter(e.currentTarget.value)} leftSection={<IconSearch size={12} />}
          placeholder={`Find a ${tableWord} or index`} aria-label={`Find a ${tableWord} or index`} />
        <SegmentedControl size="xs" fullWidth value={only} onChange={(v) => setOnly(v as 'all' | 'look')}
          data={[{ value: 'all', label: `All ${report?.tables.length ?? ''}`.trim() }, { value: 'look', label: `To look at ${lookCount}` }]} />
      </Stack>
      <ScrollArea style={{ flex: 1 }} type="auto">
        {tables.map((t) => {
          const on = t.key === picked
          const c = noteCount.get(t.key)
          return (
            <UnstyledButton key={t.key} onClick={() => pick(t.key)} w="100%" px="sm" py={6} aria-current={on || undefined}
              style={{ display: 'block', borderBottom: '1px solid var(--color-line)', background: on ? 'var(--mantine-color-azure-light)' : undefined,
                boxShadow: on ? 'inset 3px 0 0 var(--color-brand)' : undefined }}>
              <Group gap={6} wrap="nowrap">
                <Text size={FS.meta} fw={600} style={{ ...mono, flex: 1, minWidth: 0 }} truncate title={t.key}>{t.key}</Text>
                {c ? <Badge size="xs" variant="light" color="amber">{c} to look at</Badge> : null}
              </Group>
              <Text size={FS.micro} c="dimmed">{tableLine(t, rowWord)}</Text>
            </UnstyledButton>
          )
        })}
        {report && tables.length === 0 && <Text size={FS.meta} c="dimmed" p="sm">{q ? 'Nothing matches.' : only === 'look' ? 'Nothing wants a look.' : `No ${tableWord}s.`}</Text>}
      </ScrollArea>
    </Box>
  )

  const detail = table ? (
    <TableDetail {...p} table={table} loading={extra === 'loading'} loadError={typeof extra === 'string' && extra !== 'loading' ? extra : undefined}
      notes={(report?.notes ?? []).filter((n) => n.table === table.key)} focusIndex={p.focus?.table && table.key === picked ? p.focus.index : undefined}
      onBackToList={narrow ? () => setListOnPhone(true) : undefined} open={setDialog} />
  ) : null
  const ch = p.changes
  const common = ch ? { dialect: ch.dialect, needsApproval: ch.needsApproval, onRun: ch.run, onDone: done, onClose: () => setDialog(null), onOpenFix: p.onOpenFix, fixLabel: p.fixLabel, narrow, owner: ch.owner } : null
  const dialogs = ch && common && dialog ? (
    dialog.kind === 'new' ? <IndexForm {...common} t={dialog.t} initial={dialog.initial} loadColumns={ch.loadColumns} />
    : dialog.kind === 'edit' ? <IndexForm {...common} t={dialog.t} editing={dialog.i} loadColumns={ch.loadColumns} />
    : dialog.kind === 'rename' ? <RenameForm {...common} t={dialog.t} i={dialog.i} />
    : dialog.kind === 'drop' ? (
      <DropReview {...common} t={dialog.t} i={dialog.i} refusal={dropRefusal(dialog.i, ch.dialect.engine)}
        checks={dialog.note?.checks ? <Checks n={dialog.note} /> : undefined}
        onTry={hideAction(ch.dialect, dialog.t, dialog.i) ? () => setDialog({ kind: 'action', t: dialog.t, a: hideAction(ch.dialect, dialog.t, dialog.i)! }) : undefined} />
    )
    : <Review {...common} t={dialog.t} title={`${dialog.a.label}${dialog.a.hint ? ` · ${dialog.a.hint}` : ''}`} steps={dialog.a.steps} verb="Run" />
  ) : null

  return (
    <PanelFrame title="Indexes" narrow={narrow} onBack={p.onBack} blurb={p.blurb}
      right={(
        <Group gap="xs" wrap="nowrap">
          {p.asOf && !narrow && <Text size={FS.micro} c="dimmed">as of {p.asOf.toLocaleTimeString()}</Text>}
          <Tooltip label="Read again" withArrow>
            <ActionIcon variant="subtle" onClick={p.onRefresh} loading={p.busy} aria-label="Read the indexes again"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
          {ch && table && !narrow && <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setDialog({ kind: 'new', t: table })}>New index</Button>}
        </Group>
      )}>
      {p.error ? (
        <Box p="md">
          <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.body} fw={600}>Could not read the indexes: {p.error}</Text>
          </Box>
        </Box>
      ) : !report ? (
        <Group gap="xs" p="md"><Loader size={16} /><Text size={FS.meta} c="dimmed">Reading the indexes…</Text></Group>
      ) : narrow ? (
        <Box style={{ flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' }}>{listOnPhone || !detail ? list : detail}</Box>
      ) : (
        <Box style={{ flex: 1, minHeight: 0, display: 'flex' }}>
          <Box w={280} style={{ flexShrink: 0, borderRight: '1px solid var(--color-line)', minHeight: 0 }}>{list}</Box>
          <Box style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
            {detail ?? <Text size={FS.meta} c="dimmed" p="md">Pick a {tableWord} on the left.</Text>}
          </Box>
        </Box>
      )}
      {dialogs}
    </PanelFrame>
  )
}

/** The engine's "try before dropping": hide, make invisible, disable. */
function hideAction(d: IxDialect, t: IxTable, i: Ix): IxAction | undefined {
  return d.indexActions(t, i).find((a) => a.key === 'hide' || a.key === 'invisible' || a.key === 'disable')
}

function TableDetail(p: IndexesPageProps & DetailHandlers & {
  table: IxTable; notes: IxNote[]; loading: boolean; loadError?: string; focusIndex?: string; onBackToList?: () => void
}) {
  const { table: t, report, narrow, rowWord = 'rows' } = p
  const ib = indexBytes(t)
  const meta = [
    t.rows !== undefined ? `${count(t.rows)} ${rowWord}` : '',
    t.dataBytes !== undefined ? `data ${bytes(t.dataBytes)}` : '',
    t.indexes.length ? `${t.indexes.length} ${t.indexes.length === 1 ? 'index' : 'indexes'}${ib !== undefined ? ` ${bytes(ib)}` : ''}` : '',
    report?.countingS !== undefined ? `reads counted over ${days(report.countingS)}` : '',
  ].filter(Boolean).join(' · ')
  const frag = t.indexes.some((i) => i.fragmentation !== undefined)
  const sized = t.indexes.some((i) => i.bytes !== undefined)
  const read = t.indexes.some((i) => i.reads !== undefined)
  const maxReads = Math.max(1, ...t.indexes.map((i) => i.reads ?? 0))
  const flagged = new Map<string, IxNote>()
  for (const n of p.notes) if (n.index && !flagged.has(n.index)) flagged.set(n.index, n)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Stack gap="sm" p={narrow ? 'sm' : 'md'}>
        {p.onBackToList && (
          <Button size="compact-xs" variant="subtle" w="fit-content" leftSection={<IconArrowLeft size={12} />} onClick={p.onBackToList}>
            All {p.tableWord ?? 'table'}s
          </Button>
        )}
        <Group gap="sm" align="flex-start" wrap="wrap">
          <Box style={{ flex: 1, minWidth: 200 }}>
            <Text fw={650} size={FS.body} style={{ ...mono, fontSize: 15 }}>{t.key}</Text>
            {meta && <Text size={FS.meta} c="dimmed" mt={2}>{meta}</Text>}
          </Box>
          <Group gap={6} wrap="wrap">
            {p.tableActions?.(t)}
            {p.changes?.dialect.tableActions(t).map((a) => (
              <Button key={a.key} size="xs" variant="default" onClick={() => p.open({ kind: 'action', t, a })}>{a.label}</Button>
            ))}
            {p.changes && (
              <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => p.open({ kind: 'new', t })}>
                {narrow ? 'New' : `New index on ${t.name}`}
              </Button>
            )}
          </Group>
        </Group>

        {p.notes.map((n) => <NoteCard key={n.id} n={n} t={t} {...p} />)}

        {p.loading ? <Group gap="xs"><Loader size={14} /><Text size={FS.meta} c="dimmed">Reading this {p.tableWord ?? 'table'}’s indexes…</Text></Group>
          : p.loadError ? <Text size={FS.meta} c={INK.denied}>{p.loadError}</Text>
          : t.indexes.length === 0 ? (
            <Paper withBorder p="sm" radius="md">
              <Text size={FS.body} fw={600}>No indexes</Text>
              <Text size={FS.meta} c="dimmed" mt={2}>Every query on {t.key} reads the whole {p.tableWord ?? 'table'}.{t.heap ? ' It is a heap: no clustered index orders its rows.' : ''}</Text>
            </Paper>
          ) : (
            <Paper withBorder radius="md" style={{ overflowX: 'auto' }}>
              {narrow ? (
                <Stack gap={0}>
                  {t.indexes.map((i) => (
                    <Box key={i.name} p="sm" style={{ borderBottom: '1px solid var(--color-line)', background: i.name === p.focusIndex ? 'var(--mantine-color-azure-light)' : undefined }}>
                      <Group gap={4} justify="space-between" wrap="nowrap" align="flex-start">
                        <IndexName i={i} note={flagged.get(i.name)} />
                        {p.changes && <RowMenu {...p} t={t} i={i} note={flagged.get(i.name)} />}
                      </Group>
                      <Box mt={4}><Columns i={i} /></Box>
                      <Text size={FS.micro} c="dimmed" mt={2}>
                        {[i.bytes !== undefined ? bytes(i.bytes) : '', i.reads !== undefined ? `${count(i.reads)} reads` : '', frag && i.fragmentation !== undefined ? `${Math.round(i.fragmentation)}% fragmented` : ''].filter(Boolean).join(' · ')}
                      </Text>
                      {p.rowActions && <Group gap={4} mt={6}>{p.rowActions(t, i)}</Group>}
                    </Box>
                  ))}
                </Stack>
              ) : (
                <Table verticalSpacing={6} fz={12} highlightOnHover>
                  <Table.Thead style={stickyHead}><Table.Tr>
                    <Table.Th>Index</Table.Th><Table.Th>Columns, in order</Table.Th>
                    {sized && <Table.Th>Size</Table.Th>}{frag && <Table.Th>Fragmented</Table.Th>}{read && <Table.Th>Reads</Table.Th>}
                    {(p.rowActions || p.changes) && <Table.Th />}
                  </Table.Tr></Table.Thead>
                  <Table.Tbody>
                    {t.indexes.map((i) => (
                      <Table.Tr key={i.name} style={{ verticalAlign: 'top', background: i.name === p.focusIndex ? 'var(--mantine-color-azure-light)' : undefined }}
                        data-focused={i.name === p.focusIndex || undefined}>
                        <Table.Td><IndexName i={i} note={flagged.get(i.name)} /></Table.Td>
                        <Table.Td><Columns i={i} /></Table.Td>
                        {sized && <Table.Td style={{ whiteSpace: 'nowrap' }}>{i.bytes !== undefined ? bytes(i.bytes) : '—'}</Table.Td>}
                        {frag && <Table.Td style={{ whiteSpace: 'nowrap', color: (i.fragmentation ?? 0) >= 30 && (i.pages ?? 0) >= 1000 ? INK.denied : (i.fragmentation ?? 0) >= 5 && (i.pages ?? 0) >= 1000 ? INK.pending : undefined }}>
                          {i.fragmentation !== undefined ? `${Math.round(i.fragmentation)}%` : ''}</Table.Td>}
                        {read && (
                          <Table.Td style={{ whiteSpace: 'nowrap' }}>
                            {i.reads !== undefined ? count(i.reads) : '—'}
                            {i.reads !== undefined && (
                              <Box mt={4} w={80} h={4} style={{ borderRadius: 2, background: 'var(--color-raised)', overflow: 'hidden' }}>
                                <Box h={4} w={`${Math.round(100 * (i.reads / maxReads))}%`} style={{ background: 'var(--color-brand)' }} />
                              </Box>
                            )}
                          </Table.Td>
                        )}
                        {(p.rowActions || p.changes) && (
                          <Table.Td style={{ whiteSpace: 'nowrap', textAlign: 'right' }}>
                            <Group gap={4} justify="flex-end" wrap="nowrap">
                              {p.rowActions?.(t, i)}
                              {p.changes && <RowEdit {...p} t={t} i={i} />}
                              {p.changes && <RowMenu {...p} t={t} i={i} note={flagged.get(i.name)} />}
                            </Group>
                          </Table.Td>
                        )}
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
              )}
            </Paper>
          )}
        {report?.readsNote && <Text size={FS.micro} c="dimmed">{report.readsNote}</Text>}
        {report?.truncated && <Text size={FS.micro} c="dimmed">The engine’s list was cut at its limit; the largest are shown.</Text>}
        {p.tableExtra?.(t)}
      </Stack>
    </ScrollArea>
  )
}

/** Why an index can't be edited from here, or ''. */
const editRefusal = (i: Ix) => (i.primary ? 'The primary key is changed with its constraint.' : i.constraint ? 'It backs a constraint, which is changed instead.' : '')

function RowEdit({ t, i, open }: IndexesPageProps & DetailHandlers & { t: IxTable; i: Ix }) {
  const why = editRefusal(i)
  const b = <Button size="compact-xs" variant="subtle" disabled={!!why} onClick={() => open({ kind: 'edit', t, i })} aria-label={`Edit ${i.name}`}>Edit</Button>
  return why ? <Tooltip label={why} withArrow><span>{b}</span></Tooltip> : b
}

/** Everything else for one index: rename, the engine's upkeep, copy, query tab, drop. */
function RowMenu({ t, i, note, open, changes, onOpenFix, fixLabel = 'Open in Query', rowMenu }: IndexesPageProps & DetailHandlers & { t: IxTable; i: Ix; note?: IxNote }) {
  const d = changes!.dialect
  const def = i.def ?? d.create(t, { ...specOf(i, d.kinds), online: false })[0]!.sql
  const refusal = dropRefusal(i, d.engine)
  return (
    <Menu position="bottom-end" withinPortal shadow="md">
      <Menu.Target>
        <ActionIcon variant="subtle" size="sm" aria-label={`More for ${i.name}`}><IconDots size={14} /></ActionIcon>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Item disabled={!!editRefusal(i)} onClick={() => open({ kind: 'edit', t, i })}>Edit…</Menu.Item>
        {d.renames && <Menu.Item onClick={() => open({ kind: 'rename', t, i })}>Rename…</Menu.Item>}
        {d.indexActions(t, i).map((a) => (
          <Menu.Item key={a.key} onClick={() => open({ kind: 'action', t, a })} rightSection={a.hint ? <Text size={FS.micro} c="dimmed">{a.hint}</Text> : undefined}>{a.label}…</Menu.Item>
        ))}
        {rowMenu?.(t, i).map((m) => (
          <Menu.Item key={m.label} onClick={m.onClick} rightSection={m.hint ? <Text size={FS.micro} c="dimmed">{m.hint}</Text> : undefined}>{m.label}</Menu.Item>
        ))}
        <Menu.Divider />
        <Menu.Item onClick={() => void navigator.clipboard?.writeText(def)}>Copy definition</Menu.Item>
        {onOpenFix && <Menu.Item onClick={() => onOpenFix(def, i.name)}>Definition: {fixLabel}</Menu.Item>}
        <Menu.Divider />
        <Menu.Item color="rose" disabled={!!refusal} title={refusal || undefined} onClick={() => open({ kind: 'drop', t, i, note })}>Drop…</Menu.Item>
      </Menu.Dropdown>
    </Menu>
  )
}

/** A note's one button, when the page can make changes: create what it asks for, or review the drop. */
function NoteButton({ n, t, open, changes }: IndexesPageProps & DetailHandlers & { n: IxNote; t: IxTable }) {
  if (!changes) return null
  if (n.create) {
    return <Button size="compact-xs" variant="default" onClick={() => open({ kind: 'new', t, initial: { columns: n.create!.columns.map((name) => ({ name })), include: n.create!.include ?? [] } })}>
      {n.id.startsWith('missing:') ? 'Review and create' : 'Create it'}
    </Button>
  }
  const i = n.index ? t.indexes.find((x) => x.name === n.index) : undefined
  if (i && /^(dup|covered|unused):/.test(n.id)) return <Button size="compact-xs" variant="default" onClick={() => open({ kind: 'drop', t, i, note: n })}>Review drop</Button>
  if (i && n.id.startsWith('invalid:')) {
    const a = changes.dialect.indexActions(t, i).find((x) => x.key === 'reindex')
    if (a) return <Button size="compact-xs" variant="default" onClick={() => open({ kind: 'action', t, a })}>Rebuild it</Button>
  }
  return null
}

function NoteCard(props: IndexesPageProps & DetailHandlers & { n: IxNote; t: IxTable }) {
  const { n, t, onOpenFix, fixLabel = 'Open in Query', noteAction, changes } = props
  const [show, setShow] = useState(false)
  const button = changes ? <NoteButton {...props} /> : null
  return (
    <Paper withBorder radius="md" p="sm" style={{ borderLeft: `3px solid ${SEV[n.severity]}` }}>
      <Group gap="sm" align="flex-start" wrap="wrap">
        <Box style={{ flex: 1, minWidth: 220 }}>
          <Text size={FS.body} fw={600}>{n.title}</Text>
          <Text size={FS.meta} c="dimmed" mt={2}>{n.why}</Text>
        </Box>
        <Group gap={4} wrap="nowrap">
          {noteAction?.(n, t)}
          {button}
          {!button && n.sql && <Button size="compact-xs" variant="default" leftSection={<IconCode size={12} />} onClick={() => setShow((v) => !v)}>{show ? 'Hide' : 'Show'} statement</Button>}
          {!button && n.sql && onOpenFix && <Button size="compact-xs" variant="light" onClick={() => onOpenFix(n.sql!, n.title.slice(0, 40))}>{fixLabel}</Button>}
        </Group>
      </Group>
      {n.checks && <Checks n={n} />}
      {show && n.sql && <Code block mt={6} style={{ fontSize: 12, whiteSpace: 'pre-wrap' }}>{n.sql}</Code>}
    </Paper>
  )
}

const CHECK = {
  ok: { Icon: IconCircleCheck, color: INK.verified, label: 'Fine' },
  warn: { Icon: IconAlertTriangle, color: INK.pending, label: 'Check' },
  info: { Icon: IconInfoCircle, color: 'var(--mantine-color-slate-5)', label: 'Note' },
}

/** What was checked before calling a never-read index safe to drop, and the answer. */
function Checks({ n }: { n: IxNote }) {
  return (
    <Box mt={8} aria-label={`Why ${n.index} may still be needed`} role="group">
      <Stack gap={4}>
        {n.checks!.map((c, k) => {
          const { Icon, color, label } = CHECK[c.tone]
          return (
            <Group key={k} gap={6} wrap="nowrap" align="flex-start">
              <Icon size={14} color={color} aria-label={label} style={{ flex: 'none', marginTop: 2 }} />
              <Text size={FS.meta}>{c.text}</Text>
            </Group>
          )
        })}
      </Stack>
      {n.verdict && <Text size={FS.meta} fw={600} mt={6} c={n.verdict.safe ? INK.verified : INK.pending}>{n.verdict.text}</Text>}
    </Box>
  )
}

function IndexName({ i, note }: { i: Ix; note?: IxNote }) {
  const badges: [string, string?][] = []
  if (i.primary) badges.push(['primary key'])
  else if (i.unique) badges.push(['unique'])
  if (i.where) badges.push(['partial'])
  if (i.ttlS !== undefined) badges.push(['TTL'])
  if (i.sparse) badges.push(['sparse'])
  if (i.hidden) badges.push(['hidden', 'sky'])
  if (i.disabled) badges.push(['disabled', 'amber'])
  if (i.invalid) badges.push(['invalid', 'rose'])
  if (note) badges.push([note.badge ?? (note.id.startsWith('unused') ? 'never read' : note.id.startsWith('frag') ? 'fragmented' : note.id.startsWith('dup') ? 'duplicate' : note.id.startsWith('covered') ? 'covered' : 'look'), 'amber'])
  const sub = [i.kind, i.where && i.where !== 'partial' ? `WHERE ${i.where}` : '', i.ttlS ? `expires after ${count(i.ttlS)} s` : ''].filter(Boolean).join(' · ')
  return (
    <Box>
      <Group gap={4} wrap="wrap">
        <Text size={FS.meta} fw={600} style={mono}>{i.name}</Text>
        {badges.map(([b, c], k) => <Badge key={b} size="xs" variant={c ? 'light' : 'default'} color={c ?? 'slate'} title={note && k === badges.length - 1 ? note.title : undefined}>{b}</Badge>)}
      </Group>
      {sub && <Text size={FS.micro} c="dimmed" style={mono} mt={2}>{sub}</Text>}
    </Box>
  )
}

function Columns({ i }: { i: Ix }) {
  if (!i.columns.length) return <Text size={FS.micro} c="dimmed">—</Text>
  return (
    <Group gap={4} wrap="wrap">
      {i.columns.map((c, n) => (
        <Box key={`${c.name}-${n}`} px={6} py={1} title={c.include ? 'Included, not part of the key' : c.desc ? 'Descending' : undefined}
          style={{ ...mono, fontSize: 11.5, borderRadius: 5, background: c.include ? 'transparent' : 'var(--color-raised)',
            border: c.include ? '1px dashed var(--color-line)' : '1px solid transparent', whiteSpace: 'nowrap' }}>
          {c.name}{c.desc ? ' ↓' : ''}{c.special ? ` ${c.special}` : ''}
        </Box>
      ))}
    </Group>
  )
}
