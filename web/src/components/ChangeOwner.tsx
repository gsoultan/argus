import { useEffect, useState } from 'react'
import { Alert, Button, Code, Group, Loader, Modal, Select, Stack, Text } from '@mantine/core'
import { FS } from '~/theme'
import { OWNER_ROLES_SQL, ownerChange } from '~/lib/pgOwners'
import type { Collect } from '~/components/DatabaseAdmin'

/*
Change owner… on a table, view, sequence or schema in the tree (DBA only).

It writes ALTER … OWNER TO for the role picked and hands it to the
pg.as_owner flow (useAsOwner), which shows exactly what the approver will
see before anything is sent: Argus runs its own hand-over on its admin
account once someone else approves it, as it does for the same statement
typed into a query tab. The roles offered are the ones Argus would hand an
object to; the agent checks again when it runs.
*/

export interface OwnerTarget {
  kind: string
  schema: string
  /** The object's name; for a schema, its own. */
  name: string
  /** Who owns it now, when the tree knows. */
  owner?: string
}

export function ChangeOwnerDialog({ target, collect, onContinue, onClose }: {
  target: OwnerTarget
  collect: Collect
  /** Asks for the hand-over; resolves with the control plane's refusal, or null once its dialog is showing. */
  onContinue: (sql: string) => Promise<string | null>
  onClose: () => void
}) {
  const [roles, setRoles] = useState<{ value: string; label: string }[] | null>(null)
  const [readError, setReadError] = useState<string | null>(null)
  const [role, setRole] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [refused, setRefused] = useState<string | null>(null)

  useEffect(() => {
    let live = true
    void collect(OWNER_ROLES_SQL, 2000).then((r) => {
      if (!live) return
      if (r.error) { setReadError(r.error.error ?? 'Postgres refused it'); setRoles([]); return }
      setRoles(r.rows.filter((x) => x[0] && x[0] !== target.owner).map((x) => ({ value: x[0]!, label: x[1] === 'true' ? `${x[0]} (signs in)` : x[0]! })))
    })
    return () => { live = false }
  }, [collect, target.owner])

  const what = target.kind === 'schema' ? `schema ${target.schema}` : `${target.schema}.${target.name}`
  const sql = role ? ownerChange(target.kind, target.schema, target.name, role) : ''
  const go = async () => {
    setBusy(true)
    setRefused(null)
    const why = await onContinue(sql)
    setBusy(false)
    if (why) setRefused(why)
    else onClose()
  }

  return (
    <Modal opened onClose={onClose} title={<Text fw={650}>Change the owner of {what}</Text>} centered>
      <Stack gap="sm">
        <Text size={FS.body}>
          Now owned by <Text span ff="monospace" fw={600}>{target.owner || 'unknown'}</Text>.
          {target.kind === 'schema' && ' Only the schema changes hands; the tables in it keep their owners.'}
        </Text>
        {roles === null ? <Loader size="sm" /> : (
          <Select label="New owner" placeholder="Pick a role" searchable data={roles} value={role} onChange={setRole} data-autofocus
            nothingFoundMessage="No role Argus would hand it to" comboboxProps={{ withinPortal: true }}
            description="Superusers, Postgres’s and Argus’s own roles, and roles with server file access are not offered." />
        )}
        {readError && <Text size={FS.meta} c="rose">Could not read the roles: {readError}</Text>}
        {sql && <Code block>{sql}</Code>}
        <Text size={FS.micro} c="dimmed">
          Argus runs this on its admin account after someone else approves it in Approvals. The new owner must be able to create in the schema.
        </Text>
        {refused && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>Argus will not do this: {refused}</Text></Alert>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button disabled={!sql} loading={busy} onClick={() => void go()}>Continue</Button>
        </Group>
      </Stack>
    </Modal>
  )
}
