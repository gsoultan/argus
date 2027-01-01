import { ActionIcon, Alert, Button, Group, Modal, Stack, Text, TextInput, Textarea } from '@mantine/core'
import { IconPlus, IconUserCheck, IconX } from '@tabler/icons-react'
import { useState, type ReactNode } from 'react'
import { labelProblem, needsApproval, useAskCloudChange, useDecideCloudChange, type CloudChange, type CloudChangeInput, type CloudEnvironment, type CloudItem } from '~/lib/cloud'
import { notifyError, notifyOk } from '~/lib/notify'
import { AloneOr, ApproveOwn } from '~/components/ApproveOwn'
import { useDecidesAlone } from '~/lib/selfApproval'
import { FS, INK } from '~/theme'
import { EnvBadge } from './common'

/*
 * What every cloud change shares, whatever it changes: the dialog that says
 * who must approve it and asks why, sending it, and saying what happened.
 */

/**
 * Tells the person what happened to the change they asked for. alone is
 * whether nobody else could approve it, so they approve it themselves.
 */
export function reportChange(c: CloudChange, done: string, alone = false) {
  if (c.state === 'awaiting_approval') notifyOk('Asked for approval', alone
    ? `${c.summary}. Nobody else can approve it, so approve it yourself on Approvals or Cloud › Changes.`
    : `${c.summary}. Someone else approves it on Approvals or Cloud › Changes.`)
  else if (c.state === 'failed') notifyError('The cloud refused the change', new Error(c.error || 'No reason was given.'))
  else notifyOk(done, c.summary)
}

/**
 * The frame every change shares: what it does, who must approve, and why.
 * asked is a change just asked for that only the person could approve: the
 * dialog then offers to approve it here, rather than send them elsewhere.
 */
export function ChangeModal({ title, env, level, reason, setReason, children, onClose, onSubmit, submit, color, busy, disabled, asked, done }: {
  title: ReactNode
  env: CloudEnvironment
  level: CloudChange['level']
  reason: string
  setReason: (s: string) => void
  children: ReactNode
  onClose: () => void
  onSubmit: () => void
  submit: string
  color?: string
  busy: boolean
  disabled?: boolean
  asked?: CloudChange | null
  /** What to call it once it has run, for the message. */
  done?: string
}) {
  const approval = needsApproval(env, level)
  // When nobody else could approve it, the person approves it themselves:
  // the heading must not say someone else does.
  const alone = useDecidesAlone('requests')
  if (asked) return <ApproveAsked title={title} c={asked} done={done ?? submit} onClose={onClose} />
  return (
    <Modal opened onClose={onClose} centered size="lg" title={<Text fw={700}>{title}</Text>}>
      <Stack gap="md">
        {children}
        {approval && (
          <Alert color="amber" variant="light" icon={<IconUserCheck size={16} />} p="sm">
            <Group gap={6} mb={2}><EnvBadge env={env} /><Text size={FS.meta} fw={600}>{alone ? 'You approve this yourself' : 'Someone else approves this'}</Text></Group>
            <Text size={FS.meta}>
              <AloneOr kind="requests" what="it">
                Nothing changes in the cloud until another admin, owner or approver approves it. It then runs as you, and the audit log has both of you.
              </AloneOr>
            </Text>
          </Alert>
        )}
        <Textarea label={approval ? 'Why' : 'Why (optional)'} description={approval ? (alone ? 'Kept with the change in the audit log.' : 'The approver sees this.') : 'Kept with the change in the audit log.'}
          autosize minRows={2} value={reason} onChange={(e) => setReason(e.currentTarget.value)} />
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color={color} loading={busy} disabled={disabled || (approval && reason.trim().length < 5)} onClick={onSubmit}>
            {approval ? 'Ask for approval' : submit}
          </Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/**
 * After asking for a change nobody else could approve: approve it here and
 * run it, or leave it waiting.
 */
function ApproveAsked({ title, c, done, onClose }: { title: ReactNode; c: CloudChange; done: string; onClose: () => void }) {
  const decide = useDecideCloudChange()
  const approve = async (confirmSelf: string) => {
    try {
      const out = await decide.mutateAsync({ id: c.id, verb: 'approve', confirmSelf })
      reportChange(out, done)
      onClose()
      return true
    } catch (err) {
      notifyError('Could not approve it', err)
      return false
    }
  }
  return (
    <Modal opened onClose={onClose} centered size="lg" title={<Text fw={700}>{title}</Text>}>
      <Stack gap="md" data-testid="approve-asked">
        <Alert color="amber" variant="light" icon={<IconUserCheck size={16} />} p="sm">
          <Text size={FS.meta} fw={600} mb={2}>Asked: {c.summary}</Text>
          <Text size={FS.meta}>
            Nobody else in this organization can approve it, so it waits for you. Approve it now to run it, or leave it
            waiting and approve it later on Approvals or Cloud › Changes.
          </Text>
        </Alert>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose} disabled={decide.isPending}>Leave it waiting</Button>
          <ApproveOwn size="sm" what="this change" label="Approve and run it" loading={decide.isPending} onApprove={approve} />
        </Group>
      </Stack>
    </Modal>
  )
}

/**
 * Sends a change. With approveHere, a change only the person could approve
 * keeps the dialog open, as asked, so they can approve it there and then.
 */
export function useSubmit(onClose: () => void, opts: { approveHere?: boolean } = {}) {
  const ask = useAskCloudChange()
  const alone = useDecidesAlone('requests')
  const [asked, setAsked] = useState<CloudChange | null>(null)
  const submit = async (in_: CloudChangeInput, done: string) => {
    try {
      const c = await ask.mutateAsync(in_)
      if (opts.approveHere && alone && c.state === 'awaiting_approval') {
        setAsked(c)
        return
      }
      reportChange(c, done, alone)
      onClose()
    } catch (err) {
      notifyError('Could not make the change', err)
    }
  }
  return { submit, busy: ask.isPending, asked }
}

export function TagsChange({ it, env, gcp, onClose }: { it: CloudItem; env: CloudEnvironment; gcp?: boolean; onClose: () => void }) {
  const r = it.resource
  const start = Object.entries(r.tags ?? {}).filter(([k]) => !k.startsWith('aws:') && !(gcp && k.startsWith('goog-'))).sort(([a], [b]) => a.localeCompare(b))
  const [rows, setRows] = useState<[string, string][]>(start.length ? start : [['', '']])
  const [reason, setReason] = useState('')
  const { submit, busy } = useSubmit(onClose)
  const before = new Map(start)
  const after = new Map(rows.filter(([k]) => k.trim()).map(([k, v]) => [k.trim(), v]))
  const set: Record<string, string> = {}
  for (const [k, v] of after) if (before.get(k) !== v) set[k] = v
  const remove = [...before.keys()].filter((k) => !after.has(k))
  const envKey = (k: string) => ['environment', 'env'].includes(k.toLowerCase())
  const touchesEnv = Object.keys(set).some(envKey) || remove.some(envKey)
  const changed = Object.keys(set).length + remove.length
  const edit = (i: number, j: 0 | 1, v: string) => setRows(rows.map((row, n) => n === i ? (j === 0 ? [v, row[1]] : [row[0], v]) : row))
  // Google keeps labels lowercase; say so as they are typed, not after.
  const keyError = (k: string) => gcp
    ? (k.trim() && labelProblem(k.trim(), '')) || undefined
    : k.toLowerCase().startsWith('aws:') ? 'AWS keeps aws: tags' : undefined
  const valueError = (k: string, v: string) => gcp && k.trim() && !labelProblem(k.trim(), '') ? labelProblem(k.trim(), v) : undefined
  const invalid = rows.some(([k, v]) => keyError(k) || valueError(k, v))
  const noun = gcp ? 'label' : 'tag'
  return (
    <ChangeModal title={`${gcp ? 'Labels' : 'Tags'} on ${r.name}`} env={env} level={touchesEnv ? 'change' : 'operate'} reason={reason} setReason={setReason}
      onClose={onClose} busy={busy} submit={changed ? `Save ${changed} change${changed === 1 ? '' : 's'}` : 'Save'} disabled={changed === 0 || invalid}
      onSubmit={() => void submit({ accountId: it.accountId, region: r.region, action: 'tags', resourceId: r.id,
        kind: r.kind === 'instance' ? undefined : r.kind, spec: { set, remove }, reason }, gcp ? 'Labels saved' : 'Tags saved')}>
      <Stack gap={6}>
        {gcp && (
          <Text size={FS.meta} c="dimmed">Google keeps labels lowercase: letters, digits, _ and -, up to 63 characters.</Text>
        )}
        {rows.map(([k, v], i) => (
          <Group key={i} gap="xs" wrap="nowrap" align="flex-start">
            <TextInput placeholder="Key" value={k} onChange={(e) => edit(i, 0, e.currentTarget.value)} style={{ flex: 2 }} aria-label={gcp ? 'Label key' : 'Tag key'}
              error={keyError(k)} />
            <TextInput placeholder="Value" value={v} onChange={(e) => edit(i, 1, e.currentTarget.value)} style={{ flex: 3 }} aria-label={gcp ? 'Label value' : 'Tag value'}
              error={valueError(k, v)} />
            <ActionIcon variant="subtle" color="gray" mt={4} aria-label={`Remove ${noun}`} onClick={() => setRows(rows.filter((_, n) => n !== i))}><IconX size={14} /></ActionIcon>
          </Group>
        ))}
        <Button variant="subtle" size="xs" w="fit-content" leftSection={<IconPlus size={13} />} onClick={() => setRows([...rows, ['', '']])}>Add a {noun}</Button>
      </Stack>
      {touchesEnv && (
        <Text size={FS.meta} c={INK.pending}>Changing the {gcp ? 'environment label' : 'Environment tag'} changes which rules apply here, so it counts as a bigger change.</Text>
      )}
    </ChangeModal>
  )
}
