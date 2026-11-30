import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Checkbox, Group, Loader, NumberInput, ScrollArea, SegmentedControl, Stack, Table, Text, Tooltip,
} from '@mantine/core'
import { IconArrowBackUp, IconCode, IconRefresh } from '@tabler/icons-react'
import { useQuery } from '@tanstack/react-query'
import { FS } from '~/theme'
import * as live from '~/lib/live'
import { PanelFrame, type AdminPanelProps, type Collected } from '~/components/DatabaseAdmin'
import { ApplySettingsButton } from '~/components/ApplySettings'
import {
  TUNED, TUNING_SQL, applyChanges, applySql, parseSetting, recommend, undoChanges, undoSql,
  type Storage, type TuningSetting, type Workload,
} from '~/lib/pgTuning'
import type { SettingChange } from '~/lib/pgSettings'

/*
The Tuning panel for Postgres: what the memory, write-ahead log, planner and
parallel settings should be on this server, from the memory and processors
its agent reports, and the statements that set them and put them back.

"Open in editor" puts ALTER SYSTEM and a reload in a query tab, where the
guard, the approval rules and the recording apply as to anything typed;
"Open undo" does the same for the statements that restore what the server
runs now. ALTER SYSTEM needs a superuser, which the DBA level role is not, so
at DBA "Apply as postgres" runs the same change through the agent's helper,
the server's postgres account (settings.set), recorded and approved like any
administrative operation, and "Put back" undoes it the same way. Both are worked out from one reading, so the undo
is for exactly the values this panel saw. The arithmetic is lib/pgTuning,
which is pure and tested.
*/

export interface TuningPanelProps extends AdminPanelProps {
  assetId: string
}

const GB = 1024 ** 3

/** Whether this role may run ALTER SYSTEM, and on which settings. */
interface Privilege {
  superuser: boolean
  version: number
  /** Settings granted ALTER SYSTEM on (Postgres 15 and later), when not a superuser. */
  granted: Set<string>
}

const PRIVILEGE_SQL = `SELECT current_setting('is_superuser') = 'on', current_setting('server_version_num')::int`
const GRANTED_SQL = `SELECT name FROM unnest(ARRAY[${TUNED.map((n) => `'${n}'`).join(', ')}]) AS name
WHERE has_parameter_privilege(name, 'ALTER SYSTEM')`

async function read(p: TuningPanelProps): Promise<{ settings?: TuningSetting[]; privilege?: Privilege; error?: Collected['error'] }> {
  const s = await p.collect(TUNING_SQL, TUNED.length)
  if (s.error) return { error: s.error }
  const pr = await p.collect(PRIVILEGE_SQL, 1)
  const row = pr.rows[0]
  const privilege: Privilege = { superuser: row?.[0] === 't' || row?.[0] === 'true', version: Number(row?.[1] ?? 0), granted: new Set() }
  if (!privilege.superuser && privilege.version >= 150000) {
    const g = await p.collect(GRANTED_SQL, TUNED.length)
    if (!g.error) for (const r of g.rows) if (r[0]) privilege.granted.add(r[0])
  }
  return { settings: s.rows.map(parseSetting), privilege }
}

export function TuningPanel(props: TuningPanelProps) {
  const { narrow, onBack, onOpenSql, assetId, level, admin } = props
  const [undo, setUndo] = useState<SettingChange[] | null>(null)
  const [settings, setSettings] = useState<TuningSetting[] | null>(null)
  const [privilege, setPrivilege] = useState<Privilege | null>(null)
  const [error, setError] = useState<Collected['error'] | null>(null)
  const [busy, setBusy] = useState(false)
  const [workload, setWorkload] = useState<Workload>('mixed')
  const [storage, setStorage] = useState<Storage>('ssd')
  const [memGB, setMemGB] = useState<number | null>(null)
  const [cpus, setCpus] = useState<number | null>(null)
  const [skipped, setSkipped] = useState<Set<string>>(new Set())
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const propsRef = useRef(props)
  propsRef.current = props

  // The server's size, as its agent last reported it. A database on another
  // machine than its agent's (a managed or remote one) is sized by hand.
  const system = useQuery({ queryKey: ['tuning-system', assetId], queryFn: () => live.system(assetId), enabled: Boolean(assetId), staleTime: 60_000 })
  const facts = system.data?.system
  useEffect(() => {
    if (!facts) return
    setMemGB((m) => m ?? Math.round((facts.memoryBytes / GB) * 10) / 10)
    setCpus((c) => c ?? facts.cpus)
  }, [facts])

  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await read(propsRef.current)
    if (!alive.current) return
    setBusy(false)
    if (r.error || !r.settings) { setError(r.error ?? { error: 'Postgres returned no settings' }); return }
    setError(null)
    setSettings(r.settings)
    setPrivilege(r.privilege ?? null)
    setSkipped(new Set())
  }, [])
  useEffect(() => { void refresh() }, [refresh])

  const advice = useMemo(() => settings && memGB && cpus
    ? recommend({ memoryBytes: memGB * GB, cpus, storage }, settings, workload)
    : [], [settings, memGB, cpus, storage, workload])
  const chosen = advice.filter((a) => !skipped.has(a.name))
  // At DBA the helper applies them as the postgres account, whatever this role may.
  const asPostgres = level === 'dba'
  const allowed = (name: string) => asPostgres || !privilege || privilege.superuser || privilege.granted.has(name)
  const refused = chosen.filter((a) => !allowed(a.name))

  return (
    <PanelFrame title="Tuning" narrow={narrow} onBack={onBack}
      blurb="What this server's settings should be for its memory and processors. Nothing changes until you run the statements, which are checked, approved and recorded like anything typed."
      right={(
        <Tooltip label="Read the settings again" withArrow>
          <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Read the settings again"><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
      )}>
      {error ? (
        <Box p="md">
          <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.body} fw={600}>Postgres refused this: {error.error}</Text>
          </Box>
        </Box>
      ) : !settings ? (
        <Group gap="xs" p="md"><Loader size={16} /><Text size={FS.meta} c="dimmed">Reading this server’s settings…</Text></Group>
      ) : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          <Stack gap="md" p="md" maw={1100}>
            <Group gap="md" align="flex-end" wrap="wrap">
              <NumberInput label="Memory (GB)" value={memGB ?? ''} onChange={(v) => setMemGB(typeof v === 'number' && v > 0 ? v : null)}
                min={0.5} step={1} decimalScale={1} w={130} size="xs" />
              <NumberInput label="Processors" value={cpus ?? ''} onChange={(v) => setCpus(typeof v === 'number' && v > 0 ? v : null)}
                min={1} step={1} allowDecimal={false} w={110} size="xs" />
              <Box>
                <Text size={FS.micro} fw={500} mb={4}>Disks</Text>
                <SegmentedControl size="xs" value={storage} onChange={(v) => setStorage(v as Storage)}
                  data={[{ value: 'ssd', label: 'SSD' }, { value: 'hdd', label: 'Spinning' }]} />
              </Box>
              <Box>
                <Text size={FS.micro} fw={500} mb={4}>Workload</Text>
                <SegmentedControl size="xs" value={workload} onChange={(v) => setWorkload(v as Workload)}
                  data={[{ value: 'web', label: 'Many small queries' }, { value: 'mixed', label: 'Mixed' }, { value: 'reporting', label: 'Reporting' }]} />
              </Box>
            </Group>
            {facts ? (
              <Text size={FS.meta} c="dimmed">The server’s agent reports {Math.round((facts.memoryBytes / GB) * 10) / 10} GB and {facts.cpus} processors. If Postgres runs elsewhere, set its size above.</Text>
            ) : (
              <Text size={FS.meta} c="dimmed">This server’s agent has not reported its size. Set the memory and processors Postgres has.</Text>
            )}
            {!memGB || !cpus ? null : advice.length === 0 ? (
              <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-teal-light)' }}>
                <Text size={FS.body} fw={600}>These settings already suit this server.</Text>
              </Box>
            ) : (
              <>
                <Table verticalSpacing={6} fz={FS.meta} highlightOnHover>
                  <Table.Thead>
                    <Table.Tr>
                      <Table.Th w={32} />
                      <Table.Th>Setting</Table.Th>
                      <Table.Th>Now</Table.Th>
                      <Table.Th>Recommended</Table.Th>
                      {!narrow && <Table.Th>Why</Table.Th>}
                    </Table.Tr>
                  </Table.Thead>
                  <Table.Tbody>
                    {advice.map((a) => (
                      <Table.Tr key={a.name}>
                        <Table.Td>
                          <Checkbox size="xs" aria-label={`Include ${a.name}`} checked={!skipped.has(a.name)}
                            onChange={(e) => setSkipped((s) => { const n = new Set(s); if (e.currentTarget.checked) n.delete(a.name); else n.add(a.name); return n })} />
                        </Table.Td>
                        <Table.Td>
                          <Group gap={6} wrap="nowrap">
                            <Text size={FS.meta} ff="monospace">{a.name}</Text>
                            {a.restart && <Badge size="xs" variant="light" color="amber">restart</Badge>}
                            {!allowed(a.name) && <Badge size="xs" variant="light" color="rose">not permitted</Badge>}
                          </Group>
                          {narrow && <Text size={FS.micro} c="dimmed">{a.why}</Text>}
                        </Table.Td>
                        <Table.Td><Text size={FS.meta}>{a.current}</Text></Table.Td>
                        <Table.Td><Text size={FS.meta} fw={600}>{a.recommended}</Text></Table.Td>
                        {!narrow && <Table.Td><Text size={FS.micro} c="dimmed">{a.why}</Text></Table.Td>}
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
                {refused.length > 0 && (
                  <Text size={FS.meta} c="rose">
                    This role may not change {refused.map((a) => a.name).join(', ')}. ALTER SYSTEM needs a superuser
                    {privilege && privilege.version >= 150000 ? ', or GRANT ALTER SYSTEM ON PARAMETER to this role' : ''}.
                    A managed service (RDS, Cloud SQL, Azure) sets these in its own parameter group instead.
                    {' '}At DBA access, Argus applies them for you as the server’s postgres account.
                  </Text>
                )}
                {asPostgres && (
                  <Text size={FS.meta} c="dimmed">
                    Apply as postgres runs these through this server’s agent as Postgres’s own account, because ALTER SYSTEM needs a superuser.
                    It is recorded in this session and, where changes wait for approval, asked for first. This works when Postgres runs on the agent’s server.
                  </Text>
                )}
                <Group gap="xs">
                  {asPostgres && (
                    <ApplySettingsButton admin={admin} size="xs" changes={applyChanges(chosen)}
                      onDone={() => { setUndo(undoChanges(chosen, settings)); void refresh() }} />
                  )}
                  <Button size="xs" variant={asPostgres ? 'default' : 'filled'} leftSection={<IconCode size={14} />} disabled={chosen.length === 0 || !onOpenSql}
                    onClick={() => onOpenSql?.(applySql(chosen), 'Tuning')}>Open in editor</Button>
                  <Button size="xs" variant="default" leftSection={<IconArrowBackUp size={14} />} disabled={chosen.length === 0 || !onOpenSql}
                    onClick={() => onOpenSql?.(undoSql(chosen, settings), 'Undo tuning')}>Open undo</Button>
                  <Text size={FS.micro} c="dimmed">Keep the undo before applying: it restores the values read just now.</Text>
                </Group>
              </>
            )}
            {asPostgres && undo && (
              <Group gap="xs">
                <ApplySettingsButton admin={admin} size="xs" label="Put back as it was" changes={undo}
                  onDone={() => { setUndo(null); void refresh() }} />
                <Text size={FS.micro} c="dimmed">Restores {undo.map((c) => c.name).join(', ')} to the values read before you applied.</Text>
              </Group>
            )}
          </Stack>
        </ScrollArea>
      )}
    </PanelFrame>
  )
}
