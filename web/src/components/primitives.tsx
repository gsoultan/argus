import {
  Badge, Box, Card, CopyButton, Group, Skeleton, Text, ThemeIcon, Tooltip, UnstyledButton,
} from '@mantine/core'
import {
  IconAlertTriangle, IconArchive, IconCertificate, IconCheck, IconChevronRight,
  IconClockQuestion, IconCloudOff,
  IconCopy, IconDoorExit, IconKey, IconLock, IconPlayerRecordFilled,
  IconPlugConnected, IconPlugConnectedX, IconRouteAltLeft, IconShieldCheck,
  IconShieldOff,
} from '@tabler/icons-react'
import type {
  AgentState, AssetHealth, BypassPosture, CredentialMode, HostKeyState,
  RecordingFidelity, RequestState, RiskFlag, Session, SessionOrigin, SessionState,
} from '~/types/domain'
import { FS, INK } from '~/theme'
import { rem } from '@mantine/core'
import { EPOCH } from '~/lib/seed'
import { isConfigured } from '~/lib/live'

/* ── Time ────────────────────────────────────────────────────────────────── */

/**
 * A message put into a sentence the page ends itself: without its own full
 * stop, so "is no longer signed." does not read "signed..".
 */
export const inSentence = (s: string) => s.trim().replace(/[.\s]+$/, '')

/**
 * "now" for relative timestamps.
 *
 * The fixture uses a frozen epoch so demo data reads consistently. Live data
 * carries real timestamps, and measuring those against a frozen epoch renders
 * a session that just happened as "4d from now". Real data wins: once a
 * control plane is configured, use the wall clock.
 */
export function now(): number {
  return isConfigured() ? Date.now() : EPOCH
}

export function relTime(iso: string | null): string {
  if (!iso) return '—'
  const diff = now() - Date.parse(iso)
  const abs = Math.abs(diff)
  const suffix = diff >= 0 ? 'ago' : 'from now'
  const m = Math.round(abs / 60_000)
  if (m < 1) return 'just now'
  if (m < 60) return `${m}m ${suffix}`
  const h = Math.round(m / 60)
  if (h < 24) return `${h}h ${suffix}`
  const d = Math.round(h / 24)
  if (d < 30) return `${d}d ${suffix}`
  return `${Math.round(d / 30)}mo ${suffix}`
}

export function absTime(iso: string | null): string {
  if (!iso) return '—'
  return new Date(iso).toLocaleString('en-GB', {
    day: '2-digit', month: 'short', hour: '2-digit', minute: '2-digit', second: '2-digit',
  })
}

export function duration(fromIso: string, toIso: string | null): string {
  const end = toIso ? Date.parse(toIso) : now()
  const secs = Math.max(0, Math.round((end - Date.parse(fromIso)) / 1000))
  const h = Math.floor(secs / 3600)
  const m = Math.floor((secs % 3600) / 60)
  const s = secs % 60
  return h > 0 ? `${h}h ${m}m` : m > 0 ? `${m}m ${s}s` : `${s}s`
}

export function bytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KB`
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MB`
  return `${(n / 1024 ** 3).toFixed(2)} GB`
}

/**
 * How long a session ran — for all four things that can be true of one.
 *
 * `duration(startedAt, endedAt)` counts to now when the end time is null, which
 * is right for a session in progress and wrong for every other reason the field
 * can be empty. Two of those exist in the dev control plane right now: 15
 * sessions whose reporter went away without reporting the end, and 26
 * `terminated` ones stored before the end time was written outside the seal
 * branch. Both rendered as still running, the oldest at 310 hours, on the
 * Overview and in two tables.
 *
 * A terminal session with no end time gets no number at all. We know it
 * stopped and we do not know when, and "—" with the reason in a tooltip says
 * that; any figure here would be invented. Those rows are deliberately not
 * back-filled — stamping them `now()` would record a time nobody observed.
 */
export function SessionDuration({
  session,
  dimmed = true,
}: {
  session: Pick<
    Session,
    'startedAt' | 'endedAt' | 'state' | 'silent' | 'lastReportedAt' | 'endInferred'
  >
  dimmed?: boolean
}) {
  const text = (v: string) => (
    <Text size="xs" c={dimmed ? 'dimmed' : undefined}>{v}</Text>
  )

  if (session.endedAt) {
    // A deduced end is a lower bound: the session ran at least this long and
    // stopped at some unknown point after it. Rendering it as a plain figure
    // would be the same overstatement the silent case already avoids.
    if (session.endInferred) {
      return (
        <Tooltip label="At least this long. Argus closed the session at its last sighting; the real end was never observed.">
          {text(`${duration(session.startedAt, session.endedAt)}+`)}
        </Tooltip>
      )
    }
    return text(duration(session.startedAt, session.endedAt))
  }

  if (session.state !== 'active') {
    return (
      <Tooltip
        label="This session ended, but no end time was ever recorded for it — so how long it ran is not known. Counting to now would invent a figure."
        multiline
        maw={300}
      >
        {text('—')}
      </Tooltip>
    )
  }

  // Active but unreported: the clock stops at the last report, because
  // everything after it is time Argus cannot account for rather than time the
  // session was known to be running.
  if (session.silent && session.lastReportedAt) {
    return (
      <Tooltip label={`Running when last reported, ${relTime(session.lastReportedAt)}. Anything since is unaccounted for.`}>
        {text(`${duration(session.startedAt, session.lastReportedAt)}+`)}
      </Tooltip>
    )
  }

  return text(duration(session.startedAt, null))
}

/**
 * Whether this session's recording can actually be opened right now.
 *
 * A sealed recording with no object-storage key is not lost: the agent that
 * produced it still holds the file and queues the upload for retry. But it
 * cannot be fetched from here until that lands, and the list was showing the
 * fidelity badge, the byte count and a Replay button for all 44 sessions in
 * that state -- every one of which opened a player that could serve nothing.
 *
 * Nothing is said about an active session. Its recording is still being written
 * and has no business being in storage yet.
 */
/**
 * A recording the control plane has moved to its archive: recompressed at the
 * strongest setting, verified, and stored under archive/. It replays exactly
 * as before; this says only why the first frame may take a moment longer.
 */
export function isArchivedRecording(key: string | undefined | null): boolean {
  return !!key && /(^|\/)archive\//.test(key)
}

export function RecordingArchived({ session }: { session: Pick<Session, 'recordingKey'> }) {
  if (!isArchivedRecording(session.recordingKey)) return null
  return (
    <Tooltip
      label="Archived: recompressed and moved to the archive once it passed the archive age in Settings. It replays as before, and its chain is checked on every replay."
      multiline
      maw={320}
    >
      <ThemeIcon variant="light" color="gray" size={18} radius="sm" aria-label="Recording archived">
        <IconArchive size={12} />
      </ThemeIcon>
    </Tooltip>
  )
}

export function ArtefactPending({
  session,
}: {
  session: Pick<Session, 'state' | 'recordingKey'> & Partial<Pick<Session, 'recordingRemovedAt' | 'recordingRemovedBy'>>
}) {
  if (session.recordingRemovedAt) {
    // Gone on purpose. "Not on the control plane yet" would have someone
    // waiting for an upload that is never coming.
    return (
      <Tooltip
        label={`Removed${session.recordingRemovedBy ? ` by ${session.recordingRemovedBy}` : ''} to free storage. The session, its chain head and the audit entry remain.`}
        multiline
        maw={320}
      >
        <ThemeIcon variant="light" color="gray" size={18} radius="sm" aria-label="Recording removed">
          <IconCloudOff size={12} />
        </ThemeIcon>
      </Tooltip>
    )
  }
  if (session.state === 'active' || session.recordingKey) return null
  return (
    <Tooltip
      label="Recorded, but the artefact has not reached the control plane — it is still on the server whose agent recorded it, queued for retry. There is nothing to replay here until it lands."
      multiline
      maw={320}
    >
      {/* Named, because the tooltip is the only other thing that says what
          this is and a screen reader never opens one. */}
      <ThemeIcon
        variant="light"
        color="amber"
        size={18}
        radius="sm"
        aria-label="Recording not on the control plane yet"
      >
        <IconCloudOff size={12} />
      </ThemeIcon>
    </Tooltip>
  )
}

/* ── Status badges ───────────────────────────────────────────────────────── */

/**
 * `silent` is the state the console could not previously express.
 *
 * An agent killed rather than stopped never reports the end, so the session
 * stays `active` forever: fifteen in the dev control plane, the oldest live for
 * nineteen days by this badge's reckoning. Agents re-report what they hold once
 * a minute, and past three intervals of silence this stops claiming the session
 * is running.
 *
 * Amber, not rose. An agent going quiet can be someone with root killing it,
 * and is just as often a restart or a lost network. The honest reading is "we do
 * not know", which is what amber already means everywhere else here.
 */
export function SessionStateBadge({
  state,
  silent,
  lastReportedAt,
  endInferred,
}: {
  state: SessionState
  silent?: boolean
  lastReportedAt?: string | null
  endInferred?: boolean
}) {
  if (state === 'active' && silent) {
    return (
      <Tooltip
        label={`Reported active, but nothing has spoken for it since ${relTime(lastReportedAt ?? null)}. Its agent most likely went away without reporting the end — the session is not necessarily still running.`}
        multiline
        maw={320}
      >
        <Badge color="amber" leftSection={<IconAlertTriangle size={11} />}>unknown</Badge>
      </Tooltip>
    )
  }
  if (state === 'active') {
    return (
      <Badge
        color="sky"
        leftSection={<IconPlayerRecordFilled size={9} className="animate-pulse" />}
      >
        live
      </Badge>
    )
  }
  if (state === 'closed' && endInferred) {
    return (
      <Tooltip
        label={`Nothing reported this session for a day, so Argus closed it at ${relTime(lastReportedAt ?? null)} — the last moment it was seen alive. It ran at least that long; the actual end was never observed.`}
        multiline
        maw={320}
      >
        <Badge color="slate" leftSection={<IconClockQuestion size={11} />}>
          ended (inferred)
        </Badge>
      </Tooltip>
    )
  }
  const map = { closed: 'slate', terminated: 'rose', rejected: 'rose' } as const
  return <Badge color={map[state]}>{state}</Badge>
}

export function RequestStateBadge({ state }: { state: RequestState }) {
  const map: Record<RequestState, string> = {
    pending: 'amber', approved: 'teal', denied: 'rose', expired: 'slate', revoked: 'rose', cancelled: 'slate',
  }
  return <Badge color={map[state]}>{state}</Badge>
}

export function HealthDot({ health }: { health: AssetHealth }) {
  const color =
    health === 'reachable' ? 'var(--color-verified)'
    : health === 'degraded' ? 'var(--color-pending)'
    : 'var(--color-denied)'
  return (
    <Tooltip label={health}>
      <Box
        w={7}
        h={7}
        style={{
          borderRadius: '50%',
          background: color,
          boxShadow: `0 0 7px ${color}`,
          flexShrink: 0,
        }}
      />
    </Tooltip>
  )
}

/**
 * Host key state is the single most important signal in the whole product:
 * Argus terminates SSH, so if it hasn't verified the target's identity, nobody
 * has. An unpinned or changed key gets loud treatment on purpose.
 */
export function HostKeyBadge({ state }: { state: HostKeyState }) {
  if (state === 'pinned') {
    return (
      <Tooltip label="Host key pinned and verified on every connect">
        <Badge color="teal" leftSection={<IconShieldCheck size={11} />}>pinned</Badge>
      </Tooltip>
    )
  }
  if (state === 'changed') {
    return (
      <Tooltip label="Presented key no longer matches the pin. Connections are refused.">
        <Badge color="rose" leftSection={<IconAlertTriangle size={11} />}>changed</Badge>
      </Tooltip>
    )
  }
  return (
    <Tooltip label="No key pinned yet — the target's identity is unverified">
      <Badge color="amber" leftSection={<IconShieldOff size={11} />}>unpinned</Badge>
    </Tooltip>
  )
}

export function CredentialBadge({ mode }: { mode: CredentialMode }) {
  if (mode === 'ca-certificate') {
    return (
      <Tooltip label="Short-lived certificate minted per session. No standing credential exists.">
        <Badge color="teal" leftSection={<IconCertificate size={11} />}>certificate</Badge>
      </Tooltip>
    )
  }
  const label = mode === 'injected-key' ? 'injected key' : 'injected password'
  return (
    <Tooltip label="Vaulted secret injected by the gateway. The user never sees it, but it is standing credential.">
      <Badge color="slate" leftSection={<IconKey size={11} />}>{label}</Badge>
    </Tooltip>
  )
}

/**
 * Recording fidelity, stated plainly. PTY capture can be defeated by base64 or
 * by running a script whose body never reaches the screen — so we say so rather
 * than letting a buyer assume otherwise.
 */
export function FidelityBadge({ fidelity }: { fidelity: RecordingFidelity }) {
  if (fidelity === 'ebpf') {
    return (
      <Tooltip label="PTY replay plus kernel-observed execve/connect events. Survives obfuscation.">
        <Badge color="teal" leftSection={<IconLock size={11} />}>eBPF</Badge>
      </Tooltip>
    )
  }
  if (fidelity === 'pty') {
    return (
      <Tooltip label="Terminal replay only. An audit aid, not a security boundary — commands can be obscured.">
        <Badge color="amber">PTY only</Badge>
      </Tooltip>
    )
  }
  if (fidelity === 'statement') {
    return (
      <Tooltip label="Every statement, written on the server before it ran, with what Postgres answered.">
        <Badge color="teal" leftSection={<IconLock size={11} />}>every statement</Badge>
      </Tooltip>
    )
  }
  if (fidelity === 'rdp') {
    // Remote Desktop, a shared console screen and an Android device all
    // record this way. It used to fall through to "not recorded", so every
    // desktop session said it was not recorded while its replay played.
    return (
      <Tooltip label="Every screen update, recorded as it was sent, under the same hash chain as a terminal.">
        <Badge color="teal" leftSection={<IconLock size={11} />}>desktop</Badge>
      </Tooltip>
    )
  }
  return <Badge color="rose">not recorded</Badge>
}

const RISK_LABEL: Record<RiskFlag, string> = {
  'bypassed-gateway':
    'Connected straight to sshd, not through Argus — no policy was evaluated. Captured by the host agent.',
  'off-hours': 'Outside the configured working window',
  'new-asset-for-user': 'First time this user has reached this host',
  'root-principal': 'Session opened as root',
  'unpinned-host-key': 'Target host key was not pinned',
  'break-glass': 'Emergency access path used',
  'bulk-file-transfer': 'Unusually large file transfer volume',
  'kernel-evidence-waived':
    'Policy required kernel-observed execution evidence and there was none. Allowed by role — this recording cannot evidence what ran.',
  terminated: 'Ended by an administrator, not by the person using it',
  'recording-incomplete':
    'The replay is short of what happened — frames the session saw never reached the file',
  'no-credential-injection':
    'The user supplied their own password, so a standing credential still exists on the target',
  'legacy-credssp-binding':
    'Pre-version-5 CredSSP binding — not bound to a nonce, so a captured exchange can be replayed against another channel',
  'no-network-level-auth':
    'TLS without CredSSP — the user met the host’s own logon screen through the tunnel, unauthenticated until they typed something',
  'graphics-pipeline':
    'Drawn with the graphics pipeline (H.264). Replay decodes it in the browser, as the session did, so it needs one that decodes H.264',
}

export function RiskFlags({ flags }: { flags: RiskFlag[] }) {
  if (flags.length === 0) return <Text size="xs" c="dimmed">—</Text>
  return (
    <Group gap={4} wrap="wrap">
      {flags.map((f) => (
        <Tooltip key={f} label={RISK_LABEL[f]}>
          <Badge
            size="xs"
            color={
              f === 'bypassed-gateway' ||
              f === 'root-principal' ||
              f === 'break-glass' ||
              f === 'kernel-evidence-waived' ||
              f === 'recording-incomplete'
                ? 'rose'
                : 'amber'
            }
            variant={f === 'bypassed-gateway' ? 'filled' : 'light'}
          >
            {/* The stored name predates the agent tunnel; what it means is
                that the login did not come through Argus. */}
            {f === 'bypassed-gateway' ? 'bypassed-argus' : f}
          </Badge>
        </Tooltip>
      ))}
    </Group>
  )
}

/**
 * Where the session came from.
 *
 * A direct session means someone reached sshd without passing through
 * Argus: no approval, no time window, no principal restriction. The recording
 * exists — the host agent saw it — but every *preventive* control was skipped.
 * That is a control failure, so it is styled like one.
 */
export function OriginBadge({ origin }: { origin: SessionOrigin }) {
  if (origin === 'brokered') {
    return (
      <Tooltip label="Opened from the Argus console, through the server's agent — policy evaluated before the session existed.">
        <Badge color="teal" leftSection={<IconRouteAltLeft size={11} />}>brokered</Badge>
      </Tooltip>
    )
  }
  return (
    <Tooltip
      label="Connected straight to sshd on the host. Recorded by the agent, but no policy ran — no approval, no window, no principal check."
      multiline
      maw={300}
    >
      <Badge color="rose" variant="filled" leftSection={<IconDoorExit size={11} />}>
        direct
      </Badge>
    </Tooltip>
  )
}

/** Agent liveness. Silence is the interesting state — see BypassBadge. */
export function AgentBadge({ state, lastSeen }: { state: AgentState; lastSeen: string | null }) {
  if (state === 'healthy') {
    return (
      <Tooltip label={`Reporting — last seen ${relTime(lastSeen)}`}>
        <Badge color="teal" leftSection={<IconPlugConnected size={11} />}>agent</Badge>
      </Tooltip>
    )
  }
  if (state === 'stale') {
    return (
      <Tooltip
        label={`Stopped reporting ${relTime(lastSeen)}. A user with root can kill the agent — treat silence as hostile until proven otherwise.`}
        multiline
        maw={300}
      >
        <Badge color="rose" leftSection={<IconAlertTriangle size={11} />}>silent</Badge>
      </Tooltip>
    )
  }
  return (
    <Tooltip label="No agent installed — a direct connection to port 22 would leave no trace.">
      <Badge color="amber" leftSection={<IconPlugConnectedX size={11} />}>no agent</Badge>
    </Tooltip>
  )
}

/**
 * Can this host still be reached without Argus, and would anyone know?
 *
 * `enforced` is the goal state: no standing keys, CA-only trust, port 22
 * reachable from nowhere. A bypass you prevented beats one you
 * merely recorded.
 */
export function BypassBadge({ posture, unmanagedKeys }: {
  posture: BypassPosture
  unmanagedKeys: number
}) {
  if (posture === 'enforced') {
    return (
      <Tooltip label="No standing keys, certificate-only trust, port 22 firewalled off. Direct access is not possible.">
        <Badge color="teal" leftSection={<IconShieldCheck size={11} />}>closed</Badge>
      </Tooltip>
    )
  }
  if (posture === 'monitored') {
    return (
      <Tooltip
        label={
          unmanagedKeys > 0
            ? `${unmanagedKeys} key(s) Argus did not issue. A bypass is possible, but the agent would record it.`
            : 'A bypass is possible, but the agent would record it.'
        }
        multiline
        maw={300}
      >
        <Badge color="amber" leftSection={<IconShieldOff size={11} />}>
          {unmanagedKeys > 0 ? `${unmanagedKeys} unmanaged` : 'monitored'}
        </Badge>
      </Tooltip>
    )
  }
  return (
    <Tooltip label="No agent and no lockdown — a direct connection here would go completely unrecorded.">
      <Badge color="rose" variant="filled" leftSection={<IconAlertTriangle size={11} />}>
        unmonitored
      </Badge>
    </Tooltip>
  )
}

/* ── Digest ──────────────────────────────────────────────────────────────── */

/** Truncated hash with click-to-copy. Auditors compare these by eye. */
export function Digest({ value, chars = 12 }: { value: string; chars?: number }) {
  const short = value.length > chars ? `${value.slice(0, chars)}…` : value
  return (
    <CopyButton value={value} timeout={1200}>
      {({ copied, copy }) => (
        <Tooltip label={copied ? 'Copied' : value} multiline maw={420}>
          <UnstyledButton onClick={copy} className="argus-digest" c={copied ? INK.brand : 'dimmed'}>
            <Group gap={4} wrap="nowrap">
              <span>{short}</span>
              {copied ? <IconCheck size={11} /> : <IconCopy size={11} opacity={0.5} />}
            </Group>
          </UnstyledButton>
        </Tooltip>
      )}
    </CopyButton>
  )
}

/**
 * `principal@host`, with the account carrying the emphasis.
 *
 * Written inline on four pages, each choosing its own colour for the principal
 * — all of them teal, which is the verification colour and says nothing about
 * an account name. Azure is the brand, which is what an identifier is.
 */
export function Target({ principal, hostname }: { principal: string; hostname: string }) {
  return (
    // nowrap: hostnames are full of hyphens, and the browser treats every one
    // as a break opportunity — so `deploy@edge-02` split across two lines in a
    // narrow column while `ops@db-03` did not, and no two rows in the table
    // were the same height.
    <Text component="span" display="inline-block" ff="monospace" size="xs" style={{ whiteSpace: 'nowrap' }}>
      <Text span c={INK.brand} inherit fw={500}>{principal}</Text>
      <Text span c="dimmed" inherit>@</Text>
      {hostname.split('.')[0]}
    </Text>
  )
}

/**
 * Inline monospace. Renders as a span so it can sit inside a sentence — as a
 * block-level Text it broke the line and orphaned the following punctuation.
 */
export function Mono({ children, c }: { children: React.ReactNode; c?: string }) {
  return (
    <Text component="span" display="inline" ff="monospace" size="xs" c={c}>
      {children}
    </Text>
  )
}

/* ── Layout primitives ───────────────────────────────────────────────────── */

/**
 * Labelled value in a detail panel.
 *
 * Previously defined twice — once in the session detail and once in the asset
 * detail — which had already drifted by a pixel of top margin, so the same
 * construct sat differently on two pages a user moves between constantly.
 */
export function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <Box>
      <Text size={FS.micro} c="dimmed" fw={600} style={{ letterSpacing: '0.05em' }}>
        {label.toUpperCase()}
      </Text>
      <Box mt={2}>{children}</Box>
    </Box>
  )
}

/**
 * Headline number on a dashboard card.
 *
 * Also previously duplicated, in two visibly different forms: the overview's
 * had an icon, uppercase label and a 27px figure; coverage's had none of those
 * and a 28px one. Two cards that mean the same thing now look the same, and
 * `tone` decides emphasis rather than each caller inventing it.
 *
 * The label is uppercased in JavaScript rather than with `tt="uppercase"` on
 * purpose: these are the strings the route tests read, and a CSS transform
 * leaves the DOM text in sentence case where `getByText('LIVE SESSIONS')`
 * cannot find it.
 *
 * A clickable card now says so — a chevron and a pointer — because Coverage and
 * Users render the identical card with no destination, and a hover border was
 * the only thing distinguishing "this drills down" from "this is a number".
 */
export function Stat({
  label, value, sub, icon, color = 'slate', tone = 'ok', onClick,
}: {
  label: string
  /**
   * `undefined` renders a skeleton, and callers must not collapse it to 0.
   *
   * Coverage counted its gaps with `cov?.unreviewedHosts ?? 0`, so a page whose
   * entire job is "does Argus see everything?" answered "no gaps anywhere" for
   * as long as the request was in flight — the most reassuring possible reading
   * of not knowing. Same shape as a table rendering an empty tbody while it
   * loads, which is what DataTable already guards against.
   */
  value: string | number | undefined
  sub?: string
  icon?: typeof IconShieldCheck
  color?: string
  tone?: 'ok' | 'warn'
  onClick?: () => void
}) {
  const Icon = icon
  const interactive = Boolean(onClick)
  const warn = tone === 'warn'
  return (
    <Card
      padding="md"
      h="100%"
      onClick={onClick}
      {...(interactive
        ? {
            role: 'button',
            tabIndex: 0,
            onKeyDown: (e: React.KeyboardEvent) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault()
                onClick?.()
              }
            },
          }
        : {})}
      className={`argus-stat transition-colors ${interactive ? 'cursor-pointer argus-stat-link' : ''}`}
      // The tone is otherwise only an inline border colour, and a tile taking
      // its colour from a set other than the one it displays is exactly the
      // kind of thing worth asserting -- Coverage did it for a while.
      data-tone={tone}
      // The figure carries the warning, not the frame. Four amber-bordered
      // tiles in a row made a quiet morning look like an incident.
    >
      <Group justify="space-between" wrap="nowrap" align="flex-start" gap="sm">
        <Box style={{ minWidth: 0 }}>
          <Group gap={4} wrap="nowrap">
            <Text size={FS.meta} c="dimmed" fw={500}>
              {label}
            </Text>
            {interactive && (
              <IconChevronRight size={11} className="argus-stat-chevron" opacity={0.45} />
            )}
          </Group>
          {value === undefined ? (
            <Skeleton height={rem(27)} width={64} radius="sm" mt={6} />
          ) : (
            <Text size={FS.figure} fw={600} lh={1.15} mt={6} c={warn ? INK.pending : undefined}>
              {value}
            </Text>
          )}
          {sub && (
            <Text size={FS.meta} c="dimmed" mt={4} lh={1.45}>
              {sub}
            </Text>
          )}
        </Box>
        {Icon && (
          <ThemeIcon variant="light" color={warn ? color : 'slate'} size={30} radius="md">
            <Icon size={16} stroke={1.7} />
          </ThemeIcon>
        )}
      </Group>
    </Card>
  )
}

/**
 * Props that make a table row behave like the link it already looks like.
 *
 * Three tables navigated on click while being unreachable by keyboard and
 * announcing nothing to a screen reader; a fourth told the user to click rows
 * that had no handler at all. Spreading this onto a `Table.Tr` fixes both, and
 * makes it obvious when a row is *not* navigable.
 */
export function rowNav(onActivate: () => void) {
  return {
    onClick: onActivate,
    onKeyDown: (e: React.KeyboardEvent) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault()
        onActivate()
      }
    },
    tabIndex: 0,
    role: 'link',
    className: 'cursor-pointer argus-row',
  } as const
}
/**
 * A confirm dialog's title. It names the server by its alias when it has one,
 * and then gives the hostname under it: the name the audit log uses is never
 * hidden. The buttons below say only the verb, so a long name never pushes
 * them onto rows of their own.
 */
export function AssetDialogTitle({ text, name, hostname }: { text: string; name: string; hostname: string }) {
  return (
    <Box>
      <Text fw={600} fz="inherit" style={{ overflowWrap: 'anywhere' }}>{text}</Text>
      {name !== hostname && <Text size={FS.micro} c="dimmed" ff="monospace" style={{ overflowWrap: 'anywhere' }}>{hostname}</Text>}
    </Box>
  )
}

