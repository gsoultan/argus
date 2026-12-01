import { useEffect, useMemo, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Code, Group, Loader, Paper, ScrollArea, SegmentedControl, Stack, Table, Text, TextInput,
  Tooltip, UnstyledButton,
} from '@mantine/core'
import { IconAlertTriangle, IconArrowLeft, IconCircleCheck, IconCode, IconInfoCircle, IconRefresh, IconSearch } from '@tabler/icons-react'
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

Nothing on this page changes the database by itself. A fix is a statement
put in a query tab (or on MongoDB's command line), where it is checked,
approved and recorded like anything typed; SQL Server's upkeep keeps its
confirmation with the agent's own preview.
*/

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
}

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
      onBackToList={narrow ? () => setListOnPhone(true) : undefined} />
  ) : null

  return (
    <PanelFrame title="Indexes" narrow={narrow} onBack={p.onBack} blurb={p.blurb}
      right={(
        <Group gap="xs" wrap="nowrap">
          {p.asOf && !narrow && <Text size={FS.micro} c="dimmed">as of {p.asOf.toLocaleTimeString()}</Text>}
          <Tooltip label="Read again" withArrow>
            <ActionIcon variant="subtle" onClick={p.onRefresh} loading={p.busy} aria-label="Read the indexes again"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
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
    </PanelFrame>
  )
}

function TableDetail(p: IndexesPageProps & {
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
          {p.tableActions?.(t)}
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
            <Paper withBorder radius="md" style={{ overflow: 'hidden' }}>
              {narrow ? (
                <Stack gap={0}>
                  {t.indexes.map((i) => (
                    <Box key={i.name} p="sm" style={{ borderBottom: '1px solid var(--color-line)', background: i.name === p.focusIndex ? 'var(--mantine-color-azure-light)' : undefined }}>
                      <IndexName i={i} note={flagged.get(i.name)} />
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
                    {p.rowActions && <Table.Th />}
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
                        {p.rowActions && <Table.Td style={{ whiteSpace: 'nowrap', textAlign: 'right' }}>{p.rowActions(t, i)}</Table.Td>}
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

function NoteCard({ n, t, onOpenFix, fixLabel = 'Open in Query', noteAction }: IndexesPageProps & { n: IxNote; t: IxTable }) {
  const [show, setShow] = useState(false)
  return (
    <Paper withBorder radius="md" p="sm" style={{ borderLeft: `3px solid ${SEV[n.severity]}` }}>
      <Group gap="sm" align="flex-start" wrap="wrap">
        <Box style={{ flex: 1, minWidth: 220 }}>
          <Text size={FS.body} fw={600}>{n.title}</Text>
          <Text size={FS.meta} c="dimmed" mt={2}>{n.why}</Text>
        </Box>
        <Group gap={4} wrap="nowrap">
          {noteAction?.(n, t)}
          {n.sql && <Button size="compact-xs" variant="default" leftSection={<IconCode size={12} />} onClick={() => setShow((v) => !v)}>{show ? 'Hide' : 'Show'} statement</Button>}
          {n.sql && onOpenFix && <Button size="compact-xs" variant="light" onClick={() => onOpenFix(n.sql!, n.title.slice(0, 40))}>{fixLabel}</Button>}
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
