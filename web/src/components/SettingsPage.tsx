/**
 * Settings, for an organization or for Global. Kept apart from both routes'
 * files so each of them is split into a chunk of its own: a route file that
 * exports anything besides its Route is not.
 */
import { useMemo, useState, type ComponentType } from 'react'
import {
  Alert, Badge, Box, Button, Card, Group, List, Grid, Modal, NavLink, Radio, Select,
  Skeleton, Stack, Switch, Text, ThemeIcon,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useQuery } from '@tanstack/react-query'
import { useNavigate, useSearch } from '@tanstack/react-router'
import {
  IconActivityHeartbeat, IconAlertTriangle, IconBrandTelegram, IconBuilding, IconHome, IconUsers, IconChecklist, IconDeviceDesktop, IconDevices, IconDeviceFloppy, IconInfoCircle, IconLock, IconLockPassword,
  IconDatabase, IconDatabaseExport, IconFileText, IconLifebuoy, IconNetwork, IconPackage, IconRefresh, IconShieldLock, IconTerminal2, type IconProps,
} from '@tabler/icons-react'
import { PageBody, PageHeader, SectionCard } from '~/components/page'
import { Mono } from '~/components/primitives'
import { meQuery, policyQuery, servicesQuery, useSavePolicy } from '~/lib/queries'
import { notifyError, notifyOk } from '~/lib/notify'
import { isConfigured } from '~/lib/live'
import { FS, SP, INK } from '~/theme'
import type { DirectSsh, GatewayPolicy, PolicyKey } from '~/types/domain'
import { DIRECT_SSH_CHOICES, directSshLabel, directSshLoosens } from '~/lib/directSsh'
import { EnrolledAgents } from '~/components/EnrolledAgents'
import { OrgServices } from '~/components/OrgServices'
import { Organizations } from '~/components/Organizations'
import { SuperAdmins } from '~/components/SuperAdmins'
import { GlobalHome } from '~/components/GlobalHome'
import { ApprovalPolicySettings } from '~/components/ApprovalPolicySettings'
import { TelegramBots } from '~/components/TelegramBots'
import { SecretsServers } from '~/components/SecretsServers'
import { BackupDestinations } from '~/components/BackupDestinations'
import { ApprovalLocksCard } from '~/components/ApprovalLocks'
import { PackageUpdateSettings } from '~/components/PackageUpdateSettings'
import { SoftwareLibrary } from '~/components/SoftwareLibrary'
import { LogCleanupSettings } from '~/components/LogCleanupSettings'
import { DiskGrowSettings } from '~/components/DiskGrowSettings'
import { AssetTypeSettings } from '~/components/AssetTypeSettings'
import { ControlStatusSection, useStatusProblems } from '~/components/ControlStatus'
import { ControlUpdateSection } from '~/components/ControlUpdate'
import { ControlBackupsSection } from '~/components/ControlBackups'
import { ControlReadinessSection, useReadinessNeeds } from '~/components/ControlReadiness'
import { OutageLoginsCard } from '~/components/OutageLogins'
import { FleetRecoveryKey } from '~/components/FleetRecoveryKey'
import {
  CONTROL_SECTIONS, ControlSection, OrgStorage, useControlSettings, type ControlSectionId,
  type ControlSettingsState,
} from '~/components/ControlSettings'

interface FieldSpec {
  key: PolicyKey
  label: string
  description: string
  /**
   * True when turning the field ON loosens the policy.
   *
   * Drives both the badge and the confirmation step, so "which way is
   * dangerous" is stated once instead of being implied by each caller.
   */
  riskOn: boolean
}

const RECORDING_POLICY: FieldSpec[] = [
  {
    key: 'requireEbpfForRoot',
    label: 'Require eBPF agent for root sessions',
    description:
      'PTY capture alone can be defeated by base64 or by running a script. For root, insist on kernel-observed execve evidence.',
    riskOn: false,
  },
]

const ALL_FIELDS = RECORDING_POLICY

/** Roles the control plane lets change session policy. */
const CAN_EDIT_POLICY = new Set(['owner', 'admin'])

type PolicySectionId = 'access' | 'recording' | 'hosts'
type PlatformSectionId = 'global-home' | 'organizations' | 'super-admins' | 'status' | 'control-updates' | 'control-backups' | 'control-readiness'
type ServerSectionId = 'asset-types' | 'updates' | 'software' | 'logs' | 'disks'
type OrgSectionId = 'approval-policy' | 'telegram' | 'secrets-servers' | 'backup-destinations'
type SectionId = PolicySectionId | ControlSectionId | PlatformSectionId | ServerSectionId | OrgSectionId

interface NavItem {
  id: SectionId
  label: string
  icon: ComponentType<IconProps>
  changed: boolean
  /** A count to show beside it, such as Status's problems. */
  count?: { n: number; color: string }
}

const POLICY_SECTIONS: { id: PolicySectionId; label: string; icon: ComponentType<IconProps> }[] = [
  { id: 'access', label: 'Logins', icon: IconNetwork },
  { id: 'recording', label: 'Recording', icon: IconLock },
  { id: 'hosts', label: 'Server agents', icon: IconShieldLock },
]

const POLICY_FIELDS: Record<PolicySectionId, FieldSpec[]> = {
  access: [],
  recording: RECORDING_POLICY,
  hosts: [],
}

/**
 * Settings, in one of two places with the same layout:
 *
 * - `org`: an organization's own rules, at /settings, for its admins.
 * - `global`: Argus itself, at /global, for super admins only. Updates,
 *   backups, status, the Argus-wide settings and the organizations. It holds
 *   no servers, databases or people; those are always an organization's.
 *
 * Before Global these were all one page in the default organization, where
 * every organization's admins could also read and save the Argus-wide parts.
 */
export function SettingsPage({ scope }: { scope: 'org' | 'global' }) {
  const global = scope === 'global'
  const { data: saved } = useQuery(policyQuery())
  const { data: me } = useQuery(meQuery())
  // Secrets servers belongs to the Secrets service: hidden while it is off,
  // as its sidebar entry is. Shown while the switches load, as the sidebar does.
  const { data: services } = useQuery(servicesQuery())
  const secretsOn = services?.has('secrets') ?? true
  const savePolicy = useSavePolicy()
  const [confirmOpen, confirm] = useDisclosure(false)
  const { section } = useSearch({ strict: false }) as { section?: string }
  const navigate = useNavigate()

  /**
   * Edits live here until they are saved.
   *
   * The switches used to be uncontrolled, with a `defaultChecked` and no
   * handler: they moved, nothing was sent anywhere, and navigating away
   * reverted them silently. For a page whose toggles decide what root needs
   * before it opens, a control that looks set and is not is the worst thing
   * on the screen.
   */
  const [draft, setDraft] = useState<GatewayPolicy | null>(null)
  const current = draft ?? saved ?? null

  const canEdit = me ? CAN_EDIT_POLICY.has(me.role) : false
  // The control plane's own configuration: what used to be edited in
  // control.yaml and control.env by hand. Admins and owners only, and only
  // against a real control plane -- there is no fixture of a configuration
  // file worth pretending to edit.
  const superAdmin = me?.superAdmin === true
  const showControl = global ? superAdmin && isConfigured() : false
  // In an organization, Recording storage is its own, except in the one that
  // was the install's first, whose recordings stay where Global's Recording
  // storage says. Cloud identities, like the rest of the control plane's
  // settings, are changed only in Global.
  const orgOwn = !global && canEdit && isConfigured() && me?.org !== undefined
  const orgStorage = orgOwn && me?.org?.default !== true
  const ctl = useControlSettings(showControl)

  const toggled = useMemo(() => {
    if (!saved || !draft) return []
    return ALL_FIELDS.filter((f) => draft[f.key] !== saved[f.key])
  }, [saved, draft])
  // Direct SSH logins has three positions, so it is counted beside the
  // toggles rather than as one of them.
  const directChanged = Boolean(saved && draft && draft.directSsh !== saved.directSsh)
  const directLoosens = Boolean(saved && draft && directSshLoosens(saved.directSsh, draft.directSsh))
  const changeCount = toggled.length + (directChanged ? 1 : 0)

  const loosening = toggled.filter((f) => f.riskOn === Boolean(draft?.[f.key])).length +
    (directLoosens ? 1 : 0)

  const policyItems: NavItem[] = POLICY_SECTIONS.map((p) => ({
    ...p,
    changed: toggled.some((f) => POLICY_FIELDS[p.id].includes(f)) || (p.id === 'access' && directChanged),
  }))
  const controlItems: NavItem[] = showControl
    ? CONTROL_SECTIONS.map((c) => ({ id: c.id, label: c.label, icon: c.icon, changed: ctl.changedSections.includes(c) }))
    : orgOwn
      ? CONTROL_SECTIONS.filter((c) => c.id === 'storage' && orgStorage)
        .map((c) => ({ id: c.id, label: 'Recording storage', icon: c.icon, changed: false }))
      : []
  // Organizations: platform owners only, and only against a real control
  // plane. The server decides who that is; this only places the entry.
  const platformItems: NavItem[] = global && superAdmin && isConfigured()
    ? [
      { id: 'organizations', label: 'Organizations', icon: IconBuilding, changed: false },
      { id: 'super-admins', label: 'Users', icon: IconUsers, changed: false },
    ]
    : []
  // Status: argus-control's own health. The same audience as Organizations,
  // because the host and the database it describes are every organization's.
  const showStatus = global && superAdmin && isConfigured()
  const problems = useStatusProblems(showStatus)
  const readinessNeeds = useReadinessNeeds(showStatus)
  const statusItems: NavItem[] = showStatus
    ? [{ id: 'global-home', label: 'Home', icon: IconHome, changed: false }, {
        id: 'status', label: 'Status', icon: IconActivityHeartbeat, changed: false,
        ...(problems && problems.length > 0
          ? { count: { n: problems.length, color: problems.some((p) => p.severity === 'critical') ? 'rose' : 'amber' } }
          : {}),
      },
      { id: 'control-updates', label: 'Updates', icon: IconRefresh, changed: false },
      { id: 'control-backups', label: 'Backups', icon: IconDatabaseExport, changed: false },
      {
        id: 'control-readiness', label: 'If Argus goes down', icon: IconLifebuoy, changed: false,
        ...(readinessNeeds ? { count: { n: readinessNeeds, color: 'amber' } } : {}),
      }]
    : []
  // Operating system updates: read by whoever reads the fleet, changed by
  // an admin or owner, and only against a real control plane.
  const serverItems: NavItem[] = !global && isConfigured() && me && (canEdit || me.role === 'auditor')
    ? [
      { id: 'asset-types', label: 'Asset types', icon: IconDevices, changed: false },
      { id: 'updates', label: 'Updates', icon: IconPackage, changed: false },
      { id: 'software', label: 'Software', icon: IconTerminal2, changed: false },
      { id: 'logs', label: 'Log cleanup', icon: IconFileText, changed: false },
      { id: 'disks', label: 'Disk growing', icon: IconDatabase, changed: false },
    ]
    : []
  // The organization's approval policy: everyone signed in reads it, owners
  // change it (approval_policy.go decides who).
  const orgItems: NavItem[] = !global && isConfigured() && me
    ? [
      { id: 'approval-policy', label: 'Approval policy', icon: IconChecklist, changed: false },
      // The organization's own Telegram bots: admins and owners only.
      ...(canEdit ? [{ id: 'telegram' as const, label: 'Notifications', icon: IconBrandTelegram, changed: false }] : []),
      // The organization's argus-secret servers: admins and owners only.
      ...(canEdit && secretsOn ? [{ id: 'secrets-servers' as const, label: 'Secrets servers', icon: IconLockPassword, changed: false }] : []),
      // Where database backups can go: admins and owners add them; anyone
      // backing up a database picks one there.
      ...(canEdit ? [{ id: 'backup-destinations' as const, label: 'Backup destinations', icon: IconDatabaseExport, changed: false }] : []),
    ]
    : []
  const shownPolicy = global ? [] : policyItems
  const items = [...orgItems, ...statusItems, ...shownPolicy, ...serverItems, ...controlItems, ...platformItems]
  // The same headings as the sidebar, so a setting is found where its
  // feature lives: Connect's rules under Connect, and in Global how Argus
  // itself runs, for the people who run it.
  const byId = (ids: string[]) => ids.flatMap((id) => items.filter((i) => i.id === id))
  const sectionGroups = (global
    ? [
      { title: 'Global', items: byId(['global-home']) },
      { title: 'Argus itself', items: byId(['status', 'control-updates', 'control-backups', 'control-readiness']) },
      { title: 'Argus-wide settings', items: byId(['addresses', 'certificate', 'database', 'storage', 'signin', 'security', 'alerts', 'cloud']) },
      { title: 'Organizations', items: platformItems },
    ]
    : [
      { title: 'Organization', items: [...orgItems, ...byId(['storage'])] },
      { title: 'Connect', items: [...policyItems, ...serverItems] },
    ]).filter((g) => g.items.length > 0)
  const active: SectionId = items.find((i) => i.id === section)?.id ?? (global ? 'global-home' : 'access')
  const open = (id: string | null) => {
    if (id) void navigate({ to: global ? '/global' : '/settings', search: { section: id }, replace: true })
  }

  const set = (key: PolicyKey, value: boolean) => {
    if (!saved) return
    setDraft({ ...(draft ?? saved), [key]: value })
  }
  const setDirectSsh = (value: DirectSsh) => {
    if (!saved) return
    setDraft({ ...(draft ?? saved), directSsh: value })
  }

  const discard = () => setDraft(null)

  const commit = async () => {
    if (!draft) return
    try {
      await savePolicy.mutateAsync(draft)
    } catch (err) {
      // Draft kept, dialog closed: the operator can see what they asked for and
      // retry, instead of losing the edit to an error toast.
      confirm.close()
      notifyError('Policy not saved', err)
      return
    }
    confirm.close()
    setDraft(null)
    notifyOk(
      'Session policy saved',
      `${changeCount} change${changeCount === 1 ? '' : 's'} applied. New sessions use it immediately; sessions already open keep the policy they started under.`,
    )
  }

  const policyDisabled = !canEdit || savePolicy.isPending

  return (
    <Box>
      <PageHeader
        title={global ? 'Global' : 'Settings'}
        description={global
          ? 'How Argus itself runs, for every organization on it. Only the users who manage Argus can open this, and it holds no servers, databases or people of its own.'
          : `${me?.org ? `${me.org.name}'s` : 'The'} rules for sessions and its servers. The defaults are the safe choice.`}
        actions={
          !global && changeCount > 0 ? (
            <>
              <Button variant="subtle" color="slate" onClick={discard}>
                Discard
              </Button>
              <Button
                color={loosening > 0 ? 'amber' : 'azure'}
                loading={savePolicy.isPending}
                onClick={confirm.open}
              >
                Review {changeCount} change{changeCount === 1 ? '' : 's'}
              </Button>
            </>
          ) : null
        }
      />

      <PageBody>
        {!global && !canEdit && me && (
          <Alert color="slate" icon={<IconInfoCircle size={16} />} title="Read-only" p="xs">
            <Text size={FS.body} lh={1.5}>
              Session policy is changed by an owner or admin. Your role is{' '}
              <Mono>{me.role}</Mono>, so these are shown as configured rather than as
              controls you can move.
            </Text>
          </Alert>
        )}

        {/* Keyed on whether a control plane is configured, because that is
            exactly the condition under which savePolicy writes to the fixture
            instead of the control plane. It used to be keyed on isLive(),
            which any single refused request turned false -- so an admin could
            be told their changes reached no control plane while the save was
            reaching it, and loosen a live policy believing it was a local
            sandbox. */}
        {!isConfigured() && (
          <Alert
            color="amber"
            icon={<IconAlertTriangle size={16} />}
            title="Not connected to Argus"
            p="xs"
          >
            <Text size={FS.body} lh={1.5}>
              This is sample data. Changes are kept in this browser tab only.
            </Text>
          </Alert>
        )}

        {/* One section at a time, picked from the list, so no section is
            further down a long page than the screen. */}
        <Group align="flex-start" gap="lg" wrap="nowrap">
          {/* Global's sections are the sidebar itself (nav.ts globalGroups). */}
          {!global && (
            <Box component="nav" aria-label="Settings sections" w={210} visibleFrom="md" style={{ flexShrink: 0 }}>
              {sectionGroups.map((g) => (
                <SectionNav key={g.title} title={g.title} items={g.items} active={active} onOpen={open} />
              ))}
            </Box>
          )}

          <Stack gap="sm" style={{ flex: 1, minWidth: 0 }}>
            {!global && <Select
              hiddenFrom="md"
              aria-label="Settings section"
              allowDeselect={false}
              value={active}
              onChange={open}
              data={sectionGroups.map((g) => ({ group: g.title, items: g.items.map(navOption) }))}
            />}

            {!global && active === 'access' && (
              <>
                <SectionCard
                  title="Through the console"
                  icon={IconShieldLock}
                  iconColor="teal"
                  description="Every terminal, desktop and file transfer opened here goes through the server's Argus agent."
                >
                  <Text size={FS.meta} c="dimmed" lh={1.5}>
                    The agent holds an outbound tunnel to the control plane, and sessions open over
                    it. A server whose agent is not connected cannot be opened until it reconnects.
                  </Text>
                </SectionCard>
                <DirectSshCard
                  value={current?.directSsh ?? null}
                  saved={saved?.directSsh ?? null}
                  disabled={policyDisabled}
                  onChange={setDirectSsh}
                />
                {isConfigured() && <OutageLoginsCard canEdit={canEdit} />}
              </>
            )}

            {!global && active === 'recording' && (
              <>
                <PolicyCard
                  icon={IconLock}
                  title="Recording & retention"
                  note={
                    <>
                      The agent records a session before showing any of it, so a session it
                      cannot record does not open. There is no setting that lets one through
                      unrecorded.
                    </>
                  }
                  fields={RECORDING_POLICY}
                  policy={current}
                  saved={saved ?? null}
                  disabled={policyDisabled}
                  onChange={set}
                />
                <Alert color="amber" icon={<IconAlertTriangle size={16} />} p="xs">
                  <Text size={FS.body} lh={1.5}>
                    Command detection from PTY output is a heuristic, and <Mono>argus</Mono> labels
                    it as such everywhere it appears. Do not present it to an auditor as proof of
                    what ran — that is what the eBPF tier is for.
                  </Text>
                </Alert>
              </>
            )}

            {!global && active === 'hosts' && (
              <>
                <EnrolledAgents />
                <HostsAndTrust />
              </>
            )}

            {active === 'asset-types' && serverItems.length > 0 && <AssetTypeSettings canEdit={canEdit} />}
            {active === 'updates' && serverItems.length > 0 && <PackageUpdateSettings canEdit={canEdit} />}
            {active === 'software' && serverItems.length > 0 && <SoftwareLibrary canEdit={canEdit} />}
            {active === 'logs' && serverItems.length > 0 && <LogCleanupSettings canEdit={canEdit} />}
            {active === 'disks' && serverItems.length > 0 && <DiskGrowSettings canEdit={canEdit} />}

            {active === 'approval-policy' && orgItems.length > 0 && me && <ApprovalPolicySettings me={me.email} />}
            {active === 'telegram' && canEdit && <TelegramBots />}
            {active === 'secrets-servers' && canEdit && secretsOn && <SecretsServers />}
            {active === 'backup-destinations' && canEdit && <BackupDestinations canEdit={canEdit} />}

            {active === 'organizations' && platformItems.length > 0 && (
              <>
                <Organizations />
                <OrgServices />
                <ApprovalLocksCard />
              </>
            )}
            {active === 'super-admins' && platformItems.length > 0 && me && <SuperAdmins me={me.email} />}

            {active === 'global-home' && statusItems.length > 0 && <GlobalHome onOpen={open} />}
            {active === 'status' && statusItems.length > 0 && <ControlStatusSection onOpen={open} />}
            {active === 'control-updates' && statusItems.length > 0 && <ControlUpdateSection />}
            {active === 'control-backups' && statusItems.length > 0 && <ControlBackupsSection />}
            {active === 'control-readiness' && statusItems.length > 0 && <ControlReadinessSection onOpen={open} />}

            {/* Outside the default organization, Storage is the organization's own. */}
            {orgStorage && active === 'storage' && <OrgStorage />}

            {showControl && controlItems.some((c) => c.id === active) && (
              <>
                <ControlSaveBar ctl={ctl} />
                {ctl.loading ? (
                  <Skeleton h={240} />
                ) : (
                  <ControlSection id={active as ControlSectionId} ctl={ctl} />
                )}
                {active === 'security' && (
                  <FleetRecoveryKey />
                )}
              </>
            )}
          </Stack>
        </Group>
      </PageBody>

      <Modal
        opened={confirmOpen}
        onClose={confirm.close}
        title="Apply session policy"
        size="md"
      >
        {loosening > 0 && (
          <Alert color="rose" icon={<IconAlertTriangle size={16} />} mb="md">
            <Text size={FS.body} lh={1.5}>
              {loosening === 1 ? 'One change loosens' : `${loosening} changes loosen`}{' '}
              the policy. Every session opened after this uses it.
            </Text>
          </Alert>
        )}
        <Text size={FS.meta} c="dimmed" mb="xs">
          The whole policy is written, and the change is recorded in the audit log against
          your account.
        </Text>
        <List size="xs" spacing={SP.snug}>
          {directChanged && saved && draft && (
            <List.Item
              icon={
                <ThemeIcon size={16} radius="sm" variant="light" color={directLoosens ? 'rose' : 'teal'}>
                  {directLoosens ? <IconAlertTriangle size={10} /> : <IconLock size={10} />}
                </ThemeIcon>
              }
            >
              <Text size="xs" span>Direct SSH logins — </Text>
              <Text size="xs" span fw={600} c={directLoosens ? INK.denied : INK.verified}>
                {directSshLabel(saved.directSsh)} → {directSshLabel(draft.directSsh)}
              </Text>
            </List.Item>
          )}
          {toggled.map((f) => {
            const on = Boolean(draft?.[f.key])
            return (
              <List.Item
                key={f.key}
                icon={
                  <ThemeIcon
                    size={16}
                    radius="sm"
                    variant="light"
                    color={f.riskOn === on ? 'rose' : 'teal'}
                  >
                    {on ? <IconLock size={10} /> : <IconAlertTriangle size={10} />}
                  </ThemeIcon>
                }
              >
                <Text size="xs" span>{f.label} — </Text>
                <Text size="xs" span fw={600} c={f.riskOn === on ? INK.denied : INK.verified}>
                  {on ? 'enabled' : 'disabled'}
                </Text>
              </List.Item>
            )
          })}
        </List>
        <Group justify="flex-end" mt="md">
          <Button variant="subtle" color="slate" onClick={confirm.close}>
            Cancel
          </Button>
          <Button
            color={loosening > 0 ? 'rose' : 'teal'}
            loading={savePolicy.isPending}
            onClick={commit}
          >
            Apply policy
          </Button>
        </Group>
      </Modal>
    </Box>
  )
}

const navOption = (i: NavItem) => ({ value: i.id, label: i.changed ? `${i.label} (unsaved)` : i.label })

function SectionNav({ title, items, active, onOpen }: {
  title: string
  items: NavItem[]
  active: SectionId
  onOpen: (id: SectionId) => void
}) {
  return (
    <Box mb="md">
      <Text size={FS.micro} c="dimmed" fw={600} tt="uppercase" px="sm" mb={SP.tight}>
        {title}
      </Text>
      {items.map((i) => (
        <NavLink
          key={i.id}
          component="button"
          type="button"
          label={i.label}
          active={i.id === active}
          variant="light"
          leftSection={<i.icon size={15} />}
          rightSection={i.changed
            ? <Badge size="xs" color="amber" variant="outline">unsaved</Badge>
            : i.count
              ? <Badge size="xs" color={i.count.color} variant="light" aria-label={`${i.count.n} problems`}>{i.count.n}</Badge>
              : null}
          onClick={() => onOpen(i.id)}
          aria-current={i.id === active ? 'page' : undefined}
          style={{ borderRadius: 'var(--mantine-radius-sm)' }}
        />
      ))}
    </Box>
  )
}

/** The control plane's one save, for whichever of its sections changed. */
function ControlSaveBar({ ctl }: { ctl: ControlSettingsState }) {
  if (!ctl.dirty) return null
  return (
    <Alert color="amber" variant="light" p="xs" icon={<IconDeviceFloppy size={16} />}>
      <Group justify="space-between" wrap="wrap" gap="xs">
        <Text size={FS.body}>
          Unsaved: {ctl.changedSections.map((c) => c.label).join(', ')}. One save applies them all.
        </Text>
        <Group gap="xs">
          <Button variant="subtle" color="slate" size="xs" onClick={ctl.discard} disabled={ctl.saving}>
            Discard settings
          </Button>
          <Button size="xs" leftSection={<IconDeviceFloppy size={14} />}
            loading={ctl.saving} onClick={() => void ctl.save()}>
            Save and apply
          </Button>
        </Group>
      </Group>
    </Alert>
  )
}

/**
 * Direct SSH logins: what a server's agent does with a login that reached
 * sshd without the console. Each server can choose its own on its page.
 */
function DirectSshCard({ value, saved, disabled, onChange }: {
  value: DirectSsh | null
  saved: DirectSsh | null
  disabled: boolean
  onChange: (v: DirectSsh) => void
}) {
  return (
    <SectionCard
      title="Logins that don't go through Argus"
      icon={IconTerminal2}
      description="What happens when someone runs ssh, scp or sftp straight to a server instead of opening it here."
      badge={value !== null && saved !== null && value !== saved
        ? <Badge size="xs" color="amber" variant="outline">unsaved</Badge>
        : undefined}
    >
      {value === null ? (
        <Skeleton h={120} />
      ) : (
        <Radio.Group value={value} onChange={(v) => onChange(v as DirectSsh)} aria-label="Direct SSH logins">
          <Stack gap="sm">
            {DIRECT_SSH_CHOICES.map((c) => (
              <Radio
                key={c.value}
                value={c.value}
                disabled={disabled}
                label={
                  <Group gap={SP.snug}>
                    <Text size="xs" fw={500}>{c.label}</Text>
                    {c.value === 'allow' && <Badge size="xs" color="rose">raises risk</Badge>}
                  </Group>
                }
                description={c.description}
              />
            ))}
          </Stack>
        </Radio.Group>
      )}
      <Text size={FS.micro} c="dimmed" lh={1.5} mt="md">
        A direct login tells Argus only the server account and the address it came from, not which
        person it was, so its recording is attributed to the account. Every decision is written to
        the audit log. A server can have its own setting on its page; servers without one use this.
      </Text>
    </SectionCard>
  )
}

function HostsAndTrust() {
  return (
    <Grid gap="sm">
      <Grid.Col span={{ base: 12, lg: 6 }}>
        <Alert color="sky" icon={<IconInfoCircle size={16} />} title="Threat model, stated plainly">
          <Text size={FS.body} lh={1.55}>
            Sessions are relayed by the control plane and recorded by each server&rsquo;s agent,
            so the control plane holds session plaintext in memory while it relays. Treat it as
            your highest-value asset: no shared tenancy, its signing secret kept out of shared
            files, and the audit log replicated somewhere it cannot write.
          </Text>
        </Alert>
      </Grid.Col>

      <Grid.Col span={{ base: 12, lg: 6 }}>
        <Card>
          <Group gap={SP.cozy} mb={SP.snug}>
            <ThemeIcon variant="light" color="teal" size={22} radius="sm">
              <IconDeviceDesktop size={13} />
            </ThemeIcon>
            <Text fw={600} size="sm">Windows Remote Desktop</Text>
          </Group>
          <Text size={FS.micro} c="dimmed" lh={1.5}>
            Windows servers run the same agent, as a service. A desktop opens through it to the
            server&rsquo;s own Remote Desktop and is recorded on the server. The account&rsquo;s
            Windows password is asked for when the desktop opens and used once, in memory, to sign
            in; Argus does not keep it.
          </Text>
        </Card>
      </Grid.Col>
    </Grid>
  )
}

function PolicyCard({
  icon, title, note, fields, policy, saved, disabled, onChange,
}: {
  icon: typeof IconTerminal2
  title: string
  /** Stated once for the card rather than repeated on every toggle. */
  note?: React.ReactNode
  fields: FieldSpec[]
  policy: GatewayPolicy | null
  saved: GatewayPolicy | null
  disabled: boolean
  onChange: (key: PolicyKey, value: boolean) => void
}) {
  return (
    <SectionCard title={title} icon={icon}>
      {note && (
        <Alert color="slate" icon={<IconInfoCircle size={15} />} mb="md">
          <Text size={FS.micro} lh={1.55}>{note}</Text>
        </Alert>
      )}
      <Grid gap="lg">
        {fields.map((f) => (
          <Grid.Col key={f.key} span={{ base: 12, lg: fields.length > 2 ? 6 : 12 }}>
            <Toggle
              spec={f}
              checked={policy?.[f.key] ?? false}
              loading={!policy}
              modified={Boolean(saved && policy && saved[f.key] !== policy[f.key])}
              disabled={disabled}
              onChange={(v) => onChange(f.key, v)}
            />
          </Grid.Col>
        ))}
      </Grid>
    </SectionCard>
  )
}

function Toggle({
  spec, checked, loading, modified, disabled, onChange,
}: {
  spec: FieldSpec
  checked: boolean
  loading: boolean
  modified: boolean
  disabled: boolean
  onChange: (v: boolean) => void
}) {
  // Risk is a property of the position, not of the field: leaving SFTP
  // proxying off is as much a loosening as turning agent forwarding on.
  const risky = spec.riskOn === checked
  return (
    <Group justify="space-between" wrap="nowrap" align="flex-start" gap="lg">
      <Box>
        <Group gap={SP.snug}>
          <Text size="xs" fw={500}>{spec.label}</Text>
          {risky && <Badge size="xs" color="rose">raises risk</Badge>}
          {modified && <Badge size="xs" color="amber" variant="outline">unsaved</Badge>}
        </Group>
        <Text size={FS.micro} c="dimmed" mt={SP.hair} lh={1.5}>{spec.description}</Text>
      </Box>
      {loading ? (
        <Skeleton height={20} width={36} radius="xl" style={{ flexShrink: 0 }} />
      ) : (
        <Switch
          color={spec.riskOn ? 'rose' : 'teal'}
          checked={checked}
          disabled={disabled}
          onChange={(e) => onChange(e.currentTarget.checked)}
          aria-label={spec.label}
          style={{ flexShrink: 0 }}
        />
      )}
    </Group>
  )
}
