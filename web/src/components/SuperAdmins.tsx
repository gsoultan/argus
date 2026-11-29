import { useState } from 'react'
import {
  ActionIcon, Alert, Badge, Button, Group, Modal, PasswordInput, Skeleton, Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { IconAlertTriangle, IconPlus, IconTrash, IconUsers } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { relTime } from '~/components/primitives'
import { notifyError, notifyOk } from '~/lib/notify'
import { addGlobalUser, globalUsers, removeGlobalUser, type GlobalUser } from '~/lib/live'
import { roleLabel } from '~/lib/roles'
import type { UserRole } from '~/types/domain'
import { FS } from '~/theme'

export const globalUsersKey = ['platform', 'users'] as const

/** The shortest password the control plane accepts (auth.MinPasswordLength). */
const MIN_PASSWORD = 12

/**
 * Global › Users: the people who manage Argus itself. Their sign-in lives in
 * Global; they are in an organization only where they joined it with a role,
 * which is listed here and changed from Organizations.
 */
export function SuperAdmins({ me }: { me: string }) {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({ queryKey: globalUsersKey, queryFn: globalUsers })
  const [adding, addModal] = useDisclosure(false)
  const [removing, setRemoving] = useState<GlobalUser | null>(null)
  const [form, setForm] = useState({ email: '', displayName: '', password: '' })

  const add = useMutation({
    mutationFn: () => addGlobalUser({ ...form, email: form.email.trim(), displayName: form.displayName.trim() }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: globalUsersKey })
      notifyOk('User added', `${form.displayName.trim() || form.email.trim()} can sign in to Global now. Pass the password on to them.`)
      addModal.close()
      setForm({ email: '', displayName: '', password: '' })
    },
    onError: (err) => notifyError('Could not add them', err),
  })
  const remove = useMutation({
    mutationFn: (e: string) => removeGlobalUser(e),
    onSuccess: (_, e) => {
      void qc.invalidateQueries({ queryKey: globalUsersKey })
      notifyOk('User removed', `${e} is signed out and can no longer sign in.`)
      setRemoving(null)
    },
    onError: (err) => notifyError('Could not remove them', err),
  })

  const last = (data?.length ?? 0) <= 1
  const ready = form.email.trim() !== '' && form.password.length >= MIN_PASSWORD

  return (
    <>
      <SectionCard
        title="Users"
        icon={IconUsers}
        iconColor="teal"
        description="The people who manage Argus itself: updates, backups, setup, the Argus-wide settings and the organizations. They sign in here, and are in an organization only where they join it with a role, from Organizations."
        action={<Button size="xs" leftSection={<IconPlus size={14} />} onClick={addModal.open}>Add user</Button>}
        flush
      >
        {error ? (
          <Alert color="rose" variant="light" icon={<IconAlertTriangle size={16} />} m="md">
            <Text size="xs">{error instanceof Error ? error.message : 'Could not list the users.'}</Text>
          </Alert>
        ) : isPending ? (
          <Skeleton h={120} m="md" />
        ) : (
          <Table verticalSpacing="xs" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Person</Table.Th>
                <Table.Th>In organizations</Table.Th>
                <Table.Th>Since</Table.Th>
                <Table.Th>Second factor</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {data.map((u) => {
                const self = u.email === me
                return (
                  <Table.Tr key={u.email}>
                    <Table.Td>
                      <Text size="sm" fw={500}>{u.displayName || u.email}{self && <Text span size={FS.micro} c="dimmed"> · you</Text>}</Text>
                      <Text size={FS.micro} c="dimmed">{u.email}</Text>
                    </Table.Td>
                    <Table.Td>
                      {u.roles.length === 0
                        ? <Text size={FS.meta} c="dimmed">None yet</Text>
                        : <Group gap={6}>{u.roles.map((r) => (
                            <Badge key={r.id} variant="light" color="slate" tt="none" fw={500}>{r.name} · {roleLabel(r.role as UserRole)}</Badge>
                          ))}</Group>}
                    </Table.Td>
                    <Table.Td>
                      {u.grantedBy === 'upgrade' || u.grantedBy === 'first account' ? (
                        <Text size="sm">
                          {u.grantedBy === 'upgrade' ? 'The upgrade' : 'First account'}
                          {u.fromRole && u.fromOrg && <Text span size={FS.micro} c="dimmed"> (was {roleLabel(u.fromRole as UserRole).toLowerCase()} of {u.fromOrg.name})</Text>}
                        </Text>
                      ) : (
                        <Text size="sm">{relTime(u.grantedAt)}{u.grantedBy && <Text span size={FS.micro} c="dimmed"> by {u.grantedBy}</Text>}</Text>
                      )}
                    </Table.Td>
                    <Table.Td>
                      {u.mfaEnrolled
                        ? <Badge size="sm" color="teal" variant="light">On</Badge>
                        : <Badge size="sm" color="rose" variant="light">None</Badge>}
                    </Table.Td>
                    <Table.Td ta="right">
                      <Tooltip label={last ? 'Global must always have one user' : self ? 'Ask another user to remove you' : 'Remove from Global'} withArrow>
                        <ActionIcon variant="subtle" color="rose" disabled={last || self} aria-label={`Remove ${u.email} from Global`}
                          onClick={() => setRemoving(u)}>
                          <IconTrash size={15} />
                        </ActionIcon>
                      </Tooltip>
                    </Table.Td>
                  </Table.Tr>
                )
              })}
            </Table.Tbody>
          </Table>
        )}
      </SectionCard>

      <Modal opened={adding} onClose={addModal.close} title="Add a user to Global" size="md">
        <Stack gap="sm">
          <Text size={FS.body} lh={1.5}>
            They will sign in here with this password and can manage Argus itself. They are in no
            organization until they join one from Organizations.
          </Text>
          <TextInput label="Email" placeholder="name@company.com" value={form.email} data-autofocus
            onChange={(e) => { const v = e.currentTarget.value; setForm((f) => ({ ...f, email: v })) }} />
          <TextInput label="Name" placeholder="Their name" value={form.displayName}
            onChange={(e) => { const v = e.currentTarget.value; setForm((f) => ({ ...f, displayName: v })) }} />
          <PasswordInput label="Password" description={`At least ${MIN_PASSWORD} characters. Pass it on to them yourself.`}
            value={form.password}
            onChange={(e) => { const v = e.currentTarget.value; setForm((f) => ({ ...f, password: v })) }} />
          <Group justify="flex-end">
            <Button variant="subtle" color="slate" onClick={addModal.close}>Cancel</Button>
            <Button loading={add.isPending} disabled={!ready} onClick={() => add.mutate()}>Add</Button>
          </Group>
        </Stack>
      </Modal>

      <Modal opened={removing !== null} onClose={() => setRemoving(null)} title="Remove from Global" size="md">
        {removing && (
          <Stack gap="sm">
            <Text size={FS.body} lh={1.5}>
              {removing.displayName || removing.email} is signed out and can no longer sign in.
            </Text>
            {removing.roles.length > 0 && (
              <Alert color="amber" variant="light" icon={<IconAlertTriangle size={16} />}>
                <Text size={FS.meta} lh={1.5}>
                  Their sign-in lives in Global, so they also lose {removing.roles.map((r) => r.name).join(' and ')}.
                  Those organizations keep their history of them.
                </Text>
              </Alert>
            )}
            <Group justify="flex-end">
              <Button variant="subtle" color="slate" onClick={() => setRemoving(null)}>Cancel</Button>
              <Button color="rose" loading={remove.isPending} onClick={() => remove.mutate(removing.email)}>Remove</Button>
            </Group>
          </Stack>
        )}
      </Modal>
    </>
  )
}
