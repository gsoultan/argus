import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Checkbox, Code, Group, Loader, NumberInput, Progress, Radio, ScrollArea, Stack, Table, Text,
} from '@mantine/core'
import { IconAlertTriangle, IconLock, IconRefresh } from '@tabler/icons-react'
import { FS, SP } from '~/theme'
import { notifyOk } from '~/lib/notify'
import {
  durationWords, full, groupBackends, idleFor, nearlyFull, ordinary, reserveCeiling, reserveDoneWords, reserveState, versionWords,
  type PGConns,
} from '~/lib/pgConns'
import { usePreview } from '~/components/DatabaseExtensions'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminFailure, type AdminPanelProps } from '~/components/DatabaseAdmin'

/*
Connections: who holds this Postgres server's connections, ending the ones
that should go, and keeping a few slots so Argus's people can always get in
(internal/tunnel/pgconns.go). Everything runs as the server's postgres
account, which signs in on a superuser slot, so this panel works on a server
that is full; a session opened on one shows nothing else (`fullSession`).

It never shows what a connection runs: who, from where, in what state and
for how long is enough to know which to end, and what an application runs
is its own.
*/

export function ConnectionsPanel({ admin, level, narrow, onBack, onAskForAccess, fullSession, writesNeedApproval }: AdminPanelProps & {
  /** This session opened on a full server, without a connection of its own. */
  fullSession?: boolean
  writesNeedApproval?: boolean
}) {
  const [data, setData] = useState<PGConns | null>(null)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [asOf, setAsOf] = useState<Date | null>(null)
  const [busy, setBusy] = useState(false)
  const [picked, setPicked] = useState<Set<string>>(new Set())
  const [ending, setEnding] = useState(false)
  const [endFail, setEndFail] = useState<AdminFailure | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const show = useCallback((d: PGConns) => {
    setData(d)
    setAsOf(new Date())
    // A pick that has gone is not kept: it would end nothing, or another.
    const keys = new Set(d.backends.map((b) => b.key))
    setPicked((p) => new Set([...p].filter((k) => keys.has(k))))
  }, [])
  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await admin<PGConns>({ kind: 'connections' })
    if (!alive.current) return
    if (r.error) setFailure(r.error)
    else if (r.data) { setFailure(null); show(r.data) }
    setBusy(false)
  }, [admin, show])
  useEffect(() => { if (level === 'dba') void refresh() }, [refresh, level])

  const groups = useMemo(() => groupBackends(data?.backends ?? []), [data])

  if (level !== 'dba') {
    return (
      <PanelFrame title="Connections" narrow={narrow} onBack={onBack} blurb="Who holds this server’s connections, and keeping slots so Argus can always get in.">
        <NeedsDBA level={level} what="Reading and ending the server’s connections" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }

  const end = async () => {
    setEnding(true)
    setEndFail(null)
    const keys = [...picked]
    const r = await admin<PGConns>({ kind: 'connections.end', conns: { keys } })
    if (!alive.current) return
    setEnding(false)
    if (r.error || !r.data) { setEndFail(r.error ?? { error: 'no answer' }); return }
    const ended = r.data.ended ?? 0
    notifyOk('Connections ended', ended === keys.length
      ? `${ended} ended.`
      : `${ended} of ${keys.length} ended; the rest had already gone or changed, and were left alone.`)
    setPicked(new Set())
    show(r.data)
  }

  const o = data ? ordinary(data) : 0
  const pct = data && o > 0 ? Math.min(100, Math.round((data.inUse / o) * 100)) : 0
  const meterColor = !data ? 'slate' : full(data) ? 'rose' : nearlyFull(data) ? 'amber' : 'teal'
  const pick = (keys: string[]) => setPicked(new Set(keys))

  return (
    <PanelFrame title="Connections" narrow={narrow} onBack={onBack}
      blurb="Every connection to this Postgres server, without what it runs. Reading, ending and keeping slots run as the server’s postgres account, which still gets in when the server is full; each change is in this session’s recording."
      right={<ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Refresh"><IconRefresh size={16} /></ActionIcon>}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        {fullSession && (
          <Alert m="md" mb={0} color="rose" icon={<IconAlertTriangle size={16} />} title="Postgres is out of connections">
            <Text size={FS.meta}>
              Postgres refused this session’s own connection (SQLSTATE 53300), so it opened for Connections only. End what holds the slots below,
              then open the database again. Keeping a few slots for Argus stops this happening next time.
            </Text>
          </Alert>
        )}
        {failure ? <Box p="md"><AdminRefused error={failure} /></Box> : !data ? <Loader size={16} m="md" /> : (
          <Stack gap={SP.cozy} p="md">
            <Box>
              <Group gap="xs" align="baseline">
                <Text size={FS.body} fw={650}>
                  {Math.min(data.inUse, o)} of {o} connections taken
                  {data.inUse > o && <Text span size={FS.meta} c="dimmed" fw={400}> and {data.inUse - o} on superuser slots</Text>}
                </Text>
                {asOf && <Text size={FS.micro} c="dimmed" ml="auto">as of {asOf.toLocaleTimeString()}</Text>}
              </Group>
              <Progress value={pct} color={meterColor} size="sm" mt={4} aria-label={`${pct}% of the connections ordinary roles may open`} />
              <Text size={FS.micro} c="dimmed" mt={4}>
                max_connections is {data.max}: {data.superuserReserved} kept for superusers
                {data.reserved > 0 ? `, ${data.reserved} by reserved_connections${data.argusReserved ? ' for Argus' : ''}` : ''}, {o} for everyone else.
                Postgres {versionWords(data.versionNum)}.
              </Text>
            </Box>
            {!fullSession && nearlyFull(data) && (
              <Alert color={full(data) ? 'rose' : 'amber'} icon={<IconAlertTriangle size={16} />}>
                <Text size={FS.meta}>
                  {full(data) ? 'Every connection ordinary roles may open is taken: applications are refused, and so is anyone opening a database here through Argus.'
                    : 'Nine in ten of the connections ordinary roles may open are taken. When the rest go, applications are refused, and so is anyone opening a database here through Argus.'}
                  {' '}End what should not be there below{reserveState(data) === 'kept' ? '.' : ', and keep a few slots for Argus.'}
                </Text>
              </Alert>
            )}

            <Reserve data={data} admin={admin} onDone={show} writesNeedApproval={writesNeedApproval} />

            <Box>
              <Text size={FS.micro} c="dimmed" tt="uppercase" fw={600} style={{ letterSpacing: '.06em' }}>Who holds them</Text>
              <Table verticalSpacing={3} fz={12} mt={4} striped>
                <Table.Thead>
                  <Table.Tr><Table.Th>Role</Table.Th><Table.Th>Application</Table.Th><Table.Th ta="right">Connections</Table.Th><Table.Th ta="right">Idle</Table.Th>{!narrow && <Table.Th ta="right">Longest in its state</Table.Th>}</Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {groups.map((g) => (
                    <Table.Tr key={`${g.role}\u0000${g.app}`}>
                      <Table.Td><Text size={FS.meta} ff="monospace">{g.role}</Text>{g.superuser && <Badge size="xs" variant="light" color="slate" ml={4}>superuser</Badge>}</Table.Td>
                      <Table.Td><Text size={FS.meta} c={g.app ? undefined : 'dimmed'}>{g.app || 'not named'}</Text></Table.Td>
                      <Table.Td ta="right"><Text size={FS.meta} fw={600}>{g.count}</Text></Table.Td>
                      <Table.Td ta="right"><Text size={FS.meta}>{g.idle + g.idleInTx}{g.idleInTx ? ` (${g.idleInTx} in a transaction)` : ''}</Text></Table.Td>
                      {!narrow && <Table.Td ta="right"><Text size={FS.meta}>{durationWords(g.longestS)}</Text></Table.Td>}
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            </Box>

            <Box>
              <Group gap="xs" wrap="wrap">
                <Text size={FS.micro} c="dimmed" tt="uppercase" fw={600} style={{ letterSpacing: '.06em', flex: 1 }}>End connections</Text>
                <Button size="compact-xs" variant="default" onClick={() => pick(idleFor(data.backends, 600))}>Idle 10 min or more ({idleFor(data.backends, 600).length})</Button>
                <Button size="compact-xs" variant="default" onClick={() => pick(idleFor(data.backends, 3600))}>Idle an hour or more ({idleFor(data.backends, 3600).length})</Button>
                {picked.size > 0 && <Button size="compact-xs" variant="subtle" onClick={() => pick([])}>Clear</Button>}
              </Group>
              <Text size={FS.micro} c="dimmed" mt={4}>
                Ending a connection rolls back whatever it had not committed, and its application must connect again. A superuser’s connection is not ended here.
                {writesNeedApproval ? ' This database’s changes wait for approval, so this does too.' : ''}
              </Text>
              <Table verticalSpacing={2} fz={12} mt={4} highlightOnHover>
                <Table.Thead>
                  <Table.Tr>
                    <Table.Th w={28}></Table.Th><Table.Th>pid</Table.Th><Table.Th>Role</Table.Th>{!narrow && <Table.Th>Application</Table.Th>}
                    {!narrow && <Table.Th>Database</Table.Th>}{!narrow && <Table.Th>From</Table.Th>}<Table.Th>State</Table.Th><Table.Th ta="right">For</Table.Th>
                  </Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {data.backends.map((b) => (
                    <Table.Tr key={b.key}>
                      <Table.Td>
                        <Checkbox size="xs" disabled={b.superuser} checked={picked.has(b.key)} aria-label={`End connection ${b.pid}`}
                          onChange={(e) => {
                            const on = e.currentTarget.checked
                            setPicked((p) => { const n = new Set(p); if (on) n.add(b.key); else n.delete(b.key); return n })
                          }} />
                      </Table.Td>
                      <Table.Td><Text size={FS.micro} ff="monospace">{b.pid}</Text></Table.Td>
                      <Table.Td><Text size={FS.micro} ff="monospace">{b.role}</Text></Table.Td>
                      {!narrow && <Table.Td><Text size={FS.micro} lineClamp={1}>{b.app || '—'}</Text></Table.Td>}
                      {!narrow && <Table.Td><Text size={FS.micro} ff="monospace">{b.database || '—'}</Text></Table.Td>}
                      {!narrow && <Table.Td><Text size={FS.micro} ff="monospace">{b.client || '—'}</Text></Table.Td>}
                      <Table.Td><Text size={FS.micro} c={(b.state ?? '').startsWith('idle in transaction') ? 'amber' : undefined}>{b.state || '—'}</Text></Table.Td>
                      <Table.Td ta="right"><Text size={FS.micro}>{durationWords(b.stateS)}</Text></Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
              {data.more && <Text size={FS.micro} c="dimmed" mt={4}>Only the first {data.backends.length} are listed, idle ones first.</Text>}
              {endFail && <Box mt="sm"><AdminRefused error={endFail} /></Box>}
              <Group mt="sm" gap="xs">
                <Button size="xs" color="rose" disabled={picked.size === 0} loading={ending} onClick={() => void end()}>
                  {picked.size ? `End ${picked.size} connection${picked.size === 1 ? '' : 's'}` : 'Pick connections to end'}
                </Button>
              </Group>
            </Box>
          </Stack>
        )}
      </ScrollArea>
    </PanelFrame>
  )
}

/*
Keeping slots for Argus: reserved_connections, with
pg_use_reserved_connections granted to argus_people. Read at start, so it
works from the next restart; the person chooses now or later, nothing
preselected, because a restart ends every connection.
*/
function Reserve({ data, admin, onDone, writesNeedApproval }: {
  data: PGConns; admin: AdminPanelProps['admin']; onDone: (d: PGConns) => void; writesNeedApproval?: boolean
}) {
  const state = reserveState(data)
  const ceiling = reserveCeiling(data)
  const [open, setOpen] = useState(false)
  const [n, setN] = useState(Math.min(3, ceiling))
  const [when, setWhen] = useState<'' | 'now' | 'later'>('')
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null)
  const restart = when === 'now'
  const preview = usePreview(admin, open ? { kind: 'connections.reserve', conns: { reserve: n }, restart: restart || undefined } : null)

  if (state === 'old') {
    return (
      <Alert color="slate" icon={<IconLock size={16} />} title="Keeping slots for Argus needs Postgres 16">
        <Text size={FS.meta}>
          Postgres {versionWords(data.versionNum)} keeps connections for superusers only; reserved_connections came in Postgres 16. Argus does not hand out
          superuser for this. Instead, when this server is full, someone with DBA access can still open a database here: the session opens for
          Connections only, through the server’s postgres account, so what holds the slots can be ended.
        </Text>
      </Alert>
    )
  }
  if (state === 'kept' && !open) {
    return (
      <Group gap="xs" wrap="nowrap">
        <Badge color="teal" variant="light">kept for Argus</Badge>
        <Text size={FS.meta} style={{ flex: 1 }}>{data.reserved} slots are kept for Argus’s people: when the server is full, they still get in.</Text>
        <Button size="compact-xs" variant="subtle" onClick={() => { setN(data.reserved); setOpen(true) }}>Change</Button>
      </Group>
    )
  }
  if (state === 'waiting' && !open) {
    return (
      <Alert color="amber" icon={<IconAlertTriangle size={16} />} title="Waiting for a restart">
        <Group gap="sm" wrap="nowrap" align="center">
          <Text size={FS.meta} style={{ flex: 1 }}>
            {data.reservedNext} slots are set aside for Argus, but Postgres reads that only when it starts. Until it restarts, a full server still locks Argus’s people out.
          </Text>
          <Button size="compact-xs" variant="light" color="amber" onClick={() => { setN(data.reservedNext); setOpen(true) }}>Restart or change</Button>
        </Group>
      </Alert>
    )
  }
  if (!open) {
    return (
      <Alert color="azure" icon={<IconLock size={16} />} title="Keep a few slots for Argus">
        <Group gap="sm" wrap="nowrap" align="center">
          <Text size={FS.meta} style={{ flex: 1 }}>
            Nothing is kept for Argus’s people now, so when this server is full they are locked out with the applications. A few slots of
            reserved_connections, which only argus_people may use, keep the way in open without making anyone a superuser.
          </Text>
          <Button size="compact-xs" variant="light" onClick={() => setOpen(true)} disabled={ceiling < 1}>Keep slots</Button>
        </Group>
      </Alert>
    )
  }

  const run = async () => {
    setBusy(true)
    setFailure(null)
    const r = await admin<PGConns>({ kind: 'connections.reserve', conns: { reserve: n }, restart })
    setBusy(false)
    if (r.error || !r.data) { setFailure(r.error ?? { error: 'no answer' }); return }
    const words = reserveDoneWords(r.data, n)
    setResult(words)
    if (words.ok) notifyOk('Slots for Argus', words.text)
    onDone(r.data)
  }
  const sameAsNow = n === (data.pendingRestart ? data.reservedNext : data.reserved) && data.argusReserved
  const ready = !busy && !result && when !== '' && !(sameAsNow && !restart)

  return (
    <Box p="sm" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
      <Text fw={650} size={FS.body}>Keep slots for Argus</Text>
      <Text size={FS.meta} c="dimmed">
        Sets reserved_connections and lets argus_people, the group every person Argus lets in belongs to, use those slots. Applications keep the rest.
        Postgres reads reserved_connections only when it starts.
      </Text>
      <Stack gap={SP.cozy} mt="sm">
        <NumberInput size="xs" maw={200} label="Slots to keep" min={0} max={ceiling} value={n} onChange={(v) => setN(Math.max(0, Math.min(ceiling, Number(v) || 0)))}
          description={n === 0 ? 'Stops keeping any.' : `Leaves ${data.max - data.superuserReserved - n} for applications.`} />
        <Radio.Group value={when} onChange={(v) => setWhen(v as 'now' | 'later')}>
          <Stack gap={6}>
            <Radio size="xs" value="now" disabled={!data.service}
              label={`Restart Postgres now (${data.service ?? 'no service found'})`}
              description={data.service
                ? `Every open connection ends: ${data.inUse} now, this session included. On a full server that is also what frees the slots. Applications reconnect if they retry.`
                : 'Argus found no systemd service for Postgres on this server, so it cannot restart it. Restart it there.'} />
            <Radio size="xs" value="later" label="Leave it for the next restart"
              description="Nothing is interrupted. The slots are kept from when Postgres next restarts; this panel says “waiting for a restart” until then." />
          </Stack>
        </Radio.Group>
        {preview.error ? <AdminRefused error={preview.error} /> : preview.sql && (
          <>
            <Text size={FS.micro} c="dimmed">This runs as the server’s postgres account and is recorded in this session.{writesNeedApproval ? ' This database’s changes wait for approval, so this does too.' : ''}</Text>
            <Code block fz={12} style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{preview.sql}</Code>
          </>
        )}
      </Stack>
      {failure && <Box mt="sm"><AdminRefused error={failure} /></Box>}
      {result && <Alert mt="sm" color={result.ok ? 'teal' : 'rose'}><Text size={FS.meta}>{result.text}</Text></Alert>}
      <Group mt="sm" gap="xs">
        {!result && (
          <Button size="xs" color={restart ? 'amber' : undefined} onClick={() => void run()} disabled={!ready} loading={busy}>
            {restart ? 'Keep slots and restart Postgres' : 'Keep slots'}
          </Button>
        )}
        <Button size="xs" variant="default" onClick={() => { setOpen(false); setResult(null); setFailure(null); setWhen('') }}>{result ? 'Done' : 'Cancel'}</Button>
      </Group>
    </Box>
  )
}
