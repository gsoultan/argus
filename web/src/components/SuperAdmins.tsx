import { useState } from 'react'
import {
  ActionIcon, Alert, Badge, Button, Group, Modal, Skeleton, Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { IconAlertTriangle, IconPlus, IconTrash, IconUsers } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { relTime } from '~/components/primitives'
import { notifyError, notifyOk } from '~/lib/notify'
import { addSuperAdmin, removeSuperAdmin, superAdmins, type SuperAdmin } from '~/lib/live'
import { FS } from '~/theme'

const key = ['platform', 'super-admins'] as const

/**
 * Global › Super admins: who may open Global. The upgrade that introduced
 * Global gave it to every owner and admin of the default organization, so
 * nobody lost updates or setup; this is where that list is reviewed.
 */
export function SuperAdmins({ me }: { me: string }) {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({ queryKey: key, queryFn: superAdmins })
  const [adding, addModal] = useDisclosure(false)
  const [removing, setRemoving] = useState<SuperAdmin | null>(null)
  const [email, setEmail] = useState('')

  const add = useMutation({
    mutationFn: (e: string) => addSuperAdmin(e),
    onSuccess: (s) => {
      void qc.invalidateQueries({ queryKey: key })
      notifyOk('User added', `${s.displayName || s.email} can open Global now.`)
      addModal.close()
      setEmail('')
    },
    onError: (err) => notifyError('Could not add them', err),
  })
  const remove = useMutation({
    mutationFn: (e: string) => removeSuperAdmin(e),
    onSuccess: (_, e) => {
      void qc.invalidateQueries({ queryKey: key })
      notifyOk('User removed', `${e} can no longer open Global. Their roles in organizations are unchanged.`)
      setRemoving(null)
    },
    onError: (err) => notifyError('Could not remove them', err),
  })

  const last = (data?.length ?? 0) <= 1

  return (
    <>
      <SectionCard
        title="Users"
        icon={IconUsers}
        iconColor="teal"
        description="The people who manage the Argus platform: updates, backups, setup, the Argus-wide settings and the organizations. Being one gives no access to any organization's servers, databases or people; that comes from a role in the organization."
        action={<Button size="xs" leftSection={<IconPlus size={14} />} onClick={addModal.open}>Add user</Button>}
        flush
      >
        {error ? (
          <Alert color="rose" variant="light" icon={<IconAlertTriangle size={16} />} m="md">
            <Text size="xs">{error instanceof Error ? error.message : 'Could not list super admins.'}</Text>
          </Alert>
        ) : isPending ? (
          <Skeleton h={120} m="md" />
        ) : (
          <Table verticalSpacing="xs" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Person</Table.Th>
                <Table.Th>Also in organizations</Table.Th>
                <Table.Th>Since</Table.Th>
                <Table.Th>Second factor</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {data.map((s) => (
                <Table.Tr key={s.email}>
                  <Table.Td>
                    <Text size="sm" fw={500}>{s.displayName || s.email}{s.email === me && <Text span size={FS.micro} c="dimmed"> · you</Text>}</Text>
                    <Text size={FS.micro} c="dimmed">{s.email}</Text>
                  </Table.Td>
                  <Table.Td>
                    {s.roles.length === 0
                      ? <Text size={FS.meta} c="dimmed">None</Text>
                      : <Group gap={6}>{s.roles.map((r) => (
                          <Badge key={r.org} variant="light" color="slate" tt="none" fw={500}>{r.org} · {r.role}</Badge>
                        ))}</Group>}
                  </Table.Td>
                  <Table.Td>
                    {s.grantedBy ? (
                      <Text size="sm">{relTime(s.grantedAt)} <Text span size={FS.micro} c="dimmed">by {s.grantedBy}</Text></Text>
                    ) : (
                      <Text size="sm">Given at the upgrade{s.fromRole && <Text span size={FS.micro} c="dimmed"> (was {s.fromRole} of {s.home.name})</Text>}</Text>
                    )}
                  </Table.Td>
                  <Table.Td>
                    {s.mfaEnrolled
                      ? <Badge size="sm" color="teal" variant="light">On</Badge>
                      : <Badge size="sm" color="rose" variant="light">None</Badge>}
                  </Table.Td>
                  <Table.Td ta="right">
                    <Tooltip label={last ? 'Global must always have one user' : 'Remove from Global'} withArrow>
                      <ActionIcon variant="subtle" color="rose" disabled={last} aria-label={`Remove ${s.email} from Global`}
                        onClick={() => setRemoving(s)}>
                        <IconTrash size={15} />
                      </ActionIcon>
                    </Tooltip>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </SectionCard>

      <Modal opened={adding} onClose={addModal.close} title="Add a user to Global" size="md">
        <Stack gap="sm">
          <Text size={FS.body} lh={1.5}>
            They can open Global from any organization they belong to: Argus updates, backups,
            setup, the Argus-wide settings and the list of organizations.
          </Text>
          <TextInput label="Email" placeholder="name@company.com" value={email}
            onChange={(e) => setEmail(e.currentTarget.value)} data-autofocus />
          <Text size={FS.micro} c="dimmed">They need an account in at least one organization already.</Text>
          <Group justify="flex-end">
            <Button variant="subtle" color="slate" onClick={addModal.close}>Cancel</Button>
            <Button loading={add.isPending} disabled={!email.trim()} onClick={() => add.mutate(email.trim())}>Add</Button>
          </Group>
        </Stack>
      </Modal>

      <Modal opened={removing !== null} onClose={() => setRemoving(null)} title="Remove from Global" size="md">
        {removing && (
          <Stack gap="sm">
            <Text size={FS.body} lh={1.5}>
              {removing.displayName || removing.email} will no longer be able to open Global. Their
              roles in organizations stay as they are.
            </Text>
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
