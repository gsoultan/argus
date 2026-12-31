import { useState, type ReactNode } from 'react'
import { Alert, Anchor, Box, Button, Code, Group, Modal, Stack, Text, Textarea } from '@mantine/core'
import { IconUserShield } from '@tabler/icons-react'
import { FS } from '~/theme'
import { notifyOk } from '~/lib/notify'
import { actsAs, maintCalls, ownerOf, useRunMaint, type MaintCheck } from '~/lib/maintApi'
import { changesOwner, makesTable } from '~/lib/asOwner'

/*
A statement only an object's owner may run, asked for as a pg.as_owner run
(internal/tunnel/maint_owner.go): from under a refusal in a query tab
(AskAsOwner), from Change owner… on an object in the tree, or from the table
designer when the new table is to belong to its schema's owner.

Asking first checks with the control plane what it would run and as whose
owner (a check, which makes nothing), so the dialog shows exactly what the
approver will see. Sending it makes the run, which waits for someone else
in Approvals on every database; the agent then runs it with SET ROLE to
that owner, never as a superuser.

ALTER … OWNER TO is the exception (handsTo): an owner may give its object
only to a role it belongs to, so Argus runs its own statement, built from
the names, on its admin account, after checking the role it goes to.
CREATE TABLE schema.name runs as the schema's owner, so the table is that
role's from the start.
*/

export interface AsOwner {
  /** Checks sql with the control plane and, unless it refuses, shows what will run. Resolves with the refusal, or null. */
  ask: (sql: string) => Promise<string | null>
  checking: boolean
  /** The control plane's refusal of the last statement asked for. */
  refused: string | null
  /** What was sent, in words, once it has been. */
  sent: string | null
  /** The dialog; render it once. */
  dialog: ReactNode
}

/** The ask-and-send flow of a pg.as_owner run. onDone hears a send or a cancel. */
export function useAsOwner(databaseId: string, onDone?: (sent: boolean) => void): AsOwner {
  const [checking, setChecking] = useState(false)
  const [refused, setRefused] = useState<string | null>(null)
  const [check, setCheck] = useState<MaintCheck | null>(null)
  const [sql, setSql] = useState('')
  const [reason, setReason] = useState('')
  const [sent, setSent] = useState<string | null>(null)
  const [sendError, setSendError] = useState<string | null>(null)
  const run = useRunMaint()

  const ask = async (text: string) => {
    setChecking(true)
    setRefused(null)
    setSendError(null)
    setSql(text)
    try {
      setCheck(await maintCalls.check(databaseId, { kind: 'pg.as_owner', options: { sql: text } }))
      return null
    } catch (e) {
      const why = e instanceof Error ? e.message : String(e)
      setRefused(why)
      return why
    } finally {
      setChecking(false)
    }
  }
  const cancel = () => {
    setCheck(null)
    onDone?.(false)
  }
  const send = async () => {
    if (!check) return
    setSendError(null)
    try {
      const r = await run.mutateAsync({ id: databaseId, kind: 'pg.as_owner', target: check.target, options: { sql }, reason: reason.trim() || undefined })
      const creating = makesTable(sql)
      const doing = check.handsTo ? `hands ${ownerOf(r.target)} to ${check.handsTo}`
        : creating ? `makes the table as ${actsAs(r.target)}` : `runs it as ${actsAs(r.target)}`
      const doingNow = check.handsTo ? `is handing ${ownerOf(r.target)} to ${check.handsTo}`
        : creating ? `is making the table as ${actsAs(r.target)}` : `is running it as ${actsAs(r.target)}`
      const words = r.state === 'waiting'
        ? `Argus ${doing} once someone else approves it in Approvals. Follow it under Maintenance.`
        : `Argus ${doingNow}. Follow it under Maintenance.`
      setSent(words)
      setCheck(null)
      notifyOk(r.state === 'waiting' ? 'Sent to approvers' : 'Sent to Argus', words)
      onDone?.(true)
    } catch (e) {
      setSendError(e instanceof Error ? e.message : String(e))
    }
  }

  const creating = makesTable(sql)
  const title = check?.handsTo ? 'Change the owner' : creating ? 'Make the table as its schema’s owner' : 'Run as the owner'
  const dialog = (
    <Modal opened={Boolean(check)} onClose={cancel} title={title} size="lg">
      {check && (
        <Stack gap="sm">
          {check.handsTo ? (
            <Text size={FS.body} data-testid="as-owner-handover">
              Argus hands <Text span fw={600} ff="monospace">{ownerOf(check.target)}</Text> to <Text span fw={600} ff="monospace">{check.handsTo}</Text>.
              It runs the statement below, written from those names, on its admin account, because an owner may only give an object to a role it belongs to.
              It first checks that {check.handsTo} is not a superuser or one of Postgres’s or Argus’s own roles, and may create in the schema.
            </Text>
          ) : creating ? (
            <Text size={FS.body} data-testid="as-owner-create">
              Argus makes the table as the owner of <Text span fw={600} ff="monospace">{ownerOf(check.target)}</Text>, so it belongs to that role
              from the start, with that role’s rights and no more: never as a superuser, and not as your role.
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
            <Button variant="default" onClick={cancel}>Cancel</Button>
            <Button loading={run.isPending} onClick={() => void send()}>
              {check.waits ? 'Send for approval' : check.handsTo ? 'Change the owner' : creating ? 'Make the table' : 'Run as the owner'}
            </Button>
          </Group>
        </Stack>
      )}
    </Modal>
  )
  return { ask, checking, refused, sent, dialog }
}

/** The offer under a refusal in a query tab. */
export function AskAsOwner({ databaseId, sql }: { databaseId: string; sql: string }) {
  const a = useAsOwner(databaseId)
  return (
    <>
      <Group gap="xs" mt={6}>
        <Button size="compact-xs" variant="light" leftSection={<IconUserShield size={12} />} loading={a.checking} disabled={Boolean(a.sent)}
          onClick={() => void a.ask(sql)}>
          {changesOwner(sql) ? 'Ask Argus to change the owner…' : makesTable(sql) ? 'Ask Argus to make it as the schema’s owner…' : 'Ask Argus to run it as the owner…'}
        </Button>
      </Group>
      {a.refused && <Text size={FS.meta} mt={4} c="dimmed">Argus will not run this as the owner: {a.refused}</Text>}
      {a.sent && <Text size={FS.meta} mt={4} c="teal">{a.sent}</Text>}
      {a.dialog}
    </>
  )
}
