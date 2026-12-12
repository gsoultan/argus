import { useState } from 'react'
import { Box, Button, Text } from '@mantine/core'
import { IconBolt } from '@tabler/icons-react'
import { FS } from '~/theme'
import { notifyOk } from '~/lib/notify'
import { AdminRefused, type Admin, type AdminFailure } from '~/components/DatabaseAdmin'
import type { RoleSpec } from '~/lib/pgRoleAlter'

/*
Changes a role through the agent's helper, the server's postgres account
(role.alter), for a session at DBA whose ALTER ROLE in the editor was refused
because its level role holds no ADMIN OPTION on that role. It is the same
operation Roles & access sends: recorded in the session with any password
replaced by a SCRAM verifier, and asked for first where the database's
changes wait for approval.
*/

export function ApplyRoleButton({ admin, role, label = 'Change as postgres' }: { admin: Admin; role: RoleSpec; label?: string }) {
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [done, setDone] = useState<string | null>(null)
  const run = async () => {
    setBusy(true)
    setFailure(null)
    setDone(null)
    const r = await admin({ kind: 'role.alter', role: { ...role } })
    setBusy(false)
    if (r.error) { setFailure(r.error); return }
    const words = `${role.rename ?? role.name} changed as the postgres account.`
    setDone(words)
    notifyOk(`${role.rename ?? role.name} changed`, r.tag ?? 'Done')
  }
  return (
    <>
      <Button size="compact-xs" leftSection={<IconBolt size={12} />} loading={busy} disabled={!!done} onClick={() => void run()}
        title="Runs this ALTER ROLE as the server's postgres account, recorded in this session">
        {label}
      </Button>
      {done && <Text size={FS.meta} c="teal" mt={4} style={{ flexBasis: '100%' }}>{done}</Text>}
      {failure && <Box mt={6} style={{ flexBasis: '100%' }}><AdminRefused error={failure} /></Box>}
    </>
  )
}
