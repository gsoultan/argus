import { useState } from 'react'
import { Badge, Box, Button, Group, Loader, ScrollArea, Switch, Table, Text, Tooltip } from '@mantine/core'
import { FS, INK } from '~/theme'
import { SummaryTiles } from '~/components/DatabaseShell'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { ConfirmOp, RefreshButton, stickyHead, useRead, type Pending } from '~/components/DatabaseMSSQLDBA'
import { endWords, headBlockers, idleInTransaction, running, secs, summarize, type MySQLActivity, type MySQLThread } from '~/lib/mysqlActivity'

/*
Activity & locks for MySQL and MariaDB. The person's argus- user sees only
its own threads, so the agent reads the processlist, InnoDB's transactions
and its lock waits as the server's administrator (mysql.activity), and ends
a thread the same way (mysql.kill), each change opening a confirmation with
the agent's own statement and recorded in the session. Only threads in this
database, and those blocking one in it, are listed or can be stopped: DBA
only, like the Performance panel.
*/

const mono = { fontFamily: 'var(--font-mono)' }

export function MySQLActivityPanel({ admin, level, narrow, onBack, onAskForAccess }: AdminPanelProps) {
  const dba = level === 'dba'
  if (!dba) {
    return (
      <PanelFrame title="Activity & locks" narrow={narrow} onBack={onBack}
        blurb="Every connection to this database, who waits on whose lock, and the statement each one runs.">
        <NeedsDBA level={level} what="Other people’s connections and their statements" account="administrator account" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }
  return <Activity admin={admin} narrow={narrow} onBack={onBack} />
}

function Activity({ admin, narrow, onBack }: Pick<AdminPanelProps, 'admin' | 'narrow' | 'onBack'>) {
  const [auto, setAuto] = useState(true)
  const { data, failure, busy, asOf, refresh } = useRead<MySQLActivity>(admin, { kind: 'mysql.activity' }, auto ? 10_000 : undefined)
  const [pending, setPending] = useState<Pending | null>(null)
  const rows = data?.threads ?? []
  const heads = headBlockers(rows)
  const sum = data ? summarize(data) : null
  const stop = (r: MySQLThread, query: boolean) => setPending(query
    ? {
        op: { kind: 'mysql.kill', myKill: { thread: r.id, query: true } }, title: `Stop thread ${r.id}’s statement`, verb: 'Stop statement',
        done: `Thread ${r.id}’s statement stopped`,
        words: `${r.user}’s running statement stops with an error. The connection stays, and so does any transaction it has open.`,
      }
    : {
        op: { kind: 'mysql.kill', myKill: { thread: r.id } }, title: `End thread ${r.id}`, verb: 'End connection', danger: true,
        done: `Thread ${r.id} ended`, words: endWords(r),
      })

  return (
    <PanelFrame title="Activity & locks" narrow={narrow} onBack={onBack}
      blurb="Every connection to this database, who waits on whose lock, and the statement each one runs. A connection elsewhere that blocks one here is listed too. Stop ends a statement; End closes the connection."
      right={(
        <Group gap="xs" wrap="nowrap">
          <Switch size="xs" label={narrow ? '' : 'Every 10 s'} checked={auto} onChange={(e) => setAuto(e.currentTarget.checked)} aria-label="Refresh automatically" />
          <RefreshButton busy={busy} onClick={() => void refresh()} />
        </Group>
      )}>
      {sum && (
        <Box px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
          <SummaryTiles narrow={narrow} tiles={[
            { label: 'Connections', value: String(sum.threads), note: 'here now' },
            { label: 'Running', value: String(sum.running), note: 'a statement' },
            { label: 'Idle in transaction', value: String(sum.idleInTransaction), note: sum.idleInTransaction ? 'holding locks open' : undefined, tone: sum.idleInTransaction ? 'pending' : undefined },
            {
              label: 'Waiting on a lock', value: String(sum.blocked), tone: sum.blocked ? 'denied' : undefined,
              note: sum.blocked ? `longest ${secs(sum.longestWaitS)}${data?.lockWaitTimeout ? ` of ${secs(data.lockWaitTimeout)}` : ''}` : undefined,
            },
          ]} />
          <Group justify="space-between" mt={6} gap="xs">
            <Text size={FS.micro} c="dimmed">{data?.missing?.length ? `Not read: ${data.missing.join('; ')}` : ''}</Text>
            {asOf && <Text size={FS.micro} c="dimmed">as of {asOf.toLocaleTimeString()}</Text>}
          </Group>
        </Box>
      )}
      {failure ? <Box p="md"><AdminRefused error={failure} who="The agent" /></Box> : !data ? <Loader size={16} m="md" /> : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          <Table verticalSpacing={4} fz={12} style={mono} striped highlightOnHover>
            <Table.Thead style={stickyHead}>
              <Table.Tr>
                <Table.Th>Thread</Table.Th><Table.Th>User</Table.Th>{!narrow && <Table.Th>From</Table.Th>}
                <Table.Th>State</Table.Th><Table.Th>For</Table.Th>{!narrow && <Table.Th>Transaction</Table.Th>}
                <Table.Th>Blocked by</Table.Th><Table.Th>Statement</Table.Th><Table.Th></Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.map((r) => {
                const blocked = Boolean(r.blockedBy?.length)
                const idleTx = idleInTransaction(r)
                return (
                  <Table.Tr key={r.id} style={{ background: blocked ? 'var(--mantine-color-rose-light)' : undefined }}>
                    <Table.Td style={{ whiteSpace: 'nowrap' }}>
                      {r.id}
                      {heads.has(r.id) && <Badge size="xs" color="rose" variant="filled" ml={4}>head blocker</Badge>}
                      {r.yours && <Badge size="xs" variant="light" ml={4}>you</Badge>}
                      {r.elsewhere && <Badge size="xs" variant="outline" color="slate" ml={4}>{r.db ? r.db : 'no database'}</Badge>}
                    </Table.Td>
                    <Table.Td>{r.user}</Table.Td>
                    {!narrow && <Table.Td style={{ maxWidth: 160, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={r.host}>{r.host}</Table.Td>}
                    <Table.Td style={{ whiteSpace: 'nowrap', color: idleTx ? INK.pending : undefined }} title={r.state}>
                      {running(r) ? (r.state || r.command) : idleTx ? 'idle in transaction' : r.command.toLowerCase()}
                    </Table.Td>
                    <Table.Td style={{ whiteSpace: 'nowrap' }}>{secs(r.timeS)}</Table.Td>
                    {!narrow && <Table.Td style={{ whiteSpace: 'nowrap' }}>{r.trxS ? `${secs(r.trxS)}${r.trxRows ? ` · ${r.trxRows.toLocaleString()} rows locked` : ''}` : ''}</Table.Td>}
                    <Table.Td style={{ whiteSpace: 'nowrap', fontWeight: blocked ? 600 : undefined }}>{r.blockedBy?.join(', ')}</Table.Td>
                    <Table.Td style={{ maxWidth: narrow ? 160 : 460, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={r.info}>{r.info}</Table.Td>
                    <Table.Td>
                      {!r.yours && (
                        <Group gap={4} wrap="nowrap">
                          <Tooltip label="Stop its statement; the connection and its transaction stay" withArrow>
                            <Button size="compact-xs" variant="default" disabled={!running(r)} onClick={() => stop(r, true)}>Stop</Button>
                          </Tooltip>
                          <Button size="compact-xs" variant="light" color="rose" onClick={() => stop(r, false)}>End</Button>
                        </Group>
                      )}
                    </Table.Td>
                  </Table.Tr>
                )
              })}
            </Table.Tbody>
          </Table>
          {rows.length === 0 && <Text size={FS.meta} c="dimmed" p="md">Nobody else is connected to this database.</Text>}
        </ScrollArea>
      )}
      <ConfirmOp admin={admin} pending={pending} who="MySQL" account="the server’s administrator"
        onClose={() => setPending(null)} onDone={() => { setPending(null); void refresh() }} />
    </PanelFrame>
  )
}
