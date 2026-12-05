import { Anchor, Badge, Box, Group, Modal, Stack, Table, Text } from '@mantine/core'
import { IconInfoCircle } from '@tabler/icons-react'
import { absTime } from '~/components/primitives'
import { FS } from '~/theme'
import type { BackupKind, DatabaseBackup } from '~/types/domain'

/*
Backup types, in the words people use: a full is everything, a differential
the changes since the last full, an incremental the changes since the last
backup. One idea to learn: every backup is a moment you can go back to. The
type only changes how much each run saves and how many backups a restore
reads, and Argus does the reading. Design: plans/backup-types (07 is the
guide below).
*/

export const KIND_COLOR: Record<BackupKind, string> = { full: 'dark', differential: 'violet', incremental: 'azure' }
export const KIND_WORD: Record<BackupKind, string> = { full: 'Full', differential: 'Differential', incremental: 'Incremental' }
export const KIND_PLAIN: Record<BackupKind, string> = {
  full: 'Everything',
  differential: 'Changes since the last full',
  incremental: 'Changes since the last backup',
}

/** A backup's kind; an older control plane's backups are fulls. */
export const kindOf = (b: Pick<DatabaseBackup, 'kind'>): BackupKind => b.kind ?? 'full'

/** Whether the backup is of the whole server (pg_basebackup) rather than the one database. */
export const wholeServer = (b: Pick<DatabaseBackup, 'format'>) => b.format === 'physical'

/** Whether later backups can build on it: a whole-server Postgres backup, or
 *  one in SQL Server's own backup chain. */
export const chained = (b: Pick<DatabaseBackup, 'format'>) => b.format === 'physical' || b.format === 'native'

export function KindBadge({ kind, size = 'xs' }: { kind: BackupKind; size?: 'xs' | 'sm' }) {
  return (
    <Badge size={size} radius="sm" variant={kind === 'full' ? 'filled' : 'light'} color={KIND_COLOR[kind]}>
      {KIND_WORD[kind]}
    </Badge>
  )
}

/** The span a SQL Server log backup (STOPAT) or a MySQL binary log backup
 *  (--stop-datetime) can be stopped inside: after
 *  the backup it builds on started, up to when it finished. Null for any
 *  other backup. */
export function stopWindow(backups: DatabaseBackup[], b: DatabaseBackup): { from: string; to: string } | null {
  if (b.format !== 'native' || kindOf(b) !== 'incremental' || !b.baseId) return null
  const base = backups.find((x) => x.id === b.baseId)
  if (!base) return null
  return { from: base.startedAt, to: b.finishedAt ?? b.startedAt }
}

/** Whether a moment (a datetime-local value, the viewer's time) is inside
 *  the window, as the ISO time the control plane takes. */
export function stopAtCheck(w: { from: string; to: string }, localValue: string): { ok: boolean; iso?: string; why?: string } {
  const t = new Date(localValue)
  if (!localValue || Number.isNaN(t.getTime())) return { ok: false, why: 'Choose a date and time.' }
  const iso = new Date(Math.floor(t.getTime() / 1000) * 1000).toISOString().replace('.000Z', 'Z')
  if (t.getTime() <= new Date(w.from).getTime() || t.getTime() > new Date(w.to).getTime()) {
    return { ok: false, why: `Pick a moment between ${absTime(w.from)} and ${absTime(w.to)}; another backup covers the rest.` }
  }
  return { ok: true, iso }
}

/** The backups a restore of b reads, the full first, by following what each builds on. */
export function chainOf(backups: DatabaseBackup[], b: DatabaseBackup): { parts: DatabaseBackup[]; missing: boolean } {
  const byId = new Map(backups.map((x) => [x.id, x]))
  const parts = [b]
  let cur = b
  while (cur.baseId) {
    const base = byId.get(cur.baseId)
    if (!base || base.state !== 'done' || parts.length > 400) return { parts, missing: true }
    parts.unshift(base)
    cur = base
  }
  return { parts, missing: false }
}

const DAY = new Intl.DateTimeFormat(undefined, { weekday: 'short' })
const TIME = new Intl.DateTimeFormat(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' })

/** "Thu's full backup + the changes of Fri and Sat = orders as it was on Sat 02:00". */
export function restoreSentence(parts: DatabaseBackup[], dbname: string): string {
  const last = parts[parts.length - 1]
  if (!last) return ''
  const moment = TIME.format(new Date(last.startedAt))
  if (parts.length === 1) return `The ${kindOf(last) === 'full' ? 'full backup' : 'backup'} of ${moment} = ${dbname} as it was then`
  const full = DAY.format(new Date((parts[0] ?? last).startedAt))
  const days = parts.slice(1).map((p) => DAY.format(new Date(p.startedAt)))
  const uniq = days.filter((d, i) => days.indexOf(d) === i)
  const list = uniq.length === 1 ? uniq[0] : `${uniq.slice(0, -1).join(', ')} and ${uniq[uniq.length - 1]}`
  return `${full}’s full backup + the changes of ${list} = ${dbname} as it was on ${moment}`
}

/* ── The week picture: bar height is size ───────────────────────────────── */

const BAR: Record<BackupKind, string> = {
  full: 'var(--mantine-color-dark-7)', differential: 'var(--mantine-color-violet-5)', incremental: 'var(--mantine-color-azure-5)',
}

export interface WeekBar { kind: BackupKind; label: string; size: number; read?: boolean; missing?: boolean }

/** Bars over days: a full, then what builds on it. Faded bars are not read; a red one is missing. */
export function WeekPicture({ bars, height = 30, labels = true }: { bars: WeekBar[]; height?: number; labels?: boolean }) {
  const max = Math.max(1, ...bars.map((b) => b.size))
  return (
    <Box>
      <Group gap={4} align="flex-end" wrap="nowrap" style={{ height }}>
        {bars.map((b, i) => (
          <Box key={i} style={{
            flex: 1, height: Math.max(4, Math.round((b.size / max) * height)), borderRadius: 3,
            background: b.missing ? 'var(--mantine-color-rose-6)' : BAR[b.kind], opacity: b.read === false ? 0.25 : 1,
          }} aria-label={`${KIND_WORD[b.kind]} ${b.label}${b.read === false ? ', not needed' : ''}${b.missing ? ', missing' : ''}`} />
        ))}
      </Group>
      {labels && (
        <Group gap={4} wrap="nowrap" mt={2}>
          {bars.map((b, i) => <Text key={i} size="10px" c="dimmed" ta="center" style={{ flex: 1 }}>{b.label}</Text>)}
        </Group>
      )}
    </Box>
  )
}

/** The example weeks the guide and the type cards draw. */
export const EXAMPLE_WEEK: Record<BackupKind, WeekBar[]> = {
  full: ['Thu', 'Fri', 'Sat', 'Sun'].map((label) => ({ kind: 'full' as const, label, size: 10 })),
  differential: [{ kind: 'full', label: 'Thu', size: 10 }, { kind: 'differential', label: 'Fri', size: 2 },
    { kind: 'differential', label: 'Sat', size: 3 }, { kind: 'differential', label: 'Sun', size: 4 }],
  incremental: [{ kind: 'full', label: 'Thu', size: 10 }, { kind: 'incremental', label: 'Fri', size: 1 },
    { kind: 'incremental', label: 'Sat', size: 1 }, { kind: 'incremental', label: 'Sun', size: 1 }],
}

/** The actual backups a restore reads, as bars. */
export function partsBars(parts: DatabaseBackup[], missing: boolean): WeekBar[] {
  const bars: WeekBar[] = parts.map((p) => ({ kind: kindOf(p), label: DAY.format(new Date(p.startedAt)), size: p.bytes }))
  if (missing) bars.unshift({ kind: 'full', label: '?', size: Math.max(1, ...parts.map((p) => p.bytes)), missing: true })
  return bars
}

/* ── How backup types work (07) ─────────────────────────────────────────── */

const WEEK = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun']

function guideWeek(kind: BackupKind, readsUpTo: number): WeekBar[] {
  return WEEK.map((label, i) => {
    const k: BackupKind = i === 0 || kind === 'full' ? 'full' : kind
    const size = k === 'full' ? 10 : kind === 'differential' ? 1 + i : 1
    let read = i <= readsUpTo
    if (kind === 'full') read = i === readsUpTo
    if (kind === 'differential') read = i === 0 || i === readsUpTo
    return { kind: k, label, size, read }
  })
}

const GUIDE: { kind: BackupKind; reads: string; what: string }[] = [
  { kind: 'full', what: 'Saves everything, every time.', reads: 'To go back to Thursday, Argus reads 1 backup: Thursday’s.' },
  { kind: 'differential', what: 'Saves what changed since the last full. It grows each day until the next full.', reads: 'To go back to Thursday, Argus reads 2 backups: Monday’s full and Thursday’s differential.' },
  { kind: 'incremental', what: 'Saves what changed since the backup before it. Each one is small.', reads: 'To go back to Thursday, Argus reads 4 backups: Monday’s full and each day’s changes up to Thursday.' },
]

export function BackupTypesGuide({ opened, onClose }: { opened: boolean; onClose: () => void }) {
  return (
    <Modal opened={opened} onClose={onClose} title="How backup types work" size="lg" centered>
      <Stack gap="md">
        <Text size={FS.body}>
          <b>Every backup is a moment you can go back to.</b> The type only changes how much is saved each time, and how many backups a
          restore reads. Argus does that reading for you: you pick the moment, it puts the backups together.
        </Text>
        {GUIDE.map((g) => (
          <Box key={g.kind} p="sm" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
            <Group gap="xs" mb={4}><KindBadge kind={g.kind} /><Text fw={600} size={FS.body}>{KIND_PLAIN[g.kind]}</Text></Group>
            <Text size={FS.meta} c="dimmed" mb="xs">{g.what}</Text>
            <WeekPicture bars={guideWeek(g.kind, 3)} height={28} />
            <Text size={FS.meta} mt="xs">{g.reads}</Text>
          </Box>
        ))}
        <Table verticalSpacing={4} fz={FS.meta} withTableBorder>
          <Table.Thead><Table.Tr><Table.Th /><Table.Th>Full</Table.Th><Table.Th>Differential</Table.Th><Table.Th>Incremental</Table.Th></Table.Tr></Table.Thead>
          <Table.Tbody>
            <Table.Tr><Table.Td c="dimmed">Backing up</Table.Td><Table.Td>slowest</Table.Td><Table.Td>faster</Table.Td><Table.Td>fastest</Table.Td></Table.Tr>
            <Table.Tr><Table.Td c="dimmed">Space</Table.Td><Table.Td>most</Table.Td><Table.Td>grows through the week</Table.Td><Table.Td>least</Table.Td></Table.Tr>
            <Table.Tr><Table.Td c="dimmed">Restoring</Table.Td><Table.Td>1 backup</Table.Td><Table.Td>2 backups</Table.Td><Table.Td>the full and every change since</Table.Td></Table.Tr>
            <Table.Tr><Table.Td c="dimmed">Good for</Table.Td><Table.Td>small databases</Table.Td><Table.Td>a quick restore with less space</Table.Td><Table.Td>big databases on small servers</Table.Td></Table.Tr>
          </Table.Tbody>
        </Table>
        <Text size={FS.meta} c="dimmed">
          On Postgres, differentials and incrementals need Postgres 17 or later and back up the whole server (every database on it), because
          that is how Postgres takes them. A restore rebuilds the server beside the live one and copies out just this database. A full can
          also be of this database alone, which restores into any Postgres version.
        </Text>
        <Text size={FS.meta} c="dimmed">
          On SQL Server, a differential is BACKUP DATABASE WITH DIFFERENTIAL and an incremental is a log backup (BACKUP LOG), which needs the
          FULL recovery model. A restore applies the full and then each backup after it, in order.
        </Text>
      </Stack>
    </Modal>
  )
}

export function GuideLink({ onOpen }: { onOpen: () => void }) {
  return (
    <Anchor component="button" type="button" size={FS.meta} onClick={onOpen}>
      <Group gap={4} wrap="nowrap"><IconInfoCircle size={14} />How do these differ?</Group>
    </Anchor>
  )
}

/** "today 02:00" for a button: when the base of the next backup was taken. */
export function since(b?: DatabaseBackup): string {
  return b ? absTime(b.startedAt) : ''
}
