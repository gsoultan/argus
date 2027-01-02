import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import {
  Alert, Badge, Box, Button, Card, Checkbox, Code, Group, List, Loader, Modal, Radio, ScrollArea, SegmentedControl,
  SimpleGrid, Skeleton, Stack, Table, Text, TextInput, ThemeIcon,
} from '@mantine/core'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { endedIds, refreshAfterChange, useOnRunsEnded } from '~/lib/afterChange'
import {
  IconAlertTriangle, IconArrowBigUpLines, IconCalendarClock, IconCheck, IconCircleDashed, IconFolderOff, IconKey, IconPackage, IconPower, IconRefresh,
  IconX,
} from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { absTime, AssetDialogTitle, relTime, Stat, inSentence } from '~/components/primitives'
import {
  isConfigured,
  type AptMirror, type AptRefused, type AptUnreachable, type AptUnsigned, type AutoRelease, type PackageReboot, type PackageRule, type PackageRun, type PackageUpdate, type PackagesView, type ReleaseInfo,
  type StrandedPackages,
} from '~/lib/live'
import { run as notifyRun } from '~/lib/notify'
import {
  assetPackagesQuery, packageRunQuery, useCheckPackages, useDecidePackageRun, useStartPackageRun,
} from '~/lib/packageQueries'
import { meQuery } from '~/lib/queries'
import { AloneOr, ApproveOwn } from '~/components/ApproveOwn'
import { useDecidesAlone } from '~/lib/selfApproval'
import { runFinished } from '~/lib/packageApi'
import { FS, SP } from '~/theme'
import type { Asset } from '~/types/domain'
import { assetName } from '~/lib/assetType'
import { ConfirmPreview } from '~/components/server/InstalledSoftware'
import type { SoftwarePreview } from '~/lib/softwareApi'
import { usePreviewSoftware } from '~/lib/softwareQueries'
import { changeLine, clock, headline, LastHeard, resultToShow, RunResult, stepTimes, useTicker } from '~/components/server/RunPanel'
import { ConfirmSources, PostgresCard } from '~/components/server/PostgresCard'
import { TimeLeft } from '~/components/TimeLeft'
import { runExpect } from '~/lib/runEta'

/**
 * A server's operating system updates: what its package manager says can be
 * upgraded, which of it fixes a security issue, and installing it.
 *
 * The agent looks every six hours (or now, when asked) and reports here. An
 * install runs on the server in a job of its own, outside the agent, so it
 * goes on if the agent restarts or the connection drops; the agent reports
 * how it went once it can. A server that restarts half way has its package
 * manager repaired and the run marked interrupted.
 */
export function UpdatesTab({ asset, canEdit }: { asset: Asset; canEdit: boolean }) {
  const linux = asset.protocol !== 'rdp'
  const q = assetPackagesQuery(asset.id)
  const { data: v, isLoading, error } = useQuery({ ...q, enabled: q.enabled !== false && linux })
  // A change that ended moved free space, what runs and what is installed:
  // every tab reads again, not only this one.
  const qc = useQueryClient()
  useOnRunsEnded(`packages:${asset.id}`, endedIds(v?.runs, runFinished), () => refreshAfterChange(qc, asset.id))

  if (!isConfigured()) {
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          Operating system updates come from the server's agent, through a control plane. Connect this
          console to Argus to see them.
        </Text>
      </Card>
    )
  }
  if (!linux) {
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          Updates from the console are for Linux servers. This one is reached over remote desktop.
        </Text>
      </Card>
    )
  }
  if (error) {
    return (
      <Alert color="rose" title="Updates could not be read">
        <Text size={FS.body}>{error instanceof Error ? error.message : String(error)}</Text>
      </Alert>
    )
  }
  if (isLoading || !v) return <Skeleton h={240} />

  const blocked = whyNot(v)
  const active = v.runs.find((r) => !runFinished(r.state))

  return (
    <Stack gap="md">
      {!active && <LastResult runs={v.runs} />}
      {blocked ? (
        <Card padding="md">
          <Text size={FS.body} c="dimmed" lh={1.5}>{blocked}</Text>
        </Card>
      ) : (
        <>
          {active && <ActiveRun run={active} canEdit={canEdit} heardAt={v.heardAt} expectedMs={runExpect(active, v.runs, v.typical)} />}
          <Summary view={v} />
          {(v.report?.unfinished?.length ?? 0) > 0 && !active && (
            <Unfinished packages={v.report!.unfinished!} view={v} assetId={asset.id} name={assetName(asset)} canEdit={canEdit} />
          )}
          {v.report?.reboot_required && !v.report.unfinished?.length && active?.mode !== 'reboot' &&
            active?.mode !== 'release_upgrade' && (
            <RebootNeeded view={v} assetId={asset.id} name={assetName(asset)} canEdit={canEdit} busy={Boolean(active)} />
          )}
          {v.report?.release && active?.mode !== 'release_upgrade' && (
            <ReleaseUpgrade view={v} release={v.report.release} asset={asset} assetId={asset.id} name={assetName(asset)} canEdit={canEdit} busy={Boolean(active)} />
          )}
          <PostgresCard view={v} asset={asset} name={assetName(asset)} canEdit={canEdit} busy={Boolean(active)} />
          <Packages view={v} assetId={asset.id} name={assetName(asset)} canEdit={canEdit} busy={Boolean(active)} />
        </>
      )}
      {v.runs.length > 0 && <RecentRuns runs={v.runs} canEdit={canEdit} />}
    </Stack>
  )
}

/**
 * How the newest run ended, at the top of the tab until put away, so a
 * failure is not left in a folded row under Recent runs.
 */
function LastResult({ runs }: { runs: PackageRun[] }) {
  const [, setHidden] = useState(0)
  const at = useTicker(30_000)
  const r = resultToShow(runs, at)
  const { data: full } = useQuery(packageRunQuery(r?.id ?? '', Boolean(r)))
  if (!r) return null
  return <RunResult run={r} onDismiss={() => setHidden((n) => n + 1)} log={<RunLog log={full?.log} />} />
}

function whyNot(v: PackagesView): string | null {
  if (!v.enrolled) return 'No agent is enrolled on this server. Install one from Servers, Add a server, and its updates appear here.'
  if (!v.reported) {
    return "This server's agent is too old to report operating system updates. Update the agent from the Settings tab, and they appear here within a minute."
  }
  if (!v.supported) return `Updates from the console are not available on this server: ${v.reason ?? 'its agent did not say why'}.`
  return null
}

/* ── Summary ─────────────────────────────────────────────────────────────── */

const DAY = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']

export function hhmm(minute: number): string {
  return `${String(Math.floor(minute / 60) % 24).padStart(2, '0')}:${String(minute % 60).padStart(2, '0')}`
}

/** A rule's window, in words: "Sun, Wed 02:00–04:00". */
export function windowText(r: Pick<PackageRule, 'windowDays' | 'windowStartMinute' | 'windowMinutes'>): string {
  const days = r.windowDays.length === 7 ? 'Daily' : r.windowDays.map((d) => DAY[d]).join(', ')
  return `${days} ${hhmm(r.windowStartMinute)}–${hhmm(r.windowStartMinute + r.windowMinutes)}`
}

export const MODE_LABEL: Record<PackageRule['mode'], string> = {
  off: 'Off',
  notify: 'Notify only',
  security: 'Security updates',
  all: 'All updates',
}

/** The window's next start, by the server's clock. */
function serverClock(iso: string, offsetMinutes: number): string {
  const d = new Date(new Date(iso).getTime() + offsetMinutes * 60_000)
  return `${DAY[d.getUTCDay()]} ${hhmm(d.getUTCHours() * 60 + d.getUTCMinutes())}`
}

function Summary({ view: v }: { view: PackagesView }) {
  const r = v.report
  const updates = r?.updates ?? []
  const security = updates.filter((u) => u.security).length || (r?.security_patches ?? 0)
  const kernel = updates.find((u) => u.reboot)
  const auto = v.rule.mode === 'security' || v.rule.mode === 'all'
  return (
    <SimpleGrid cols={{ base: 2, md: 4 }} spacing="sm">
      <Stat label="Updates waiting" value={r ? updates.length : '—'}
        sub={r ? `${r.manager ?? 'package manager'} · checked ${relTime(r.checked_at)}` : 'not looked yet'} />
      <Stat label="Security" value={r ? security : '—'} tone={security > 0 ? 'warn' : 'ok'}
        sub={security > 0 ? 'fix a known issue' : 'none waiting'} />
      <Stat label={auto ? 'Next automatic run' : 'Automatic updates'}
        value={auto ? (v.nextWindow ? serverClock(v.nextWindow, windowOffset(v)) : '—') : MODE_LABEL[v.rule.mode]}
        sub={auto ? `${MODE_LABEL[v.rule.mode].toLowerCase()} · ${windowText(v.rule)}, ${clockLabel(v)}` : 'Settings, Updates turns them on'} />
      {r?.unfinished?.length ? (
        <Stat label="Reboot" tone="warn" value="Not yet" sub="packages are half configured" />
      ) : (
        <Stat label="Reboot" tone={r?.reboot_required || kernel ? 'warn' : 'ok'}
          value={r?.reboot_required ? 'Needed now' : kernel ? 'Will be needed' : 'Not needed'}
          sub={r?.reboot_required ? 'an installed update waits for one' : kernel ? `${kernel.name} ${kernel.available}` : undefined} />
      )}
    </SimpleGrid>
  )
}

/* ── Reboot ──────────────────────────────────────────────────────────────── */

/**
 * dpkg has packages half installed or half configured, as an upgrade that
 * stopped part way leaves them. Rebooting now can leave a server that does
 * not start (a kernel without its initramfs, a boot loader nobody
 * installed), so this takes the place of the reboot button until they are
 * finished, and the agent refuses a reboot meanwhile.
 */
function Unfinished({ packages, view: v, assetId, name, canEdit }: {
  packages: string[]
  view: PackagesView
  assetId: string
  name: string
  canEdit: boolean
}) {
  const grub = packages.includes('grub-pc')
  const [asking, setAsking] = useState(false)
  return (
    <Alert color="rose" p="sm" icon={<IconPower size={18} />} title="Do not reboot this server yet">
      <Stack gap="xs">
        <Text size={FS.body} lh={1.5}>
          An upgrade stopped part way and left {packages.length === 1 ? 'a package' : `${packages.length} packages`} half
          configured: <Code>{packages.join(', ')}</Code>. It may not start again if it reboots like this, so Argus
          will not reboot it until they are finished. On the server:
        </Text>
        <List size="sm" type="ordered" spacing={4}>
          <List.Item>
            Run <Code>sudo dpkg --configure -a</Code>, then <Code>sudo apt-get -f install</Code>, until both finish
            without errors.
          </List.Item>
          {grub && (
            <List.Item>
              If grub-pc is what fails, run <Code>sudo dpkg-reconfigure grub-pc</Code> and tick the disk the server
              boots from.
            </List.Item>
          )}
          <List.Item>If a release upgrade stopped part way, run <Code>sudo apt full-upgrade</Code> to finish it.</List.Item>
          <List.Item>Press Check for updates. Once this goes away, the server can be rebooted.</List.Item>
        </List>
        {canEdit && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" color="rose" variant="white" onClick={() => setAsking(true)}>
              Finish configuring…
            </Button>
            <Text size={FS.meta} c="dimmed">Or let Argus do the first two steps for you.</Text>
          </Group>
        )}
      </Stack>
      {asking && <ConfirmFinish assetId={assetId} name={name} view={v} packages={packages} onClose={() => setAsking(false)} />}
    </Alert>
  )
}

/**
 * An update run on an agent that finishes half-configured packages first:
 * GRUB is given the whole disk the server boots from, then dpkg configures
 * what was left, then anything waiting is installed. It never reboots.
 */
function ConfirmFinish({ assetId, name, view: v, packages, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  packages: string[]
  onClose: () => void
}) {
  const start = useStartPackageRun(assetId)
  const grub = packages.includes('grub-pc')
  const waiting = v.report?.updates?.length ?? 0
  return (
    <Modal opened onClose={onClose} title={<AssetDialogTitle text={`Finish configuring ${name}?`} name={name} hostname={v.hostname} />} size="md">
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          The server runs <Code>dpkg --configure -a</Code> and <Code>apt-get -f install</Code> for{' '}
          <Code>{packages.join(', ')}</Code>.{grub && ' GRUB is first told to install to the whole disk the server boots from, and only that disk.'}
          {waiting > 0 && ` Then the ${waiting} waiting update${waiting === 1 ? ' is' : 's are'} installed.`} The server
          is not rebooted.
        </Text>
        {v.rule.needsApproval && (
          <Alert color="azure" p="xs">
            <Text size={FS.body}><AloneOr kind="runs" what="this run">This server's rule asks for a second admin: the run waits until another admin approves it.</AloneOr></Text>
          </Alert>
        )}
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button loading={start.isPending} onClick={() => void notifyRun(
            () => start.mutateAsync({ mode: 'all', reboot: 'never' }),
            {
              failure: 'Not started',
              success: v.rule.needsApproval
                ? ['Waiting for approval', 'Another admin approves the run before it starts.']
                : ['Finishing asked for', 'The server starts at its next check-in, within 30 seconds.'],
            },
          ).then((ok) => ok && onClose())}>
            Finish configuring
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/**
 * The server says installed updates wait for a reboot: say so where it is
 * seen, with the button that does it.
 */
function RebootNeeded({ view: v, assetId, name, canEdit, busy }: {
  view: PackagesView
  assetId: string
  name: string
  canEdit: boolean
  busy: boolean
}) {
  const [asking, setAsking] = useState(false)
  const why = !canEdit ? 'An admin or owner can reboot it from here.'
    : !v.canReboot ? "This server's agent is too old to reboot from the console. Update the agent from the Settings tab first."
      : busy ? 'It can be rebooted once the run going now has ended.'
        : null
  return (
    <Alert color="amber" p="sm" icon={<IconPower size={18} />} title="This server needs a reboot">
      <Group justify="space-between" align="center" gap="sm" wrap="wrap">
        <Text size={FS.body} lh={1.5} style={{ flex: '1 1 260px' }}>
          Updates are installed and take effect once it restarts.{why ? ` ${why}` : ''}
        </Text>
        {canEdit && v.canReboot && (
          <Button size="sm" color="amber" leftSection={<IconPower size={16} />} disabled={busy}
            onClick={() => setAsking(true)}>
            Reboot now…
          </Button>
        )}
      </Group>
      {asking && <ConfirmReboot assetId={assetId} name={name} view={v} onClose={() => setAsking(false)} />}
    </Alert>
  )
}

function ConfirmReboot({ assetId, name, view: v, onClose }: { assetId: string; name: string; view: PackagesView; onClose: () => void }) {
  const start = useStartPackageRun(assetId)
  return (
    <Modal opened onClose={onClose} title={<AssetDialogTitle text={`Reboot ${name}?`} name={name} hostname={v.hostname} />} size="md">
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          The server restarts now. Sessions to it drop, and what it serves is down until it is back, usually a minute
          or two. Nothing is installed. Argus confirms it came back on a new boot, then looks for updates again.
        </Text>
        {v.rule.needsApproval && (
          <Alert color="azure" p="xs">
            <Text size={FS.body}><AloneOr kind="runs" what="this reboot">This server's rule asks for a second admin: the reboot waits until another admin approves it.</AloneOr></Text>
          </Alert>
        )}
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="rose" leftSection={<IconPower size={16} />} loading={start.isPending} onClick={() => void notifyRun(
            () => start.mutateAsync({ mode: 'reboot', reboot: 'if_needed' }),
            {
              failure: 'Reboot not started',
              success: v.rule.needsApproval
                ? ['Waiting for approval', 'Another admin approves the reboot before it starts.']
                : ['Reboot asked for', 'The server reboots at its next check-in, within 30 seconds.'],
            },
          ).then((ok) => ok && onClose())}>
            Reboot
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/* ── A new release ───────────────────────────────────────────────────────── */

const RELEASE_TOOL: Record<string, string> = {
  'do-release-upgrade': "Ubuntu's own do-release-upgrade, without removing anything the new release no longer ships",
  apt: "Debian's documented way: apt is pointed at the new release, then upgrade and full-upgrade",
  leapp: 'leapp, after its preupgrade check finds nothing that stops it; the upgrade itself runs during the reboot',
}

/**
 * The next major release of the server's operating system: what it is, what
 * stands in the way, and the button that moves the server to it. Only for a
 * release the agent says the server offers, and only when the server is
 * ready: the reasons it is not are the agent's own, each something to fix.
 */
function ReleaseUpgrade({ view: v, release: rel, asset, assetId, name, canEdit, busy }: {
  view: PackagesView
  release: ReleaseInfo
  asset: Asset
  assetId: string
  name: string
  canEdit: boolean
  busy: boolean
}) {
  const [asking, setAsking] = useState(false)
  const [installing, setInstalling] = useState(false)
  const [preparing, setPreparing] = useState(false)
  const [switching, setSwitching] = useState(false)
  // A distribution Argus does not upgrade says nothing here; one it does,
  // without its tool or with upgrades turned off, says what to change.
  if (!rel.next) {
    if (!rel.reason || !rel.tool) return null
    return (
      <Card padding="md">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          <Text span inherit fw={600}>Release upgrades.</Text> {rel.current}: {rel.reason}.
        </Text>
      </Card>
    )
  }
  const blockers = rel.blockers ?? []
  const refused = v.report?.apt_sources?.mirror?.file ? v.report.apt_sources.mirror : undefined
  // What stands in the way and can be cleared from here: the updates waiting
  // for the current release. Held ones too, or the blocker never clears.
  const waiting = (v.report?.updates ?? []).map((u) => u.name)
  const anyHeld = waiting.some((n) => heldBy(n, v.holds))
  const why = !canEdit ? 'An admin or owner can upgrade it from here.'
    : !v.canUpgradeRelease ? "This server's agent is too old to upgrade the operating system. Update the agent from the Settings tab first."
      : busy ? 'It can be upgraded once the run going now has ended.'
        : null
  return (
    <SectionCard title="New release available" icon={IconArrowBigUpLines}
      badge={<Badge size="sm" variant="light" color={blockers.length ? 'amber' : 'azure'}>{rel.next_name}</Badge>}
      description={`${rel.current} can move to ${rel.next_name}.`}
      action={canEdit && v.canUpgradeRelease ? (
        <Button size="compact-sm" leftSection={<IconArrowBigUpLines size={14} />}
          disabled={busy || blockers.length > 0} onClick={() => setAsking(true)}>
          Upgrade to {rel.next_name}…
        </Button>
      ) : undefined}>
      <Stack gap={SP.cozy}>
        {(rel.notes ?? []).map((n) => (
          <Text key={n} size={FS.meta} c="dimmed" lh={1.5}>{n[0]?.toUpperCase() + n.slice(1)}.</Text>
        ))}
        {blockers.length > 0 ? (
          <Alert color="amber" p="xs" title="Not ready yet">
            <Stack gap={SP.cozy}>
              <List size="sm" spacing={4}>
                {blockers.map((b) => <List.Item key={b}>{b[0]?.toUpperCase() + b.slice(1)}.</List.Item>)}
              </List>
              {canEdit && v.canUpgradeRelease && rel.prepare_rabbitmq && (
                <Group gap={SP.cozy} wrap="wrap">
                  <Button size="compact-sm" variant="white" color="amber" leftSection={<IconPackage size={14} />}
                    disabled={busy} onClick={() => setPreparing(true)}>
                    Prepare RabbitMQ…
                  </Button>
                  <Text size={FS.meta} c="dimmed">
                    Argus takes the steps above for you, and the agent looks again when it is done.
                  </Text>
                </Group>
              )}
              {canEdit && waiting.length > 0 && (
                <Group gap={SP.cozy} wrap="wrap">
                  <Button size="compact-sm" variant="white" color="amber" leftSection={<IconPackage size={14} />}
                    disabled={busy} onClick={() => setInstalling(true)}>
                    Install {waiting.length === 1 ? 'it' : `the ${waiting.length} updates`} now
                  </Button>
                  <Text size={FS.meta} c="dimmed">
                    The agent looks again once they are in, and the upgrade button turns on when nothing else is in the way.
                  </Text>
                </Group>
              )}
            </Stack>
          </Alert>
        ) : (
          <Text size={FS.body} lh={1.5}>
            Ready. The upgrade uses {RELEASE_TOOL[rel.tool ?? ''] ?? rel.tool}. The server reboots into the new
            release, and Argus calls it done only once the server says it is on {rel.next_name}.
          </Text>
        )}
        {refused && (
          <MirrorDown mirror={refused} canEdit={canEdit} busy={busy} onSwitch={() => setSwitching(true)}
            then={`Then upgrade to ${rel.next_name} again. Until then, Argus asks ${refused.host} for the file again before an upgrade changes anything, and stops if it still refuses.`} />
        )}
        {v.autoRelease && <AutoReleaseNote auto={v.autoRelease} offset={windowOffset(v)} clock={clockLabel(v)} />}
        {rel.stranded && rel.stranded.count > 0 && (
          <Stranded stranded={rel.stranded} release={rel} asset={asset} canEdit={canEdit} busy={busy} />
        )}
        {why && <Text size={FS.meta} c="dimmed">{why}</Text>}
      </Stack>
      {preparing && <ConfirmRabbitMQ assetId={assetId} name={name} view={v} release={rel} onClose={() => setPreparing(false)} />}
      {asking && <ConfirmRelease assetId={assetId} name={name} view={v} release={rel} onClose={() => setAsking(false)} />}
      {switching && v.report?.apt_sources && (
        <ConfirmSources assetId={assetId} name={name} view={v} src={v.report.apt_sources} onClose={() => setSwitching(false)} />
      )}
      {installing && (
        <ConfirmRun assetId={assetId} name={name} mode={anyHeld ? 'selected' : 'all'} names={waiting} view={v}
          onClose={() => setInstalling(false)} />
      )}
    </SectionCard>
  )
}

/**
 * What the server's rule will do about this release on its own: when, what
 * still stands in the way, or that automatic major upgrades are paused.
 */
function AutoReleaseNote({ auto: a, offset, clock }: { auto: AutoRelease; offset: number; clock: string }) {
  if (a.paused) {
    return (
      <Alert color="rose" p="xs" data-testid="auto-release">
        <Text size={FS.body} lh={1.5}>
          Its rule upgrades it automatically, but automatic major upgrades are paused: the one on {a.paused.hostname}
          {' '}{a.paused.state === 'failed' ? 'failed' : 'was interrupted'} {relTime(a.paused.at)}. An admin resumes them in
          Settings, Updates.
        </Text>
      </Alert>
    )
  }
  const when = a.nextWindow ? `${serverDate(a.nextWindow, offset)}, ${clock}` : 'its next release window'
  const offered = a.offeredAt
    ? <>Offered {relTime(a.offeredAt)}; its rule waits {a.delayDays === 1 ? 'a day' : `${a.delayDays} days`}. </>
    : null
  return (
    <Alert color={a.waiting ? 'amber' : 'azure'} p="xs" data-testid="auto-release" icon={<IconCalendarClock size={16} />}
      title={a.waiting ? 'Upgrades automatically once ready' : `Upgrades automatically: ${when}`}>
      <Text size={FS.body} lh={1.5}>
        {offered}
        {a.waiting
          ? <>Its rule upgrades it to {a.release} on its own, but not yet: {a.waiting}.</>
          : <>Then its rule upgrades it to {a.release} in its release window, if it is still ready.</>}
        {' '}One server at a time in your organization. To keep this one out, give it a tag whose rule upgrades by hand.
      </Text>
    </Alert>
  )
}

/**
 * The UTC offset this server's windows run on: the organization's time zone
 * when it set one, else the server's own clock.
 */
function windowOffset(v: PackagesView): number {
  return v.clockOffsetMinutes ?? v.report?.utc_offset_minutes ?? 0
}

/** Which clock window times are shown on: "server time", "Asia/Jakarta time". */
function clockLabel(v: PackagesView): string {
  return v.timeZone ? `${v.timeZone} time` : 'server time'
}

/** A moment by the clock windows run on, with its date: "Sun 20 Dec 01:00". */
function serverDate(iso: string, offsetMinutes: number): string {
  const d = new Date(new Date(iso).getTime() + offsetMinutes * 60_000)
  const month = d.toLocaleString('en-GB', { month: 'short', timeZone: 'UTC' })
  return `${DAY[d.getUTCDay()]} ${d.getUTCDate()} ${month} ${hhmm(d.getUTCHours() * 60 + d.getUTCMinutes())}`
}

/**
 * What is installed that no apt source offers: the upgrade cannot carry it
 * over, and Ubuntu's upgrader stops rather than remove PostgreSQL packages.
 * The agent sorts out what nothing uses (no database has the extension,
 * nothing preloads it, nothing that stays needs it), and only those are
 * offered for removal, through the same simulated, confirmed removal as the
 * Software tab.
 */
function Stranded({ stranded: st, release: rel, asset, canEdit, busy }: {
  stranded: StrandedPackages
  release: ReleaseInfo
  asset: Asset
  canEdit: boolean
  busy: boolean
}) {
  const [preview, setPreview] = useState<SoftwarePreview | null>(null)
  const ask = usePreviewSoftware(asset.id)
  const unused = st.unused ?? []
  const kept = st.kept ?? []
  const n = (k: number, one: string, many = `${one}s`) => `${k} ${k === 1 ? one : many}`
  const remove = () => void notifyRun(async () => {
    setPreview(await ask.mutateAsync({ action: 'remove', items: unused.map((name) => ({ name })) }))
  }, { failure: 'Could not simulate removing them' })
  return (
    <Alert color={st.protected ? 'amber' : 'gray'} p="xs"
      title={`${n(st.count, 'installed package')} no apt source offers`}>
      <Stack gap={SP.cozy}>
        <Text size={FS.body} lh={1.5}>
          The upgrade cannot carry {st.count === 1 ? 'it' : 'them'} to {rel.next_name}; they usually come from a
          source that was turned off.
          {st.protected ? <> Ubuntu&apos;s upgrader will not remove PostgreSQL packages ({st.protected} of these), so
            it stops before upgrading anything if the new release cannot keep one.</> : null}
        </Text>
        {unused.length > 0 && (
          <Text size={FS.body} lh={1.5}>
            Argus checked that nothing uses {unused.length === 1 ? 'one of them' : `${unused.length} of them`}: no
            database has their extension, nothing preloads their library, and nothing that stays needs them.
          </Text>
        )}
        {canEdit && unused.length > 0 && (
          <Group gap={SP.cozy} wrap="wrap">
            <Button size="compact-sm" variant="white" color="rose" leftSection={<IconPackage size={14} />}
              disabled={busy} loading={ask.isPending} onClick={remove}>
              Remove the {n(unused.length, 'unused package')}…
            </Button>
            <Text size={FS.meta} c="dimmed">
              The server simulates it first and you see every package before anything changes. Configuration is kept.
            </Text>
          </Group>
        )}
        {kept.length > 0 && (
          <details>
            <summary><Text span size={FS.meta} c="dimmed">Kept: {n(kept.length, 'package')} in use, or Argus could not tell</Text></summary>
            <List size="sm" spacing={2} mt={4}>
              {kept.map((k) => <List.Item key={k.name}><Text span inherit ff="monospace">{k.name}</Text>: {k.why}</List.Item>)}
            </List>
          </details>
        )}
      </Stack>
      {preview && <ConfirmPreview asset={asset} preview={preview} apps={[]} onClose={() => setPreview(null)} />}
    </Alert>
  )
}

/**
 * Preparing RabbitMQ for the next Ubuntu release, as Ubuntu's upgrader
 * requires: what the agent does, what it cannot take back, and the server's
 * name typed to confirm.
 */
function ConfirmRabbitMQ({ assetId, name, view: v, release: rel, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  release: ReleaseInfo
  onClose: () => void
}) {
  const start = useStartPackageRun(assetId)
  const [typed, setTyped] = useState('')
  const short = v.hostname.split('.')[0] ?? v.hostname
  const confirmed = typed.trim() === short || typed.trim() === v.hostname
  return (
    <Modal opened onClose={onClose} title={<AssetDialogTitle text={`Prepare RabbitMQ on ${name}?`} name={name} hostname={v.hostname} />} size="lg">
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          Ubuntu&apos;s upgrader will not move this server to {rel.next_name} until RabbitMQ is on 3.13 with all its
          feature flags enabled. The agent does what Ubuntu&apos;s guide says, on this server only:
        </Text>
        <List size="sm" spacing={4} type="ordered">
          <List.Item>Checks this node is not part of a cluster. A cluster is upgraded one node at a time, by hand.</List.Item>
          <List.Item>Keeps RabbitMQ&apos;s definitions (users, vhosts, queues, policies) in a file on the server.</List.Item>
          <List.Item>Adds Canonical&apos;s RabbitMQ 3.13 PPA and upgrades RabbitMQ from it. The broker restarts, so clients reconnect.</List.Item>
          <List.Item>Enables every stable feature flag, then checks the upgrader would now let the server by.</List.Item>
        </List>
        <Alert color="amber" p="xs">
          <Text size={FS.body} lh={1.5}>
            Feature flags cannot be turned off again, and RabbitMQ cannot go back to 3.12 afterwards. Take a backup or
            snapshot of the server first. The definitions file holds no messages.
          </Text>
        </Alert>
        {v.rule.needsApproval && (
          <Alert color="azure" p="xs">
            <Text size={FS.body}><AloneOr kind="runs" what="this">This server's rule asks for a second admin: it waits until another admin approves it.</AloneOr></Text>
          </Alert>
        )}
        <TextInput label="Type the server name to confirm" placeholder={short} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="rose" leftSection={<IconPackage size={16} />} disabled={!confirmed}
            loading={start.isPending} onClick={() => void notifyRun(
              () => start.mutateAsync({ mode: 'prepare_rabbitmq', reboot: 'never' }),
              {
                failure: 'RabbitMQ not prepared',
                success: v.rule.needsApproval
                  ? ['Waiting for approval', 'Another admin approves it before it starts.']
                  : ['Preparing RabbitMQ', 'The server starts at its next check-in, within 30 seconds.'],
              },
            ).then((ok) => ok && onClose())}>
            Prepare RabbitMQ
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function ConfirmRelease({ assetId, name, view: v, release: rel, onClose }: {
  assetId: string
  name: string
  view: PackagesView
  release: ReleaseInfo
  onClose: () => void
}) {
  const start = useStartPackageRun(assetId)
  const [typed, setTyped] = useState('')
  const short = v.hostname.split('.')[0] ?? v.hostname
  const confirmed = typed.trim() === short || typed.trim() === v.hostname
  return (
    <Modal opened onClose={onClose} title={<AssetDialogTitle text={`Upgrade ${name} to ${rel.next_name}?`} name={name} hostname={v.hostname} />} size="lg">
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          {rel.current} becomes {rel.next_name}. Every package moves to the new release, then the server reboots into
          it. Expect it to be busy for an hour or more; what it serves may stop working part way, and sessions to it
          drop at the reboot. Once it starts it cannot be stopped or undone from here, so take a backup or snapshot
          of the server first.
        </Text>
        <List size="sm" spacing={4}>
          <List.Item>The upgrade uses {RELEASE_TOOL[rel.tool ?? ''] ?? rel.tool}.</List.Item>
          <List.Item>Configuration files changed on the server are kept, including the SSH settings that send logins through Argus.</List.Item>
          <List.Item>Holds do not apply: a new release replaces every package.</List.Item>
          <List.Item>
            After the reboot the agent checks the server is on {rel.next_name}, and installs again what it uses there
            (the SSH server, the database clients) if the upgrade took it away.
          </List.Item>
        </List>
        {v.rule.needsApproval && (
          <Alert color="azure" p="xs">
            <Text size={FS.body}><AloneOr kind="runs" what="this upgrade">This server's rule asks for a second admin: the upgrade waits until another admin approves it.</AloneOr></Text>
          </Alert>
        )}
        <TextInput label="Type the server name to confirm" placeholder={short} value={typed}
          onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" />
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="rose" leftSection={<IconArrowBigUpLines size={16} />} disabled={!confirmed}
            loading={start.isPending} onClick={() => void notifyRun(
              () => start.mutateAsync({ mode: 'release_upgrade', release: rel.next, reboot: 'if_needed' }),
              {
                failure: 'Upgrade not started',
                success: v.rule.needsApproval
                  ? ['Waiting for approval', 'Another admin approves the upgrade before it starts.']
                  : ['Upgrade asked for', 'The server starts at its next check-in, within 30 seconds.'],
              },
            ).then((ok) => ok && onClose())}>
            Upgrade to {rel.next_name}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/* ── The package list ────────────────────────────────────────────────────── */

/** Whether a hold pattern names a package, as the agent matches it. */
export function heldBy(name: string, holds: string[]): string | undefined {
  const base = name.split('.')[0] ?? name
  return holds.find((h) => {
    const re = new RegExp(`^${h.replace(/[.+^${}()|[\]\\]/g, '\\$&').replace(/\*/g, '.*').replace(/\?/g, '.')}$`)
    return re.test(name) || re.test(base)
  })
}

type Filter = 'all' | 'security' | 'held'

/**
 * Sources apt could not reach on its last look. The look went on with the
 * rest, so updates, installs and release upgrades still go ahead; what came
 * from these sources is not updated until they answer again or are turned off.
 */
function Unreachable({ sources, canEdit, busy, onTurnOff }: {
  sources: AptUnreachable[]
  canEdit: boolean
  busy: boolean
  onTurnOff: () => void
}) {
  const movable = sources.filter((u) => u.movable)
  const one = sources.length === 1
  return (
    <Box px="md" pt="sm">
      <Alert color="amber" p="xs" icon={<IconAlertTriangle size={16} />}
        title={one ? `apt could not reach ${sources[0]?.host}` : `apt could not reach ${sources.length} of its sources`}>
        <Stack gap={SP.cozy}>
          {sources.map((u) => (
            <Text key={u.host} size={FS.meta} lh={1.5} style={{ overflowWrap: 'anywhere' }}>
              {one ? null : <b>{u.host}: </b>}{inSentence(u.why) || 'no answer'}
              {u.file ? <>, listed in <Code>/etc/apt/{u.file}</Code></> : null}.
              {!u.movable && u.why_not ? <Text span size={FS.meta} c="dimmed"> Not offered here: {inSentence(u.why_not)}.</Text> : null}
            </Text>
          ))}
          <Text size={FS.meta} lh={1.5}>
            The other sources were read, so the list below, installs and release upgrades go ahead without
            {one ? ' it' : ' them'}. What came from {one ? 'it' : 'them'} gets no updates until {one ? 'it answers' : 'they answer'} again
            {movable.length > 0 ? ' or is turned off' : ''}.
          </Text>
          {canEdit && movable.length > 0 && (
            <Group gap={SP.cozy} wrap="wrap">
              <Button size="compact-sm" variant="default" leftSection={<IconFolderOff size={14} />} disabled={busy}
                title={busy ? 'Once the run going now has ended' : undefined} onClick={onTurnOff}>
                {movable.length === 1 ? `Turn off ${movable[0]?.host}…` : `Turn off ${movable.length} sources…`}
              </Button>
              <Text size={FS.meta} c="dimmed">A copy is kept, so it can be put back.</Text>
            </Group>
          )}
        </Stack>
      </Alert>
    </Box>
  )
}

function MirrorDown({ mirror: m, canEdit, busy, onSwitch, then }: {
  mirror: AptMirror
  canEdit: boolean
  busy: boolean
  onSwitch: () => void
  /** What to do once switched, for a mirror that refused a file an upgrade needed. */
  then?: string
}) {
  const files = <>
    <Code>/etc/apt/{m.files[0]}</Code>{m.files.length > 1 ? ` and ${m.files.length - 1} more` : ''}
  </>
  return (
    <Box px={then ? 0 : 'md'} pt={then ? 0 : 'sm'}>
      <Alert color="amber" p="xs" icon={<IconAlertTriangle size={16} />} data-testid="mirror-alert"
        title={m.file ? `The mirror ${m.host} refused a file the upgrade needs` : `The mirror ${m.host} is not answering`}>
        <Stack gap={SP.cozy}>
          {m.file ? (
            <Text size={FS.meta} lh={1.5} style={{ overflowWrap: 'anywhere' }}>
              {m.refused_at ? <>On {absTime(m.refused_at)}, the </> : 'The '}upgrade could not download
              {' '}<Code>{m.file}</Code>: {m.host} answered {inSentence(m.why)}, while {m.to} has it. That is the
              {' '}mirror, not this server&apos;s Internet connection, and nothing was changed. apt can use {m.to}
              {' '}instead; switching is a lasting change to {files}.{then ? ` ${then}` : ''}
            </Text>
          ) : (
            <Text size={FS.meta} lh={1.5} style={{ overflowWrap: 'anywhere' }}>
              apt said: {inSentence(m.why)}. {m.to} answers, so apt can use it instead. Mirrors often come back by
              {' '}themselves; switching is a lasting change to {files}.
            </Text>
          )}
          {canEdit && (
            <Group gap={SP.cozy} wrap="wrap">
              <Button size="compact-sm" variant={then ? 'white' : 'default'} color={then ? 'amber' : undefined}
                disabled={busy} title={busy ? 'Once the run going now has ended' : undefined} onClick={onSwitch}>
                Use {m.to}…
              </Button>
              <Text size={FS.meta} c="dimmed">A copy is kept, so it can be put back.</Text>
            </Group>
          )}
        </Stack>
      </Alert>
    </Box>
  )
}

/** What the repository serves, and what a run does with the entry. */
function refusedFix(r: AptRefused): ReactNode {
  const at = r.address ? <>That is not where its repository is: that is <Code>{r.address}</Code>, which </> : 'It '
  if (r.action === 'point') {
    return r.want === r.release || !r.release
      ? <>{at}serves {r.want}, the release this server runs.</>
      : <>{at}does not serve {r.release} yet; the newest release it serves is {r.want}.</>
  }
  if (r.action === 'off') return 'It serves none of the releases Argus asked it for, so it can only be turned off until it does.'
  return null
}

/**
 * Third-party sources apt refused because their repository has no Release
 * file for the release the entry names, as a release upgrade leaves them.
 * The look went on with the rest; Argus asked each repository what it does
 * serve, and a run points the entry there or turns it off.
 */
function Refused({ sources, canEdit, busy, onFix }: {
  sources: AptRefused[]
  canEdit: boolean
  busy: boolean
  onFix: () => void
}) {
  const fixable = sources.filter((r) => r.action)
  const one = sources.length === 1
  const only = fixable.length === 1 ? fixable[0] : undefined
  const label = !only ? `Fix ${fixable.length} sources…`
    : only.action === 'point' ? `Point ${only.host} at ${only.want}…` : `Turn off ${only.host}…`
  return (
    <Box px="md" pt="sm">
      <Alert color="amber" p="xs" icon={<IconAlertTriangle size={16} />}
        title={one ? `apt skipped ${sources[0]?.host}` : `apt skipped ${sources.length} of its sources`}>
        <Stack gap={SP.cozy}>
          {sources.map((r) => (
            <Text key={r.uri} size={FS.meta} lh={1.5} style={{ overflowWrap: 'anywhere' }}>
              <Code>{r.uri}</Code> has no {r.suites.join(', ')} release for apt
              {r.file ? <>, as <Code>/etc/apt/{r.file}</Code> names it</> : null}. {refusedFix(r)}
              {!r.action && r.why_not ? <Text span size={FS.meta} c="dimmed"> Not offered here: {inSentence(r.why_not)}.</Text> : null}
            </Text>
          ))}
          <Text size={FS.meta} lh={1.5}>
            The other sources were read, so the list below, installs and release upgrades go ahead without
            {one ? ' it' : ' them'}. What came from {one ? 'it' : 'them'} gets no updates until {one ? 'it is' : 'they are'} fixed.
          </Text>
          {canEdit && fixable.length > 0 && (
            <Group gap={SP.cozy} wrap="wrap">
              <Button size="compact-sm" variant="default" leftSection={<IconRefresh size={14} />} disabled={busy}
                title={busy ? 'Once the run going now has ended' : undefined} onClick={onFix}>
                {label}
              </Button>
              <Text size={FS.meta} c="dimmed">A copy is kept, and the file is put back if apt still refuses it.</Text>
            </Group>
          )}
        </Stack>
      </Alert>
    </Box>
  )
}

/** What was wrong with the key, in words. */
export function keyProblemText(u: AptUnsigned): string {
  switch (u.problem) {
    case 'missing': return 'apt does not have the key it is signed with'
    case 'expired': return 'the key it is signed with has expired in apt\'s copy'
    case 'revoked': return 'the key it is signed with is revoked'
    case 'weak': return 'apt no longer accepts how the key it is signed with was made'
    default: return 'apt could not check its signature'
  }
}

/**
 * Third-party sources apt would not read because it could not check their
 * signature, as Docker's on 2026-12-07. The look went on with the rest; a
 * run installs the vendor's current key where Argus knows where it is
 * published, or turns the source off.
 */
function Unsigned({ sources, canEdit, busy, onFix }: {
  sources: AptUnsigned[]
  canEdit: boolean
  busy: boolean
  onFix: () => void
}) {
  const fixable = sources.filter((u) => u.action)
  const one = sources.length === 1
  const only = fixable.length === 1 ? fixable[0] : undefined
  const label = !only ? `Fix ${fixable.length} sources…`
    : only.action === 'key' ? `Install ${only.host}'s key…` : `Turn off ${only.host}…`
  return (
    <Box px="md" pt="sm">
      <Alert color="amber" p="xs" icon={<IconAlertTriangle size={16} />}
        title={one ? `apt skipped ${sources[0]?.host}: its signature could not be checked`
          : `apt skipped ${sources.length} sources whose signature it could not check`}>
        <Stack gap={SP.cozy}>
          {sources.map((u) => (
            <Text key={u.uri} size={FS.meta} lh={1.5} style={{ overflowWrap: 'anywhere' }}>
              <Code>{u.uri} {u.suite}</Code>: {keyProblemText(u)}
              {u.keys?.length ? <> (key <Code>{u.keys.join(', ')}</Code>)</> : null}
              {u.file ? <>, as <Code>/etc/apt/{u.file}</Code> lists it{u.signed_by ? <>, trusting <Code>{u.signed_by}</Code></> : null}</> : null}.
              {u.action === 'key' && <> Argus can install {u.host}&apos;s current key from <Code>{u.key_url}</Code>, and only if it holds the key apt asked for.</>}
              {u.action === 'off' && <> Argus does not know where {u.host} publishes its key, so it can only turn the source off.</>}
              {!u.action && u.why_not ? <Text span size={FS.meta} c="dimmed"> Not offered here: {inSentence(u.why_not)}.</Text> : null}
              {u.why ? <Text span size={FS.meta} c="dimmed" display="block">apt said: {u.why}</Text> : null}
            </Text>
          ))}
          <Text size={FS.meta} lh={1.5}>
            The other sources were read, so the operating system&apos;s own updates below, installs and release upgrades
            {' '}go ahead without {one ? 'it' : 'them'}. What came from {one ? 'it' : 'them'} gets no updates until {one ? 'it is' : 'they are'} fixed.
          </Text>
          {canEdit && fixable.length > 0 && (
            <Group gap={SP.cozy} wrap="wrap">
              <Button size="compact-sm" variant="default" leftSection={<IconKey size={14} />} disabled={busy}
                title={busy ? 'Once the run going now has ended' : undefined} onClick={onFix}>
                {label}
              </Button>
              <Text size={FS.meta} c="dimmed">Copies are kept, and both are put back if apt still cannot check it.</Text>
            </Group>
          )}
        </Stack>
      </Alert>
    </Box>
  )
}

function Packages({ view: v, assetId, name, canEdit, busy }: {
  view: PackagesView
  assetId: string
  name: string
  canEdit: boolean
  busy: boolean
}) {
  const check = useCheckPackages(assetId)
  const updates = useMemo(() => v.report?.updates ?? [], [v.report])
  const held = useMemo(() => new Map(updates.map((u) => [u.name, heldBy(u.name, v.holds)])), [updates, v.holds])
  // Ticked: everything waiting but the held and the newly pulled in.
  const [picked, setPicked] = useState<Set<string> | null>(null)
  const chosen = picked ?? new Set(updates.filter((u) => !held.get(u.name) && !u.new).map((u) => u.name))
  const [filter, setFilter] = useState<Filter>('all')
  const [confirm, setConfirm] = useState<null | { mode: 'all' | 'security' | 'selected'; names: string[] }>(null)
  const offered = v.report?.apt_sources?.mirror
  // A file refused during an upgrade is said on the release card, beside
  // the button it stopped.
  const mirror = offered?.file && v.report?.release?.next ? undefined : offered
  const unreachable = v.report?.apt_sources?.unreachable ?? []
  const refused = v.report?.apt_sources?.refused ?? []
  const unsigned = v.report?.apt_sources?.unsigned ?? []
  const [turningOff, setTurningOff] = useState(false)

  const shown = updates.filter((u) =>
    filter === 'security' ? u.security : filter === 'held' ? Boolean(held.get(u.name)) : true)
  const security = updates.filter((u) => u.security && !held.get(u.name) && !u.new)
  const heldCount = updates.filter((u) => held.get(u.name)).length
  const looking = v.checking || v.checkAsked
  const toggle = (name: string, on: boolean) => {
    const next = new Set(chosen)
    if (on) next.add(name)
    else next.delete(name)
    setPicked(next)
  }
  const allChosen = updates.length > 0 && updates.every((u) => chosen.has(u.name))
  const chosenList = updates.filter((u) => chosen.has(u.name)).map((u) => u.name)
  // Exactly what "all" would install: then say all, so the agent installs
  // what is waiting when it gets there rather than this list.
  const everythingDefault = chosenList.length > 0 &&
    chosenList.length === updates.filter((u) => !held.get(u.name) && !u.new).length &&
    chosenList.every((n) => !held.get(n))

  const actions = (
    <Group gap={SP.cozy} wrap="wrap">
      {canEdit && v.rule.mode !== 'off' && (
        <Button size="compact-sm" variant="default" leftSection={looking ? <Loader size={12} /> : <IconRefresh size={14} />}
          disabled={looking} onClick={() => void notifyRun(() => check.mutateAsync(), {
            failure: 'Could not ask the server to look',
            success: ['Looking for updates', 'The agent refreshes its package lists at its next check-in.'],
          })}>
          {looking ? 'Looking…' : 'Check now'}
        </Button>
      )}
      {canEdit && security.length > 0 && (
        <Button size="compact-sm" variant="default" disabled={busy}
          onClick={() => setConfirm({ mode: 'security', names: security.map((u) => u.name) })}>
          Security only
        </Button>
      )}
      {canEdit && updates.length > 0 && (
        <Button size="compact-sm" disabled={busy || chosenList.length === 0}
          onClick={() => setConfirm({ mode: everythingDefault ? 'all' : 'selected', names: chosenList })}>
          Update {chosenList.length} package{chosenList.length === 1 ? '' : 's'}
        </Button>
      )}
    </Group>
  )

  return (
    <SectionCard title="Waiting to install" icon={IconPackage} flush action={actions}
      description={v.report?.error
        ? <Text span size={FS.meta} c="rose">The last look failed: {inSentence(v.report.error)}. This list is from the look before.</Text>
        : v.report?.apt_stopped
        ? <Text span size={FS.meta} c="dimmed">apt was stuck, so before looking {inSentence(v.report.apt_stopped)}.</Text>
        : undefined}>
      {mirror && (
        <MirrorDown mirror={mirror} canEdit={canEdit} busy={busy} onSwitch={() => setTurningOff(true)} />
      )}
      {unreachable.length > 0 && (
        <Unreachable sources={unreachable} canEdit={canEdit} busy={busy} onTurnOff={() => setTurningOff(true)} />
      )}
      {refused.length > 0 && (
        <Refused sources={refused} canEdit={canEdit} busy={busy} onFix={() => setTurningOff(true)} />
      )}
      {unsigned.length > 0 && (
        <Unsigned sources={unsigned} canEdit={canEdit} busy={busy} onFix={() => setTurningOff(true)} />
      )}
      {turningOff && v.report?.apt_sources && (
        <ConfirmSources assetId={assetId} name={name} view={v} src={v.report.apt_sources} onClose={() => setTurningOff(false)} />
      )}
      {updates.length === 0 ? (
        <Box p="md">
          <Text size={FS.body} c="dimmed">
            {v.report?.error ? 'Nothing was waiting at the last look that worked.'
              : v.report ? unreachable.length + refused.length + unsigned.length > 0
                ? 'Nothing to install from the sources apt could read.'
                : 'Nothing to install. This server is up to date.'
              : looking
              ? 'Looking for updates…'
              : 'The agent has not looked for updates yet. It does every six hours while updates are on for this server.'}
          </Text>
        </Box>
      ) : (
        <>
          <Group px="md" py="xs" justify="space-between" wrap="wrap" gap="xs">
            <SegmentedControl size="xs" value={filter} onChange={(f) => setFilter(f as Filter)} data={[
              { value: 'all', label: `All ${updates.length}` },
              { value: 'security', label: `Security ${updates.filter((u) => u.security).length}` },
              { value: 'held', label: `Held ${heldCount}` },
            ]} />
            {canEdit && (
              <Text size={FS.meta} c="dimmed">{chosenList.length} of {updates.length} selected</Text>
            )}
          </Group>
          <ScrollArea type="auto">
            <Table verticalSpacing={6} fz="sm" miw={640}>
              <Table.Thead>
                <Table.Tr>
                  {canEdit && (
                    <Table.Th w={36}>
                      <Checkbox size="xs" aria-label="Select every package" checked={allChosen}
                        indeterminate={!allChosen && chosen.size > 0}
                        onChange={(e) => setPicked(e.currentTarget.checked ? new Set(updates.map((u) => u.name)) : new Set())} />
                    </Table.Th>
                  )}
                  <Table.Th>Package</Table.Th>
                  <Table.Th>Installed → available</Table.Th>
                  <Table.Th>Notes</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {shown.map((u) => (
                  <PackageRow key={u.name} u={u} hold={held.get(u.name)} canEdit={canEdit}
                    checked={chosen.has(u.name)} onToggle={(on) => toggle(u.name, on)} />
                ))}
              </Table.Tbody>
            </Table>
          </ScrollArea>
        </>
      )}
      {confirm && (
        <ConfirmRun assetId={assetId} name={name} mode={confirm.mode} names={confirm.names}
          view={v} onClose={() => setConfirm(null)} />
      )}
    </SectionCard>
  )
}

function PackageRow({ u, hold, canEdit, checked, onToggle }: {
  u: PackageUpdate
  hold: string | undefined
  canEdit: boolean
  checked: boolean
  onToggle: (on: boolean) => void
}) {
  return (
    <Table.Tr style={hold ? { opacity: 0.7 } : undefined}>
      {canEdit && (
        <Table.Td>
          <Checkbox size="xs" aria-label={`Install ${u.name}`} checked={checked}
            onChange={(e) => onToggle(e.currentTarget.checked)} />
        </Table.Td>
      )}
      <Table.Td><Text size="sm" fw={600} ff="monospace">{u.name}</Text></Table.Td>
      <Table.Td>
        <Text size={FS.meta} ff="monospace" c="dimmed">
          {u.installed ? `${u.installed} → ` : 'new · '}<Text span inherit c="var(--mantine-color-text)">{u.available}</Text>
        </Text>
      </Table.Td>
      <Table.Td>
        <Group gap={SP.tight} wrap="wrap">
          {u.security && <Badge size="xs" variant="light" color="rose">Security</Badge>}
          {hold && <Badge size="xs" variant="light" color="slate">Held · {hold}</Badge>}
          {u.reboot && <Badge size="xs" variant="light" color="amber">Reboot</Badge>}
          {u.new && <Badge size="xs" variant="light" color="slate">New dependency</Badge>}
          {u.origin && <Text size={FS.micro} c="dimmed">{u.origin}</Text>}
        </Group>
      </Table.Td>
    </Table.Tr>
  )
}

function ConfirmRun({ assetId, name, mode, names, view: v, onClose }: {
  assetId: string
  name: string
  mode: 'all' | 'security' | 'selected'
  names: string[]
  view: PackagesView
  onClose: () => void
}) {
  const start = useStartPackageRun(assetId)
  const updates = v.report?.updates ?? []
  const kernel = updates.some((u) => names.includes(u.name) && u.reboot)
  const [reboot, setReboot] = useState<PackageReboot>(v.rule.reboot)
  const what = mode === 'security' ? `${names.length} security update${names.length === 1 ? '' : 's'}`
    : mode === 'all' ? `all ${names.length} waiting update${names.length === 1 ? '' : 's'}`
      : `${names.length} package${names.length === 1 ? '' : 's'}`
  const heldPicked = mode === 'selected' ? names.filter((n) => heldBy(n, v.holds)) : []
  return (
    <Modal opened onClose={onClose} title={<AssetDialogTitle text={`Install ${what} on ${name}?`} name={name} hostname={v.hostname} />} size="md">
      <Stack gap="sm">
        <Text size={FS.body} lh={1.5}>
          The server refreshes its package lists, installs {mode === 'selected' ? 'the packages picked' : 'what is waiting then'},
          and restarts the services still using replaced files. Changed configuration files are kept as they are. The
          run goes on if the agent restarts or the connection drops, and cannot be stopped half way once it starts.
        </Text>
        {heldPicked.length > 0 && (
          <Alert color="amber" p="xs">
            <Text size={FS.body}>Picked by hand although held: {heldPicked.join(', ')}. They are installed this time.</Text>
          </Alert>
        )}
        {v.rule.needsApproval && (
          <Alert color="azure" p="xs">
            <Text size={FS.body}><AloneOr kind="runs" what="this run">This server's rule asks for a second admin: the run waits until another admin approves it.</AloneOr></Text>
          </Alert>
        )}
        <Radio.Group label="If an update needs a reboot" value={reboot} onChange={(x) => setReboot(x as PackageReboot)}>
          <Stack gap={SP.cozy} mt={SP.snug}>
            <Radio value="if_needed" label="Reboot at the end of the run" description={kernel ? 'A new kernel is in this run.' : undefined} />
            <Radio value="never" label="Do not reboot; tell me it is needed" />
          </Stack>
        </Radio.Group>
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button loading={start.isPending} onClick={() => void notifyRun(
            () => start.mutateAsync({ mode, reboot, ...(mode === 'selected' ? { packages: names } : {}) }),
            {
              failure: 'Updates not started',
              success: v.rule.needsApproval
                ? ['Waiting for approval', 'Another admin approves the run before it starts.']
                : ['Updates asked for', 'The server starts at its next check-in, within 30 seconds.'],
            },
          ).then((ok) => ok && onClose())}>
            Install {what}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/* ── A run going ─────────────────────────────────────────────────────────── */

const RELEASE_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'preflight', label: 'Check the server is ready', detail: 'and that it still offers the release approved' },
  { key: 'catchup', label: 'Install what the current release still has waiting', detail: 'apt full-upgrade, phased updates included, before the upgrader runs' },
  { key: 'upgrade', label: 'Upgrade every package', detail: 'changed configuration files are kept as they are' },
  { key: 'reboot', label: 'Reboot into the new release', detail: 'Argus confirms the server is on it once it is back' },
]

const POSTGRES_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'preflight', label: 'Check it can go ahead', detail: 'and that the server still offers what was approved' },
  { key: 'backup', label: 'Back up the cluster', detail: 'pg_dumpall to /var/backups/postgresql' },
  { key: 'install', label: 'Install the new version', detail: 'the server and its extensions' },
  { key: 'drop_empty', label: 'Drop the empty new cluster', detail: 'the one the package made, only if empty' },
  { key: 'upgrade', label: 'Upgrade the cluster', detail: 'pg_upgradecluster; it is down until this ends' },
  { key: 'verify', label: 'Check it answers', detail: 'on its usual port' },
  { key: 'analyze', label: 'Refresh statistics', detail: 'vacuumdb --analyze-in-stages' },
]

const DROP_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'preflight', label: 'Check it is stopped and replaced', detail: 'a newer cluster of the same name runs' },
  { key: 'drop', label: 'Drop the old cluster', detail: 'pg_dropcluster deletes its data' },
  { key: 'remove', label: 'Remove its packages', detail: 'only if apt would remove nothing else' },
]

const SOURCES_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'preflight', label: "Read apt's sources", detail: 'and check they are as they were shown' },
  { key: 'mirror', label: 'Point apt at the main archive', detail: 'put back if apt cannot read it' },
  { key: 'move', label: 'Move aside what apt ignores', detail: 'to /var/backups/argus-apt-sources' },
  { key: 'pgdg', label: 'Point apt.postgresql.org at this release', detail: 'put back if apt cannot read it' },
]

const REINDEX_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'preflight', label: 'Find the databases', detail: 'whose collation version is not the system\'s' },
  { key: 'reindex', label: 'Rebuild every index', detail: 'reindexdb --concurrently; the databases stay usable' },
  { key: 'refresh', label: 'Record the new version', detail: 'only once every index is rebuilt' },
]

const OWN_STEPS: Partial<Record<PackageRun['mode'], typeof STEPS>> = {
  postgres_upgrade: POSTGRES_STEPS, postgres_drop_old: DROP_STEPS, apt_sources_fix: SOURCES_STEPS,
  postgres_reindex: REINDEX_STEPS,
}

const REBOOT_STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'reboot', label: 'Reboot', detail: 'the server restarts; Argus confirms it came back on a new boot' },
]

const STEPS: { key: string; label: string; detail: string }[] = [
  { key: 'refresh', label: 'Refresh package lists', detail: 'and work out what to install' },
  { key: 'install', label: 'Install', detail: 'changed configuration files are kept as they are' },
  { key: 'services', label: 'Restart services', detail: 'those still using replaced files' },
  { key: 'reboot', label: 'Reboot', detail: 'only if asked, and only if an update needs it' },
]

/** "17/main:19" as people say it: "17 main to 19". */
export function pgTarget(t: string | undefined): string {
  if (!t) return 'PostgreSQL'
  const [cl, to] = t.split(':')
  return `${(cl ?? '').replace('/', ' ')}${to ? ` to ${to}` : ''}`
}

export function runTitle(r: PackageRun): string {
  if (r.mode === 'reboot') return 'Reboot'
  if (r.mode === 'release_upgrade') return `Release upgrade · to ${r.release ?? 'the next release'}`
  if (r.mode === 'prepare_rabbitmq') return 'Prepare RabbitMQ for the next release'
  if (r.mode === 'postgres_upgrade') return `Upgrade PostgreSQL · ${pgTarget(r.target)}`
  if (r.mode === 'postgres_drop_old') return `Remove old PostgreSQL · ${pgTarget(r.target)}`
  if (r.mode === 'apt_sources_fix') return "Fix apt's sources"
  if (r.mode === 'postgres_reindex') return `Rebuild PostgreSQL's indexes · ${pgTarget(r.target)}`
  if (r.mode === 'script') return `Script · ${r.scriptName ?? ''}`
  if (r.mode === 'install' || r.mode === 'remove') {
    const names = (r.items ?? []).map((i) => i.name)
    return `${r.mode === 'install' ? 'Install' : 'Remove'} · ${names.length <= 3 ? names.join(', ') : `${names.length} packages`}`
  }
  const what = r.mode === 'all' ? 'all updates' : r.mode === 'security' ? 'security updates'
    : r.packages.length <= 3 ? r.packages.join(', ') : `${r.packages.length} packages`
  return `${r.trigger === 'automatic' ? 'Automatic' : 'Manual'} · ${what}`
}

const STATE: Record<PackageRun['state'], { label: string; color: string }> = {
  awaiting_approval: { label: 'Waiting for approval', color: 'amber' },
  waiting: { label: 'Queued', color: 'slate' },
  queued: { label: 'Starting', color: 'azure' },
  running: { label: 'Running', color: 'azure' },
  rebooting: { label: 'Rebooting', color: 'azure' },
  done: { label: 'Done', color: 'teal' },
  failed: { label: 'Failed', color: 'rose' },
  interrupted: { label: 'Interrupted', color: 'rose' },
  cancelled: { label: 'Cancelled', color: 'slate' },
  denied: { label: 'Denied', color: 'slate' },
}

export function RunState({ state }: { state: PackageRun['state'] }) {
  const s = STATE[state]
  return <Badge size="sm" variant="light" color={s.color}>{s.label}</Badge>
}

function ActiveRun({ run: r, canEdit, heardAt, expectedMs }: { run: PackageRun; canEdit: boolean; heardAt?: string | null; expectedMs?: number | null }) {
  const started = r.state === 'running' || r.state === 'rebooting'
  const { data: full } = useQuery(packageRunQuery(r.id, started))
  const t = useTicker()
  const times = stepTimes(full ?? r, t)
  const going = r.startedAt ? clock(t - Date.parse(r.startedAt)) : null
  const reboot = r.mode === 'reboot'
  const release = r.mode === 'release_upgrade'
  const own = OWN_STEPS[r.mode]
  const steps = own ?? (reboot ? REBOOT_STEPS : release ? RELEASE_STEPS : STEPS)
  const at = steps.findIndex((s) => s.key === (r.state === 'rebooting' || reboot ? 'reboot' : r.step))
  return (
    <SectionCard title={own ? runTitle(r) : reboot ? 'Reboot' : release ? 'Release upgrade' : 'Update run'}
      icon={reboot ? IconPower : release ? IconArrowBigUpLines : IconPackage}
      badge={<Group gap={SP.snug} wrap="nowrap"><RunState state={r.state} />{started && going && <Text size={FS.meta} c="dimmed" data-testid="run-elapsed">{going}</Text>}
        {started && <TimeLeft startedAt={r.startedAt} expectedMs={expectedMs} prefix="· " size={FS.meta}
          unknown="No run like this has finished in your organization yet, so there is nothing to go by. The next one will have an estimate." />}</Group>}
      description={reboot || release || own
        ? `${release ? `To ${r.release ?? 'the next release'} · ` : ''}${r.trigger === 'automatic' ? 'Started by its rule' : `Asked by ${r.requestedBy}`} ${relTime(r.requestedAt)}`
        : `${runTitle(r)} · ${r.trigger === 'automatic' ? 'started by its rule' : `asked by ${r.requestedBy}`} ${relTime(r.requestedAt)}${r.reboot === 'if_needed' ? ' · reboot if needed' : ''}`}
      action={<RunActions run={r} canEdit={canEdit} />}>
      {!started ? (
        <Text size={FS.body} c="dimmed" lh={1.5}>
          {r.state === 'awaiting_approval' ? 'Another admin approves this run before the server is asked to start it.'
            : r.state === 'waiting' ? 'Servers in this batch go one at a time; this one goes when the one before it is done.'
              : reboot ? 'Asked. The server reboots at its next check-in, within 30 seconds.'
                : release ? 'Asked. The server starts the upgrade at its next check-in, within 30 seconds.'
                : 'Asked. The server starts at its next check-in, within 30 seconds.'}
        </Text>
      ) : (
        <SimpleGrid cols={{ base: 1, md: 2 }} spacing="md">
          <Stack gap={SP.cozy}>
            <LastHeard heardAt={heardAt} rebooting={r.state === 'rebooting' || (at >= 0 && steps[at]?.key === 'reboot')} />
            {steps.map((s, i) => {
              const done = at > i
              const now = at === i
              const skipped = s.key === 'reboot' && r.reboot === 'never' && !release && !reboot
              return (
                <Group key={s.key} gap={SP.cozy} wrap="nowrap" align="flex-start">
                  <ThemeIcon size={18} radius="xl" variant={done ? 'filled' : 'light'} color={done ? 'teal' : now ? 'azure' : 'slate'}>
                    {done ? <IconCheck size={12} /> : now ? <Loader size={10} color="azure" /> : <IconCircleDashed size={12} />}
                  </ThemeIcon>
                  <Box style={{ flex: 1 }}>
                    <Text size={FS.body} fw={now ? 600 : 400} c={done || now ? undefined : 'dimmed'}>
                      {s.label}{s.key === 'install' && r.planned > 0 ? ` ${r.planned} package${r.planned === 1 ? '' : 's'}` : ''}
                    </Text>
                    <Text size={FS.micro} c="dimmed">{skipped ? 'not asked for this run' : now && r.message ? r.message : s.detail}</Text>
                  </Box>
                  {(done || now) && times[s.key] !== undefined && (
                    <Text size={FS.meta} c="dimmed" style={{ fontVariantNumeric: 'tabular-nums' }}>{clock(times[s.key]!)}</Text>
                  )}
                </Group>
              )
            })}
          </Stack>
          <RunLog log={full?.log} />
        </SimpleGrid>
      )}
    </SectionCard>
  )
}

function RunLog({ log }: { log: string | undefined }) {
  // Follow the newest line, as a terminal would.
  const view = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = view.current
    if (el) el.scrollTop = el.scrollHeight
  }, [log])
  return (
    <ScrollArea h={220} type="auto" viewportRef={view} style={{ borderRadius: 6 }}>
      <Code block fz={FS.micro} style={{ minHeight: 220, whiteSpace: 'pre-wrap' }}>
        {log || 'Output from the server appears here as it runs.'}
      </Code>
    </ScrollArea>
  )
}

function RunActions({ run: r, canEdit }: { run: PackageRun; canEdit: boolean }) {
  const { data: me } = useQuery(meQuery())
  const decide = useDecidePackageRun()
  const alone = useDecidesAlone('runs')
  if (!canEdit) return null
  const act = (action: 'approve' | 'deny' | 'cancel', ok: [string, string], failure: string) =>
    void notifyRun(() => decide.mutateAsync({ id: r.id, action }), { failure, success: ok })
  const mine = me?.email?.toLowerCase() === r.requestedBy.toLowerCase()
  const canTakeBack = r.state === 'awaiting_approval' || r.state === 'waiting' || (r.state === 'queued' && !r.sentAt)
  return (
    <Group gap={SP.snug} wrap="nowrap">
      {r.state === 'awaiting_approval' && mine && alone && (
        <ApproveOwn what="this run" loading={decide.isPending}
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
            onClick={() => act('deny', ['Denied', 'Nothing is installed.'], 'Not denied')}>
            Deny
          </Button>
        </>
      )}
      {canTakeBack && (
        <Button size="compact-xs" variant="default" loading={decide.isPending}
          onClick={() => act('cancel', ['Cancelled', 'Nothing was installed.'], 'Not cancelled')}>
          Cancel run
        </Button>
      )}
    </Group>
  )
}

/* ── Past runs ───────────────────────────────────────────────────────────── */

function RecentRuns({ runs, canEdit }: { runs: PackageRun[]; canEdit: boolean }) {
  const [open, setOpen] = useState<string | null>(null)
  const done = runs.filter((r) => runFinished(r.state))
  if (done.length === 0) return null
  return (
    <SectionCard title="Recent runs" flush description="Every run is also in Activity.">
      <Table verticalSpacing={6} fz="sm">
        <Table.Tbody>
          {done.map((r) => (
            <RunRow key={r.id} run={r} open={open === r.id} canEdit={canEdit}
              onToggle={() => setOpen(open === r.id ? null : r.id)} />
          ))}
        </Table.Tbody>
      </Table>
    </SectionCard>
  )
}

function RunRow({ run: r, open, onToggle }: { run: PackageRun; open: boolean; canEdit: boolean; onToggle: () => void }) {
  const { data: full } = useQuery(packageRunQuery(r.id, open))
  const outcome = OWN_STEPS[r.mode]
    ? (r.state === 'done' ? headline(r) : '')
    : r.mode === 'release_upgrade'
    ? [r.state === 'done' && r.rebooted ? `on ${r.release ?? 'the new release'}` : '', r.rebootRequired ? 'reboot needed' : '']
      .filter(Boolean).join(' · ')
    : [
      r.upgraded.length > 0 ? `${r.upgraded.length} upgraded` : r.state === 'done' ? 'nothing to install' : '',
      r.rebooted ? 'rebooted' : r.rebootRequired ? 'reboot needed' : '',
    ].filter(Boolean).join(' · ')
  return (
    <>
      <Table.Tr style={{ cursor: 'pointer' }} onClick={onToggle} aria-expanded={open}>
        <Table.Td w={150}><Text size={FS.meta} title={absTime(r.requestedAt)}>{relTime(r.finishedAt ?? r.requestedAt)}</Text></Table.Td>
        <Table.Td w={140}><RunState state={r.state} /></Table.Td>
        <Table.Td><Text size="sm">{runTitle(r)}</Text></Table.Td>
        <Table.Td><Text size={FS.meta} c="dimmed">{outcome}</Text></Table.Td>
      </Table.Tr>
      {open && (
        <Table.Tr>
          <Table.Td colSpan={4}>
            <Stack gap={SP.cozy}>
              {r.message && <Text size={FS.body} c={r.state === 'done' ? undefined : 'rose'}>{r.message}</Text>}
              {r.upgraded.length > 0 && (
                <Text size={FS.meta} ff="monospace" c="dimmed" style={{ whiteSpace: 'pre-line' }}>
                  {r.upgraded.map(changeLine).join('\n')}
                </Text>
              )}
              {r.restarted.length > 0 && <Text size={FS.meta} c="dimmed">Restarted {r.restarted.join(', ')}</Text>}
              <RunLog log={full?.log} />
            </Stack>
          </Table.Td>
        </Table.Tr>
      )}
    </>
  )
}
