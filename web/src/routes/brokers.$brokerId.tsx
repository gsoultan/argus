import { Alert, Box, Button, Group, Stack, Text } from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { useQuery } from '@tanstack/react-query'
import { createFileRoute, Link, Navigate, useNavigate } from '@tanstack/react-router'
import { IconInfoCircle } from '@tabler/icons-react'
import { useCallback } from 'react'
import { BrokerWorkspace, type BrokerTab } from '~/components/broker/BrokerWorkspace'
import { KafkaWorkspace, type KafkaTab } from '~/components/kafka/KafkaWorkspace'
import { NATS_TABS, NatsWorkspace, type NatsTab } from '~/components/nats/NatsWorkspace'
import { PageBody, PageHeader } from '~/components/page'
import { notifyError } from '~/lib/notify'
import { databaseTicket, isConfigured, postgresEndpoint } from '~/lib/live'
import { databaseQuery, meQuery } from '~/lib/queries'
import { levelName } from '~/lib/engines'
import { canSee } from '~/lib/roles'
import type { DBLevel } from '~/types/domain'
import { AskModal } from '~/components/DatabaseAskModal'
import { DatabaseSwitcher } from '~/components/DatabaseSwitcher'
import { FS, INK } from '~/theme'

/**
 * One RabbitMQ vhost's workspace, or one Kafka entry's. As for a database, nothing here decides
 * access: the ticket route does, and the agent checks the grant again. The
 * tab, queue, exchange and topic are in the address, so a link opens the same view.
 */
interface Search { tab?: BrokerTab | KafkaTab | NatsTab; queue?: string; exchange?: string; topic?: string; stream?: string; consumer?: string }
const TABS: (BrokerTab | KafkaTab | NatsTab)[] = ['overview', 'queues', 'routing', 'replication', 'connections', 'topics', 'groups', 'users', 'network', 'streams', 'consumers', 'subjects', 'kv']
const KAFKA_TABS: KafkaTab[] = ['overview', 'topics', 'groups', 'users', 'network']
const RABBIT_TABS: BrokerTab[] = ['overview', 'queues', 'routing', 'replication', 'connections', 'users', 'network']

export const Route = createFileRoute('/brokers/$brokerId')({
  component: BrokerPage,
  validateSearch: (s: Record<string, unknown>): Search => ({
    ...(typeof s.tab === 'string' && (TABS as string[]).includes(s.tab) ? { tab: s.tab as BrokerTab | KafkaTab | NatsTab } : {}),
    ...(typeof s.queue === 'string' ? { queue: s.queue } : {}),
    ...(typeof s.exchange === 'string' ? { exchange: s.exchange } : {}),
    ...(typeof s.topic === 'string' ? { topic: s.topic } : {}),
    ...(typeof s.stream === 'string' ? { stream: s.stream } : {}),
    ...(typeof s.consumer === 'string' ? { consumer: s.consumer } : {}),
  }),
  loader: ({ context, params }) =>
    Promise.all([
      context.queryClient.ensureQueryData(meQuery()).catch(() => undefined),
      isConfigured() ? context.queryClient.ensureQueryData(databaseQuery(params.brokerId)).catch(() => undefined) : undefined,
    ]),
})

function BrokerPage() {
  const { brokerId } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: me } = useQuery(meQuery())
  const { data, error } = useQuery(databaseQuery(brokerId))
  const [asking, ask] = useDisclosure(false)

  const getTicket = useCallback(async (level?: DBLevel) => {
    const t = await databaseTicket(brokerId, level)
    if ('error' in t) {
      notifyError('Could not open the broker', new Error(t.error))
      return null
    }
    return t
  }, [brokerId])

  const crumbs = [{ label: 'Brokers', to: '/brokers' }]
  if (!isConfigured()) {
    return (
      <Box><PageHeader title="Broker" crumbs={crumbs} />
        <PageBody><Alert icon={<IconInfoCircle size={16} />} color="amber" variant="light">No control plane is configured.</Alert></PageBody>
      </Box>
    )
  }
  if (error) {
    return (
      <Box><PageHeader title="Broker" crumbs={crumbs} />
        <PageBody><Alert color="rose" variant="light">{(error as Error).message}</Alert></PageBody>
      </Box>
    )
  }
  if (!data) return null
  const { database, access } = data
  const kafka = database.engine === 'kafka'
  const nats = database.engine === 'nats'
  if (database.engine !== 'rabbitmq' && !kafka && !nats) return <Navigate to="/databases/$dbId" params={{ dbId: brokerId }} replace />

  if (!access.level) {
    return (
      <Box>
        <PageHeader title={database.dbname} crumbs={crumbs} description={`${kafka ? 'Kafka topics' : nats ? 'NATS account' : 'RabbitMQ vhost'} on ${database.hostname} · ${database.label}`} />
        <PageBody>
          <Stack gap="md" maw={560}>
            <Alert color="azure" variant="light" icon={<IconInfoCircle size={16} />}>
              You can ask for <b>{access.approvable ? levelName(access.approvable, database.engine) : ''}</b> on {kafka ? 'these topics' : nats ? 'this account' : 'this vhost'}. An approver gets it straight away, and you can open it as soon as
              they say yes.
            </Alert>
            <Button onClick={ask.open} style={{ alignSelf: 'flex-start' }}>Ask for access</Button>
          </Stack>
          <AskModal what="broker" engine={data?.database.engine} dbId={brokerId} opened={asking} onClose={ask.close} top={access.approvable ?? 'read'} />
        </PageBody>
      </Box>
    )
  }

  if (nats) {
    const tab = (NATS_TABS as string[]).includes(search.tab ?? '') ? (search.tab as NatsTab) : 'overview'
    return (
      <>
        <BrokerBar brokerId={brokerId} label={`NATS · ${database.dbname}`} />
        <NatsWorkspace
          database={database}
          access={access}
          getTicket={getTicket}
          endpoint={postgresEndpoint}
          onAskForAccess={access.approvable ? ask.open : undefined}
          tab={tab}
          stream={search.stream}
          consumer={search.consumer}
          onNavigate={(s) => void navigate({ search: { tab: s.tab === 'overview' ? undefined : s.tab, stream: s.stream, consumer: s.consumer } })}
          settingsLink={canSee(me?.role, 'admin')}
        />
        {access.approvable && <AskModal what="broker" engine={data?.database.engine} dbId={brokerId} opened={asking} onClose={ask.close} top={access.approvable} />}
      </>
    )
  }

  if (kafka) {
    const tab = (KAFKA_TABS as string[]).includes(search.tab ?? '') ? (search.tab as KafkaTab) : 'overview'
    return (
      <>
        <BrokerBar brokerId={brokerId} label={`Kafka · ${database.dbname}`} />
        <KafkaWorkspace
          database={database}
          access={access}
          getTicket={getTicket}
          endpoint={postgresEndpoint}
          onAskForAccess={access.approvable ? ask.open : undefined}
          tab={tab}
          topic={search.topic}
          onNavigate={(s) => void navigate({ search: { tab: s.tab === 'overview' ? undefined : s.tab, topic: s.topic } })}
          settingsLink={canSee(me?.role, 'admin')}
        />
        {access.approvable && <AskModal what="broker" engine={data?.database.engine} dbId={brokerId} opened={asking} onClose={ask.close} top={access.approvable} />}
      </>
    )
  }

  return (
    <>
      <BrokerBar brokerId={brokerId} label={`RabbitMQ · ${database.dbname}`} />
      <BrokerWorkspace
        database={database}
        access={access}
        getTicket={getTicket}
        endpoint={postgresEndpoint}
        onAskForAccess={access.approvable ? ask.open : undefined}
        tab={(RABBIT_TABS as string[]).includes(search.tab ?? '') ? (search.tab as BrokerTab) : 'overview'}
        queue={search.queue}
        exchange={search.exchange}
        onNavigate={(s) => void navigate({ search: { tab: s.tab === 'overview' ? undefined : s.tab, queue: s.queue, exchange: s.exchange } })}
        settingsLink={canSee(me?.role, 'admin')}
      />
      {access.approvable && <AskModal what="broker" engine={data?.database.engine} dbId={brokerId} opened={asking} onClose={ask.close} top={access.approvable} />}
    </>
  )
}

/** The trail back to Brokers, and previous, next and a search over every broker. */
function BrokerBar({ brokerId, label }: { brokerId: string; label: string }) {
  return (
    <Group px="md" pl={{ base: 'md', lg: 'xl' }} py={6} gap="xs" wrap="nowrap" style={{ borderBottom: '1px solid var(--color-line)' }}>
      <Text size={FS.micro} c="dimmed" truncate>
        <Link to="/brokers" style={{ color: INK.brand }}>Brokers</Link> / {label}
      </Text>
      <Box ml="auto"><DatabaseSwitcher currentId={brokerId} brokers /></Box>
    </Group>
  )
}
