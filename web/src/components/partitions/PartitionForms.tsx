import { useEffect, useMemo, useState } from 'react'
import {
  Alert, Badge, Box, Button, Group, Loader, Modal, NumberInput, Paper, SegmentedControl, Select, SimpleGrid, Stack, Switch, Text, TextInput, Textarea,
} from '@mantine/core'
import { IconAlertTriangle } from '@tabler/icons-react'
import { FS, INK } from '~/theme'
import { Steps } from '~/components/indexes/IndexForms'
import {
  blankSpec, lastUpper, parseLists, ranges, splitDate, startOf, stepOf, today, valueKind,
  type Plan, type PtSpec, type PtTable, type Unit,
} from '~/lib/partitions/model'
import type { PtDialect, PtFacts } from '~/lib/partitions/dialect'
import { pgAttach } from '~/lib/partitions/postgres'

/*
The Partitions page's dialogs. Each one only ever builds a Plan from the
engine's dialect and shows it: what happens, what to know first, what stops
it, and the exact statements. Running it goes through the session as the
person's own role, recorded, and waits for approval where the database's
changes need it; "Open in Query" puts the same statements in a tab instead.
A plan that removes rows asks for the name to be typed first.
*/

export type RunPlan = (p: Plan) => Promise<string | null>

export interface FormCommon {
  needsApproval: boolean
  onRun: RunPlan
  onDone: () => void
  onClose: () => void
  onOpenSql?: (sql: string, name: string) => void
  narrow?: boolean
}

const mono = { fontFamily: 'var(--font-mono)' }

/** What a plan says before its statements: why, warnings, refusal. */
export function PlanFacts({ plan }: { plan: Plan }) {
  return (
    <Stack gap={6}>
      {plan.why && <Text size={FS.meta}>{plan.why}</Text>}
      {plan.refusal && (
        <Alert color="rose" variant="light" p="xs" role="alert">
          <Text size={FS.meta}><Text span fw={600}>Argus won’t run this. </Text>{plan.refusal}</Text>
        </Alert>
      )}
      {plan.warnings?.map((w) => (
        <Group key={w} gap={6} wrap="nowrap" align="flex-start">
          <IconAlertTriangle size={14} color="var(--mantine-color-amber-6)" style={{ flex: 'none', marginTop: 2 }} aria-label="Check" />
          <Text size={FS.meta}>{w}</Text>
        </Group>
      ))}
    </Stack>
  )
}

/** The statements, the typed name when rows go, and the buttons. */
export function PlanFooter({ plan, title, verb, confirmWord, ...c }: FormCommon & { plan: Plan; title: string; verb: string; confirmWord?: string }) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [typed, setTyped] = useState('')
  const n = plan.steps.length
  const needWord = plan.destructive && confirmWord
  const ok = n > 0 && !plan.refusal && (!needWord || typed.trim() === confirmWord)
  const go = async () => {
    setBusy(true); setError(null)
    try {
      const e = await c.onRun(plan)
      if (e) { setError(e); return }
      c.onDone(); c.onClose()
    } finally { setBusy(false) }
  }
  return (
    <Stack gap="sm">
      {n > 0 && (
        <Box>
          <Text size={FS.micro} c="dimmed" mb={4}>What runs · {n} {n === 1 ? 'statement' : 'statements'}</Text>
          <Steps steps={plan.steps} />
        </Box>
      )}
      {needWord && n > 0 && !plan.refusal && (
        <TextInput label={<>Type <Text span fw={700} style={mono}>{confirmWord}</Text> to confirm</>} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} styles={{ input: mono }} autoComplete="off" data-autofocus />
      )}
      {error && <Alert color="rose" variant="light" p="xs" role="alert"><Text size={FS.meta}>It did not run: {error}</Text></Alert>}
      <Group justify="space-between" gap="sm" wrap="wrap">
        <Text size={FS.micro} c="dimmed" style={{ flex: 1, minWidth: 200 }}>
          {n > 1 ? `${n} statements, run as you, recorded.` : 'Runs as you, recorded.'}
          {plan.undo?.some((u) => /ROLLBACK/i.test(u)) ? ' If one fails, everything before it is undone.' : n > 1 ? ' If one fails, the ones after it do not run.' : ''}
          {c.needsApproval ? ' Waits for approval like a typed statement, one approval for all.' : ''}
        </Text>
        <Group gap="xs">
          {c.onOpenSql && n > 0 && (
            <Button variant="subtle" size="sm" onClick={() => { c.onOpenSql!(plan.steps.map((s) => s.sql).join('\n'), title); c.onClose() }}>Open in Query</Button>
          )}
          <Button variant="default" size="sm" onClick={c.onClose}>Cancel</Button>
          <Button size="sm" color={plan.destructive ? 'rose' : undefined} loading={busy} disabled={!ok} onClick={() => void go()}>
            {c.needsApproval ? `Ask to ${verb.toLowerCase()}` : verb}
          </Button>
        </Group>
      </Group>
    </Stack>
  )
}

/** Any one change, shown as its plan. */
export function PlanReview({ title, plan, verb, confirmWord, intro, ...c }: FormCommon & { title: string; plan: Plan; verb: string; confirmWord?: string; intro?: React.ReactNode }) {
  return (
    <Modal opened onClose={c.onClose} title={<Text fw={600}>{title}</Text>} size={c.narrow ? '100%' : 680} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        {intro}
        <PlanFacts plan={plan} />
        <PlanFooter {...c} plan={plan} title={title} verb={verb} confirmWord={confirmWord} />
      </Stack>
    </Modal>
  )
}

const UNITS: { value: Unit | 'number'; label: string }[] = [
  { value: 'day', label: 'A day' }, { value: 'week', label: 'A week' }, { value: 'month', label: 'A month' }, { value: 'year', label: 'A year' },
]

/** The fields that lay out ranges: where they start, how wide, how many. */
function RangeFields({ s, set, numeric, showEdges, dialect, onlyWidth }: { s: PtSpec; set: (p: Partial<PtSpec>) => void; numeric: boolean; showEdges: boolean; dialect: PtDialect; onlyWidth?: boolean }) {
  if (onlyWidth) {
    return numeric
      ? <NumberInput label="Each partition holds" size="sm" min={1} value={s.step} onChange={(v) => set({ step: Number(v) || 0 })} description="values of the key" w={260} />
      : <Select label="Each partition holds" size="sm" allowDeselect={false} data={UNITS} value={s.unit} onChange={(v) => set({ unit: (v as Unit) ?? 'month' })} w={260}
          description="ClickHouse makes each partition when its first row arrives." />
  }
  return <RangeLayout s={s} set={set} numeric={numeric} showEdges={showEdges} dialect={dialect} />
}

function RangeLayout({ s, set, numeric, showEdges, dialect }: { s: PtSpec; set: (p: Partial<PtSpec>) => void; numeric: boolean; showEdges: boolean; dialect: PtDialect }) {
  const preview = useMemo(() => ranges(s.from, Math.min(s.count, 500), s.unit, s.step), [s.from, s.count, s.unit, s.step])
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, sm: 3 }} spacing="sm">
        {numeric
          ? <NumberInput label="Each range holds" size="sm" min={1} value={s.step} onChange={(v) => set({ step: Number(v) || 0 })} description="values of the key" />
          : <Select label="Each partition holds" size="sm" allowDeselect={false} data={UNITS} value={s.unit}
              onChange={(v) => set({ unit: (v as Unit) ?? 'month', from: startOf(s.from, (v as Unit) ?? 'month') })} />}
        <TextInput label="First one starts at" size="sm" value={s.from} onChange={(e) => set({ from: e.currentTarget.value })} styles={{ input: mono }}
          error={!numeric && s.from && !splitDate(s.from) ? 'YYYY-MM-DD' : undefined} />
        <NumberInput label="How many" size="sm" min={1} max={500} value={s.count} onChange={(v) => set({ count: Number(v) || 0 })} />
      </SimpleGrid>
      {preview.length > 0 && (
        <Text size={FS.micro} c="dimmed">
          {preview.length === 1 ? `${preview[0]!.from} up to ${preview[0]!.to}` : `${preview[0]!.from} up to ${preview[preview.length - 1]!.to}, in ${preview.length} partitions`}
        </Text>
      )}
      {showEdges && (
        <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
          <Switch checked={s.before} onChange={(e) => set({ before: e.currentTarget.checked })} label="A partition for older rows"
            description={`Everything before ${s.from}, so existing rows have somewhere to go.`} />
          <Switch checked={s.after} onChange={(e) => set({ after: e.currentTarget.checked })} label={`A ${dialect.catchWord}`}
            description="Everything no range takes, so an insert never fails on its key. Keep adding ranges anyway." />
        </SimpleGrid>
      )}
    </Stack>
  )
}

// ---- Add partitions to a partitioned table ----

export function AddForm({ t, dialect, ...c }: FormCommon & { t: PtTable; dialect: PtDialect }) {
  const numeric = valueKind(t.keyType) === 'number'
  const unit = stepOf(t) ?? (numeric ? 'number' : 'month')
  const last = lastUpper(t)
  const width = unit === 'number' && last ? Math.max(1, Number(last) - Number(t.partitions.filter((p) => p.to !== undefined && !p.catchAll).slice(-1)[0]?.from ?? 0)) : 1000000
  const [s, setS] = useState<PtSpec>(blankSpec({ unit, step: width, from: last ?? (numeric ? '0' : startOf(today(), unit === 'number' ? 'month' : unit)), count: unit === 'day' ? 30 : unit === 'week' ? 8 : unit === 'year' ? 2 : 6 }))
  const [list, setList] = useState({ name: '', values: '' })
  const [buckets, setBuckets] = useState(2)
  const set = (p: Partial<PtSpec>) => setS((x) => ({ ...x, ...p }))
  const isRange = t.method === 'range' && !!dialect.addRanges
  const plan: Plan = isRange
    ? dialect.addRanges!(t, ranges(s.from, s.count, s.unit, s.step))
    : t.method === 'list' && dialect.addList
      ? (list.name.trim() && list.values.trim() ? dialect.addList(t, list.name.trim(), list.values.split(',').map((v) => v.trim()).filter(Boolean)) : { steps: [] })
      : (t.method === 'hash' || t.method === 'key') && dialect.addBuckets ? dialect.addBuckets(t, buckets)
        : { steps: [], refusal: t.method === 'hash' ? 'Postgres cannot add buckets to a table split by hash: the number is fixed. Split it again with more.' : 'This table’s partitions are not added by hand.' }
  return (
    <Modal opened onClose={c.onClose} title={<Text fw={600}>Add partitions to {t.key}</Text>} size={c.narrow ? '100%' : 720} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        <Text size={FS.meta} c="dimmed">Split by {t.method} on <Text span style={mono}>{t.keyText}</Text>{last ? `; the last range ends at ${last}` : ''}.</Text>
        {isRange && <RangeFields s={s} set={set} numeric={s.unit === 'number'} showEdges={false} dialect={dialect} />}
        {t.method === 'list' && dialect.addList && (
          <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
            <TextInput label="Partition name" size="sm" value={list.name} onChange={(e) => setList({ ...list, name: e.currentTarget.value })} styles={{ input: mono }}
              placeholder={dialect.engine === 'postgres' ? `${t.name}_eu` : 'p_eu'} />
            <TextInput label="Values, separated by commas" size="sm" value={list.values} onChange={(e) => setList({ ...list, values: e.currentTarget.value })} styles={{ input: mono }} placeholder="de, fr, nl" />
          </SimpleGrid>
        )}
        {(t.method === 'hash' || t.method === 'key') && dialect.addBuckets && (
          <NumberInput label="Buckets to add (a negative number merges some away)" size="sm" value={buckets} onChange={(v) => setBuckets(Number(v) || 0)} w={320} />
        )}
        <PlanFacts plan={plan} />
        <PlanFooter {...c} plan={plan} title={`Add partitions to ${t.name}`} verb="Add" />
      </Stack>
    </Modal>
  )
}

// ---- Attach (Postgres) ----

export function AttachForm({ t, ...c }: FormCommon & { t: PtTable }) {
  const [name, setName] = useState('')
  const [from, setFrom] = useState(lastUpper(t) ?? '')
  const [to, setTo] = useState('')
  const [values, setValues] = useState('')
  const [catchAll, setCatchAll] = useState(false)
  const plan = name.trim()
    ? pgAttach(t, name, { from, to, values: values.split(',').map((v) => v.trim()).filter(Boolean), catchAll })
    : { steps: [] }
  return (
    <Modal opened onClose={c.onClose} title={<Text fw={600}>Attach a table to {t.key}</Text>} size={c.narrow ? '100%' : 680} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        <Text size={FS.meta} c="dimmed">An existing table with the same columns becomes a partition, with its rows. A detached partition is attached back this way.</Text>
        <TextInput label="Table" size="sm" value={name} onChange={(e) => setName(e.currentTarget.value)} styles={{ input: mono }} placeholder={`${t.schema ?? 'public'}.${t.name}_2024_01`} data-autofocus />
        {t.method !== 'hash' && <Switch checked={catchAll} onChange={(e) => setCatchAll(e.currentTarget.checked)} label="As the default partition" />}
        {!catchAll && t.method === 'range' && (
          <SimpleGrid cols={2} spacing="sm">
            <TextInput label="From (inclusive)" size="sm" value={from} onChange={(e) => setFrom(e.currentTarget.value)} styles={{ input: mono }} />
            <TextInput label="Up to (exclusive)" size="sm" value={to} onChange={(e) => setTo(e.currentTarget.value)} styles={{ input: mono }} />
          </SimpleGrid>
        )}
        {!catchAll && t.method === 'list' && (
          <TextInput label="Values, separated by commas" size="sm" value={values} onChange={(e) => setValues(e.currentTarget.value)} styles={{ input: mono }} />
        )}
        <PlanFacts plan={plan} />
        <PlanFooter {...c} plan={plan} title={`Attach to ${t.name}`} verb="Attach" />
      </Stack>
    </Modal>
  )
}

// ---- Split an existing table, or create a new partitioned one ----

/** The type a column line gives its column: "created_at timestamptz NOT NULL" → timestamptz. */
export function lineType(lines: string[], column: string): string | undefined {
  for (const l of lines) {
    const m = /^\s*("(?:[^"]|"")+"|`(?:[^`]|``)+`|\[[^\]]+\]|[^\s,]+)\s+(.+?)\s*$/.exec(l)
    if (!m) continue
    const name = m[1]!.replace(/^["`[]|["`\]]$/g, '')
    if (name !== column) continue
    const t = /^((?:Nullable|LowCardinality)\([^)]*\)|[A-Za-z][\w ]*?(?:\([^)]*\))?)(?=\s+(?:NOT|NULL|PRIMARY|DEFAULT|REFERENCES|UNIQUE|CHECK|GENERATED|IDENTITY|COLLATE|CODEC)\b|\s*$)/i.exec(m[2]!)
    return (t?.[1] ?? m[2]!.split(/\s+/)[0])!.trim()
  }
  return undefined
}

export function SplitForm({ t, dialect, collect, initial, schema, ...c }: FormCommon & {
  /** The table to split; absent to create a new one. */
  t?: PtTable
  dialect: PtDialect
  collect: Parameters<PtDialect['readFacts']>[0]
  initial?: Partial<PtSpec>
  /** The schema a new table goes in. */
  schema?: string
}) {
  const [facts, setFacts] = useState<PtFacts | null>(null)
  const [factsError, setFactsError] = useState<string | null>(null)
  const [s, setS] = useState<PtSpec>(() => blankSpec({ method: dialect.methods[0]!.value, after: dialect.engine === 'mysql' ? false : !t, ...initial }))
  const [listText, setListText] = useState('')
  const [name, setName] = useState('')
  const [colText, setColText] = useState(dialect.engine === 'clickhouse'
    ? 'id UInt64\ncreated_at DateTime\nbody String'
    : dialect.engine === 'mssql' ? 'id bigint NOT NULL\ncreated_at datetime2 NOT NULL\nbody nvarchar(max)'
      : dialect.engine === 'mysql' ? 'id bigint NOT NULL AUTO_INCREMENT\ncreated_at datetime NOT NULL\nbody text\nPRIMARY KEY (id, created_at)'
        : 'id bigint GENERATED ALWAYS AS IDENTITY\ncreated_at timestamptz NOT NULL\nbody text\nPRIMARY KEY (id, created_at)')
  const [orderBy, setOrderBy] = useState('')
  const set = (p: Partial<PtSpec>) => setS((x) => ({ ...x, ...p }))

  useEffect(() => {
    if (!t) return
    let live = true
    dialect.readFacts(collect, t).then((f) => { if (live) setFacts(f) }, (e: unknown) => { if (live) setFactsError(e instanceof Error ? e.message : String(e)) })
    return () => { live = false }
  }, [t, dialect, collect])

  const lines = colText.split('\n').map((l) => l.trim().replace(/,$/, '')).filter(Boolean)
  const columns = t ? facts?.columns ?? [] : lines.map((l) => /^\s*("(?:[^"]|"")+"|`(?:[^`]|``)+`|\[[^\]]+\]|[^\s,(]+)\s+/.exec(l)?.[1]?.replace(/^["`[]|["`\]]$/g, '')).filter((x): x is string => !!x && !/^(PRIMARY|UNIQUE|CONSTRAINT|FOREIGN|CHECK|INDEX|KEY)$/i.test(x)).map((n) => ({ name: n, type: lineType(lines, n) ?? '' }))
  const col = columns.find((x) => x.name === s.column)
  const spec: PtSpec = { ...s, columnType: col?.type ?? s.columnType, lists: parseLists(listText) }
  const numeric = valueKind(spec.columnType) === 'number'
  const effective: PtSpec = { ...spec, unit: s.method === 'range' && numeric ? 'number' : s.unit === 'number' ? 'month' : s.unit, from: s.method === 'range' && numeric && !Number.isFinite(Number(s.from)) ? '0' : s.from }
  const plan: Plan | null = t
    ? (facts ? dialect.convert(t, effective, facts) : null)
    : dialect.create(schema, name, lines, effective, { orderBy })
  const methodHint = dialect.methods.find((m) => m.value === s.method)?.hint
  const why = col && dialect.methodProblem ? dialect.methodProblem(s.method, col.type) : ''
  const title = t ? `Partition ${t.key}` : 'New partitioned table'

  return (
    <Modal opened onClose={c.onClose} title={<Text fw={600}>{title}</Text>} size={c.narrow ? '100%' : 780} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        {!t && (
          <>
            <TextInput label="Table name" size="sm" value={name} onChange={(e) => setName(e.currentTarget.value)} styles={{ input: mono }} data-autofocus
              description={schema ? `In ${schema}.` : undefined} />
            <Textarea label="Columns, one a line" size="sm" autosize minRows={4} maxRows={12} value={colText} onChange={(e) => setColText(e.currentTarget.value)} styles={{ input: mono }}
              description={dialect.engine === 'clickhouse' ? 'A name and a type.' : 'A name and a type, and any key or constraint. A primary key or unique key must include the column the table is split by.'} />
            {dialect.orderBy && <TextInput label="Order by" size="sm" value={orderBy} onChange={(e) => setOrderBy(e.currentTarget.value)} styles={{ input: mono }} placeholder="created_at, id"
              description="What queries filter on; ClickHouse stores each partition sorted by it." />}
          </>
        )}
        {t && !facts && !factsError && <Group gap="xs"><Loader size={14} /><Text size={FS.meta} c="dimmed">Reading {t.name}’s columns, keys and what depends on it…</Text></Group>}
        {factsError && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>{factsError}</Text></Alert>}

        {(!t || facts) && (
          <>
            {dialect.methods.length > 1 && (
              <Box>
                <Text size={FS.meta} fw={500} mb={4}>Split by</Text>
                <SegmentedControl size="sm" value={s.method} onChange={(v) => set({ method: v as PtSpec['method'] })} data={dialect.methods.map((m) => ({ value: m.value, label: m.label }))} />
                {methodHint && <Text size={FS.micro} c="dimmed" mt={4}>{methodHint}</Text>}
              </Box>
            )}
            {dialect.methods.length === 1 && methodHint && <Text size={FS.micro} c="dimmed">{methodHint}</Text>}
            {s.method === 'expression' ? (
              <TextInput label="Expression" size="sm" value={s.expression ?? ''} onChange={(e) => set({ expression: e.currentTarget.value })} styles={{ input: mono }} placeholder="toYYYYMM(created_at)" />
            ) : (
              <Select label="Column" size="sm" searchable allowDeselect={false} value={s.column || null} onChange={(v) => set({ column: v ?? '' })}
                data={columns.map((x) => ({ value: x.name, label: x.type ? `${x.name}  ·  ${x.type}` : x.name }))}
                error={why || undefined} placeholder="The column rows are split by" />
            )}
            {s.method === 'range' && <RangeFields s={effective} set={set} numeric={effective.unit === 'number'} showEdges={dialect.engine === 'postgres' || dialect.engine === 'mysql'} dialect={dialect} onlyWidth={dialect.engine === 'clickhouse'} />}
            {s.method === 'list' && (
              <Textarea label="One partition a line: its name, a colon, its values" size="sm" autosize minRows={3} value={listText} onChange={(e) => setListText(e.currentTarget.value)}
                styles={{ input: mono }} placeholder={'eu: de, fr, nl\nus: us, ca'} />
            )}
            {s.method === 'list' && dialect.listDefault && (
              <Switch checked={s.after} onChange={(e) => set({ after: e.currentTarget.checked })} label={`A ${dialect.catchWord} for every other value`} />
            )}
            {(s.method === 'hash' || s.method === 'key') && (
              <NumberInput label="Partitions" size="sm" min={2} max={1024} value={s.buckets} onChange={(v) => set({ buckets: Number(v) || 0 })} w={200} />
            )}
            {t && dialect.extendsKeys && (
              <Switch checked={s.extendKeys} onChange={(e) => set({ extendKeys: e.currentTarget.checked })} label={`Add ${s.column || 'the column'} to the primary key and unique indexes that lack it`}
                description={`${dialect.engine === 'postgres' ? 'Postgres' : 'MySQL'} requires it on a partitioned table. Uniqueness then holds per value of the column.`} />
            )}
          </>
        )}

        {plan && <PlanFacts plan={plan} />}
        {plan && <PlanFooter {...c} plan={plan} title={title} verb={t ? 'Partition it' : 'Create'} />}
        {!plan && !factsError && <Text size={FS.micro} c="dimmed">The statements appear once the table is read.</Text>}
        {factsError && <Group justify="flex-end"><Button variant="default" size="sm" onClick={c.onClose}>Close</Button></Group>}
      </Stack>
    </Modal>
  )
}

/** The badge for how sure a note is: medium wants doing soon. */
export function SeverityBadge({ severity }: { severity: 'medium' | 'low' | 'info' }) {
  return severity === 'medium' ? <Badge size="xs" color="amber" variant="light">soon</Badge> : null
}

export const inkFor = (destructive?: boolean) => (destructive ? INK.denied : undefined)

/** A small framed list of evidence lines. */
export function Evidence({ lines }: { lines: string[] }) {
  return (
    <Paper withBorder radius="sm" p="xs" mt={6} style={{ background: 'var(--color-raised)' }}>
      <Stack gap={2}>{lines.map((l) => <Text key={l} size={FS.micro}>{l}</Text>)}</Stack>
    </Paper>
  )
}
