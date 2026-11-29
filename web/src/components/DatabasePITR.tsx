import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ActionIcon, Badge, Box, Button, Checkbox, Code, Group, Loader, NumberInput, ScrollArea, Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { IconRefresh, IconRestore, IconTrash } from '@tabler/icons-react'
import { FS, SP } from '~/theme'
import { absTime, bytes } from '~/components/primitives'
import { PanelFrame, type AdminPanelProps } from '~/components/DatabaseAdmin'

/*
Point-in-time recovery for the Postgres server this database runs on. It
works on the whole server, because that is what replaying the write-ahead
log restores. Restoring makes a copy of the server as it was at a moment,
on its own port beside the live one (127.0.0.1 only); nothing is written
to the live server. A database is then copied out of the copy with the
ordinary Backups restore, or inspected there from the server.

Every change is an admin operation the agent records before it runs
(tunnel/pgpitr.go); the archive lives on the database's server.
*/

export interface PITRBase { name: string; started: string; finished: string; bytes: number; startWal: string }
export interface PITRCopy { name: string; target: string; port: number; running: boolean; error?: string }
export interface PGPITR {
  supported: boolean
  why?: string
  archiving: boolean
  pending?: boolean
  otherArchiveCommand?: string
  keep: number
  lastArchived?: string
  lastArchivedWal?: string
  failed: number
  lastFailed?: string
  bases: PITRBase[]
  copies: PITRCopy[]
  walBytes: number
  earliest?: string
  latest?: string
  restarted?: boolean
  restartError?: string
}

export interface PITRPanelProps extends AdminPanelProps {
  pgPort: number
}

/** A datetime-local value, in the viewer's time zone, for an ISO time. */
export function toLocalInput(iso: string): string {
  const d = new Date(iso)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

/** Whether a moment can be restored now, and why not. */
export function restorable(st: PGPITR, localValue: string): { ok: boolean; iso?: string; why?: string } {
  if (!st.earliest) return { ok: false, why: 'Take a base backup first.' }
  const t = new Date(localValue)
  if (Number.isNaN(t.getTime())) return { ok: false, why: 'Choose a date and time.' }
  const iso = new Date(Math.floor(t.getTime() / 1000) * 1000).toISOString().replace('.000Z', 'Z')
  if (t < new Date(st.earliest)) return { ok: false, why: `The earliest moment is ${absTime(st.earliest)}.` }
  if (st.latest && t > new Date(st.latest)) return { ok: false, why: `The latest archived moment is ${absTime(st.latest)}; wait a minute for newer.` }
  return { ok: true, iso }
}

export function PITRPanel(props: PITRPanelProps) {
  const { narrow, onBack, admin, level, pgPort } = props
  const [st, setSt] = useState<PGPITR | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState<string | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])

  const refresh = useCallback(async () => {
    const r = await admin<PGPITR>({ kind: 'pitr.status' })
    if (!alive.current) return
    if (r.error || !r.data) { setError(r.error?.error ?? 'the agent did not answer'); return }
    setError(null)
    setSt(r.data)
  }, [admin])
  useEffect(() => { if (level === 'dba') void refresh() }, [refresh, level])

  const run = async (what: string, op: Parameters<typeof admin>[0]) => {
    setBusy(what)
    setError(null)
    const r = await admin<PGPITR>(op)
    if (!alive.current) return
    setBusy(null)
    if (r.error || !r.data) { setError(r.error?.error ?? 'failed'); return }
    setSt(r.data)
  }

  return (
    <PanelFrame title="Point-in-time" narrow={narrow} onBack={onBack}
      blurb="Restore this Postgres server as it was at any moment: a copy starts beside the live server, which is never touched."
      right={(
        <Tooltip label="Read again" withArrow>
          <ActionIcon variant="subtle" onClick={() => void refresh()} aria-label="Read again" disabled={level !== 'dba'}><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
      )}>
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Stack gap="md" p="md" maw={1100}>
          {level !== 'dba' ? (
            <Text size={FS.body} c="dimmed">Point-in-time recovery is DBA work.</Text>
          ) : (
            <>
              {error && (
                <Box p="sm" style={{ borderRadius: 8, background: 'var(--mantine-color-rose-light)', color: 'var(--mantine-color-rose-light-color)' }}>
                  <Text size={FS.body} fw={600}>{error}</Text>
                </Box>
              )}
              {!st ? (
                !error && <Group gap="xs"><Loader size={16} /><Text size={FS.meta} c="dimmed">Asking the agent…</Text></Group>
              ) : !st.supported ? (
                <Text size={FS.body}>Point-in-time recovery is not available here: {st.why}.</Text>
              ) : (
                <>
                  <Archiving st={st} busy={busy} onEnable={(keep, restart) => void run('enable', { kind: 'pitr.enable', pitr: { keep, restart } })} />
                  {st.archiving && (
                    <Bases st={st} busy={busy} onBase={() => void run('base', { kind: 'pitr.base', pitr: { keep: st.keep } })} />
                  )}
                  {st.archiving && st.bases.length > 0 && (
                    <RestoreForm st={st} busy={busy} pgPort={pgPort}
                      onRestore={(target, port) => void run('restore', { kind: 'pitr.restore', pitr: { target, port } })} />
                  )}
                  {st.copies.length > 0 && (
                    <Copies copies={st.copies} narrow={narrow} busy={busy} onDrop={(copy) => void run('drop', { kind: 'pitr.drop', pitr: { copy } })} />
                  )}
                </>
              )}
            </>
          )}
        </Stack>
      </ScrollArea>
    </PanelFrame>
  )
}

function Archiving({ st, busy, onEnable }: { st: PGPITR; busy: string | null; onEnable: (keep: number, restart: boolean) => void }) {
  const [keep, setKeep] = useState(st.keep || 7)
  const [restart, setRestart] = useState(false)
  if (st.archiving) {
    return (
      <Group gap="xs">
        <Badge color={st.lastFailed ? 'amber' : 'teal'} variant="light">archiving</Badge>
        <Text size={FS.meta}>
          {st.lastArchived ? `Last segment archived ${absTime(st.lastArchived)}` : 'No segment archived yet'}
          {`; ${bytes(st.walBytes)} of WAL kept.`}
          {st.lastFailed && ` Archiving failed at ${absTime(st.lastFailed)} (${st.failed} times since the server started); check the server's log.`}
        </Text>
      </Group>
    )
  }
  if (st.otherArchiveCommand) {
    return (
      <Text size={FS.body}>
        This server already archives WAL with its own <Code>archive_command</Code> ({st.otherArchiveCommand}). Argus does not replace it.
      </Text>
    )
  }
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>{st.pending ? 'Archiving is set and waits for Postgres to restart.' : 'WAL archiving is off.'}</Text>
      <Text size={FS.meta} c="dimmed">
        Turning it on has Postgres copy each finished write-ahead log segment into an archive on this server, at least once a minute.
        It needs one restart of Postgres, which ends every connection for a few seconds.
      </Text>
      <Group gap="md" align="flex-end">
        <NumberInput label="Base backups to keep" size="xs" w={170} value={keep} onChange={(v) => setKeep(Number(v) || 1)} min={1} max={90} allowDecimal={false} />
        <Checkbox label="Restart Postgres now" checked={restart} onChange={(e) => setRestart(e.currentTarget.checked)} />
        <Button size="xs" loading={busy === 'enable'} onClick={() => onEnable(keep, restart)}>{st.pending ? 'Restart now' : 'Turn on archiving'}</Button>
      </Group>
      {st.restartError && <Text size={FS.meta} c="rose">Postgres was not restarted: {st.restartError}</Text>}
    </Stack>
  )
}

function Bases({ st, busy, onBase }: { st: PGPITR; busy: string | null; onBase: () => void }) {
  return (
    <Stack gap={SP.cozy}>
      <Group justify="space-between">
        <Text size={FS.body} fw={600}>Base backups</Text>
        <Button size="xs" variant="default" loading={busy === 'base'} onClick={onBase}>Take one now</Button>
      </Group>
      {st.bases.length === 0 ? (
        <Text size={FS.meta} c="dimmed">None yet. A restore starts from a base backup and replays the WAL after it, so take one now.</Text>
      ) : (
        <Table verticalSpacing={4} fz={FS.meta}>
          <Table.Thead><Table.Tr><Table.Th>Finished</Table.Th><Table.Th>Size</Table.Th><Table.Th>WAL from</Table.Th></Table.Tr></Table.Thead>
          <Table.Tbody>
            {[...st.bases].reverse().map((b) => (
              <Table.Tr key={b.name}>
                <Table.Td>{absTime(b.finished)}</Table.Td>
                <Table.Td>{bytes(b.bytes)}</Table.Td>
                <Table.Td><Code fz={FS.micro}>{b.startWal}</Code></Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      )}
      <Text size={FS.micro} c="dimmed">The newest {st.keep} are kept, with the WAL they need. Take one daily, or after large loads, to keep restores quick.</Text>
    </Stack>
  )
}

function RestoreForm({ st, busy, pgPort, onRestore }: {
  st: PGPITR; busy: string | null; pgPort: number; onRestore: (target: string, port: number) => void
}) {
  const [at, setAt] = useState(() => toLocalInput(st.latest ?? st.earliest ?? new Date().toISOString()))
  const used = new Set([pgPort, ...st.copies.map((c) => c.port)])
  const [port, setPort] = useState(() => { let p = pgPort + 10000 > 65535 ? 15432 : pgPort + 10000; while (used.has(p)) p++; return p })
  const check = restorable(st, at)
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>Restore a moment</Text>
      <Text size={FS.meta} c="dimmed">
        From {st.earliest ? absTime(st.earliest) : '—'} to {st.latest ? absTime(st.latest) : '—'}. The copy holds every database of this
        server as it was then, listens on 127.0.0.1 only, and runs until you remove it or the server reboots.
      </Text>
      <Group gap="md" align="flex-end">
        <TextInput type="datetime-local" step={1} label="Moment (your time)" size="xs" w={230} value={at} onChange={(e) => setAt(e.currentTarget.value)} />
        <NumberInput label="Port for the copy" size="xs" w={140} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1024} max={65535} allowDecimal={false} />
        <Button size="xs" leftSection={<IconRestore size={14} />} loading={busy === 'restore'} disabled={!check.ok || used.has(port)}
          onClick={() => check.iso && onRestore(check.iso, port)}>Restore a copy</Button>
      </Group>
      {!check.ok && <Text size={FS.meta} c="dimmed">{check.why}</Text>}
      {busy === 'restore' && <Text size={FS.meta} c="dimmed">Replaying the write-ahead log up to that moment. A large server takes a while.</Text>}
    </Stack>
  )
}

function Copies({ copies, narrow, busy, onDrop }: { copies: PITRCopy[]; narrow: boolean; busy: string | null; onDrop: (name: string) => void }) {
  const [confirm, setConfirm] = useState<string | null>(null)
  return (
    <Stack gap={SP.cozy}>
      <Text size={FS.body} fw={600}>Restored copies</Text>
      <Table verticalSpacing={4} fz={FS.meta}>
        <Table.Thead><Table.Tr><Table.Th>As of</Table.Th><Table.Th>Where</Table.Th><Table.Th>State</Table.Th><Table.Th /></Table.Tr></Table.Thead>
        <Table.Tbody>
          {copies.map((c) => (
            <Table.Tr key={c.name}>
              <Table.Td>{absTime(c.target)}</Table.Td>
              <Table.Td>{narrow ? c.port : <Code fz={FS.micro}>psql -h 127.0.0.1 -p {c.port}</Code>}</Table.Td>
              <Table.Td>
                {c.running ? <Badge size="sm" variant="light" color="teal">running</Badge>
                  : <Tooltip label={c.error} withArrow multiline w={260}><Badge size="sm" variant="light" color="slate">stopped</Badge></Tooltip>}
              </Table.Td>
              <Table.Td>
                {confirm === c.name ? (
                  <Group gap={4} wrap="nowrap">
                    <Button size="compact-xs" color="rose" loading={busy === 'drop'} onClick={() => { setConfirm(null); onDrop(c.name) }}>Remove</Button>
                    <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep</Button>
                  </Group>
                ) : (
                  <ActionIcon variant="subtle" color="rose" aria-label={`Remove the copy as of ${c.target}`} onClick={() => setConfirm(c.name)}><IconTrash size={14} /></ActionIcon>
                )}
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Stack>
  )
}
