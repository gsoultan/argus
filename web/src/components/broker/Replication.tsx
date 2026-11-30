import { Badge, Box, Card, Group, SegmentedControl, SimpleGrid, Stack, Table, Text } from '@mantine/core'
import { IconCircleCheck } from '@tabler/icons-react'
import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  leadersLopsided, replication, type RepNode, type RepQueue, type Risk,
} from '~/lib/rabbitReplication'
import { FS } from '~/theme'
import { useBroker } from './BrokerWorkspace'
import { TypeTag } from './Queues'

/*
Where each queue of the vhost keeps its copies: the cluster's nodes with the
leaders and members each holds, and every queue with what it can lose. Read
when the tab opens and every fifteen seconds while it is visible; browsing,
so nothing is recorded.
*/

const POLL_MS = 15_000

const RISK: Record<Risk, { color: string; label: string }> = {
  lost: { color: 'rose', label: 'Stopped' },
  degraded: { color: 'amber', label: 'Short a member' },
  under: { color: 'amber', label: 'Too few copies' },
  single: { color: 'sky', label: 'One node' },
  ok: { color: 'teal', label: 'Replicated' },
}

export function Replication() {
  const { ask, openQueue } = useBroker()
  const [data, setData] = useState<{ nodes: RepNode[] | null; queues: RepQueue[]; total: number } | null>(null)
  const [err, setErr] = useState<string | null>(null)
  const [show, setShow] = useState<'attention' | 'all'>('attention')

  const load = useCallback(async () => {
    const a = await ask({ op: 'replication' })
    if (a.type !== 'result') { setErr(a.error ?? 'could not read replication'); return }
    const d = (a.data ?? {}) as { nodes?: RepNode[] | null; queues?: RepQueue[] | null; total?: number }
    setErr(null)
    const queues = Array.isArray(d.queues) ? d.queues : []
    setData({ nodes: Array.isArray(d.nodes) ? d.nodes : null, queues, total: d.total ?? queues.length })
  }, [ask])

  useEffect(() => {
    void load()
    const t = window.setInterval(() => { if (document.visibilityState === 'visible') void load() }, POLL_MS)
    return () => window.clearInterval(t)
  }, [load])

  const r = useMemo(() => (data ? replication(data.nodes, data.queues) : null), [data])
  if (err) return <Text size={FS.meta} c="rose">{err}</Text>
  if (!r || !data) return <Text size={FS.meta} c="dimmed">Reading where the queues keep their copies…</Text>

  const attention = r.rows.filter((x) => x.risk !== 'ok')
  const rows = show === 'attention' ? attention : r.rows
  const lopsided = leadersLopsided(r.nodes)
  return (
    <Stack gap="md" data-testid="broker-replication">
      <SimpleGrid cols={{ base: 1, sm: 2, lg: Math.min(4, Math.max(1, r.nodes.length)) }} spacing="sm">
        {r.nodes.map((n) => (
          <Card key={n.name} withBorder radius="md" padding="sm">
            <Group gap="xs" wrap="nowrap">
              <Text fw={600} size={FS.meta} ff="monospace" style={{ wordBreak: 'break-all' }}>{n.name}</Text>
              <Badge ml="auto" variant="light" radius="sm" color={!n.running ? 'rose' : n.partitions.length ? 'amber' : 'teal'}>
                {!n.running ? 'Down' : n.partitions.length ? 'Partitioned' : 'Running'}
              </Badge>
            </Group>
            <Text size={FS.micro} c="dimmed" mt={4}>
              Leads {n.leaders} · member of {n.members} · {n.classic} classic {n.classic === 1 ? 'queue' : 'queues'} only here
            </Text>
            {n.partitions.length > 0 && (
              <Text size={FS.micro} c="amber" mt={4}>Cannot reach {n.partitions.join(', ')}</Text>
            )}
          </Card>
        ))}
      </SimpleGrid>
      {!r.known && (
        <Text size={FS.micro} c="dimmed">
          The nodes are the ones the queues name: whether each is running needs RabbitMQ's monitoring tag, which the Admin level has.
        </Text>
      )}
      {r.partitioned && (
        <Text size={FS.meta} c="amber">
          A node cannot reach another: the cluster is partitioned, and queues on the minority side stop until the network is back.
        </Text>
      )}
      {lopsided && (
        <Text size={FS.meta} c="dimmed">
          {lopsided.name} leads {lopsided.leaders} of the quorum queues, far more than its share, so it carries most of the writes.
          rabbitmq-queues rebalance quorum spreads the leaders out.
        </Text>
      )}

      <Card withBorder radius="md" padding={0}>
        <Group px="md" py="sm" gap="xs" wrap="wrap">
          <Text fw={600} size={FS.body}>Queues</Text>
          {(['lost', 'degraded', 'under', 'single'] as Risk[]).filter((k) => r.counts[k] > 0).map((k) => (
            <Badge key={k} size="sm" variant="light" color={RISK[k].color}>{r.counts[k]} {RISK[k].label.toLowerCase()}</Badge>
          ))}
          <SegmentedControl size="xs" ml="auto" value={show} onChange={(v) => setShow(v as 'attention' | 'all')}
            data={[{ value: 'attention', label: `Needs attention (${attention.length})` }, { value: 'all', label: `All (${r.rows.length})` }]} />
        </Group>
        {data.total > data.queues.length && (
          <Text px="md" pb="xs" size={FS.micro} c="dimmed">Showing the first {data.queues.length} of {data.total} queues.</Text>
        )}
        {rows.length === 0 ? (
          <Group px="md" pb="md" gap="xs">
            <IconCircleCheck size={16} color="var(--mantine-color-teal-6)" />
            <Text size={FS.meta} c="dimmed">
              {r.rows.length === 0 ? 'No queues in this vhost.' : 'Every queue has its copies on enough nodes, all of them online.'}
            </Text>
          </Group>
        ) : (
          <Table.ScrollContainer minWidth={560}>
            <Table verticalSpacing={6} fz="sm" highlightOnHover aria-label="Queue replication">
              <Table.Thead>
                <Table.Tr><Table.Th>Queue</Table.Th><Table.Th>Leader</Table.Th><Table.Th>Copies</Table.Th><Table.Th>State</Table.Th></Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {rows.map((x) => (
                  <Table.Tr key={x.name} style={{ cursor: 'pointer' }} onClick={() => openQueue(x.name)}>
                    <Table.Td><Text span ff="monospace" size={FS.meta}>{x.name}</Text> <TypeTag type={x.type} /></Table.Td>
                    <Table.Td><Text span ff="monospace" size={FS.micro}>{x.leader || '—'}</Text></Table.Td>
                    <Table.Td style={{ fontVariantNumeric: 'tabular-nums' }}>
                      {x.replicated ? `${x.online.length} of ${x.members.length} online` : 'one node'}
                    </Table.Td>
                    <Table.Td>
                      <Badge size="sm" variant="light" radius="sm" color={RISK[x.risk].color}>{RISK[x.risk].label}</Badge>
                      <Box mt={2}><Text size={FS.micro} c="dimmed">{x.why}</Text></Box>
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        )}
      </Card>
    </Stack>
  )
}
