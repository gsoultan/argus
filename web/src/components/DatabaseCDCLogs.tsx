import { useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Group, Loader, Modal, NumberInput, Paper, ScrollArea, Stack, Table, Text, Tooltip,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconRefresh, IconSettings } from '@tabler/icons-react'
import { SummaryTiles, type SummaryTile } from '~/components/DatabaseShell'
import { PanelFrame } from '~/components/DatabaseAdmin'
import type { CDCPanelProps } from '~/components/DatabaseCDC'
import { MSProblemRow } from '~/components/DatabaseCDCMSSQL'
import { bytes, relTime } from '~/components/primitives'
import { databaseCDCQuery, useRefreshCDC, useSetCDCSettings } from '~/lib/cdcApi'
import { notifyError, notifyOk } from '~/lib/notify'
import { durationWords } from '~/lib/cdc'
import { FS } from '~/theme'
import { isLogCDC, type CDCLogReader, type CDCLogView, type CDCSettings, type Database, type DBLevel } from '~/types/domain'

/*
Change capture on MySQL / MariaDB and MongoDB (plans/cdc-watch/design.md,
picture 04). Neither server keeps anything for its readers: a binlog reader
or a change stream resumes from a position it saved itself, and the server
keeps the binary logs until they expire and the oplog until it is full. So
Argus remembers every reader it has seen for 30 days (cdc_logs.go), and a
reader that went away shows how long it has before its place is gone. The
bell rings for one away past the server's share of that window. Argus
changes nothing here by itself.
*/

const engineWords = (v: CDCLogView) => (v.engine === 'mongodb' ? 'MongoDB' : v.my?.mariadb ? 'MariaDB' : 'MySQL')

/** Who the reader is: its app or account, on the Argus server or address it reads from. */
export function logReaderWho(r: CDCLogReader): string {
  const who = r.app || r.user || 'A change stream with no name'
  const where = r.argusHost || r.host
  return where ? `${who} on ${where}` : who
}

/** Where a reader stands, against the time the server keeps what it has not read. */
export function logReaderStatus(r: CDCLogReader, windowS: number, awayPct: number, now: number): { label: string; color: string } {
  if (r.here) return { label: 'Reading', color: 'teal' }
  const away = now - new Date(r.lastSeen).getTime()
  const window = windowS * 1000
  if (window > 0 && away >= window) return { label: 'Place lost', color: 'rose' }
  if (window > 0 && away >= window * awayPct / 100) return { label: `${durationWords(window - away)} left`, color: 'rose' }
  return { label: `Away ${durationWords(away)}`, color: 'amber' }
}

/** What the server keeps, in words, and its size. */
function keptTile(v: CDCLogView): SummaryTile {
  if (v.my) {
    return {
      label: 'Binary logs kept',
      value: v.my.expireSeconds ? durationWords(v.my.expireSeconds * 1000) : v.my.logBin ? 'For ever' : 'Off',
      note: v.my.logBin ? `${v.my.logs} logs · ${bytes(v.my.logsBytes)}` : undefined,
      tone: !v.my.logBin ? 'denied' : undefined,
    }
  }
  const m = v.mongo
  if (!m?.replicaSet) return { label: 'Oplog', value: 'None', note: 'not a replica set', tone: 'pending' }
  return {
    label: 'Oplog window',
    value: m.windowSeconds ? durationWords(m.windowSeconds * 1000) : '—',
    note: m.oplogMaxBytes ? `${bytes(m.oplogBytes)} of ${bytes(m.oplogMaxBytes)}` : undefined,
  }
}

/** The least time any reader that went away has left, for the tile. */
function leastLeft(v: CDCLogView, now: number): string | undefined {
  if (!v.windowS) return undefined
  const left = (v.readers ?? []).filter((r) => !r.here)
    .map((r) => v.windowS * 1000 - (now - new Date(r.lastSeen).getTime()))
    .filter((ms) => ms > 0)
  return left.length ? durationWords(Math.min(...left)) : undefined
}

export function LogCDCBody({ v, narrow, dba, onOpenSql, onReadNow, reading, copyOnly }: {
  v: CDCLogView; narrow: boolean; dba: boolean; onOpenSql?: (sql: string, name: string) => void
  onReadNow?: () => void; reading: boolean; copyOnly?: boolean
}) {
  const now = Date.now()
  const st = v.my ?? v.mongo
  if (!v.watchedAt || !st) {
    return (
      <Box>
        <Text size={FS.body} fw={600}>Not read yet</Text>
        <Text size={FS.meta} c="dimmed" mt={4} maw={640}>
          Argus reads this server’s {v.engine === 'mongodb' ? 'oplog and change streams' : 'binary log and who reads it'} every 5 minutes through its agent.
          {v.watchError ? ` The last try failed: ${v.watchError}` : ''}
        </Text>
        {onReadNow && <Button size="xs" mt="sm" variant="light" loading={reading} onClick={onReadNow}>Read now</Button>}
      </Box>
    )
  }
  const readers = v.readers ?? []
  const here = readers.filter((r) => r.here).length
  const shown = v.problems.filter((p) => p.severity !== 'info')
  const notes = v.problems.filter((p) => p.severity === 'info')
  const left = leastLeft(v, now)
  const tiles: SummaryTile[] = [
    { label: 'Readers', value: String(readers.length), note: `${here} reading · ${readers.length - here} away` },
    keptTile(v),
    { label: 'Least time left', value: left ?? '—', note: left ? 'reader away' : 'no reader away', tone: left ? 'pending' : undefined },
    { label: 'Problems', value: String(shown.length), tone: shown.length ? 'pending' : undefined, note: notes.length ? `${notes.length} note${notes.length === 1 ? '' : 's'}` : undefined },
  ]
  const missing = st.missing ?? []
  const what = v.engine === 'mongodb' ? 'Watches' : 'Asks by'
  return (
    <Stack gap="sm">
      <SummaryTiles tiles={tiles} narrow={narrow} />
      {v.watchError && (
        <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>The last reading failed, so this is from {relTime(v.watchedAt)}: {v.watchError}</Text></Alert>
      )}
      {v.problems.length > 0 && (
        <Paper withBorder radius="md" data-testid="cdc-problems">
          {[...shown, ...notes].map((p, i) => (
            <MSProblemRow key={p.kind} p={p} first={i === 0} dba={dba} narrow={narrow}
              onOpenSql={copyOnly ? undefined : onOpenSql} copyLabel={copyOnly ? 'Copy command' : undefined} />
          ))}
        </Paper>
      )}
      <Paper withBorder radius="md">
        <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" px="md" pt="sm">Who reads changes</Text>
        <Table verticalSpacing={6} fz={12}>
          <Table.Thead>
            <Table.Tr><Table.Th>Reader</Table.Th>{!narrow && <Table.Th>{what}</Table.Th>}<Table.Th>Last read</Table.Th><Table.Th>Status</Table.Th></Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {readers.map((r) => {
              const s = logReaderStatus(r, v.windowS, v.settings.awayPct, now)
              return (
                <Table.Tr key={`${r.app}|${r.user}|${r.host}|${r.what}`} data-testid="cdc-reader">
                  <Table.Td>
                    <Text size={FS.meta} fw={600}>{logReaderWho(r)}</Text>
                    <Text size={FS.micro} c="dimmed">
                      {narrow && r.what ? `${r.what} · ` : ''}{r.app && r.user ? `as ${r.user} · ` : ''}first seen {relTime(r.firstSeen)}
                    </Text>
                  </Table.Td>
                  {!narrow && <Table.Td><Text size={FS.meta} ff={v.engine === 'mongodb' ? 'monospace' : undefined}>{r.what || '—'}</Text></Table.Td>}
                  <Table.Td><Text size={FS.meta}>{r.here ? 'now' : `${durationWords(now - new Date(r.lastSeen).getTime())} ago`}</Text></Table.Td>
                  <Table.Td><Badge size="sm" variant="light" radius="sm" color={s.color} style={{ whiteSpace: 'nowrap' }}>{s.label}</Badge></Table.Td>
                </Table.Tr>
              )
            })}
          </Table.Tbody>
        </Table>
        {readers.length === 0 && (
          <Text size={FS.meta} c="dimmed" px="md" pb="md">
            {v.engine === 'mongodb'
              ? 'No change stream has been seen yet. Argus notices one by its cursor on this member, and remembers each for 30 days.'
              : 'Nothing has been seen reading the binary log yet: no replica, and no tool such as Debezium or Maxwell. Argus remembers each reader for 30 days.'}
          </Text>
        )}
      </Paper>
      <Text size={FS.micro} c="dimmed" maw={760}>
        {v.my && <>Format {v.my.format || '—'}, row image {(v.my.rowImage || '—').toLowerCase()}{v.my.mariadb ? '' : `, GTIDs ${(v.my.gtidMode || 'off').toLowerCase()}`}{v.my.replica ? ', a replica' : ''}.
          {v.my.oldestAt ? ` The oldest binary log, ${v.my.oldestName}, was last written ${relTime(v.my.oldestAt)}.` : ''}</>}
        {v.mongo && <>{v.mongo.replicaSet ? `Replica set ${v.mongo.replicaSet}, this member ${(v.mongo.state || 'unknown').toLowerCase()} of ${v.mongo.members}.` : ''}
          {v.mongo.preImages ? ` ${v.mongo.preImages} collection${v.mongo.preImages === 1 ? ' keeps' : 's keep'} pre- and post-images (${bytes(v.mongo.preImageBytes)}, expiry ${v.mongo.preImageExpire || 'off'}).` : ''}
          {' '}Change streams are read on this member only; open each member to see its own.</>}
        {missing.length > 0 && ` Not read: ${missing.join('; ')}.`}
      </Text>
    </Stack>
  )
}

function useLogCDC(database: Database, level: DBLevel | '') {
  const { data, isLoading, error } = useQuery(databaseCDCQuery(database.id))
  const v = isLogCDC(data) ? data : undefined
  const refresh = useRefreshCDC()
  const [settings, setSettings] = useState(false)
  const dba = level === 'dba'
  const readNow = async () => {
    try { await refresh.mutateAsync({ id: database.id }) } catch (err) { notifyError('Not read', err) }
  }
  const right = (narrow: boolean) => (
    <Group gap="xs" wrap="nowrap">
      {v?.watchedAt && !narrow && <Text size={FS.micro} c="dimmed" style={{ whiteSpace: 'nowrap' }}>Watched every 5 min · as of {new Date(v.watchedAt).toLocaleTimeString()}</Text>}
      <Tooltip label={dba ? 'Read the server now' : 'Reading now needs DBA access'} withArrow>
        <ActionIcon variant="subtle" onClick={() => void readNow()} loading={refresh.isPending} disabled={!dba} aria-label="Read now"><IconRefresh size={16} /></ActionIcon>
      </Tooltip>
      {v && <Button size="xs" variant="default" leftSection={<IconSettings size={14} />} onClick={() => setSettings(true)}>Watch settings</Button>}
    </Group>
  )
  return { v, isLoading, error, refresh, dba, readNow, right, settings, setSettings }
}

const BLURB = {
  mysql: 'Who reads the binary log: replicas, and tools such as Debezium or Maxwell. The server keeps binary logs only so long; a reader away longer loses its place and must take a new snapshot.',
  mongodb: 'Who reads change streams, and how long the oplog lets one be away. A reader away longer than the oplog’s window loses its place and must take a new snapshot.',
}

/** MySQL / MariaDB's Change capture panel, in the database workspace. */
export function MySQLCDCPanel({ database, level, narrow, onBack, onOpenSql }: CDCPanelProps) {
  const c = useLogCDC(database, level)
  return (
    <PanelFrame title="Change capture" narrow={narrow} onBack={onBack} blurb={BLURB.mysql} right={c.right(narrow)}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Box p="md">
          {c.error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((c.error as Error).message ?? c.error)}</Text></Alert>}
          {c.isLoading || !c.v ? (!c.error && <Loader size={16} />) : (
            <LogCDCBody v={c.v} narrow={narrow} dba={c.dba} onOpenSql={onOpenSql} onReadNow={c.dba ? () => void c.readNow() : undefined} reading={c.refresh.isPending} />
          )}
        </Box>
      </ScrollArea>
      {c.v && c.settings && <LogSettingsModal v={c.v} database={database} onClose={() => c.setSettings(false)} />}
    </PanelFrame>
  )
}

/** MongoDB's Change capture, opened over the collections as the other MongoDB panels are. */
export function MongoCDC({ database, level, opened, onClose, narrow }: {
  database: Database; level: DBLevel | ''; opened: boolean; onClose: () => void; narrow: boolean
}) {
  const c = useLogCDC(database, level)
  return (
    <Modal opened={opened} onClose={onClose} size="xl" fullScreen={narrow} withCloseButton={false} padding={0}>
      <Box style={{ display: 'flex', flexDirection: 'column', height: narrow ? '100dvh' : '85dvh' }}>
        <PanelFrame title="Change capture" narrow={narrow} onBack={onClose} blurb={BLURB.mongodb} right={c.right(narrow)}>
          <ScrollArea style={{ flex: 1 }} type="auto">
            <Box p="md">
              {c.error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((c.error as Error).message ?? c.error)}</Text></Alert>}
              {c.isLoading || !c.v ? (!c.error && <Loader size={16} />) : (
                <LogCDCBody v={c.v} narrow={narrow} dba={c.dba} onReadNow={c.dba ? () => void c.readNow() : undefined} reading={c.refresh.isPending} copyOnly />
              )}
            </Box>
          </ScrollArea>
        </PanelFrame>
      </Box>
      {c.v && c.settings && <LogSettingsModal v={c.v} database={database} onClose={() => c.setSettings(false)} />}
    </Modal>
  )
}

/* ── Settings: when a reader that went away rings the bell ─────────────── */

function LogSettingsModal({ v, database, onClose }: { v: CDCLogView; database: Database; onClose: () => void }) {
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
  const kept = v.engine === 'mongodb' ? 'the oplog’s window' : 'the time binary logs are kept'
  return (
    <Modal opened onClose={onClose} size="lg" title={<Text fw={650}>Change capture · when the bell rings</Text>}>
      <Text size={FS.meta} c="dimmed" mb="md">
        Settings for {v.hostname}’s {engineWords(v)} (port {v.port}), every database on it.{ro ? ' Only an admin can change them.' : ''}
      </Text>
      <Stack gap="md">
        <Box>
          <Text size={FS.body} fw={600}>When a reader rings the bell</Text>
          <Group gap={6} mt={6} align="center">
            <Text size={FS.meta}>Away for more than</Text>
            <NumberInput size="xs" w={88} min={10} max={100} suffix=" %" value={s.awayPct} disabled={ro} aria-label="awayPct"
              onChange={(n) => setS((x) => ({ ...x, awayPct: typeof n === 'number' ? n : Number(n) || 50 }))} />
            <Text size={FS.meta}>of {kept}{v.windowS ? ` (${durationWords(v.windowS * 1000 * s.awayPct / 100)} of ${durationWords(v.windowS * 1000)} now)` : ''}</Text>
          </Group>
        </Box>
        <Box>
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={4}>Never by itself</Text>
          <Text size={FS.meta} c="dimmed">Argus only reads here. Keeping binary logs or oplog longer, and the binlog settings, are a person’s, through approval; bringing a reader back is its owner’s, on a machine Argus does not run.</Text>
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
