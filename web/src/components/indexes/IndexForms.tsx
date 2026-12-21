import { useEffect, useMemo, useState } from 'react'
import {
  Alert, Anchor, Badge, Box, Button, Checkbox, Code, CloseButton, Group, Modal, MultiSelect, NumberInput, Paper, ScrollArea,
  SegmentedControl, Select, SimpleGrid, Stack, Switch, Text, TextInput,
} from '@mantine/core'
import { IconGripVertical } from '@tabler/icons-react'
import { FS, INK } from '~/theme'
import { bytes, count } from '~/lib/pgPerformance'
import type { Ix, IxTable } from '~/lib/indexes/model'
import {
  overlaps, sameSpec, specOf, type IxDialect, type IxSpec, type PickColumn, type SpecColumn, type Step,
} from '~/lib/indexes/statements'
import { notOwner, ownerCreate, ownerCreateSQL, ownerDrop } from '~/lib/indexes/owner'

/*
The Indexes page's dialogs. New and Edit share one form: pick the table's
real columns into a key, set each one's direction, and read the exact
statements before they run. Review shows any other change (a drop, a
rename, upkeep) as its statements. Every one runs through the session as
the person's own role, recorded, and waits for approval where the
database's changes need it; "Open in Query" puts the same statements in a
tab instead.
*/

export type RunIx = (steps: string[], cleanup?: string[]) => Promise<string | null>

/**
 * Asking Argus to make the change as the table's owner (lib/indexes/owner.ts):
 * for a table the person's role does not own. Each returns an error, or null
 * once the run is filed.
 */
export interface OwnerIx {
  create: (t: IxTable, s: IxSpec) => Promise<string | null>
  drop: (t: IxTable, i: Ix) => Promise<string | null>
  /** A new index waits for an approver on this database; a drop always does. */
  createWaits: boolean
}

interface Common {
  t: IxTable
  dialect: IxDialect
  needsApproval: boolean
  onRun: RunIx
  onDone: () => void
  onClose: () => void
  onOpenFix?: (sql: string, name: string) => void
  /** Where onOpenFix puts the statements: "Open in Query". */
  fixLabel?: string
  narrow?: boolean
  owner?: OwnerIx
}

const OWNER_NOTE = 'Argus runs it on the server as the admin account, so your role need not own the table. Recorded under Maintenance and in the audit log.'

/** Who runs a change: the person's own role, or Argus as the table's owner. */
function RunAs({ asOwner, onChange }: { asOwner: boolean; onChange: (v: boolean) => void }) {
  return (
    <Group gap="xs" wrap="wrap">
      <Text size={FS.micro} c="dimmed">Run as</Text>
      <SegmentedControl size="xs" value={asOwner ? 'owner' : 'me'} onChange={(v) => onChange(v === 'owner')} aria-label="Run as"
        data={[{ value: 'me', label: 'Your role' }, { value: 'owner', label: 'Argus, as the table owner' }]} />
    </Group>
  )
}

/** Postgres said the role does not own the table: offer the owner's way. */
function NotOwnerHint({ error, onAsOwner }: { error: string | null; onAsOwner?: () => void }) {
  if (!onAsOwner || !notOwner(error)) return null
  return (
    <Alert color="sky" variant="light" p="xs">
      <Text size={FS.meta}>
        Your role does not own this table, and Postgres lets only the owner change its indexes.{' '}
        <Anchor component="button" size="sm" onClick={onAsOwner}>Ask Argus to do it as the owner</Anchor>: it runs after approval, as the server’s admin account.
      </Text>
    </Alert>
  )
}

const mono = { fontFamily: 'var(--font-mono)' }

/** The statements, numbered when there are several. */
export function Steps({ steps, why }: { steps: Step[]; why?: string }) {
  if (steps.length === 1) return <Code block style={{ fontSize: 12, whiteSpace: 'pre-wrap' }}>{steps[0]!.sql}</Code>
  return (
    <Stack gap={6}>
      {why && <Text size={FS.meta} fw={600}>{why}</Text>}
      <Paper withBorder radius="md" p="sm">
        <Stack gap={10}>
          {steps.map((s, k) => (
            <Group key={k} gap="sm" wrap="nowrap" align="flex-start">
              <Badge size="sm" circle variant="default">{k + 1}</Badge>
              <Box style={{ minWidth: 0 }}>
                <Text size={FS.meta} fw={500}>{s.title}</Text>
                <Text size={FS.micro} style={{ ...mono, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{s.sql}</Text>
              </Box>
            </Group>
          ))}
        </Stack>
      </Paper>
    </Stack>
  )
}

function Footer({ steps, verb, needsApproval, busy, disabled, danger, onClose, onGo, onOpenFix, fixLabel = 'Open in Query', name, note }: {
  steps: Step[]; verb: string; needsApproval: boolean; busy: boolean; disabled?: boolean; danger?: boolean
  onClose: () => void; onGo: () => void; onOpenFix?: (sql: string, name: string) => void; fixLabel?: string; name: string
  /** Who runs it, when not the person: Argus as the owner. */
  note?: string
}) {
  const n = steps.length
  return (
    <Group justify="space-between" gap="sm" wrap="wrap" mt="sm">
      <Text size={FS.micro} c="dimmed" style={{ flex: 1, minWidth: 200 }}>
        {note
          ? `${note}${needsApproval ? ' Waits for someone else to approve it first.' : ''}`
          : `${n > 1 ? `${n} statements, run as you, recorded.` : 'Runs as you, recorded.'}${needsApproval ? ` Waits for approval like a typed statement${n > 1 ? ', one approval for all' : ''}.` : ''}`}
      </Text>
      <Group gap="xs">
        {onOpenFix && n > 0 && <Button variant="subtle" size="sm" disabled={disabled} onClick={() => { onOpenFix(steps.map((s) => s.sql).join('\n'), name); onClose() }}>{fixLabel}</Button>}
        <Button variant="default" size="sm" onClick={onClose}>Cancel</Button>
        <Button size="sm" color={danger ? 'rose' : undefined} loading={busy} disabled={disabled || n === 0} onClick={onGo}>
          {needsApproval ? `Ask to ${verb.toLowerCase()}` : verb}
        </Button>
      </Group>
    </Group>
  )
}

function useRun(onRun: RunIx, onDone: () => void, onClose: () => void) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const go = async (steps: Step[], cleanup?: string[]) => {
    setBusy(true); setError(null)
    try {
      const e = await onRun(steps.map((s) => s.sql), cleanup)
      if (e) { setError(e); return }
      onDone(); onClose()
    } finally { setBusy(false) }
  }
  return { busy, error, go, setError }
}

// ---- New and Edit ----

export function IndexForm({ t, dialect, editing, initial, loadColumns, ...c }: Common & {
  /** The index being edited; absent for a new one. */
  editing?: Ix
  /** A new index's starting point: a note's suggested columns. */
  initial?: Partial<IxSpec>
  loadColumns?: (t: IxTable) => Promise<PickColumn[] | string>
}) {
  const start = useMemo<IxSpec>(() => editing ? specOf(editing, dialect.kinds) : {
    name: '', columns: [], include: [], unique: false, where: '', kind: dialect.kinds[0]?.value ?? '', online: dialect.online?.on ?? true, ...initial,
  }, [editing, initial, dialect])
  const [s, setS] = useState<IxSpec>(start)
  const [named, setNamed] = useState(!!editing || !!initial?.name)
  const [cols, setCols] = useState<PickColumn[] | null>(null)
  const [colsError, setColsError] = useState<string | null>(null)
  const [field, setField] = useState('')
  const [drag, setDrag] = useState<number | null>(null)
  const run = useRun(c.onRun, c.onDone, c.onClose)
  // Only a new index: an edit is three steps, a rename and a drop, which
  // stay the person's own.
  const ownerWay = !editing && !dialect.mongo ? c.owner : undefined
  const [asOwner, setAsOwner] = useState(false)

  useEffect(() => {
    let live = true
    if (!loadColumns) return
    void loadColumns(t).then((r) => { if (!live) return; if (typeof r === 'string') setColsError(r); else setCols(r) })
    return () => { live = false }
  }, [t, loadColumns])

  // The name follows the key until the person types one.
  const spec: IxSpec = dialect.mongo && editing ? { ...s, name: sameKeys(s, editing, dialect) ? editing.name : dialect.defaultName(t, s) }
    : named || dialect.mongo ? s : { ...s, name: s.columns.length ? dialect.defaultName(t, s) : '' }
  const set = (p: Partial<IxSpec>) => setS((x) => ({ ...x, ...p }))
  const has = (n: string) => spec.columns.some((k) => k.name === n)
  const toggle = (n: string) => set({ columns: has(n) ? s.columns.filter((k) => k.name !== n) : [...s.columns, { name: n }] })
  const setCol = (k: number, p: Partial<SpecColumn>) => set({ columns: s.columns.map((x, j) => (j === k ? { ...x, ...p } : x)) })
  const move = (from: number, to: number) => {
    if (to < 0 || to >= s.columns.length || from === to) return
    const next = [...s.columns]
    const [x] = next.splice(from, 1)
    next.splice(to, 0, x!)
    set({ columns: next })
  }
  const addField = () => { const f = field.trim(); if (f && !has(f)) set({ columns: [...s.columns, { name: f }] }); setField('') }

  const warnings = overlaps(t, spec, editing)
  const ready = spec.columns.length > 0 && (dialect.mongo || spec.name.trim() !== '')
  const plan = !ready ? { steps: [] as Step[], why: '' }
    : editing ? dialect.edit(t, editing, spec)
    : { steps: dialect.create(t, spec), why: '' }
  const unchanged = !!editing && sameSpec(specOf(editing, dialect.kinds), spec) && spec.name === editing.name
  const owned = ownerWay && asOwner ? ownerCreate(t, spec) : null
  const ownerSteps: Step[] = owned?.options && ready ? [{ title: 'Argus runs this as the server’s admin account', sql: ownerCreateSQL(t, spec) }] : []
  const ownerRun = useRun(async () => (ownerWay ? ownerWay.create(t, spec) : 'not available'), c.onDone, c.onClose)
  const kind = dialect.kinds.find((k) => k.value === spec.kind)
  const title = editing ? `Edit ${editing.name}` : `New index on ${t.key}`

  return (
    <Modal opened onClose={c.onClose} title={<Group gap={6}><Text fw={600}>{title}</Text>{editing?.where && <Badge size="xs" variant="default">partial</Badge>}</Group>}
      size={c.narrow ? '100%' : 760} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
          <Paper withBorder radius="md">
            <Group justify="space-between" px="sm" py={6} style={{ borderBottom: '1px solid var(--mantine-color-default-border)' }}>
              <Text size={FS.micro} fw={600}>{dialect.mongo ? `Fields of ${t.name}` : `Columns of ${t.name}`}</Text>
              <Text size={FS.micro} c="dimmed">click to add</Text>
            </Group>
            <ScrollArea.Autosize mah={240}>
              {cols?.map((x) => (
                <Checkbox key={x.name} px="sm" py={6} checked={has(x.name)} onChange={() => toggle(x.name)}
                  label={<Group gap={6} justify="space-between" wrap="nowrap" style={{ width: '100%' }}>
                    <Group gap={4}><Text size={FS.meta} style={mono} fw={500}>{x.name}</Text>{x.pk && <Badge size="xs" variant="default">pk</Badge>}</Group>
                    {x.type && <Text size={FS.micro} c="dimmed" style={mono}>{x.type}</Text>}
                  </Group>}
                  styles={{ body: { width: '100%' }, labelWrapper: { width: '100%' } }} />
              ))}
              {!cols && !colsError && loadColumns && <Text size={FS.micro} c="dimmed" p="sm">Reading the columns…</Text>}
              {colsError && <Text size={FS.micro} c={INK.denied} p="sm">{colsError}</Text>}
            </ScrollArea.Autosize>
            {(dialect.mongo || colsError || !loadColumns) && (
              <Group gap={6} p="sm" wrap="nowrap">
                <TextInput size="xs" style={{ flex: 1 }} placeholder={dialect.mongo ? 'a field, or a.nested.field' : 'a column'} aria-label="Add a key part"
                  value={field} onChange={(e) => setField(e.currentTarget.value)} onKeyDown={(e) => { if (e.key === 'Enter') { e.preventDefault(); addField() } }}
                  styles={{ input: mono }} />
                <Button size="xs" variant="default" onClick={addField} disabled={!field.trim()}>Add</Button>
              </Group>
            )}
          </Paper>
          <Paper withBorder radius="md">
            <Group justify="space-between" px="sm" py={6} style={{ borderBottom: '1px solid var(--mantine-color-default-border)' }}>
              <Text size={FS.micro} fw={600}>Key, in order</Text>
              <Text size={FS.micro} c="dimmed">drag to reorder</Text>
            </Group>
            <Stack gap={0} aria-label="Key, in order" role="list">
              {spec.columns.map((k, n) => (
                <Group key={k.name} role="listitem" gap={6} px="sm" py={6} wrap="nowrap" draggable
                  onDragStart={() => setDrag(n)} onDragOver={(e) => e.preventDefault()} onDrop={() => { if (drag !== null) move(drag, n); setDrag(null) }}
                  tabIndex={0} aria-label={`${n + 1}. ${k.name}`}
                  onKeyDown={(e) => { if (e.altKey && e.key === 'ArrowUp') { e.preventDefault(); move(n, n - 1) } if (e.altKey && e.key === 'ArrowDown') { e.preventDefault(); move(n, n + 1) } }}
                  style={{ cursor: 'grab', opacity: drag === n ? 0.5 : 1 }}>
                  <IconGripVertical size={14} color="var(--mantine-color-dimmed)" />
                  <Badge size="sm" circle>{n + 1}</Badge>
                  <Text size={FS.meta} fw={600} style={{ ...mono, flex: 1, minWidth: 0 }} truncate>{k.name}</Text>
                  {dialect.mongo
                    ? <Select size="xs" w={130} allowDeselect={false} aria-label={`Kind of ${k.name}`} value={k.special ?? (k.desc ? '-1' : '1')}
                        onChange={(v) => setCol(n, v === '1' || v === '-1' ? { desc: v === '-1', special: undefined } : { desc: undefined, special: v ?? undefined })}
                        data={[{ value: '1', label: 'Ascending' }, { value: '-1', label: 'Descending' }, { value: 'text', label: 'Text' }, { value: '2dsphere', label: '2dsphere' }, { value: 'hashed', label: 'Hashed' }]} />
                    : <SegmentedControl size="xs" value={k.desc ? 'desc' : 'asc'} onChange={(v) => setCol(n, { desc: v === 'desc' || undefined })}
                        data={[{ value: 'asc', label: 'Ascending' }, { value: 'desc', label: 'Descending' }]} aria-label={`Direction of ${k.name}`} />}
                  <CloseButton size="sm" aria-label={`Remove ${k.name}`} onClick={() => set({ columns: s.columns.filter((_, j) => j !== n) })} />
                </Group>
              ))}
              <Text size={FS.micro} c="dimmed" px="sm" py={8}>
                {spec.columns.length ? 'Put equality filters first, then the column you sort or range on.' : 'Pick columns on the left. Equality filters go first, then the column you sort or range on.'}
              </Text>
            </Stack>
          </Paper>
        </SimpleGrid>

        <SimpleGrid cols={{ base: 1, sm: dialect.kinds.length ? 3 : 2 }} spacing="sm">
          {dialect.kinds.length > 0 && (
            <Select label="Kind" size="sm" allowDeselect={false} value={spec.kind} onChange={(v) => set({ kind: v ?? '' })}
              data={dialect.kinds.map((k) => ({ value: k.value, label: k.label }))} description={kind?.hint} />
          )}
          {dialect.where && (
            <TextInput label={<>{dialect.mongo ? 'Only documents matching' : 'Only rows where'} <Text span size={FS.micro} c="dimmed">· optional</Text></>} size="sm"
              placeholder={dialect.where.placeholder} value={spec.where} onChange={(e) => set({ where: e.currentTarget.value })} styles={{ input: mono }} />
          )}
          <TextInput label="Name" size="sm" value={spec.name} readOnly={dialect.mongo && !!editing}
            description={dialect.mongo && editing ? 'MongoDB can’t rename an index.' : undefined}
            placeholder={dialect.mongo ? 'From the keys' : undefined}
            onChange={(e) => { setNamed(true); set({ name: e.currentTarget.value }) }} styles={{ input: mono }} />
        </SimpleGrid>

        {dialect.include && (
          <MultiSelect label={<>Included columns <Text span size={FS.micro} c="dimmed">· carried, not part of the key</Text></>} size="sm" searchable
            data={(cols ?? []).map((x) => x.name).filter((n) => !has(n))} value={spec.include} onChange={(v) => set({ include: v })} />
        )}

        <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
          <Switch checked={spec.unique} onChange={(e) => set({ unique: e.currentTarget.checked })} label="Unique"
            description={dialect.mongo ? 'Refuse two documents with the same key.' : 'Refuse two rows with the same key.'} />
          {dialect.online
            ? <Switch checked={spec.online} onChange={(e) => set({ online: e.currentTarget.checked })} label="Build without blocking writes" description={dialect.online.hint} />
            : <Text size={FS.micro} c="dimmed">MongoDB builds an index without blocking reads and writes.</Text>}
          {dialect.mongo && (
            <>
              <NumberInput size="sm" label="Remove documents after (seconds)" placeholder="Never" min={1} value={spec.ttlS ?? ''}
                disabled={spec.columns.length > 1} description="A TTL index: one date field only."
                onChange={(v) => set({ ttlS: typeof v === 'number' && v > 0 ? v : undefined })} />
              <Switch checked={!!spec.sparse} onChange={(e) => set({ sparse: e.currentTarget.checked || undefined })} label="Sparse" description="Leave out documents without the field." />
            </>
          )}
        </SimpleGrid>

        {warnings.map((w) => (
          <Alert key={w.other.name} color="amber" variant="light" p="xs">
            <Text size={FS.meta}>{w.text}{w.kind !== 'covers' && !editing && <> <Anchor component="button" size="sm" onClick={() => c.onClose()}>Keep the one there</Anchor></>}</Text>
          </Alert>
        ))}

        {editing && ready && !unchanged && (
          <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
            <Shape label="Now" i={editing} />
            <Shape label="After" i={{ ...editing, name: spec.name, where: spec.where || undefined, columns: [...spec.columns, ...spec.include.map((n) => ({ name: n, include: true }))] }} after />
          </SimpleGrid>
        )}

        {ready && !unchanged && (
          <Box>
            <Text size={FS.micro} c="dimmed" mb={4}>What runs · {plan.steps.length} {plan.steps.length === 1 ? 'statement' : 'statements'}</Text>
            <Steps steps={asOwner && ownerWay ? ownerSteps : plan.steps} why={asOwner && ownerWay ? '' : plan.why} />
            {editing && plan.steps.length === 1 && plan.why && <Text size={FS.micro} c="dimmed" mt={4}>{plan.why}</Text>}
          </Box>
        )}
        {ownerWay && <RunAs asOwner={asOwner} onChange={(v) => { setAsOwner(v); run.setError(null); ownerRun.setError(null) }} />}
        {owned?.why && ready && <Alert color="amber" variant="light" p="xs"><Text size={FS.meta}>{owned.why}.</Text></Alert>}
        {run.error && !asOwner && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>It did not run: {run.error}</Text></Alert>}
        {!asOwner && <NotOwnerHint error={run.error} onAsOwner={ownerWay ? () => { setAsOwner(true); run.setError(null) } : undefined} />}
        {ownerRun.error && asOwner && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>Not sent: {ownerRun.error}</Text></Alert>}
        {asOwner && ownerWay
          ? <Footer steps={ownerSteps} verb="Create" needsApproval={ownerWay.createWaits} busy={ownerRun.busy} disabled={!ready || !owned?.options}
              onClose={c.onClose} name={title} note={OWNER_NOTE} onGo={() => void ownerRun.go(ownerSteps)} />
          : <Footer steps={unchanged ? [] : plan.steps} verb={editing ? 'Change' : 'Create'} needsApproval={c.needsApproval} busy={run.busy}
              disabled={!ready || unchanged} onClose={c.onClose} onOpenFix={c.onOpenFix} fixLabel={c.fixLabel} name={title}
              onGo={() => void run.go(plan.steps, 'cleanup' in plan ? plan.cleanup : undefined)} />}
      </Stack>
    </Modal>
  )
}

const sameKeys = (s: IxSpec, i: Ix, d: IxDialect) => JSON.stringify(specOf(i, d.kinds).columns) === JSON.stringify(s.columns)

function Shape({ label, i, after }: { label: string; i: Ix; after?: boolean }) {
  return (
    <Paper withBorder radius="md" p="xs" style={after ? { borderColor: 'var(--mantine-color-azure-5)' } : undefined}>
      <Text size={FS.micro} fw={600} c={after ? INK.brand : 'dimmed'} tt="uppercase">{label}</Text>
      <Group gap={4} mt={4} wrap="wrap">
        {i.columns.map((c, k) => (
          <Badge key={k} size="sm" variant="default" radius="sm" tt="none" style={{ ...mono, borderStyle: c.include ? 'dashed' : undefined }}>
            {c.name}{c.desc ? ' ↓' : ''}
          </Badge>
        ))}
        {i.where && <Text size={FS.micro} c="dimmed" style={mono}>WHERE {i.where}</Text>}
      </Group>
    </Paper>
  )
}

// ---- Drop, rename, upkeep ----

/** Any change shown as its statements before it runs. */
export function Review({ title, intro, steps, verb, danger, extra, note, onAsOwner, ...c }: Omit<Common, 'dialect'> & {
  title: string; intro?: React.ReactNode; steps: Step[]; verb: string; danger?: boolean; extra?: React.ReactNode
  /** Who runs it, when Argus does as the owner; then there is no query tab. */
  note?: string
  onAsOwner?: () => void
}) {
  const run = useRun(c.onRun, c.onDone, c.onClose)
  // Switching who runs it starts afresh: one way's error is not the other's.
  const { setError } = run
  useEffect(() => { setError(null) }, [note, setError])
  return (
    <Modal opened onClose={c.onClose} title={<Text fw={600}>{title}</Text>} size={c.narrow ? '100%' : 640} fullScreen={c.narrow} centered>
      <Stack gap="sm">
        {intro}
        {extra}
        <Steps steps={steps} />
        {run.error && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>{note ? 'Not sent' : 'It did not run'}: {run.error}</Text></Alert>}
        <NotOwnerHint error={run.error} onAsOwner={onAsOwner} />
        <Footer steps={steps} verb={verb} danger={danger} needsApproval={c.needsApproval} busy={run.busy} note={note}
          onClose={c.onClose} onOpenFix={note ? undefined : c.onOpenFix} fixLabel={c.fixLabel} name={title} onGo={() => void run.go(steps)} />
      </Stack>
    </Modal>
  )
}

/** Drop: what goes, what it was doing, and a gentler step first where the engine has one. */
export function DropReview({ t, i, dialect, refusal, checks, onTry, ...c }: Common & {
  i: Ix; refusal: string; checks?: React.ReactNode; onTry?: () => void
}) {
  const facts = [i.bytes !== undefined && `${bytes(i.bytes)}`, i.reads !== undefined && `${count(i.reads)} reads`, i.writes !== undefined && `${count(i.writes)} writes`].filter(Boolean).join(' · ')
  const intro = (
    <Stack gap={6}>
      {i.def && <Code block style={{ fontSize: 12, whiteSpace: 'pre-wrap' }}>{i.def}</Code>}
      {facts && <Text size={FS.meta} c="dimmed">{facts}</Text>}
      {refusal && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>Argus won’t drop it from here. {refusal}</Text></Alert>}
      {!refusal && onTry && (
        <Alert color="sky" variant="light" p="xs">
          <Text size={FS.meta}>Not sure? <Anchor component="button" size="sm" onClick={onTry}>Hide it to test first</Anchor>: queries stop using it but it stays up to date, so you can see what slows down and bring it back at once.</Text>
        </Alert>
      )}
    </Stack>
  )
  const [asOwner, setAsOwner] = useState(false)
  const owner = dialect.engine === 'postgres' ? c.owner : undefined
  const extra = <>{checks}{owner && !refusal && <RunAs asOwner={asOwner} onChange={setAsOwner} />}</>
  if (owner && asOwner && !refusal) {
    const d = ownerDrop(t, i)
    return <Review {...c} t={t} title={`Drop ${i.name}`} intro={intro} extra={extra} verb="Drop" danger note={OWNER_NOTE}
      steps={[{ title: 'Argus runs this as the server’s admin account', sql: d.sql }]} needsApproval onRun={() => owner.drop(t, i)} />
  }
  return <Review {...c} t={t} title={`Drop ${i.name}`} intro={intro} extra={extra} steps={refusal ? [] : dialect.drop(t, i)} verb="Drop" danger
    onAsOwner={owner ? () => setAsOwner(true) : undefined} />
}

/** Rename: just the name, where the engine can. */
export function RenameForm({ t, i, dialect, ...c }: Common & { i: Ix }) {
  const [name, setName] = useState(i.name)
  const steps = name.trim() && name !== i.name ? dialect.rename(t, i, name.trim()) : []
  return (
    <Review {...c} t={t} title={`Rename ${i.name}`} verb="Rename" steps={steps}
      intro={<TextInput label="New name" value={name} onChange={(e) => setName(e.currentTarget.value)} styles={{ input: mono }} data-autofocus />} />
  )
}

