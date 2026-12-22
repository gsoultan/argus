import { Fragment, useMemo, useState, type ReactNode } from 'react'
import {
  ActionIcon, Alert, Anchor, Badge, Box, Button, Code, CopyButton, Drawer, Group, Loader, Menu, Modal, NumberInput, Paper, ScrollArea,
  Stack, Switch, Table, Text, Tooltip,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import {
  IconAlertTriangle, IconBolt, IconChevronRight, IconClock, IconHandFinger, IconHourglass, IconPlayerPlay, IconRefresh, IconSettings, IconShieldCheck, IconTrash,
} from '@tabler/icons-react'
import { SummaryTiles, type SummaryTile } from '~/components/DatabaseShell'
import { PanelFrame, type Admin } from '~/components/DatabaseAdmin'
import { bytes, relTime } from '~/components/primitives'
import { databaseCDCQuery, useQuietCDCSlot, useRefreshCDC, useSetCDCSettings } from '~/lib/cdcApi'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  durationWords, hoursWords, idleMs, looping, quieted, readerWords, serverProblems, slotStatus, timeoutOption, timeoutSQL, trendWords, worstSlot,
  type FixKind, type Problem,
} from '~/lib/cdc'
import { FS } from '~/theme'
import { isLogCDC, isMSCDC, type CDCServer, type CDCSettings, type CDCSlot, type Database, type DBLevel } from '~/types/domain'

/*
Change capture (plans/cdc-watch/design.md, picture 01): every replication
slot on this database's Postgres server, who reads it, and what it keeps.
The control plane reads the server every 5 minutes (cdc_watch.go) and rings
the bell for a slot nobody reads; this panel shows that same reading. It
reads through the control plane, so anyone who may open the database sees
it. Quieting a slot and reading again need DBA; dropping a slot is the
admin operation slot.drop, through the person's DBA session and the
database's approval; the settings, the disk guard among them, are an admin's.
*/

export interface CDCPanelProps {
  database: Database
  admin: Admin
  level: DBLevel | ''
  narrow: boolean
  onBack?: () => void
  onOpenSql?: (sql: string, name: string) => void
  onAskForAccess?: () => void
  /** A slot to open on arrival, as the PostgreSQL upgrade card links to it. */
  initialSlot?: string
}

/** short is what a table cell has room for; the tooltip still says the whole of it. */
const FIX: Record<FixKind, { label: string; short: string; color: string; icon: typeof IconShieldCheck; hint: string }> = {
  argus: { label: 'Argus fixes', short: 'Argus fixes', color: 'teal', icon: IconBolt, hint: 'Argus does it by itself, loses nothing, and says so in Activity and the bell' },
  approval: { label: 'One click · approval', short: 'One click', color: 'azure', icon: IconShieldCheck, hint: 'A button here does it, through this database’s approval' },
  you: { label: 'You fix', short: 'You fix', color: 'slate', icon: IconHandFinger, hint: 'Only the reader’s owner can fix it; Argus says when it is read again' },
}

export function FixBadge({ fix, short }: { fix: FixKind; short?: boolean }) {
  const f = FIX[fix]
  const hint = short && f.short !== f.label ? `${f.label}: ${f.hint}` : f.hint
  return (
    <Tooltip label={hint} withArrow multiline maw={260}>
      <Badge size="sm" variant="light" color={f.color} radius="sm" leftSection={<f.icon size={11} />} style={{ whiteSpace: 'nowrap', flexShrink: 0 }}>
        {short ? f.short : f.label}
      </Badge>
    </Tooltip>
  )
}

/** Slot and sync-worker names are one long token; without this they set the table's width and push Fix off the panel. */
const BREAK_ANYWHERE = { overflowWrap: 'anywhere' } as const

/** A name with a line-break chance after each underscore, so it wraps at a part
 *  rather than mid-number; <wbr> is not copied with the text, unlike a zero-width space. */
function breakable(name: string): ReactNode {
  const parts = name.split('_')
  return parts.map((p, i) => <Fragment key={i}>{p}{i < parts.length - 1 && <>_<wbr /></>}</Fragment>)
}

const dropSQL = (name: string) => `SELECT pg_drop_replication_slot('${name}');`

export function CDCPanel({ database, admin, level, narrow, onBack, onOpenSql, onAskForAccess, initialSlot }: CDCPanelProps) {
  const { data, isLoading, error } = useQuery(databaseCDCQuery(database.id))
  const srv = isMSCDC(data) || isLogCDC(data) ? undefined : data
  const refresh = useRefreshCDC()
  const [picked, setPicked] = useState<string | null>(initialSlot ?? null)
  const [settings, setSettings] = useState(false)
  const dba = level === 'dba'
  const now = Date.now()
  const slot = srv?.slots.find((s) => s.name === picked)
  const readNow = async () => {
    try { await refresh.mutateAsync({ id: database.id }) } catch (err) { notifyError('Not read', err) }
  }
  return (
    <PanelFrame title="Change capture" narrow={narrow} onBack={onBack}
      blurb="Everything that reads changes out of this server: subscriptions, streaming replicas and CDC tools such as Debezium. A reader that stops leaves its slot behind, and the slot keeps every WAL file until the disk is full."
      right={(
        <Group gap="xs" wrap="nowrap">
          {srv?.watchedAt && !narrow && <Text size={FS.micro} c="dimmed" style={{ whiteSpace: 'nowrap' }}>Watched every 5 min · as of {new Date(srv.watchedAt).toLocaleTimeString()}</Text>}
          <Tooltip label={dba ? 'Read the server now' : 'Reading now needs DBA access'} withArrow>
            <ActionIcon variant="subtle" onClick={() => void readNow()} loading={refresh.isPending} disabled={!dba} aria-label="Read now"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
          {srv && (
            <Button size="xs" variant="default" leftSection={<IconSettings size={14} />} onClick={() => setSettings(true)}>Watch settings</Button>
          )}
        </Group>
      )}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Box p="md">
          {error && <Alert color="rose" variant="light" p="xs" mb="sm"><Text size={FS.meta}>{String((error as Error).message ?? error)}</Text></Alert>}
          {isLoading || !srv ? (!error && <Loader size={16} />) : (
            <CDCBody srv={srv} now={now} narrow={narrow} dba={dba} onPick={setPicked} onOpenSql={onOpenSql}
              onReadNow={dba ? () => void readNow() : undefined} reading={refresh.isPending} onAskForAccess={onAskForAccess} />
          )}
        </Box>
      </ScrollArea>
      {srv && slot && (
        <SlotDrawer srv={srv} slot={slot} database={database} admin={admin} dba={dba} now={now} onOpenSql={onOpenSql}
          onClose={() => setPicked(null)} onSettings={() => setSettings(true)} onDropped={() => { setPicked(null); void readNow() }} />
      )}
      {srv && settings && <SettingsModal srv={srv} database={database} onClose={() => setSettings(false)} />}
    </PanelFrame>
  )
}

function CDCBody({ srv, now, narrow, dba, onPick, onOpenSql, onReadNow, reading, onAskForAccess }: {
  srv: CDCServer; now: number; narrow: boolean; dba: boolean; onPick: (name: string) => void
  onOpenSql?: (sql: string, name: string) => void; onReadNow?: () => void; reading: boolean; onAskForAccess?: () => void
}) {
  const slots = srv.slots.filter((s) => !s.goneAt)
  const gone = srv.slots.filter((s) => s.goneAt)
  const problems = useMemo(() => serverProblems(srv), [srv])
  const worst = worstSlot(srv, now)
  if (!srv.watchedAt) {
    return (
      <Box>
        <Text size={FS.body} fw={600}>Not read yet</Text>
        <Text size={FS.meta} c="dimmed" mt={4} maw={640}>
          Argus reads this server’s replication slots every 5 minutes through its agent.{srv.watchError ? ` The last try failed: ${srv.watchError}` : ''}
        </Text>
        {onReadNow ? <Button size="xs" mt="sm" variant="light" loading={reading} onClick={onReadNow}>Read now</Button>
          : onAskForAccess && <Button size="xs" mt="sm" variant="default" onClick={onAskForAccess}>Ask for DBA access to read it now</Button>}
      </Box>
    )
  }
  const reading_ = slots.filter((s) => s.active).length
  const kept = Math.max(0, ...slots.map((s) => s.retainedBytes))
  const slotFixes = slots.filter((s) => slotStatus(s, srv.settings, now).fix && !quieted(s, now)).length
  const nProblems = slotFixes + problems.length
  const full = srv.hoursLeft !== undefined && srv.hoursLeft < srv.settings.fullH
  const tiles: SummaryTile[] = [
    { label: 'Readers', value: String(slots.length), note: `${reading_} reading · ${slots.length - reading_} not` },
    { label: 'WAL kept by slots', value: bytes(kept), note: srv.walDiskBytes > 0 ? `of ${bytes(srv.walDiskBytes)} disk` : undefined,
      tone: kept >= srv.settings.keepGb * 1024 ** 3 ? 'pending' : undefined },
    { label: 'Disk full in', value: srv.hoursLeft !== undefined ? `≈ ${hoursWords(srv.hoursLeft)}` : '—',
      note: srv.hoursLeft !== undefined ? 'at this rate' : srv.walDiskBytes > 0 ? 'not filling' : 'not measured', tone: full ? 'denied' : undefined },
    { label: 'Problems', value: String(nProblems), note: full ? 'the disk is filling' : undefined,
      tone: nProblems === 0 ? undefined : full || worst ? 'denied' : 'pending' },
  ]
  return (
    <Stack gap="sm">
      <SummaryTiles tiles={tiles} narrow={narrow} />
      {srv.watchError && (
        <Alert color="slate" variant="light" p="xs"><Text size={FS.meta}>The last reading failed, so this is from {relTime(srv.watchedAt)}: {srv.watchError}</Text></Alert>
      )}
      {worst && (
        <Alert color="rose" variant="light" p="xs" icon={<IconAlertTriangle size={16} />} data-testid="cdc-banner">
          <Group justify="space-between" wrap="nowrap" gap="md">
            <Text size={FS.meta} style={{ ...BREAK_ANYWHERE, minWidth: 0 }}>
              <Text span fw={600} size={FS.meta}>{bannerWords(worst, now)}</Text>
              {srv.hoursLeft !== undefined ? ` At this rate the disk is full in about ${hoursWords(srv.hoursLeft)}, and then Postgres stops.` : ''}
            </Text>
            <Anchor component="button" size={FS.meta} fw={600} c="rose" onClick={() => onPick(worst.name)} style={{ whiteSpace: 'nowrap' }}>What to do →</Anchor>
          </Group>
        </Alert>
      )}
      <Paper withBorder radius="md">
        <Table verticalSpacing={6} fz={12} highlightOnHover>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Slot</Table.Th>{!narrow && <><Table.Th>Read by</Table.Th><Table.Th>Status</Table.Th></>}
              <Table.Th style={{ whiteSpace: 'nowrap' }}>{narrow ? 'WAL kept' : 'WAL kept for it'}</Table.Th>
              {!narrow && <Table.Th>Fix</Table.Th>}<Table.Th w={28}></Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {[...slots, ...gone].map((s) => <SlotRow key={s.name} s={s} srv={srv} now={now} narrow={narrow} onPick={onPick} />)}
          </Table.Tbody>
        </Table>
        {srv.slots.length === 0 && (
          <Text size={FS.meta} c="dimmed" p="md">No replication slots on this server. Nothing reads changes out of it, so nothing keeps WAL for a reader.</Text>
        )}
      </Paper>
      {problems.length > 0 && (
        <Paper withBorder radius="md" data-testid="cdc-problems">
          {problems.map((p, i) => <ProblemRow key={p.key} p={p} first={i === 0} srv={srv} dba={dba} narrow={narrow} onOpenSql={onOpenSql} />)}
        </Paper>
      )}
      <Text size={FS.micro} c="dimmed" maw={760}>
        Publications and subscriptions of this database are under Replication. Streaming replicas Argus made are shown here and watched by the replica watch, so the bell never rings twice for them.
      </Text>
    </Stack>
  )
}

function bannerWords(s: CDCSlot, now: number): string {
  if (s.walStatus === 'lost') return `${s.name} is lost: its reader can never resume.`
  if (looping(s)) {
    return `${s.name}’s reader keeps starting over: ${restartWords(s, now)}, nothing confirmed, ${bytes(s.retainedBytes)} kept.`
  }
  return `${s.name} has had no reader for ${durationWords(idleMs(s, now))} and keeps ${bytes(s.retainedBytes)}.`
}

/** "reconnected 4 times in 25 min". */
function restartWords(s: CDCSlot, now: number): string {
  const n = s.restarts ?? 0
  return `reconnected ${n} time${n === 1 ? '' : 's'}${s.restartsSince ? ` in ${durationWords(now - Date.parse(s.restartsSince))}` : ''}`
}

function SlotRow({ s, srv, now, narrow, onPick }: { s: CDCSlot; srv: CDCServer; now: number; narrow: boolean; onPick: (n: string) => void }) {
  const st = slotStatus(s, srv.settings, now)
  const r = readerWords(s, { besideName: true })
  const keep = srv.settings.keepGb * 1024 ** 3
  const share = Math.min(1, s.retainedBytes / Math.max(keep, 1))
  // On a phone there is no room for a column of its own: it goes under the name.
  const status = (
    <>
      <Badge size="sm" variant="light" radius="sm" color={st.color} style={{ whiteSpace: 'nowrap' }}>{st.label}</Badge>
      {quieted(s, now) && <Text size={FS.micro} c="dimmed">quiet until {new Date(s.quietUntil!).toLocaleDateString()}</Text>}
    </>
  )
  return (
    <Table.Tr onClick={() => onPick(s.name)} style={{ cursor: 'pointer', opacity: s.goneAt ? 0.6 : 1 }} data-testid="cdc-slot">
      <Table.Td>
        <Text size={FS.meta} ff="monospace" fw={600} style={BREAK_ANYWHERE}>{breakable(s.name)}</Text>
        <Text size={FS.micro} c="dimmed">{[s.type, s.plugin, s.database && s.database !== srv.database ? `on ${s.database}` : ''].filter(Boolean).join(' · ')}</Text>
        {narrow && <Text size={FS.micro} style={BREAK_ANYWHERE}>{r.who}</Text>}
        {narrow && <Box mt={4}>{status}</Box>}
      </Table.Td>
      {!narrow && (
        <Table.Td>
          <Text size={FS.meta} style={BREAK_ANYWHERE}>{r.who}</Text>
          {r.note && <Text size={FS.micro} c="dimmed" style={BREAK_ANYWHERE}>{r.note}</Text>}
        </Table.Td>
      )}
      {!narrow && <Table.Td>{status}</Table.Td>}
      <Table.Td>
        <Text size={FS.meta} fw={600}>{bytes(s.retainedBytes)}</Text>
        <Box w={narrow ? 72 : 120} h={4} my={3} style={{ borderRadius: 2, background: 'var(--color-line)' }}>
          <Box h={4} w={`${Math.max(share * 100, s.retainedBytes > 0 ? 2 : 0)}%`}
            style={{ borderRadius: 2, background: `var(--mantine-color-${share >= 1 ? 'rose' : share >= 0.5 ? 'amber' : 'teal'}-filled)` }} />
        </Box>
        <Text size={FS.micro} c="dimmed">{s.goneAt ? `gone ${relTime(s.goneAt)}` : trendWords(s)}</Text>
      </Table.Td>
      {!narrow && <Table.Td>{st.fix && !quieted(s, now) && <FixBadge fix={st.fix} short />}</Table.Td>}
      <Table.Td ta="right"><IconChevronRight size={14} color="var(--mantine-color-dimmed)" /></Table.Td>
    </Table.Tr>
  )
}

function ProblemRow({ p, first, srv, dba, narrow, onOpenSql }: {
  p: Problem; first: boolean; srv: CDCServer; dba: boolean; narrow: boolean; onOpenSql?: (sql: string, name: string) => void
}) {
  const here = p.database === undefined || p.database === srv.database
  return (
    <Group px="md" py="sm" gap={narrow ? 'xs' : 'md'} wrap={narrow ? 'wrap' : 'nowrap'} justify="space-between" style={{ borderTop: first ? undefined : '1px solid var(--color-line)' }}>
      <Box style={{ minWidth: 0 }}>
        <Text size={FS.body} fw={600}>{p.title}</Text>
        <Text size={FS.meta} c="dimmed">{p.detail}</Text>
      </Box>
      <Group gap="xs" wrap="nowrap" style={{ flexShrink: 0 }}>
        {p.fix && <FixBadge fix={p.fix} />}
        {p.sql && (here && onOpenSql && dba ? (
          <Button size="compact-xs" variant="default" onClick={() => onOpenSql(p.sql!, 'Replica identity')}>Open in editor</Button>
        ) : (
          <CopyButton value={p.sql}>{({ copied, copy }) => <Button size="compact-xs" variant="default" onClick={copy}>{copied ? 'Copied' : 'Copy SQL'}</Button>}</CopyButton>
        ))}
      </Group>
    </Group>
  )
}

/* ── One slot: what happened, and what to do ───────────────────────────── */

function SlotDrawer({ srv, slot, database, admin, dba, now, onClose, onSettings, onDropped, onOpenSql }: {
  srv: CDCServer; slot: CDCSlot; database: Database; admin: Admin; dba: boolean; now: number
  onClose: () => void; onSettings: () => void; onDropped: () => void; onOpenSql?: (sql: string, name: string) => void
}) {
  const st = slotStatus(slot, srv.settings, now)
  const quiet = useQuietCDCSlot()
  const [confirm, setConfirm] = useState(false)
  const [dropping, setDropping] = useState(false)
  const r = readerWords(slot)
  const quietFor = async (days: number) => {
    try {
      await quiet.mutateAsync({ id: database.id, slot: slot.name, days })
      notifyOk(days ? `${slot.name} quieted for ${days} day${days === 1 ? '' : 's'}` : `${slot.name} may ring again`,
        days ? 'The bell still rings if the slot is lost.' : 'The next reading decides.')
    } catch (err) { notifyError('Not changed', err) }
  }
  const drop = async () => {
    setDropping(true)
    const res = await admin({ kind: 'slot.drop', name: slot.name })
    setDropping(false)
    setConfirm(false)
    if (res.error) { notifyError(`${slot.name} was not dropped`, new Error(res.error.error ?? 'refused')); return }
    notifyOk(`${slot.name} dropped`, `Its WAL is freed at the next checkpoint. Recorded in Activity.`)
    onDropped()
  }
  const events: { at?: string; words: string; red?: boolean }[] = [
    { at: slot.firstSeen, words: `First seen${slot.active || slot.lastReadAt ? ' reading' : ', never read'}${slot.readerApp || slot.readerAddr ? `: ${r.who}` : ''}` },
    ...(!slot.active && slot.idleSince ? [{ at: slot.idleSince, words: slot.lastReadAt ? 'Last seen reading' : 'No reader since', red: true }] : []),
    ...(looping(slot) ? [{ at: slot.restartsSince, red: true,
      words: `Reconnected ${slot.restarts} times from here, nothing confirmed. Each new connection starts the read over` }] : []),
    ...(slot.alerted ? [{ words: slot.alerted === 'lost' ? 'Bell rang for admins: lost'
      : slot.alerted === 'loop' ? 'Bell rang for admins: the reader keeps starting over'
      : `Bell rang for admins: no reader for ${srv.settings.idleMin} min or more than ${srv.settings.keepGb} GB kept` }] : []),
    ...(slot.quietUntil && quieted(slot, now) ? [{ words: `Quieted by ${slot.quietBy} until ${new Date(slot.quietUntil).toLocaleString()}` }] : []),
    ...(slot.goneAt ? [{ at: slot.goneAt, words: 'Gone from the server' }] : []),
    { at: srv.watchedAt, words: `Keeps ${bytes(slot.retainedBytes)}, ${trendWords(slot)}${srv.walDiskBytes > 0 ? `. Disk ${Math.round(100 * (1 - srv.walFreeBytes / srv.walDiskBytes))}% full` : ''}` },
  ]
  const canAct = !slot.replica && !slot.goneAt
  const loop = looping(slot)
  const catching = slot.active && !!slot.catchUp && !slot.replica
  const fixes = [
    ...(loop ? ['timeout'] : []),
    ...(catching || loop ? ['leave'] : !slot.active ? ['back'] : []),
    ...(catching && !loop ? ['timeout'] : []),
    ...(slot.walStatus !== 'lost' && !loop ? ['quiet'] : []),
    'drop',
  ]
  const nOf = (k: string) => fixes.indexOf(k) + 1
  return (
    <Drawer opened onClose={onClose} position="right" size={narrowDrawer()} padding="md"
      title={(
        <Box>
          <Group gap="xs"><Text ff="monospace" fw={650}>{slot.name}</Text><Badge size="sm" variant="light" radius="sm" color={st.color}>{st.label}</Badge></Group>
          <Text size={FS.micro} c="dimmed">{[slot.type === 'logical' ? 'Logical slot' : 'Physical slot', slot.plugin, slot.database].filter(Boolean).join(' · ')}</Text>
        </Box>
      )}>
      <Stack gap="md">
        <Box>
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={6}>What happened</Text>
          <Stack gap={6}>
            {events.map((e, i) => (
              <Group key={i} gap="xs" wrap="nowrap" align="flex-start">
                <Box mt={4} w={9} h={9} style={{ flexShrink: 0, borderRadius: 9, border: '2px solid var(--mantine-color-dimmed)', background: e.red ? 'var(--mantine-color-rose-filled)' : undefined, borderColor: e.red ? 'var(--mantine-color-rose-filled)' : undefined }} />
                {e.at && <Text size={FS.micro} ff="monospace" c="dimmed" style={{ whiteSpace: 'nowrap' }}>{new Date(e.at).toLocaleString([], { weekday: 'short', hour: '2-digit', minute: '2-digit' })}</Text>}
                <Text size={FS.meta}>{e.words}</Text>
              </Group>
            ))}
          </Stack>
        </Box>
        {slot.replica ? (
          <Text size={FS.meta} c="dimmed">This is a streaming replica’s slot that Argus made. The replica watch looks after it; remove the replica from Replication to drop it.</Text>
        ) : canAct && (
          <Box>
            <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={6}>What to do</Text>
            <Stack gap="xs">
              {loop && <TimeoutChoice n={nOf('timeout')} slot={slot} loop dba={dba} onOpenSql={onOpenSql} />}
              {fixes.includes('leave') && (
                <Choice n={nOf('leave')} icon={IconPlayerPlay} title={loop ? 'Then leave it running' : 'Leave the reader running'} right={loop ? <FixBadge fix="you" /> : null}>
                  {catchUpWords(slot)} Restarting it starts the read over from the slot’s start, so it gains nothing.
                  {' '}Argus shows its progress here at every reading.
                </Choice>
              )}
              {fixes.includes('timeout') && !loop && (
                <TimeoutChoice n={nOf('timeout')} slot={slot} loop={false} dba={dba} onOpenSql={onOpenSql} />
              )}
              {fixes.includes('back') && (
                <Choice n={nOf('back')} icon={IconHandFinger} title="Bring the reader back" right={<FixBadge fix="you" />}>
                  {slot.readerApp || slot.readerAddr
                    ? `Restart ${slot.readerApp || 'the reader'}${slot.readerAddr ? ` on ${slot.readerHost || slot.readerAddr}` : ''}. It resumes where it stopped and nothing is lost.`
                    : 'Start whatever made this slot. It resumes where it stopped and nothing is lost.'} Argus tells you when it reads again.
                </Choice>
              )}
              {fixes.includes('quiet') && (
                <Choice n={nOf('quiet')} icon={IconClock} title="It’s expected, stop reminding me"
                  right={(
                    <Menu position="bottom-end" withinPortal>
                      <Menu.Target>
                        <Button size="compact-xs" variant="default" disabled={!dba} loading={quiet.isPending} title={dba ? undefined : 'Quieting a slot needs DBA access'}>Quiet…</Button>
                      </Menu.Target>
                      <Menu.Dropdown>
                        {[1, 3, 7].map((d) => <Menu.Item key={d} onClick={() => void quietFor(d)}>{d === 7 ? 'A week' : `${d} day${d === 1 ? '' : 's'}`}</Menu.Item>)}
                        {quieted(slot, now) && <Menu.Item onClick={() => void quietFor(0)}>Let it ring again</Menu.Item>}
                      </Menu.Dropdown>
                    </Menu>
                  )}>
                  Quiet this slot for 1 day, 3 days or a week. The bell still rings if it is lost.
                </Choice>
              )}
              <Choice n={nOf('drop')} icon={IconTrash} title={slot.walStatus === 'lost' ? 'Drop the lost slot' : 'Nobody needs it: drop the slot'}
                right={(
                  <Button size="compact-xs" variant="default" color="rose" c="rose" disabled={!dba || slot.active}
                    title={!dba ? 'Dropping a slot needs DBA access' : slot.active ? 'A slot being read cannot be dropped' : undefined}
                    onClick={() => setConfirm(true)}>Drop slot…</Button>
                )}>
                {slot.walStatus === 'lost'
                  ? 'It can never resume. Dropping it only tidies up; its reader must take a new snapshot either way.'
                  : `Frees the ${bytes(slot.retainedBytes)} at once. The reader loses its place and must take a new snapshot if it ever comes back.`} Goes through approval and is recorded in Activity.
              </Choice>
            </Stack>
          </Box>
        )}
        <Box>
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={6}>Safety net</Text>
          <Paper withBorder radius="md" p="sm">
            <Group gap="sm" wrap="nowrap" justify="space-between">
              <Group gap="xs" wrap="nowrap" align="flex-start">
                <IconShieldCheck size={16} style={{ flexShrink: 0, marginTop: 2 }} />
                <Text size={FS.meta}>
                  Disk guard is <b>{srv.settings.guard ? 'on' : 'off'}</b> for this server.{' '}
                  {srv.settings.guard ? 'Argus drops' : 'With it on, Argus drops'} a slot nobody has read for {srv.settings.guardIdleH} h when the disk is under {srv.settings.guardFullH} h from full.
                </Text>
              </Group>
              <Anchor component="button" size={FS.meta} onClick={onSettings}>Settings</Anchor>
            </Group>
          </Paper>
        </Box>
        {canAct && (
          <Group gap="sm" wrap="nowrap" justify="space-between" pt="sm" style={{ borderTop: '1px solid var(--color-line)' }}>
            <CopyButton value={dropSQL(slot.name)}>{({ copied, copy }) => <Button size="xs" variant="default" onClick={copy}>{copied ? 'Copied' : 'Copy SQL'}</Button>}</CopyButton>
            <Code style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{dropSQL(slot.name)}</Code>
          </Group>
        )}
      </Stack>
      <Modal opened={confirm} onClose={() => setConfirm(false)} title={`Drop ${slot.name}?`} size="md">
        <Text size={FS.meta}>
          {slot.walStatus === 'lost' ? 'The slot can no longer be read.' : `Its reader${r.who.startsWith('Unknown') ? '' : `, ${r.who},`} loses its place and must take a new snapshot if it comes back.`}{' '}
          {database.label === 'production' ? 'On this database it waits for someone else to approve it.' : 'It runs at once.'}
        </Text>
        <Code block mt="sm">{dropSQL(slot.name)}</Code>
        <Group justify="flex-end" mt="md">
          <Button size="xs" variant="default" onClick={() => setConfirm(false)}>Cancel</Button>
          <Button size="xs" color="rose" loading={dropping} onClick={() => void drop()}>Drop slot</Button>
        </Group>
      </Modal>
    </Drawer>
  )
}

/** A catch-up's progress in words, from the last reading that saw its reader. */
function catchUpWords(s: CDCSlot): string {
  const c = s.catchUp
  if (!c) return 'It has the WAL it missed to read before it confirms anything.'
  const eta = c.etaS > 0 ? `, about ${durationWords(c.etaS * 1000)} at ${bytes(c.rateBps)}/s` : ''
  return `It has read ${bytes(c.readBytes)} since it connected; ${bytes(c.leftBytes)} left${eta}.`
}

/**
 * A reader that takes a quiet catch-up for a dead connection reconnects
 * before it gets anywhere. A longer wal_sender_timeout gives it the time:
 * on its role, or, where altering the role is refused (42501), in its own
 * connection string.
 */
function TimeoutChoice({ n, slot, loop, dba, onOpenSql }: {
  n: number; slot: CDCSlot; loop: boolean; dba: boolean; onOpenSql?: (sql: string, name: string) => void
}) {
  const timeout = slot.catchUp?.timeout ?? '6h'
  const sql = timeoutSQL(slot.readerUser, timeout)
  const opt = timeoutOption(timeout)
  return (
    <Paper withBorder radius="md" p="sm" data-testid="cdc-timeout">
      <Group gap="sm" wrap="nowrap" align="flex-start" justify="space-between">
        <Group gap="xs" wrap="nowrap" align="flex-start" style={{ minWidth: 0 }}>
          <IconHourglass size={16} style={{ flexShrink: 0, marginTop: 2 }} />
          <Box style={{ minWidth: 0 }}>
            <Text size={FS.body} fw={600}>{n} · {loop ? 'Give the reader time to catch up' : 'If it keeps reconnecting: give it more time'}</Text>
            <Text size={FS.meta} c="dimmed">
              {loop
                ? `It most likely takes the quiet of a catch-up for a dead connection and reconnects before it gets through. Raise wal_sender_timeout for its role, then restart it once${sql ? ':' : '.'}`
                : `A reader that takes the quiet of a catch-up for a dead connection reconnects and starts over. Raise wal_sender_timeout for its role before that happens${sql ? ':' : '.'}`}
            </Text>
            {sql && <Code block mt={6} style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{sql}</Code>}
            <Text size={FS.meta} c="dimmed" mt={6}>
              {sql
                ? 'Refused with permission denied (42501)? Only a superuser or someone with admin on the role may alter it. The reader can ask for the same itself, in its connection string:'
                // No reader is connected, so its role cannot be seen, and a
                // statement naming a stand-in would only be refused.
                : 'Which role it connects as shows once it is connected; until then, the reader can ask for the time itself, in its connection string:'}
            </Text>
            <Code block mt={6} style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{`${opt.url}
${opt.kv}`}</Code>
            <Text size={FS.micro} c="dimmed" mt={6}>{timeout} is twice the time the catch-up needs. Reset it once the reader has caught up.</Text>
            <Group gap={6} mt="xs">
              {sql && onOpenSql && dba && <Button size="compact-xs" variant="default" onClick={() => onOpenSql(sql, 'wal_sender_timeout')}>Open in editor</Button>}
              {sql && <CopyButton value={sql}>{({ copied, copy }) => <Button size="compact-xs" variant="default" onClick={copy}>{copied ? 'Copied' : 'Copy SQL'}</Button>}</CopyButton>}
              <CopyButton value={opt.url}>{({ copied, copy }) => <Button size="compact-xs" variant="default" onClick={copy}>{copied ? 'Copied' : 'Copy option'}</Button>}</CopyButton>
            </Group>
          </Box>
        </Group>
        {loop && <Box style={{ flexShrink: 0 }}><FixBadge fix="you" /></Box>}
      </Group>
    </Paper>
  )
}

const narrowDrawer = () => (typeof window !== 'undefined' && window.innerWidth < 720 ? '100%' : 560)

function Choice({ n, icon: Icon, title, right, children }: {
  n: number; icon: typeof IconClock; title: string; right: React.ReactNode; children: React.ReactNode
}) {
  return (
    <Paper withBorder radius="md" p="sm">
      <Group gap="sm" wrap="nowrap" align="flex-start" justify="space-between">
        <Group gap="xs" wrap="nowrap" align="flex-start">
          <Icon size={16} style={{ flexShrink: 0, marginTop: 2 }} />
          <Box>
            <Text size={FS.body} fw={600}>{n} · {title}</Text>
            <Text size={FS.meta} c="dimmed">{children}</Text>
          </Box>
        </Group>
        <Box style={{ flexShrink: 0 }}>{right}</Box>
      </Group>
    </Paper>
  )
}

/* ── Settings (picture 05): when to ring, and the disk guard ─────────────── */

function SettingsModal({ srv, database, onClose }: { srv: CDCServer; database: Database; onClose: () => void }) {
  const [s, setS] = useState<CDCSettings>(srv.settings)
  const save = useSetCDCSettings()
  const ro = !srv.canSettings
  const num = (k: keyof CDCSettings, min: number, max: number, suffix: string) => (
    <NumberInput size="xs" w={96} min={min} max={max} suffix={suffix} value={s[k] as number} disabled={ro} aria-label={String(k)}
      onChange={(v) => setS((x) => ({ ...x, [k]: typeof v === 'number' ? v : Number(v) || min }))} display="inline-block" />
  )
  const submit = async () => {
    try {
      await save.mutateAsync({ id: database.id, settings: s })
      notifyOk('Watch settings saved', 'The next reading uses them. Recorded in Activity.')
      onClose()
    } catch (err) { notifyError('Not saved', err) }
  }
  return (
    <Modal opened onClose={onClose} size="lg" title={<Text fw={650}>Change capture · what Argus may do by itself</Text>}>
      <Text size={FS.meta} c="dimmed" mb="md">
        Settings for {srv.hostname}’s Postgres (port {srv.port}), every database on it. Every step Argus takes by itself is recorded in Activity and rings the bell, so nothing happens quietly.
        {ro ? ' Only an admin can change them.' : ''}
      </Text>
      <Stack gap="md">
        <Box>
          <Text size={FS.body} fw={600}>When to ring the bell</Text>
          <Group gap={6} mt={6} align="center">
            <Text size={FS.meta}>No reader for</Text>{num('idleMin', 5, 10080, ' min')}
            <Text size={FS.meta}>· a slot keeps more than</Text>{num('keepGb', 1, 100000, ' GB')}
            <Text size={FS.meta}>· the disk is less than</Text>{num('fullH', 1, 720, ' h')}<Text size={FS.meta}>from full</Text>
          </Group>
        </Box>
        <Paper withBorder radius="md" p="sm">
          <Group gap="sm" wrap="nowrap" align="flex-start">
            <Switch checked={s.guard} disabled={ro} onChange={(e) => setS((x) => ({ ...x, guard: e.currentTarget.checked }))} aria-label="Disk guard" mt={2} />
            <Box>
              <Group gap="xs"><Text size={FS.body} fw={600}>Disk guard: drop a forgotten slot before the disk fills</Text>
                <Badge size="xs" variant="light" color="rose" radius="sm">off by default · admins only</Badge></Group>
              <Group gap={6} mt={6} align="center">
                <Text size={FS.meta}>Only when both are true: the disk is less than</Text>{num('guardFullH', 1, 48, ' h')}
                <Text size={FS.meta}>from full, and the slot has had no reader for</Text>{num('guardIdleH', 1, 720, ' h')}
              </Group>
              <Text size={FS.meta} c="dimmed" mt={4}>
                The reader loses its place and must take a new snapshot, so this trades one reader for the whole server staying up. The slot’s name and size go into Activity.
              </Text>
            </Box>
          </Group>
        </Paper>
        <Box>
          <Text size={FS.micro} fw={650} c="dimmed" tt="uppercase" mb={4}>Never by itself: always a person, through approval</Text>
          <Text size={FS.meta} c="dimmed">Drop a slot outside the disk guard · change max_slot_wal_keep_size or wal_level · change a table’s REPLICA IDENTITY · restart a reader on another machine, which Argus does not own.</Text>
        </Box>
        {srv.settings.by && <Text size={FS.micro} c="dimmed">Last changed by {srv.settings.by}{srv.settings.at ? ` · ${relTime(srv.settings.at)}` : ''}</Text>}
        <Group justify="flex-end">
          <Button size="xs" variant="default" onClick={onClose}>{ro ? 'Close' : 'Cancel'}</Button>
          {!ro && <Button size="xs" loading={save.isPending} onClick={() => void submit()}>Save</Button>}
        </Group>
      </Stack>
    </Modal>
  )
}
