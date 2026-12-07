import { Alert, Code, Stack, Text } from '@mantine/core'
import { IconInfoCircle } from '@tabler/icons-react'
import { FS } from '~/theme'

/*
Redis has no partitioning to manage from a session, and this panel says so
rather than leaving the person to look for it. It names what does the work
instead: Redis Cluster's hash slots, set up for the whole server by whoever
runs it, and keys split by period with an expiry, which the person can do
from the command line.
*/

export function RedisPartitions({ server }: { server?: string }) {
  const name = server === 'valkey' ? 'Valkey' : 'Redis'
  return (
    <Stack gap="md" p="md" maw={760}>
      <Text fw={600} size={FS.body}>Partitions</Text>
      <Alert variant="light" color="sky" icon={<IconInfoCircle size={18} />} title={`${name} has no partitions to manage`}>
        <Text size={FS.meta}>
          A key or a database cannot be partitioned in {name}. {name} Cluster spreads keys over 16,384 hash slots across its nodes, but that is set up
          for the whole server by whoever runs it, not per database, and a session here cannot change it.
        </Text>
      </Alert>
      <Stack gap={4}>
        <Text fw={600} size={FS.meta}>What does the same work</Text>
        <Text size={FS.meta}>
          Split a growing key by period, and give each period an expiry, so old periods go whole instead of being trimmed entry by entry:
        </Text>
        <Code block>{'XADD events:2026-12 * kind signup\nEXPIRE events:2026-12 7776000 NX'}</Code>
        <Text size={FS.meta}>
          On a cluster, keys that must be read or changed together need the same hash tag, the part in braces, so they land in one slot:
        </Text>
        <Code block>{'HSET {user:42}:profile name Ada\nSADD {user:42}:roles admin'}</Code>
      </Stack>
    </Stack>
  )
}
