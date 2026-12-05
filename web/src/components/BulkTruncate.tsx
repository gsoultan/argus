import { useEffect, useMemo, useState } from 'react'
import { useMediaQuery } from '@mantine/hooks'
import { Badge, Box, Button, Checkbox, Group, Loader, Modal, SegmentedControl, Stack, Table, Text, TextInput } from '@mantine/core'
import { IconAlertTriangle, IconCheck, IconTrash, IconX } from '@tabler/icons-react'
import { FS } from '~/theme'
import { BackupFirst } from '~/components/WriteCheck'
import {
  keysInside, NO_COPY, planTruncate, truncatePhrase, truncateScript, truncateSQL, type TableFact, type TruncateFacts, type TruncateSet,
} from '~/lib/bulkTruncate'

/*
One check for a script that only empties tables (see lib/bulkTruncate.ts).

It shows what the one TRUNCATE would empty, what CASCADE reaches beyond the
script, and what is left out and why, and asks for one phrase. What the
person types is a pause, as everywhere; the agent compares it and its trash
keeps a copy of every table.

When Trash cannot keep a copy, the person chooses: go on without one (its own
phrase, after a fresh backup) or go back. Where changes wait for approval
there is no going on without a copy.

MySQL and SQL Server have no Trash in Argus and no CASCADE: the dialog says
nothing is kept, offers a backup first, and names the foreign keys that stop
the set (see truncateScript for how it runs).
*/

/** How recent a backup must be before tables are emptied without a copy. */
export const NO_COPY_BACKUP_MS = 3600 * 1000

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

export function BulkTruncateDialog({ state, db, label, engine = 'Postgres', inTx, needsApproval, databaseId, canBackup, onRun, onClose }: {
  state: BulkTruncateState | null
  /** The database's name, which the phrase starts with. */
  db: string
  /** production, staging or development. */
  label: string
  /** The engine's name, for what it says and refuses. */
  engine?: string
  /** The person has a transaction open on this session. */
  inTx?: boolean
  /** Its changes wait for approval: Trash then always keeps a copy. */
  needsApproval?: boolean
  databaseId?: string
  canBackup?: boolean
  /**
   * `bytes` is what the tables hold, so the run can say how long Trash's
   * copy takes. `script` is what runs on MySQL or SQL Server instead of sql.
   */
  onRun: (sql: string, confirm: string, bytes?: number, script?: { stmts: string[]; undo?: string }) => void
  onClose: () => void
}) {
  const [leaveOut, setLeaveOut] = useState(false)
  const [noCopy, setNoCopy] = useState(false)
  const [typed, setTyped] = useState('')
  const [filter, setFilter] = useState<Filter>('all')
  const [find, setFind] = useState('')
  const narrow = useMediaQuery('(max-width: 600px)') ?? false
  useEffect(() => { setLeaveOut(false); setNoCopy(false); setTyped(''); setFilter('all'); setFind('') }, [state?.set])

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
  const withoutCopy = Boolean(plan && plan.noRoom.length > 0 && noCopy && !needsApproval)
  const ready = Boolean(plan && plan.blocked.length === 0 && plan.settle.length === 0 && plan.run.length > 0 &&
    (plan.noRoom.length === 0 || withoutCopy))
  const phrase = plan ? truncatePhrase(db, plan.run) + (withoutCopy ? NO_COPY : '') : ''
  const phraseOK = ready && typed === phrase
  const d = state.set.dialect ?? 'postgres'
  const pg = d === 'postgres'
  const fkOff = Boolean(plan && facts && d === 'mysql' && keysInside(plan, facts))
  const script = plan && d !== 'postgres' ? truncateScript(plan.run, d, { fkOff, tx: !inTx }) : undefined
  const sql = script ? script.stmts.join(';\n') : plan ? truncateSQL(plan.run, state.set.cascade) : ''
  const emptied = plan ? plan.run.length + plan.reached.length : state.set.names.length
  const go = () => (script ? onRun(sql, typed, undefined, script) : onRun(sql, typed, withoutCopy ? undefined : plan?.bytes))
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
            Your script is {n(state.set.statements)} TRUNCATE{state.set.cascade ? ' … CASCADE' : ''} statements and nothing else.{' '}
            {pg && <>Argus checks them together and runs them as <b>one TRUNCATE in one transaction</b>: every table is emptied, or none is.</>}
            {d === 'mssql' && (inTx
              ? <>Argus checks them together and asks once. They run inside <b>your open transaction</b>, so nothing is kept until you COMMIT.</>
              : <>Argus checks them together, asks once and runs them in <b>one transaction</b>: every table is emptied, or none is.</>)}
            {d === 'mysql' && <>Argus checks them together and asks once. {engine} commits each TRUNCATE as it runs, so <b>if one fails, the tables before it stay empty</b>.
              {fkOff && <> Foreign keys join some of them, so their checks are off for this session while they run, then put back as they were.</>}</>}
          </Text>
        </Box>
        {state.facts === undefined && <Group gap="xs" py="sm"><Loader size="sm" /><Text size={FS.body}>Looking at the tables and what points at them…</Text></Group>}
        {typeof state.facts === 'string' && (
          <Box {...box('rose')}><Text size={FS.meta} fw={600}>{engine} refused the look at these tables: {state.facts}</Text></Box>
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
            {plan.noRoom.length > 0 && (
              <Box {...box(needsApproval ? 'rose' : 'amber')} aria-label="No copy in Trash">
                <Text size={FS.meta}><b>Trash cannot keep a copy of this.</b> {plan.noRoom.join(' ')}</Text>
                {needsApproval
                  ? <Text size={FS.meta} fw={600} mt={6}>{db} waits for approval of its changes, so Trash always keeps a copy here. Empty the tables in smaller sets.</Text>
                  : <Checkbox mt={8} size="xs" checked={noCopy} onChange={(e) => { setNoCopy(e.currentTarget.checked); setTyped('') }}
                      label={<><b>Continue without a copy.</b> Argus takes a fresh backup first. Nothing goes to Trash, so only that backup can bring these tables back.</>} />}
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
                  ...(pg ? [{ value: 'cascade', label: `By CASCADE ${n(plan.reached.length)}` }] : []),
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
              <Text size={FS.micro} c="dimmed" mt={4}>Biggest first. Rows are {engine}'s estimate.</Text>
            </Box>
            {!pg ? (
              <Box {...box('rose')} aria-label="Cannot be undone">
                <Group gap={6} wrap="nowrap" align="flex-start"><IconAlertTriangle size={14} style={{ flexShrink: 0, marginTop: 2 }} />
                  <Text size={FS.meta}><b>Nothing goes to Trash.</b> Argus keeps copies of Postgres tables only, so once these are emptied only a backup brings their rows back, and restoring it puts back the whole database as it was then.</Text>
                </Group>
              </Box>
            ) : withoutCopy ? (
              <Box {...box('rose')} aria-label="Cannot be undone">
                <Group gap={6} wrap="nowrap" align="flex-start"><IconAlertTriangle size={14} style={{ flexShrink: 0, marginTop: 2 }} />
                  <Text size={FS.meta}><b>This cannot be undone from Argus.</b> Nothing goes to Trash. To get these rows back you restore the backup, which puts back the whole database as it was then.</Text>
                </Group>
              </Box>
            ) : plan.noRoom.length === 0 && (
              <Group gap={8} wrap="nowrap" align="flex-start">
                <IconTrash size={16} style={{ flexShrink: 0, marginTop: 2 }} />
                <Text size={FS.meta}>A copy of every table goes to Trash for 7 days, kept together, and <b>Put all back</b> there restores them in one go. If the database server's disk has no room for it, Argus asks before going on without one.</Text>
              </Group>
            )}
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
        {plan && !ready && plan.blocked.length === 0 && plan.settle.length === 0 && plan.noRoom.length > 0 && !needsApproval && (
          <Group gap={6}><IconAlertTriangle size={14} color="var(--mantine-color-amber-6)" /><Text size={FS.meta} c="dimmed">Choose to continue without a copy, or go back to the editor.</Text></Group>
        )}
        {plan && !ready && plan.blocked.length === 0 && plan.settle.length > 0 && (
          <Group gap={6}><IconAlertTriangle size={14} color="var(--mantine-color-amber-6)" /><Text size={FS.meta} c="dimmed">Settle the tables above first.</Text></Group>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>Back to the editor</Button>
          {withoutCopy && !(databaseId && canBackup)
            ? <Group gap="xs" wrap="nowrap"><Text size={FS.micro} c="dimmed" maw={230} ta="right">Without a copy needs a fresh backup first, which only an owner or DBA can take.</Text>
                <Button color="rose" disabled>{verb}</Button></Group>
            : databaseId && canBackup && ready
              ? <BackupFirst databaseId={databaseId} label={withoutCopy ? `${verb} without a copy` : verb} disabled={!phraseOK} what={sql} onGo={go}
                  {...(withoutCopy ? { freshMs: NO_COPY_BACKUP_MS, required: true } : {})} />
              : <Button color="rose" disabled={!phraseOK} onClick={go}>{verb}</Button>}
        </Group>
      </Stack>
    </Modal>
  )
}

/** The trash's refusal to keep a copy it has no room for (tunnel.GuardNoRoom). */
export const NO_ROOM = 'AR009'

export interface NoRoomState {
  tab: string
  sql: string
  /** What the agent said: how much the copy needs and how much is free. */
  why: string
  /** The phrase the person typed; continuing sends it with NO_COPY after it. */
  confirm: string
  /** Inside a script, which waits on the answer. */
  script: boolean
}

/**
 * Trash had no room for a TRUNCATE's copy, and nothing was emptied. The
 * person continues without a copy (after a fresh backup) or stops.
 */
export function NoRoomDialog({ state, label, needsApproval, databaseId, canBackup, onContinue, onStop }: {
  state: NoRoomState | null
  label: string
  needsApproval?: boolean
  databaseId?: string
  canBackup?: boolean
  onContinue: () => void
  onStop: () => void
}) {
  if (!state) return null
  const labelColor = { production: 'rose', staging: 'amber', development: 'teal' }[label] ?? 'slate'
  const tone = (t: 'rose' | 'amber') => ({ p: 'sm', style: { borderRadius: 8, background: `var(--mantine-color-${t}-light)`, color: `var(--mantine-color-${t}-light-color)` } })
  return (
    <Modal opened onClose={onStop} size={560}
      title={<Group gap={8}><Text fw={650}>No room for a copy in Trash</Text><Badge variant="light" color={labelColor} radius="sm">{label}</Badge></Group>}>
      <Stack gap="sm">
        <Box {...tone('amber')}><Text size={FS.meta}>{state.why.replace(/\.?$/, '.')}</Text></Box>
        {needsApproval
          ? <Box {...tone('rose')}><Text size={FS.meta} fw={600}>This database waits for approval of its changes, so Trash always keeps a copy here. Free some space on the database server, or empty the tables in smaller sets.</Text></Box>
          : (
            <Box {...tone('rose')} aria-label="Cannot be undone">
              <Group gap={6} wrap="nowrap" align="flex-start"><IconAlertTriangle size={14} style={{ flexShrink: 0, marginTop: 2 }} />
                <Text size={FS.meta}><b>Continue without a copy, or stop.</b> Without a copy nothing goes to Trash and <b>this cannot be undone from Argus</b>. Argus takes a fresh backup first; restoring it puts back the whole database as it was then.</Text>
              </Group>
            </Box>
          )}
        <Text size={FS.micro} c="dimmed" ff="monospace" lineClamp={2}>{state.sql}</Text>
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onStop} data-autofocus>Stop</Button>
          {!needsApproval && (databaseId && canBackup
            ? <BackupFirst databaseId={databaseId} label="Continue without a copy" disabled={false} what={state.sql} onGo={onContinue} freshMs={NO_COPY_BACKUP_MS} required />
            : <Group gap="xs" wrap="nowrap"><Text size={FS.micro} c="dimmed" maw={230} ta="right">Continuing needs a fresh backup first, which only an owner or DBA can take.</Text>
                <Button color="rose" disabled>Continue without a copy</Button></Group>)}
        </Group>
      </Stack>
    </Modal>
  )
}
