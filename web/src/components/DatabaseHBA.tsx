import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Code, Group, Loader, ScrollArea, SegmentedControl, Select, SimpleGrid, Stack, Table, Text, TextInput,
} from '@mantine/core'
import { IconAlertTriangle, IconArrowDown, IconArrowUp, IconPencil, IconPlus, IconRefresh, IconTrash } from '@tabler/icons-react'
import { FS, INK, SP } from '~/theme'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminFailure, type AdminPanelProps } from '~/components/DatabaseAdmin'
import {
  HBA_METHODS, HBA_TYPES, hbaBlocked, hbaCanon, hbaDiff, hbaText, hbaWarnings, itemsOf, methodSays, newKey, parseHBARule, trustOffServer,
  type HBAItem, type HBARule, type HBATone, type PGHBAView,
} from '~/lib/pgHBA'

/*
Sign-in rules: pg_hba.conf, rule by rule. Postgres reads the rules top down
and the first one that matches a connection decides how it signs in, or
that it is refused; so the order is the rules' meaning, and the panel shows
and edits it as one list.

Nothing is written until Save: the draft is the whole list as the file will
hold it, and that list is what is recorded and what an approver approves.
The agent refuses a change that would stop Argus itself signing in, puts
the file back if Postgres would not load it, and puts it back again if
Argus cannot sign in after the reload. On production, and anywhere for a
rule that lets other machines in with no password, it waits for someone
else to approve exactly these rules.

The Network panel's own lines (ending "# argus") are shown but not edited
here; Network changes them.
*/

const TONE: Record<HBATone, string> = { denied: INK.denied, pending: INK.pending, verified: INK.verified, neutral: 'var(--mantine-color-dimmed)' }

interface Form { type: string; database: string; user: string; address: string; method: string; options: string }

const emptyForm = (method: string): Form => ({ type: 'host', database: 'all', user: 'all', address: '', method, options: '' })

function formOf(r: HBARule): Form {
  return {
    type: r.type, database: r.database ?? '', user: r.user ?? '', address: [r.address, r.mask].filter(Boolean).join(' '),
    method: r.method ?? '', options: (r.options ?? []).join(' '),
  }
}

function lineOf(f: Form): string {
  const parts = [f.type, f.database.trim(), f.user.trim()]
  if (f.type !== 'local') parts.push(f.address.trim())
  parts.push(f.method, f.options.trim())
  const r = parseHBARule(parts.filter(Boolean).join(' '))
  return r.rule ? hbaText(r.rule) : parts.filter(Boolean).join(' ')
}

export function HBAPanel({ admin, level, narrow, onBack, onAskForAccess, writesNeedApproval }:
  Pick<AdminPanelProps, 'admin' | 'level' | 'narrow' | 'onBack' | 'onAskForAccess' | 'writesNeedApproval'>) {
  const [v, setV] = useState<PGHBAView | null>(null)
  const [draft, setDraft] = useState<HBAItem[]>([])
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [busy, setBusy] = useState(false)
  const [editing, setEditing] = useState<{ key?: string; form: Form; where: 'first' | 'last' } | null>(null)
  const [note, setNote] = useState<{ ok: boolean; text: string } | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])

  const got = useCallback((x: PGHBAView) => { setV(x); setDraft(itemsOf(x)); setEditing(null) }, [])
  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await admin<PGHBAView>({ kind: 'hba' })
    if (!alive.current) return
    if (r.error) setFailure(r.error)
    else if (r.data) { setFailure(null); got(r.data) }
    setBusy(false)
  }, [admin, got])
  useEffect(() => { if (level === 'dba') void refresh() }, [refresh, level])

  const diff = useMemo(() => (v ? hbaDiff(v, draft) : null), [v, draft])
  const warnings = useMemo(() => (v ? hbaWarnings(v, draft) : []), [v, draft])
  const blocked = useMemo(() => hbaBlocked(draft), [draft])

  const blurb = 'Who may sign in to Postgres, from where, and how: pg_hba.conf, read top down, where the first rule that matches decides.'
  if (level !== 'dba') {
    return (
      <PanelFrame title="Sign-in rules" narrow={narrow} onBack={onBack} blurb={blurb}>
        <NeedsDBA level={level} what="Reading and changing pg_hba.conf" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }
  const frame = (body: ReactNode) => (
    <PanelFrame title="Sign-in rules" narrow={narrow} onBack={onBack} blurb={blurb}
      right={<ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Read pg_hba.conf again"><IconRefresh size={16} /></ActionIcon>}>
      <ScrollArea style={{ flex: 1 }} type="auto">{body}</ScrollArea>
    </PanelFrame>
  )
  if (failure && !v) return frame(<Box p="md"><AdminRefused error={failure} /></Box>)
  if (!v || !diff) return frame(<Loader size={16} m="md" />)

  const entryAt = new Map((v.entries ?? []).map((e) => [e.line, e]))
  const move = (i: number, by: number) => setDraft((d) => {
    const j = i + by
    if (j < 0 || j >= d.length) return d
    const out = [...d]
    ;[out[i], out[j]] = [out[j]!, out[i]!]
    return out
  })
  const remove = (key: string) => setDraft((d) => d.filter((x) => x.key !== key))
  const saveForm = () => {
    if (!editing) return
    const text = lineOf(editing.form)
    const p = parseHBARule(text)
    if (!p.rule) return
    if (editing.key) {
      setDraft((d) => d.map((x) => (x.key === editing.key ? { ...x, text: hbaCanon(x.text) === hbaCanon(text) ? x.text : text, rule: p.rule! } : x)))
    } else {
      const item: HBAItem = { key: newKey(), text, rule: p.rule }
      setDraft((d) => (editing.where === 'first' ? [item, ...d] : [...d, item]))
    }
    setEditing(null)
  }

  const apply = async () => {
    setBusy(true)
    setNote(null)
    const r = await admin<PGHBAView>({ kind: 'hba.set', hba: { base: v.base, rules: draft.map((d) => ({ from: d.from, text: d.text.trim() })) } })
    if (!alive.current) return
    setBusy(false)
    if (r.error || !r.data) {
      setNote({ ok: false, text: r.error?.error ?? 'pg_hba.conf could not be changed' })
      return
    }
    got(r.data)
    setNote({ ok: true, text: r.data.changed
      ? `Saved and Postgres reloaded: ${r.data.loaded ?? 0} rules loaded, and Argus signed in again under them.${r.data.backup ? ` The file as it was is ${r.data.backup}.` : ''}`
      : 'Nothing to change: the file already held these rules.' })
  }

  const trust = trustOffServer(draft)
  const formText = editing ? lineOf(editing.form) : ''
  const formCheck = editing ? parseHBARule(formText) : null
  const counts = [
    diff.added.length && `${diff.added.length} added`, diff.changed.length && `${diff.changed.length} changed`,
    diff.removed.length && `${diff.removed.length} removed`, diff.moved && 'order changed',
  ].filter(Boolean).join(' · ')
  const signIn = (line: number) => {
    const who: string[] = []
    if (v.admin?.known && v.admin.line === line) who.push('Argus’s administration signs in here')
    if (v.session?.known && v.session.line === line) who.push('people’s sessions sign in here')
    return who
  }

  return frame(
    <Stack gap={SP.cozy} p="md">
      <Text size={FS.micro} c="dimmed">
        {v.file} · Postgres {v.version ?? ''} · TLS {v.ssl ? 'on' : 'off'} · new passwords stored as {v.method} · {(v.entries ?? []).length} rules
        {v.backup ? ` · previous file kept as ${v.backup}` : ''}
      </Text>
      {(v.errors?.length ?? 0) > 0 && (
        <Alert color="rose" icon={<IconAlertTriangle size={16} />}>
          <Text size={FS.meta}>Postgres would not load these lines as the file is now, so a reload keeps the rules it had: {v.errors!.join('; ')}</Text>
        </Alert>
      )}
      {note && (
        <Alert color={note.ok ? 'teal' : 'rose'} withCloseButton onClose={() => setNote(null)} title={note.ok ? undefined : 'Nothing was changed'}>
          <Text size={FS.meta}>{note.text}</Text>
        </Alert>
      )}

      {narrow ? (
        <Stack gap={SP.cozy}>
          {draft.map((d, i) => {
            const was = d.from !== undefined ? entryAt.get(d.from) : undefined
            const isNew = d.from === undefined
            const changed = !!was && hbaCanon(was.text) !== hbaCanon(d.text)
            const says = methodSays(d.rule)
            const who = d.from !== undefined && !changed ? signIn(d.from) : []
            const include = d.rule.type.startsWith('include')
            return (
              <Box key={d.key} data-testid="hba-rule" p="xs" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8,
                background: isNew || changed ? 'var(--mantine-color-azure-light)' : undefined }}>
                <Group justify="space-between" wrap="nowrap" align="flex-start">
                  <Box style={{ minWidth: 0 }}>
                    <Text size="xs" ff="monospace" style={{ wordBreak: 'break-word' }}>{i + 1}. {hbaCanon(d.text)}</Text>
                    {!include && <Text size={FS.micro} style={{ color: TONE[says.tone] }}>{says.text}</Text>}
                  </Box>
                  <Group gap={2} wrap="nowrap">
                    <ActionIcon size="md" variant="subtle" aria-label={`Move rule ${i + 1} up`} disabled={i === 0} onClick={() => move(i, -1)}><IconArrowUp size={16} /></ActionIcon>
                    <ActionIcon size="md" variant="subtle" aria-label={`Move rule ${i + 1} down`} disabled={i === draft.length - 1} onClick={() => move(i, 1)}><IconArrowDown size={16} /></ActionIcon>
                    {!include && <ActionIcon size="md" variant="subtle" aria-label={`Edit rule ${i + 1}`} onClick={() => setEditing({ key: d.key, form: formOf(d.rule), where: 'last' })}><IconPencil size={16} /></ActionIcon>}
                    <ActionIcon size="md" variant="subtle" color="rose" aria-label={`Remove rule ${i + 1}`} onClick={() => remove(d.key)}><IconTrash size={16} /></ActionIcon>
                  </Group>
                </Group>
                <Group gap={SP.tight} wrap="wrap" mt={2}>
                  {isNew && <Badge size="xs" variant="light" color="azure">new</Badge>}
                  {changed && <Badge size="xs" variant="light" color="azure">changed from line {d.from}</Badge>}
                  {!isNew && !changed && <Text size={FS.micro} c="dimmed">line {d.from}</Text>}
                  {who.map((w) => <Badge key={w} size="xs" variant="light" color="teal">{w}</Badge>)}
                  {was?.error && <Text size={FS.micro} style={{ color: INK.denied }}>Postgres: {was.error}</Text>}
                  {d.comment && <Text size={FS.micro} c="dimmed" style={{ whiteSpace: 'pre-wrap' }}># {d.comment}</Text>}
                </Group>
              </Box>
            )
          })}
        </Stack>
      ) : (
      <Table.ScrollContainer minWidth={720} type="native">
        <Table verticalSpacing={4} fz="xs" withTableBorder aria-label="Sign-in rules, in the order Postgres reads them">
          <Table.Thead>
            <Table.Tr>
              <Table.Th w={36}>#</Table.Th><Table.Th>Type</Table.Th><Table.Th>Database</Table.Th><Table.Th>User</Table.Th>
              <Table.Th>From</Table.Th><Table.Th>How</Table.Th><Table.Th w={128} />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {draft.flatMap((d, i) => {
              const was = d.from !== undefined ? entryAt.get(d.from) : undefined
              const isNew = d.from === undefined
              const changed = !!was && hbaCanon(was.text) !== hbaCanon(d.text)
              const r = d.rule
              const include = r.type.startsWith('include')
              const says = methodSays(r)
              const who = d.from !== undefined && !changed ? signIn(d.from) : []
              const tint = isNew || changed ? { background: 'var(--mantine-color-azure-light)' } : undefined
              const row = (
                <Table.Tr key={d.key} data-testid="hba-rule" style={tint}>
                  <Table.Td><Text size="xs" c="dimmed">{i + 1}</Text></Table.Td>
                  {include ? (
                    <Table.Td colSpan={5}><Text size="xs" ff="monospace">{r.type} {r.target}</Text>
                      <Text size={FS.micro} c="dimmed">Its rules are read here, in this place; Argus does not edit that file.</Text></Table.Td>
                  ) : (<>
                    <Table.Td><Text size="xs" ff="monospace">{r.type}</Text></Table.Td>
                    <Table.Td><Text size="xs" ff="monospace">{r.database}</Text></Table.Td>
                    <Table.Td><Text size="xs" ff="monospace">{r.user}</Text></Table.Td>
                    <Table.Td><Text size="xs" ff="monospace">{r.type === 'local' ? 'this server’s socket' : [r.address, r.mask].filter(Boolean).join(' ')}</Text></Table.Td>
                    <Table.Td>
                      <Text size="xs" ff="monospace">{r.method}{r.options?.length ? ` ${r.options.join(' ')}` : ''}</Text>
                      <Text size={FS.micro} style={{ color: TONE[says.tone] }}>{says.text}</Text>
                    </Table.Td>
                  </>)}
                  <Table.Td>
                    <Group gap={2} wrap="nowrap" justify="flex-end">
                      <ActionIcon size="sm" variant="subtle" aria-label={`Move rule ${i + 1} up`} disabled={i === 0} onClick={() => move(i, -1)}><IconArrowUp size={14} /></ActionIcon>
                      <ActionIcon size="sm" variant="subtle" aria-label={`Move rule ${i + 1} down`} disabled={i === draft.length - 1} onClick={() => move(i, 1)}><IconArrowDown size={14} /></ActionIcon>
                      {!include && <ActionIcon size="sm" variant="subtle" aria-label={`Edit rule ${i + 1}`} onClick={() => setEditing({ key: d.key, form: formOf(r), where: 'last' })}><IconPencil size={14} /></ActionIcon>}
                      <ActionIcon size="sm" variant="subtle" color="rose" aria-label={`Remove rule ${i + 1}`} onClick={() => remove(d.key)}><IconTrash size={14} /></ActionIcon>
                    </Group>
                  </Table.Td>
                </Table.Tr>
              )
              return [row, (
                <Table.Tr key={`${d.key}-note`} style={tint}>
                  <Table.Td />
                  <Table.Td colSpan={6} pt={0}>
                    <Group gap={SP.tight} wrap="wrap">
                      {isNew && <Badge size="xs" variant="light" color="azure">new</Badge>}
                      {changed && <Badge size="xs" variant="light" color="azure">changed from line {d.from}</Badge>}
                      {!isNew && !changed && <Text size={FS.micro} c="dimmed">line {d.from}</Text>}
                      {who.map((w) => <Badge key={w} size="xs" variant="light" color="teal">{w}</Badge>)}
                      {was?.error && <Text size={FS.micro} style={{ color: INK.denied }}>Postgres: {was.error}</Text>}
                      {d.comment && <Text size={FS.micro} c="dimmed" style={{ whiteSpace: 'pre-wrap' }}># {d.comment}</Text>}
                    </Group>
                  </Table.Td>
                </Table.Tr>
              )]
            })}
            {draft.length === 0 && <Table.Tr><Table.Td colSpan={7}><Text size={FS.meta} c="dimmed">No rules of the server’s own. Postgres refuses every connection no rule matches.</Text></Table.Td></Table.Tr>}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
      )}

      {(v.argus?.length ?? 0) > 0 && (
        <Box>
          <Text size={FS.meta} fw={600}>The Network panel’s lines, last in the file</Text>
          <Text size={FS.micro} c="dimmed">Read after every rule above. Change them under Network › which machines can connect.</Text>
          <Code block mt={4} style={{ fontSize: 11 }}>{v.argus!.join('\n')}</Code>
        </Box>
      )}

      {editing ? (
        <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
          <Text size="sm" fw={600} mb={SP.cozy}>{editing.key ? 'Change this rule' : 'Add a rule'}</Text>
          <SimpleGrid cols={{ base: 1, sm: 2, md: 3 }} spacing="sm" verticalSpacing="xs">
            <Select label="Connection" size="xs" allowDeselect={false} data={HBA_TYPES.map((t) => ({ value: t, label: t === 'local' ? 'local (the server’s socket)' : t }))}
              value={editing.form.type} onChange={(t) => setEditing({ ...editing, form: { ...editing.form, type: t ?? 'host' } })} />
            <TextInput label="Database" size="xs" description="all, a name, or names with commas" value={editing.form.database}
              onChange={(e) => setEditing({ ...editing, form: { ...editing.form, database: e.currentTarget.value } })} />
            <TextInput label="User" size="xs" description="all, a role, or +role for its members" value={editing.form.user}
              onChange={(e) => setEditing({ ...editing, form: { ...editing.form, user: e.currentTarget.value } })} />
            {editing.form.type !== 'local' && (
              <TextInput label="From" size="xs" description="10.0.0.0/8, 192.168.1.7/32, all, samenet or a host name" value={editing.form.address}
                onChange={(e) => setEditing({ ...editing, form: { ...editing.form, address: e.currentTarget.value } })} />
            )}
            <Select label="How they sign in" size="xs" allowDeselect={false} data={HBA_METHODS.map((m) => ({ value: m, label: m }))}
              value={editing.form.method} onChange={(m) => setEditing({ ...editing, form: { ...editing.form, method: m ?? v.method } })} />
            <TextInput label="Options" size="xs" description="name=value, e.g. clientcert=verify-full" value={editing.form.options}
              onChange={(e) => setEditing({ ...editing, form: { ...editing.form, options: e.currentTarget.value } })} />
          </SimpleGrid>
          <Code block mt="sm" style={{ fontSize: 11 }}>{formText}</Code>
          {formCheck?.error
            ? <Text size={FS.micro} mt={4} style={{ color: INK.denied }}>{formCheck.error}</Text>
            : formCheck?.rule && <Text size={FS.micro} mt={4} style={{ color: TONE[methodSays(formCheck.rule).tone] }}>{methodSays(formCheck.rule).text}</Text>}
          <Group mt="sm" gap="xs">
            {!editing.key && (
              <SegmentedControl size="xs" value={editing.where} onChange={(w) => setEditing({ ...editing, where: w as 'first' | 'last' })}
                data={[{ value: 'first', label: 'First' }, { value: 'last', label: 'Last' }]} aria-label="Where the rule goes" />
            )}
            <Button size="xs" onClick={saveForm} disabled={!formCheck?.rule}>{editing.key ? 'Keep this change' : 'Add to the list'}</Button>
            <Button size="xs" variant="default" onClick={() => setEditing(null)}>Cancel</Button>
          </Group>
          <Text size={FS.micro} c="dimmed" mt={4}>Nothing is written until you save the list.</Text>
        </Box>
      ) : (
        <Group>
          <Button size="xs" variant="default" leftSection={<IconPlus size={14} />} onClick={() => setEditing({ form: emptyForm(v.method), where: 'last' })}>Add a rule</Button>
        </Group>
      )}

      {!diff.same && (
        <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }}>
          <Text size="sm" fw={600}>Save {counts}</Text>
          <Text size={FS.micro} c="dimmed" mt={2}>
            Argus writes the file with these rules in this order, keeps the old one beside it, and reloads Postgres. Postgres checks the file first, and Argus signs in
            again after the reload; if either fails, the file is put back as it was. Connections already open are not affected.
          </Text>
          {diff.removed.length > 0 && (
            <Text size={FS.micro} mt={SP.tight}>Removed: <Text span ff="monospace" size={FS.micro}>{diff.removed.map((e) => hbaCanon(e.text)).join(' · ')}</Text></Text>
          )}
          {warnings.length > 0 && (
            <Stack gap={2} mt={SP.tight}>
              {warnings.map((w) => <Text key={w} size={FS.micro} style={{ color: INK.pending }}>{w}</Text>)}
            </Stack>
          )}
          {blocked && <Text size={FS.micro} mt={SP.tight} style={{ color: INK.denied }}>Not saved: {blocked}.</Text>}
          <Text size={FS.micro} c="dimmed" mt={SP.tight}>
            {trust.length > 0 ? 'A rule that lets other machines in with no password always waits for someone else to approve exactly these rules. '
              : writesNeedApproval ? 'This database’s changes wait for approval, so this waits for someone else to approve exactly these rules. '
              : 'On production this waits for someone else to approve exactly these rules. '}
            It is recorded with the session.
          </Text>
          <Group mt="sm" gap="xs">
            <Button size="xs" color={trust.length ? 'rose' : undefined} loading={busy} disabled={!!blocked || !!editing} onClick={() => void apply()}>Save and reload Postgres</Button>
            <Button size="xs" variant="default" disabled={busy} onClick={() => { setDraft(itemsOf(v)); setEditing(null) }}>Discard changes</Button>
          </Group>
        </Box>
      )}
    </Stack>,
  )
}
