import { useEffect, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Anchor, Badge, Box, Button, Code, Group, List, Stack, Table, Text } from '@mantine/core'
import { SectionCard } from '~/components/page'
import {
  DBPROXY_OWN_LOOKUP_ROLE, DBPROXY_REHEARSE_PORT, PGBOUNCER_WATCH_MINUTES, answerError,
  type DBProxy, type DBProxyRequest, type PgBouncerFound,
} from '~/lib/dbProxyApi'
import { useChangeDBProxy } from '~/lib/dbProxyQueries'
import { ReplaceProgress } from './ReplaceProgress'
import { FS, SP } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * Replacing a PgBouncer on this server with a pool. One button does it:
 * Argus makes its own sign-in check in Postgres, starts the pool beside
 * PgBouncer, lets PgBouncer finish and stop, and moves the pool onto its
 * port and socket. It comes back by itself if the pool stops answering in
 * the next 15 minutes, and roll back works after. Trying the pool beside
 * PgBouncer first is optional. Nothing is uninstalled or deleted.
 */
export function ReplacePgBouncer({ asset, bouncer: b, proxies }: { asset: Asset; bouncer: PgBouncerFound; proxies: DBProxy[] }) {
  const change = useChangeDBProxy(asset.id)
  const qc = useQueryClient()
  const [err, setErr] = useState<string | null>(null)
  const [confirm, setConfirm] = useState<'replace' | 'rollback' | null>(null)
  const [showDatabases, setShowDatabases] = useState(false)
  // Set when Replace or Try runs from here: its steps are shown, and the
  // steps of an earlier run, still on the agent for ten minutes, are not.
  const [watched, setWatched] = useState<{ stale?: string } | null>(null)
  const run = (req: DBProxyRequest, done?: () => void) => {
    setErr(null)
    if (req.op === 'pgbouncer.replace' || req.op === 'pgbouncer.rehearse') setWatched({ stale: b.progress?.started })
    // A failed answer does not replace the list: read it once more for the
    // steps as the agent left them.
    const reread = () => { void qc.invalidateQueries({ queryKey: ['dbproxy', asset.id] }) }
    change.mutate(req, {
      onSuccess: (a) => { const e = answerError(a); setErr(e); if (e) reread(); else done?.() },
      onError: (e) => { setErr(e.message); reread() },
    })
  }
  const carried = b.databases.filter((d) => d.carry !== 'skip')
  const left = b.databases.filter((d) => d.carry === 'skip')
  const trial = proxies.find((p) => p.port === DBPROXY_REHEARSE_PORT && !b.replaced)
  const step = b.replaced ? (b.enabled ? 'replaced' : 'kept') : trial ? 'trial' : 'found'
  const canReplace = carried.length > 0 && !!b.unit
  const busy = change.isPending
  const progress = b.progress && b.progress.started !== watched?.stale ? b.progress : undefined
  const live = !!progress && !progress.finished
  const showProgress = live || (!!watched && (busy || !!progress))
  usePollWhile(asset.id, live || (!!watched && busy))

  return (
    <SectionCard
      title={`PgBouncer on port ${b.port}`}
      badge={<StepBadge step={step} />}
      description={
        step === 'found' ? `Argus can take over port ${b.port} from PgBouncer. Applications keep connecting to the same port, as the same roles.`
          : step === 'trial' ? `A pool runs beside PgBouncer on port ${DBPROXY_REHEARSE_PORT} for you to try. PgBouncer still serves port ${b.port}.`
            : step === 'replaced' ? `Argus’s pool serves port ${b.port} now. PgBouncer is stopped, not removed.`
              : `Argus’s pool serves port ${b.port}. PgBouncer is stopped and will not start at boot. Nothing was uninstalled.`
      }
    >
      <Stack gap="sm" data-testid="replace-pgbouncer" id={pgBouncerAnchor(b.port)}>
        <Steps step={step} />

        {(step === 'found' || step === 'trial') && (
          <>
            <Text size={FS.meta} data-testid="pgbouncer-carries">
              <Text span fw={600}>Carries over: </Text>
              {carried.length === 0 ? 'nothing on this server' : carried.map((d) => d.carry === 'each-database' ? 'every database on this Postgres' : d.name).join(', ')}
              {left.length > 0 && <Text span c="amber">{` · stays with PgBouncer: ${left.map((d) => d.name).join(', ')}`}</Text>}
              {' '}
              <Anchor component="button" type="button" fz={FS.meta} onClick={() => setShowDatabases((v) => !v)}>
                {showDatabases ? 'Hide details' : 'Details'}
              </Anchor>
            </Text>
            {showDatabases && <Databases bouncer={b} />}
            {!b.unit && (
              <Text size={FS.meta} c="amber">PgBouncer is not run by a systemd service here, so Argus cannot stop it and start it again if the pool fails.</Text>
            )}
          </>
        )}

        {step === 'trial' && trial && (
          <Text size={FS.meta}>
            Try it as an application would:{' '}
            <Code fz={FS.micro}>psql -h {asset.hostname} -p {DBPROXY_REHEARSE_PORT} -U &lt;role&gt; {trial.routes[0]?.name ?? 'dbname'}</Code>
          </Text>
        )}

        {showProgress && <ReplaceProgress progress={progress} />}

        {(step === 'found' || step === 'trial') && canReplace && !showProgress && (
          confirm === 'replace' ? (
            <Box p="sm" style={{ border: '1px solid var(--mantine-color-amber-6)', borderRadius: 8 }} data-testid="replace-confirm">
              <Stack gap={SP.tight}>
                <Text size={FS.meta} fw={600}>Replace PgBouncer now?</Text>
                <List type="ordered" fz={FS.meta} spacing={SP.hair}>
                  {step === 'found' && <List.Item>Argus sets up its own sign-in check in Postgres (role {DBPROXY_OWN_LOOKUP_ROLE}).</List.Item>}
                  {step === 'found' && <List.Item>The pool starts beside PgBouncer and is checked.</List.Item>}
                  <List.Item>PgBouncer finishes the queries in flight and stops.</List.Item>
                  <List.Item>The pool takes port {b.port}{b.socket ? ' and PgBouncer’s socket' : ''}. Applications reconnect as after a PgBouncer restart.</List.Item>
                </List>
                <Text size={FS.micro} c="dimmed">
                  If anything fails, PgBouncer starts again. For {PGBOUNCER_WATCH_MINUTES} minutes after, Argus puts PgBouncer back by itself if the pool stops answering.
                </Text>
                <Group gap="xs">
                  <Button size="xs" color="amber" loading={busy}
                    onClick={() => run({ op: 'pgbouncer.replace', bouncer: b.config, port: DBPROXY_REHEARSE_PORT }, () => setConfirm(null))}>
                    Replace now
                  </Button>
                  <Button size="xs" variant="default" onClick={() => setConfirm(null)} disabled={busy}>Not yet</Button>
                </Group>
              </Stack>
            </Box>
          ) : (
            <Group gap="xs">
              <Button size="xs" onClick={() => setConfirm('replace')}>Replace PgBouncer…</Button>
              {step === 'found' ? (
                <Button size="xs" variant="subtle" loading={busy}
                  onClick={() => run({ op: 'pgbouncer.rehearse', bouncer: b.config, port: DBPROXY_REHEARSE_PORT })}>
                  Try it beside PgBouncer first
                </Button>
              ) : (
                <Button size="xs" variant="subtle" color="gray" loading={busy}
                  onClick={() => run({ op: 'delete', port: DBPROXY_REHEARSE_PORT })}>Stop the trial</Button>
              )}
            </Group>
          )
        )}

        {(step === 'replaced' || step === 'kept') && (
          <>
            {b.watchUntil && (
              <Text size={FS.meta} data-testid="pgbouncer-watch">
                Watching until {new Date(b.watchUntil).toLocaleTimeString()}: if the pool stops answering before then, PgBouncer is put back by itself.
              </Text>
            )}
            {confirm === 'rollback' ? (
              <Group gap="xs">
                <Text size={FS.meta}>Stop the pool on port {b.port} and start PgBouncer again?</Text>
                <Button size="compact-xs" color="rose" loading={busy}
                  onClick={() => run({ op: 'pgbouncer.rollback', bouncer: b.config }, () => setConfirm(null))}>Roll back</Button>
                <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep the pool</Button>
              </Group>
            ) : (
              <Group gap="xs">
                {step === 'replaced' && (
                  <Button size="xs" loading={busy} onClick={() => run({ op: 'pgbouncer.retire', bouncer: b.config })}>Keep the pool</Button>
                )}
                <Button size="xs" variant="subtle" color="rose" onClick={() => setConfirm('rollback')}>Roll back to PgBouncer…</Button>
              </Group>
            )}
            {step === 'replaced' && (
              <Text size={FS.micro} c="dimmed">Keep the pool stops PgBouncer starting at boot. Nothing is uninstalled, and roll back still works.</Text>
            )}
          </>
        )}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
      </Stack>
    </SectionCard>
  )
}

/** Reads the pool list again every 1.5 s while on is true, for a replacement's steps. */
function usePollWhile(assetId: string, on: boolean) {
  const qc = useQueryClient()
  useEffect(() => {
    if (!on) return
    const t = setInterval(() => { void qc.invalidateQueries({ queryKey: ['dbproxy', assetId] }, { cancelRefetch: false }) }, 1500)
    return () => clearInterval(t)
  }, [qc, assetId, on])
}

/** Where the replacement is, as four steps. */
function Steps({ step }: { step: string }) {
  const order = ['found', 'trial', 'replaced', 'kept']
  const at = order.indexOf(step)
  const labels = ['Found', 'Tried (optional)', 'Replaced', 'Kept']
  return (
    <Group gap={SP.cozy} data-testid="pgbouncer-steps">
      {labels.map((l, i) => (
        <Text key={l} size={FS.micro} fw={i === at ? 700 : 400} c={i <= at ? undefined : 'dimmed'}>
          {i + 1}. {l}{i < labels.length - 1 ? '  ›' : ''}
        </Text>
      ))}
    </Group>
  )
}

/** Each of PgBouncer's databases and how the pool carries it. */
function Databases({ bouncer: b }: { bouncer: PgBouncerFound }) {
  return (
    <>
      <Table verticalSpacing={4} fz={FS.meta}>
        <Table.Thead>
          <Table.Tr><Table.Th>Database</Table.Th><Table.Th>Sent to</Table.Th><Table.Th>In the pool</Table.Th></Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {b.databases.map((d) => (
            <Table.Tr key={d.name} data-testid={`pgbouncer-db-${d.name}`}>
              <Table.Td><Text size={FS.meta} fw={600}>{d.name}</Text></Table.Td>
              <Table.Td><Text size={FS.meta} ff="monospace">{d.host || 'this server'}:{d.port}{d.dbname && d.dbname !== d.name ? `/${d.dbname}` : ''}</Text></Table.Td>
              <Table.Td>
                {d.carry === 'skip'
                  ? <Text size={FS.micro} c="amber">{d.why}</Text>
                  : <Badge size="xs" variant="light" color="teal">{d.carry === 'each-database' ? 'every database here, any user' : 'carried, any user'}</Badge>}
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      <Text size={FS.micro} c="dimmed">
        {b.config} · {b.unit ? `${b.unit}, ${b.running ? 'running' : 'stopped'}${b.enabled ? ', starts at boot' : ''}` : 'not run by systemd'}
        {b.poolMode ? ` · ${b.poolMode} mode` : ''}{b.socket ? ` · socket in ${b.socket}` : ''}
      </Text>
      {(b.notes ?? []).length > 0 && (
        <List fz={FS.meta} spacing={SP.hair}>
          {b.notes!.map((n) => <List.Item key={n}>{n}.</List.Item>)}
        </List>
      )}
    </>
  )
}

/** The id of a PgBouncer's card, for the pool form to send the admin to it. */
export function pgBouncerAnchor(port: number): string {
  return `pgbouncer-${port}`
}

function StepBadge({ step }: { step: string }) {
  const [color, label] = step === 'found' ? ['slate', 'found']
    : step === 'trial' ? ['azure', 'trying']
      : step === 'replaced' ? ['teal', 'replaced'] : ['teal', 'kept']
  return <Badge size="sm" variant="light" color={color}>{label}</Badge>
}
