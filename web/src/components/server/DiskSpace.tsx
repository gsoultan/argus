import { useMemo, useState } from 'react'
import {
  Alert, Anchor, Badge, Box, Button, Card, Checkbox, Group, Loader, Progress, Select, SimpleGrid, Skeleton, Stack, Table, Text,
  UnstyledButton,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconChevronRight, IconFile, IconFolder, IconRefresh } from '@tabler/icons-react'
import { absTime, inSentence, relTime } from '~/components/primitives'
import { bytes } from '~/components/server/SystemCard'
import { ActiveDeletion, DeleteDialog, RecentDeletions } from '~/components/server/DiskSpaceDelete'
import { assetLogsQuery } from '~/lib/logQueries'
import { isConfigured } from '~/lib/live'
import { run as notifyRun } from '~/lib/notify'
import {
  baseName, childrenOf, deletable, dirGrowth, fullestFirst, growth, kindAdvice, MAX_SPACE_DELETE, mountOf, restOf,
  spaceRunFinished, trail,
  type DiskSpaceView, type SpaceBefore, type SpaceDir, type SpaceFile, type SpaceFS, type SpaceKind,
} from '~/lib/spaceApi'
import { assetDiskSpaceQuery, useScanDiskSpace } from '~/lib/spaceQueries'
import { FS, INK, SP } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * The Disks tab's "What uses space": the folders that hold a filesystem's
 * space, a level at a time, what grew since about a week ago, its largest
 * files with what to do about each, and space deleted files still hold.
 *
 * The agent walks each filesystem as `du -x` does, once a day or when asked,
 * and reads names, sizes and dates only. An admin can tick largest files of
 * a kind deleted by hand and delete them after a review (DiskSpaceDelete);
 * logs have their own cleanup in the Logs tab, and the advice under each
 * other file says where to go.
 */
export function DiskSpace({ asset, canEdit, onLogs }: { asset: Asset; canEdit: boolean; onLogs?: () => void }) {
  const { data: v, isLoading, error } = useQuery(assetDiskSpaceQuery(asset.id))
  const [mount, setMount] = useState<string | null>(null)

  if (!isConfigured()) {
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          What uses a server&apos;s disks is read by its agent, through a control plane. Connect this console to Argus to see it.
        </Text>
      </Card>
    )
  }
  if (error) {
    return (
      <Alert color="rose" title="What uses the disks could not be read">
        <Text size={FS.body}>{error instanceof Error ? error.message : String(error)}</Text>
      </Alert>
    )
  }
  if (isLoading || !v) return <Skeleton h={240} />

  const blocked = whyNot(v, asset)
  if (blocked) {
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>{blocked}</Text>
      </Card>
    )
  }
  const fss = fullestFirst(v.report?.filesystems ?? [])
  const f = fss.find((x) => x.mount === mount) ?? fss[0]
  const active = v.runs.find((r) => !spaceRunFinished(r.state))
  return (
    <Stack gap="md">
      <Toolbar view={v} assetId={asset.id} canEdit={canEdit} fss={fss} current={f} onMount={setMount} />
      {v.report?.error && (
        <Text size={FS.meta} c={INK.denied}>
          The last scan failed: {inSentence(v.report.error)}.{fss.length > 0 ? ' What is shown is from the scan before.' : ''}
        </Text>
      )}
      {active && <ActiveDeletion run={active} assetId={asset.id} canEdit={canEdit} />}
      {f && v.report && (
        <Filesystem key={f.mount} fs={f} before={v.before[f.mount]} scannedAt={v.report.scanned_at} tookMs={v.report.took_ms}
          others={fss.map((x) => x.mount)} assetId={asset.id} onLogs={onLogs} view={v} canDelete={canEdit && !active} />
      )}
      <RecentDeletions runs={v.runs} />
    </Stack>
  )
}

function whyNot(v: DiskSpaceView, asset: Asset): string | null {
  if ((asset.protocol ?? 'ssh') !== 'ssh') return 'Finding what uses the disks is for Linux servers for now.'
  if (!v.enrolled) return 'No agent is enrolled on this server. Install one from Servers, Add a server, and what uses its disks appears here.'
  if (!v.reported) {
    return "This server's agent is too old to say what uses its disks. Update the agent from the Agent tab, and it appears here after its first scan."
  }
  if (!v.supported) return `This server's disks cannot be scanned from the console: ${v.reason || 'its agent did not say why'}.`
  return null
}

/* ── The scan ────────────────────────────────────────────────────────────── */

function Toolbar({ view: v, assetId, canEdit, fss, current, onMount }: {
  view: DiskSpaceView; assetId: string; canEdit: boolean; fss: SpaceFS[]; current?: SpaceFS; onMount: (m: string) => void
}) {
  const scan = useScanDiskSpace(assetId)
  const looking = v.scanning || v.scanAsked
  const ask = () => void notifyRun(() => scan.mutateAsync(), {
    failure: 'Could not ask the server to scan',
    success: ['Scanning', 'The agent walks its disks at its next check-in. A large disk takes a few minutes.'],
  })
  const button = canEdit && (
    <Button size="compact-sm" variant="default" leftSection={looking ? <Loader size={12} /> : <IconRefresh size={14} />}
      disabled={looking} onClick={ask}>
      {looking ? 'Scanning…' : v.report ? 'Scan again' : 'Scan now'}
    </Button>
  )
  if (!v.report || fss.length === 0) {
    return (
      <Card padding="md">
        <Group justify="space-between" wrap="wrap" gap="sm">
          <Text size={FS.body} c="dimmed" lh={1.5} maw={640}>
            {looking
              ? 'Walking the disks on this server. A large disk takes a few minutes; this updates by itself.'
              : 'The agent has not walked its disks yet. It does once a day, at low priority, reading names and sizes only. Scan now to see them sooner.'}
          </Text>
          {button}
        </Group>
      </Card>
    )
  }
  return (
    <Group justify="space-between" wrap="wrap" gap="sm">
      {fss.length > 1 ? (
        <Select size="xs" w={260} allowDeselect={false} aria-label="Filesystem" value={current?.mount ?? null}
          data={fss.map((x) => ({ value: x.mount, label: `${x.mount} · ${x.fs} · ${bytes(x.total)}` }))}
          onChange={(m) => m && onMount(m)} />
      ) : (
        <Text size={FS.meta} c="dimmed"><Text span ff="monospace" fw={600} c="var(--mantine-color-text)">{current?.mount}</Text> · {current?.fs} · {bytes(current?.total ?? 0)}</Text>
      )}
      {button}
    </Group>
  )
}

/* ── One filesystem ──────────────────────────────────────────────────────── */

function Filesystem({ fs: f, before, scannedAt, tookMs, others, assetId, onLogs, view, canDelete }: {
  fs: SpaceFS; before?: SpaceBefore; scannedAt: string; tookMs: number; others: string[]; assetId: string; onLogs?: () => void
  view: DiskSpaceView; canDelete: boolean
}) {
  const [at, setAt] = useState(f.mount)
  const g = growth(f, before, scannedAt)
  const held = useHeldByDeleted(assetId, f.mount, others)
  return (
    <Stack gap="md">
      <Stats fs={f} growth={g} held={held.bytes} scannedAt={scannedAt} tookMs={tookMs} />
      {held.bytes > 0 && <HeldCallout held={held} onLogs={onLogs} />}
      {f.partial && (
        <Text size={FS.meta} c={INK.pending}>
          The scan ran out of time before it finished this filesystem: the sizes below are what it had counted by then.
        </Text>
      )}
      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="md" style={{ alignItems: 'start' }}>
        <Folders fs={f} at={at} onAt={setAt} before={before} days={g?.days} others={others} />
        <Largest fs={f} onLogs={onLogs} assetId={assetId} view={view} canDelete={canDelete} />
      </SimpleGrid>
    </Stack>
  )
}

function Stats({ fs: f, growth: g, held, scannedAt, tookMs }: {
  fs: SpaceFS; growth: ReturnType<typeof growth>; held: number; scannedAt: string; tookMs: number
}) {
  const pct = f.used + f.avail > 0 ? Math.ceil((f.used / (f.used + f.avail)) * 100) : 0
  const tone = pct >= 95 ? 'rose' : pct >= 85 ? 'amber' : 'azure'
  const cell = (label: string, value: React.ReactNode, note: React.ReactNode, extra?: React.ReactNode) => (
    <Box p="md">
      <Text size={FS.micro} c="dimmed" tt="uppercase" style={{ letterSpacing: 0.4 }}>{label}</Text>
      <Text fz={20} fw={600} mt={SP.hair}>{value}</Text>
      {extra}
      <Text size={FS.meta} c="dimmed" mt={SP.hair}>{note}</Text>
    </Box>
  )
  const grewLabel = g ? (g.days >= 6 && g.days <= 8 ? 'Grew this week' : `Grew in ${g.days} day${g.days === 1 ? '' : 's'}`) : 'Grew this week'
  return (
    <Card padding={0} withBorder>
      <SimpleGrid cols={{ base: 2, md: 4 }} spacing={0}>
        {cell('Used', bytes(f.used), `${pct}% of ${bytes(f.used + f.avail)} · ${bytes(f.avail)} free`,
          <Progress value={pct} color={tone} size="sm" mt={SP.snug} aria-label={`${f.mount} is ${pct}% used`} />)}
        {cell(grewLabel,
          g ? <Text span inherit c={g.grew > 0 ? INK.pending : undefined}>{g.grew >= 0 ? '+' : '−'}{bytes(Math.abs(g.grew))}</Text> : '—',
          g ? (g.fullInDays !== null ? `full in about ${g.fullInDays} day${g.fullInDays === 1 ? '' : 's'} at this rate` : 'not filling up')
            : 'compared once there is an earlier scan')}
        {cell('Held by deleted files', held > 0 ? bytes(held) : 'None', held > 0 ? 'still open by a running program' : 'from the last log scan')}
        {cell('Scanned', relTime(scannedAt), `${f.files.toLocaleString()} files · took ${duration(tookMs)}`)}
      </SimpleGrid>
    </Card>
  )
}

function duration(ms: number): string {
  if (ms < 1000) return 'under a second'
  const s = Math.round(ms / 1000)
  return s < 120 ? `${s} s` : `${Math.round(s / 60)} min`
}

/**
 * Space on this filesystem held by files deleted while a program still has
 * them open, from the Logs tab's scan, which reads every process's open
 * files. Deleting more does not free it; the program letting go does.
 */
function useHeldByDeleted(assetId: string, mount: string, mounts: string[]) {
  const { data } = useQuery(assetLogsQuery(assetId))
  return useMemo(() => {
    const open = (data?.report?.open ?? []).filter((o) => mountOf(o.path, mounts) === mount)
    const byProcess = new Map<string, number>()
    for (const o of open) byProcess.set(o.unit || o.process, (byProcess.get(o.unit || o.process) ?? 0) + o.bytes)
    const top = [...byProcess.entries()].sort((a, b) => b[1] - a[1])
    return { bytes: open.reduce((n, o) => n + o.bytes, 0), top, files: open.length }
  }, [data, mount, mounts])
}

function HeldCallout({ held, onLogs }: { held: ReturnType<typeof useHeldByDeleted>; onLogs?: () => void }) {
  const names = held.top.slice(0, 3).map(([n]) => n).join(', ')
  return (
    <Card padding="md" withBorder style={{ borderLeft: '3px solid var(--mantine-color-amber-6)' }}>
      <Group justify="space-between" wrap="wrap" gap="sm">
        <Box style={{ flex: '1 1 320px' }}>
          <Text fw={600} size={FS.body}>{bytes(held.bytes)} is used by files that were deleted but are still open.</Text>
          <Text size={FS.meta} c="dimmed" mt={SP.hair} lh={1.5}>
            {names} still {held.top.length === 1 ? 'holds' : 'hold'} {held.files === 1 ? 'it' : `${held.files} of them`}. Deleting
            more files does not free this; the space comes back when the program lets go, by reopening its logs or restarting.
          </Text>
        </Box>
        {onLogs && <Button size="compact-sm" variant="default" onClick={onLogs}>Free it in Logs</Button>}
      </Group>
    </Card>
  )
}

/* ── Folders ─────────────────────────────────────────────────────────────── */

function Folders({ fs: f, at, onAt, before, days, others }: {
  fs: SpaceFS; at: string; onAt: (p: string) => void; before?: SpaceBefore; days?: number; others: string[]
}) {
  const dir = f.dirs.find((d) => d.path === at) ?? f.dirs[0]
  const kids = dir ? childrenOf(f, dir.path) : []
  const rest = dir ? restOf(dir, kids) : { bytes: 0, items: 0 }
  const scale = Math.max(1, dir?.bytes ?? 1)
  const growthHead = days ? (days >= 6 && days <= 8 ? '7 days' : `${days} days`) : null
  const elsewhere = (f.skipped ?? []).filter((s) => others.includes(s))
  return (
    <Card padding={0} withBorder>
      <Box px="md" py="sm" style={{ borderBottom: '1px solid var(--mantine-color-default-border)' }}>
        <Text fw={600}>Folders by size</Text>
        <Group gap={SP.tight} mt={SP.hair} wrap="wrap">
          {dir && trail(f, dir.path).map((p, i, all) => (
            <Group key={p} gap={SP.tight} wrap="nowrap">
              {i > 0 && <IconChevronRight size={12} color="var(--mantine-color-dimmed)" />}
              {i === all.length - 1
                ? <Text size={FS.meta} ff="monospace" fw={600}>{baseName(p, f.mount)}</Text>
                : <Anchor component="button" type="button" size={FS.meta} ff="monospace" onClick={() => onAt(p)}>{baseName(p, f.mount)}</Anchor>}
            </Group>
          ))}
        </Group>
      </Box>
      <Table verticalSpacing={8} horizontalSpacing="md" highlightOnHover>
        <Table.Thead>
          <Table.Tr>
            <Table.Th><Text size={FS.micro} c="dimmed" tt="uppercase">Folder</Text></Table.Th>
            <Table.Th visibleFrom="sm" w="30%"><Text size={FS.micro} c="dimmed" tt="uppercase">Share</Text></Table.Th>
            <Table.Th ta="right"><Text size={FS.micro} c="dimmed" tt="uppercase">Size</Text></Table.Th>
            {growthHead && <Table.Th ta="right" visibleFrom="sm"><Text size={FS.micro} c="dimmed" tt="uppercase">{growthHead}</Text></Table.Th>}
            <Table.Th w={24} />
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {kids.map((k) => (
            <FolderRow key={k.path} dir={k} fs={f} scale={scale} grew={growthHead ? dirGrowth(k, before) : undefined}
              onOpen={childrenOf(f, k.path).length > 0 ? () => onAt(k.path) : undefined} />
          ))}
          {rest.bytes > 0 && (
            <Table.Tr>
              <Table.Td><Text size={FS.meta} c="dimmed">{restLabel(rest.items, kids.length)}</Text></Table.Td>
              <Table.Td visibleFrom="sm" />
              <Table.Td ta="right"><Text size={FS.meta} c="dimmed" style={{ whiteSpace: 'nowrap' }}>{bytes(rest.bytes)}</Text></Table.Td>
              {growthHead && <Table.Td visibleFrom="sm" />}
              <Table.Td />
            </Table.Tr>
          )}
          {kids.length === 0 && rest.bytes === 0 && (
            <Table.Tr><Table.Td colSpan={5}><Text size={FS.meta} c="dimmed">Nothing here is large enough to list.</Text></Table.Td></Table.Tr>
          )}
        </Table.Tbody>
      </Table>
      <Text size={FS.meta} c="dimmed" px="md" py="sm" style={{ borderTop: '1px solid var(--mantine-color-default-border)' }} lh={1.5}>
        Counts this filesystem only{elsewhere.length > 0 ? <>: {elsewhere.map((s, i) => <Text key={s} span ff="monospace" inherit>{i > 0 ? ', ' : ''}{s}</Text>)} {elsewhere.length === 1 ? 'is its own filesystem' : 'are their own filesystems'}, chosen above</> : ''}.
        {f.unreadable ? ` ${f.unreadable} folder${f.unreadable === 1 ? '' : 's'} could not be read.` : ''}
      </Text>
    </Card>
  )
}

function restLabel(items: number, listed: number): string {
  if (items <= 0) return 'Files too small to list'
  return listed === 0 ? `${items} file${items === 1 ? '' : 's'} and folder${items === 1 ? '' : 's'}, each too small to list`
    : `${items} smaller file${items === 1 ? '' : 's'} and folder${items === 1 ? '' : 's'}`
}

function FolderRow({ dir: d, fs: f, scale, grew, onOpen }: {
  dir: SpaceDir; fs: SpaceFS; scale: number; grew: number | null | undefined; onOpen?: () => void
}) {
  const advice = kindAdvice(d.kind)
  const name = (
    <Group gap={SP.snug} wrap="nowrap">
      <IconFolder size={15} color="var(--mantine-color-dimmed)" style={{ flexShrink: 0 }} />
      <Text size={FS.body} fw={500} ff="monospace" truncate="end">{baseName(d.path, f.mount)}</Text>
    </Group>
  )
  return (
    <Table.Tr style={onOpen ? { cursor: 'pointer' } : undefined} onClick={onOpen}>
      <Table.Td maw={0} style={{ width: '45%' }}>
        {onOpen ? <UnstyledButton onClick={(e) => { e.stopPropagation(); onOpen() }} aria-label={`Open ${d.path}`} w="100%">{name}</UnstyledButton> : name}
        {advice && <KindBadge kind={d.kind!} mt={SP.tight} folder />}
      </Table.Td>
      <Table.Td visibleFrom="sm">
        <Progress value={(d.bytes / scale) * 100} color="slate" size="sm" aria-label={`${Math.round((d.bytes / scale) * 100)}% of its parent`} />
      </Table.Td>
      <Table.Td ta="right"><Text size={FS.body} style={{ whiteSpace: 'nowrap' }}>{bytes(d.bytes)}</Text></Table.Td>
      {grew !== undefined && (
        <Table.Td ta="right" visibleFrom="sm">
          <Text size={FS.meta} style={{ whiteSpace: 'nowrap' }} c={grew !== null && grew >= 512 << 20 ? INK.pending : 'dimmed'}>
            {grew === null ? 'new' : Math.abs(grew) < 1 << 20 ? '—' : `${grew > 0 ? '+' : '−'}${bytes(Math.abs(grew))}`}
          </Text>
        </Table.Td>
      )}
      <Table.Td w={24}>{onOpen && <IconChevronRight size={14} color="var(--mantine-color-dimmed)" />}</Table.Td>
    </Table.Tr>
  )
}

/* ── Largest files ───────────────────────────────────────────────────────── */

function Largest({ fs: f, onLogs, assetId, view, canDelete }: {
  fs: SpaceFS; onLogs?: () => void; assetId: string; view: DiskSpaceView; canDelete: boolean
}) {
  const [picked, setPicked] = useState<string[]>([])
  const [review, setReview] = useState(false)
  const shown = f.largest.slice(0, 20)
  const chosen = shown.filter((x) => picked.includes(x.path))
  const toggle = (p: string) => setPicked((cur) => (cur.includes(p) ? cur.filter((x) => x !== p) : [...cur, p].slice(0, MAX_SPACE_DELETE)))
  const anyDeletable = shown.some((x) => deletable(x.kind))
  return (
    <Card padding={0} withBorder>
      <Group justify="space-between" wrap="nowrap" px="md" py="sm" style={{ borderBottom: '1px solid var(--mantine-color-default-border)' }}>
        <Text fw={600}>Largest files on <Text span ff="monospace" inherit>{f.mount}</Text></Text>
        {canDelete && anyDeletable && (
          <Button size="compact-sm" variant="default" disabled={chosen.length === 0} onClick={() => setReview(true)}>
            {chosen.length > 0 ? `Delete ${chosen.length} selected…` : 'Delete selected…'}
          </Button>
        )}
      </Group>
      <Table verticalSpacing={8} horizontalSpacing="md">
        <Table.Thead>
          <Table.Tr>
            {canDelete && anyDeletable && <Table.Th w={36} />}
            <Table.Th><Text size={FS.micro} c="dimmed" tt="uppercase">File</Text></Table.Th>
            <Table.Th ta="right"><Text size={FS.micro} c="dimmed" tt="uppercase">Size</Text></Table.Th>
            <Table.Th ta="right" visibleFrom="sm"><Text size={FS.micro} c="dimmed" tt="uppercase">Changed</Text></Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {f.largest.length === 0 && (
            <Table.Tr><Table.Td colSpan={4}><Text size={FS.meta} c="dimmed">No files.</Text></Table.Td></Table.Tr>
          )}
          {shown.map((x) => (
            <FileRow key={x.path} file={x} onLogs={onLogs}
              pick={canDelete && anyDeletable ? { on: picked.includes(x.path), can: deletable(x.kind), toggle: () => toggle(x.path) } : undefined} />
          ))}
        </Table.Tbody>
      </Table>
      <Text size={FS.meta} c="dimmed" px="md" py="sm" style={{ borderTop: '1px solid var(--mantine-color-default-border)' }}>
        The {Math.min(20, f.largest.length)} largest, by the space each takes on disk.
        {canDelete && anyDeletable ? ' Files a service needs cannot be selected.' : ''}
      </Text>
      {review && chosen.length > 0 && (
        <DeleteDialog assetId={assetId} view={view} fs={f} files={chosen} onClose={() => setReview(false)}
          onDone={() => { setReview(false); setPicked([]) }} />
      )}
    </Card>
  )
}

function FileRow({ file: x, onLogs, pick }: {
  file: SpaceFile; onLogs?: () => void; pick?: { on: boolean; can: boolean; toggle: () => void }
}) {
  const stale = staleDays(x.modified)
  return (
    <Table.Tr bg={pick?.on ? 'var(--mantine-primary-color-light)' : undefined}>
      {pick && (
        <Table.Td w={36}>
          {pick.can && <Checkbox size="xs" checked={pick.on} onChange={pick.toggle} aria-label={`Select ${x.path}`} />}
        </Table.Td>
      )}
      <Table.Td maw={0} style={{ width: '70%' }}>
        <Group gap={SP.snug} wrap="nowrap">
          <IconFile size={14} color="var(--mantine-color-dimmed)" style={{ flexShrink: 0 }} />
          {/* Marks around the path keep its slashes where they belong when the start is cut. */}
          <Text size={FS.meta} ff="monospace" truncate="start" title={x.path}>{`\u200E${x.path}\u200E`}</Text>
        </Group>
        <Group gap={SP.tight} mt={SP.tight} ml={20} wrap="wrap">
          {x.kind && <KindBadge kind={x.kind} onLogs={onLogs} />}
          {!x.kind && stale >= 30 && <Badge size="sm" variant="light" color="slate">Not changed in {stale} days</Badge>}
        </Group>
      </Table.Td>
      <Table.Td ta="right"><Text size={FS.body} style={{ whiteSpace: 'nowrap' }}>{bytes(x.bytes)}</Text></Table.Td>
      <Table.Td ta="right" visibleFrom="sm">
        <Text size={FS.meta} c="dimmed" style={{ whiteSpace: 'nowrap' }} title={absTime(x.modified)}>{relTime(x.modified)}</Text>
      </Table.Td>
    </Table.Tr>
  )
}

function staleDays(iso: string): number {
  const t = Date.parse(iso)
  return Number.isFinite(t) ? Math.floor((Date.now() - t) / 86_400_000) : 0
}

const KIND_COLOR: Record<SpaceKind, string> = {
  log: 'azure', container: 'azure', database: 'violet', swap: 'violet', argus: 'violet',
  packages: 'slate', dump: 'slate', archive: 'slate', trash: 'slate',
}

function KindBadge({ kind, onLogs, folder, mt }: { kind: SpaceKind; onLogs?: () => void; folder?: boolean; mt?: number }) {
  const a = kindAdvice(kind)
  if (!a) return null
  const label = folder && a.tab === 'logs' ? 'Logs · clean up in Logs' : a.label
  const badge = <Badge size="sm" variant="light" color={KIND_COLOR[kind]} mt={mt} tt="none" style={{ cursor: a.tab && onLogs ? 'pointer' : undefined }}>{label}</Badge>
  return a.tab === 'logs' && onLogs
    ? <UnstyledButton onClick={(e) => { e.stopPropagation(); onLogs() }} aria-label="Clean up logs in the Logs tab">{badge}</UnstyledButton>
    : badge
}
