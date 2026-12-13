import { useState } from 'react'
import { Alert, Badge, Box, Button, Code, CopyButton, Group, List, Modal, Paper, Stack, Text, TextInput } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconArrowBigUpLines, IconDatabase, IconDatabaseShare, IconFolderOff, IconPackage, IconTrash } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { AssetDialogTitle } from '~/components/primitives'
import { AloneOr } from '~/components/ApproveOwn'
import { ButtonLink } from '~/components/links'
import { databaseCDCQuery } from '~/lib/cdcApi'
import { readerWords, slotStatus } from '~/lib/cdc'
import { databasesOnAssetQuery } from '~/lib/queries'
import { isLogCDC, isMSCDC, type CDCServer, type Database } from '~/types/domain'
import type { AptSourcesFix, PackagesView, PostgresUpkeep } from '~/lib/live'
import { run as notifyRun } from '~/lib/notify'
import { useStartPackageRun } from '~/lib/packageQueries'
import { ConfirmPreview } from '~/components/server/InstalledSoftware'
import type { SoftwarePreview } from '~/lib/softwareApi'
import { usePreviewSoftware } from '~/lib/softwareQueries'
import type { Asset } from '~/types/domain'
import { FS, SP } from '~/theme'

/**
 * PostgreSQL around server updates, and the apt sources it comes from.
 *
 * What the agent found, each with what it means and, where Argus can do it,
 * a button: a newer psql than the server (harmless, said so), a cluster that
 * can move to a newer major version (a run that backs up first and keeps the
 * old cluster), the old cluster an upgrade left (removed only when asked,
 * once the applications look fine), and apt sources a release upgrade left
 * behind. Nothing runs without a confirmation that says what it does.
 */
export function PostgresCard({ view: v, asset, name, canEdit, busy }: {
  view: PackagesView
  asset: Asset
  name: string
  canEdit: boolean
  busy: boolean
}) {
  const assetId = asset.id
  const [asking, setAsking] = useState<null | 'upgrade' | 'drop' | 'sources' | 'reindex'>(null)
  const [reindexing, setReindexing] = useState<NonNullable<PostgresUpkeep['collation']>[number] | null>(null)
  const pg = v.report?.postgres
  // Unreachable sources are shown where updates are, not here.
  const src = postgresSources(v.report?.apt_sources)
  if (!src && (!pg || (!pg.newer_client && !pg.upgrade && !pg.old_cluster && !pg.collation?.length))) return null
  const why = !canEdit ? 'An admin or owner can make these changes from here.'
    : busy ? 'These can be done once the run going now has ended.' : null
  const running = (pg?.clusters ?? []).filter((c) => c.online)
  return (
    <SectionCard title="PostgreSQL" icon={IconDatabase}
      badge={running.length > 0 ? <Badge size="sm" variant="light" color="slate">{running.map((c) => `${c.version} ${c.name}`).join(', ')}</Badge> : undefined}
      description={clusterLine(pg)}>
      <Stack gap={SP.cozy}>
        {(pg?.collation ?? []).map((c) => (
          <Collation key={`${c.version}/${c.cluster}`} c={c} canEdit={canEdit} busy={busy}
            onRebuild={() => { setReindexing(c); setAsking('reindex') }} />
        ))}
        {pg?.old_cluster && (
          <OldCluster pg={pg} canEdit={canEdit} busy={busy} onRemove={() => setAsking('drop')} />
        )}
        {pg?.newer_client && <NewerClient c={pg.newer_client} />}
        {pg?.upgrade && (
          <Upgrade u={pg.upgrade} asset={asset} canEdit={canEdit} busy={busy} onUpgrade={() => setAsking('upgrade')} />
        )}
        {src && <Sources src={src} canEdit={canEdit} busy={busy} onFix={() => setAsking('sources')} />}
        {why && <Text size={FS.meta} c="dimmed">{why}</Text>}
      </Stack>
      {asking === 'upgrade' && pg?.upgrade && <ConfirmUpgrade assetId={assetId} name={name} view={v} pg={pg} onClose={() => setAsking(null)} />}
      {asking === 'drop' && pg?.old_cluster && <ConfirmDrop assetId={assetId} name={name} view={v} pg={pg} onClose={() => setAsking(null)} />}
      {asking === 'reindex' && reindexing && <ConfirmReindex assetId={assetId} name={name} view={v} c={reindexing} onClose={() => setAsking(null)} />}
      {asking === 'sources' && src && <ConfirmSources assetId={assetId} name={name} view={v} src={src} onClose={() => setAsking(null)} />}
    </SectionCard>
  )
}

function clusterLine(pg: PostgresUpkeep | undefined): string {
  const cl = pg?.clusters ?? []
  if (cl.length === 0) return 'No PostgreSQL cluster is set up on this server.'
  return cl.map((c) => `${c.version} ${c.name} on port ${c.port}, ${c.online ? 'running' : 'stopped'}`).join(' · ')
}

export function gb(n: number): string {
  if (n >= 10 * 2 ** 30) return `${Math.round(n / 2 ** 30)} GB`
  if (n >= 2 ** 30 / 10) return `${(n / 2 ** 30).toFixed(1)} GB`
  return `${Math.max(1, Math.round(n / 2 ** 20))} MB`
}

function cap(s: string): string {
  return s ? s[0]!.toUpperCase() + s.slice(1) : s
}

function NewerClient({ c }: { c: NonNullable<PostgresUpkeep['newer_client']> }) {
  return (
    <Alert color="gray" p="xs" title={`psql ${c.client} next to PostgreSQL ${c.server} is fine`}>
      <Stack gap={SP.tight}>
        <Text size={FS.body} lh={1.5}>
          An update brought PostgreSQL {c.client}&apos;s client (psql, pg_dump) with the postgresql-client package. A newer
          psql talks to an older server, so <Code>psql ({c.client}.x, server {c.server}.x)</Code> is expected and nothing
          needs doing. The server still runs {c.server}.
        </Text>
        <Text size={FS.meta} c="dimmed" lh={1.5}>
          To use {c.server}&apos;s own psql, run <Code>{c.server_psql ?? `/usr/lib/postgresql/${c.server}/bin/psql`}</Code>.
          To move the server itself to {c.client}, use the upgrade below.
        </Text>
      </Stack>
    </Alert>
  )
}

function Upgrade({ u, asset, canEdit, busy, onUpgrade }: {
  u: NonNullable<PostgresUpkeep['upgrade']>
  asset: Asset
  canEdit: boolean
  busy: boolean
  onUpgrade: () => void
}) {
  const assetId = asset.id
  const blockers = u.blockers ?? []
  const waiting = u.waiting_slots ?? []
  const stopped = blockers.length + waiting.length > 0
  return (
    <Alert color={stopped ? 'amber' : 'azure'} p="xs"
      title={`PostgreSQL ${u.from} ${u.cluster} can move to ${u.to}`}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} lh={1.5}>
          Optional. {u.from} keeps getting fixes until its end of life, so this is when it suits you. The cluster holds
          {' '}{gb(u.size_bytes)}; it is down while it is upgraded, {u.method === 'upgrade' ? 'usually minutes, since its files are copied' : 'for as long as a dump and restore takes'}.
        </Text>
        <LogicalReplication u={u} />
        {waiting.length > 0 && <WaitingSlots u={u} assetId={assetId} />}
        {(u.notes ?? []).map((n) => <Text key={n} size={FS.meta} c="dimmed" lh={1.5}>{cap(n)}.</Text>)}
        {(u.unused ?? []).length > 0 && <UnusedPackages u={u} asset={asset} canEdit={canEdit} busy={busy} />}
        {blockers.length > 0 && (
          <List size="sm" spacing={4}>
            {blockers.map((b) => <List.Item key={b}>{cap(b)}.</List.Item>)}
          </List>
        )}
        {canEdit && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" variant="white" color={stopped ? 'amber' : 'azure'}
              leftSection={<IconArrowBigUpLines size={14} />} disabled={busy || stopped} onClick={onUpgrade}>
              Upgrade to PostgreSQL {u.to}…
            </Button>
            <Text size={FS.meta} c="dimmed">
              {stopped ? 'The button turns on when nothing above is in the way.' : 'You see every step before anything changes.'}
            </Text>
          </Group>
        )}
      </Stack>
    </Alert>
  )
}

/**
 * The old version's extension packages with no build for the new one that
 * no database uses. They do not move and go when the old version is
 * removed, so most are only worth a line; one that installs a program Argus
 * cannot see the use of is also in the blockers, and removing it is how it
 * stops being in the way. The removal is the Software tab's own: simulated on
 * the server, every package shown, the server name typed.
 */
function UnusedPackages({ u, asset, canEdit, busy }: {
  u: NonNullable<PostgresUpkeep['upgrade']>
  asset: Asset
  canEdit: boolean
  busy: boolean
}) {
  const [preview, setPreview] = useState<SoftwarePreview | null>(null)
  const ask = usePreviewSoftware(asset.id)
  const unused = u.unused ?? []
  const one = unused.length === 1
  const blocking = unused.filter((p) => (u.blockers ?? []).some((b) => b.startsWith(`${p} `)))
  const remove = () => void notifyRun(async () => {
    setPreview(await ask.mutateAsync({ action: 'remove', items: unused.map((name) => ({ name })) }))
  }, { failure: 'Could not simulate removing them' })
  return (
    <Stack gap={4} data-testid="pg-unused-packages">
      <Text size={FS.meta} c="dimmed" lh={1.5}>
        {one ? 'One extension package has' : `${unused.length} extension packages have`} no PostgreSQL {u.to} build, and no
        database uses {one ? 'it' : 'them'}: {unused.map((p, i) => (
          <span key={p}>{i > 0 ? ', ' : ''}<Text span inherit ff="monospace">{p.replace(`postgresql-${u.from}-`, '')}</Text></span>
        ))}. {one ? 'It stays' : 'They stay'} with {u.from} and {one ? 'goes' : 'go'} when {u.from} is removed
        {blocking.length > 0 ? `; removing ${blocking.length === 1 ? 'it' : 'them'} now also clears what ${blocking.length === 1 ? 'is' : 'are'} in the way below` : ''}.
      </Text>
      {canEdit && (
        <Group gap={SP.cozy} wrap="wrap">
          <Button size="compact-sm" variant="white" color="rose" leftSection={<IconPackage size={14} />}
            disabled={busy} loading={ask.isPending} onClick={remove}>
            Remove {one ? 'it' : `these ${unused.length}`}…
          </Button>
          <Text size={FS.meta} c="dimmed">The server simulates it first, and you see every package before anything changes.</Text>
        </Group>
      )}
      {preview && <ConfirmPreview asset={asset} preview={preview} apps={[]} onClose={() => setPreview(null)} />}
    </Stack>
  )
}

/**
 * What happens to the cluster's logical replication. It is not a standby, so
 * it does not stop the upgrade: pg_upgrade (17 on) carries every slot and
 * subscription. The slots it would refuse are WaitingSlots, below.
 */
function LogicalReplication({ u }: { u: NonNullable<PostgresUpkeep['upgrade']> }) {
  const slots = u.logical_slots ?? []
  const subs = u.subscriptions ?? []
  if (slots.length === 0 && subs.length === 0) return null
  const names = (l: string[]) => l.map((n, i) => <span key={n}>{i > 0 ? ', ' : ''}<Code>{n}</Code></span>)
  const one = slots.length + subs.length === 1
  return (
    <Text size={FS.body} lh={1.5}>
      {slots.length > 0 && <>Readers elsewhere take this cluster&apos;s changes through {slots.length === 1 ? 'one logical slot' : `${slots.length} logical slots`}: {names(slots)}. </>}
      {subs.length > 0 && <>It takes other servers&apos; changes through {subs.length === 1 ? 'one subscription' : `${subs.length} subscriptions`}: {names(subs)}. </>}
      Logical replication is not a standby, so it does not stop the upgrade. pg_upgrade keeps {one ? 'it' : 'each one'} and
      where it had got to, so replication pauses while the cluster is down and catches up once {u.to} runs.
      {slots.length > 0 && ' A slot is only kept if its reader has read everything when the cluster stops.'}
    </Text>
  )
}

/** The Argus database on this cluster that Change capture reads it through, preferring one the person may open. */
function cdcDatabase(dbs: Database[], access: Record<string, { level: string }>, port: number): Database | undefined {
  const here = dbs.filter((d) => d.engine === 'postgres' && d.port === port)
  return here.find((d) => access[d.id]?.level) ?? here[0]
}

/**
 * The slots pg_upgrade would refuse: no reader, or lost. Each shows what
 * Change capture last saw of it (who read it, from which server, when) and
 * opens that slot there, where it can be quieted or dropped through the
 * database's approval. Without an Argus database on this cluster there is
 * no Change capture, so the statement is offered to copy instead.
 */
function WaitingSlots({ u, assetId }: { u: NonNullable<PostgresUpkeep['upgrade']>; assetId: string }) {
  const waiting = u.waiting_slots ?? []
  const { data: onAsset } = useQuery(databasesOnAssetQuery(assetId))
  const db = onAsset ? cdcDatabase(onAsset.databases, onAsset.access, u.port) : undefined
  const { data: view } = useQuery(databaseCDCQuery(db?.id ?? '', Boolean(db)))
  const srv: CDCServer | undefined = view && !isMSCDC(view) && !isLogCDC(view) ? view : undefined
  const now = Date.now()
  const n = waiting.length
  return (
    <Stack gap={SP.tight}>
      <Text size={FS.body} lh={1.5} fw={600}>
        {n === 1 ? 'One slot is' : `${n} slots are`} in the way: pg_upgrade would not keep {n === 1 ? 'it' : 'them'}.
      </Text>
      <Text size={FS.meta} c="dimmed" lh={1.5}>
        For each, bring its reader back so it reads everything, or drop the slot if nothing uses it any more.
        {db ? ' Change capture shows what the slot keeps and drops it through this database’s approval.' : ''}
      </Text>
      <Paper withBorder radius="sm">
        {waiting.map((w, i) => {
          const s = srv?.slots.find((x) => x.name === w.name && !x.goneAt)
          const st = s && srv ? slotStatus(s, srv.settings, now) : undefined
          const r = s ? readerWords(s) : undefined
          return (
            <Group key={w.name} px="sm" py={6} gap="sm" justify="space-between" wrap="wrap" data-testid="pg-waiting-slot"
              style={{ borderTop: i === 0 ? undefined : '1px solid var(--color-line)' }}>
              <Box style={{ minWidth: 0 }}>
                <Group gap="xs" wrap="wrap">
                  <Text size={FS.meta} ff="monospace" fw={600}>{w.name}</Text>
                  <Badge size="sm" variant="light" radius="sm" color={st?.color ?? (w.lost ? 'rose' : 'amber')}>
                    {st?.label ?? (w.lost ? 'Lost · can’t resume' : 'No reader')}
                  </Badge>
                </Group>
                <Text size={FS.micro} c="dimmed">
                  {r ? [r.who, r.note].filter(Boolean).join(' · ')
                    : db ? 'Change capture has not read this slot yet.'
                    : 'Add a database on port ' + u.port + ' to Argus to see who read it and drop it from Change capture.'}
                </Text>
              </Box>
              {db ? (
                <ButtonLink size="compact-xs" variant="default" leftSection={<IconDatabaseShare size={12} />}
                  to="/databases/$dbId" params={{ dbId: db.id }} search={{ panel: 'cdc', slot: w.name }}>
                  Reconnect or drop…
                </ButtonLink>
              ) : (
                <CopyButton value={`SELECT pg_drop_replication_slot('${w.name.replace(/'/g, "''")}');`}>
                  {({ copied, copy }) => <Button size="compact-xs" variant="default" onClick={copy}>{copied ? 'Copied' : 'Copy drop SQL'}</Button>}
                </CopyButton>
              )}
            </Group>
          )
        })}
      </Paper>
    </Stack>
  )
}

function OldCluster({ pg, canEdit, busy, onRemove }: {
  pg: PostgresUpkeep
  canEdit: boolean
  busy: boolean
  onRemove: () => void
}) {
  const o = pg.old_cluster!
  return (
    <Alert color="amber" p="xs" title={`PostgreSQL ${o.version} ${o.cluster} is kept, stopped, on port ${o.port}`}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} lh={1.5}>
          {o.current} {o.cluster} replaced it. It is kept so you can go back. Once your applications work on {o.current},
          remove it to free its disk space.
        </Text>
        <details>
          <summary><Text span size={FS.meta} c="dimmed">How to go back to {o.version}</Text></summary>
          <List size="sm" spacing={2} mt={4} type="ordered">
            <List.Item><Code>sudo pg_ctlcluster {o.current} {o.cluster} stop</Code></List.Item>
            <List.Item>Swap the two <Code>port</Code> settings in <Code>/etc/postgresql/{o.version}/{o.cluster}/postgresql.conf</Code> and <Code>/etc/postgresql/{o.current}/{o.cluster}/postgresql.conf</Code>.</List.Item>
            <List.Item><Code>sudo pg_ctlcluster {o.version} {o.cluster} start</Code></List.Item>
          </List>
          <Text size={FS.meta} c="dimmed" mt={4}>Writes made on {o.current} since the upgrade are not in {o.version}.</Text>
        </details>
        {canEdit && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" variant="white" color="rose" leftSection={<IconTrash size={14} />}
              disabled={busy} onClick={onRemove}>
              Remove PostgreSQL {o.version} {o.cluster}…
            </Button>
            <Text size={FS.meta} c="dimmed">Its data is deleted; this cannot be undone.</Text>
          </Group>
        )}
      </Stack>
    </Alert>
  )
}

/** The part of apt's sources this card speaks for: the release upgrade's leftovers and PGDG. */
function postgresSources(src: AptSourcesFix | undefined): AptSourcesFix | undefined {
  return src && ((src.leftovers?.length ?? 0) > 0 || src.pgdg) ? src : undefined
}

function Sources({ src, canEdit, busy, onFix }: {
  src: AptSourcesFix
  canEdit: boolean
  busy: boolean
  onFix: () => void
}) {
  const left = src.leftovers ?? []
  const movable = left.filter((l) => l.movable)
  const kept = left.filter((l) => !l.movable)
  const can = movable.length > 0 || Boolean(src.pgdg)
  return (
    <Alert color="gray" p="xs" title="apt's sources after the release upgrade">
      <Stack gap={SP.cozy}>
        {src.pgdg && (
          <Text size={FS.body} lh={1.5}>
            PostgreSQL&apos;s own repository (apt.postgresql.org) in <Code>/etc/apt/{src.pgdg.file}</Code> is
            {src.pgdg.disabled ? ' turned off' : ''}{src.pgdg.disabled && !src.pgdg.suites.includes(src.pgdg.want) ? ' and' : ''}
            {!src.pgdg.suites.includes(src.pgdg.want) ? <> on <Code>{src.pgdg.suites.join(' ')}</Code>, not <Code>{src.pgdg.want}</Code></> : null},
            so PostgreSQL gets no updates from it.
          </Text>
        )}
        {left.length > 0 && (
          <Text size={FS.body} lh={1.5}>
            The upgrade left {left.length === 1 ? 'a file' : `${left.length} files`} apt does not read, which is why apt
            says &ldquo;Ignoring file &hellip; invalid filename extension&rdquo;. Harmless, but noisy:{' '}
            {left.map((l, i) => <span key={l.name}>{i > 0 ? ', ' : ''}<Code>{l.name}</Code></span>)}.
          </Text>
        )}
        {kept.length > 0 && (
          <Text size={FS.meta} c="dimmed" lh={1.5}>
            Left where {kept.length === 1 ? 'it is' : 'they are'}: {kept.map((l) => `${l.name} (${l.why})`).join('; ')}.
          </Text>
        )}
        {canEdit && can && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" variant="white" color="azure" leftSection={<IconFolderOff size={14} />}
              disabled={busy} onClick={onFix}>
              Fix apt&apos;s sources…
            </Button>
            <Text size={FS.meta} c="dimmed">Everything it changes is kept in a copy, so it can be undone.</Text>
          </Group>
        )}
      </Stack>
    </Alert>
  )
}

/* ── Confirmations ──────────────────────────────────────────────────────── */

function useTypedName(hostname: string) {
  const [typed, setTyped] = useState('')
  const short = hostname.split('.')[0] ?? hostname
  return { typed, setTyped, short, confirmed: typed.trim() === short || typed.trim() === hostname }
}

function Approval({ v, what }: { v: PackagesView; what: string }) {
  if (!v.rule.needsApproval) return null
  return (
    <Alert color="azure" p="xs">
      <Text size={FS.body}><AloneOr kind="runs" what={what}>This server&apos;s rule asks for a second admin: it waits until another admin approves it.</AloneOr></Text>
    </Alert>
  )
}

function useAsk(assetId: string, v: PackagesView, onClose: () => void) {
  const start = useStartPackageRun(assetId)
  const ask = (body: Parameters<typeof start.mutateAsync>[0], failure: string, going: [string, string]) => void notifyRun(
    () => start.mutateAsync(body),
    {
      failure,
      success: v.rule.needsApproval ? ['Waiting for approval', 'Another admin approves it before it starts.'] : going,
    },
  ).then((ok) => ok && onClose())
  return { ask, pending: start.isPending }
}

function ConfirmUpgrade({ assetId, name, view: v, pg, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  pg: PostgresUpkeep
  onClose: () => void
}) {
  const u = pg.upgrade!
  const { typed, setTyped, short, confirmed } = useTypedName(v.hostname)
  const { ask, pending } = useAsk(assetId, v, onClose)
  return (
    <Modal opened onClose={onClose} size="lg"
      title={<AssetDialogTitle text={`Upgrade PostgreSQL ${u.from} ${u.cluster} to ${u.to} on ${name}?`} name={name} hostname={v.hostname} />}>
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          The agent does what PostgreSQL&apos;s Debian tools document, on this server only:
        </Text>
        <List size="sm" spacing={4} type="ordered">
          <List.Item>Backs up the whole cluster, roles included, with pg_dumpall to <Code>/var/backups/postgresql</Code>.</List.Item>
          <List.Item>Installs {u.packages.join(', ')}.</List.Item>
          {(u.drop_empty || u.packages.includes(`postgresql-${u.to}`)) && (
            <List.Item>Drops the empty {u.to} {u.cluster} cluster the package makes, only if it is empty.</List.Item>
          )}
          <List.Item>
            Runs <Code>pg_upgradecluster -m {u.method} {u.from} {u.cluster}</Code>. Settings carry over, and {u.to} takes
            port {u.port}. Applications cannot connect until it is done.
          </List.Item>
          <List.Item>
            Checks {u.to} answers on port {u.port}
            {(u.logical_slots?.length || u.subscriptions?.length) ? ' and still has its logical replication slots and subscriptions' : ''},
            then refreshes its statistics (vacuumdb --analyze-in-stages).
          </List.Item>
        </List>
        <Alert color="amber" p="xs">
          <Text size={FS.body} lh={1.5}>
            PostgreSQL {u.from} {u.cluster} is kept, stopped, on another port, so you can go back until you remove it.
            Test your applications on {u.to} first. Take a snapshot of the server if you can.
          </Text>
        </Alert>
        <Approval v={v} what="this upgrade" />
        <TextInput label="Type the server name to confirm" placeholder={short} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="rose" leftSection={<IconArrowBigUpLines size={16} />} disabled={!confirmed} loading={pending}
            onClick={() => ask({ mode: 'postgres_upgrade', reboot: 'never', expect: `${u.from}/${u.cluster}:${u.to}` },
              'PostgreSQL upgrade not started',
              ['Upgrading PostgreSQL', 'The server starts at its next check-in, within 30 seconds.'])}>
            Upgrade to {u.to}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function ConfirmDrop({ assetId, name, view: v, pg, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  pg: PostgresUpkeep
  onClose: () => void
}) {
  const o = pg.old_cluster!
  const { typed, setTyped, short, confirmed } = useTypedName(v.hostname)
  const { ask, pending } = useAsk(assetId, v, onClose)
  return (
    <Modal opened onClose={onClose} size="lg"
      title={<AssetDialogTitle text={`Remove PostgreSQL ${o.version} ${o.cluster} from ${name}?`} name={name} hostname={v.hostname} />}>
      <Stack gap="sm">
        <List size="sm" spacing={4} type="ordered">
          <List.Item>Drops the stopped cluster <Code>{o.version} {o.cluster}</Code> (pg_dropcluster) and deletes its data.</List.Item>
          {(o.packages ?? []).length > 0 ? (
            <List.Item>
              Removes {o.packages!.join(', ')}, unless apt would remove anything else with them. Configuration stays.
            </List.Item>
          ) : (
            <List.Item>Leaves PostgreSQL {o.version}&apos;s packages: another cluster still uses them.</List.Item>
          )}
        </List>
        <Text size={FS.body} lh={1.5}>PostgreSQL {o.current} {o.cluster} keeps running; nothing about it changes.</Text>
        <Alert color="rose" p="xs">
          <Text size={FS.body} lh={1.5}>
            After this, going back to {o.version} means restoring a backup.
            {(o.backups ?? []).length > 0 ? <> The backup taken before the upgrade stays in <Code>{o.backups![o.backups!.length - 1]}</Code>.</> : null}
          </Text>
        </Alert>
        <Approval v={v} what="this" />
        <TextInput label="Type the server name to confirm" placeholder={short} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="rose" leftSection={<IconTrash size={16} />} disabled={!confirmed} loading={pending}
            onClick={() => ask({ mode: 'postgres_drop_old', reboot: 'never', expect: `${o.version}/${o.cluster}` },
              'Old PostgreSQL not removed',
              ['Removing old PostgreSQL', 'The server starts at its next check-in, within 30 seconds.'])}>
            Remove {o.version} {o.cluster}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

type PgCollation = NonNullable<PostgresUpkeep['collation']>[number]

/** Databases built with another collation version than the system has, after a release upgrade. */
function Collation({ c, canEdit, busy, onRebuild }: {
  c: PgCollation
  canEdit: boolean
  busy: boolean
  onRebuild: () => void
}) {
  return (
    <Alert color="amber" p="xs" title={`PostgreSQL ${c.version} ${c.cluster}: rebuild its indexes`}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} lh={1.5}>
          {c.databases.join(', ')} {c.databases.length === 1 ? 'was' : 'were'} built with collation version
          {' '}{c.recorded ?? 'an older one'}, and the system now has {c.actual ?? 'a newer one'}: a release upgrade brought a
          new glibc, which can sort text differently. Indexes on text may be out of order, so lookups can miss rows, and
          PostgreSQL warns of a collation version mismatch on every connection.
        </Text>
        {canEdit && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" variant="white" color="amber" leftSection={<IconDatabase size={14} />}
              disabled={busy} onClick={onRebuild}>
              Rebuild indexes…
            </Button>
            <Text size={FS.meta} c="dimmed">The databases stay usable while it runs.</Text>
          </Group>
        )}
      </Stack>
    </Alert>
  )
}

function ConfirmReindex({ assetId, name, view: v, c, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  c: PgCollation
  onClose: () => void
}) {
  const { ask, pending } = useAsk(assetId, v, onClose)
  return (
    <Modal opened onClose={onClose} size="md"
      title={<AssetDialogTitle text={`Rebuild PostgreSQL ${c.version} ${c.cluster}'s indexes on ${name}?`} name={name} hostname={v.hostname} />}>
      <Stack gap="sm">
        <List size="sm" spacing={4} type="ordered">
          <List.Item>
            Rebuilds every index in every database with <Code>reindexdb --all --concurrently</Code>. Tables stay readable
            and writable; it takes longer than a plain rebuild and needs free disk about the size of the indexes.
          </List.Item>
          <List.Item>
            Only once that worked, records the system&apos;s collation version for {c.databases.join(', ')}
            {' '}(<Code>ALTER DATABASE … REFRESH COLLATION VERSION</Code>), which ends the warning.
          </List.Item>
        </List>
        <Approval v={v} what="this" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button leftSection={<IconDatabase size={16} />} loading={pending}
            onClick={() => ask({ mode: 'postgres_reindex', reboot: 'never', expect: `${c.version}/${c.cluster}` },
              "PostgreSQL's indexes not rebuilt",
              ["Rebuilding PostgreSQL's indexes", 'The server starts at its next check-in, within 30 seconds.'])}>
            Rebuild indexes
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

export function ConfirmSources({ assetId, name, view: v, src, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  src: AptSourcesFix
  onClose: () => void
}) {
  const { ask, pending } = useAsk(assetId, v, onClose)
  const movable = (src.leftovers ?? []).filter((l) => l.movable)
  const off = (src.unreachable ?? []).filter((u) => u.movable)
  const refused = (src.refused ?? []).filter((r) => r.action)
  const unsigned = (src.unsigned ?? []).filter((u) => u.action)
  // Only turning off sources apt cannot reach: say that, not "fix".
  const onlyOff = off.length > 0 && movable.length === 0 && !src.pgdg && refused.length === 0 && unsigned.length === 0
  const offWhat = off.length === 1 ? off[0]?.host ?? '' : `${off.length} sources`
  // Only pointing one refused source elsewhere: say where.
  const onlyPoint = refused.length === 1 && refused[0]?.action === 'point' && off.length === 0 &&
    movable.length === 0 && !src.pgdg && unsigned.length === 0 ? refused[0] : undefined
  // Only installing one vendor's key: say whose.
  const onlyKey = unsigned.length === 1 && unsigned[0]?.action === 'key' && refused.length === 0 && off.length === 0 &&
    movable.length === 0 && !src.pgdg ? unsigned[0] : undefined
  const mirror = src.mirror
  const verb = mirror ? `Use ${mirror.to} instead of ${mirror.host}` : onlyOff ? `Turn off ${offWhat}` : onlyPoint ? `Point ${onlyPoint.host} at ${onlyPoint.want}`
    : onlyKey ? `Install ${onlyKey.host}'s signing key` : "Fix apt's sources"
  return (
    <Modal opened onClose={onClose} size="md"
      title={<AssetDialogTitle text={`${verb} on ${name}?`} name={name} hostname={v.hostname} />}>
      <Stack gap="sm">
        <List size="sm" spacing={4}>
          {mirror && (
            <List.Item>
              Points every entry naming <Code>{mirror.host}</Code> at <Code>{mirror.to}</Code> in
              {' '}{mirror.files.map((f, i) => <span key={f}>{i > 0 ? ', ' : ''}<Code>/etc/apt/{f}</Code></span>)}, then runs
              {' '}apt update. If apt still cannot read {mirror.to}, the files are put back as they were.
            </List.Item>
          )}
          {off.map((u) => (
            <List.Item key={u.host}>
              Turns off {u.host} by moving <Code>/etc/apt/{u.file}</Code> aside, so apt stops trying it. Nothing
              {' '}installed from it is removed, but it gets no updates from there until the file is put back.
              {' '}Only if apt still cannot reach it; if it answers again, it is left on.
            </List.Item>
          ))}
          {refused.map((r) => (
            <List.Item key={r.uri}>
              {r.action === 'point' ? (
                <>
                  Points <Code>{r.uri}</Code> at {r.address ? <><Code>{r.address}</Code> and </> : null}<Code>{r.want}</Code>
                  {' '}in <Code>/etc/apt/{r.file}</Code>, then runs apt update. If apt still refuses it, the file is put back
                  {' '}as it was.
                </>
              ) : (
                <>
                  Turns off {r.host} by moving <Code>/etc/apt/{r.file}</Code> aside. Nothing installed from it is removed,
                  {' '}but it gets no updates from there until the file is put back.
                </>
              )}
            </List.Item>
          ))}
          {unsigned.map((u) => (
            <List.Item key={u.uri}>
              {u.action === 'key' ? (
                <>
                  Downloads {u.host}&apos;s signing key from <Code>{u.key_url}</Code> and installs it as <Code>{u.key_file}</Code>
                  {u.signed_by !== u.key_file ? <>, points its entry in <Code>/etc/apt/{u.file}</Code> at it</> : null}, then runs
                  {' '}apt update. The key is refused unless it holds {u.keys?.length ? <Code>{u.keys.join(', ')}</Code> : 'a public key'},
                  {' '}and if apt still cannot check {u.host}, the key and the entry are put back as they were.
                </>
              ) : (
                <>
                  Turns off {u.host} by moving <Code>/etc/apt/{u.file}</Code> aside. Nothing installed from it is removed,
                  {' '}but it gets no updates from there until the file is put back.
                </>
              )}
            </List.Item>
          ))}
          {movable.length > 0 && (
            <List.Item>
              Moves {movable.map((l, i) => <span key={l.name}>{i > 0 ? ', ' : ''}<Code>{l.name}</Code></span>)} out
              of <Code>/etc/apt/sources.list.d</Code>. The real files they copy stay.
            </List.Item>
          )}
          {src.pgdg && (
            <List.Item>
              Points apt.postgresql.org at <Code>{src.pgdg.want}</Code>{src.pgdg.disabled ? ' and turns it on' : ''}
              {' '}in <Code>/etc/apt/{src.pgdg.file}</Code>, then runs apt update. If apt.postgresql.org does not serve
              {' '}{src.pgdg.want} yet, the file is put back as it was.
            </List.Item>
          )}
        </List>
        <Text size={FS.body} lh={1.5}>
          No packages are installed. Copies of every file it moves or changes are kept in
          {' '}<Code>/var/backups/argus-apt-sources</Code>.
        </Text>
        <Approval v={v} what="this" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button leftSection={<IconFolderOff size={16} />} loading={pending}
            onClick={() => ask({ mode: 'apt_sources_fix', reboot: 'never', expect: src.fingerprint },
              mirror ? `apt not pointed at ${mirror.to}` : onlyOff ? `${offWhat} not turned off` : "apt's sources not fixed",
              [mirror ? `Pointing apt at ${mirror.to}` : onlyOff ? `Turning off ${offWhat}` : "Fixing apt's sources", 'The server starts at its next check-in, within 30 seconds.'])}>
            {verb}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}
