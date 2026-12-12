import { useState } from 'react'
import { Badge, Box, Button, Code, Group, List, NumberInput, PasswordInput, Stack, Table, Text, TextInput } from '@mantine/core'
import { SectionCard } from '~/components/page'
import { SAFE } from '~/components/DatabaseAdmin'
import {
  DBPROXY_REHEARSE_PORT, PGBOUNCER_WATCH_MINUTES, POOLER_AUTH_ROLE, answerError,
  type DBProxy, type DBProxyRequest, type PgBouncerFound,
} from '~/lib/dbProxyApi'
import { useChangeDBProxy } from '~/lib/dbProxyQueries'
import { NOT_A_SIGN_IN } from '~/lib/autofill'
import { FS, SP } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * Replacing a PgBouncer on this server with a pool, one step at a time:
 * check what carries over, rehearse beside it on a spare port, cut over
 * onto its port and socket (it finishes its transactions first, and comes
 * back by itself if the pool stops answering in the next 15 minutes), then
 * retire it or roll back. Nothing is uninstalled or deleted.
 */
export function ReplacePgBouncer({ asset, bouncer: b, proxies }: { asset: Asset; bouncer: PgBouncerFound; proxies: DBProxy[] }) {
  const change = useChangeDBProxy(asset.id)
  const [err, setErr] = useState<string | null>(null)
  const [confirm, setConfirm] = useState<'cutover' | 'rollback' | null>(null)
  const run = (req: DBProxyRequest, done?: () => void) => {
    setErr(null)
    change.mutate(req, {
      onSuccess: (a) => { const e = answerError(a); setErr(e); if (!e) done?.() },
      onError: (e) => setErr(e.message),
    })
  }
  const carried = b.databases.filter((d) => d.carry !== 'skip')
  const rehearsal = proxies.find((p) => p.port === DBPROXY_REHEARSE_PORT && !b.replaced)
  const step = b.replaced ? (b.enabled ? 'replaced' : 'retired') : rehearsal ? 'rehearsed' : 'found'

  return (
    <SectionCard
      title={`PgBouncer on port ${b.port}`}
      badge={<StepBadge step={step} />}
      description={
        step === 'found' ? 'Argus can take PgBouncer’s place with a pool on this server, one step at a time. PgBouncer keeps serving until you cut over.'
          : step === 'rehearsed' ? `A rehearsal runs beside PgBouncer on port ${DBPROXY_REHEARSE_PORT}. Try it, then cut over.`
            : step === 'replaced' ? `Argus’s pool serves port ${b.port} now. PgBouncer is stopped, not removed.`
              : `Argus’s pool serves port ${b.port}, and PgBouncer’s service is disabled. Nothing was uninstalled.`
      }
    >
      <Stack gap="sm" data-testid="replace-pgbouncer" id={pgBouncerAnchor(b.port)}>
        <Text size={FS.meta} c="dimmed">
          {b.config} · {b.unit ? `${b.unit}, ${b.running ? 'running' : 'stopped'}${b.enabled ? ', starts at boot' : ''}` : 'not run by systemd'}
          {b.poolMode ? ` · ${b.poolMode} mode` : ''}{b.socket ? ` · socket in ${b.socket}` : ''}
        </Text>

        {step === 'found' && (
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
                      {d.carry === 'any-user'
                        ? <Badge size="xs" variant="light" color="teal">carried, any user</Badge>
                        : d.carry === 'each-database'
                          ? (
                            <Stack gap={SP.hair}>
                              <Badge size="xs" variant="light" color="teal">every database here, any user</Badge>
                              <Text size={FS.micro} c="dimmed">{d.why}</Text>
                            </Stack>
                          )
                          : <Text size={FS.micro} c="amber">{d.why}</Text>}
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
            {(b.notes ?? []).length > 0 && (
              <List fz={FS.meta} spacing={SP.hair}>
                {b.notes!.map((n) => <List.Item key={n}>{n}.</List.Item>)}
              </List>
            )}
            {carried.length > 0 && b.unit && <Rehearse bouncer={b} busy={change.isPending} run={run} />}
          </>
        )}

        {step === 'rehearsed' && rehearsal && (
          <>
            <Text size={FS.meta}>
              Try an application or psql against the rehearsal, as its usual role:{' '}
              <Code fz={FS.micro}>psql -h {asset.hostname} -p {DBPROXY_REHEARSE_PORT} -U &lt;role&gt; {rehearsal.routes[0]?.name ?? 'dbname'}</Code>
            </Text>
            {confirm === 'cutover' ? (
              <Box p="sm" style={{ border: '1px solid var(--mantine-color-amber-6)', borderRadius: 8 }} data-testid="cutover-confirm">
                <Stack gap={SP.tight}>
                  <Text size={FS.meta} fw={600}>Cut over now?</Text>
                  <Text size={FS.meta}>
                    PgBouncer stops taking new clients, finishes the transactions in flight and stops. The pool moves onto port {b.port}
                    {b.socket ? ' and PgBouncer’s socket' : ''} and is checked there. Applications reconnect to it as they would after a
                    PgBouncer restart. If the pool does not start, PgBouncer starts again; if it stops answering in the next{' '}
                    {PGBOUNCER_WATCH_MINUTES} minutes, Argus puts PgBouncer back by itself.
                  </Text>
                  <Group gap="xs">
                    <Button size="xs" color="amber" loading={change.isPending}
                      onClick={() => run({ op: 'pgbouncer.cutover', bouncer: b.config, port: DBPROXY_REHEARSE_PORT }, () => setConfirm(null))}>
                      Cut over
                    </Button>
                    <Button size="xs" variant="default" onClick={() => setConfirm(null)} disabled={change.isPending}>Not yet</Button>
                  </Group>
                </Stack>
              </Box>
            ) : (
              <Group gap="xs">
                <Button size="xs" onClick={() => setConfirm('cutover')}>Cut over to port {b.port}…</Button>
                <Button size="xs" variant="default" loading={change.isPending}
                  onClick={() => run({ op: 'delete', port: DBPROXY_REHEARSE_PORT })}>Remove the rehearsal</Button>
              </Group>
            )}
          </>
        )}

        {(step === 'replaced' || step === 'retired') && (
          <>
            {b.watchUntil && (
              <Text size={FS.meta} data-testid="pgbouncer-watch">
                Watching until {new Date(b.watchUntil).toLocaleTimeString()}: if the pool stops answering before then, PgBouncer is put back by itself.
              </Text>
            )}
            {confirm === 'rollback' ? (
              <Group gap="xs">
                <Text size={FS.meta}>Stop the pool on port {b.port} and start PgBouncer again?</Text>
                <Button size="compact-xs" color="rose" loading={change.isPending}
                  onClick={() => run({ op: 'pgbouncer.rollback', bouncer: b.config }, () => setConfirm(null))}>Roll back</Button>
                <Button size="compact-xs" variant="default" onClick={() => setConfirm(null)}>Keep the pool</Button>
              </Group>
            ) : (
              <Group gap="xs">
                {step === 'replaced' && (
                  <Button size="xs" variant="default" loading={change.isPending}
                    onClick={() => run({ op: 'pgbouncer.retire', bouncer: b.config })}>Retire PgBouncer</Button>
                )}
                <Button size="xs" variant="subtle" color="rose" onClick={() => setConfirm('rollback')}>Roll back to PgBouncer…</Button>
              </Group>
            )}
            {step === 'replaced' && (
              <Text size={FS.micro} c="dimmed">Retire disables PgBouncer’s service so a reboot does not start it. Nothing is uninstalled or deleted, and roll back still works.</Text>
            )}
          </>
        )}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
      </Stack>
    </SectionCard>
  )
}

/** The id of a PgBouncer's card, for the pool form to send the admin to it. */
export function pgBouncerAnchor(port: number): string {
  return `pgbouncer-${port}`
}

function StepBadge({ step }: { step: string }) {
  const [color, label] = step === 'found' ? ['slate', 'found']
    : step === 'rehearsed' ? ['azure', 'rehearsing']
      : step === 'replaced' ? ['teal', 'replaced'] : ['teal', 'retired']
  return <Badge size="sm" variant="light" color={color}>{label}</Badge>
}

/** The rehearsal: the lookup role, PgBouncer's auth_user by default. */
function Rehearse({ bouncer: b, busy, run }: { bouncer: PgBouncerFound; busy: boolean; run: (r: DBProxyRequest) => void }) {
  const local = b.databases.find((d) => d.carry !== 'skip')
  const [role, setRole] = useState(b.authUser && SAFE.test(b.authUser) ? b.authUser : '')
  const [password, setPassword] = useState('')
  const [database, setDatabase] = useState('postgres')
  const [port, setPort] = useState(local?.port ?? 5432)
  const roleErr = role === '' || SAFE.test(role) ? undefined : 'a plain role name: lowercase letters, digits, _'
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }} data-testid="rehearse-form">
      <Stack gap={SP.cozy}>
        <Text size={FS.body} fw={600}>Rehearse on port {DBPROXY_REHEARSE_PORT}</Text>
        <Text size={FS.meta} c="dimmed">
          A pool starts beside PgBouncer with the databases above. Applications sign in as themselves; the pool checks them against Postgres
          as this lookup role, a member of <Code fz={FS.micro}>{POOLER_AUTH_ROLE}</Code>. PgBouncer’s auth_user works as it is.
        </Text>
        <Group gap="md" align="flex-start" wrap="wrap">
          <TextInput label="Lookup role" size="xs" w={200} value={role} onChange={(e) => setRole(e.currentTarget.value)} error={roleErr} {...NOT_A_SIGN_IN} />
          <PasswordInput label="Lookup role’s password" size="xs" w={220} value={password} onChange={(e) => setPassword(e.currentTarget.value)} autoComplete="new-password" />
          <NumberInput label="Postgres port" size="xs" w={120} value={port} onChange={(v) => setPort(Number(v) || 0)} min={1} max={65535} allowDecimal={false} />
          <TextInput label="Database with the lookup" size="xs" w={200} value={database} onChange={(e) => setDatabase(e.currentTarget.value)} {...NOT_A_SIGN_IN} />
        </Group>
        <Group gap="xs">
          <Button size="xs" loading={busy} disabled={!role || !!roleErr || !password || !database.trim() || port < 1}
            onClick={() => run({ op: 'pgbouncer.rehearse', bouncer: b.config, port: DBPROXY_REHEARSE_PORT, lookup: { role, port, database: database.trim() }, password })}>
            Rehearse
          </Button>
        </Group>
      </Stack>
    </Box>
  )
}
