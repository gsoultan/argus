import { useState } from 'react'
import { Box, Button, Text } from '@mantine/core'
import { IconBolt } from '@tabler/icons-react'
import { FS } from '~/theme'
import { notifyOk } from '~/lib/notify'
import { AdminRefused, type Admin, type AdminFailure } from '~/components/DatabaseAdmin'
import { settingsDoneWords, type SettingChange, type SettingsDone } from '~/lib/pgSettings'

/*
Applies server settings through the agent's helper, the server's postgres
account (settings.set), for a session at DBA. The DBA level role is not a
superuser, so the same ALTER SYSTEM typed in the editor is refused. The change
is recorded in the session, and where the database's changes wait for
approval it is asked for first, as for any administrative operation.
*/

export function ApplySettingsButton({ admin, changes, label = 'Apply as postgres', size = 'compact-xs', onDone }: {
  admin: Admin
  changes: SettingChange[]
  label?: string
  size?: 'compact-xs' | 'xs'
  onDone?: (done: SettingsDone | undefined) => void
}) {
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [done, setDone] = useState<string | null>(null)
  const run = async () => {
    setBusy(true)
    setFailure(null)
    setDone(null)
    const r = await admin<SettingsDone>({ kind: 'settings.set', settings: changes })
    setBusy(false)
    if (r.error) { setFailure(r.error); return }
    const words = settingsDoneWords(changes, r.data)
    setDone(words)
    notifyOk('Settings changed', words)
    onDone?.(r.data)
  }
  return (
    <>
      <Button size={size} leftSection={<IconBolt size={12} />} loading={busy} disabled={changes.length === 0} onClick={() => void run()}
        title="Runs ALTER SYSTEM and a reload as the server's postgres account, recorded in this session">
        {label}
      </Button>
      {done && <Text size={FS.meta} c="teal" mt={4} style={{ flexBasis: '100%' }}>{done}</Text>}
      {failure && <Box mt={6} style={{ flexBasis: '100%' }}><AdminRefused error={failure} /></Box>}
    </>
  )
}
