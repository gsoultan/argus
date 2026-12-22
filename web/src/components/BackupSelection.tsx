import { Alert, Box, Group, Loader, MultiSelect, SegmentedControl, Stack, Text, Tooltip, Badge } from '@mantine/core'
import { IconInfoCircle } from '@tabler/icons-react'
import { useQuery } from '@tanstack/react-query'
import { backupObjectsQuery } from '~/lib/queries'
import { FS } from '~/theme'
import type { BackupObject, BackupSelection, DatabaseObjects } from '~/types/domain'

/*
Picking what a Postgres backup holds: the whole database, or whole schemas,
tables and functions. The agent lists what the database has when the picker
opens. A table brings its data, indexes, constraints, triggers and the
sequences it owns; a schema picked whole brings everything in it. A backup of
part of a database restores into a new database only.
*/

const key = (o: BackupObject) => `${o.schema}\u0000${o.name}`
const fromKey = (k: string): BackupObject => {
  const [schema = '', ...rest] = k.split('\u0000')
  return { schema, name: rest.join('\u0000') }
}
const label = (o: BackupObject) => `${o.schema}.${o.name}`

/** Whether a selection picks anything; nothing picked is the whole database. */
export function selective(s?: BackupSelection | null): s is BackupSelection {
  return Boolean(s && ((s.schemas?.length ?? 0) + (s.tables?.length ?? 0) + (s.functions?.length ?? 0) > 0))
}

/** "2 schemas, 1 table": what a selection holds, in a few words. */
export function describeSelection(s?: BackupSelection | null): string {
  if (!selective(s)) return 'the whole database'
  const part = (n: number, one: string, many: string) => (n === 1 ? `1 ${one}` : n > 1 ? `${n} ${many}` : '')
  return [part(s.schemas?.length ?? 0, 'schema', 'schemas'), part(s.tables?.length ?? 0, 'table', 'tables'),
    part(s.functions?.length ?? 0, 'function', 'functions')].filter(Boolean).join(', ')
}

/** Every name a selection holds, one per line, for a tooltip. */
export function selectionLines(s?: BackupSelection | null): string[] {
  if (!selective(s)) return []
  return [
    ...(s.schemas ?? []).map((n) => `schema ${n} (all of it)`),
    ...(s.tables ?? []).map((o) => `table ${label(o)}`),
    ...(s.functions ?? []).map((o) => `function ${label(o)}`),
  ]
}

/** A badge for a backup of part of the database, naming what it holds on hover. */
export function SelectionBadge({ s }: { s?: BackupSelection | null }) {
  if (!selective(s)) return null
  const lines = selectionLines(s)
  return (
    <Tooltip multiline w={320} withArrow label={
      <Stack gap={2}>
        {lines.slice(0, 12).map((l) => <Text key={l} size={FS.micro}>{l}</Text>)}
        {lines.length > 12 && <Text size={FS.micro}>and {lines.length - 12} more</Text>}
        <Text size={FS.micro} c="dimmed" mt={4}>Restores into a new database only.</Text>
      </Stack>
    }>
      <Badge size="xs" variant="light" color="grape">Part: {describeSelection(s)}</Badge>
    </Tooltip>
  )
}

/** Keeps only what is in a picked schema once, so the backup does not name it twice. */
function normal(s: BackupSelection): BackupSelection | null {
  const whole = new Set(s.schemas ?? [])
  const out: BackupSelection = {
    schemas: [...whole],
    tables: (s.tables ?? []).filter((o) => !whole.has(o.schema)),
    functions: (s.functions ?? []).filter((o) => !whole.has(o.schema)),
  }
  return selective(out) ? out : null
}

/**
 * The picker. value null is the whole database. disabledWhy, when set,
 * keeps it on the whole database and says why (a differential, say).
 */
export function SelectionPicker({ databaseId, value, onChange, disabledWhy, open = true }: {
  databaseId: string
  value: BackupSelection | null
  onChange: (v: BackupSelection | null) => void
  disabledWhy?: string
  /** False while the surrounding dialog is closed: nothing is asked of the agent. */
  open?: boolean
}) {
  const picking = value !== null
  const { data, isLoading, error } = useQuery({ ...backupObjectsQuery(databaseId), enabled: open && picking && !disabledWhy })
  const set = (patch: Partial<BackupSelection>) => onChange(normal({ ...(value ?? {}), ...patch }) ?? { schemas: [], tables: [], functions: [] })
  return (
    <Stack gap="xs">
      <Group justify="space-between" wrap="nowrap">
        <Text size={FS.meta} fw={600}>What it holds</Text>
        <SegmentedControl size="xs" value={picking && !disabledWhy ? 'pick' : 'all'}
          onChange={(v) => onChange(v === 'pick' ? { schemas: [], tables: [], functions: [] } : null)}
          data={[{ label: 'The whole database', value: 'all' }, { label: 'Only what I pick', value: 'pick', disabled: Boolean(disabledWhy) }]} />
      </Group>
      {disabledWhy && <Text size={FS.micro} c="dimmed">{disabledWhy}</Text>}
      {picking && !disabledWhy && (
        isLoading ? <Group gap="xs"><Loader size="xs" /><Text size={FS.micro} c="dimmed">Asking the server what the database holds…</Text></Group>
          : error ? <Alert color="red" variant="light" p="xs">Could not list what the database holds: {(error as Error).message}</Alert>
            : data ? <Lists objects={data} value={value} set={set} /> : null
      )}
    </Stack>
  )
}

function Lists({ objects, value, set }: {
  objects: DatabaseObjects
  value: BackupSelection
  set: (patch: Partial<BackupSelection>) => void
}) {
  const whole = new Set(value.schemas ?? [])
  const group = (os: BackupObject[]) => {
    const by = new Map<string, { value: string; label: string }[]>()
    for (const o of os) {
      if (whole.has(o.schema)) continue
      const g = by.get(o.schema) ?? []
      g.push({ value: key(o), label: label(o) })
      by.set(o.schema, g)
    }
    return [...by].map(([g, items]) => ({ group: g, items }))
  }
  const nothing = !selective(value)
  return (
    <Stack gap="xs">
      <MultiSelect label="Schemas, all of them" placeholder={value.schemas?.length ? undefined : 'None'} searchable clearable
        data={objects.schemas} value={value.schemas ?? []} onChange={(v) => set({ schemas: v })}
        description="Everything in the schema: tables and their data, views, functions, types." nothingFoundMessage="No such schema" />
      <MultiSelect label="Tables" placeholder={value.tables?.length ? undefined : 'None'} searchable clearable limit={200}
        data={group(objects.tables)} value={(value.tables ?? []).map(key)} onChange={(v) => set({ tables: v.map(fromKey) })}
        description="With their data, indexes, constraints, triggers and the sequences they own; a partitioned table with its partitions."
        nothingFoundMessage="No such table" />
      <MultiSelect label="Functions" placeholder={value.functions?.length ? undefined : 'None'} searchable clearable limit={200}
        data={group(objects.functions)} value={(value.functions ?? []).map(key)} onChange={(v) => set({ functions: v.map(fromKey) })}
        description="Functions and procedures. A function a picked table's trigger or default calls comes along anyway."
        nothingFoundMessage="No such function" />
      {objects.truncated && <Text size={FS.micro} c="amber">This database holds more than the list shows; search for a name to find it.</Text>}
      <Box p="xs" style={{ border: '1px dashed var(--color-line)', borderRadius: 8 }}>
        <Group gap={6} wrap="nowrap" align="flex-start">
          <IconInfoCircle size={14} style={{ flex: 'none', marginTop: 2 }} />
          <Text size={FS.micro} c="dimmed">
            {nothing ? 'Pick at least one schema, table or function.'
              : `Holds ${describeSelection(value)}. It restores into a new database only, so nothing it leaves out can be lost. A foreign key to a table it does not hold is left out, and the backup says so.`}
          </Text>
        </Group>
      </Box>
    </Stack>
  )
}
