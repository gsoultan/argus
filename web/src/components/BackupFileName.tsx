import { Badge, Button, Code, Group, Stack, Text, TextInput, Tooltip } from '@mantine/core'
import { FS } from '~/theme'
import type { BackupKind, BackupSchedule, Database } from '~/types/domain'

/**
 * The schedule's file name pattern: what the copy of a backup that leaves the
 * server is called, in the control plane's storage or a backup destination.
 * Mirrors control/backup_name.go, which is what decides; this is the preview.
 */

export const NAME_PLACEHOLDERS: { token: string; what: string }[] = [
  { token: 'db', what: 'database name' },
  { token: 'type', what: 'full, diff, incr, or part for a selective full' },
  { token: 'YYYYMMDD', what: 'date, 20261223' },
  { token: 'HHmmss', what: 'time, 020000' },
  { token: 'YYYY', what: 'year' },
  { token: 'MM', what: 'month' },
  { token: 'DD', what: 'day' },
  { token: 'HH', what: 'hour, 00-23' },
  { token: 'mm', what: 'minute' },
  { token: 'ss', what: 'second' },
  { token: 'YY', what: 'year, two digits' },
  { token: 'server', what: 'server name' },
  { token: 'engine', what: 'postgres, mssql, mysql, clickhouse, mongodb' },
  { token: 'id', what: "the backup's id, 8 characters" },
]

const KNOWN = new Set(NAME_PLACEHOLDERS.map((p) => p.token))
const TOKEN = /\{([A-Za-z]+)\}/g
const MAX = 160

export const NAME_PRESETS = [
  '{db}_{type}_{YYYYMMDD}_{HHmmss}',
  '{db}/{YYYY}/{MM}/{db}_{type}_{YYYYMMDD}_{HHmmss}',
  '{server}_{db}_{type}_{YYYY}-{MM}-{DD}_{HH}{mm}',
]

/** Why a pattern cannot be saved, or null. '' is Argus's own naming. */
export function namePatternError(p: string): string | null {
  if (p === '') return null
  if (p.length > MAX) return `up to ${MAX} characters`
  for (const m of p.matchAll(TOKEN)) {
    if (!KNOWN.has(m[1] ?? '')) return `{${m[1]}} is not a placeholder`
  }
  const lit = p.replace(TOKEN, 'x')
  if (!/^[A-Za-z0-9_.\-/]*$/.test(lit)) return 'letters, digits, _ - . and / besides the placeholders'
  if (p.startsWith('/') || p.endsWith('/') || p.includes('//')) return 'a folder needs a name on both sides of each /'
  if (lit.split('/').some((s) => s.startsWith('.'))) return 'a file or folder name cannot start with a dot'
  if (!/\{[A-Za-z]+\}/.test(p)) return 'add a placeholder such as {YYYYMMDD}, or every backup gets the same name'
  return null
}

const clean = (s: string) => s.replace(/[^A-Za-z0-9_-]+/g, '_').replace(/^_+|_+$/g, '').slice(0, 63) || 'x'
const pad = (n: number, w = 2) => String(n).padStart(w, '0')

export function typeWord(kind: BackupKind, partial = false): string {
  if (kind === 'differential') return 'diff'
  if (kind === 'incremental') return 'incr'
  return partial ? 'part' : 'full'
}

/** The name pattern gives a backup, without the extension. */
export function renderBackupName(p: string, v: { db: string; server: string; engine: string; type: string; id: string; at: Date }): string {
  const t = v.at
  const vals: Record<string, string> = {
    db: clean(v.db), server: clean(v.server), engine: clean(v.engine), type: v.type, id: clean(v.id.replace(/-/g, '').slice(0, 8)),
    YYYYMMDD: `${t.getFullYear()}${pad(t.getMonth() + 1)}${pad(t.getDate())}`,
    HHmmss: `${pad(t.getHours())}${pad(t.getMinutes())}${pad(t.getSeconds())}`,
    YYYY: String(t.getFullYear()), YY: pad(t.getFullYear() % 100), MM: pad(t.getMonth() + 1), DD: pad(t.getDate()),
    HH: pad(t.getHours()), mm: pad(t.getMinutes()), ss: pad(t.getSeconds()),
  }
  return p.replace(TOKEN, (_, k: string) => vals[k] ?? '')
}

/** One example per kind the schedule takes, at the time it is set for. */
function examples(s: BackupSchedule, db: Database, partial: boolean): { kind: string; name: string }[] {
  const at = (h: number, m: number) => { const d = new Date(); d.setHours(h, m, 0, 0); return d }
  const v = { db: db.dbname, server: db.hostname, engine: db.engine, id: '3f9c2a71' }
  const out = [{ kind: partial ? 'Selective full' : 'Full', name: renderBackupName(s.namePattern ?? '', { ...v, type: typeWord('full', partial), at: at(s.atHour, s.atMinute) }) }]
  if ((s.diffEvery ?? 'off') !== 'off') out.push({ kind: 'Differential', name: renderBackupName(s.namePattern ?? '', { ...v, type: 'diff', at: at(s.diffHour ?? 2, s.diffMinute ?? 0) }) })
  if ((s.incrEvery ?? 'off') !== 'off') out.push({ kind: 'Incremental', name: renderBackupName(s.namePattern ?? '', { ...v, type: 'incr', at: at(s.incrHour ?? 2, s.incrMinute ?? 0) }) })
  return out
}

/** The pattern's text box, its placeholders and the suggested patterns. */
function PatternInput({ value, onChange, presets, description, placeholder = "Argus's own: the backup's id" }: {
  value: string; onChange: (pattern: string) => void; presets: string[]; description: string; placeholder?: string
}) {
  const err = namePatternError(value)
  const insert = (token: string) => onChange(`${value}{${token}}`)
  return (
    <>
      <TextInput label="File name" placeholder={placeholder} value={value}
        styles={{ input: { fontFamily: 'var(--mantine-font-family-monospace)' } }}
        onChange={(e) => onChange(e.currentTarget.value.trim())} error={err ?? undefined} maxLength={MAX}
        rightSection={<Text size={FS.micro} c="dimmed">.argusdump</Text>} rightSectionWidth={84}
        description={description} />
      <Group gap={4}>
        {NAME_PLACEHOLDERS.map((ph) => (
          <Tooltip key={ph.token} label={ph.what} withArrow>
            <Badge component="button" type="button" variant="light" color="slate" radius="sm" tt="none" style={{ cursor: 'pointer', fontFamily: 'var(--mantine-font-family-monospace)' }}
              onClick={() => insert(ph.token)} aria-label={`Add {${ph.token}}`}>{`{${ph.token}}`}</Badge>
          </Tooltip>
        ))}
      </Group>
      <Group gap={4}>
        <Text size={FS.micro} c="dimmed">Try</Text>
        {presets.map((x) => (
          <Button key={x} size="compact-xs" variant={value === x ? 'light' : 'subtle'} ff="monospace" onClick={() => onChange(x)}>{x}</Button>
        ))}
        {value !== '' && <Button size="compact-xs" variant="subtle" color="slate" onClick={() => onChange('')}>Argus's own</Button>}
      </Group>
    </>
  )
}

export function FileNameField({ s, db, partial, where, onChange }: {
  s: BackupSchedule; db: Database; partial: boolean; where: string; onChange: (pattern: string) => void
}) {
  const p = s.namePattern ?? ''
  const err = namePatternError(p)
  const noDb = p !== '' && !p.includes('{db}')
  const noType = p !== '' && !p.includes('{type}') && ((s.diffEvery ?? 'off') !== 'off' || (s.incrEvery ?? 'off') !== 'off')
  return (
    <Stack gap={6}>
      <PatternInput value={p} onChange={onChange} presets={NAME_PRESETS}
        description="Placeholders are filled in when each backup starts, by the control plane's clock." />
      <Stack gap={2} aria-label="File name preview" p="xs" style={{ border: '1px solid var(--color-line)', borderRadius: 6 }}>
        <Text size={FS.micro} c="dimmed">In {where}, backups taken today at their scheduled times would be called:</Text>
        {p === '' || err
          ? <Text size={FS.meta} ff="monospace">backups/{db.id.slice(0, 8)}…/3f9c2a71-….argusdump</Text>
          : examples(s, db, partial).map((x) => (
            <Group key={x.kind} gap="xs" wrap="nowrap">
              <Text size={FS.micro} c="dimmed" w={92}>{x.kind}</Text>
              <Code style={{ wordBreak: 'break-all' }}>{x.name}.argusdump</Code>
            </Group>
          ))}
        {noDb && <Text size={FS.micro} c="amber">Without {'{db}'}, two databases sent to the same place can be told apart only by time.</Text>}
        {noType && <Text size={FS.micro} c="amber">Without {'{type}'}, fulls, differentials and incrementals look alike.</Text>}
        <Text size={FS.micro} c="dimmed">
          A name already in use there is never overwritten: Argus adds the backup's id, as in <Code>…_3f9c2a71</Code>.
          Backups started by hand are named the same way unless Back up now is given a name of its own.
          The copy on {db.hostname} itself keeps Argus's own name.
        </Text>
      </Stack>
    </Stack>
  )
}

/** Suggestions for a backup started by hand. */
export const NOW_PRESETS = [
  '{db}_{type}_{YYYYMMDD}_{HHmmss}',
  '{db}_manual_{YYYYMMDD}_{HHmmss}',
  '{db}/{YYYY}/{MM}/{db}_{type}_{YYYYMMDD}_{HHmmss}',
]

/**
 * The file name of one backup started now. It starts as the schedule's
 * pattern; changing it names this backup only.
 */
export function BackupNowFileName({ db, value, schedulePattern, kind, partial, where, onChange }: {
  db: Database; value: string; schedulePattern: string; kind: BackupKind; partial: boolean; where: string
  onChange: (pattern: string) => void
}) {
  const err = namePatternError(value)
  const presets = [...new Set([...(schedulePattern ? [schedulePattern] : []), ...NOW_PRESETS])]
  const name = value === '' || err ? null
    : renderBackupName(value, { db: db.dbname, server: db.hostname, engine: db.engine, id: '3f9c2a71', type: typeWord(kind, partial), at: new Date() })
  return (
    <Stack gap={6}>
      <PatternInput value={value} onChange={onChange} presets={presets}
        description={value === schedulePattern ? "The schedule's file name. Change it to name this backup only; the schedule keeps its own."
          : 'For this backup only. Placeholders are filled in when it starts, by the control plane\'s clock.'} />
      <Group gap="xs" wrap="nowrap" aria-label="File name preview" p="xs" style={{ border: '1px solid var(--color-line)', borderRadius: 6 }}>
        <Text size={FS.micro} c="dimmed" style={{ flex: 'none' }}>In {where}, about:</Text>
        {name ? <Code style={{ wordBreak: 'break-all' }}>{name}.argusdump</Code>
          : <Text size={FS.meta} ff="monospace">backups/{db.id.slice(0, 8)}…/3f9c2a71-….argusdump</Text>}
      </Group>
    </Stack>
  )
}
