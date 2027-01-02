import { useEffect, useState } from 'react'
import { SummaryTiles, type SummaryTile } from '~/components/DatabaseShell'
import {
  ActionIcon, Alert, Anchor, Badge, Box, Button, Code, Group, Loader, Menu, Modal, NumberInput, Progress, Radio,
  ScrollArea, SegmentedControl, Select, Stack, Switch, Table, Text, TextInput, Textarea, Tooltip,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import {
  IconAlertTriangle, IconArrowLeft, IconCheck, IconDotsVertical, IconInfoCircle, IconLock, IconPin, IconPinnedOff,
  IconFlask, IconPlus, IconRefresh, IconRestore, IconRosetteDiscountCheck, IconShieldCheck, IconStethoscope, IconTrash, IconX,
} from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { AnchorLink } from '~/components/links'
import { absTime, bytes, relTime } from '~/components/primitives'
import { backupEta, previousBackup, restoreExpect, testExpect } from '~/lib/backupEta'
import { TimeLeft } from '~/components/TimeLeft'
import { notifyError, notifyOk } from '~/lib/notify'
import { AGENT_LINK_COLOR, agentDownSentence, agentLinkOf } from '~/lib/reach'
import {
  backupCatalogQuery, backupTestQuery, databaseBackupsQuery, useCancelBackup,
  useDeleteBackup, usePinBackup, useSetBackupSchedule, useStartBackup,
} from '~/lib/queries'
import {
  useCancelBackupTest, useCancelRestore, useRestoreBackup, useTestBackup, useTryBackupChecks, useUndoRestore,
} from '~/lib/backupRestoreQueries'
import { useCancelIntegrityCheck, useStartIntegrityCheck, useVerifyBackup } from '~/lib/backupChecksQueries'
import { AloneOr, ApproveOwnRequest } from '~/components/ApproveOwn'
import {
  BackupTypesGuide, EXAMPLE_WEEK, GuideLink, KIND_PLAIN, KindBadge, WeekPicture, chainOf, chained, kindOf, partsBars, restoreSentence,
  stopAtCheck, stopWindow, wholeServer,
} from '~/components/BackupKinds'
import { DownloadBackup, RestoreOutcomes, RestoreServer, UploadBackupModal, isPgDump } from '~/components/BackupElsewhere'
import { toLocalInput } from '~/components/DatabasePITR'
import { SelectionBadge, SelectionPicker, describeSelection, excluding, picking, selective } from '~/components/BackupSelection'
import { BackupNowFileName, FileNameField, namePatternError } from '~/components/BackupFileName'
import { FS, SP, INK } from '~/theme'
import type {
  BackupDestination, BackupFormat, BackupKind, BackupRhythm, BackupSchedule, BackupSelection, BackupTargetChoice, BackupTest, BackupsView, CheckResult, DBLevel, Database,
  DatabaseBackup, DatabaseRestore, IntegrityCheck, RestoreTarget, TestCheck,
} from '~/types/domain'

/*
Backups of one database. The agent on the database's server takes them with
pg_dump as the local admin account, encrypts them before they touch a disk,
and keeps them on the server, in the control plane's storage, or both. The
console only ever sees the control plane's record: state, size, where the
file is, and whether pg_restore could read it back.

What a person may do follows their level on the database: anyone who can
open it sees the list; Owner and above back it up and restore into a new
database; DBA deletes, pins, downloads and replaces, and a replace waits for
an approver and a typed name on top of that.
*/

const RANK: Record<DBLevel, number> = { read: 1, write: 2, owner: 3, dba: 4 }
const atLeast = (level: DBLevel | '', min: DBLevel) => Boolean(level) && RANK[level as DBLevel] >= RANK[min]

/** Who or what started a backup, in words. */
function startedBy(b: DatabaseBackup): string {
  return b.startedBy.startsWith('schedule:') ? 'Scheduled' : b.startedBy
}

function whereIs(b: DatabaseBackup, targets: BackupTargetChoice[] = []): string {
  const off = offServer(b.targetId, targets)
  if (b.onServer && b.onControl) return `server + ${off}`
  if (b.onServer) return 'server'
  if (b.onControl) return off
  return '—'
}

/** Where a copy off the server is kept: the control plane, or a backup destination by name. */
export function offServer(targetId: string | undefined, targets: BackupTargetChoice[] = []): string {
  if (!targetId) return 'control plane'
  return targets.find((t) => t.id === targetId)?.name ?? 'a backup destination'
}

/** A copy can leave the server: the control plane has storage, or there is a destination. */
const canLeave = (v?: Pick<BackupsView, 'storage' | 'targets'>) => Boolean(v?.storage) || (v?.targets?.length ?? 0) > 0

/** The target a form starts on: the saved one, else the control plane, else the first destination. */
function firstTarget(saved: string | undefined, v?: Pick<BackupsView, 'storage' | 'targets'>): string {
  if (saved && v?.targets?.some((t) => t.id === saved)) return saved
  if (v?.storage) return ''
  return v?.targets?.[0]?.id ?? ''
}

const PROVIDER_WORD: Record<string, string> = {
  aws: 'Amazon S3', r2: 'Cloudflare R2', minio: 'MinIO', synology: 'Synology', other: 'S3-compatible', smb: 'SMB share',
}

/** Why a backup to a share whose switch is off does not go straight there. */
const SHARE_OFF = 'Backups to this share go through the control plane, even from a server that can reach it, because its destination does not let servers write to it themselves.'

/**
 * Where the copy off the server goes: the control plane's storage or one of
 * the organization's backup destinations, which admins add in Settings.
 */
export function TargetPicker({ value, onChange, view, label = 'Kept in' }: {
  value: string; onChange: (v: string) => void; view?: Pick<BackupsView, 'storage' | 'targets'>; label?: string
}) {
  const targets = view?.targets ?? []
  const picked = targets.find((t) => t.id === value)
  return (
    <Stack gap={4}>
      <Select label={label} value={value} allowDeselect={false} onChange={(v) => onChange(v ?? '')} comboboxProps={{ withinPortal: true }}
        data={[
          { value: '', label: view?.storage ? 'Control plane storage' : 'Control plane storage (none configured)', disabled: !view?.storage },
          ...targets.map((t) => ({ value: t.id, label: `${t.name} · ${PROVIDER_WORD[t.provider] ?? t.kind}` })),
        ]} />
      <Text size={FS.micro} c={picked?.problem ? 'rose' : 'dimmed'}>
        {picked
          ? (picked.problem ? `The last check of ${picked.where} failed: ${picked.problem}` : picked.kind === 's3'
            ? `${picked.where}. The database server sends it straight there when it can reach the bucket, and through the control plane when it cannot. It never sees the key.`
            : picked.direct
              ? `${picked.where}. The database server writes it straight there when it can reach the share, and sends it through the control plane when it cannot. It never sees the password.`
              : `${picked.where}. ${SHARE_OFF} An admin can let servers write to it themselves.`)
          : 'The same storage as recordings.'}{' '}
        <AnchorLink to="/settings" search={{ section: 'backup-destinations' }} size={FS.micro}>
          {targets.length ? 'Backup destinations' : 'Add an S3 bucket or SMB share'}
        </AnchorLink>
      </Text>
    </Stack>
  )
}

/** SQL Server is backed up with BACKUP DATABASE, not pg_dump. */
const isMS = (d: Pick<Database, 'engine'>) => d.engine === 'mssql'

/** MySQL is backed up with mysqldump, and between fulls its binary log is copied. */
const isMy = (d: Pick<Database, 'engine'>) => d.engine === 'mysql'

/** ClickHouse is backed up with its own BACKUP DATABASE, full backups only for now. */
const isCH = (d: Pick<Database, 'engine'>) => d.engine === 'clickhouse'

/** MongoDB is backed up with mongodump, full backups only for now. */
const isMo = (d: Pick<Database, 'engine'>) => d.engine === 'mongodb'

/** Engines that take full backups only and restore into a new database only. */
const fullOnly = (d: Pick<Database, 'engine'>) => isCH(d) || isMo(d)

/** The engine's name, as backups say it. */
const productOf = (d: Pick<Database, 'engine'>) => isMS(d) ? 'SQL Server' : isMy(d) ? 'MySQL' : isCH(d) ? 'ClickHouse' : isMo(d) ? 'MongoDB' : 'Postgres'

/** Only Postgres backs up part of a database and whole servers. */
const isPG = (d: Pick<Database, 'engine'>) => d.engine === 'postgres'

/** The tool that reads a backup of this engine to the end without restoring it. */
export function readTool(engine: string): string {
  switch (engine) {
    case 'mssql': return 'RESTORE VERIFYONLY'
    case 'mysql': return 'a full decompress to mysqldump\'s last line'
    case 'clickhouse': return 'a CRC check of every file'
    case 'mongodb': return 'a CRC-64 check of every collection'
    default: return 'pg_restore'
  }
}

/** The engine's own corruption checker. */
export function checkerOf(engine: string): string {
  switch (engine) {
    case 'mssql': return 'DBCC CHECKDB'
    case 'mysql': return 'CHECK TABLE'
    case 'clickhouse': return 'CHECK TABLE'
    case 'mongodb': return 'validate'
    default: return 'pg_amcheck'
  }
}

const isVerify = (t: Pick<BackupTest, 'kind'>) => t.kind === 'verify'

/** The tool a logical backup of this engine runs. */
const dumpTool = (d: Pick<Database, 'engine'>) => isMS(d) || isCH(d) ? 'BACKUP DATABASE' : isMy(d) ? 'mysqldump' : isMo(d) ? 'mongodump' : 'pg_dump'

/** The words SQL Server's stages use where Postgres's name its tools. */
const MS_STAGES: Record<string, string> = {
  starting: 'starting', data: 'backing up', verifying: 'reading it back', encrypting: 'encrypting',
  unpacking: 'unpacking the backup',
}

/** The words ClickHouse's stages use. */
const CH_STAGES: Record<string, string> = {
  starting: 'starting', data: 'backing up', verifying: 'reading it back', restoring: 'restoring into',
}

/** The words MongoDB's stages use. */
const MO_STAGES: Record<string, string> = {
  starting: 'starting', data: 'running', verifying: 'reading every collection back', restoring: 'mongorestore into',
}

/** The words MySQL's stages use. */
const MY_STAGES: Record<string, string> = {
  starting: 'starting', data: 'running', verifying: 'checking the dump finished', restoring: 'loading into',
}

function stageWords(stage: string, detail: string, engine = 'postgres'): string {
  const s: Record<string, string> = {
    starting: 'starting pg_dump', schema: 'dumping the schema', data: 'dumping', verifying: 'reading it back with pg_restore',
    uploading: 'sending to the control plane', restoring: 'restoring', preparing: 'preparing', finishing: 'finishing',
    creating: 'creating the database', renaming: 'renaming the current database', downloading: 'fetching the backup',
    room: 'checking free space', fetching: 'fetching the backup', checking: 'checking the copy', counting: 'counting rows',
    dropping: 'dropping the copy', queued: 'waiting for the server', encrypting: 'encrypting', unpacking: 'unpacking the backup',
    sending: 'sending to the server', reading: 'reading the backup', receiving: 'reading the backup',
    ...(engine === 'mssql' ? MS_STAGES : engine === 'mysql' ? MY_STAGES : engine === 'clickhouse' ? CH_STAGES : engine === 'mongodb' ? MO_STAGES : {}),
  }
  // A server sending its backup to the bucket itself says so in the detail.
  if (stage === 'uploading' && detail.startsWith('straight to ')) return `sending ${detail}`
  const w = s[stage] ?? stage
  return detail ? `${w} ${detail}` : w
}

function StateBadge({ state }: { state: DatabaseBackup['state'] | DatabaseRestore['state'] }) {
  const color: Record<string, string> = {
    running: 'azure', done: 'teal', failed: 'rose', skipped: 'slate', missed: 'amber', deleted: 'slate',
    pending: 'amber', denied: 'rose', undone: 'slate',
  }
  const word: Record<string, string> = { pending: 'waiting for approval', undone: 'put back' }
  return <Badge size="xs" variant="light" color={color[state] ?? 'slate'} radius="sm">{word[state] ?? state}</Badge>
}

/* ── The panel in the workspace ─────────────────────────────────────────── */

/**
 * The backups list polled every 2 s while a verify or a corruption check runs
 * too. Added here rather than in databaseBackupsQuery, which the first screen
 * downloads and whose byte budget (e2e/weight.spec.ts) these would break.
 */
function withChecksPolled(q: ReturnType<typeof databaseBackupsQuery>): ReturnType<typeof databaseBackupsQuery> {
  const base = q.refetchInterval
  return {
    ...q,
    refetchInterval: (query) => {
      const v = query.state.data
      if (v?.verifying || (v?.integrity ?? []).some((c) => c.state === 'running')) return 2_000
      return typeof base === 'function' ? base(query) : base
    },
  }
}

/** MongoDB's Backups, which open over the collections as its other panels do. */
export function MongoBackups({ database, level, opened, onClose, narrow, admin }: {
  database: Database; level: DBLevel | ''; opened: boolean; onClose: () => void; narrow: boolean; admin: boolean
}) {
  return (
    <Modal opened={opened} onClose={onClose} size="xl" fullScreen={narrow} withCloseButton={false} padding={0}>
      <Box style={{ display: 'flex', flexDirection: 'column', height: narrow ? '100dvh' : '85dvh' }}>
        <BackupsPanel database={database} level={level} narrow={narrow} onBack={onClose} admin={admin} />
      </Box>
    </Modal>
  )
}

export function BackupsPanel({ database, level, narrow, onBack, admin }: {
  database: Database
  level: DBLevel | ''
  narrow: boolean
  onBack?: () => void
  /** The person is an admin, so the schedule link goes somewhere for them. */
  admin: boolean
}) {
  const { data, error, isPending, refetch, isFetching } = useQuery(withChecksPolled(databaseBackupsQuery(database.id)))
  const cancel = useCancelBackup()
  const [starting, startNow] = useDisclosure(false)
  const [uploading, upload] = useDisclosure(false)
  const [restoring, setRestoring] = useState<DatabaseBackup | null>(null)
  const [report, setReport] = useState<string | null>(null)
  const canBackup = atLeast(level, 'owner')
  const dba = level === 'dba'

  const onCancel = async (b: DatabaseBackup) => {
    try {
      await cancel.mutateAsync({ id: database.id, backupId: b.id })
      notifyOk('Stopping', `${dumpTool(database)} is being stopped; the partial file is removed.`)
    } catch (err) {
      notifyError('Not stopped', err)
    }
  }

  return (
    <Box style={{ display: 'flex', flexDirection: 'column', minHeight: 0, flex: 1 }}>
      <Group gap="xs" px="md" py={SP.cozy} wrap="nowrap" style={{ borderBottom: '1px solid var(--color-line)' }}>
        {onBack && <ActionIcon variant="subtle" onClick={onBack} aria-label="Back to the query editor"><IconArrowLeft size={16} /></ActionIcon>}
        <Box style={{ minWidth: 0, flex: 1 }}>
          <Text fw={650} size={FS.body}>Backups</Text>
          {!narrow && <Text size={FS.micro} c="dimmed" lineClamp={1}>Encrypted before they touch a disk. Only the control plane can open them.</Text>}
        </Box>
        <Tooltip label="Refresh" withArrow>
          <ActionIcon variant="subtle" onClick={() => void refetch()} loading={isFetching} aria-label="Refresh"><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
        {admin && isPG(database) && <Button size="xs" variant="default" onClick={upload.open}>{narrow ? 'Upload' : 'Upload a dump'}</Button>}
        {canBackup && (
          <Button size="xs" onClick={startNow.open} disabled={Boolean(data?.running) || !database.tunnelConnected}
            title={agentDownSentence(database)}>
            Back up now
          </Button>
        )}
      </Group>
      {/* Down only: a table wider than the panel scrolls in its own box
          below, rather than sliding the tiles and cards off the left. */}
      <ScrollArea style={{ flex: 1 }} type="auto" scrollbars="y">
        <Stack gap="md" p="md">
          {error && <Alert color="rose" variant="light">{(error as Error).message}</Alert>}
          {isPending && <Loader size="sm" />}
          {data?.running && <RunningCard b={data.running} view={data} engine={database.engine} onCancel={canBackup ? () => void onCancel(data.running!) : undefined} />}
          {data?.testing && <TestingCard t={data.testing} view={data} database={database} dba={dba} onOpen={() => setReport(data.testing!.id)} />}
          {data?.verifying && <TestingCard t={data.verifying} view={data} database={database} dba={dba} onOpen={() => setReport(data.verifying!.id)} />}
          {data?.restores.filter((r) => r.state === 'running' || r.state === 'pending').map((r) => (
            <RestoreCard key={r.id} r={r} view={data} database={database} dba={dba} />
          ))}
          {data && <RestoreOutcomes restores={data.restores} />}
          {data && <BackupTiles view={data} narrow={narrow} />}
          {data && <ScheduleLine s={data.schedule} database={database} admin={admin} storage={canLeave(data)} targets={data.targets} />}
          {data && data.restores.some((r) => r.state === 'done' && r.renamedTo && !r.keptDropped) && (
            <KeptCopies restores={data.restores} database={database} dba={dba} />
          )}
          {data && <LastGoodCard view={data} onOpen={setReport} />}
          {data && <IntegrityCard view={data} database={database} dba={dba} />}
          {data && <BackupTable view={data} database={database} level={level} onRestore={setRestoring} onReport={setReport} />}
          {data && (
            <Text size={FS.micro} c="dimmed">
              Retention keeps the last {data.schedule.keepLast}{data.schedule.keepDays ? ` and anything newer than ${data.schedule.keepDays} days` : ''}.
              Pinned backups are kept until you unpin them, and so is the newest one that passed a test restore. Deleting one is audited.{data.backups.some((b) => b.uploadedName) ? ' Uploaded files are kept until you delete them.' : ''}
            </Text>
          )}
        </Stack>
      </ScrollArea>
      <StartModal database={database} opened={starting} onClose={startNow.close} view={data} />
      {admin && <UploadBackupModal database={database} opened={uploading} onClose={upload.close} onUploaded={setRestoring} />}
      {restoring && (
        <RestoreModal database={database} b={restoring} level={level} opened onClose={() => setRestoring(null)} />
      )}
      {report && <TestReportModal database={database} testId={report} narrow={narrow} onClose={() => setReport(null)} />}
    </Box>
  )
}

/** A backup in progress. pg_dump has no percentage, so the bar is scaled to the previous run and says so. */
function RunningCard({ b, view, engine, onCancel }: { b: DatabaseBackup; view: BackupsView; engine?: string; onCancel?: () => void }) {
  const last = previousBackup(view, b)
  const eta = backupEta(view, b)
  const [, tick] = useState(0)
  useEffect(() => { const t = setInterval(() => tick((n) => n + 1), 1000); return () => clearInterval(t) }, [])
  const secs = Math.max(0, Math.round((Date.now() - Date.parse(b.startedAt)) / 1000))
  const stale = Date.now() - Date.parse(b.reportedAt) > view.staleAfterS * 1000
  const pct = last && last.bytes > 0 ? Math.min(99, Math.round((b.bytes / last.bytes) * 100)) : null
  const by = startedBy(b)
  const target = view.targets?.find((t) => t.id === b.targetId)
  const shareOff = b.destination !== 'server' && target?.kind === 'smb' && !target.direct
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-azure-4)', borderRadius: 8, background: 'var(--mantine-color-azure-light)' }}>
      <Group gap="xs" wrap="nowrap">
        <span style={{ width: 7, height: 7, borderRadius: 4, background: 'var(--mantine-color-azure-6)' }} />
        <Text fw={600} size={FS.body}>Backing up</Text>
        <Text size={FS.micro} c="dimmed" lineClamp={1}>{by === 'Scheduled' ? 'scheduled run' : `started by ${by}`}{b.reason ? ` · ${b.reason}` : ''}</Text>
        <Text size={FS.micro} ff="monospace" ml="auto" style={{ whiteSpace: 'nowrap' }}>{bytes(b.bytes)} so far · {secs} s</Text>
        {onCancel && <Button size="compact-xs" variant="subtle" color="rose" onClick={onCancel}>Stop</Button>}
      </Group>
      <Progress value={pct ?? 100} animated={pct === null} size="sm" mt={6} color="azure" />
      <Group justify="space-between" mt={4}>
        <Text size={FS.micro} ff="monospace">{stageWords(b.stage, b.detail, engine)}</Text>
        <Text size={FS.micro} c={stale ? 'amber' : 'dimmed'}>
          {stale ? `nothing reported for ${relTime(b.reportedAt)}` : pct !== null ? `Last backup was ${bytes(last!.bytes)}, so this is about ${pct} %` : 'first backup'}
        </Text>
      </Group>
      {b.note && <Text size={FS.micro} c="amber" mt={2}>{b.note}</Text>}
      {shareOff && (
        <Text size={FS.micro} c="dimmed" mt={2}>
          {SHARE_OFF} An admin can turn that on in <AnchorLink to="/settings" search={{ section: 'backup-destinations' }} size={FS.micro}>Backup destinations</AnchorLink>.
        </Text>
      )}
      <Group justify="flex-end" mt={2}>
        <TimeLeft startedAt={b.startedAt} fraction={eta.fraction} expectedMs={eta.expectedMs}
          unknown="This is the first backup of this database, so there is no earlier one to measure against." />
      </Group>
    </Box>
  )
}

function RestoreCard({ r, view, database, dba }: { r: DatabaseRestore; view: BackupsView; database: Database; dba: boolean }) {
  const cancel = useCancelRestore()
  const onCancel = async () => {
    try {
      await cancel.mutateAsync({ id: database.id, restoreId: r.id })
    } catch (err) {
      notifyError('Not stopped', err)
    }
  }
  const pending = r.state === 'pending'
  return (
    <Box p="sm" style={{ border: `1px solid var(--mantine-color-${pending ? 'amber' : 'azure'}-4)`, borderRadius: 8, background: `var(--mantine-color-${pending ? 'amber' : 'azure'}-light)` }}>
      <Group gap="xs" wrap="nowrap">
        <Text fw={600} size={FS.body}>
          {r.mode === 'new' ? `Restoring into ${r.newName}${r.targetHostname ? ` on ${r.targetHostname}` : ''}` : `Replacing ${r.dbname}`}
        </Text>
        <StateBadge state={r.state} />
        <Text size={FS.micro} c="dimmed" lineClamp={1}>from the backup of {absTime(r.backupStartedAt)}{r.stopAt ? `, stopped at ${absTime(r.stopAt)}` : ''} · asked by {r.requestedBy}</Text>
        {r.state === 'running' && dba && (
          <Button size="compact-xs" variant="subtle" color="rose" ml="auto" onClick={() => void onCancel()} loading={cancel.isPending}>Stop</Button>
        )}
      </Group>
      {pending ? (
        <Text size={FS.micro} c="dimmed" mt={4}>
          <AloneOr kind="requests" what="it">An approver has it.</AloneOr> Once it is approved, every session on {r.dbname} ends and the restore starts.{' '}
          <ApproveOwnRequest id={r.requestId} what="this restore" fallback={<Anchor component={Link} to="/approvals" size={FS.micro}>Approvals</Anchor>} />
        </Text>
      ) : (
        <>
          <Progress value={100} animated size="sm" mt={6} color="azure" />
          <Group justify="space-between" mt={4} wrap="nowrap" gap="xs">
            <Text size={FS.micro} ff="monospace">{stageWords(r.stage, r.detail, database.engine)}</Text>
            <TimeLeft startedAt={r.startedAt ?? r.createdAt} expectedMs={restoreExpect(view, r)}
              unknown="No restore or test restore has finished on this database yet, so there is nothing to measure against. A test restore gives the next one an estimate." />
          </Group>
        </>
      )}
    </Box>
  )
}

function ScheduleLine({ s, database, admin, storage, targets }: {
  s: BackupSchedule; database: Database; admin: boolean; storage: boolean; targets?: BackupTargetChoice[]
}) {
  const off = offServer(s.targetId, targets)
  const where = { server: 'on the server', control: `in ${off === 'control plane' ? 'the control plane' : off}`, both: `on the server and in ${off === 'control plane' ? 'the control plane' : off}` }[s.destination]
  return (
    <Group gap="xs" px="sm" py={SP.cozy} wrap="wrap" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
      <Badge size="xs" variant="light" color={s.enabled ? 'teal' : 'slate'} radius="sm">{s.enabled ? 'Scheduled' : 'Not scheduled'}</Badge>
      {s.enabled ? (
        <Text size={FS.meta}>
          <b>{describeSchedule(s)}</b>{selective(s.selection) ? (excluding(s.selection) ? <> with <b>{describeSelection(s.selection).replace(/^everything, /, '')}</b></> : <> of <b>{describeSelection(s.selection)}</b></>) : ''} · keep the last {s.keepLast} · {where}
          {s.testEvery !== 'off' && <> · <b>{describeTests(s)}</b>{s.verifyAll !== false ? ', every kept backup verified' : ''}{s.integrity ? `, ${checkerOf(database.engine)} on the live database` : ''}</>}
        </Text>
      ) : (
        <Text size={FS.meta} c="dimmed">Nothing runs on its own{storage ? '' : '; there is no storage off the server, so backups can only stay on it'}.</Text>
      )}
      {s.enabled && s.nextRunAt && <Text size={FS.micro} c="dimmed">Next: {absTime(s.nextRunAt)}</Text>}
      {s.enabled && s.retryAt && <Text size={FS.micro} c="amber">The last scheduled backup failed on the way; it will be tried again at {absTime(s.retryAt)}.</Text>}
      {s.enabled && s.testEvery === 'off' && !picking(s.selection) && (
        <Tooltip label={`A backup that ${readTool(database.engine)} can read may still not restore. A test restore proves it on this server, then drops the copy.`} withArrow multiline w={300}>
          <Badge size="xs" color="amber" variant="light" leftSection={<IconFlask size={10} />}>never test-restored on a schedule</Badge>
        </Tooltip>
      )}
      {s.misses >= 3 && (
        <Tooltip label={`The last ${s.misses} scheduled runs were missed or failed. Admins were alerted.`} withArrow>
          <Badge size="xs" color="rose" variant="light" leftSection={<IconAlertTriangle size={10} />}>{s.misses} in a row did not finish</Badge>
        </Tooltip>
      )}
      {admin && (
        <Link to="/databases/$dbId/settings" params={{ dbId: database.id }} search={{ tab: 'backups' }}
          style={{ marginLeft: 'auto', fontSize: 12, color: INK.brand }}>
          Change in Settings
        </Link>
      )}
    </Group>
  )
}

export function describeSchedule(s: BackupSchedule): string {
  const at = `${String(s.atHour).padStart(2, '0')}:${String(s.atMinute).padStart(2, '0')}`
  if (s.every === 'hourly') return `Every hour at :${String(s.atMinute).padStart(2, '0')}`
  if (s.every === 'weekly') return `Every ${['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'][s.weekday]} at ${at}`
  return `Every day at ${at}`
}

const DAYS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday']

export function describeTests(s: BackupSchedule): string {
  const at = `${String(s.testHour).padStart(2, '0')}:${String(s.testMinute).padStart(2, '0')}`
  switch (s.testEvery) {
    case 'after': return 'test restore after every backup'
    case 'daily': return `test restore every day at ${at}`
    case 'weekly': return `test restore every ${DAYS[s.testWeekday]} at ${at}`
    default: return 'no test restores'
  }
}

/** A duration in words: 850 ms, 42 s, 4 min 12 s, 1 h 3 min. */
export function dur(ms: number): string {
  if (ms < 1000) return `${ms} ms`
  const s = Math.round(ms / 1000)
  if (s < 60) return `${s} s`
  if (s < 3600) return `${Math.floor(s / 60)} min${s % 60 ? ` ${s % 60} s` : ''}`
  return `${Math.floor(s / 3600)} h${Math.floor((s % 3600) / 60) ? ` ${Math.floor((s % 3600) / 60)} min` : ''}`
}

const TEST_COLOR: Record<BackupTest['state'], string> = { running: 'azure', passed: 'teal', warned: 'amber', failed: 'rose', skipped: 'slate' }
const TEST_WORD: Record<BackupTest['state'], string> = { running: 'testing', passed: 'passed', warned: 'passed with warnings', failed: 'failed', skipped: 'skipped' }

/** A test restore in progress. */
function TestingCard({ t, view, database, dba, onOpen }: { t: BackupTest; view: BackupsView; database: Database; dba: boolean; onOpen: () => void }) {
  const cancel = useCancelBackupTest()
  const [, tick] = useState(0)
  useEffect(() => { const x = setInterval(() => tick((n) => n + 1), 1000); return () => clearInterval(x) }, [])
  const secs = Math.max(0, Math.round((Date.now() - Date.parse(t.startedAt)) / 1000))
  const onCancel = async () => {
    try {
      await cancel.mutateAsync({ id: database.id, testId: t.id })
      notifyOk('Stopping', isVerify(t) ? 'The verify is being stopped.' : 'The test restore is being stopped; its copy is dropped.')
    } catch (err) {
      notifyError('Not stopped', err)
    }
  }
  return (
    <Box p="sm" style={{ border: '1px solid var(--mantine-color-azure-4)', borderRadius: 8, background: 'var(--mantine-color-azure-light)' }}>
      <Group gap="xs" wrap="nowrap">
        <IconFlask size={14} style={{ color: 'var(--mantine-color-azure-6)', flexShrink: 0 }} />
        <Text fw={600} size={FS.body}>{isVerify(t) ? 'Verifying' : 'Test-restoring'}</Text>
        <Text size={FS.micro} c="dimmed" lineClamp={1}>
          {isVerify(t)
            ? <>the backup of {absTime(t.backupStartedAt)}: hashing its copies and reading it with {readTool(database.engine)}</>
            : <>the backup of {absTime(t.backupStartedAt)} into <Code>{t.scratchName || 'a throwaway copy'}</Code> on {database.hostname}</>}
        </Text>
        <Text size={FS.micro} ff="monospace" ml="auto" style={{ whiteSpace: 'nowrap' }}>{dur(secs * 1000)}</Text>
        <Button size="compact-xs" variant="subtle" onClick={onOpen}>Details</Button>
        {dba && <Button size="compact-xs" variant="subtle" color="rose" onClick={() => void onCancel()} loading={cancel.isPending}>Stop</Button>}
      </Group>
      <Progress value={100} animated size="sm" mt={6} color="azure" />
      <Group justify="space-between" mt={4}>
        <Text size={FS.micro} ff="monospace">{stageWords(t.stage, t.detail, database.engine)}</Text>
        <Text size={FS.micro} c="dimmed">{isVerify(t) ? 'Nothing is restored; the server only reads the file.' : 'Runs at low priority. A backup that needs the server stops it, and it is tried again later.'}</Text>
      </Group>
      {!isVerify(t) && (
        <Group justify="flex-end" mt={2}>
          <TimeLeft startedAt={t.startedAt} expectedMs={testExpect(view, t)}
            unknown="This is the first test restore of this database, so there is nothing to measure against." />
        </Group>
      )}
    </Box>
  )
}

/** The newest backup proven to restore, and how long that took. */
function BackupTiles({ view, narrow }: { view: BackupsView; narrow: boolean }) {
  // An uploaded file is not a backup of what is in the database now.
  const own = view.backups.filter((b) => !b.uploadedName)
  const last = own.find((b) => b.state === 'done')
  const failed = own.find((b) => b.state !== 'running' && b.state !== 'deleted')?.state === 'failed'
  const kept = view.backups.filter((b) => b.state === 'done').length
  const s = view.schedule
  const lastTest = view.tests.find((t) => t.state !== 'running' && !isVerify(t))
  const tiles: SummaryTile[] = [
    { label: 'Last backup', value: last ? relTime(last.finishedAt ?? last.startedAt) : 'none yet',
      note: failed ? (s.enabled && s.retryAt ? `failed; again ${relTime(s.retryAt)}` : 'the newest run failed') : last ? bytes(last.bytes) : undefined,
      tone: failed ? 'denied' : last ? undefined : 'pending' },
    { label: 'Next', value: s.enabled && s.nextRunAt ? relTime(s.nextRunAt) : 'not scheduled',
      note: s.enabled ? s.every : 'turn on a schedule', tone: s.enabled ? undefined : 'pending' },
    { label: 'Kept', value: String(kept), note: `last ${s.keepLast}${s.keepDays ? `, ${s.keepDays} days` : ''}` },
  ]
  tiles.push({
    label: 'Test restore', value: lastTest ? TEST_WORD[lastTest.state] : 'never',
    note: lastTest ? relTime(lastTest.startedAt) : s.testEvery === 'off' ? 'tests are off' : undefined,
    tone: lastTest?.state === 'failed' ? 'denied' : lastTest?.state === 'passed' ? 'verified' : 'pending',
  })
  return <SummaryTiles narrow={narrow} tiles={tiles} />
}

function LastGoodCard({ view, onOpen }: { view: BackupsView; onOpen: (id: string) => void }) {
  const g = view.lastGood
  const lastTest = view.tests.find((t) => t.state !== 'running' && !isVerify(t))
  if (!g) {
    if (!lastTest && view.schedule.testEvery === 'off') return null
    return (
      <Group gap="xs" px="sm" py={SP.cozy} wrap="wrap" style={{ border: '1px solid var(--mantine-color-amber-4)', borderRadius: 8 }}>
        <IconAlertTriangle size={14} style={{ color: 'var(--mantine-color-amber-6)' }} />
        <Text size={FS.meta}>No backup of this database has passed a test restore yet.</Text>
        {lastTest && (
          <Anchor size={FS.meta} ml="auto" onClick={() => onOpen(lastTest.id)}>Last test: {TEST_WORD[lastTest.state]} {relTime(lastTest.startedAt)}</Anchor>
        )}
      </Group>
    )
  }
  const failedSince = lastTest && lastTest.id !== g.id && lastTest.state === 'failed' ? lastTest : null
  return (
    <Box px="sm" py={SP.cozy} style={{ border: `1px solid var(--mantine-color-${failedSince ? 'rose' : 'teal'}-4)`, borderRadius: 8 }}>
      <Group gap="xs" wrap="wrap">
        <IconShieldCheck size={16} style={{ color: 'var(--mantine-color-teal-6)' }} />
        <Text size={FS.meta}>
          <b>Last known good:</b> the backup of {absTime(g.backupStartedAt)}, restored in <b>{dur(g.restoreMs)}</b> {relTime(g.finishedAt ?? g.startedAt)}
          {' · '}{g.tables} tables, {g.totalRows.toLocaleString()} rows, {bytes(g.bytes)}
        </Text>
        <Anchor size={FS.meta} ml="auto" onClick={() => onOpen(g.id)}>Report</Anchor>
      </Group>
      {failedSince && (
        <Text size={FS.micro} c="rose" mt={4}>
          The test of {absTime(failedSince.backupStartedAt)} failed {relTime(failedSince.startedAt)}: {failedSince.error || 'see its report'}.{' '}
          <Anchor size={FS.micro} onClick={() => onOpen(failedSince.id)}>Report</Anchor>
        </Text>
      )}
      <Text size={FS.micro} c="dimmed" mt={2}>Retention keeps this backup until a newer one passes.</Text>
    </Box>
  )
}

const VERIFY_WORD: Record<BackupTest['state'], string> = {
  running: 'verifying…', passed: 'verified', warned: 'verified in part', failed: 'verify failed', skipped: 'verify skipped',
}

/** The latest verify of a backup, as a line under its test: a failure is a flag. */
function VerifyLine({ v, onReport }: { v: BackupTest; onReport: (id: string) => void }) {
  const failed = v.state === 'failed'
  return (
    <Tooltip label={v.error || `Checked ${relTime(v.finishedAt ?? v.startedAt)}`} withArrow multiline w={300}>
      {failed
        ? <Badge size="xs" variant="light" color="rose" radius="sm" leftSection={<IconAlertTriangle size={10} />} style={{ cursor: 'pointer' }}
          onClick={() => onReport(v.id)}>verify failed</Badge>
        : <Anchor size={FS.micro} c={TEST_COLOR[v.state]} onClick={() => onReport(v.id)} style={{ whiteSpace: 'nowrap' }}>
          {VERIFY_WORD[v.state]}{v.state !== 'running' ? ` ${relTime(v.finishedAt ?? v.startedAt)}` : ''}
        </Anchor>}
    </Tooltip>
  )
}

const CHECK_WORD: Record<IntegrityCheck['state'], string> = { running: 'checking', passed: 'no corruption found', failed: 'corruption found', skipped: 'could not run' }
const CHECK_COLOR: Record<IntegrityCheck['state'], string> = { running: 'azure', passed: 'teal', failed: 'rose', skipped: 'slate' }

/** The live database's last corruption check, with the engine's own checker, and a way to run one. */
function IntegrityCard({ view, database, dba }: { view: BackupsView; database: Database; dba: boolean }) {
  const start = useStartIntegrityCheck()
  const cancel = useCancelIntegrityCheck()
  const [open, setOpen] = useState(false)
  const list = view.integrity
  if (!list) return null // an older control plane
  const c = list[0]
  const tool = checkerOf(database.engine)
  const onStart = async () => {
    try {
      await start.mutateAsync({ id: database.id })
      notifyOk('Checking', `${tool} is reading ${database.dbname} on ${database.hostname}, at low priority.`)
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  const onCancel = async () => {
    if (!c) return
    try {
      await cancel.mutateAsync({ id: database.id, checkId: c.id })
    } catch (err) {
      notifyError('Not stopped', err)
    }
  }
  if (!c && !dba && !view.schedule.integrity) return null
  const tone = c ? CHECK_COLOR[c.state] : 'slate'
  return (
    <Box px="sm" py={SP.cozy} style={{ border: `1px solid var(--mantine-color-${c?.state === 'failed' ? 'rose' : c?.state === 'passed' ? 'teal' : 'gray'}-4)`, borderRadius: 8 }}>
      <Group gap="xs" wrap="wrap">
        <IconStethoscope size={16} style={{ color: `var(--mantine-color-${tone}-6)` }} />
        <Text size={FS.meta}><b>Corruption check</b> of the live database with {tool}</Text>
        {c && <Badge size="xs" variant="light" color={tone} radius="sm">{CHECK_WORD[c.state]}</Badge>}
        {c && c.state !== 'running' && (
          <Text size={FS.micro} c="dimmed">
            {relTime(c.finishedAt ?? c.startedAt)}{c.checked ? ` · ${c.checked.toLocaleString()} ${c.what || 'objects'}` : ''}{c.ms ? ` · ${dur(c.ms)}` : ''}
          </Text>
        )}
        {c?.state === 'running' && <Text size={FS.micro} ff="monospace">{stageWords(c.stage, c.detail, database.engine)}</Text>}
        {!c && <Text size={FS.micro} c="dimmed">never run</Text>}
        <Group gap={4} ml="auto" wrap="nowrap">
          {c && (c.problems?.length > 0 || c.skipped?.length > 0 || c.error) && (
            <Anchor size={FS.meta} onClick={() => setOpen((o) => !o)}>{open ? 'Hide' : 'Details'}</Anchor>
          )}
          {dba && c?.state === 'running' && (
            <Button size="compact-xs" variant="subtle" color="rose" onClick={() => void onCancel()} loading={cancel.isPending}>Stop</Button>
          )}
          {dba && c?.state !== 'running' && (
            <Button size="compact-xs" variant="default" onClick={() => void onStart()} loading={start.isPending} disabled={!database.tunnelConnected}
              title={agentDownSentence(database)}>
              Check now
            </Button>
          )}
        </Group>
      </Group>
      {c?.state === 'failed' && c.problems?.length > 0 && !open && (
        <Text size={FS.micro} c="rose" mt={4} lineClamp={2}>{c.problems.length} problem{c.problems.length === 1 ? '' : 's'}: {c.problems[0]}</Text>
      )}
      {c && open && (
        <Stack gap={4} mt="xs">
          {c.error && <Text size={FS.micro} c={c.state === 'skipped' ? 'dimmed' : 'rose'}>{c.error}</Text>}
          {c.problems?.length > 0 && (
            <ScrollArea.Autosize mah={200} type="auto">
              <Stack gap={2}>
                {c.problems.map((p, i) => <Text key={i} size={FS.micro} ff="monospace" c="rose" style={{ wordBreak: 'break-word' }}>{p}</Text>)}
              </Stack>
            </ScrollArea.Autosize>
          )}
          {c.skipped?.length > 0 && (
            <Text size={FS.micro} c="dimmed">Not checked: {c.skipped.join('; ')}</Text>
          )}
        </Stack>
      )}
      <Text size={FS.micro} c="dimmed" mt={2}>
        Reads every {database.engine === 'mssql' ? 'page' : 'table and index'} and reports what it finds; it changes nothing. A problem alerts admins.
        {view.schedule.integrity ? ' Runs with each scheduled test restore.' : ''}
      </Text>
    </Box>
  )
}

/** The Tested cell of one backup: its latest test restore, and its latest verify. */
function TestedCell({ b, test, verify, good, onReport }: {
  b: DatabaseBackup; test?: BackupTest; verify?: BackupTest; good: boolean; onReport: (id: string) => void
}) {
  if (b.state !== 'done') return <Text size={FS.meta} c="dimmed">—</Text>
  const readable = b.verified
    ? <Group gap={4} wrap="nowrap"><IconCheck size={12} style={{ color: 'var(--mantine-color-teal-6)' }} /><Text size={FS.meta} c="dimmed">readable</Text></Group>
    : <Text size={FS.meta} c="amber">not checked</Text>
  if (!test) return verify ? <Stack gap={2}>{readable}<VerifyLine v={verify} onReport={onReport} /></Stack> : readable
  let words: string
  if (test.state === 'running') words = 'testing…'
  else if (test.state === 'passed') words = `restored in ${dur(test.restoreMs)}`
  else if (test.state === 'warned') words = `restored in ${dur(test.restoreMs)}, warnings`
  else if (test.state === 'failed') words = 'test failed'
  else words = 'test skipped'
  return (
    <Stack gap={2}>
      <Anchor size={FS.meta} c={TEST_COLOR[test.state]} onClick={() => onReport(test.id)} style={{ whiteSpace: 'nowrap' }}>{words}</Anchor>
      {good && <Badge size="xs" variant="light" color="teal" radius="sm" leftSection={<IconShieldCheck size={10} />}>last known good</Badge>}
      {test.state === 'skipped' && readable}
      {verify && <VerifyLine v={verify} onReport={onReport} />}
    </Stack>
  )
}

/** One test restore: what ran, each check, and the rows of each table. */
function TestReportModal({ database, testId, narrow, onClose }: { database: Database; testId: string; narrow: boolean; onClose: () => void }) {
  const { data: t, error } = useQuery(backupTestQuery(database.id, testId))
  const r = t?.report
  const verify = t ? isVerify(t) : false
  const title = verify ? 'Verify' : 'Test restore'
  const word = (x: BackupTest) => (isVerify(x) ? VERIFY_WORD : TEST_WORD)[x.state]
  const icon = (state: 'ok' | 'warn' | 'fail' | boolean) => {
    const ok = state === true || state === 'ok'
    const c = ok ? 'teal' : state === 'warn' ? 'amber' : 'rose'
    return ok ? <IconCheck size={13} style={{ color: `var(--mantine-color-${c}-6)` }} />
      : state === 'warn' ? <IconAlertTriangle size={13} style={{ color: `var(--mantine-color-${c}-6)` }} />
        : <IconX size={13} style={{ color: `var(--mantine-color-${c}-6)` }} />
  }
  return (
    <Modal opened onClose={onClose} centered size="lg" fullScreen={narrow}
      title={t ? <Group gap="xs"><Text fw={650}>{title}</Text><Badge size="sm" variant="light" color={TEST_COLOR[t.state]} radius="sm">{word(t)}</Badge></Group> : 'Report'}>
      {error && <Alert color="rose" variant="light">{(error as Error).message}</Alert>}
      {!t && !error && <Loader size="sm" />}
      {t && r && (
        <Stack gap="sm">
          <Text size={FS.meta} c="dimmed">
            The backup of <b>{absTime(t.backupStartedAt)}</b>{verify
              ? <>, its copies hashed against the checksum recorded when it was taken and read to the end with {readTool(database.engine)}</>
              : <>, restored on {database.hostname} into <Code>{t.scratchName || '—'}</Code></>}
            {' · '}{startedBy({ startedBy: t.startedBy } as DatabaseBackup) === 'Scheduled' ? 'scheduled' : `started by ${t.startedBy}`} {relTime(t.startedAt)}
          </Text>
          {t.error && <Alert color={t.state === 'skipped' ? 'slate' : 'rose'} variant="light" p="xs">{t.error}</Alert>}
          {!verify && t.state !== 'running' && t.state !== 'skipped' && (
            <Group gap="lg" wrap="wrap">
              <Stat label="Restore took" value={dur(t.restoreMs)} />
              <Stat label="Tables" value={String(t.tables)} />
              <Stat label="Rows" value={t.totalRows.toLocaleString()} />
              <Stat label="Size" value={bytes(t.bytes)} />
            </Group>
          )}
          {(r.checks ?? []).length > 0 && (
            <Box>
              <Text size={FS.micro} c="dimmed" mb={4}>Checks</Text>
              <Table verticalSpacing={4} fz={FS.meta}>
                <Table.Tbody>
                  {(r.checks ?? []).map((c, i) => (
                    <Table.Tr key={i}>
                      <Table.Td w={22}>{icon(c.state)}</Table.Td>
                      <Table.Td>{c.name}{c.kind === 'custom' && <Badge size="xs" variant="outline" color="slate" ml={6}>yours</Badge>}</Table.Td>
                      <Table.Td c="dimmed" ff="monospace" style={{ wordBreak: 'break-word' }}>{c.value}</Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            </Box>
          )}
          {(r.steps ?? []).length > 0 && (
            <Box>
              <Text size={FS.micro} c="dimmed" mb={4}>Steps</Text>
              <Table verticalSpacing={2} fz={FS.meta}>
                <Table.Tbody>
                  {(r.steps ?? []).map((st, i) => (
                    <Table.Tr key={i}>
                      <Table.Td w={22}>{icon(st.ok)}</Table.Td>
                      <Table.Td>{st.name}</Table.Td>
                      <Table.Td c="dimmed" style={{ wordBreak: 'break-word' }}>{st.detail}</Table.Td>
                      <Table.Td ff="monospace" ta="right" style={{ whiteSpace: 'nowrap' }}>{dur(st.ms)}</Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            </Box>
          )}
          {(r.tables ?? []).length > 0 && (
            <Box>
              <Text size={FS.micro} c="dimmed" mb={4}>
                Rows by table{r.tablesTotal > (r.tables ?? []).length ? `, the ${(r.tables ?? []).length} largest of ${r.tablesTotal}` : ''}
                {r.previousId ? ', against the last passing test' : ''}
              </Text>
              <ScrollArea.Autosize mah={260} type="auto">
                <Table verticalSpacing={2} fz={FS.meta} stickyHeader>
                  <Table.Thead><Table.Tr><Table.Th>Table</Table.Th><Table.Th ta="right">Rows</Table.Th>{r.previousId && <Table.Th ta="right">Before</Table.Th>}</Table.Tr></Table.Thead>
                  <Table.Tbody>
                    {(r.tables ?? []).map((x) => {
                      const shrunk = x.previous !== undefined && x.rows < x.previous / 2
                      return (
                        <Table.Tr key={x.name}>
                          <Table.Td ff="monospace">{x.name}</Table.Td>
                          <Table.Td ff="monospace" ta="right" c={x.rows < 0 ? 'amber' : shrunk ? 'amber' : undefined}>{x.rows < 0 ? 'not counted' : x.rows.toLocaleString()}</Table.Td>
                          {r.previousId && <Table.Td ff="monospace" ta="right" c="dimmed">{x.previous === undefined ? '—' : x.previous.toLocaleString()}</Table.Td>}
                        </Table.Tr>
                      )
                    })}
                  </Table.Tbody>
                </Table>
              </ScrollArea.Autosize>
            </Box>
          )}
          <Text size={FS.micro} c="dimmed">
            {verify ? 'A verify restores nothing. To prove the backup loads and holds every table, test-restore it.'
              : t.state === 'running' ? 'The copy is dropped when the test ends, whatever happens.'
              : t.scratchDropped || !t.scratchName ? 'The copy was dropped. Only these numbers are kept, never rows.'
                : `The copy ${t.scratchName} could not be dropped yet; Argus keeps trying.`}
          </Text>
        </Stack>
      )}
    </Modal>
  )
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <Box>
      <Text size={FS.micro} c="dimmed">{label}</Text>
      <Text fw={650} size={FS.body} ff="monospace">{value}</Text>
    </Box>
  )
}

/** The copies a replace kept, with the way back. */
function KeptCopies({ restores, database, dba }: { restores: DatabaseRestore[]; database: Database; dba: boolean }) {
  const undo = useUndoRestore()
  const [undoing, setUndoing] = useState<DatabaseRestore | null>(null)
  const [confirm, setConfirm] = useState('')
  const submit = async () => {
    if (!undoing) return
    try {
      await undo.mutateAsync({ id: database.id, restoreId: undoing.id, confirm })
      notifyOk('Put back', `${database.dbname} is the copy from before the restore again. The restored version is gone.`)
      setUndoing(null); setConfirm('')
    } catch (err) {
      notifyError('Not put back', err)
    }
  }
  return (
    <Box px="sm" py={SP.cozy} style={{ border: '1px solid var(--mantine-color-amber-4)', borderRadius: 8 }}>
      {restores.filter((r) => r.state === 'done' && r.renamedTo && !r.keptDropped).map((r) => (
        <Group key={r.id} gap="xs" wrap="wrap">
          <IconInfoCircle size={14} style={{ color: 'var(--mantine-color-amber-6)' }} />
          <Text size={FS.meta}>
            {database.dbname} was replaced {relTime(r.finishedAt ?? r.createdAt)} from the backup of {absTime(r.backupStartedAt)}.
            The previous database is kept as <Code>{r.renamedTo}</Code> until {absTime(r.keepUntil ?? null)}.
          </Text>
          {dba && <Button size="compact-xs" variant="default" ml="auto" onClick={() => setUndoing(r)}>Put it back</Button>}
        </Group>
      ))}
      <Modal opened={Boolean(undoing)} onClose={() => setUndoing(null)} title={`Put ${database.dbname} back`} centered>
        <Stack gap="sm">
          <Text size={FS.body}>
            The database as it was before the restore, <Code>{undoing?.renamedTo}</Code>, takes the name {database.dbname} again. Every open
            session ends. The restored version is dropped.
          </Text>
          <TextInput label={<>Type <Code>{database.dbname}</Code> to confirm</>} value={confirm} onChange={(e) => setConfirm(e.currentTarget.value)} ff="monospace" />
          <Group justify="flex-end">
            <Button variant="default" onClick={() => setUndoing(null)}>Cancel</Button>
            <Button color="rose" onClick={() => void submit()} loading={undo.isPending} disabled={confirm !== database.dbname}>Put it back</Button>
          </Group>
        </Stack>
      </Modal>
    </Box>
  )
}

function BackupTable({ view, database, level, onRestore, onReport }: {
  view: BackupsView; database: Database; level: DBLevel | ''; onRestore: (b: DatabaseBackup) => void; onReport: (id: string) => void
}) {
  const pin = usePinBackup()
  const del = useDeleteBackup()
  const test = useTestBackup()
  const verify = useVerifyBackup()
  const latestTest = new Map<string, BackupTest>()
  const latestVerify = new Map<string, BackupTest>()
  for (const t of view.tests ?? []) {
    const m = isVerify(t) ? latestVerify : latestTest
    if (!m.has(t.backupId)) m.set(t.backupId, t)
  }
  const onVerify = async (b: DatabaseBackup) => {
    try {
      await verify.mutateAsync({ id: database.id, backupId: b.id })
      notifyOk('Verifying', `Every copy of the backup is hashed against its recorded checksum, then read to the end with ${readTool(database.engine)}.`)
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  const onTest = async (b: DatabaseBackup) => {
    try {
      await test.mutateAsync({ id: database.id, backupId: b.id })
      notifyOk('Test-restoring', `The backup is being restored into a throwaway copy on ${database.hostname}, checked, and dropped.`)
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  const dba = level === 'dba'
  const canRestore = atLeast(level, 'owner')
  const rows = view.backups.filter((b) => b.state !== 'running')
  const onDelete = async (b: DatabaseBackup) => {
    const deps = view.backups.filter((x) => x.state === 'done' && x.id !== b.id && chainOf(view.backups, x).parts.some((p) => p.id === b.id))
    const also = deps.length > 0 ? ` ${deps.length} backup${deps.length === 1 ? '' : 's'} that build${deps.length === 1 ? 's' : ''} on it ${deps.length === 1 ? 'goes' : 'go'} with it, since they cannot be restored without it.` : ''
    if (!window.confirm(`Delete the backup of ${absTime(b.startedAt)} (${bytes(b.bytes)}) everywhere it is kept?${also} This is audited and cannot be undone.`)) return
    try {
      await del.mutateAsync({ id: database.id, backupId: b.id })
      notifyOk('Deleted', 'The file is gone from the server and the control plane.')
    } catch (err) {
      notifyError('Not deleted', err)
    }
  }
  const onPin = async (b: DatabaseBackup) => {
    try {
      await pin.mutateAsync({ id: database.id, backupId: b.id, pinned: !b.pinned })
    } catch (err) {
      notifyError(b.pinned ? 'Not unpinned' : 'Not pinned', err)
    }
  }
  if (rows.length === 0) {
    return (
      <Box p="md" ta="center" style={{ border: '1px dashed var(--color-line)', borderRadius: 8 }}>
        <Text size={FS.body} fw={600}>No backups yet</Text>
        <Text size={FS.meta} c="dimmed">
          {atLeast(level, 'owner') ? 'Back up now, or ask an admin to schedule it in Settings.' : 'Nothing has been backed up. An Owner can start one, or an admin can schedule it.'}
        </Text>
      </Box>
    )
  }
  return (
    <Box className="argus-backups">
    <style href="argus-backups" precedence="argus">{LIST_CSS}</style>
    <Table.ScrollContainer minWidth={0} type="native">
    <Table verticalSpacing="xs" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
      <Table.Thead><Table.Tr>
        <Table.Th>Backup</Table.Th><Table.Th>Type</Table.Th><Table.Th>State</Table.Th><Table.Th>Size</Table.Th><Table.Th>Where</Table.Th><Table.Th>Tested</Table.Th><Table.Th></Table.Th>
      </Table.Tr></Table.Thead>
      <Table.Tbody>
        {rows.map((b) => (
          <Table.Tr key={b.id} className="argus-backup">
            <Table.Td style={b.baseId ? { paddingLeft: 24 } : undefined}>
              <Group gap={4} wrap="nowrap">
                {b.baseId && <Text size={FS.meta} c="dimmed" aria-hidden>↳</Text>}
                <Text fw={600} size={FS.body}>{absTime(b.startedAt)}</Text>
                {b.pinned && <Tooltip label="Pinned: retention skips it" withArrow><IconPin size={12} /></Tooltip>}
              </Group>
              <Text size={FS.micro} c="dimmed" lineClamp={1}>{startedBy(b)}{b.reason ? ` · ${b.reason}` : ''}</Text>
              {b.error && <Text size={FS.micro} c="rose" lineClamp={2}>{b.error}</Text>}
              {b.note && <Text size={FS.micro} c={b.uploadedName ? 'dimmed' : 'amber'} lineClamp={2}>{b.note}</Text>}
            </Table.Td>
            <Table.Td>
              <Stack gap={2}>
                {b.uploadedName ? <Badge size="sm" variant="light" color="slate">Uploaded</Badge> : <KindBadge kind={kindOf(b)} />}
                {wholeServer(b) && <Text size={FS.micro} c="dimmed">whole server</Text>}
                <SelectionBadge s={b.selection} />
              </Stack>
            </Table.Td>
            <Table.Td><StateBadge state={b.state} /></Table.Td>
            <Table.Td data-none={b.state !== 'done' || undefined}><Text size={FS.meta} style={{ whiteSpace: 'nowrap' }}>{b.state === 'done' ? bytes(b.bytes) : '—'}</Text></Table.Td>
            <Table.Td className="argus-backup-where" data-none={b.state !== 'done' || undefined}>
              <Text size={FS.meta} c="dimmed">{b.state === 'done' ? whereIs(b, view.targets) : '—'}</Text>
              {b.state === 'done' && b.fileName && <Text size={FS.micro} c="dimmed" ff="monospace" lineClamp={1} title={b.fileName} style={{ overflowWrap: 'anywhere' }}>{b.fileName}</Text>}
              {b.state === 'done' && b.sentFrom === 'server' && <Text size={FS.micro} c="dimmed">sent straight from the server</Text>}
              {b.state === 'done' && b.sentFrom === 'control' && b.targetId && !b.note && <Text size={FS.micro} c="dimmed">sent through the control plane</Text>}
            </Table.Td>
            <Table.Td data-none={b.state !== 'done' || undefined}>
              <TestedCell b={b} test={latestTest.get(b.id)} verify={latestVerify.get(b.id)} good={view.lastGood?.backupId === b.id} onReport={onReport} />
            </Table.Td>
            <Table.Td>
              {b.state === 'done' && (
                <Group gap={4} justify="flex-end" wrap="nowrap" className="argus-backup-actions">
                  {canRestore && (
                    <Tooltip label={`Hash every copy against the checksum recorded at backup time, and read it to the end with ${readTool(database.engine)}. Nothing is restored.`}
                      withArrow multiline w={280}>
                      <Button size="compact-xs" variant="subtle" leftSection={<IconRosetteDiscountCheck size={12} />} className="argus-compact" aria-label="Verify"
                        disabled={Boolean(view.verifying)} loading={verify.isPending && verify.variables?.backupId === b.id}
                        onClick={() => void onVerify(b)}>
                        Verify
                      </Button>
                    </Tooltip>
                  )}
                  {canRestore && <Button size="compact-xs" variant="default" leftSection={<IconRestore size={12} />} onClick={() => onRestore(b)}>Restore</Button>}
                  {dba && (b.onControl || b.onServer) && (
                    <DownloadBackup database={database} b={b} />
                  )}
                  {dba && (
                    <Menu position="bottom-end" withinPortal>
                      <Menu.Target><ActionIcon variant="subtle" size="sm" aria-label="More"><IconDotsVertical size={14} /></ActionIcon></Menu.Target>
                      <Menu.Dropdown>
                        <Menu.Item leftSection={<IconFlask size={14} />} disabled={picking(b.selection) || Boolean(b.uploadedName) || Boolean(view.testing) || Boolean(view.running) || !database.tunnelConnected}
                          onClick={() => void onTest(b)}>
                          Test restore: restore a copy, check it, drop it
                        </Menu.Item>
                        <Menu.Item leftSection={b.pinned ? <IconPinnedOff size={14} /> : <IconPin size={14} />} onClick={() => void onPin(b)}>
                          {b.pinned ? 'Unpin' : 'Pin: keep it past retention'}
                        </Menu.Item>
                        <Menu.Item leftSection={<IconTrash size={14} />} color="rose" disabled={b.pinned} onClick={() => void onDelete(b)}>Delete</Menu.Item>
                      </Menu.Dropdown>
                    </Menu>
                  )}
                </Group>
              )}
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
    </Table.ScrollContainer>
    </Box>
  )
}

/* The backups list. Where the panel is too narrow for every action's words,
   Verify and Download drop theirs and keep the icon, its tooltip and its
   accessible name; Restore keeps its word. Narrower still, as on a laptop
   beside the section menu or on a phone, each backup stops being a row of
   seven columns and becomes a block: when and who on top, then its type,
   state, size, place and test, then its actions, so nothing runs off the
   right. Measured against the list's own width, not the window's. Rendered with the
   list, not in a stylesheet: app.tokens.css is on every page's weight budget,
   and a stylesheet of its own would be one more file the service worker
   precaches for everyone. React hoists it into the head once. */
const LIST_CSS = `
.argus-backups {
  container-type: inline-size;
}
.argus-backup-where {
  min-width: 120px;
}
@container (max-width: 1099px) {
  .argus-backup-actions .argus-compact .mantine-Button-label { display: none; }
  .argus-backup-actions .argus-compact .mantine-Button-section[data-position='left'] { margin-inline-end: 0; }
}
@container (max-width: 859px) {
  .argus-backups thead { display: none; }
  .argus-backups table,
  .argus-backups tbody { display: block; }
  .argus-backups tr.argus-backup {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    gap: 6px 16px;
    padding: 10px 12px;
    border-bottom: 1px solid var(--color-line);
  }
  .argus-backups tr.argus-backup:last-child { border-bottom: 0; }
  .argus-backups tr.argus-backup > td {
    display: block;
    padding: 0 !important;
    border: 0;
    min-width: 0;
  }
  .argus-backups tr.argus-backup > td:first-child { flex-basis: 100%; }
  .argus-backups tr.argus-backup > td.argus-backup-where { flex: 1 1 160px; }
  .argus-backups tr.argus-backup > td:last-child { flex-basis: 100%; }
  .argus-backups tr.argus-backup > td:last-child:empty,
  .argus-backups tr.argus-backup > td[data-none] { display: none; }
}
`

const KINDS: BackupKind[] = ['full', 'differential', 'incremental']

/** The base the next backup of kind builds on, as the control plane picks it. */
function baseFor(backups: DatabaseBackup[], kind: BackupKind): DatabaseBackup | undefined {
  const done = backups.filter((b) => b.state === 'done' && chained(b))
  return kind === 'differential' ? done.find((b) => kindOf(b) === 'full') : done[0]
}

/** About how long and how big the last backup of this kind was. */
function lastOf(backups: DatabaseBackup[], kind: BackupKind, format?: BackupFormat): string {
  const b = backups.find((x) => x.state === 'done' && kindOf(x) === kind && (!format || (x.format ?? 'logical') === format))
  if (!b) return 'no backup of this type yet'
  const s = b.finishedAt ? Math.max(1, Math.round((Date.parse(b.finishedAt) - Date.parse(b.startedAt)) / 60000)) : 0
  return `last one: ${s ? `about ${s} min · ` : ''}${bytes(b.bytes)}`
}

function StartModal({ database, opened, onClose, view }: { database: Database; opened: boolean; onClose: () => void; view?: BackupsView }) {
  const start = useStartBackup()
  const { data: cat } = useQuery({ ...backupCatalogQuery(database.id), enabled: opened })
  const [reason, setReason] = useState('')
  const [dest, setDest] = useState<BackupDestination | ''>('')
  const [target, setTarget] = useState<string | null>(null)
  const [kind, setKind] = useState<BackupKind>('full')
  const [server, setServer] = useState(false)
  const [sel, setSel] = useState<BackupSelection | null>(null)
  // null: the schedule's file name, untouched.
  const [name, setName] = useState<string | null>(null)
  const [guide, showGuide] = useDisclosure(false)
  const dflt = view?.schedule.destination ?? 'server'
  const tgt = target ?? firstTarget(view?.schedule.targetId, view)
  const ms = isMS(database)
  const backups = view?.backups ?? []
  const my = isMy(database)
  const chainFmt: BackupFormat = ms || my ? 'native' : 'physical'
  const physical = Boolean(cat?.catalog.physical)
  const logWhy = ms ? cat?.catalog.logWhy : undefined
  const simple = ms && cat?.catalog.recoveryModel === 'SIMPLE'
  const why = fullOnly(database) ? `${productOf(database)} takes full backups only in Argus, for now.` : cat ? (cat.catalog.physicalWhy ? `Not on this server: ${cat.catalog.physicalWhy}` : '') : 'Asking the server…'
  const offWhy = (k: BackupKind) => k === 'full' ? '' : !physical ? why : k === 'incremental' && logWhy ? `Not here: ${logWhy}` : ''
  const base = kind === 'full' ? undefined : baseFor(backups, kind)
  const format: BackupFormat = kind !== 'full' || server ? chainFmt : 'logical'
  const needsFull = ms ? 'Needs a full in SQL Server’s backup chain first; without one this run is a full.'
    : my ? 'Needs a full that kept its binary log position first; without one this run is a full.'
      : 'Needs a whole-server full first; without one this run is a full.'
  const selWhy = !isPG(database) ? '' : kind !== 'full' ? 'Differentials and incrementals copy the whole server. Pick a full to back up part of the database.'
    : format !== 'logical' ? 'A whole-server full holds everything. Choose This database below to pick.' : ''
  const picked = isPG(database) && !selWhy && selective(sel) ? sel : null
  const pickedNothing = isPG(database) && !selWhy && sel !== null && !picked
  const schedName = view?.schedule.namePattern ?? ''
  const fileName = name ?? schedName
  const leaves = (dest || dflt) !== 'server'
  const nameBad = leaves && namePatternError(fileName) !== null
  const emptied = picked && excluding(picked) ? picked.excludeData?.length ?? 0 : 0
  const label = emptied ? `Back up now, ${emptied === 1 ? '1 table' : `${emptied} tables`} without rows`
    : picked ? `Back up ${describeSelection(picked)} now` : kind === 'full' ? 'Back up everything now'
    : base ? `Back up changes since ${absTime((kind === 'differential' ? base : base).startedAt)}` : 'Back up everything now (nothing to build on yet)'
  const submit = async () => {
    try {
      await start.mutateAsync({ id: database.id, reason: reason.trim(), destination: (dest || dflt) as BackupDestination,
        kind, format, target: (dest || dflt) === 'server' ? '' : tgt, selection: picked,
        namePattern: leaves && fileName !== schedName ? fileName : undefined })
      notifyOk('Backing up', isCH(database) ? `BACKUP DATABASE is running on ${database.hostname}. The list shows its progress.`
        : isMo(database) ? `mongodump is running on ${database.hostname}. The list shows its progress.`
        : my ? `${kind === 'full' ? 'mysqldump' : 'mysqlbinlog'} is running on ${database.hostname}. The list shows its progress.`
        : ms ? `${kind === 'incremental' ? 'BACKUP LOG' : 'BACKUP DATABASE'} is running on ${database.hostname}. The list shows its progress.`
        : format === 'physical' ? `pg_basebackup is copying ${kind === 'full' ? 'the whole server' : 'what changed'} on ${database.hostname}. The list shows its progress.`
          : `pg_dump is running on ${database.hostname}. The list shows its progress.`)
      onClose(); setReason(''); setName(null)
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  const lastDone = backups.find((b) => b.state === 'done')
  const lastFull = backups.find((b) => b.state === 'done' && kindOf(b) === 'full')
  return (
    <Modal opened={opened} onClose={onClose} title={`Back up ${database.dbname} now`} centered size="xl">
      <BackupTypesGuide opened={guide} onClose={showGuide.close} />
      <Stack gap="sm">
        <>
            {lastDone && <Text size={FS.meta} c="dimmed">Last backup: {absTime(lastDone.startedAt)} ({kindOf(lastDone)}).{lastFull ? ` Last full backup: ${absTime(lastFull.startedAt)}.` : ''}</Text>}
            <Group justify="space-between"><Text size={FS.meta} fw={600}>What to back up</Text><GuideLink onOpen={showGuide.open} /></Group>
            <Radio.Group value={kind} onChange={(v) => setKind(v as BackupKind)}>
              <Group grow align="stretch" gap="xs">
                {KINDS.map((k) => {
                  const off = offWhy(k) !== ''
                  const kb = k === 'full' ? undefined : baseFor(backups, k)
                  return (
                    <Box key={k} p="sm" component="label" style={{
                      border: `1px solid ${kind === k ? 'var(--mantine-color-azure-5)' : 'var(--color-line)'}`, borderRadius: 8,
                      opacity: off ? .55 : 1, cursor: off ? 'not-allowed' : 'pointer', background: kind === k ? 'var(--mantine-color-azure-light)' : undefined,
                    }}>
                      <Group justify="space-between" wrap="nowrap" mb={4}>
                        <KindBadge kind={k} />
                        <Radio value={k} disabled={off} aria-label={KIND_PLAIN[k]} />
                      </Group>
                      <Text fw={600} size={FS.body}>{KIND_PLAIN[k]}</Text>
                      <Text size={FS.micro} c="dimmed" mb="xs">
                        {k === 'full' ? 'A complete copy. Restores on its own.'
                          : k === 'differential' ? (kb ? `Since ${absTime(kb.startedAt)}. A restore needs that full and this.` : needsFull)
                            : (kb ? `Since ${absTime(kb.startedAt)}. The smallest and fastest.` : needsFull)}
                      </Text>
                      <WeekPicture bars={EXAMPLE_WEEK[k]} height={22} />
                      <Text size={FS.micro} c="dimmed" mt={6}>{off ? offWhy(k) : lastOf(backups, k, k === 'full' ? (server ? chainFmt : 'logical') : undefined)}</Text>
                    </Box>
                  )
                })}
              </Group>
            </Radio.Group>
            <Alert color="azure" variant="light" icon={<IconInfoCircle size={14} />} p="xs">
              You never put backups together yourself. To restore, you pick the moment to go back to, and Argus reads every backup that moment needs.
            </Alert>
            {isPG(database) && <SelectionPicker databaseId={database.id} value={sel} onChange={setSel} disabledWhy={selWhy || undefined} open={opened} />}
          </>
        <Group align="flex-end" gap="md" grow>
          <TextInput label="Reason" placeholder="before the price import" value={reason} onChange={(e) => setReason(e.currentTarget.value)} maxLength={200}
            description="Optional; shown next to the backup and in the audit log." />
          <Box>
            <Text size={FS.micro} c="dimmed" mb={4}>Keep it</Text>
            <SegmentedControl value={dest || dflt} onChange={(v) => setDest(v as BackupDestination)}
              data={[{ label: 'On the server', value: 'server' }, { label: 'Off the server', value: 'control', disabled: !canLeave(view) }, { label: 'Both', value: 'both', disabled: !canLeave(view) }]} />
          </Box>
        </Group>
        {leaves && <TargetPicker value={tgt} onChange={setTarget} view={view} label="Off the server, kept in" />}
        {leaves && (
          <BackupNowFileName db={database} value={fileName} schedulePattern={schedName} kind={kind} partial={Boolean(picked)} onChange={setName}
            where={(view?.targets ?? []).find((t) => t.id === tgt)?.name ?? "the control plane's storage"} />
        )}
        <Box p="xs" style={{ border: '1px dashed var(--color-line)', borderRadius: 8 }}>
          <Text size={FS.micro} c="dimmed">Details: {details(database.engine, kind, format, database, cat?.catalog.compression)}</Text>
          {kind === 'full' && physical && (
            <SegmentedControl mt={6} size="xs" value={server ? 'server' : 'db'} onChange={(v) => setServer(v === 'server')}
              data={ms
                ? [{ label: 'Copy only', value: 'db' }, { label: 'In the backup chain (differentials and incrementals build on it)', value: 'server' }]
                : my ? [{ label: 'On its own', value: 'db' }, { label: 'With its binary log position (incrementals build on it)', value: 'server' }]
                : [{ label: 'This database', value: 'db' }, { label: 'Whole server (incrementals can build on it)', value: 'server' }]} />
          )}
          {format === 'physical' && cat && !cat.catalog.summarizeWal && (
            <Text size={FS.micro} c="amber" mt={6}>WAL summaries are off on {database.hostname}; this backup turns them on (summarize_wal = on, a reload, no restart), and the audit log records it.</Text>
          )}
          {kind === 'incremental' && simple && (
            <Text size={FS.micro} c="amber" mt={6}>{database.dbname} is in the SIMPLE recovery model, which keeps no log to back up. This run puts it in FULL (recorded in the audit log) and takes a full backup for the log backups to start from. From then on its log grows until each incremental backs it up.</Text>
          )}
        </Box>
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={() => void submit()} loading={start.isPending} disabled={pickedNothing || nameBad}>{label}</Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          <Text size={FS.micro} c="dimmed">One backup at a time on {database.hostname}</Text>
        </Group>
      </Stack>
    </Modal>
  )
}

/** What a backup of this kind and format is, in a line. */
function details(engine: string, kind: BackupKind, format: BackupFormat, database: Database, compression?: string): React.ReactNode {
  if (engine === 'clickhouse') return <>this database only (ClickHouse’s own BACKUP DATABASE, so inserts keep going) · zstd · encrypted, ClickHouse’s zip deleted. Restores into a new database with RESTORE DATABASE.</>
  if (engine === 'mongodb') return <>this database only (mongodump: collections, indexes, views and time series, not users) · zstd · encrypted. Writes keep going, and each collection is copied as it is when its turn comes. Restores into a new database with mongorestore.</>
  if (engine === 'mysql') {
    if (kind !== 'full') return <>the binary log since the {kind === 'differential' ? 'last full' : 'last backup'} (FLUSH BINARY LOGS, then mysqlbinlog copies the closed files) · zstd · encrypted. A restore loads the full, then replays only {database.dbname}’s changes, and can stop at any moment in between.</>
    return <>this database only (mysqldump --single-transaction, so writes keep going){format === 'native' ? ', with the binary log position it was taken at, for incrementals to start from' : ''} · zstd · encrypted. Restores with the mysql client, into a new database or over this one.</>
  }
  if (engine === 'mssql') {
    if (format !== 'native') return <>a copy-only BACKUP DATABASE, so the backups you already take are not affected · checked, encrypted, SQL Server’s file deleted. Sessions keep running.</>
    if (kind === 'incremental') return <>BACKUP LOG: what happened since the last backup. It truncates the log, so Argus takes log backups only when no other tool does · encrypted.</>
    if (kind === 'differential') return <>BACKUP DATABASE WITH DIFFERENTIAL: what changed since the last full in the chain · encrypted. A restore applies that full, then this.</>
    return <>an ordinary BACKUP DATABASE that differentials and log backups build on. If another tool takes differentials of {database.dbname}, they build on this full from now on · encrypted.</>
  }
  return format === 'physical'
    ? <>the whole Postgres server, every database on it (pg_basebackup{kind !== 'full' ? ' --incremental' : ''}) · zstd · encrypted. A restore rebuilds it beside the live server and copies out {database.dbname}.</>
    : <>this database only (pg_dump) · {compression ?? 'zstd'} · encrypted. Restores into any Postgres version.</>
}

/* ── Restore ────────────────────────────────────────────────────────────── */

export function suggestName(dbname: string, engine = 'postgres'): string {
  const d = new Date()
  const base = `${dbname}_${d.getFullYear()}_${String(d.getMonth() + 1).padStart(2, '0')}_${String(d.getDate()).padStart(2, '0')}`
  if (engine === 'mysql') return [...base.replace(/[./\\]/g, '_')].slice(0, 64).join('')
  if (engine === 'clickhouse') return [...base.replace(/[./\\`]/g, '_')].slice(0, 63).join('')
  if (engine === 'mongodb') return base.replace(/[/\\. "$*<>:|?]/g, '_').slice(0, 63)
  return engine === 'mssql' ? [...base].slice(0, 63).join('') : base.toLowerCase().replace(/[^a-z0-9_]/g, '_').slice(0, 63)
}

const NAME = /^[a-z_][a-z0-9_]{0,62}$/
const MS_SYSTEM = new Set(['master', 'model', 'msdb', 'tempdb'])

const MY_SYSTEM = new Set(['mysql', 'sys', 'information_schema', 'performance_schema'])

const CH_SYSTEM = new Set(['system', 'information_schema'])

const MO_SYSTEM = new Set(['admin', 'local', 'config'])

/** Whether name is one a restore may create: Postgres's plain names, SQL Server's, ClickHouse's and MongoDB's up to 63 characters (MongoDB's in bytes), MySQL's up to 64. */
export function restoreNameOk(name: string, engine: string): boolean {
  if (engine === 'mongodb') {
    return name.length > 0 && new TextEncoder().encode(name).length < 64 && !/[/\\. "$*<>:|?\u0000]/.test(name) && !MO_SYSTEM.has(name) && !name.startsWith('argus_test_')
  }
  if (engine === 'clickhouse') {
    return name.length > 0 && [...name].length <= 63 && name.trim() === name && !/[\u0000-\u001f\u007f./\\`]/.test(name) && !CH_SYSTEM.has(name.toLowerCase())
  }
  if (engine === 'mysql') {
    return name.length > 0 && [...name].length <= 64 && name.trimEnd() === name && !/[\u0000./\\]/.test(name) && !MY_SYSTEM.has(name.toLowerCase())
  }
  if (engine !== 'mssql') return NAME.test(name)
  return name.length > 0 && [...name].length <= 63 && name.trim() === name && !MS_SYSTEM.has(name.toLowerCase()) && !/[\u0000-\u001f\u007f]/.test(name) && !name.startsWith('argus_test_')
}

export function RestoreModal({ database, b, level, opened, onClose }: {
  database: Database; b: DatabaseBackup; level: DBLevel | ''; opened: boolean; onClose: () => void
}) {
  const restore = useRestoreBackup()
  const { data: cat } = useQuery({ ...backupCatalogQuery(database.id), enabled: opened })
  const { data: list } = useQuery({ ...databaseBackupsQuery(database.id), enabled: opened })
  const moments = (list?.backups ?? [b]).filter((x) => x.state === 'done')
  const [pickedId, setPicked] = useState(b.id)
  const picked = moments.find((x) => x.id === pickedId) ?? b
  const chain = chainOf(list?.backups ?? [b], picked)
  const gone = chain.parts.filter((p) => !p.onServer && !p.onControl)
  const broken = chain.missing || gone.length > 0
  const dba = level === 'dba'
  const [modeSet, setMode] = useState<'new' | 'replace'>('new')
  // A backup of part of the database restores into a new one only.
  const part = selective(picked.selection)
  // Onto another server, which is always into a new database.
  const [server, setServer] = useState<RestoreTarget | null>(null)
  const elsewhere = isPG(database) && isPgDump(database, picked) && (picked.onControl || database.tunnelConnected) ? server : null
  const host = elsewhere?.hostname ?? database.hostname
  const mode = part || elsewhere ? 'new' : modeSet
  const ms = isMS(database)
  const my = isMy(database)
  const ch = isCH(database)
  const mo = isMo(database)
  const [name, setName] = useState(() => suggestName(database.dbname, database.engine))
  const [confirm, setConfirm] = useState('')
  const [why, setWhy] = useState('')
  const taken = elsewhere?.dbname ?? database.dbname
  const nameOk = restoreNameOk(name, database.engine) && name !== taken
  const onServer = (t: RestoreTarget | null) => {
    // The database keeps its name on a server of its own, unless one was typed.
    const own = suggestName(database.dbname, database.engine)
    if (t && name === own && restoreNameOk(database.dbname, database.engine)) setName(database.dbname)
    if (!t && name === database.dbname) setName(own)
    setServer(t)
  }
  // SQL Server stops a log backup's restore at a moment inside it (STOPAT).
  const span = stopWindow(list?.backups ?? [b], picked)
  const [stopOn, setStopOn] = useState(false)
  const [at, setAt] = useState('')
  const stopping = !!span && stopOn
  const stop = span ? stopAtCheck(span, at) : null
  const canSubmit = !broken && (!stopping || !!stop?.ok) && (mode === 'new' ? nameOk : dba && confirm === database.dbname && why.trim().length >= 10)
  const stamp = new Date().toISOString().slice(0, 16).replace(/[-:]/g, '').replace('T', 'T')
  const submit = async () => {
    try {
      const r = await restore.mutateAsync({ id: database.id, backupId: picked.id, mode, newName: name, reason: why.trim(), confirm,
        stopAt: stopping ? stop?.iso : undefined, targetDatabaseId: elsewhere?.databaseId })
      if (mode === 'new') notifyOk('Restoring', `${name} is being created on ${host}. It is added to Argus with nobody assigned when it finishes.`)
      else notifyOk('Sent to approvers', `An approver has ${r.state === 'pending' ? '30 minutes to decide' : 'it'}. Nothing changes until they say yes.`)
      onClose()
    } catch (err) {
      notifyError('Not started', err)
    }
  }
  const compatible = cat && !elsewhere && !wholeServer(picked) ? cat.catalog.restoreVersion : null
  return (
    <Modal opened={opened} onClose={onClose} title={`Restore ${database.dbname}`} centered size="lg">
      <Stack gap="sm">
        <Text size={FS.meta}>Every backup is a moment you can go back to. Pick the moment; Argus reads every backup it needs.</Text>
        <Select label="1 · Go back to" value={picked.id} onChange={(v) => v && setPicked(v)} allowDeselect={false} searchable
          data={moments.map((x) => ({ value: x.id, label: `${absTime(x.startedAt)} · ${kindOf(x)}${x.reason ? ` · ${x.reason}` : ''}` }))} />
        <Text size={FS.micro} c="dimmed" mt={-6}>
          {bytes(picked.bytes)} · {startedBy(picked)}{picked.serverVersion ? ` · ${productOf(database)} ${picked.serverVersion}` : ''} · {picked.verified ? 'verified' : 'not verified'}
        </Text>
        {part && <Group gap={6}><SelectionBadge s={picked.selection} /><Text size={FS.micro} c="dimmed">Restores what it holds, with whatever it needs, and nothing else.</Text></Group>}
        {span && (
          <Box>
            <Switch size="xs" checked={stopOn} label={`Stop at an exact moment inside this ${my ? 'binary ' : ''}log backup`}
              onChange={(e) => { const on = e.currentTarget.checked; setStopOn(on); if (on && !at) setAt(toLocalInput(span.to)) }} />
            {stopOn && (
              <Stack gap={4} mt="xs" pl={28}>
                <TextInput type="datetime-local" step={1} label="Moment (your time)" size="xs" w={230} value={at} onChange={(e) => setAt(e.currentTarget.value)} />
                <Text size={FS.micro} c="dimmed">
                  {stop?.ok
                    ? my ? `mysqlbinlog replays the binary log up to this moment and stops (--stop-datetime, by the server's clock to the second); anything written after it is not in the restored database.`
                      : `SQL Server replays the log up to this moment and stops (STOPAT); anything written after it is not in the restored database.`
                    : stop?.why}
                </Text>
              </Stack>
            )}
          </Box>
        )}
        {(chain.parts.length > 1 || wholeServer(picked) || broken) && (
          <Box p="sm" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
            <Text size={FS.meta} fw={600} mb={6}>2 · Argus puts these together for you</Text>
            <WeekPicture bars={partsBars(chain.parts, chain.missing)} height={26} />
            <Text size={FS.meta} mt={6}>{restoreSentence(chain.parts, database.dbname)}</Text>
            {broken
              ? <Alert color="rose" variant="light" p="xs" mt={6} icon={<IconAlertTriangle size={14} />}>
                {chain.missing ? 'A backup this moment builds on has been deleted, so it cannot be restored. Pick another moment.'
                  : `The backup of ${absTime(gone[0]!.startedAt)} is no longer kept anywhere, so this moment cannot be restored. Pick another.`}
              </Alert>
              : <Text size={FS.micro} c="dimmed" mt={4}>
                Each of the {chain.parts.length} backup{chain.parts.length === 1 ? '' : 's'} is checked against its recorded hash before anything starts.
                {wholeServer(picked) ? ` On ${database.hostname} the server is rebuilt beside the live one (pg_combinebackup), started on a private socket, and ${database.dbname} is copied out of it; there must be room for the whole server under the postgres account's home.` : ''}
                {ms && chain.parts.length > 1 ? ` SQL Server restores the full, then each backup after it in order, one at a time; only the last brings the database online.` : ''}
                {my && chain.parts.length > 1 ? ` The full is loaded with the mysql client, then each binary log backup is replayed in order, ${database.dbname}’s changes only.` : ''}
              </Text>}
          </Box>
        )}
        <Text size={FS.meta} fw={600}>{chain.parts.length > 1 || wholeServer(picked) || broken ? '3' : '2'} · Restore it</Text>
        {isPG(database) && <RestoreServer database={database} b={picked} value={elsewhere} onChange={onServer} />}
        <Radio.Group value={mode} onChange={(v) => setMode(v as 'new' | 'replace')}>
          <Stack gap="xs">
            <Box p="sm" style={{ border: `1px solid ${mode === 'new' ? 'var(--mantine-color-azure-5)' : 'var(--color-line)'}`, borderRadius: 8 }}>
              <Radio value="new" label={<Text fw={600} size={FS.body}>Into a new database</Text>}
                description="Nothing that exists is touched. The new database is added to Argus with no one assigned until an admin says who." />
              <Group gap="xs" mt="xs" pl={28}>
                <Text size={FS.meta} c="dimmed">Name</Text>
                <TextInput value={name} onChange={(e) => setName(ms || my || ch || mo ? e.currentTarget.value : e.currentTarget.value.toLowerCase())} ff="monospace" w={260} disabled={mode !== 'new'}
                  error={mode === 'new' && !nameOk ? (name === taken ? 'that is the existing name' : ms ? 'up to 63 characters, not a system database' : my ? 'up to 64 characters, no . / or \\, not a system database' : ch ? 'up to 63 characters, no . / \\ or `, not a system database' : mo ? 'up to 63 bytes, no . / \\ space " $ * < > : | or ?, not admin, local or config' : 'lower-case letters, digits and _') : undefined} aria-label="New database name" />
              </Group>
            </Box>
            {elsewhere ? null : part ? (
              <Text size={FS.micro} c="dimmed">
                {excluding(picked.selection)
                  ? <>This backup holds {database.dbname} with {describeSelection(picked.selection).replace(/^everything, /, '')}, so it restores into a new database, never over {database.dbname}: a replace would empty those tables. Copy what you need across from the new database.</>
                  : <>This backup holds only {describeSelection(picked.selection)}, so it restores into a new database, never over {database.dbname}: a replace would drop everything it does not hold. Copy what you need across from the new database.</>}
              </Text>
            ) : ch ? (
              <Text size={FS.micro} c="dimmed">
                Replacing {database.dbname} is not offered for ClickHouse yet. Restore into a new database, check it, then point the application at it, or move tables across with EXCHANGE TABLES.
              </Text>
            ) : mo ? (
              <Text size={FS.micro} c="dimmed">
                Replacing {database.dbname} is not offered for MongoDB yet. Restore into a new database, check it, then point the application at it.
              </Text>
            ) : (
            <Box p="sm" style={{ border: `1px solid ${mode === 'replace' ? 'var(--mantine-color-azure-5)' : 'var(--color-line)'}`, borderRadius: 8, opacity: dba ? 1 : .6 }}>
              <Radio value="replace" disabled={!dba} label={<Group gap={6}><Text fw={600} size={FS.body}>Replace {database.dbname}</Text>{!dba && <Badge size="xs" variant="light" color="slate" leftSection={<IconLock size={10} />}>DBA</Badge>}</Group>}
                description={my
                  ? <>Every open session on {database.dbname} ends now. MySQL cannot rename a database, so the current one is <b>copied to {database.dbname}_before_restore_{stamp} and kept for 24 hours</b>, so a bad restore can be put back. The copy takes about as long as a backup and needs as much room again on {database.hostname}. Needs an approver.</>
                  : <>Every open session on {database.dbname} ends now. The current database is <b>renamed to {database.dbname}_before_restore_{stamp} and kept for 24 hours</b>, so a bad restore can be put back. Needs an approver.</>} />
              {mode === 'replace' && (
                <Stack gap="xs" mt="xs" pl={28}>
                  <TextInput label={<>Type <Code>{database.dbname}</Code> to confirm</>} value={confirm} onChange={(e) => setConfirm(e.currentTarget.value)} ff="monospace" w={260} />
                  <Textarea label="Why (approvers see this)" value={why} onChange={(e) => setWhy(e.currentTarget.value)} autosize minRows={2}
                    placeholder="Price import corrupted the catalog, going back to before the migration" />
                </Stack>
              )}
            </Box>
            )}
          </Stack>
        </Radio.Group>
        {compatible && (
          <Alert color="teal" variant="light" icon={<IconCheck size={14} />} p="xs">
            {ch
              ? <>ClickHouse {compatible} on {database.hostname} restores it with RESTORE DATABASE … AS, into the new database.</>
              : mo
              ? <>MongoDB {compatible} on {database.hostname} loads it into the new database with mongorestore, on the replica set’s primary.</>
              : my
              ? <>MySQL {compatible} on {database.hostname} loads it {mode === 'new' ? 'into the new database' : `into ${database.dbname}`} with the mysql client.</>
              : ms
              ? <>{compatible} on {database.hostname} restores it with RESTORE DATABASE, into new files beside the current ones.</>
              : <>pg_restore {compatible} on {database.hostname} can read this backup{picked.serverVersion ? ` (Postgres ${picked.serverVersion})` : ''}.</>}
          </Alert>
        )}
        {!elsewhere && !database.tunnelConnected && <Alert color={AGENT_LINK_COLOR[agentLinkOf(database)]} variant="light" p="xs">{agentDownSentence(database)}</Alert>}
        <Group justify="space-between">
          <Group gap="xs">
            <Button color={mode === 'replace' ? 'rose' : undefined} onClick={() => void submit()} loading={restore.isPending} disabled={!canSubmit || !(elsewhere ?? database).tunnelConnected}>
              {mode === 'new' ? 'Restore into a new database' : 'Ask an approver to restore'}
            </Button>
            <Button variant="default" onClick={onClose}>Cancel</Button>
          </Group>
          {mode === 'replace' && <Text size={FS.micro} c="dimmed"><AloneOr kind="requests" what="the restore">Approvers · 30 min to decide</AloneOr></Text>}
        </Group>
      </Stack>
    </Modal>
  )
}

/* ── Settings: the schedule ─────────────────────────────────────────────── */

export function BackupSettings({ db }: { db: Database }) {
  const { data } = useQuery(databaseBackupsQuery(db.id))
  const { data: cat, error: catError } = useQuery(backupCatalogQuery(db.id))
  const set = useSetBackupSchedule()
  const [form, setForm] = useState<BackupSchedule | null>(null)
  const saved = data?.schedule
  const s = form ?? saved
  if (!s || !data) return <Loader size="sm" />
  const patch = (p: Partial<BackupSchedule>) => setForm({ ...s, ...p })
  const dirty = JSON.stringify(pick(s)) !== JSON.stringify(pick(saved!))
  const last = data.backups.find((b) => b.state === 'done')
  const zone = scheduleZone(data.clock)
  const save = async () => {
    try {
      const input = pick(s)
      // What the picker shows is what is saved, whether or not it was touched.
      if (s.destination !== 'server') input.targetId = firstTarget(s.targetId, data)
      await set.mutateAsync({ id: db.id, ...input })
      setForm(null)
      notifyOk('Saved', s.enabled
        ? `${describeSchedule(s)}, keeping the last ${s.keepLast}${s.testEvery !== 'off' ? `; ${describeTests(s)}` : ''}.`
        : 'Nothing runs on its own. Backups on demand still work.')
    } catch (err) {
      notifyError('Not saved', err)
    }
  }
  return (
    <Group align="flex-start" gap="md" wrap="wrap">
      <Stack gap="md" style={{ flex: 1, minWidth: 320 }}>
        <SectionCard title="Schedule" action={<Switch checked={s.enabled} onChange={(e) => patch({ enabled: e.currentTarget.checked })} aria-label="Scheduled backups" />}>
          {!fullOnly(db) && <Group gap="xs" mb="sm">
              {PRESETS.map((p) => (
                <Button key={p.id} size="compact-sm" radius="xl" disabled={!s.enabled}
                  variant={presetOf(s) === p.id ? 'light' : 'default'} onClick={() => patch(p.apply(s))}
                  rightSection={p.hint ? <Text size={FS.micro} c="teal">{p.hint}</Text> : undefined}>
                  {p.label}
                </Button>
              ))}
              <Button size="compact-sm" radius="xl" variant={presetOf(s) === 'custom' ? 'light' : 'default'} disabled tabIndex={-1}>Custom</Button>
          </Group>}
          <Stack gap={0}>
            <RhythmRow zone={zone.short} kind="full" db={db} on={s.enabled} fixed
              r={{ every: s.every, hour: s.atHour, minute: s.atMinute, weekday: s.weekday }}
              onChange={(r) => patch({ every: r.every as BackupSchedule['every'], atHour: r.hour, atMinute: r.minute, weekday: r.weekday,
                ...(r.every === 'hourly' && s.testEvery === 'after' ? { testEvery: 'daily' as const } : {}) })}
              chains={chainsOn(s)} />
            {fullOnly(db) ? (
              <Text size={FS.micro} c="dimmed" py="xs" style={{ borderTop: '1px solid var(--color-line)' }}>
                {productOf(db)} takes full backups only in Argus, for now. Each one is a complete copy of {db.dbname} that restores on its own.
              </Text>
            ) : <>
              <RhythmRow zone={zone.short} kind="differential" db={db} on={s.enabled} chains={chainsOn(s)}
                r={{ every: s.diffEvery ?? 'off', hour: s.diffHour ?? s.atHour, minute: s.diffMinute ?? s.atMinute, weekday: s.diffWeekday ?? 0 }}
                onChange={(r) => patch({ diffEvery: r.every, diffHour: r.hour, diffMinute: r.minute, diffWeekday: r.weekday })} />
              <RhythmRow zone={zone.short} kind="incremental" db={db} on={s.enabled} chains={chainsOn(s)}
                r={{ every: s.incrEvery ?? 'off', hour: s.incrHour ?? s.atHour, minute: s.incrMinute ?? s.atMinute, weekday: s.incrWeekday ?? 0 }}
                onChange={(r) => patch({ incrEvery: r.every, incrHour: r.hour, incrMinute: r.minute, incrWeekday: r.weekday })} />
            </>}
          </Stack>
          {chainsOn(s) && !fullOnly(db) && cat && !cat.catalog.physical && (
            <Alert color="amber" variant="light" p="xs" mt="sm" icon={<IconAlertTriangle size={14} />}>
              {isMy(db)
                ? <>Differentials and incrementals copy the binary log, which this server cannot give: {cat.catalog.physicalWhy}. Until it can, every run is a full backup of {db.dbname}, and says why.</>
                : <>Differentials and incrementals need whole-server backups, which this server cannot take: {cat.catalog.physicalWhy}. Until it can, every run is a full backup of {db.dbname}, and says why.</>}
            </Alert>
          )}
          {isPG(db) && chainsOn(s) && cat?.catalog.physical && !cat.catalog.summarizeWal && (
            <Alert color="amber" variant="light" p="xs" mt="sm" icon={<IconAlertTriangle size={14} />}>
              The first run turns WAL summaries on (summarize_wal = on): a reload, no restart, recorded in the audit log. Incrementals need them.
            </Alert>
          )}
          {isMS(db) && (s.incrEvery ?? 'off') !== 'off' && cat?.catalog.recoveryModel === 'SIMPLE' && (
            <Alert color="amber" variant="light" p="xs" mt="sm" icon={<IconAlertTriangle size={14} />}>
              {db.dbname} is in the SIMPLE recovery model, which keeps no log to back up. The first run puts it in FULL, recorded in the audit log, and takes a full backup for the log backups to start from. From then on its log grows until each incremental backs it up, so keep incrementals on.
            </Alert>
          )}
          {isMS(db) && (s.incrEvery ?? 'off') !== 'off' && cat?.catalog.logWhy && (
            <Alert color="amber" variant="light" p="xs" mt="sm" icon={<IconAlertTriangle size={14} />}>
              Incrementals would not run here: {cat.catalog.logWhy}. Until that stops, each incremental run is a full backup and says why. Differentials are not affected.
            </Alert>
          )}
          {isMS(db) && chainsOn(s) && (
            <Text size={FS.micro} c="dimmed" mt="sm">
              With differentials or incrementals on, the full is an ordinary SQL Server full backup (not copy-only), so differentials anyone takes of {db.dbname} build on it.
            </Text>
          )}
          <Text size={FS.micro} c="dimmed" mt="sm">
            Times are in the Argus control plane's time zone, {zone.long}{zone.browserDiffers ? ', not your browser\'s' : ', the same as your browser\'s'}. {s.enabled && saved?.nextRunAt && !dirty ? `Next full ${absTime(saved.nextRunAt)}, in your time. ` : ''}
            {chainsOn(s) ? `When two fall at the same time the full runs. If a chain is broken (a backup was deleted, ${isMS(db) ? 'or another tool took a full or log backup' : isMy(db) ? 'or the server purged binary log files not yet copied' : 'or WAL summaries have a gap'}) the next run is a full and says why. ` : ''}
            A run missed while the agent is offline happens when it is back, if less than 6 hours late; three misses in a row are flagged on the list.
          </Text>
        </SectionCard>
        {isPG(db) && (
          <SectionCard title="What">
            <SelectionPicker databaseId={db.id} value={s.selection ?? null} onChange={(v) => patch({ selection: v })}
              disabledWhy={chainsOn(s) ? 'Differentials and incrementals copy the whole server. Turn them off to back up only part of the database.' : undefined}
              pickWhy={s.testEvery !== 'off'
                ? (picking(s.selection)
                  ? 'Test restores cannot check a backup of only what you pick. Turn them off, or exclude tables instead.'
                  : 'Test restores check the whole database, or everything but the tables you exclude. Turn them off to back up only what you pick.')
                : undefined} />
          </SectionCard>
        )}
        <TestRestoreSettings s={s} saved={saved!} dirty={dirty} db={db} patch={patch} checksRun={data.checksRun ?? isPG(db)} zone={zone.short} />
        <SectionCard title="Keep">
          <Group align="flex-end" gap="md">
            <NumberInput label="The last" value={s.keepLast} onChange={(v) => patch({ keepLast: Number(v) || 1 })} min={1} max={1000} w={120}
              suffix={chainsOn(s) ? ' fulls' : ' runs'} description={chainsOn(s) ? 'and everything that builds on them' : undefined} />
            <NumberInput label="And anything newer than" value={s.keepDays} onChange={(v) => patch({ keepDays: Number(v) || 0 })} min={0} max={3650} w={150} suffix=" days"
              description="0 keeps by count only" />
          </Group>
          <Text size={FS.micro} c="dimmed" mt="sm">
            {chainsOn(s)
              ? 'A full is never deleted while a backup you keep still needs it: whole chains go together, oldest first, each deletion audited. Pinning any backup keeps its chain. Manual backups count.'
              : 'Older backups are deleted after each successful run, each deletion audited. Pinned backups are never deleted. Manual backups count.'}
          </Text>
        </SectionCard>
        <SectionCard title="Where">
          <Radio.Group value={s.destination} onChange={(v) => patch({ destination: v as BackupDestination })}>
            <Stack gap="xs">
              <Radio value="server" label="On the server" description={`${cat?.catalog.dir ?? 'the agent’s backup directory'} on ${db.hostname}, root only. Fastest to restore; lost with the server.`} />
              <Radio value="control" label="Off the server" disabled={!canLeave(data)}
                description={canLeave(data) ? 'Streamed to the control plane\'s storage or a backup destination below. Survives the server; a restore streams it back.' : 'The control plane has no storage for backups and there is no backup destination: add an S3 bucket or SMB share in Settings first.'} />
              <Radio value="both" label="Both" disabled={!canLeave(data)} description="Written on the server first, then uploaded. The usual production choice." />
            </Stack>
          </Radio.Group>
          {s.destination !== 'server' && (
            <Box mt="sm">
              <TargetPicker value={firstTarget(s.targetId, data)} onChange={(v) => patch({ targetId: v })} view={data} />
            </Box>
          )}
          {s.destination !== 'server' && (
            <Box mt="md">
              <FileNameField s={s} db={db} partial={selective(s.selection)} onChange={(v) => patch({ namePattern: v })}
                where={(data.targets ?? []).find((t) => t.id === firstTarget(s.targetId, data))?.name ?? "the control plane's storage"} />
            </Box>
          )}
        </SectionCard>
        <Group>
          <Button onClick={() => void save()} disabled={!dirty || (s.selection != null && !selective(s.selection)) || (s.destination !== 'server' && namePatternError(s.namePattern ?? '') !== null)} loading={set.isPending}>Save</Button>
          <Button variant="default" onClick={() => setForm(null)} disabled={!dirty}>Discard</Button>
        </Group>
      </Stack>
      <Stack gap="md" w={{ base: '100%', md: 320 }}>
        <SectionCard title="Encryption">
          <Text size={FS.meta} c="dimmed">
            Every backup is encrypted on the server before it is written, to this organization's backup key. The server and the storage hold only
            ciphertext; the key is derived from the control plane's secret and is nowhere else.
          </Text>
          {cat?.keyId && <Text size={FS.micro} ff="monospace" mt="xs">key {cat.keyId} · XChaCha20-Poly1305</Text>}
          <Text size={FS.micro} c="dimmed" mt="xs">To open a backup without Argus: <Code>argus-verify --secret … file.argusdump</Code>. See docs/lockout.md.</Text>
        </SectionCard>
        <SectionCard title={`On ${db.hostname}`}>
          {catError && <Text size={FS.meta} c="rose">{(catError as Error).message}</Text>}
          {cat && (
            <Table verticalSpacing={2} fz={FS.meta}>
              <Table.Tbody>
                {isCH(db)
                  ? <>
                    <Table.Tr><Table.Td c="dimmed">Backup</Table.Td><Table.Td ff="monospace">{cat.catalog.dumpVersion} · {cat.catalog.compression}</Table.Td></Table.Tr>
                    <Table.Tr><Table.Td c="dimmed">ClickHouse</Table.Td><Table.Td ff="monospace">{cat.catalog.serverVersion}</Table.Td></Table.Tr>
                  </>
                  : isMo(db)
                  ? <>
                    <Table.Tr><Table.Td c="dimmed">mongodump</Table.Td><Table.Td ff="monospace">{cat.catalog.dumpVersion} · {cat.catalog.compression}</Table.Td></Table.Tr>
                    <Table.Tr><Table.Td c="dimmed">MongoDB</Table.Td><Table.Td ff="monospace">{cat.catalog.serverVersion}</Table.Td></Table.Tr>
                  </>
                  : isMy(db)
                  ? <>
                    <Table.Tr><Table.Td c="dimmed">mysqldump</Table.Td><Table.Td ff="monospace">{cat.catalog.dumpVersion} · {cat.catalog.compression}</Table.Td></Table.Tr>
                    <Table.Tr><Table.Td c="dimmed">MySQL</Table.Td><Table.Td ff="monospace">{cat.catalog.serverVersion}</Table.Td></Table.Tr>
                    <Table.Tr><Table.Td c="dimmed">Binary log</Table.Td><Table.Td>{cat.catalog.physical ? 'on, ROW: incrementals and restores to a moment work' : cat.catalog.physicalWhy}</Table.Td></Table.Tr>
                  </>
                  : isMS(db)
                  ? <Table.Tr><Table.Td c="dimmed">SQL Server</Table.Td><Table.Td ff="monospace">{cat.catalog.serverVersion} · {cat.catalog.compression === 'none' ? 'no compression' : 'compressed'}</Table.Td></Table.Tr>
                  : <>
                    <Table.Tr><Table.Td c="dimmed">pg_dump</Table.Td><Table.Td ff="monospace">{cat.catalog.dumpVersion} · {cat.catalog.compression}</Table.Td></Table.Tr>
                    <Table.Tr><Table.Td c="dimmed">Postgres</Table.Td><Table.Td ff="monospace">{cat.catalog.serverVersion}</Table.Td></Table.Tr>
                  </>}
                <Table.Tr><Table.Td c="dimmed">Free space</Table.Td><Table.Td ff="monospace">{bytes(cat.catalog.freeBytes)} under {cat.catalog.dir}</Table.Td></Table.Tr>
                {last && <Table.Tr><Table.Td c="dimmed">Last backup</Table.Td><Table.Td ff="monospace">{bytes(last.bytes)}{last.finishedAt ? ` · ${Math.round((Date.parse(last.finishedAt) - Date.parse(last.startedAt)) / 1000)} s` : ''}</Table.Td></Table.Tr>}
                <Table.Tr><Table.Td c="dimmed">Runs as</Table.Td><Table.Td ff="monospace">{isMS(db) ? `the login in ${db.configPath || '/etc/argus/mssql.conf'}` : isCH(db) ? `the user in ${db.configPath || '/etc/argus/clickhouse.conf'}, or default` : isMo(db) ? `the administrator in ${db.configPath || '/etc/argus/mongodb.conf'}` : isMy(db) ? (db.configPath ? `the account in ${db.configPath}` : 'root · socket auth') : `${db.adminUser} · peer auth`}</Table.Td></Table.Tr>
              </Table.Tbody>
            </Table>
          )}
          {!cat && !catError && <Loader size="xs" />}
          <Text size={FS.micro} c="dimmed" mt="xs">A dump refuses to start with less free space than the last size plus 20 %.</Text>
        </SectionCard>
      </Stack>
    </Group>
  )
}

function pick(s: BackupSchedule) {
  return {
    enabled: s.enabled, every: s.every, atHour: s.atHour, atMinute: s.atMinute, weekday: s.weekday, destination: s.destination,
    targetId: s.destination === 'server' ? '' : (s.targetId ?? ''), keepLast: s.keepLast, keepDays: s.keepDays,
    testEvery: s.testEvery, testHour: s.testHour, testMinute: s.testMinute, testWeekday: s.testWeekday,
    testChecks: (s.testChecks ?? []).map((c) => ({ name: c.name, sql: c.sql })),
    verifyAll: s.verifyAll ?? true, integrity: s.integrity ?? false,
    diffEvery: s.diffEvery ?? 'off', diffHour: s.diffHour ?? 2, diffMinute: s.diffMinute ?? 0, diffWeekday: s.diffWeekday ?? 0,
    incrEvery: s.incrEvery ?? 'off', incrHour: s.incrHour ?? 2, incrMinute: s.incrMinute ?? 0, incrWeekday: s.incrWeekday ?? 0,
    selection: selective(s.selection) ? s.selection : null,
    namePattern: s.namePattern ?? '',
  }
}

/* ── Settings: one row per backup type ──────────────────────────────────── */

const chainsOn = (s: BackupSchedule) => (s.diffEvery ?? 'off') !== 'off' || (s.incrEvery ?? 'off') !== 'off'

interface Rhythm { every: BackupRhythm; hour: number; minute: number; weekday: number }

const PRESETS: { id: string; label: string; hint?: string; apply: (s: BackupSchedule) => Partial<BackupSchedule> }[] = [
  { id: 'daily-full', label: 'Full every day', apply: () => ({ every: 'daily', diffEvery: 'off', incrEvery: 'off' }) },
  { id: 'weekly-incr', label: 'Weekly full, daily incremental', hint: 'for big databases',
    apply: (s) => ({ every: 'weekly', diffEvery: 'off', incrEvery: 'daily', incrHour: s.atHour, incrMinute: s.atMinute }) },
  { id: 'weekly-diff', label: 'Weekly full, daily differential',
    apply: (s) => ({ every: 'weekly', incrEvery: 'off', diffEvery: 'daily', diffHour: s.atHour, diffMinute: s.atMinute }) },
]

/** Which preset the schedule is, or custom. */
export function presetOf(s: BackupSchedule): string {
  const d = s.diffEvery ?? 'off', i = s.incrEvery ?? 'off'
  if (s.every === 'daily' && d === 'off' && i === 'off') return 'daily-full'
  if (s.every === 'weekly' && d === 'off' && i === 'daily') return 'weekly-incr'
  if (s.every === 'weekly' && d === 'daily' && i === 'off') return 'weekly-diff'
  return 'custom'
}

function describeRhythm(r: Rhythm): string {
  const at = `${String(r.hour).padStart(2, '0')}:${String(r.minute).padStart(2, '0')}`
  switch (r.every) {
    case 'off': return 'Off'
    case 'hourly': return `Every hour at :${String(r.minute).padStart(2, '0')}`
    case 'weekly': return `Every ${DAYS[r.weekday]} at ${at}`
  }
  return `Every day at ${at}`
}

const ROW_WHAT: Record<BackupKind, (chains: boolean, engine: string) => string> = {
  full: (chains, engine) => engine === 'mysql' ? (chains ? 'This database (mysqldump), with its binary log position. Starts a new chain.' : 'This database (mysqldump). Writes keep going while it runs.')
    : engine === 'clickhouse' ? 'This database (BACKUP DATABASE). Inserts keep going while it runs.'
    : engine === 'mongodb' ? 'This database (mongodump). Writes keep going while it runs.'
    : engine === 'mssql'
    ? (chains ? 'BACKUP DATABASE. Starts a new chain.' : 'A copy-only BACKUP DATABASE. Backups you already take are not affected.')
    : (chains ? 'Whole server. Starts a new chain.' : 'This database (pg_dump). Restores into any Postgres version.'),
  differential: () => 'Changes since the last full.',
  incremental: (_, engine) => engine === 'mssql' ? 'A log backup: changes since the last backup. Skipped when a full or differential runs.'
    : engine === 'mysql' ? 'The binary log since the last backup. Skipped when a full or differential runs.'
    : 'Changes since the last backup. Skipped when a full or differential runs.',
}

/** "UTC+7", "UTC−3:30" or "UTC". */
function offsetText(seconds: number): string {
  if (!seconds) return 'UTC'
  const m = Math.abs(seconds) / 60
  return `UTC${seconds < 0 ? '−' : '+'}${Math.floor(m / 60)}${m % 60 ? `:${String(m % 60).padStart(2, '0')}` : ''}`
}

/**
 * The zone a schedule's times are in, the control plane's: short beside a
 * time field ("UTC", "UTC+7"), long in a sentence ("Asia/Jakarta, UTC+7").
 * An older control plane does not say, so it is only named.
 */
function scheduleZone(clock?: BackupsView['clock']): { short: string; long: string; browserDiffers: boolean } {
  const browser = -new Date().getTimezoneOffset() * 60
  if (!clock) return { short: 'server time', long: 'the control plane\'s time zone', browserDiffers: true }
  const off = offsetText(clock.offsetS)
  const long = !clock.zone || clock.zone === off || clock.zone === 'UTC' ? off : `${clock.zone}, ${off}`
  return { short: off, long, browserDiffers: browser !== clock.offsetS }
}

function RhythmRow({ kind, r, onChange, on, fixed, chains, db, zone }: {
  kind: BackupKind; r: Rhythm; onChange: (r: Rhythm) => void; on: boolean; fixed?: boolean; chains: boolean; db: Database; zone: string
}) {
  const active = fixed || r.every !== 'off'
  const at = `${String(r.hour).padStart(2, '0')}:${String(r.minute).padStart(2, '0')}`
  return (
    <Group gap="md" py="xs" wrap="wrap" align="center" style={{ borderTop: kind === 'full' ? undefined : '1px solid var(--color-line)' }}>
      {(fixed
        ? <Box w={36} />
        : <Switch checked={active} disabled={!on} aria-label={`${kind} backups`}
          onChange={(e) => onChange({ ...r, every: e.currentTarget.checked ? 'daily' : 'off' })} />)}
      <Box w={100}><KindBadge kind={kind} /></Box>
      <Box style={{ flex: 1, minWidth: 180 }}>
        <Text size={FS.body} fw={active ? 600 : 400} c={active ? undefined : 'dimmed'}>{describeRhythm({ ...r, every: active ? r.every : 'off' })}</Text>
        <Text size={FS.micro} c="dimmed">{ROW_WHAT[kind](chains, db.engine)}</Text>
      </Box>
      {active && (
        <Group gap="xs" align="flex-end" wrap="wrap">
          <SegmentedControl size="xs" value={r.every} disabled={!on} onChange={(v) => onChange({ ...r, every: v as BackupRhythm })}
            data={[{ label: 'hour', value: 'hourly' }, { label: 'day', value: 'daily' }, { label: 'week', value: 'weekly' }]} />
          {r.every === 'weekly' && (
            <SegmentedControl size="xs" value={String(r.weekday)} disabled={!on} onChange={(v) => onChange({ ...r, weekday: Number(v) })}
              data={['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'].map((d, i) => ({ label: d, value: String(i) }))} />
          )}
          <TextInput size="xs" w={80} ff="monospace" disabled={!on} aria-label={`${kind} time`}
            value={r.every === 'hourly' ? String(r.minute).padStart(2, '0') : at}
            onChange={(e) => {
              const v = e.currentTarget.value
              if (r.every === 'hourly') { const m = Number(v); if (Number.isInteger(m) && m >= 0 && m < 60) onChange({ ...r, minute: m }); return }
              const m = /^(\d{1,2}):(\d{2})$/.exec(v)
              if (m && Number(m[1]) < 24 && Number(m[2]) < 60) onChange({ ...r, hour: Number(m[1]), minute: Number(m[2]) })
            }} />
          {r.every !== 'hourly' && <Text size={FS.micro} c="dimmed" ff="monospace" style={{ alignSelf: 'center' }}>{zone}</Text>}
        </Group>
      )}
    </Group>
  )
}

const MAX_CHECKS = 20

/** When to test-restore, and the admin's own checks on the restored copy. */
function TestRestoreSettings({ s, saved, dirty, db, patch, checksRun, zone }: {
  s: BackupSchedule; saved: BackupSchedule; dirty: boolean; db: Database; patch: (p: Partial<BackupSchedule>) => void; checksRun: boolean
  zone: string
}) {
  const tryChecks = useTryBackupChecks()
  const [tried, setTried] = useState<CheckResult[] | null>(null)
  const checks = s.testChecks ?? []
  const setChecks = (c: TestCheck[]) => { setTried(null); patch({ testChecks: c }) }
  const off = s.testEvery === 'off'
  // A backup of only what was picked cannot be tested; one that leaves
  // tables out is tested on what it holds.
  const picked = picking(s.selection)
  const at = `${String(s.testHour).padStart(2, '0')}:${String(s.testMinute).padStart(2, '0')}`
  const onTry = async () => {
    try {
      const r = await tryChecks.mutateAsync({ id: db.id, checks: checks.filter((c) => c.sql.trim()) })
      setTried(r.checks)
    } catch (err) {
      notifyError('Checks not run', err)
    }
  }
  return (
    <SectionCard title="Test restores">
      <Text size={FS.meta} c="dimmed" mb="sm">
        Restores a backup into a throwaway database on {db.hostname}, counts every table against what the backup holds and the live database,
        runs {checkerOf(db.engine)} on the copy{checksRun ? ' and your checks below' : ''}, times it, and drops it. Runs at low priority, one at a
        time, and only if the server has room. A failure alerts admins.
      </Text>
      <Group align="flex-end" gap="md">
        <Box>
          <Text size={FS.micro} c="dimmed" mb={4}>Test</Text>
          <SegmentedControl value={s.testEvery} onChange={(v) => patch({ testEvery: v as BackupSchedule['testEvery'] })}
            data={[
              { label: 'off', value: 'off' },
              { label: 'after every backup', value: 'after', disabled: s.every === 'hourly' || (picked && off) },
              { label: 'daily', value: 'daily', disabled: picked && off },
              { label: 'weekly', value: 'weekly', disabled: picked && off },
            ]} />
        </Box>
        {s.testEvery === 'weekly' && (
          <Box>
            <Text size={FS.micro} c="dimmed" mb={4}>On</Text>
            <SegmentedControl value={String(s.testWeekday)} onChange={(v) => patch({ testWeekday: Number(v) })}
              data={['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'].map((d, i) => ({ label: d, value: String(i) }))} />
          </Box>
        )}
        {(s.testEvery === 'daily' || s.testEvery === 'weekly') && (
          <TextInput key={`${s.testEvery}-${saved.testHour}-${saved.testMinute}`} label={`At (${zone})`} w={190} ff="monospace" defaultValue={at}
            onChange={(e) => {
              const m = /^(\d{1,2}):(\d{2})$/.exec(e.currentTarget.value)
              if (m && Number(m[1]) < 24 && Number(m[2]) < 60) patch({ testHour: Number(m[1]), testMinute: Number(m[2]) })
            }} />
        )}
      </Group>
      <Text size={FS.micro} c="dimmed" mt="sm">
        {picked && off && 'Test restores cannot check a backup of only what you pick; exclude tables instead to test it. '}
        {!off && excluding(s.selection) && 'Tables the backup leaves out, or keeps without rows, are left out of the checks too. '}
        {s.every === 'hourly' && 'After every backup is not offered with hourly backups; test daily or weekly instead. '}
        {s.testEvery === 'after' && 'The newest backup is tested a minute after each scheduled run. '}
        {!off && !dirty && saved.testNextAt ? `Next test ${absTime(saved.testNextAt)}, in your time. ` : ''}
        {!off && 'The newest backup not tested yet is the one tested. If none passes for twice the interval and a day more, admins are alerted.'}
        {off && `Off: backups are only checked as readable by ${readTool(db.engine)}, which does not prove they restore.`}
      </Text>

      <Stack gap="xs" mt="md">
        <Switch size="sm" disabled={off} checked={s.verifyAll ?? true} onChange={(e) => patch({ verifyAll: e.currentTarget.checked })}
          label="Verify every kept backup with each scheduled test"
          description={`Hashes each copy against the checksum recorded when it was taken, wherever it is kept, and reads it with ${readTool(db.engine)}. A backup whose copy changed or cannot be read is flagged and admins are alerted.`} />
        <Switch size="sm" disabled={off} checked={s.integrity ?? false} onChange={(e) => patch({ integrity: e.currentTarget.checked })}
          label={`Check the live database for corruption with ${checkerOf(db.engine)}`}
          description={db.engine === 'mssql'
            ? 'DBCC CHECKDB reads every page. It is heavy on a large database, so it runs with the scheduled test, never more often.'
            : 'Reads every table and index and changes nothing. Runs at low priority with the scheduled test.'} />
      </Stack>

      {checksRun && <Box mt="md">
        <Group justify="space-between" mb={4}>
          <Text size={FS.micro} c="dimmed">Your checks · each one SELECT, run read only on the restored copy; true or a non-zero number passes</Text>
        </Group>
        <Stack gap="xs">
          {checks.map((c, i) => {
            const r = tried?.find((x) => x.name === c.name)
            return (
              <Box key={i} p="xs" style={{ border: '1px solid var(--color-line)', borderRadius: 6 }}>
                <Group gap="xs" wrap="nowrap" align="flex-start">
                  <Stack gap={6} style={{ flex: 1, minWidth: 0 }}>
                    <TextInput size="xs" placeholder="Orders this year" value={c.name} maxLength={80} aria-label="Check name"
                      onChange={(e) => setChecks(checks.map((x, j) => (j === i ? { ...x, name: e.currentTarget.value } : x)))} />
                    <Textarea size="xs" ff="monospace" autosize minRows={1} maxLength={2000} aria-label="Check SQL"
                      placeholder="SELECT count(*) > 0 FROM orders" value={c.sql}
                      onChange={(e) => setChecks(checks.map((x, j) => (j === i ? { ...x, sql: e.currentTarget.value } : x)))} />
                    {r && (
                      <Group gap={4} wrap="nowrap">
                        {r.ok ? <IconCheck size={12} style={{ color: 'var(--mantine-color-teal-6)' }} /> : <IconX size={12} style={{ color: 'var(--mantine-color-rose-6)' }} />}
                        <Text size={FS.micro} c={r.ok ? 'teal' : 'rose'} ff="monospace" lineClamp={2}>
                          {r.error ? r.error : `${r.value ?? ''} on the live database now`}
                        </Text>
                      </Group>
                    )}
                  </Stack>
                  <ActionIcon variant="subtle" color="slate" aria-label="Remove check" onClick={() => setChecks(checks.filter((_, j) => j !== i))}>
                    <IconTrash size={14} />
                  </ActionIcon>
                </Group>
              </Box>
            )
          })}
        </Stack>
        <Group gap="xs" mt="xs">
          <Button size="compact-xs" variant="default" leftSection={<IconPlus size={12} />} disabled={checks.length >= MAX_CHECKS}
            onClick={() => setChecks([...checks, { name: '', sql: '' }])}>
            Add a check
          </Button>
          {checks.length > 0 && (
            <Button size="compact-xs" variant="subtle" onClick={() => void onTry()} loading={tryChecks.isPending}
              disabled={!db.tunnelConnected || checks.some((c) => !c.name.trim() || !c.sql.trim())}>
              Try them on the live database
            </Button>
          )}
          <Text size={FS.micro} c="dimmed">Trying is read only and audited.</Text>
        </Group>
      </Box>}
    </SectionCard>
  )
}

/** The databases list's column. */
export function LastBackupCell({ b }: { b?: DatabaseBackup }) {
  if (!b) return <Text size={FS.meta} c="dimmed">never</Text>
  if (b.state === 'running') return <Text size={FS.meta} c="azure">running</Text>
  if (b.state === 'failed') return <Tooltip label={b.error} withArrow multiline w={320}><Text size={FS.meta} c="rose">failed {relTime(b.startedAt)}</Text></Tooltip>
  return <Text size={FS.meta} c="dimmed">{relTime(b.startedAt)}{b.bytes ? ` · ${bytes(b.bytes)}` : ''}</Text>
}
