import { Badge, Button, Group, Stack, Text } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconCheck, IconClock, IconX } from '@tabler/icons-react'
import { AnchorLink } from '~/components/links'
import { SectionCard } from '~/components/page'
import { absTime, relTime } from '~/components/primitives'
import type { ClockState, ClockSync, ServerClock } from '~/lib/live'
import { notifyOk, run } from '~/lib/notify'
import { clocksQuery, useDecideClockSync, useSyncClock } from '~/lib/queries'
import { FS, SP } from '~/theme'

/**
 * Server clocks, on the Servers page and each server's Overview.
 *
 * Argus sets every server's clock against the right time (its own clock,
 * checked against a reference on the internet) and puts a wrong one right
 * by turning network time on and stepping the clock from the server's time
 * servers. It does that by itself at most once a day per server; a
 * Production server's sync waits for an admin, as other upkeep does.
 */

const STATE: Record<ClockState, { label: string; color: string }> = {
  ok: { label: 'Right', color: 'teal' },
  off: { label: 'Wrong time', color: 'rose' },
  unsynced: { label: 'Not synced', color: 'amber' },
  unknown: { label: 'Not read yet', color: 'gray' },
  stale: { label: 'Not heard', color: 'gray' },
  none: { label: 'Agent too old', color: 'gray' },
}

const ACTIVE: ClockSync['state'][] = ['awaiting_approval', 'queued', 'running']

const wrong = (c: ServerClock) => c.state === 'off' || c.state === 'unsynced'

/** The Servers page's Clocks card: shown when a clock needs a look. */
export function ClockFleetCard({ canEdit }: { canEdit: boolean }) {
  const { data: v } = useQuery(clocksQuery())
  if (!v || !Array.isArray(v.servers) || v.servers.length === 0) return null
  const look = v.servers.filter((c) => wrong(c) || (c.sync && ACTIVE.includes(c.sync.state)))
  const control = v.control
  if (look.length === 0 && !control?.off) return null
  const old = v.servers.filter((c) => c.state === 'none').length
  const right = v.servers.filter((c) => c.state === 'ok').length
  return (
    <SectionCard
      title="Clocks"
      icon={IconClock}
      badge={v.wrong > 0
        ? <Badge size="xs" variant="light" color="rose">{v.wrong} wrong</Badge>
        : <Badge size="xs" variant="light" color="teal">all right</Badge>}
      description={control?.words ?? 'Each server\'s clock, set against this control plane\'s.'}
    >
      <Stack gap={SP.cozy} data-testid="clock-fleet">
        {look.map((c) => <ClockRow key={c.assetId} clock={c} canEdit={canEdit} link />)}
        {(right > 0 || old > 0) && (
          <Text size={FS.meta} c="dimmed">
            {[
              right > 0 ? `${right === 1 ? '1 other server has' : `${right} other servers have`} the right time` : null,
              old > 0 ? `${old === 1 ? '1 agent is' : `${old} agents are`} too old to report a clock` : null,
            ].filter(Boolean).join('; ')}.
          </Text>
        )}
      </Stack>
    </SectionCard>
  )
}

/** One server's clock, on its Overview. */
export function ServerClockCard({ assetId, canEdit }: { assetId: string; canEdit: boolean }) {
  const { data: v } = useQuery(clocksQuery(assetId))
  const c = v?.servers?.[0]
  if (!c) return null
  return (
    <SectionCard title="Clock" icon={IconClock}>
      <ClockRow clock={c} canEdit={canEdit} />
    </SectionCard>
  )
}

function ClockRow({ clock: c, canEdit, link }: { clock: ServerClock; canEdit: boolean; link?: boolean }) {
  const s = STATE[c.state]
  const sync = c.sync
  const active = sync && ACTIVE.includes(sync.state)
  return (
    <Group justify="space-between" align="flex-start" gap="sm" wrap="nowrap" data-testid="clock-row" data-state={c.state}>
      <Stack gap={2} style={{ minWidth: 0 }}>
        <Group gap="xs" wrap="nowrap">
          {link ? (
            <AnchorLink to="/assets/$assetId" params={{ assetId: c.assetId }} size={FS.body} fw={600}>
              {c.alias || c.hostname}
            </AnchorLink>
          ) : null}
          <Badge size="xs" variant="light" color={s.color}>{s.label}</Badge>
          {c.controlHost && <Badge size="xs" variant="outline" color="gray">control plane</Badge>}
        </Group>
        {c.words && <Text size={FS.meta} c="dimmed">{c.words}</Text>}
        {c.beat?.source && <Text size={FS.micro} c="dimmed">Time from {c.beat.source}</Text>}
        {sync && <SyncLine sync={sync} />}
      </Stack>
      {canEdit && <Actions clock={c} active={!!active} />}
    </Group>
  )
}

function SyncLine({ sync }: { sync: ClockSync }) {
  const who = sync.auto ? 'Argus' : sync.requestedBy
  const words: Record<ClockSync['state'], string> = {
    awaiting_approval: `${who} asked to put it right ${relTime(sync.requestedAt)}; it waits for an admin to approve.`,
    queued: `${who} asked to put it right; it goes to the server on its next heartbeat.`,
    running: 'Putting it right now.',
    done: `Put right ${relTime(sync.finishedAt ?? sync.requestedAt)}${sync.auto ? ' by Argus' : ''}.`,
    failed: `Could not be put right: ${sync.message}`,
    cancelled: 'The sync was taken back.',
    denied: `The sync was denied${sync.decidedBy ? ` by ${sync.decidedBy}` : ''}.`,
  }
  return (
    <Text size={FS.micro} c={sync.state === 'failed' ? 'rose' : 'dimmed'} title={absTime(sync.requestedAt)}
      data-testid="clock-sync">
      {words[sync.state]}
    </Text>
  )
}

function Actions({ clock: c, active }: { clock: ServerClock; active: boolean }) {
  const ask = useSyncClock()
  const decide = useDecideClockSync()
  const sync = c.sync
  if (sync?.state === 'awaiting_approval') {
    const go = (approve: boolean) => void run(() => decide.mutateAsync({ id: sync.id, approve }), {
      failure: approve ? 'Not approved' : 'Not denied',
      success: approve
        ? ['Approved', `The clock on ${c.hostname} is put right on its next heartbeat.`]
        : ['Denied', `The clock on ${c.hostname} is left as it is.`],
    })
    return (
      <Group gap="xs" wrap="nowrap">
        <Button size="compact-sm" leftSection={<IconCheck size={14} />} loading={decide.isPending}
          onClick={() => go(true)}>Approve</Button>
        <Button size="compact-sm" variant="default" leftSection={<IconX size={14} />} disabled={decide.isPending}
          onClick={() => go(false)}>Deny</Button>
      </Group>
    )
  }
  if (active || !c.beat?.canSync || c.state === 'stale' || c.state === 'none') return null
  return (
    <Button size="compact-sm" variant={wrong(c) ? 'filled' : 'default'} loading={ask.isPending}
      onClick={() => void run(async () => {
        const s = await ask.mutateAsync(c.assetId)
        if (s.state === 'awaiting_approval') {
          notifyOk('Asked', `Putting the clock on ${c.hostname} right waits for another admin to approve it.`)
        } else {
          notifyOk('Asked', `The clock on ${c.hostname} is put right on its next heartbeat.`)
        }
      }, { failure: 'Clock not put right' })}>
      {wrong(c) ? 'Put it right' : 'Sync now'}
    </Button>
  )
}
