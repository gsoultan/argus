import { useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, CopyButton, Group, Loader, Modal, NumberInput, Paper, ScrollArea, Stack, Switch, Table, Text, Tooltip,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconRefresh, IconSettings } from '@tabler/icons-react'
import { SummaryTiles, type SummaryTile } from '~/components/DatabaseShell'
import { PanelFrame } from '~/components/DatabaseAdmin'
import { FixBadge, type CDCPanelProps } from '~/components/DatabaseCDC'
import { relTime } from '~/components/primitives'
import { databaseCDCQuery, useRefreshCDC, useSetCDCSettings } from '~/lib/cdcApi'
import { notifyError, notifyOk } from '~/lib/notify'
import { durationWords } from '~/lib/cdc'
import { FS } from '~/theme'
import { isMSCDC, type CDCMSProblem, type CDCMSReader, type CDCMSView, type CDCSettings, type Database, type MSCDCInstance, type MSCDCJob } from '~/types/domain'

/*
Change capture on SQL Server (plans/cdc-watch/design.md, PR 2): one
database's change data capture. Its two SQL Agent jobs, the programs that
read its change tables, each capture instance and the columns it misses,
and what Argus started by itself. The control plane reads it every 5
minutes (cdc_mssql.go) and, while "Fix what loses nothing" is on, starts a
stopped capture or cleanup job by itself, three times an hour at most. Every
other change is a statement a person runs through the database's approval.
*/

const minWords = (min: number) => durationWords(min * 60_000)

/** The statement that makes a second capture instance of a table, so it captures the columns added since. */
export function newInstanceSQL(inst: MSCDCInstance): string {
  const m = /^\[(.+)\]\.\[(.+)\]$/.exec(inst.source)
  const [schema, table] = m ? [m[1]!, m[2]!] : ['dbo', inst.source]
  const q = (s: string) => s.replace(/'/g, "''")
  return `EXEC sys.sp_cdc_enable_table @source_schema = N'${q(schema)}', @source_name = N'${q(table)}', @role_name = NULL, @capture_instance = N'${q(`${inst.name}_v2`)}';`
}

export function readerWho(r: { app?: string; host?: string; login?: string }): string {
  const app = r.app || 'A program'
  return r.host ? `${app} on ${r.host}` : app
}

/** Where a reader stands, against the cleanup job's retention. */
export function readerStatus(r: CDCMSReader, retentionMin: number, awayPct: number, now: number): { label: string; color: string } {
  if (r.here) return { label: 'Reading', color: 'teal' }
  const away = now - new Date(r.lastSeen).getTime()
  if (retentionMin > 0 && away >= retentionMin * 60_000) return { label: 'Changes lost', color: 'rose' }
  if (retentionMin > 0 && away >= retentionMin * 60_000 * awayPct / 100) return { label: `Away ${durationWords(away)}`, color: 'rose' }
  return { label: `Away ${durationWords(away)}`, color: 'amber' }
}

function jobWords(j: MSCDCJob | undefined): { value: string; tone?: SummaryTile['tone'] } {
  if (!j) return { value: '—' }
  if (!j.enabled) return { value: 'Off', tone: 'pending' }
  return j.running ? { value: 'Running' } : { value: 'Stopped', tone: 'denied' }
}

export function MSSQLCDCPanel({ database, level, narrow, onBack, onOpenSql, onAskForAccess }: CDCPanelProps) {
  const { data, isLoading, error } = useQuery(databaseCDCQuery(database.id))
  const v = isMSCDC(data) ? data : undefined
  const refresh = useRefreshCDC()
  const [settings, setSettings] = useState(false)
  const dba = level === 'dba'
  const readNow = async () => {
    try { await refresh.mutateAsync({ id: database.id }) } catch (err) { notifyError('Not read', err) }
  }
  return (
    <PanelFrame title="Change capture" narrow={narrow} onBack={onBack}
      blurb="Change data capture on this database: the capture and cleanup jobs, and the programs that read the change tables, such as Debezium. A reader that stays away longer than the retention loses changes; a stopped capture job keeps the log from being reused."
      right={(
        <Group gap="xs" wrap="nowrap">
          {v?.watchedAt && !narrow && <Text size={FS.micro} c="dimmed" style={{ whiteSpace: 'nowrap' }}>Watched every 5 min · as of {new Date(v.watchedAt).toLocaleTimeString()}</Text>}
          <Tooltip label={dba ? 'Read the database now' : 'Reading now needs DBA access'} withArrow>
            <ActionIcon variant="subtle" onClick={() => void readNow()} loading={refresh.isPending} disabled={!dba} aria-label="Read now"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
          {v && <Button size="xs" variant="default" leftSection={<IconSettings size={14} />} onClick={() => setSettings(true)}>Watch settings</Button>}
        </Group>
      )}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Box p="md">
          {error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
          {isLoading || !v ? (!error && <Loader size={16} />) : (
            <MSBody v={v} narrow={narrow} dba={dba} onOpenSql={onOpenSql} onReadNow={dba ? () => void readNow() : undefined}
              reading={refresh.isPending} onAskForAccess={onAskForAccess} />
          )}
        </Box>
      </ScrollArea>
      {v && settings && <MSSettingsModal v={v} database={database} onClose={() => setSettings(false)} />}
    </PanelFrame>
  )
}

function MSBody({ v, narrow, dba, onOpenSql, onReadNow, reading, onAskForAccess }: {
  v: CDCMSView; narrow: boolean; dba: boolean; onOpenSql?: (sql: string, name: string) => void
  onReadNow?: () => void; reading: boolean; onAskForAccess?: () => void
}) {
  const now = Date.now()
  const st = v.reading
  if (!v.watchedAt || !st) {
    return (
      <Box>
        <Text size={FS.body} fw={600}>Not read yet</Text>
        <Text size={FS.meta} c="dimmed" mt={4} maw={640}>
          Argus reads this database’s change data capture every 5 minutes through its agent.{v.watchError ? ` The last try failed: ${v.watchError}` : ''}
        </Text>
        {onReadNow ? <Button size="xs" mt="sm" variant="light" loading={reading} onClick={onReadNow}>Read now</Button>
          : onAskForAccess && <Button size="xs" mt="sm" variant="default" onClick={onAskForAccess}>Ask for DBA access to read it now</Button>}
      </Box>
    )
  }
  if (!st.enabled) {
    return (
      <Box>
        <Text size={FS.body} fw={600}>Change data capture is off for {v.database}</Text>
        <Text size={FS.meta} c="dimmed" mt={4} maw={640}>
          Nothing reads changes out of this database, so there is nothing to watch. Turning it on makes two SQL Agent jobs and a cdc schema; then each table is added on its own.
        </Text>
        <SqlButton sql="EXEC sys.sp_cdc_enable_db;" name="Change data capture" dba={dba} onOpenSql={onOpenSql} />
      </Box>
    )
  }
  const capture = st.jobs.find((j) => j.type === 'capture')
  const cleanup = st.jobs.find((j) => j.type === 'cleanup')
  const retention = cleanup?.retentionMin ?? 0
  const readers = v.readers ?? []
  const here = readers.filter((r) => r.here).length
  const cj = jobWords(capture)
  const critical = v.problems.some((p) => p.severity === 'critical')
  const tiles: SummaryTile[] = [
    { label: 'Capture job', value: cj.value, tone: cj.tone,
      note: capture?.running && st.latencyS >= 0 ? `${st.latencyS} s behind` : st.agentState === 'Stopped' ? 'Agent is stopped' : undefined },
    { label: 'Readers', value: String(readers.length), note: `${here} reading · ${readers.length - here} away` },
    { label: 'Changes kept', value: retention ? minWords(retention) : '—',
      note: cleanup?.lastOutcome ? `cleanup ${cleanup.lastOutcome}${cleanup.lastRunAt ? ` ${relTime(cleanup.lastRunAt)}` : ''}` : undefined,
      tone: cleanup?.lastOutcome === 'failed' ? 'pending' : undefined },
    { label: 'Problems', value: String(v.problems.length), tone: v.problems.length === 0 ? undefined : critical ? 'denied' : 'pending',
      note: st.logReuseWait === 'REPLICATION' && st.logUsedPct >= 50 ? `log ${Math.round(st.logUsedPct)}% full, waits for capture` : undefined },
  ]
  const instances = st.instances
  const restarts = (v.restarts ?? []).slice(0, 10)
  return (
    <Stack gap="sm">
      <SummaryTiles tiles={tiles} narrow={narrow} />
      {v.watchError && (
        <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>The last reading failed, so this is from {relTime(v.watchedAt)}: {v.watchError}</Text></Alert>
      )}
      {v.problems.length > 0 && (
        <Paper withBorder radius="md" data-testid="cdc-problems">
          {v.problems.map((p, i) => <MSProblemRow key={p.kind} p={p} first={i === 0} dba={dba} narrow={narrow} onOpenSql={onOpenSql} />)}
        </Paper>
      )}
      <Paper withBorder radius="md">
        <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" px="md" pt="sm">Who reads changes</Text>
        <Table verticalSpacing={6} fz={12}>
          <Table.Thead>
            <Table.Tr><Table.Th>Reader</Table.Th>{!narrow && <Table.Th>Login</Table.Th>}<Table.Th>Last read</Table.Th><Table.Th>Status</Table.Th></Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {readers.map((r) => {
              const s = readerStatus(r, retention, v.settings.awayPct, now)
              return (
                <Table.Tr key={`${r.app}|${r.host}|${r.login}`} data-testid="cdc-reader">
                  <Table.Td>
                    <Text size={FS.meta} fw={600}>{readerWho(r)}</Text>
                    <Text size={FS.micro} c="dimmed">{narrow && r.login ? `${r.login} · ` : ''}first seen {relTime(r.firstSeen)}</Text>
                  </Table.Td>
                  {!narrow && <Table.Td><Text size={FS.meta} ff="monospace">{r.login || '—'}</Text></Table.Td>}
                  <Table.Td><Text size={FS.meta}>{r.here ? 'now' : `${durationWords(now - new Date(r.lastSeen).getTime())} ago`}</Text></Table.Td>
                  <Table.Td><Badge size="sm" variant="light" radius="sm" color={s.color} style={{ whiteSpace: 'nowrap' }}>{s.label}</Badge></Table.Td>
                </Table.Tr>
              )
            })}
          </Table.Tbody>
        </Table>
        {readers.length === 0 && (
          <Text size={FS.meta} c="dimmed" px="md" pb="md">
            No program has been seen reading the change tables yet. Argus notices a reader by the sessions that call the cdc functions, and remembers each for 30 days.
          </Text>
        )}
      </Paper>
      <Paper withBorder radius="md">
        <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" px="md" pt="sm">Tables captured</Text>
        <Table verticalSpacing={6} fz={12}>
          <Table.Thead>
            <Table.Tr><Table.Th>Table</Table.Th>{!narrow && <Table.Th>Capture instance</Table.Th>}<Table.Th>Columns</Table.Th>{!narrow && <Table.Th></Table.Th>}</Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {instances.map((inst) => (
              <Table.Tr key={inst.name} data-testid="cdc-instance">
                <Table.Td>
                  <Text size={FS.meta} ff="monospace" fw={600}>{inst.source}</Text>
                  {narrow && <Text size={FS.micro} c="dimmed" ff="monospace">{inst.name}</Text>}
                </Table.Td>
                {!narrow && <Table.Td><Text size={FS.meta} ff="monospace">{inst.name}</Text></Table.Td>}
                <Table.Td>
                  {inst.missing > 0 ? (
                    <Tooltip label="Columns added after the instance was made are not captured: a reader never sees them" withArrow>
                      <Badge size="sm" variant="light" radius="sm" color="amber" style={{ whiteSpace: 'nowrap' }}>
                        {inst.missing === 1 ? `${inst.missingCol} not captured` : `${inst.missing} not captured`}
                      </Badge>
                    </Tooltip>
                  ) : <Text size={FS.meta} c="dimmed">all captured</Text>}
                  {narrow && inst.missing > 0 && <Box mt={4}><SqlButton sql={newInstanceSQL(inst)} name="New capture instance" dba={dba} onOpenSql={onOpenSql} compact /></Box>}
                </Table.Td>
                {!narrow && (
                  <Table.Td ta="right">
                    {inst.missing > 0 && <SqlButton sql={newInstanceSQL(inst)} name="New capture instance" dba={dba} onOpenSql={onOpenSql} compact />}
                  </Table.Td>
                )}
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
        {instances.length === 0 && <Text size={FS.meta} c="dimmed" px="md" pb="md">No table is captured yet. Add one with sys.sp_cdc_enable_table.</Text>}
        {instances.some((i) => i.missing > 0) && (
          <Text size={FS.micro} c="dimmed" px="md" pt="xs" pb="sm" style={{ borderTop: '1px solid var(--color-line)' }}>
            A table keeps two capture instances at most. Once every reader has moved to the new one, drop the old one with sys.sp_cdc_disable_table.
          </Text>
        )}
      </Paper>
      {restarts.length > 0 && (
        <Paper withBorder radius="md" p="sm" data-testid="cdc-restarts">
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={6}>What Argus did by itself</Text>
          <Stack gap={4}>
            {restarts.map((r, i) => (
              <Group key={i} gap="xs" wrap="nowrap" align="flex-start">
                <Text size={FS.micro} ff="monospace" c="dimmed" style={{ whiteSpace: 'nowrap' }}>{new Date(r.at).toLocaleString([], { weekday: 'short', hour: '2-digit', minute: '2-digit' })}</Text>
                <Text size={FS.meta} c={r.gaveUp || !r.ok ? 'rose' : undefined}>
                  {r.gaveUp ? `Stopped starting ${r.what}: it stopped 3 times in an hour` : r.ok ? `Started ${r.what} again` : `Could not start ${r.what}: ${r.error ?? 'refused'}`}
                </Text>
              </Group>
            ))}
          </Stack>
        </Paper>
      )}
      <Text size={FS.micro} c="dimmed" maw={760}>
        {st.agentState ? `SQL Server Agent: ${st.agentState.toLowerCase()}. ` : ''}Recovery model {st.recovery.toLowerCase()}.
        {st.lastChangeAt ? ` Last change captured ${relTime(st.lastChangeAt)}.` : ''}
        {' '}Publications, subscribers and availability groups are under Replication.
      </Text>
    </Stack>
  )
}

export function SqlButton({ sql, name, dba, onOpenSql, compact, copyLabel = 'Copy SQL' }: {
  sql: string; name: string; dba: boolean; onOpenSql?: (sql: string, name: string) => void; compact?: boolean; copyLabel?: string
}) {
  const size = compact ? 'compact-xs' : 'xs'
  return dba && onOpenSql
    ? <Button size={size} mt={compact ? undefined : 'sm'} variant="default" onClick={() => onOpenSql(sql, name)}>Open in editor</Button>
    : <CopyButton value={sql}>{({ copied, copy }) => <Button size={size} mt={compact ? undefined : 'sm'} variant="default" onClick={copy}>{copied ? 'Copied' : copyLabel}</Button>}</CopyButton>
}

export function MSProblemRow({ p, first, dba, narrow, onOpenSql, copyLabel }: {
  p: CDCMSProblem; first: boolean; dba: boolean; narrow: boolean; onOpenSql?: (sql: string, name: string) => void; copyLabel?: string
}) {
  return (
    <Group px="md" py="sm" gap={narrow ? 'xs' : 'md'} wrap={narrow ? 'wrap' : 'nowrap'} justify="space-between" style={{ borderTop: first ? undefined : '1px solid var(--color-line)' }}>
      <Box style={{ minWidth: 0 }}>
        <Text size={FS.body} fw={600} c={p.severity === 'critical' ? 'rose' : p.severity === 'info' ? 'dimmed' : undefined}>{p.title}</Text>
        <Text size={FS.meta} c="dimmed">{p.detail}</Text>
      </Box>
      <Group gap="xs" wrap="nowrap" style={{ flexShrink: 0 }}>
        {p.fix && <FixBadge fix={p.fix} />}
        {p.sql && <SqlButton sql={p.sql} name="Change capture" dba={dba} onOpenSql={onOpenSql} compact copyLabel={copyLabel} />}
      </Group>
    </Group>
  )
}

/* ── Settings: what Argus may do by itself, and when a reader rings ──────── */

function MSSettingsModal({ v, database, onClose }: { v: CDCMSView; database: Database; onClose: () => void }) {
  const [s, setS] = useState<CDCSettings>(v.settings)
  const save = useSetCDCSettings()
  const ro = !v.canSettings
  const submit = async () => {
    try {
      await save.mutateAsync({ id: database.id, settings: s })
      notifyOk('Watch settings saved', 'The next reading uses them. Recorded in Activity.')
      onClose()
    } catch (err) { notifyError('Not saved', err) }
  }
  const retention = v.reading?.jobs.find((j) => j.type === 'cleanup')?.retentionMin ?? 0
  return (
    <Modal opened onClose={onClose} size="lg" title={<Text fw={650}>Change capture · what Argus may do by itself</Text>}>
      <Text size={FS.meta} c="dimmed" mb="md">
        Settings for {v.hostname}’s SQL Server (port {v.port}), every database on it. Every step Argus takes by itself is recorded in Activity and rings the bell, so nothing happens quietly.
        {ro ? ' Only an admin can change them.' : ''}
      </Text>
      <Stack gap="md">
        <Paper withBorder radius="md" p="sm">
          <Group gap="sm" wrap="nowrap" align="flex-start">
            <Switch checked={s.autofix} disabled={ro} onChange={(e) => setS((x) => ({ ...x, autofix: e.currentTarget.checked }))} aria-label="Fix what loses nothing" mt={2} />
            <Box>
              <Group gap="xs"><Text size={FS.body} fw={600}>Fix what loses nothing</Text>
                <Badge size="xs" variant="light" color="teal" radius="sm">on by default</Badge></Group>
              <Text size={FS.meta} c="dimmed" mt={4}>
                Start a stopped capture job, a cleanup job whose last run failed, and SQL Server Agent on Windows. A job carries on from where it was, so nothing is lost. Three starts in an hour at most; then Argus stops and rings the bell, since something keeps stopping it.
              </Text>
            </Box>
          </Group>
        </Paper>
        <Box>
          <Text size={FS.body} fw={600}>When a reader rings the bell</Text>
          <Group gap={6} mt={6} align="center">
            <Text size={FS.meta}>Away for more than</Text>
            <NumberInput size="xs" w={88} min={10} max={100} suffix=" %" value={s.awayPct} disabled={ro} aria-label="awayPct"
              onChange={(n) => setS((x) => ({ ...x, awayPct: typeof n === 'number' ? n : Number(n) || 50 }))} />
            <Text size={FS.meta}>of the time changes are kept{retention ? ` (${minWords(retention * s.awayPct / 100)} of ${minWords(retention)} on ${v.database})` : ''}</Text>
          </Group>
        </Box>
        <Box>
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={4}>Never by itself: always a person, through approval</Text>
          <Text size={FS.meta} c="dimmed">Turn on a job someone turned off · change the retention · make or drop a capture instance · turn change data capture on or off · restart a reader on another machine, which Argus does not own.</Text>
        </Box>
        {v.settings.by && <Text size={FS.micro} c="dimmed">Last changed by {v.settings.by}{v.settings.at ? ` · ${relTime(v.settings.at)}` : ''}</Text>}
        <Group justify="flex-end">
          <Button size="xs" variant="default" onClick={onClose}>{ro ? 'Close' : 'Cancel'}</Button>
          {!ro && <Button size="xs" loading={save.isPending} onClick={() => void submit()}>Save</Button>}
        </Group>
      </Stack>
    </Modal>
  )
}
