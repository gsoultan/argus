import { useEffect, useMemo, useState } from 'react'
import { useMediaQuery } from '@mantine/hooks'
import { Badge, Box, Button, Checkbox, Group, Loader, Modal, SegmentedControl, Stack, Table, Text, TextInput } from '@mantine/core'
import { IconAlertTriangle, IconCheck, IconTrash, IconX } from '@tabler/icons-react'
import { FS } from '~/theme'
import { BackupFirst } from '~/components/WriteCheck'
import {
  planTruncate, truncatePhrase, truncateSQL, type TableFact, type TruncateFacts, type TruncateSet,
} from '~/lib/bulkTruncate'

/*
One check for a script that only empties tables (see lib/bulkTruncate.ts).

It shows what the one TRUNCATE would empty, what CASCADE reaches beyond the
script, and what is left out and why, and asks for one phrase. What the
person types is a pause, as everywhere; the agent compares it and its trash
keeps a copy of every table.
*/

export interface BulkTruncateState {
  tab: string
  set: TruncateSet
  /** undefined while they are read; an error string if they could not be. */
  facts?: TruncateFacts | string
}

const n = (v: number) => v.toLocaleString()

function bytes(b: number): string {
  const u = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++ }
  return `${b < 10 && i ? b.toFixed(1) : Math.round(b)} ${u[i]}`
}

type Filter = 'all' | 'cascade' | 'out'
interface Row { name: string; rows?: number; bytes?: number; note?: string; tone?: 'rose' | 'amber' }

export function BulkTruncateDialog({ state, db, label, databaseId, canBackup, onRun, onClose }: {
  state: BulkTruncateState | null
  /** The database's name, which the phrase starts with. */
  db: string
  /** production, staging or development. */
  label: string
  databaseId?: string
  canBackup?: boolean
  onRun: (sql: string, confirm: string) => void
  onClose: () => void
}) {
  const [leaveOut, setLeaveOut] = useState(false)
  const [typed, setTyped] = useState('')
  const [filter, setFilter] = useState<Filter>('all')
  const [find, setFind] = useState('')
  const narrow = useMediaQuery('(max-width: 600px)') ?? false
  useEffect(() => { setLeaveOut(false); setTyped(''); setFilter('all'); setFind('') }, [state?.set])

  const facts = state && typeof state.facts === 'object' ? state.facts : undefined
  const plan = useMemo(() => (state && facts ? planTruncate(state.set, facts, leaveOut) : null), [state, facts, leaveOut])
  const rows = useMemo<Row[]>(() => {
    if (!plan || !facts) return []
    const byKey = new Map(facts.tables.map((t) => [t.key, t]))
    const fact = (name: string): TableFact | undefined => byKey.get(facts.resolved[name] ?? '')
    const all: (Row & { kind: Filter })[] = [
      ...plan.run.map((name) => { const t = fact(name); return { kind: 'all' as Filter, name, rows: t?.rows, bytes: t?.bytes } }),
      ...plan.reached.map((r) => ({ kind: 'cascade' as Filter, name: r.table.name, rows: r.table.rows, bytes: r.table.bytes, note: `by CASCADE, points at ${r.via}`, tone: 'amber' as const })),
      ...[...plan.leftOut, ...plan.settle].map((o) => { const t = fact(o.name); return { kind: 'out' as Filter, name: o.name, rows: t?.rows, bytes: t?.bytes, note: `left out: ${o.why}`, tone: 'rose' as const } }),
    ]
    const q = find.trim().toLowerCase()
    return all.filter((r) => (filter === 'all' || r.kind === filter) && (!q || r.name.toLowerCase().includes(q)))
      .sort((a, b) => (b.bytes ?? 0) - (a.bytes ?? 0))
  }, [plan, facts, filter, find])

  if (!state) return null
  const labelColor = { production: 'rose', staging: 'amber', development: 'teal' }[label] ?? 'slate'
  const ready = Boolean(plan && plan.blocked.length === 0 && plan.settle.length === 0 && plan.run.length > 0)
  const phrase = plan ? truncatePhrase(db, plan.run) : ''
  const phraseOK = ready && typed === phrase
  const sql = plan ? truncateSQL(plan.run, state.set.cascade) : ''
  const emptied = plan ? plan.run.length + plan.reached.length : state.set.names.length
  const go = () => onRun(sql, typed)
  const verb = `Empty ${n(emptied)} ${emptied === 1 ? 'table' : 'tables'}`

  const box = (tone: 'rose' | 'amber' | 'plain') => ({
    p: 'sm', style: {
      borderRadius: 8,
      background: tone === 'plain' ? 'var(--color-raised)' : `var(--mantine-color-${tone}-light)`,
      color: tone === 'plain' ? undefined : `var(--mantine-color-${tone}-light-color)`,
    },
  })

  return (
    <Modal opened onClose={onClose} size={760} fullScreen={narrow}
      title={<Group gap={8}><Text fw={650}>{plan ? `${verb}?` : `Empty ${n(state.set.names.length)} tables?`}</Text><Badge variant="light" color={labelColor} radius="sm">{label}</Badge></Group>}>
      <Stack gap="sm">
        <Box {...box('plain')}>
          <Text size={FS.meta}>
            Your script is {n(state.set.statements)} TRUNCATE{state.set.cascade ? ' … CASCADE' : ''} statements and nothing else.
            Argus checks them together and runs them as <b>one TRUNCATE in one transaction</b>: every table is emptied, or none is.
          </Text>
        </Box>
        {state.facts === undefined && <Group gap="xs" py="sm"><Loader size="sm" /><Text size={FS.body}>Looking at the tables and what points at them…</Text></Group>}
        {typeof state.facts === 'string' && (
          <Box {...box('rose')}><Text size={FS.meta} fw={600}>Postgres refused the look at these tables: {state.facts}</Text></Box>
        )}
        {plan && (
          <>
            <Group gap={28} align="flex-end">
              <Box><Text fz={26} fw={700} lh={1.1}>{n(plan.run.length)}</Text><Text size={FS.meta} c="dimmed">tables in your script</Text></Box>
              {plan.reached.length > 0 && <Box><Text fz={26} fw={700} lh={1.1} c="amber">+{n(plan.reached.length)}</Text><Text size={FS.meta} c="dimmed">more, by CASCADE</Text></Box>}
              <Box><Text fz={26} fw={700} lh={1.1}>{n(plan.rows)}</Text><Text size={FS.meta} c="dimmed">rows (estimate)</Text></Box>
              <Box><Text fz={26} fw={700} lh={1.1} c="dimmed">{bytes(plan.bytes)}</Text><Text size={FS.meta} c="dimmed">with indexes</Text></Box>
            </Group>
            {plan.leftOut.length > 0 && (
              <Box {...box('rose')} aria-label="Left out">
                <Text size={FS.meta}><b>Left out: {plan.leftOut.map((o) => o.name).join(', ')}.</b>{' '}
                  {plan.leftOut.length === 1 ? `Argus will not empty it: ${plan.leftOut[0]!.why}.` : 'Argus will not empty these; the list below says why.'} The rest go ahead.</Text>
              </Box>
            )}
            {plan.reached.length > 0 && (
              <Box {...box('amber')} aria-label="Reached by CASCADE">
                <Text size={FS.meta}><b>CASCADE also empties {n(plan.reached.length)} {plan.reached.length === 1 ? 'table' : 'tables'} your script does not name,</b> because {plan.reached.length === 1 ? 'it points' : 'they point'} at tables in it:</Text>
                <Box mah={88} style={{ overflow: 'auto' }}>
                  {plan.reached.map((r) => (
                    <Text key={r.table.key} size={FS.meta} ff="monospace">{r.table.name} <Text span inherit opacity={0.7}>(points at {r.via}) · {n(r.table.rows)} rows</Text></Text>
                  ))}
                </Box>
              </Box>
            )}
            {plan.settle.length > 0 && (
              <Box {...box('amber')}>
                <Text size={FS.meta}><b>{n(plan.settle.length)} {plan.settle.length === 1 ? 'table' : 'tables'} Argus will not empty:</b>{' '}
                  {plan.settle.slice(0, 3).map((o) => `${o.name} (${o.why})`).join('; ')}{plan.settle.length > 3 ? `, and ${plan.settle.length - 3} more` : ''}.</Text>
                <Checkbox mt={8} size="xs" checked={leaveOut} onChange={(e) => setLeaveOut(e.currentTarget.checked)}
                  label={`Leave ${plan.settle.length === 1 ? 'it' : 'them'} out and empty the other ${n(plan.run.length)}`} />
              </Box>
            )}
            {plan.blocked.map((b) => (
              <Box key={b} {...box('rose')}>
                <Group gap={6} wrap="nowrap" align="flex-start"><IconX size={14} style={{ flexShrink: 0, marginTop: 2 }} /><Text size={FS.meta} fw={600}>{b}</Text></Group>
              </Box>
            ))}
            <Box>
              <Group gap="xs" mb={6} wrap="wrap">
                <SegmentedControl size="xs" value={filter} onChange={(v) => setFilter(v as Filter)} data={[
                  { value: 'all', label: `All ${n(plan.run.length + plan.reached.length + plan.leftOut.length + plan.settle.length)}` },
                  { value: 'cascade', label: `By CASCADE ${n(plan.reached.length)}` },
                  { value: 'out', label: `Left out ${n(plan.leftOut.length + plan.settle.length)}` },
                ]} />
                <TextInput size="xs" placeholder="Find a table" value={find} onChange={(e) => setFind(e.currentTarget.value)} style={{ flex: 1, minWidth: 140 }} aria-label="Find a table" />
              </Group>
              <Box style={{ border: '1px solid var(--color-line)', borderRadius: 8, maxHeight: 220, overflow: 'auto' }}>
                <Table fz={FS.meta} verticalSpacing={4} stickyHeader layout="fixed">
                  <Table.Thead><Table.Tr><Table.Th>Table</Table.Th><Table.Th ta="right" w={narrow ? 84 : 120}>Rows</Table.Th><Table.Th ta="right" w={narrow ? 70 : 90}>Size</Table.Th></Table.Tr></Table.Thead>
                  <Table.Tbody>
                    {rows.map((r) => (
                      <Table.Tr key={r.name}>
                        <Table.Td>
                          <Text size={FS.meta} ff="monospace" style={{ wordBreak: 'break-all' }}>{r.name}</Text>
                          {r.note && <Text size={FS.micro} c={r.tone}>{r.note}</Text>}
                        </Table.Td>
                        <Table.Td ta="right" style={{ whiteSpace: 'nowrap' }}>{r.rows === undefined ? '' : n(r.rows)}</Table.Td>
                        <Table.Td ta="right" style={{ whiteSpace: 'nowrap' }}>{r.bytes === undefined ? '' : bytes(r.bytes)}</Table.Td>
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
              </Box>
              <Text size={FS.micro} c="dimmed" mt={4}>Biggest first. Rows are Postgres's estimate.</Text>
            </Box>
            <Group gap={8} wrap="nowrap" align="flex-start">
              <IconTrash size={16} style={{ flexShrink: 0, marginTop: 2 }} />
              <Text size={FS.meta}>A copy of every table goes to Trash for 7 days, kept together, and <b>Put all back</b> there restores them in one go.</Text>
            </Group>
          </>
        )}
        {ready && (
          <Box>
            <TextInput
              label={<>Type <Text span ff="monospace" c="rose">{phrase}</Text> to go ahead</>}
              value={typed} onChange={(e) => setTyped(e.currentTarget.value)}
              styles={{ input: { fontFamily: 'var(--font-mono)' } }}
              rightSection={phraseOK ? <IconCheck size={14} color="var(--mantine-color-teal-6)" /> : null}
              autoComplete="off" spellCheck={false} data-autofocus
            />
            <Text size={FS.micro} c="dimmed" mt={4}>
              Once, for the whole script.{label === 'production' ? ' Where changes wait for approval, one request then lists every table.' : ''}
            </Text>
          </Box>
        )}
        {plan && !ready && plan.blocked.length === 0 && plan.settle.length > 0 && (
          <Group gap={6}><IconAlertTriangle size={14} color="var(--mantine-color-amber-6)" /><Text size={FS.meta} c="dimmed">Settle the tables above first.</Text></Group>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>Back to the editor</Button>
          {databaseId && canBackup && ready
            ? <BackupFirst databaseId={databaseId} label={verb} disabled={!phraseOK} what={sql} onGo={go} />
            : <Button color="rose" disabled={!phraseOK} onClick={go}>{verb}</Button>}
        </Group>
      </Stack>
    </Modal>
  )
}
