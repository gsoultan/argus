import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Checkbox, Group, Loader, NumberInput, ScrollArea, SegmentedControl, Stack, Table, Text, Tooltip,
} from '@mantine/core'
import { IconArrowBackUp, IconCode, IconRefresh } from '@tabler/icons-react'
import { useQuery } from '@tanstack/react-query'
import { FS } from '~/theme'
import * as live from '~/lib/live'
import { PanelFrame, type AdminPanelProps, type Collected } from '~/components/DatabaseAdmin'
import {
  PERSISTED_SQL, TUNED, VARIABLES_SQL, VERSION_SQL, applySql, canPersist, isMariaDB, recommend, undoSql,
  type MySQLServer, type Storage, type Workload,
} from '~/lib/mysqlTuning'

/*
The Tuning panel for MySQL and MariaDB: the InnoDB buffer pool, redo log and
I/O settings and the in-memory temporary table limits, from the memory its
server's agent reports, and the statements that set them and put them back.
As with Postgres's, nothing runs from here: the statements open in an editor
tab. The arithmetic is lib/mysqlTuning, which is pure and tested.
*/

export interface MySQLTuningPanelProps extends AdminPanelProps {
  assetId: string
  onOpenSql: (sql: string, name: string) => void
}

const GB = 1024 ** 3

async function read(p: MySQLTuningPanelProps): Promise<{ server?: MySQLServer; error?: Collected['error'] }> {
  const vars = await p.collect(VARIABLES_SQL, TUNED.length)
  if (vars.error) return { error: vars.error }
  const ver = await p.collect(VERSION_SQL, 1)
  if (ver.error) return { error: ver.error }
  const version = ver.rows[0]?.[0] ?? ''
  const persisted = new Set<string>()
  if (canPersist(version)) {
    // performance_schema may be off; then nothing counts as persisted, and
    // undo resets rather than sets.
    const pr = await p.collect(PERSISTED_SQL, TUNED.length)
    if (!pr.error) for (const r of pr.rows) if (r[0]) persisted.add(r[0].toLowerCase())
  }
  const variables: Record<string, string> = {}
  for (const r of vars.rows) if (r[0]) variables[r[0].toLowerCase()] = r[1] ?? ''
  return { server: { version, variables, persisted } }
}

export function MySQLTuningPanel(props: MySQLTuningPanelProps) {
  const { narrow, onBack, onOpenSql, assetId } = props
  const [server, setServer] = useState<MySQLServer | null>(null)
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
    if (r.error || !r.server) { setError(r.error ?? { error: 'the server returned no variables' }); return }
    setError(null)
    setServer(r.server)
    setSkipped(new Set())
  }, [])
  useEffect(() => { void refresh() }, [refresh])

  const advice = useMemo(() => server && memGB && cpus
    ? recommend({ memoryBytes: memGB * GB, cpus, storage }, server, workload)
    : [], [server, memGB, cpus, storage, workload])
  const chosen = advice.filter((a) => !skipped.has(a.name))
  const product = server && isMariaDB(server.version) ? 'MariaDB' : 'MySQL'

  return (
    <PanelFrame title="Tuning" narrow={narrow} onBack={onBack}
      blurb="What this server's InnoDB and temporary table settings should be for its memory and disks. Nothing changes until you run the statements, which are checked, approved and recorded like anything typed."
      right={(
        <Tooltip label="Read the settings again" withArrow>
          <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Read the settings again"><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
      )}>
      {error ? (
        <Box p="md">
          <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
            <Text size={FS.body} fw={600}>The server refused this: {error.error}</Text>
          </Box>
        </Box>
      ) : !server ? (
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
              <Text size={FS.meta} c="dimmed">The server’s agent reports {Math.round((facts.memoryBytes / GB) * 10) / 10} GB and {facts.cpus} processors. If {product} runs elsewhere, set its size above.</Text>
            ) : (
              <Text size={FS.meta} c="dimmed">This server’s agent has not reported its size. Set the memory and processors {product} has.</Text>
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
                          </Group>
                          {narrow && <Text size={FS.micro} c="dimmed">{a.why}</Text>}
                        </Table.Td>
                        <Table.Td><Text size={FS.meta}>{a.current}</Text></Table.Td>
                        <Table.Td><Text size={FS.meta} fw={600}>{a.words}</Text></Table.Td>
                        {!narrow && <Table.Td><Text size={FS.micro} c="dimmed">{a.why}</Text></Table.Td>}
                      </Table.Tr>
                    ))}
                  </Table.Tbody>
                </Table>
                <Text size={FS.micro} c="dimmed" maw={760}>
                  {canPersist(server.version)
                    ? 'SET PERSIST changes a setting now and keeps it across restarts. '
                    : `${product} ${server.version} has no SET PERSIST: SET GLOBAL lasts until the next restart, and the statements say what to add to the config file. `}
                  Changing them needs SYSTEM_VARIABLES_ADMIN or SUPER; a managed service (RDS, Cloud SQL, Azure) sets them in its own parameter group instead.
                </Text>
                <Group gap="xs">
                  <Button size="xs" leftSection={<IconCode size={14} />} disabled={chosen.length === 0}
                    onClick={() => onOpenSql(applySql(chosen, server), 'Tuning')}>Open in editor</Button>
                  <Button size="xs" variant="default" leftSection={<IconArrowBackUp size={14} />} disabled={chosen.length === 0}
                    onClick={() => onOpenSql(undoSql(chosen, server), 'Undo tuning')}>Open undo</Button>
                  <Text size={FS.micro} c="dimmed">Keep the undo before applying: it restores the values read just now.</Text>
                </Group>
              </>
            )}
          </Stack>
        </ScrollArea>
      )}
    </PanelFrame>
  )
}
