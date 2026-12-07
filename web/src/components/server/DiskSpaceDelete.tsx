import { useState } from 'react'
import { Alert, Badge, Button, Card, Collapse, Group, Loader, Modal, Stack, Table, Text, TextInput, UnstyledButton } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconCheck, IconChevronDown, IconChevronRight, IconTrash, IconX } from '@tabler/icons-react'
import { AloneOr, ApproveOwn } from '~/components/ApproveOwn'
import { SectionCard } from '~/components/page'
import { relTime } from '~/components/primitives'
import { bytes } from '~/components/server/SystemCard'
import { run as notifyRun } from '~/lib/notify'
import { meQuery } from '~/lib/queries'
import { useDecidesAlone } from '~/lib/selfApproval'
import { spaceRunFinished, type DiskSpaceView, type SpaceFile, type SpaceFS, type SpaceRun, type SpaceRunState } from '~/lib/spaceApi'
import { useDecideSpaceRun, useDeleteSpaceFiles } from '~/lib/spaceQueries'
import { FS, SP } from '~/theme'

/**
 * Deleting files from "What uses space": the review before anything goes,
 * the deletion while it waits or runs, and what past ones removed and left.
 *
 * Only files from the walk's own list can be picked, of a kind deleted by
 * hand. The agent checks each again just before it goes and leaves alone,
 * saying why, one that changed since the walk, is open, or has other names.
 */

/** The review: what goes, what it frees, and the server's name typed. */
export function DeleteDialog({ assetId, view: v, fs: f, files, onClose, onDone }: {
  assetId: string; view: DiskSpaceView; fs: SpaceFS; files: SpaceFile[]; onClose: () => void; onDone: () => void
}) {
  const start = useDeleteSpaceFiles(assetId)
  const [typed, setTyped] = useState('')
  const frees = files.reduce((n, x) => n + x.bytes, 0)
  const size = f.used + f.avail
  const pct = (used: number) => (size > 0 ? Math.ceil((Math.max(0, used) / size) * 100) : 0)
  const ok = typed.trim().toLowerCase() === v.confirm
  const n = files.length
  const noun = `${n} file${n === 1 ? '' : 's'}`
  return (
    <Modal opened onClose={onClose} title={`Delete ${noun} from ${v.confirm}?`} size="lg">
      <Stack gap="sm">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          Frees <Text span fw={600} c="var(--mantine-color-text)">{bytes(frees)}</Text> on{' '}
          <Text span ff="monospace" inherit>{f.mount}</Text> ({pct(f.used)}% → {pct(f.used - frees)}% used). The files are
          removed for good. The server checks each one again just before it goes, and skips one that changed since the scan
          or that a program has open.
        </Text>
        <Card padding={0} withBorder>
          <Table verticalSpacing={8} fz="sm">
            <Table.Tbody>
              {files.map((x) => (
                <Table.Tr key={x.path}>
                  <Table.Td><Text size={FS.meta} ff="monospace" style={{ overflowWrap: 'anywhere' }}>{x.path}</Text></Table.Td>
                  <Table.Td ta="right" w={90}><Text size="sm" fw={600} style={{ whiteSpace: 'nowrap' }}>{bytes(x.bytes)}</Text></Table.Td>
                  <Table.Td ta="right" w={90} visibleFrom="sm"><Text size={FS.meta} c="dimmed" style={{ whiteSpace: 'nowrap' }}>{relTime(x.modified)}</Text></Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Card>
        {v.needsApproval && (
          <Alert color="amber" p="xs">
            <Text size={FS.body}>
              <AloneOr kind="runs" what="this deletion">
                This server&apos;s rule asks for a second admin: another admin approves before anything is deleted.
              </AloneOr>{' '}
              The list, who asked and who approved stay in Activity.
            </Text>
          </Alert>
        )}
        <TextInput label={<>Type <Text span ff="monospace" fw={600}>{v.confirm}</Text> to confirm</>} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} ff="monospace" data-autofocus autoComplete="off" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color={v.needsApproval ? undefined : 'rose'} disabled={!ok} loading={start.isPending}
            onClick={() => void notifyRun(
              () => start.mutateAsync({ mount: f.mount, paths: files.map((x) => x.path), confirm: typed.trim() }),
              {
                failure: 'Nothing was deleted',
                success: v.needsApproval
                  ? ['Waiting for approval', 'Another admin approves the deletion before it starts.']
                  : ['Deletion asked for', 'The server starts at its next check-in, within 30 seconds.'],
              },
            ).then((done) => { if (done) onDone() })}>
            {v.needsApproval ? `Ask to delete ${noun}` : `Delete ${noun}`}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

const STATE: Record<SpaceRunState, { label: string; color: string }> = {
  awaiting_approval: { label: 'Waiting for approval', color: 'amber' },
  queued: { label: 'Starting', color: 'azure' },
  running: { label: 'Deleting', color: 'azure' },
  done: { label: 'Done', color: 'teal' },
  failed: { label: 'Failed', color: 'rose' },
  interrupted: { label: 'Interrupted', color: 'rose' },
  cancelled: { label: 'Cancelled', color: 'slate' },
  denied: { label: 'Denied', color: 'slate' },
}

function RunState({ state }: { state: SpaceRunState }) {
  const s = STATE[state]
  return <Badge size="sm" variant="light" color={s.color}>{s.label}</Badge>
}

/** A deletion waiting for approval, starting or going, with what can be done about it. */
export function ActiveDeletion({ run: r, assetId, canEdit }: { run: SpaceRun; assetId: string; canEdit: boolean }) {
  return (
    <SectionCard title="Deleting files" icon={IconTrash} badge={<RunState state={r.state} />}
      description={`${r.requestedBy} · ${r.summary} · asked ${relTime(r.requestedAt)}`}
      action={<RunActions run={r} assetId={assetId} canEdit={canEdit} />}>
      <Group gap={SP.cozy} wrap="nowrap">
        {(r.state === 'running' || r.state === 'queued') && <Loader size={14} />}
        <Text size={FS.body} c="dimmed" lh={1.5}>
          {r.state === 'awaiting_approval' ? 'Another admin approves this deletion before the server is asked to start it.'
            : r.state === 'queued' ? 'Asked. The server starts at its next check-in, within 30 seconds.'
              : 'The server checks each file again just before it goes. It scans again when it is done.'}
        </Text>
      </Group>
    </SectionCard>
  )
}

function RunActions({ run: r, assetId, canEdit }: { run: SpaceRun; assetId: string; canEdit: boolean }) {
  const { data: me } = useQuery(meQuery())
  const decide = useDecideSpaceRun(assetId)
  const alone = useDecidesAlone('runs')
  if (!canEdit) return null
  const act = (action: 'approve' | 'deny' | 'cancel', ok: [string, string], failure: string) =>
    void notifyRun(() => decide.mutateAsync({ id: r.id, action }), { failure, success: ok })
  const mine = me?.email?.toLowerCase() === r.requestedBy.toLowerCase()
  const canTakeBack = r.state === 'awaiting_approval' || (r.state === 'queued' && !r.sentAt)
  return (
    <Group gap={SP.snug} wrap="nowrap">
      {r.state === 'awaiting_approval' && mine && alone && (
        <ApproveOwn what="this deletion" loading={decide.isPending}
          onApprove={(confirmSelf) => notifyRun(() => decide.mutateAsync({ id: r.id, action: 'approve', confirmSelf }),
            { failure: 'Not approved', success: ['Approved', 'The server starts at its next check-in.'] })} />
      )}
      {r.state === 'awaiting_approval' && !mine && (
        <>
          <Button size="compact-xs" color="teal" leftSection={<IconCheck size={12} />} loading={decide.isPending}
            onClick={() => act('approve', ['Approved', 'The server starts at its next check-in.'], 'Not approved')}>
            Approve
          </Button>
          <Button size="compact-xs" variant="default" color="rose" leftSection={<IconX size={12} />} loading={decide.isPending}
            onClick={() => act('deny', ['Denied', 'Nothing is deleted.'], 'Not denied')}>
            Deny
          </Button>
        </>
      )}
      {canTakeBack && (
        <Button size="compact-xs" variant="default" loading={decide.isPending}
          onClick={() => act('cancel', ['Taken back', 'Nothing was deleted.'], 'Not taken back')}>
          Take back
        </Button>
      )}
    </Group>
  )
}

/** Past deletions, each opening to what it removed and what it left, and why. */
export function RecentDeletions({ runs }: { runs: SpaceRun[] }) {
  const [open, setOpen] = useState<string | null>(null)
  const done = runs.filter((r) => spaceRunFinished(r.state))
  if (done.length === 0) return null
  return (
    <SectionCard title="Recent deletions" flush description="Each with what was removed and what was left alone, also in Activity.">
      <Stack gap={0}>
        {done.map((r) => (
          <Past key={r.id} run={r} open={open === r.id} onToggle={() => setOpen(open === r.id ? null : r.id)} />
        ))}
      </Stack>
    </SectionCard>
  )
}

function Past({ run: r, open, onToggle }: { run: SpaceRun; open: boolean; onToggle: () => void }) {
  const outcome = r.state === 'done' || r.freed > 0
    ? `freed ${bytes(r.freed)} · ${r.removed.length} removed${r.skipped.length ? ` · ${r.skipped.length} left` : ''}`
    : r.message
  return (
    <>
      <UnstyledButton onClick={onToggle} aria-expanded={open} px="md" py="xs"
        style={{ borderTop: '1px solid var(--mantine-color-default-border)' }}>
        <Group gap="sm" wrap="nowrap">
          {open ? <IconChevronDown size={14} /> : <IconChevronRight size={14} />}
          <RunState state={r.state} />
          <Text size={FS.body} style={{ flex: 1 }} truncate="end">{r.summary}</Text>
          <Text size={FS.meta} c="dimmed" visibleFrom="sm" style={{ whiteSpace: 'nowrap' }}>{outcome}</Text>
          <Text size={FS.meta} c="dimmed" style={{ whiteSpace: 'nowrap' }}>{relTime(r.finishedAt ?? r.requestedAt)}</Text>
        </Group>
      </UnstyledButton>
      <Collapse expanded={open}>
        <Stack gap={SP.snug} px="md" pb="sm" pl={44}>
          <Text size={FS.meta} c="dimmed">
            Asked by {r.requestedBy}{r.decidedBy ? `, approved by ${r.decidedBy}` : ''}.{r.message ? ` ${r.message}` : ''}
          </Text>
          {r.removed.map((x) => (
            <Group key={x.path} gap="sm" wrap="nowrap">
              <Badge size="xs" variant="light" color="teal">Removed</Badge>
              <Text size={FS.meta} ff="monospace" style={{ flex: 1, overflowWrap: 'anywhere' }}>{x.path}</Text>
              <Text size={FS.meta} style={{ whiteSpace: 'nowrap' }}>{bytes(x.bytes)}</Text>
            </Group>
          ))}
          {r.skipped.map((x) => (
            <Group key={x.path} gap="sm" wrap="nowrap" align="flex-start">
              <Badge size="xs" variant="light" color="slate">Left</Badge>
              <Text size={FS.meta} style={{ flex: 1, overflowWrap: 'anywhere' }}>
                <Text span ff="monospace" inherit>{x.path}</Text>: {x.why}
              </Text>
            </Group>
          ))}
        </Stack>
      </Collapse>
    </>
  )
}
