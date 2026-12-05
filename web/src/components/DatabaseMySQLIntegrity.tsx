import { useState } from 'react'
import { Alert, Badge, Box, Button, Checkbox, Code, Group, Loader, ScrollArea, Switch, Table, Text } from '@mantine/core'
import { FS, INK } from '~/theme'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { ConfirmOp, RefreshButton, stickyHead, useRead, type Pending } from '~/components/DatabaseMSSQLDBA'
import { bytes } from '~/lib/pgPerformance'

/*
Integrity and Events for MySQL and MariaDB, both DBA only and both read as
the server's administrator by the agent (see internal/agent/mysql_integrity.go).

Integrity lists this schema's tables and runs CHECK TABLE on the ones
picked (mysql.check), showing what the server answered for each. Nothing
here repairs: REPAIR TABLE does not apply to InnoDB, and a damaged InnoDB
table is put right from a backup.

Events lists this schema's scheduled events and whether the event scheduler
runs them at all, and turns one on or off (mysql.event.enable). Its body and
schedule are changed in the editor, where ALTER EVENT is typed.
*/

export interface MySQLTableHealth {
  name: string
  engine?: string
  rows: number
  bytes: number
  kind: 'table' | 'view'
  checked?: string
  updated?: string
}

export interface MySQLIntegrityReading {
  tables: MySQLTableHealth[]
  innodbChecksums?: string
  version?: string
}

export interface MySQLCheckRow { table: string; msgType: string; text: string }
export interface MySQLCheckResult { sql: string; rows: MySQLCheckRow[]; ms: number }

export interface MySQLEvent {
  name: string
  definer?: string
  status: string
  schedule: string
  starts?: string
  ends?: string
  lastRun?: string
  onCompletion?: string
  body?: string
  comment?: string
}

export interface MySQLEventsReading { scheduler: string; events: MySQLEvent[] }

/** The most CHECK TABLE takes at once, as tunnel.MySQLCheckMax. */
export const CHECK_MAX = 100

const isMaria = (version?: string) => /mariadb/i.test(version ?? '')
const stamp = (s?: string) => (s ? s.replace('T', ' ') : '—')

/** A table's last word from CHECK TABLE: fine, or what was wrong. */
export function checkVerdict(rows: MySQLCheckRow[], table: string): { word: string; color: string } {
  const mine = rows.filter((r) => r.table === table)
  if (mine.some((r) => r.msgType === 'error')) return { word: 'damaged', color: 'rose' }
  const last = mine.at(-1)
  if (last && last.msgType === 'status' && /^(ok|table is already up to date)$/i.test(last.text)) {
    return mine.some((r) => r.msgType === 'warning') ? { word: 'ok, with warnings', color: 'amber' } : { word: 'ok', color: 'teal' }
  }
  if (last && /doesn.t support check/i.test(last.text)) return { word: 'not checkable', color: 'slate' }
  return { word: last?.text || 'no answer', color: 'amber' }
}

export function MySQLIntegrityPanel({ admin, level, narrow, onBack, onAskForAccess }: AdminPanelProps) {
  if (level !== 'dba') {
    return (
      <PanelFrame title="Integrity" narrow={narrow} onBack={onBack} blurb="Checking this database’s tables for damage with CHECK TABLE.">
        <NeedsDBA level={level} what="Checking tables" account="administrator account" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }
  return <Integrity admin={admin} narrow={narrow} onBack={onBack} />
}

function Integrity({ admin, narrow, onBack }: Pick<AdminPanelProps, 'admin' | 'narrow' | 'onBack'>) {
  const { data, failure, busy, refresh } = useRead<MySQLIntegrityReading>(admin, { kind: 'mysql.integrity' })
  const [picked, setPicked] = useState<string[]>([])
  const [quick, setQuick] = useState(false)
  const [pending, setPending] = useState<Pending | null>(null)
  const [result, setResult] = useState<MySQLCheckResult | null>(null)
  const who = isMaria(data?.version) ? 'MariaDB' : 'MySQL'
  const tables = data?.tables.filter((t) => t.kind === 'table') ?? []
  const toggle = (name: string, on: boolean) => setPicked((p) => (on ? [...p, name] : p.filter((n) => n !== name)))
  const allOn = tables.length > 0 && tables.every((t) => picked.includes(t.name))
  const big = tables.filter((t) => picked.includes(t.name)).reduce((n, t) => n + t.bytes, 0)

  const check = () => setPending({
    op: { kind: 'mysql.check', myCheck: { tables: picked, quick: quick || undefined } },
    title: picked.length === 1 ? `Check ${picked[0]}` : `Check ${picked.length} tables`,
    verb: 'Check', done: 'Checked',
    words: `CHECK TABLE reads ${picked.length === 1 ? 'the table' : 'each table'} and its indexes${quick ? ', skipping the row-by-row scan of InnoDB’s indexes' : ''}. `
      + `Writes to a table wait while it is checked, and on a large table other sessions can be held up${big > 1 << 30 ? ` (${bytes(big)} here)` : ''}, so run it when the server is quiet. `
      + `If it reaches a damaged InnoDB page, ${who} stops the server rather than serve bad data; it starts again with InnoDB recovery.`,
  })

  return (
    <PanelFrame title="Integrity" narrow={narrow} onBack={onBack} right={<RefreshButton busy={busy} onClick={() => void refresh()} />}
      blurb="Whether this database’s tables are damaged: CHECK TABLE on the tables you pick, and what the server answered for each.">
      {failure ? <Box p="md"><AdminRefused error={failure} who="The agent" /></Box> : !data ? <Loader size={16} m="md" /> : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          <Box px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
            <Group gap="sm" align="center" wrap="wrap">
              <Button size="xs" onClick={check} disabled={picked.length === 0 || picked.length > CHECK_MAX}>
                {picked.length ? `Check ${picked.length} table${picked.length === 1 ? '' : 's'}…` : 'Check…'}
              </Button>
              <Switch size="xs" label="Quick (InnoDB: skip the index scan)" checked={quick} onChange={(e) => setQuick(e.currentTarget.checked)} />
              {picked.length > CHECK_MAX && <Text size={FS.micro} c={INK.pending}>At most {CHECK_MAX} at once.</Text>}
            </Group>
            <Text size={FS.micro} c="dimmed" mt={6}>
              {who} {data.version}{data.innodbChecksums ? ` · InnoDB page checksums: ${data.innodbChecksums}` : ''}
            </Text>
          </Box>

          {result && (
            <Box px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
              <Group justify="space-between">
                <Text size={FS.body} fw={600}>What the check found</Text>
                <Button size="compact-xs" variant="subtle" onClick={() => setResult(null)}>Hide</Button>
              </Group>
              <Code block mt={4} fz={11} style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{result.sql}</Code>
              <Table verticalSpacing={3} fz={12} mt={6}>
                <Table.Thead><Table.Tr><Table.Th>Table</Table.Th><Table.Th>Kind</Table.Th><Table.Th>Message</Table.Th></Table.Tr></Table.Thead>
                <Table.Tbody>
                  {result.rows.map((r, i) => (
                    <Table.Tr key={i} style={{ color: r.msgType === 'error' ? INK.denied : r.msgType === 'warning' ? INK.pending : undefined }}>
                      <Table.Td ff="monospace">{r.table}</Table.Td><Table.Td>{r.msgType}</Table.Td><Table.Td>{r.text}</Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
              {result.rows.some((r) => r.msgType === 'error') && (
                <Alert mt="sm" color="rose" variant="light" p="xs" title="A table is damaged">
                  <Text size={FS.meta}>Put it back from a backup (Backups), or dump it and load it into a new table. REPAIR TABLE does not apply to InnoDB, and Argus does not offer it.</Text>
                </Alert>
              )}
            </Box>
          )}

          {tables.length === 0 ? <Text size={FS.meta} c="dimmed" p="md">This database has no tables.</Text> : (
            <Table verticalSpacing={4} fz={12} striped>
              <Table.Thead style={stickyHead}>
                <Table.Tr>
                  <Table.Th w={32}><Checkbox size="xs" aria-label="Pick every table" checked={allOn} indeterminate={picked.length > 0 && !allOn}
                    onChange={(e) => setPicked(e.currentTarget.checked ? tables.map((t) => t.name) : [])} /></Table.Th>
                  <Table.Th>Table</Table.Th>
                  {!narrow && <Table.Th>Engine</Table.Th>}
                  <Table.Th>Size</Table.Th>
                  {!narrow && <Table.Th>Rows (about)</Table.Th>}
                  <Table.Th>{result ? 'Found' : 'Last checked'}</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {tables.map((t) => {
                  const v = result?.rows.some((r) => r.table === t.name) ? checkVerdict(result.rows, t.name) : null
                  return (
                    <Table.Tr key={t.name}>
                      <Table.Td><Checkbox size="xs" aria-label={`Pick ${t.name}`} checked={picked.includes(t.name)} onChange={(e) => toggle(t.name, e.currentTarget.checked)} /></Table.Td>
                      <Table.Td ff="monospace">{t.name}</Table.Td>
                      {!narrow && <Table.Td>{t.engine}</Table.Td>}
                      <Table.Td>{bytes(t.bytes)}</Table.Td>
                      {!narrow && <Table.Td>{t.rows.toLocaleString()}</Table.Td>}
                      <Table.Td>{v ? <Badge size="xs" variant="light" color={v.color}>{v.word}</Badge> : <Text size={FS.micro} c="dimmed">{t.checked ? stamp(t.checked) : 'not recorded'}</Text>}</Table.Td>
                    </Table.Tr>
                  )
                })}
              </Table.Tbody>
            </Table>
          )}
          <Text size={FS.micro} c="dimmed" p="md">InnoDB does not record when a table was last checked; MyISAM and Aria do. Views are not listed: CHECK TABLE on a view only checks that what it names still exists.</Text>
        </ScrollArea>
      )}
      <ConfirmOp admin={admin} pending={pending} who={who} account="the server’s administrator"
        onResult={(d) => setResult(d as MySQLCheckResult)}
        onClose={() => setPending(null)} onDone={() => { setPending(null); void refresh() }} />
    </PanelFrame>
  )
}

export function MySQLEventsPanel({ admin, level, narrow, onBack, onAskForAccess }: AdminPanelProps) {
  if (level !== 'dba') {
    return (
      <PanelFrame title="Events" narrow={narrow} onBack={onBack} blurb="This database’s scheduled events, and whether the event scheduler runs them.">
        <NeedsDBA level={level} what="The server’s scheduled events" account="administrator account" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }
  return <Events admin={admin} narrow={narrow} onBack={onBack} />
}

const STATUS: Record<string, { word: string; color: string }> = {
  ENABLED: { word: 'on', color: 'teal' },
  DISABLED: { word: 'off', color: 'slate' },
  SLAVESIDE_DISABLED: { word: 'off on this replica', color: 'slate' },
}

function Events({ admin, narrow, onBack }: Pick<AdminPanelProps, 'admin' | 'narrow' | 'onBack'>) {
  const { data, failure, busy, refresh } = useRead<MySQLEventsReading>(admin, { kind: 'mysql.events' })
  const [pending, setPending] = useState<Pending | null>(null)
  const [open, setOpen] = useState<string | null>(null)
  const set = (e: MySQLEvent, enabled: boolean) => setPending({
    op: { kind: 'mysql.event.enable', myEvent: { event: e.name, enabled } },
    title: `${enabled ? 'Turn on' : 'Turn off'} ${e.name}`,
    verb: enabled ? 'Turn on' : 'Turn off', danger: !enabled,
    done: `${e.name} turned ${enabled ? 'on' : 'off'}`,
    words: enabled
      ? `The scheduler runs ${e.name} ${e.schedule} again from now. A run it missed while off is not made up.`
      : `${e.name} stops running until it is turned on again. Its definition and schedule are kept.`,
  })
  const schedulerOn = data?.scheduler.toUpperCase() === 'ON'

  return (
    <PanelFrame title="Events" narrow={narrow} onBack={onBack} right={<RefreshButton busy={busy} onClick={() => void refresh()} />}
      blurb="This database’s scheduled events: what each runs and when, and turning one on or off.">
      {failure ? <Box p="md"><AdminRefused error={failure} who="The agent" /></Box> : !data ? <Loader size={16} m="md" /> : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          {!schedulerOn && (
            <Alert m="md" mb={0} color="amber" variant="light" p="xs" title={`The event scheduler is ${data.scheduler.toLowerCase()}`}>
              <Text size={FS.meta}>No event runs, on or off, until event_scheduler is ON for the whole server{data.scheduler.toUpperCase() === 'DISABLED' ? '; DISABLED is set at start-up and takes a restart to change' : ''}.</Text>
            </Alert>
          )}
          {data.events.length === 0 ? <Text size={FS.meta} c="dimmed" p="md">This database has no events.</Text> : data.events.map((e) => {
            const st = STATUS[e.status] ?? { word: e.status.toLowerCase(), color: 'slate' }
            return (
              <Box key={e.name} px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
                <Group justify="space-between" wrap="nowrap">
                  <Group gap="xs">
                    <Text size={FS.body} fw={600} ff="monospace">{e.name}</Text>
                    <Badge size="xs" variant="light" color={st.color}>{st.word}</Badge>
                  </Group>
                  <Group gap={4} wrap="nowrap">
                    <Button size="compact-xs" variant="subtle" onClick={() => setOpen(open === e.name ? null : e.name)}>{open === e.name ? 'Hide' : 'Body'}</Button>
                    {e.status === 'ENABLED'
                      ? <Button size="compact-xs" variant="light" color="rose" onClick={() => set(e, false)}>Turn off</Button>
                      : <Button size="compact-xs" onClick={() => set(e, true)}>Turn on</Button>}
                  </Group>
                </Group>
                <Text size={FS.meta} mt={4}>
                  Runs {e.schedule.toLowerCase()}{e.starts ? `, from ${e.starts}` : ''}{e.ends ? ` until ${e.ends}` : ''} · last ran {stamp(e.lastRun)}
                  {e.onCompletion === 'NOT PRESERVE' ? ' · dropped when it ends' : ''}
                </Text>
                {!narrow && <Text size={FS.micro} c="dimmed" mt={2}>Runs as {e.definer}{e.comment ? ` · ${e.comment}` : ''}</Text>}
                {open === e.name && <Code block mt={6} fz={11} style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{e.body}</Code>}
              </Box>
            )
          })}
          <Text size={FS.micro} c="dimmed" p="md">To change what an event does or when, type ALTER EVENT in the editor. An event runs as its definer, with that account’s privileges.</Text>
        </ScrollArea>
      )}
      <ConfirmOp admin={admin} pending={pending} who="The server" account="the server’s administrator"
        onClose={() => setPending(null)} onDone={() => { setPending(null); void refresh() }} />
    </PanelFrame>
  )
}
