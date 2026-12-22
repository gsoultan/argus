import { useState } from 'react'
import { Alert, Anchor, Box, Button, Code, Group, Modal, Stack, Text, Textarea } from '@mantine/core'
import { IconUserShield } from '@tabler/icons-react'
import { FS } from '~/theme'
import { notifyOk } from '~/lib/notify'
import { actsAs, maintCalls, ownerOf, useRunMaint, type MaintCheck } from '~/lib/maintApi'
import { changesOwner } from '~/lib/asOwner'

/*
A statement Postgres refused because only the object's owner may run it,
asked for as a pg.as_owner run (internal/tunnel/maint_owner.go) from under
the refusal in a query tab.

The button first asks the control plane what it would run and as whose
owner (a check, which makes nothing), so the dialog shows exactly what the
approver will see. Sending it makes the run, which waits for someone else
in Approvals on every database; the agent then runs it with SET ROLE to
that owner, never as a superuser.

ALTER … OWNER TO is the exception (handsTo): an owner may give its object
only to a role it belongs to, so Argus runs its own statement, built from
the names, on its admin account, after checking the role it goes to.
*/

export function AskAsOwner({ databaseId, sql }: { databaseId: string; sql: string }) {
  const [checking, setChecking] = useState(false)
  const [refused, setRefused] = useState<string | null>(null)
  const [check, setCheck] = useState<MaintCheck | null>(null)
  const [reason, setReason] = useState('')
  const [sent, setSent] = useState<string | null>(null)
  const [sendError, setSendError] = useState<string | null>(null)
  const run = useRunMaint()

  const open = async () => {
    setChecking(true)
    setRefused(null)
    try {
      setCheck(await maintCalls.check(databaseId, { kind: 'pg.as_owner', options: { sql } }))
    } catch (e) {
      setRefused(e instanceof Error ? e.message : String(e))
    } finally {
      setChecking(false)
    }
  }
  const send = async () => {
    if (!check) return
    setSendError(null)
    try {
      const r = await run.mutateAsync({ id: databaseId, kind: 'pg.as_owner', target: check.target, options: { sql }, reason: reason.trim() || undefined })
      const doing = check.handsTo ? `hands ${ownerOf(r.target)} to ${check.handsTo}` : `runs it as ${actsAs(r.target)}`
      const words = r.state === 'waiting'
        ? `Argus ${doing} once someone else approves it in Approvals. Follow it under Maintenance.`
        : `Argus ${check.handsTo ? `is handing ${ownerOf(r.target)} to ${check.handsTo}` : `is running it as ${actsAs(r.target)}`}. Follow it under Maintenance.`
      setSent(words)
      setCheck(null)
      notifyOk(r.state === 'waiting' ? 'Sent to approvers' : 'Sent to Argus', words)
    } catch (e) {
      setSendError(e instanceof Error ? e.message : String(e))
    }
  }

  return (
    <>
      <Group gap="xs" mt={6}>
        <Button size="compact-xs" variant="light" leftSection={<IconUserShield size={12} />} loading={checking} disabled={Boolean(sent)}
          onClick={() => void open()}>
          {changesOwner(sql) ? 'Ask Argus to change the owner…' : 'Ask Argus to run it as the owner…'}
        </Button>
      </Group>
      {refused && <Text size={FS.meta} mt={4} c="dimmed">Argus will not run this as the owner: {refused}</Text>}
      {sent && <Text size={FS.meta} mt={4} c="teal">{sent}</Text>}
      <Modal opened={Boolean(check)} onClose={() => setCheck(null)} title={check?.handsTo ? 'Change the owner' : 'Run as the owner'} size="lg">
        {check && (
          <Stack gap="sm">
            {check.handsTo ? (
              <Text size={FS.body} data-testid="as-owner-handover">
                Argus hands <Text span fw={600} ff="monospace">{ownerOf(check.target)}</Text> to <Text span fw={600} ff="monospace">{check.handsTo}</Text>.
                It runs the statement below, written from those names, on its admin account, because an owner may only give an object to a role it belongs to.
                It first checks that {check.handsTo} is not a superuser or one of Postgres’s or Argus’s own roles, and may create in the schema.
              </Text>
            ) : (
              <Text size={FS.body}>
                {check.target.object === 'role'
                  ? <>Argus runs this as the role <Text span fw={600} ff="monospace">{check.target.role}</Text> itself, which may set its own defaults</>
                  : <>Argus runs this as the owner of <Text span fw={600} ff="monospace">{ownerOf(check.target)}</Text></>}
                , with that role’s rights and no more: never as a superuser, and not as your role.
              </Text>
            )}
            <Code block style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{check.statement}</Code>
            {check.waits && (
              <Alert variant="light" color="amber" p="xs">
                <Text size={FS.meta}>
                  Someone else approves it in <Anchor href="/approvals" size={FS.meta}>Approvals</Anchor> first, on every database: Argus is acting as
                  another role.{check.target.object === 'relation' && ' If the statement locks the table, it gives up after a few seconds rather than hold up the table’s readers.'}
                </Text>
              </Alert>
            )}
            <Textarea label="Why" description="Shown to the approver" autosize minRows={2} value={reason} onChange={(e) => setReason(e.currentTarget.value)} />
            <Text size={FS.micro} c="dimmed">Who asked, who approved and who it ran as are kept on the run and in the audit log.</Text>
            {sendError && <Box><Text size={FS.meta} c="rose">{sendError}</Text></Box>}
            <Group justify="flex-end">
              <Button variant="default" onClick={() => setCheck(null)}>Cancel</Button>
              <Button loading={run.isPending} onClick={() => void send()}>{check.waits ? 'Send for approval' : check.handsTo ? 'Change the owner' : 'Run as the owner'}</Button>
            </Group>
          </Stack>
        )}
      </Modal>
    </>
  )
}
