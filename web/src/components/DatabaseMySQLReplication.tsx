import { useState } from 'react'
import { Alert, Badge, Box, Button, Code, Group, Loader, ScrollArea, Switch, Table, Text } from '@mantine/core'
import { FS } from '~/theme'
import { SummaryTiles } from '~/components/DatabaseShell'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { ConfirmOp, RefreshButton, stickyHead, useRead, type Pending } from '~/components/DatabaseMSSQLDBA'
import { secs } from '~/lib/mysqlActivity'

/*
Replication for MySQL and MariaDB: this server's binary log and the replicas
reading it, and, when it is a replica, each source it replicates from with
its threads, lag and last error. Replication is the server's, so this is DBA
only; the agent reads it as the administrator (mysql.replication) and starts
or stops a channel's threads (mysql.repl.start, mysql.repl.stop), which
keeps its place. Nothing here changes a source or skips a transaction.
*/

export interface MySQLSource {
  channel: string
  host: string
  port?: number
  user?: string
  ioRunning: string
  sqlRunning: string
  lagS?: number
  delayS?: number
  ioError?: string
  sqlError?: string
  sqlErrno?: number
  ioState?: string
  sqlState?: string
  sourceFile?: string
  readPos?: number
  execFile?: string
  execPos?: number
  autoPosition?: boolean
  retrieved?: string
  executed?: string
}

export interface MySQLReplicationReading {
  flavor: 'mysql' | 'mariadb'
  version?: string
  legacy?: boolean
  serverId: number
  binaryLog: boolean
  format?: string
  file?: string
  position?: number
  gtidMode?: string
  gtidExecuted?: string
  replicas: { thread: number; user?: string; host?: string; timeS: number; state?: string; gtid?: boolean }[]
  sources: MySQLSource[]
  missing?: string[]
}

/** How a channel is doing, in one word and a colour. */
export function channelHealth(s: MySQLSource): { word: string; color: string } {
  if (s.sqlError || s.ioError) return { word: 'failing', color: 'rose' }
  if (s.ioRunning === 'No' && s.sqlRunning === 'No') return { word: 'stopped', color: 'slate' }
  if (s.ioRunning !== 'Yes' || s.sqlRunning !== 'Yes') return { word: s.ioRunning === 'Connecting' ? 'connecting' : 'partly stopped', color: 'amber' }
  if ((s.lagS ?? 0) > 60 + (s.delayS ?? 0)) return { word: 'behind', color: 'amber' }
  return { word: 'running', color: 'teal' }
}

const channelName = (s: MySQLSource) => s.channel || 'default'
const where = (s: MySQLSource) => `${s.host}${s.port ? `:${s.port}` : ''}`

export function MySQLReplicationPanel({ admin, level, narrow, onBack, onAskForAccess }: AdminPanelProps) {
  if (level !== 'dba') {
    return (
      <PanelFrame title="Replication" narrow={narrow} onBack={onBack} blurb="This server’s binary log, the replicas reading it, and what it replicates from.">
        <NeedsDBA level={level} what="The server’s replication" account="administrator account" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }
  return <Replication admin={admin} narrow={narrow} onBack={onBack} />
}

function Replication({ admin, narrow, onBack }: Pick<AdminPanelProps, 'admin' | 'narrow' | 'onBack'>) {
  const [auto, setAuto] = useState(true)
  const { data, failure, busy, asOf, refresh } = useRead<MySQLReplicationReading>(admin, { kind: 'mysql.replication' }, auto ? 15_000 : undefined)
  const [pending, setPending] = useState<Pending | null>(null)
  const who = data?.flavor === 'mariadb' ? 'MariaDB' : 'MySQL'
  const act = (s: MySQLSource, start: boolean) => data && setPending({
    op: { kind: start ? 'mysql.repl.start' : 'mysql.repl.stop', myRepl: { channel: s.channel, flavor: data.flavor, legacy: data.legacy || undefined } },
    title: `${start ? 'Start' : 'Stop'} replication from ${where(s)}`,
    verb: start ? 'Start' : 'Stop', danger: !start,
    done: start ? `Replication from ${where(s)} started` : `Replication from ${where(s)} stopped`,
    words: start
      ? 'The replica connects to its source again and applies what it missed, from where it stopped.'
      : 'The replica stops reading and applying. It keeps its place and catches up when started again; until then it falls behind, and anything reading from it sees older data.',
  })
  const failing = data?.sources.filter((s) => channelHealth(s).word === 'failing').length ?? 0
  const maxLag = Math.max(0, ...(data?.sources.map((s) => s.lagS ?? 0) ?? []))

  return (
    <PanelFrame title="Replication" narrow={narrow} onBack={onBack}
      blurb="This server’s binary log and the replicas reading it, and what it replicates from. Replication is the whole server’s, not only this database’s."
      right={(
        <Group gap="xs" wrap="nowrap">
          <Switch size="xs" label={narrow ? '' : 'Every 15 s'} checked={auto} onChange={(e) => setAuto(e.currentTarget.checked)} aria-label="Refresh automatically" />
          <RefreshButton busy={busy} onClick={() => void refresh()} />
        </Group>
      )}>
      {failure ? <Box p="md"><AdminRefused error={failure} who="The agent" /></Box> : !data ? <Loader size={16} m="md" /> : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          <Box px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
            <SummaryTiles narrow={narrow} tiles={[
              { label: 'Binary log', value: data.binaryLog ? 'on' : 'off', note: data.binaryLog ? data.format : 'nothing can replicate from here', tone: data.binaryLog ? undefined : 'pending' },
              { label: 'Replicas reading', value: String(data.replicas.length) },
              { label: 'Replicating from', value: String(data.sources.length), note: failing ? `${failing} failing` : undefined, tone: failing ? 'denied' : undefined },
              { label: 'Behind', value: data.sources.length ? secs(maxLag) || '0 s' : '—', tone: maxLag > 60 ? 'pending' : undefined },
            ]} />
            <Group justify="space-between" mt={6} gap="xs">
              <Text size={FS.micro} c="dimmed">{who} {data.version} · server id {data.serverId}{data.missing?.length ? ` · not read: ${data.missing.join('; ')}` : ''}</Text>
              {asOf && <Text size={FS.micro} c="dimmed">as of {asOf.toLocaleTimeString()}</Text>}
            </Group>
          </Box>

          {data.sources.map((s) => {
            const h = channelHealth(s)
            return (
              <Box key={s.channel} px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
                <Group justify="space-between" wrap="nowrap">
                  <Group gap="xs">
                    <Text size={FS.body} fw={600}>From {where(s)}</Text>
                    <Badge size="xs" variant="light" color={h.color}>{h.word}</Badge>
                    {(data.sources.length > 1 || s.channel) && <Text size={FS.micro} c="dimmed">channel {channelName(s)}</Text>}
                  </Group>
                  <Group gap={4} wrap="nowrap">
                    {(s.ioRunning !== 'Yes' || s.sqlRunning !== 'Yes') && <Button size="compact-xs" onClick={() => act(s, true)}>Start</Button>}
                    {(s.ioRunning !== 'No' || s.sqlRunning !== 'No') && <Button size="compact-xs" variant="light" color="rose" onClick={() => act(s, false)}>Stop</Button>}
                  </Group>
                </Group>
                <Text size={FS.meta} mt={4}>
                  Receiving: <b>{s.ioRunning}</b>{s.ioState ? ` (${s.ioState})` : ''} · Applying: <b>{s.sqlRunning}</b>
                  {s.lagS !== undefined ? ` · ${s.lagS ? `${secs(s.lagS)} behind` : 'up to date'}` : ''}{s.delayS ? ` · delayed by ${secs(s.delayS)} on purpose` : ''}
                </Text>
                {s.ioError && <Alert mt={6} color="rose" variant="light" p="xs" title="Receiving failed"><Text size={FS.meta}>{s.ioError}</Text></Alert>}
                {s.sqlError && (
                  <Alert mt={6} color="rose" variant="light" p="xs" title={`Applying failed${s.sqlErrno ? ` (error ${s.sqlErrno})` : ''}`}>
                    <Text size={FS.meta}>{s.sqlError}</Text>
                    <Text size={FS.micro} c="dimmed" mt={4}>The replica stops at the statement that failed. Fix what it needed on the replica, then Start; skipping it would leave the replica different from its source.</Text>
                  </Alert>
                )}
                <Text size={FS.micro} c="dimmed" ff="monospace" mt={6} style={{ wordBreak: 'break-word' }}>
                  {s.autoPosition ? 'follows GTIDs' : 'follows file and position'} · read to {s.sourceFile}:{s.readPos} · applied to {s.execFile}:{s.execPos}{s.user ? ` · as ${s.user}` : ''}
                </Text>
              </Box>
            )
          })}

          <Box px="md" py="sm">
            <Text size={FS.meta} fw={600}>This server’s binary log</Text>
            {data.binaryLog ? (
              <Text size={FS.meta} mt={2}>Writing <Code>{data.file}:{data.position}</Code>{data.gtidMode ? ` · GTID mode ${data.gtidMode}` : ''}</Text>
            ) : <Text size={FS.meta} c="dimmed" mt={2}>The binary log is off (log_bin), so no replica can read from this server.</Text>}
            {data.gtidExecuted && <Text size={FS.micro} c="dimmed" ff="monospace" mt={2} style={{ wordBreak: 'break-all' }}>{data.gtidExecuted}</Text>}
            {data.replicas.length === 0 ? <Text size={FS.meta} c="dimmed" mt="xs">No replica is reading it now.</Text> : (
              <Table mt="xs" verticalSpacing={4} fz={12} striped>
                <Table.Thead style={stickyHead}>
                  <Table.Tr><Table.Th>Thread</Table.Th><Table.Th>Replica</Table.Th>{!narrow && <Table.Th>As</Table.Th>}<Table.Th>For</Table.Th>{!narrow && <Table.Th>State</Table.Th>}</Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {data.replicas.map((r) => (
                    <Table.Tr key={r.thread}>
                      <Table.Td>{r.thread}</Table.Td>
                      <Table.Td ff="monospace">{r.host?.replace(/:\d+$/, '')}{r.gtid && <Badge size="xs" variant="outline" ml={4}>GTID</Badge>}</Table.Td>
                      {!narrow && <Table.Td ff="monospace">{r.user}</Table.Td>}
                      <Table.Td>{secs(r.timeS)}</Table.Td>
                      {!narrow && <Table.Td><Text size={FS.micro} c="dimmed">{r.state}</Text></Table.Td>}
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            )}
          </Box>
        </ScrollArea>
      )}
      <ConfirmOp admin={admin} pending={pending} who={who} account="the server’s administrator"
        onClose={() => setPending(null)} onDone={() => { setPending(null); void refresh() }} />
    </PanelFrame>
  )
}
