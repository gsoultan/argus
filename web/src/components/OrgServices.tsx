import { useState } from 'react'
import { Alert, Badge, Button, Group, Modal, Skeleton, Stack, Switch, Table, Text, Tooltip } from '@mantine/core'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { IconAlertTriangle, IconPuzzle } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { notifyError, notifyOk } from '~/lib/notify'
import {
  ControlPlaneError, SERVICE_NAMES, organizations, setOrganizationService,
  type Organization, type ServiceName, type ServiceUsage,
} from '~/lib/live'
import { FS } from '~/theme'

const orgsKey = ['platform', 'organizations'] as const

const SHORT: Record<ServiceName, string> = {
  databases: 'Databases',
  brokers: 'Brokers',
  cloud: 'Cloud',
  secrets: 'Secrets',
  websites: 'Websites',
  networks: 'Networks & VPN',
}

/** What a service holds there, in a few words: "14 databases". */
function held(u: ServiceUsage | undefined): string {
  if (!u || u.items.length === 0) return ''
  return u.items.map((i) => `${i.count} ${i.what}`).join(', ')
}

/**
 * Which services each organization has. Assets is always on; every other
 * service is switched here, one organization at a time. The numbers are what
 * each service holds there, so it is clear what a switch would affect: counts
 * only, never what is inside.
 */
export function OrgServices() {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({ queryKey: orgsKey, queryFn: organizations })
  const [blocked, setBlocked] = useState<{ org: Organization; service: ServiceName; why: string } | null>(null)

  const flip = useMutation({
    mutationFn: ({ org, service, on }: { org: Organization; service: ServiceName; on: boolean }) =>
      setOrganizationService(org.id, service, on),
    onSuccess: (_, { org, service, on }) => {
      void qc.invalidateQueries({ queryKey: orgsKey })
      void qc.invalidateQueries({ queryKey: ['services'] })
      notifyOk(`${SHORT[service]} ${on ? 'switched on' : 'switched off'} for ${org.name}`,
        on ? 'It shows in their sidebar from their next page load.' : 'Nothing was deleted; it is recorded in their audit log and Global’s.')
    },
    onError: (err, { org, service }) => {
      // Still in use: the control plane says what is left, in its own words.
      if (err instanceof ControlPlaneError && err.status === 409) {
        setBlocked({ org, service, why: err.message })
        return
      }
      notifyError('Could not switch the service', err)
    },
  })

  const rows = (data ?? []).filter((o) => !o.global)
  return (
    <>
      <SectionCard
        title="Services"
        icon={IconPuzzle}
        iconColor="violet"
        description="Assets (servers, sessions, people, approvals and the audit log) is always on. Switch the other services on for each organization; a new organization starts with Assets alone. A service still in use cannot be switched off."
        flush
      >
        {error ? (
          <Alert color="rose" variant="light" icon={<IconAlertTriangle size={16} />} m="md">
            <Text size="xs">{error instanceof Error ? error.message : 'Could not list organizations.'}</Text>
          </Alert>
        ) : isPending ? (
          <Skeleton h={120} m="md" />
        ) : (
          <Table verticalSpacing="xs" highlightOnHover data-testid="org-services" aria-label="Services by organization">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Organization</Table.Th>
                {SERVICE_NAMES.map((s) => <Table.Th key={s}>{SHORT[s]}</Table.Th>)}
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.map((o) => (
                <Table.Tr key={o.id} style={o.disabledAt ? { opacity: 0.6 } : undefined}>
                  <Table.Td>
                    <Stack gap={2}>
                      <Text size={FS.body} fw={600}>{o.name}</Text>
                      {o.services?.upgradeProblem && (
                        <Tooltip label={o.services.upgradeProblem.detail} multiline w={320}>
                          <Badge size="xs" variant="light" color="amber" tt="none">
                            Upgrade could not check; every service left on
                          </Badge>
                        </Tooltip>
                      )}
                    </Stack>
                  </Table.Td>
                  {SERVICE_NAMES.map((s) => {
                    const st = o.services?.services.find((x) => x.service === s)
                    const u = o.services?.usage?.[s]
                    return (
                      <Table.Td key={s}>
                        <Group gap={8} wrap="nowrap">
                          <Switch
                            size="sm"
                            checked={st?.on === true}
                            disabled={!o.services || flip.isPending}
                            aria-label={`${SHORT[s]} for ${o.name}`}
                            onChange={(e) => flip.mutate({ org: o, service: s, on: e.currentTarget.checked })}
                          />
                          <Text size={FS.meta} c="dimmed">{held(u)}</Text>
                        </Group>
                      </Table.Td>
                    )
                  })}
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </SectionCard>

      <Modal opened={blocked !== null} onClose={() => setBlocked(null)}
        title={blocked ? `${SHORT[blocked.service]} is still in use in ${blocked.org.name}` : ''} centered>
        {blocked && (
          <Stack gap="sm">
            <Text size="sm">
              It can be switched off once these are gone. Only {blocked.org.name}’s own administrators can remove them;
              the platform cannot see inside.
            </Text>
            <Text size="sm" fw={500}>{blocked.why}</Text>
            <Text size={FS.meta} c="dimmed">Switching off never deletes anything; its history stays in their audit log.</Text>
            <Group justify="flex-end"><Button variant="default" onClick={() => setBlocked(null)}>Close</Button></Group>
          </Stack>
        )}
      </Modal>
    </>
  )
}
