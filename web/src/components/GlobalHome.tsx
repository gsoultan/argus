import { lazy, Suspense } from 'react'
import { Badge, Box, Button, Card, Group, SimpleGrid, Skeleton, Stack, Table, Text, ThemeIcon } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import {
  IconActivityHeartbeat, IconBuilding, IconCircleCheck, IconDatabaseExport, IconLifebuoy, IconRefresh,
} from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { relTime } from '~/components/primitives'
import { isStatus, Label } from '~/components/home/parts'
import { controlStatusQuery, controlUpdateKey } from '~/lib/queries'
import { controlUpdate, organizations } from '~/lib/live'
import { controlBackups, controlBackupsKey } from '~/lib/controlBackups'
import { useReadinessNeeds } from '~/components/ControlReadiness'
import { FS, SP } from '~/theme'

const ControlCard = lazy(() => import('~/components/home/ControlCard'))

/**
 * Global › Home: Argus itself at a glance, for super admins. What needs
 * them, argus-control's own resources, and the organizations on it. It
 * holds nothing from inside an organization: no servers, sessions or people.
 */
export function GlobalHome({ onOpen }: { onOpen: (section: string) => void }) {
  const { data: status } = useQuery(controlStatusQuery())
  const { data: update } = useQuery({ queryKey: controlUpdateKey, queryFn: controlUpdate, retry: false })
  const { data: backups } = useQuery({ queryKey: controlBackupsKey, queryFn: controlBackups, retry: false })
  const { data: orgs } = useQuery({ queryKey: ['platform', 'organizations'], queryFn: organizations })
  const readiness = useReadinessNeeds(true)

  const st = isStatus(status) ? status : undefined
  const problems = st?.problems ?? []
  const needs: { key: string; icon: typeof IconRefresh; color: string; title: string; detail: string; section: string; go: string }[] = []
  if (problems.length > 0) {
    needs.push({
      key: 'status', icon: IconActivityHeartbeat, color: problems.some((p) => p.severity === 'critical') ? 'rose' : 'amber',
      title: problems.length === 1 ? `argus-control: ${problems[0]!.title}` : `argus-control has ${problems.length} problems`,
      detail: problems.map((p) => p.title).slice(0, 2).join(' · '), section: 'status', go: 'Status ›',
    })
  }
  if (update?.newer && update.newest) {
    needs.push({
      key: 'update', icon: IconRefresh, color: 'azure', title: `Argus ${update.newest.version} is ready`,
      detail: `Running ${update.running}`, section: 'control-updates', go: 'Update ›',
    })
  }
  if (backups && (backups.late || backups.last?.ok === false)) {
    needs.push({
      key: 'backup', icon: IconDatabaseExport, color: 'rose',
      title: backups.last?.ok === false ? 'The last backup failed' : 'A backup is late',
      detail: backups.last?.error ?? (backups.last ? `Last ran ${relTime(backups.last.startedAt)}` : 'None has run yet'),
      section: 'control-backups', go: 'Backups ›',
    })
  }
  if (readiness > 0) {
    needs.push({
      key: 'readiness', icon: IconLifebuoy, color: 'amber',
      title: `${readiness} thing${readiness === 1 ? '' : 's'} to set up in case Argus goes down`,
      detail: 'So people can still reach servers while argus-control is down', section: 'control-readiness', go: 'Set up ›',
    })
  }

  return (
    <Stack gap="lg" data-testid="global-home">
      {needs.length === 0 ? (
        <Group gap={SP.cozy}>
          <IconCircleCheck size={18} color="var(--mantine-color-teal-6)" />
          <Text size={FS.body} c="dimmed">Nothing about Argus itself is waiting on you.</Text>
        </Group>
      ) : (
        <Box>
          <Label>Needs you</Label>
          <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
            {needs.map((n) => (
              <Card key={n.key} padding="md">
                <Group gap="sm" wrap="nowrap" align="flex-start">
                  <ThemeIcon variant="light" color={n.color} size={34} radius="md"><n.icon size={18} /></ThemeIcon>
                  <Box style={{ flex: 1, minWidth: 0 }}>
                    <Text fw={600} size="sm" lh={1.35}>{n.title}</Text>
                    <Text size={FS.meta} c="dimmed" mt={SP.hair} lh={1.4} lineClamp={2}>{n.detail}</Text>
                  </Box>
                  <Button variant="subtle" size="compact-sm" onClick={() => onOpen(n.section)}>{n.go}</Button>
                </Group>
              </Card>
            ))}
          </SimpleGrid>
        </Box>
      )}

      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="md">
        <Box>
          <Label>argus-control's resources</Label>
          <Suspense fallback={<Skeleton h={300} radius="md" />}><ControlCard /></Suspense>
        </Box>
        <Box>
          <Label>Organizations</Label>
          <SectionCard
            title={`${orgs?.length ?? '…'} organizations`}
            icon={IconBuilding}
            iconColor="violet"
            description="Each keeps its own servers, people, teams, recordings and audit. Global sees only these counts."
            action={<Button variant="subtle" size="compact-sm" onClick={() => onOpen('organizations')}>Manage ›</Button>}
            flush
          >
            {!orgs ? <Skeleton h={120} m="md" /> : (
              <Table verticalSpacing="xs">
                <Table.Thead>
                  <Table.Tr><Table.Th>Organization</Table.Th><Table.Th ta="right">Servers</Table.Th><Table.Th ta="right">People</Table.Th></Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {orgs.map((o) => (
                    <Table.Tr key={o.id}>
                      <Table.Td>
                        <Group gap={SP.snug}>
                          <Text size="sm" fw={500}>{o.name}</Text>
                          {o.disabledAt && <Badge size="xs" color="slate" variant="light">Disabled</Badge>}
                        </Group>
                      </Table.Td>
                      <Table.Td ta="right"><Text size="sm">{o.counts?.servers ?? '—'}</Text></Table.Td>
                      <Table.Td ta="right"><Text size="sm">{o.counts?.people ?? '—'}</Text></Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            )}
          </SectionCard>
        </Box>
      </SimpleGrid>
    </Stack>
  )
}
