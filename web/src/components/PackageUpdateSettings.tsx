import { useMemo, useState } from 'react'
import {
  ActionIcon, Alert, Button, Group, Input, NumberInput, Select, Skeleton, Stack, Switch, TagsInput, Text, TextInput,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconArrowBigUpLines, IconArrowDown, IconArrowUp, IconClock, IconPackage, IconPlus, IconTrash } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { relTime } from '~/components/primitives'
import { hhmm, MODE_LABEL } from '~/components/server/UpdatesTab'
import {
  isConfigured, type PackageMode, type PackagePolicy, type PackageReboot, type PackageReleaseMode, type PackageRule,
  type ReleasePause,
} from '~/lib/live'
import { run } from '~/lib/notify'
import { packagePolicyQuery, useResumeReleaseUpgrades, useSavePackagePolicy } from '~/lib/packageQueries'
import { allZones } from '~/lib/timeZones'
import { FS, SP } from '~/theme'

const DAYS = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']

const MODE_HELP: Record<PackageMode, string> = {
  off: "Argus doesn't look for updates.",
  notify: 'Look every 6 hours and show what is waiting; nothing is installed unless someone presses Update.',
  security: 'Install security updates in the window; everything else waits for someone to press Update.',
  all: 'Install every update in the window.',
}

const RELEASE_HELP: Record<PackageReleaseMode, string> = {
  manual: "When a server offers a new release, its Updates tab says so and an admin upgrades it from there.",
  auto: 'Argus upgrades each server to its next release in the release window, once the release has been offered for the days below. Every package moves to the new release and the server reboots into it.',
}

/** A rule's release part, filled as the control plane fills it for a rule that has none. */
export function releaseOf(r: PackageRule) {
  return {
    release: r.release ?? 'manual',
    releaseWindowDays: r.releaseWindowDays ?? [0],
    releaseWindowStartMinute: r.releaseWindowStartMinute ?? 120,
    releaseWindowMinutes: r.releaseWindowMinutes ?? 240,
    releaseDelayDays: r.releaseDelayDays ?? 30,
  }
}

/** The Select value for "each server's own clock", which saves as ''. */
const SERVER_CLOCK = 'server'

/** Which clock window times are on, as a phrase: "each server's own clock", "Asia/Jakarta time". */
export function clockName(tz: string | undefined) {
  return tz ? `${tz} time` : "each server's own clock"
}

const startsLabel = (tz: string) => `Starts (${tz || 'server time'})`
// Wide enough for the zone in its label, so the label never wraps and the row stays level.
const startsWidth = (tz: string) => (tz ? Math.max(170, 80 + tz.length * 8) : 170)

export const START_TIMES = Array.from({ length: 48 }, (_, i) => ({ value: String(i * 30), label: hhmm(i * 30) }))

/**
 * Settings › Updates: what Argus does about operating system updates, per
 * server tag. A server takes the first rule naming one of its tags, else
 * the one for every other server. Times are each server's own clock, or
 * the one time zone the organization picked.
 */
export function PackageUpdateSettings({ canEdit }: { canEdit: boolean }) {
  const { data: saved, isLoading } = useQuery(packagePolicyQuery())
  const [draft, setDraft] = useState<PackagePolicy | null>(null)
  const save = useSavePackagePolicy()
  const zones = useMemo(() => [{ value: SERVER_CLOCK, label: "Each server's own clock" }, ...allZones()], [])

  if (!isConfigured()) {
    return (
      <Alert color="slate">
        <Text size={FS.body}>Operating system updates are set on a control plane. Connect this console to Argus to set them.</Text>
      </Alert>
    )
  }
  if (isLoading || !saved) return <Skeleton h={320} />

  const p = draft ?? saved
  const tz = p.timeZone ?? ''
  const changed = draft !== null && JSON.stringify(draft) !== JSON.stringify(saved)
  // The rule for every other server is the one saved with no tag; known by
  // its id, so a tag rule cleared while editing is not taken for it.
  const defId = saved.rules.find((r) => r.tag === '')?.id
  const def = p.rules.find((r) => r.id === defId)
  const tagged = p.rules.filter((r) => r !== def)
  const set = (next: PackagePolicy) => setDraft(next)
  const setRule = (rule: PackageRule, patch: Partial<PackageRule>) =>
    set({ ...p, rules: p.rules.map((r) => (r === rule ? { ...r, ...patch } : r)) })
  const move = (rule: PackageRule, by: number) => {
    const list = [...tagged]
    const i = list.indexOf(rule)
    const j = i + by
    if (j < 0 || j >= list.length) return
    ;[list[i], list[j]] = [list[j]!, list[i]!]
    set({ ...p, rules: [...list, ...(def ? [def] : [])] })
  }
  const add = () => set({
    ...p,
    rules: [...tagged, {
      position: tagged.length, tag: '', mode: 'security', windowDays: [0], windowStartMinute: 120, windowMinutes: 120,
      reboot: 'never', needsApproval: false, id: `new-${Date.now()}`, release: 'manual', releaseWindowDays: [0],
      releaseWindowStartMinute: 120, releaseWindowMinutes: 240, releaseDelayDays: 30,
    } as PackageRule, ...(def ? [def] : [])],
  })

  const commit = () => void run(
    async () => {
      // The draft's new rules carry a temporary id and an empty tag until
      // named; the server says what is missing.
      const body: PackagePolicy = {
        holds: p.holds,
        timeZone: tz,
        rules: [...tagged, ...(def ? [def] : [])].map((r, i) => ({ ...r, id: undefined, position: i })),
      }
      await save.mutateAsync(body)
      setDraft(null)
    },
    { failure: 'Updates not saved', success: ['Updates saved', 'Servers follow the new rules from their next check-in.'] },
  )

  return (
    <Stack gap="sm">
      {saved.releasePause && <PausedReleases pause={saved.releasePause} canEdit={canEdit} />}
      {canEdit && changed && (
        <Alert color="amber" p="xs">
          <Group justify="space-between" gap="sm">
            <Text size={FS.body}>Unsaved changes to how servers are updated.</Text>
            <Group gap={SP.cozy}>
              <Button size="xs" variant="subtle" color="slate" onClick={() => setDraft(null)}>Discard</Button>
              <Button size="xs" loading={save.isPending} onClick={commit}>Save</Button>
            </Group>
          </Group>
        </Alert>
      )}

      <SectionCard title="Clock" icon={IconClock}
        description="What the window times below are read on. One time zone runs every window at the same moment on every server; each server's own clock follows wherever it runs.">
        <Select label="Windows run on" w={280} searchable allowDeselect={false} disabled={!canEdit} data={zones}
          value={tz || SERVER_CLOCK} nothingFoundMessage="No such time zone"
          onChange={(z) => z && set({ ...p, timeZone: z === SERVER_CLOCK ? '' : z })} />
      </SectionCard>

      {def && (
        <SectionCard title="Every other server" icon={IconPackage}
          description="Every Linux server no tag rule below names. New servers get this.">
          <RuleEditor rule={def} tz={tz} canEdit={canEdit} onChange={(patch) => setRule(def, patch)} />
        </SectionCard>
      )}

      <SectionCard title="By tag" description={`The first rule naming one of a server's tags wins. Times are ${clockName(tz)}.`}
        action={canEdit ? <Button size="compact-sm" variant="default" leftSection={<IconPlus size={14} />} onClick={add}>Add rule</Button> : undefined}>
        {tagged.length === 0 ? (
          <Text size={FS.body} c="dimmed">No tag rules. Every server follows the rule above.</Text>
        ) : (
          <Stack gap="lg">
            {tagged.map((r, i) => (
              <Stack key={r.id ?? r.tag} gap="xs">
                <Group gap="sm" align="flex-end" wrap="wrap">
                  <TextInput label="Servers tagged" placeholder="production" value={r.tag} disabled={!canEdit}
                    onChange={(e) => setRule(r, { tag: e.currentTarget.value.trim() })} w={200} />
                  {canEdit && (
                    <Group gap={SP.tight}>
                      <ActionIcon variant="subtle" color="slate" aria-label="Move up" disabled={i === 0} onClick={() => move(r, -1)}>
                        <IconArrowUp size={14} />
                      </ActionIcon>
                      <ActionIcon variant="subtle" color="slate" aria-label="Move down" disabled={i === tagged.length - 1} onClick={() => move(r, 1)}>
                        <IconArrowDown size={14} />
                      </ActionIcon>
                      <ActionIcon variant="subtle" color="rose" aria-label={`Remove the rule for ${r.tag || 'this tag'}`}
                        onClick={() => set({ ...p, rules: p.rules.filter((x) => x !== r) })}>
                        <IconTrash size={14} />
                      </ActionIcon>
                    </Group>
                  )}
                </Group>
                <RuleEditor rule={r} tz={tz} canEdit={canEdit} onChange={(patch) => setRule(r, patch)} />
              </Stack>
            ))}
          </Stack>
        )}
      </SectionCard>

      <SectionCard title="Never update automatically"
        description="Packages whose upgrade restarts a database or every container. They still show as waiting, and are installed only when picked by hand on a server.">
        <TagsInput aria-label="Held packages" value={p.holds} disabled={!canEdit} clearable
          placeholder={p.holds.length === 0 ? "postgresql*, docker-ce*" : undefined} splitChars={[',', ' ']}
          onChange={(holds) => set({ ...p, holds })} />
      </SectionCard>

      <SectionCard title="Tell me">
        <Text size={FS.body} c="dimmed" lh={1.5}>
          New security updates, a run that failed or was interrupted, a server waiting for a reboot, and a run waiting
          for approval: in the bell under Servers and Approvals, like other server alerts. An automatic major upgrade
          that fails is one of those, and it also pauses the others until someone resumes them here. Every run, and
          every automatic start, is in Activity.
        </Text>
      </SectionCard>
    </Stack>
  )
}

function RuleEditor({ rule: r, tz, canEdit, onChange }: {
  rule: PackageRule
  tz: string
  canEdit: boolean
  onChange: (patch: Partial<PackageRule>) => void
}) {
  const auto = r.mode === 'security' || r.mode === 'all'
  return (
    <Stack gap="xs">
      <Group gap="sm" align="flex-end" wrap="wrap">
        <Select label="Minor updates" allowDeselect={false} disabled={!canEdit} value={r.mode} w={220}
          data={(Object.keys(MODE_LABEL) as PackageMode[]).map((m) => ({ value: m, label: MODE_LABEL[m] }))}
          onChange={(m) => m && onChange({ mode: m as PackageMode, ...(m !== 'off' && m !== 'notify' && r.windowDays.length === 0 ? { windowDays: [0] } : {}) })} />
        <Text size={FS.meta} c="dimmed" pb={8} style={{ flex: '1 1 260px' }}>{MODE_HELP[r.mode]}</Text>
      </Group>
      {auto && (
        <Group gap="sm" align="flex-end" wrap="wrap">
          <DayPicker label="Window days" days={r.windowDays} canEdit={canEdit} onChange={(windowDays) => onChange({ windowDays })} />
          <Select label={startsLabel(tz)} w={startsWidth(tz)} allowDeselect={false} disabled={!canEdit} data={START_TIMES}
            value={String(r.windowStartMinute - (r.windowStartMinute % 30))}
            onChange={(v) => v && onChange({ windowStartMinute: Number(v) })} />
          <NumberInput label="Lasts (hours)" w={130} min={0.5} max={24} step={0.5} disabled={!canEdit}
            value={r.windowMinutes / 60} onChange={(v) => onChange({ windowMinutes: Math.round(Number(v || 0.5) * 60) })} />
          <Select label="Reboot" w={240} allowDeselect={false} disabled={!canEdit} value={r.reboot}
            data={[{ value: 'never', label: 'Never; tell me' }, { value: 'if_needed', label: 'If needed, in the window' }]}
            onChange={(v) => v && onChange({ reboot: v as PackageReboot })} />
        </Group>
      )}
      {r.mode !== 'off' && (
        <Switch size="sm" disabled={!canEdit} checked={r.needsApproval}
          onChange={(e) => onChange({ needsApproval: e.currentTarget.checked })}
          label="Runs asked for by hand need a second admin"
          description="Automatic runs in the window do not: the rule is their approval." />
      )}
      <ReleaseEditor rule={r} tz={tz} canEdit={canEdit} onChange={onChange} />
    </Stack>
  )
}

export function DayPicker({ days, label, canEdit, onChange }: {
  days: number[]
  label: string
  canEdit: boolean
  onChange: (days: number[]) => void
}) {
  return (
    // Labelled and sized as the inputs beside it, so the row lines up: the
    // same label, and buttons as tall as a field.
    <Input.Wrapper label={label} component="div">
      <Group gap={SP.tight} role="group" aria-label={label} wrap="wrap">
        {DAYS.map((d, i) => {
          const on = days.includes(i)
          return (
            <Button key={d} size="sm" px={10} fw={500} variant={on ? 'filled' : 'default'} disabled={!canEdit} aria-pressed={on}
              onClick={() => onChange(on ? days.filter((x) => x !== i) : [...days, i].sort((a, b) => a - b))}>
              {d}
            </Button>
          )
        })}
        <Button size="sm" px={10} fw={500} variant={days.length === 7 ? 'light' : 'subtle'} disabled={!canEdit || days.length === 7}
          onClick={() => onChange([0, 1, 2, 3, 4, 5, 6])}>
          Every day
        </Button>
      </Group>
    </Input.Wrapper>
  )
}

/**
 * Major upgrades: what a rule does when its servers offer the next release of
 * their operating system. In a window of its own, since a release upgrade
 * takes hours and reboots, and only after the release has been offered for a
 * while.
 */
function ReleaseEditor({ rule, tz, canEdit, onChange }: {
  rule: PackageRule
  tz: string
  canEdit: boolean
  onChange: (patch: Partial<PackageRule>) => void
}) {
  const r = releaseOf(rule)
  const off = rule.mode === 'off'
  const set = (patch: Partial<PackageRule>) => onChange({ ...r, ...patch })
  return (
    <Stack gap="xs" pt="xs" style={{ borderTop: '1px solid var(--mantine-color-default-border)' }}>
      <Group gap="sm" align="flex-end" wrap="wrap">
        <Select label="Major upgrades" allowDeselect={false} disabled={!canEdit || off} value={off ? 'manual' : r.release} w={220}
          data={[{ value: 'manual', label: 'By hand' }, { value: 'auto', label: 'Automatically' }]}
          onChange={(m) => m && set({ release: m as PackageReleaseMode, ...(m === 'auto' && r.releaseWindowDays.length === 0 ? { releaseWindowDays: [0] } : {}) })} />
        <Text size={FS.meta} c="dimmed" pb={8} style={{ flex: '1 1 260px' }}>
          {off ? 'Set minor updates to notify or more first: Argus has to look for updates to see a new release.' : RELEASE_HELP[r.release]}
        </Text>
      </Group>
      {r.release === 'auto' && !off && (
        <>
          <Group gap="sm" align="flex-end" wrap="wrap">
            <DayPicker label="Release window days" days={r.releaseWindowDays} canEdit={canEdit}
              onChange={(releaseWindowDays) => set({ releaseWindowDays })} />
            <Select label={startsLabel(tz)} w={startsWidth(tz)} allowDeselect={false} disabled={!canEdit} data={START_TIMES}
              aria-label="Release window starts"
              value={String(r.releaseWindowStartMinute - (r.releaseWindowStartMinute % 30))}
              onChange={(v) => v && set({ releaseWindowStartMinute: Number(v) })} />
            <NumberInput label="Lasts (hours)" w={130} min={2} max={24} step={1} disabled={!canEdit}
              aria-label="Release window lasts (hours)" value={r.releaseWindowMinutes / 60}
              onChange={(v) => set({ releaseWindowMinutes: Math.round(Number(v || 2) * 60) })} />
            <NumberInput label="Wait after it is offered (days)" w={220} min={0} max={365} step={1} disabled={!canEdit}
              value={r.releaseDelayDays} onChange={(v) => set({ releaseDelayDays: Math.max(0, Math.round(Number(v || 0))) })} />
          </Group>
          <Text size={FS.meta} c="dimmed" lh={1.5}>
            Only a server that is ready is upgraded, by the same checks as its Upgrade button: nothing waiting for a
            reboot, enough disk, an agent new enough. Its minor updates go first when both are due. One server at a
            time across the organization, and one that fails pauses the rest until an admin resumes them here. To keep
            a server out, give it a tag whose rule upgrades by hand.
          </Text>
        </>
      )}
    </Stack>
  )
}

/** Automatic major upgrades stopped by one that failed, and the way to go on. */
function PausedReleases({ pause: p, canEdit }: { pause: ReleasePause; canEdit: boolean }) {
  const resume = useResumeReleaseUpgrades()
  return (
    <Alert color="rose" icon={<IconArrowBigUpLines size={16} />} title="Automatic major upgrades are paused" data-testid="release-paused">
      <Stack gap={SP.cozy}>
        <Text size={FS.body} lh={1.5}>
          The automatic upgrade of {p.hostname} to {p.release} {p.state === 'failed' ? 'failed' : 'was interrupted'} {relTime(p.at)}.
          No other server starts one until this is resumed, so look at what went wrong on its Updates tab first.
          Upgrading by hand is not paused.
        </Text>
        {canEdit && (
          <Group>
            <Button size="xs" color="rose" variant="white" loading={resume.isPending}
              onClick={() => void run(() => resume.mutateAsync(),
                { failure: 'Not resumed', success: ['Major upgrades resumed', 'The next server that is ready goes in its release window.'] })}>
              Resume automatic major upgrades
            </Button>
          </Group>
        )}
      </Stack>
    </Alert>
  )
}
