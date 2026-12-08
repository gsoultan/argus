import { useEffect, useState } from 'react'
import {
  Alert, Badge, Box, Button, Card, Checkbox, Code, Group, Modal, MultiSelect,
  SegmentedControl, Stack, Text, TextInput, Textarea, Tooltip,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { notifications } from '@mantine/notifications'
import { useQuery } from '@tanstack/react-query'
import { createFileRoute } from '@tanstack/react-router'
import {
  IconAlertTriangle, IconCheck, IconClipboardCheck, IconClockHour4, IconCloud, IconPlus, IconTerminal2, IconX,
} from '@tabler/icons-react'
import { EmptyState, PageBody, PageHeader, Toolbar } from '~/components/page'
import { Mono, RequestStateBadge, absTime, relTime } from '~/components/primitives'
import { FS, SP, INK } from '~/theme'
import { notifyError, notifyWarn } from '~/lib/notify'
import {
  assetsQuery, directLoginsQuery, meQuery, requestQuery, requestsQuery, useCancelRequest, useCreateRequest,
  useDecideDirectLogin, useDecideRequest,
} from '~/lib/queries'
import { requestOutcome, settledMeanwhile } from '~/lib/requestOutcome'
import { canSee } from '~/lib/roles'
import { LoginAsPicker } from '~/components/LoginAsPicker'
import { AccessQueue } from '~/components/cloud/Access'
import { ChangesList } from '~/components/cloud/ChangesList'
import { cloudChangesQuery } from '~/lib/cloud'
import { ChangeReview, ChangesTable } from '~/components/ChangeReview'
import { ImpactText } from '~/components/ChangeImpact'
import { ApproveOwn } from '~/components/ApproveOwn'
import { impactOf } from '~/lib/changeApproval'
import { levelName } from '~/lib/engines'
import type { AccessRequest, DBLevel, DirectLogin, StatementAsk } from '~/types/domain'
import { serverPicker } from '~/components/serverPicker'
import { assetHostnameAside } from '~/lib/assetType'

/**
 * Everything waiting on a person, in one place: logins straight to a server
 * that its rule holds, and access people asked for. It is a menu item of its
 * own because for the first kind someone is sitting at a terminal.
 *
 * Open to everyone. Someone who cannot decide sees their own requests here and
 * asks for access from it; the menu only lists it for those who decide.
 */
export const Route = createFileRoute('/approvals')({
  component: Approvals,
  // `ask` opens the request form for one server, from a server someone could
  // not open; `as` is the account they wanted.
  // `req` opens one change request for review, from the bell or a banner.
  validateSearch: (s: Record<string, unknown>): { ask?: string; as?: string; req?: string } => ({
    ...(typeof s.ask === 'string' && s.ask ? { ask: s.ask } : {}),
    ...(typeof s.as === 'string' && s.as ? { as: s.as } : {}),
    ...(typeof s.req === 'string' && s.req ? { req: s.req } : {}),
  }),
  loader: ({ context }) => context.queryClient.ensureQueryData(requestsQuery()),
})

/** Policy caps. The Go control plane enforces these; the form mirrors them. */
const MAX_DURATION_MINUTES = 240
const MIN_JUSTIFICATION = 20
const MIN_DENIAL_NOTE = 5

interface RequestDraft {
  assetHostnames: string[]
  principal: string
  durationMinutes: number
  justification: string
  breakGlass: boolean
}

const EMPTY_REQUEST: RequestDraft = {
  assetHostnames: [],
  principal: '',
  durationMinutes: 60,
  justification: '',
  breakGlass: false,
}

const validateAssetIds = (value: string[]) =>
  value.length === 0 ? 'Select at least one host.' : undefined

const validateJustification = (value: string) =>
  value.trim().length < MIN_JUSTIFICATION
    ? `Give an approver something to act on — at least ${MIN_JUSTIFICATION} characters.`
    : undefined

function Approvals() {
  const [tab, setTab] = useState<'pending' | 'all'>('pending')
  const { data: requests } = useQuery(requestsQuery(tab === 'pending' ? 'pending' : undefined))
  const search = Route.useSearch()
  const [newOpen, newModal] = useDisclosure(Boolean(search.ask))
  const { data: me } = useQuery(meQuery())
  // Whoever can decide requests is sent the whole queue; everyone else is sent
  // their own (the control plane narrows it), so the page talks to each.
  const decides = canSee(me?.role, 'approvers')
  // An editor of a database whose editors approve each other's changes is
  // sent those too, marked asEditor; they decide those and nothing else.
  const mine = me?.email.toLowerCase()
  const editing = !decides && (requests ?? []).some((r) => r.asEditor)
  const changes = (requests ?? []).filter((r) => r.statement && r.state === 'pending')
  const navigate = Route.useNavigate()
  const [reviewId, setReviewId] = useState<string | null>(search.req ?? null)
  useEffect(() => { if (search.req) setReviewId(search.req) }, [search.req])
  // The request an alert links to is read on its own: by the time the alert
  // is opened it may be decided or taken back, and so missing from the queue.
  // It used to be looked up in the queue only, and the link opened nothing.
  const one = useQuery({ ...requestQuery(reviewId ?? ''), enabled: !!reviewId })
  const review = reviewId ? (requests ?? []).find((r) => r.id === reviewId) ?? one.data ?? null : null
  const closeReview = () => {
    setReviewId(null)
    // Off the address too, so the same alert opens it again.
    if (search.req) void navigate({ search: (s) => ({ ...s, req: undefined }), replace: true })
  }
  useEffect(() => {
    if (reviewId && one.isError && !(requests ?? []).some((r) => r.id === reviewId)) {
      notifyWarn('Request not found', 'It does not exist, or it is not one you can see.')
      closeReview()
    }
  }, [reviewId, one.isError])
  const mayDecide = (r: AccessRequest) => (decides || !!r.asEditor) && r.requesterEmail.toLowerCase() !== mine
  // Their own, when nobody else could decide it: the control plane marks
  // each request with the rule it decides by, so the button is never offered
  // on one it would refuse (another editor of the database, say).
  const mayApproveOwn = (r: AccessRequest) => !!r.approveOwn && r.requesterEmail.toLowerCase() === mine

  return (
    <Box>
      <PageHeader
        title={decides || editing ? 'Approvals' : 'My requests'}
        description={
          decides
            ? 'People waiting on you. Logins straight to a server come first, because someone is at a terminal.'
            : editing
              ? 'Changes on databases you edit, and your own requests. Session requests are for admins and approvers.'
              : 'Access you asked for. An approver decides, and it ends by itself when the time is up.'
        }
        actions={
          <Button variant={decides ? 'default' : 'filled'} leftSection={<IconPlus size={14} />} onClick={newModal.open}>
            Ask for access
          </Button>
        }
      />

      <PageBody>
        {/* Queue/History narrows the list below rather than acting on anything,
            so it sits with the list. It used to share the header's action slot
            with the button that files a new request. */}
        <Toolbar
          right={
            requests && requests.length > 0 ? (
              <Text size={FS.micro} c="dimmed">
                {requests.length} {tab === 'pending' ? 'waiting' : 'total'}
              </Text>
            ) : undefined
          }
        >
          <SegmentedControl
            value={tab}
            onChange={(v) => setTab(v as 'pending' | 'all')}
            data={[
              { label: decides ? 'Queue' : 'Waiting', value: 'pending' },
              { label: 'History', value: 'all' },
            ]}
          />
        </Toolbar>

        {decides && tab === 'pending' && (
          <DirectLoginQueue
            canDecide={me?.role === 'approver' || me?.role === 'admin' || me?.role === 'owner'}
          />
        )}

        {tab === 'pending' && (decides || editing) && (
          <ChangesTable reqs={changes} mine={me?.email} onOpen={(r) => setReviewId(r.id)} />
        )}

        {decides && tab === 'pending' && <CloudQueue />}
        {decides && tab === 'pending' && <AccessQueue />}

        {decides && (
          <Group gap={SP.cozy}>
            <IconClipboardCheck size={16} />
            <Text fw={600} size="sm">Access asked for</Text>
          </Group>
        )}
        {/* Requests tile across a wide screen rather than stretching one
            card to 1900px, which put Approve a whole screen away from the
            name it approves. */}
        {requests && requests.length > 0 && (
          <div className="argus-cardgrid" data-size="wide">
            {requests.map((r) => (
              <RequestCard
                key={r.id}
                request={r}
                mine={!!mine && r.requesterEmail.toLowerCase() === mine}
                approveOwn={mayApproveOwn(r)}
                // The control plane refuses a decision from anyone else, and
                // refuses anyone deciding their own, so neither gets the buttons.
                canDecide={mayDecide(r)}
                onReview={() => setReviewId(r.id)}
              />
            ))}
          </div>
        )}
        {requests?.length === 0 && (
          <Card>
            <EmptyState
              icon={IconClipboardCheck}
              title={
                !decides
                  ? tab === 'pending' ? 'None of your requests are waiting.' : 'You have not asked for access yet.'
                  : tab === 'pending' ? 'Nothing waiting for a decision.' : 'No requests yet.'
              }
              description={
                !decides
                  ? 'Press Ask for access to ask for a server or an account you do not have. An approver will decide.'
                  : tab === 'pending'
                    ? 'Every request has been decided. Approved grants expire on their own when their window closes.'
                    : 'Nobody has asked for privileged access. Requests filed here are what the audit log records a decision against.'
              }
              action={
                <Button
                  variant="light"
                  leftSection={<IconPlus size={14} />}
                  onClick={newModal.open}
                >
                  Ask for access
                </Button>
              }
            />
          </Card>
        )}
      </PageBody>

      <NewRequestModal opened={newOpen} onClose={newModal.close} host={search.ask} account={search.as} />
      {review?.statement && <ChangeReview request={review} canDecide={mayDecide(review)} approveOwn={mayApproveOwn(review)} me={me?.email} onClose={closeReview} />}
      {review && !review.statement && (
        <Modal opened onClose={closeReview} size="lg" centered title={<Text fw={650}>Access request</Text>}>
          <RequestCard request={review} canDecide={mayDecide(review)} mine={review.requesterEmail.toLowerCase() === mine}
            approveOwn={mayApproveOwn(review)}
            onReview={() => undefined} onDecided={closeReview} />
        </Modal>
      )}
    </Box>
  )
}

/**
 * Cloud changes waiting for someone other than the person who asked:
 * launches and removals in production, and the like. Shown only when there
 * are some, so a fleet without cloud accounts never sees it.
 */
function CloudQueue() {
  const { data } = useQuery(cloudChangesQuery({ pending: true }))
  if (!data?.length) return null
  return (
    <Stack gap="sm" mb="lg">
      <Group gap={SP.cozy}>
        <IconCloud size={16} />
        <Text fw={600} size="sm">Cloud changes</Text>
        <Badge size="sm" variant="light" color="amber">{data.length}</Badge>
      </Group>
      <ChangesList changes={data} empty={{ title: '', text: '' }} />
    </Stack>
  )
}

/**
 * Direct SSH logins waiting for a decision. Someone is sitting at a terminal
 * for each of these, so they come first and the list polls.
 */
function DirectLoginQueue({ canDecide }: { canDecide: boolean }) {
  const { data } = useQuery(directLoginsQuery())
  const now = Date.now()
  const waiting = (data ?? []).filter(
    (d) => d.state === 'pending' && new Date(d.expiresAt).getTime() > now,
  )
  if (waiting.length === 0) return null
  return (
    <Stack gap="sm">
      <Group gap={SP.cozy}>
        <IconTerminal2 size={16} />
        <Text fw={600} size="sm">Logins straight to a server</Text>
        <Badge size="xs" color="amber">{waiting.length}</Badge>
      </Group>
      {waiting.map((d) => <DirectLoginCard key={d.id} login={d} canDecide={canDecide} />)}
    </Stack>
  )
}

function DirectLoginCard({ login: d, canDecide }: { login: DirectLogin; canDecide: boolean }) {
  const decide = useDecideDirectLogin()
  const [note, setNote] = useState('')

  const onDecide = async (approve: boolean) => {
    try {
      await decide.mutateAsync({ id: d.id, approve, note })
    } catch (err) {
      notifyError(approve ? 'Login not approved' : 'Login not denied', err)
      return
    }
    notifications.show({
      color: approve ? 'teal' : 'rose',
      title: approve ? 'Login approved' : 'Login denied',
      message: approve
        ? `${d.principal} on ${d.hostname} is let in now, and the session is recorded.`
        : `${d.principal} on ${d.hostname} is refused.`,
    })
  }

  return (
    <Card className="argus-direct-login" style={{ borderColor: 'var(--mantine-color-amber-6)' }}>
      <Group justify="space-between" align="flex-start" wrap="wrap" gap="md">
        <Box style={{ minWidth: 0 }}>
          <Text fw={600} size="sm">
            <Mono>{d.principal}</Mono> on <Mono>{d.hostname}</Mono>
          </Text>
          <Text size={FS.meta} c="dimmed" mt={SP.hair}>
            From {d.clientAddr || 'an unknown address'}
            {d.command ? <>, to run <Mono>{d.command}</Mono></> : ', for an interactive shell'}
            {' · '}asked <Tooltip label={absTime(d.createdAt)}><span>{relTime(d.createdAt)}</span></Tooltip>
            {' · '}refused in {secondsLeft(d.expiresAt)} if nobody answers
          </Text>
          <SignedInWith d={d} />
          <Text size={FS.micro} c="dimmed" mt={SP.tight} lh={1.5}>
            The server already accepted this account&rsquo;s key or password. Argus cannot tell
            which person is using it, so approve only a login you expect.
          </Text>
        </Box>
        {canDecide && <Stack gap={SP.snug} style={{ flexShrink: 0 }}>
          <TextInput
            size="xs"
            aria-label="Note for the audit log"
            placeholder="Note for the audit log (optional)"
            maxLength={1000}
            value={note}
            onChange={(e) => setNote(e.currentTarget.value)}
            w={260}
          />
          <Group gap="xs" justify="flex-end">
            <Button size="xs" variant="light" color="rose" leftSection={<IconX size={14} />}
              loading={decide.isPending && decide.variables?.approve === false}
              disabled={decide.isPending} onClick={() => void onDecide(false)}>
              Deny
            </Button>
            <Button size="xs" color="teal" leftSection={<IconCheck size={14} />}
              loading={decide.isPending && decide.variables?.approve === true}
              disabled={decide.isPending} onClick={() => void onDecide(true)}>
              Approve
            </Button>
          </Group>
        </Stack>}
      </Group>
    </Card>
  )
}

function secondsLeft(iso: string): string {
  const s = Math.max(0, Math.round((Date.parse(iso) - Date.now()) / 1000))
  return s >= 60 ? `${Math.floor(s / 60)}m ${s % 60}s` : `${s}s`
}

/** What a statement approval would let run, as it will run. */
function StatementList({ ask }: { ask: StatementAsk }) {
  const [all, setAll] = useState(false)
  const shown = all ? ask.items : ask.items.slice(0, 3)
  return (
    <Stack gap={4} mt="xs" aria-label="Statements to approve">
      <Text size={FS.micro} c="dimmed">On <Mono>{ask.databaseName}</Mono>:</Text>
      {shown.map((it, i) => (
        <Code key={i} block style={{ whiteSpace: 'pre-wrap', fontSize: 12, opacity: it.used ? 0.6 : 1 }}>
          {it.sql}
          {it.params?.length ? `\n-- values: ${it.params.map((p) => (p === null ? 'NULL' : JSON.stringify(p))).join(', ')}` : ''}
          {it.used ? '\n-- ran' : ''}
        </Code>
      ))}
      {ask.items.length > 3 && (
        <Button size="compact-xs" variant="subtle" color="slate" onClick={() => setAll((v) => !v)} style={{ alignSelf: 'flex-start' }}>
          {all ? 'Show fewer' : `Show all ${ask.items.length}`}
        </Button>
      )}
    </Stack>
  )
}

function RequestCard({ request: r, canDecide, mine, approveOwn, onReview, onDecided }: {
  request: AccessRequest
  canDecide: boolean
  /** The reader asked for it, so may cancel it while it waits. */
  mine?: boolean
  /** The reader asked for it and nobody else could decide it (lib/selfApproval.ts). */
  approveOwn?: boolean
  onReview: () => void
  onDecided?: () => void
}) {
  const decide = useDecideRequest()
  const cancel = useCancelRequest()
  const { data: me } = useQuery(meQuery())
  const outcome = requestOutcome(r, me?.email)

  const onCancel = async () => {
    try {
      await cancel.mutateAsync(r.id)
    } catch (err) {
      if (settledMeanwhile(err)) notifyWarn('Already decided', err instanceof Error ? err.message : String(err))
      else notifyError('Request not cancelled', err)
      return
    }
    notifications.show({ color: 'slate', title: 'Request cancelled', message: 'Approvers no longer see it as waiting.' })
  }
  const [note, setNote] = useState('')
  const [expanded, setExpanded] = useState(false)

  const onDecide = async (decision: 'approved' | 'denied', confirmSelf?: string) => {
    if (decision === 'denied' && note.trim().length < MIN_DENIAL_NOTE) {
      setExpanded(true)
      notifyWarn('Reason required', 'A denial must say why, so the requester can act on it.')
      return false
    }
    // Guarded: an approval that the control plane refused must not look like one
    // that succeeded. Without this the button simply stops spinning and the
    // approver walks away believing they granted access.
    try {
      await decide.mutateAsync({ id: r.id, decision, note, confirmSelf })
    } catch (err) {
      // Decided by someone else, or taken back by the person who asked,
      // while it was on screen. The list is refetched and shows how.
      if (settledMeanwhile(err)) {
        notifyWarn('Nothing to decide', err instanceof Error ? err.message : String(err))
        return false
      }
      notifyError(
        decision === 'approved' ? 'Access not granted' : 'Request not denied',
        err,
      )
      return false
    }
    onDecided?.()
    notifications.show({
      color: decision === 'approved' ? 'teal' : 'rose',
      title: decision === 'approved' ? 'Access granted' : 'Request denied',
      message:
        decision === 'approved'
          ? r.principal === 'db:restore'
            ? `The restore ${r.requesterEmail} asked for starts now on ${r.assetHostnames[0]}.`
            : r.statement
            ? `${r.requesterEmail} can run ${r.statement.items.length === 1 ? 'it' : 'them'} once, within the hour.`
            : `${r.requesterEmail} can reach ${r.assetHostnames.length} host(s) as ${r.principal} for ${r.durationMinutes / 60}h.`
          : `${r.requesterEmail} was notified.`,
    })
    return true
  }

  const pending = r.state === 'pending'

  return (
    <Card
      // A stable handle for the list, the way .argus-stat marks a dashboard
      // tile. The Overview's "Pending approvals" tile lands here and the two
      // numbers have to be checkable against each other.
      className="argus-request"
      padding="lg"
      style={r.breakGlass && pending ? { borderColor: 'var(--color-denied)' } : undefined}
    >
      <Group justify="space-between" align="flex-start" wrap="nowrap" mb="sm" gap="md">
        <Box style={{ minWidth: 0 }}>
          <Group gap={SP.cozy} mb={SP.tight}>
            <Text fw={600} size="sm">{r.requesterEmail}</Text>
            <RequestStateBadge state={r.state} />
            {r.breakGlass && (
              <Tooltip label="Emergency path — separate approval chain, credential is revoked and regenerated after use">
                <Badge size="xs" color="rose" leftSection={<IconAlertTriangle size={10} />}>
                  break-glass
                </Badge>
              </Tooltip>
            )}
          </Group>
          <Text size={FS.body} c="dimmed" mb="xs" lh={1.5}>{r.justification}</Text>
          <Group gap={SP.snug} wrap="wrap">
            {r.principal === 'db:restore' ? (
              <Tooltip label="Approving replaces the database in place from a backup. The current one is renamed and kept for a day, so it can be put back.">
                <Badge size="xs" variant="filled" color="rose" leftSection={<IconAlertTriangle size={10} />}>restore in place</Badge>
              </Tooltip>
            ) : r.statement ? (
              <Tooltip label="Each statement runs once, exactly as shown, from this person's session, within the hour.">
                <Badge size="xs" variant="filled" color="amber" leftSection={<IconAlertTriangle size={10} />}>
                  {r.statement.items.length === 1 ? 'statement' : `${r.statement.items.length} statements`} on {r.statement.databaseLabel ?? 'a database'}
                </Badge>
              </Tooltip>
            ) : r.principal.startsWith('db:') ? (
              <Badge size="xs" variant="light" color="azure">{r.broker ? `${levelName(r.principal.slice(3) as DBLevel, 'rabbitmq')} on a broker` : `${r.principal.slice(3)} on a database`}</Badge>
            ) : (
              <Badge size="xs" variant="outline" color="slate">as {r.principal}</Badge>
            )}
            {r.principal !== 'db:restore' && !r.statement && <Badge size="xs" variant="outline" color="slate">{r.durationMinutes / 60}h window</Badge>}
            {r.assetHostnames.slice(0, 3).map((h) => (
              <Badge key={h} size="xs" variant="outline" color="slate" className="argus-digest">
                {h.split('.')[0]}
              </Badge>
            ))}
            {r.assetHostnames.length > 3 && (
              <Badge size="xs" variant="outline" color="slate">
                +{r.assetHostnames.length - 3} more
              </Badge>
            )}
          </Group>
          {r.statement && (
            <Group gap={6} mt={6}>
              <ImpactText impact={impactOf(r.statement.summary)} fallback="Not counted" />
              {r.asEditor && <Text size={FS.micro} c="dimmed">· you can approve as an editor of {r.statement.databaseName}</Text>}
              <Button size="compact-xs" variant="light" onClick={onReview}>Review</Button>
            </Group>
          )}
          {r.statement && <StatementList ask={r.statement} />}
        </Box>

        <Box ta="right" style={{ flexShrink: 0 }}>
          <Text size={FS.micro} c="dimmed">{relTime(r.createdAt)}</Text>
          {r.expiresAt && r.state === 'approved' && (
            <Group gap={SP.tight} justify="flex-end" mt={SP.tight}>
              <IconClockHour4 size={11} style={{ color: 'var(--color-pending)' }} />
              <Text size={FS.micro} c={INK.pending}>expires {relTime(r.expiresAt)}</Text>
            </Group>
          )}
        </Box>
      </Group>

      {outcome && (
        <Box pt="xs" style={{ borderTop: '1px solid var(--color-line)' }}>
          <Text size={FS.micro} c="dimmed">
            {outcome.title} · {absTime(r.decidedAt)}
            {outcome.detail && ` — ${outcome.detail}`}
          </Text>
        </Box>
      )}

      {pending && !canDecide && (
        <Box pt="xs" style={{ borderTop: '1px solid var(--color-line)' }}>
          <Group justify="space-between" gap="xs">
            <Text size={FS.micro} c="dimmed">
              {mine && approveOwn ? 'Nobody else can approve this, so you may approve it yourself.'
                : r.statement ? 'Waiting for someone else to decide. Never you.' : 'Waiting for an approver.'}
            </Text>
            <Group gap="xs">
              {mine && approveOwn && (
                <ApproveOwn what="this request" loading={decide.isPending} onApprove={(confirmSelf) => onDecide('approved', confirmSelf)} />
              )}
              {mine && (
                <Button size="compact-xs" variant="subtle" color="rose" loading={cancel.isPending} onClick={() => void onCancel()}>
                  Cancel request
                </Button>
              )}
            </Group>
          </Group>
        </Box>
      )}

      {pending && canDecide && (
        <Box pt="sm" style={{ borderTop: '1px solid var(--color-line)' }}>
          {expanded && (
            <Textarea
              mb="xs"
              placeholder="Decision note — required when denying, optional when approving."
              autosize
              minRows={2}
              value={note}
              onChange={(e) => setNote(e.currentTarget.value)}
            />
          )}
          <Group justify="space-between">
            <Button
              size="compact-xs"
              variant="subtle"
              color="slate"
              onClick={() => setExpanded((v) => !v)}
            >
              {expanded ? 'Hide note' : 'Add note'}
            </Button>
            <Group gap="xs">
              <Button
                size="compact-xs"
                variant="light"
                color="rose"
                leftSection={<IconX size={13} />}
                loading={decide.isPending}
                onClick={() => onDecide('denied')}
              >
                Deny
              </Button>
              <Button
                size="compact-xs"
                color="teal"
                leftSection={<IconCheck size={13} />}
                loading={decide.isPending}
                onClick={() => onDecide('approved')}
              >
                {r.principal === 'db:restore' ? 'Approve the restore' : r.statement ? 'Approve to run once' : `Approve ${r.durationMinutes / 60}h`}
              </Button>
            </Group>
          </Group>
        </Box>
      )}
    </Card>
  )
}

/**
 * Five fields and two rules.
 *
 * This was the only consumer of @tanstack/react-form in the application, and it
 * cost 25 kB gzipped — more than the route it lived on. Plain state does the
 * same job here; the validation is two pure predicates that the submit button
 * and the field errors both read, so there is one definition of "valid" rather
 * than a library's copy and ours.
 */
function NewRequestModal({ opened, onClose, host, account }: {
  opened: boolean
  onClose: () => void
  host?: string
  account?: string
}) {
  const { data: assets } = useQuery(assetsQuery({}))
  const create = useCreateRequest()

  const [value, setValue] = useState<RequestDraft>(() => ({
    ...EMPTY_REQUEST,
    ...(host ? { assetHostnames: [host] } : {}),
    ...(account ? { principal: account } : {}),
  }))
  const [touched, setTouched] = useState<Record<string, boolean>>({})

  const set = <K extends keyof RequestDraft>(k: K, v: RequestDraft[K]) =>
    setValue((prev) => ({ ...prev, [k]: v }))

  const errors = {
    assetHostnames: validateAssetIds(value.assetHostnames),
    justification: validateJustification(value.justification),
  }
  const canSubmit = !errors.assetHostnames && !errors.justification && value.principal !== ''

  const close = () => {
    setValue(EMPTY_REQUEST)
    setTouched({})
    onClose()
  }

  const onSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    // Marking everything touched first means a submit attempt reveals whichever
    // field is blocking it, rather than leaving a disabled button unexplained.
    setTouched({ assetHostnames: true, justification: true })
    if (!canSubmit) return
    try {
      await create.mutateAsync(value)
    } catch (err) {
      // Kept open on failure. Closing would discard a justification the user
      // just wrote for a request that was never filed.
      notifyError('Request not submitted', err)
      return
    }
    notifications.show({
      color: 'teal',
      title: 'Request submitted',
      message: 'Approvers have been notified. You will get access the moment it is granted.',
    })
    close()
  }

  const picker = serverPicker(assets ?? [], {
    value: (a) => a.hostname,
    aside: (a) => `${assetHostnameAside(a) ? `${a.hostname} · ` : ''}${a.address}`,
  })
  // A server you cannot open is not in your list, so the one you came from is
  // added by name. The control plane decides whether it exists.
  if (host && !picker.data.some((o) => o.value === host)) picker.data.unshift({ value: host, label: host })

  return (
    <Modal opened={opened} onClose={close} title="Ask for access" size="lg">
      <form onSubmit={onSubmit}>
        <Stack gap="md">
          <MultiSelect
            size="sm"
            label="Servers"
            description="Pick only the servers the task needs. Asking for many at once usually gets denied."
            placeholder="Type a server name"
            searchable
            clearable
            maxDropdownHeight={240}
            {...picker}
            value={value.assetHostnames}
            onChange={(v) => set('assetHostnames', v)}
            onBlur={() => setTouched((t) => ({ ...t, assetHostnames: true }))}
            error={touched.assetHostnames ? errors.assetHostnames : undefined}
          />

          <LoginAsPicker
            hostnames={value.assetHostnames}
            value={value.principal}
            onChange={(v) => set('principal', v)}
          />

          <Box>
            <Text size="sm" fw={500} mb={SP.snug}>Window</Text>
            <SegmentedControl
              fullWidth
              value={String(value.durationMinutes)}
              onChange={(v) => set('durationMinutes', Number(v))}
              data={[
                { label: '30 min', value: '30' },
                { label: '1 hour', value: '60' },
                { label: '2 hours', value: '120' },
                { label: '4 hours', value: '240' },
              ]}
            />
            <Text size={FS.micro} c="dimmed" mt={SP.snug} lh={1.5}>
              Policy caps operator grants at {MAX_DURATION_MINUTES / 60} hours. Access
              revokes itself when the window closes — no cleanup task to forget.
            </Text>
          </Box>

          <Textarea
            size="sm"
            label="Why do you need it?"
            description="Mention the incident or change ticket if there is one. The approver reads this, and it is kept in the audit log."
            placeholder="INC-4471 — settlement worker stuck in retry loop, need to inspect queue depth on the primary."
            minRows={3}
            autosize
            value={value.justification}
            onChange={(e) => set('justification', e.currentTarget.value)}
            onBlur={() => setTouched((t) => ({ ...t, justification: true }))}
            error={touched.justification ? errors.justification : undefined}
          />

          <Box>
            <Checkbox
              color="rose"
              label="Break-glass — production is down and no approver is reachable"
              checked={value.breakGlass}
              onChange={(e) => set('breakGlass', e.currentTarget.checked)}
            />
            {value.breakGlass && (
              <Alert color="rose" mt="xs" icon={<IconAlertTriangle size={15} />}>
                <Text size={FS.body} lh={1.5}>
                  Break-glass grants access immediately and notifies every admin plus the
                  security channel. The credential is revoked and regenerated when the window
                  closes, and the session is reviewed. Use it when the alternative is a longer
                  outage — not to skip the queue.
                </Text>
              </Alert>
            )}
          </Box>

          <Group justify="flex-end" mt={SP.tight}>
            <Button variant="subtle" color="slate" onClick={close}>
              Cancel
            </Button>
            <Button type="submit" disabled={!canSubmit} loading={create.isPending}>
              Submit request
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  )
}

/**
 * How a held login signed in: which key, with its comment from the account's
 * authorized_keys, or a password. Said plainly when the server does not tell.
 */
function SignedInWith({ d }: { d: DirectLogin }) {
  if (!d.authMethod) {
    return (
      <Text size={FS.meta} c="dimmed" mt={SP.tight}>
        Signed in with: not known (the server&rsquo;s sshd has ExposeAuthInfo off)
      </Text>
    )
  }
  if (!d.keyFingerprint) {
    return (
      <Text size={FS.meta} mt={SP.tight}>
        Signed in with <Badge size="xs" variant="light" color="amber">{d.authMethod === 'keyboard-interactive' ? 'password (keyboard-interactive)' : d.authMethod}</Badge>
      </Text>
    )
  }
  return (
    <Text size={FS.meta} mt={SP.tight} style={{ overflowWrap: 'anywhere' }}>
      Signed in with key{' '}
      {d.keyComment && <Badge size="xs" variant="light" color="azure" mr={SP.tight}>{d.keyComment}</Badge>}
      <Mono>{d.keyFingerprint}</Mono>
      {d.keyType && <Text span size={FS.micro} c="dimmed"> {d.keyType}</Text>}
      {!d.keyFound && (
        <Badge size="xs" variant="light" color="rose" ml={SP.tight}>not in the account&rsquo;s authorized_keys</Badge>
      )}
    </Text>
  )
}
