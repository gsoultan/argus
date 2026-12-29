import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { AskReplica, ChangeNode, RecoverData, StreamingReplicas } from '~/components/DatabaseStreamingReplicas'
import { renderWithProviders } from '~/test/render'
import { canRecover, endpointStatus, purposeLabel, replicaHealth, standbyHealth, replicaNameFor, replicaRefusal, replicaStage, serverAddresses, targetRefusal, validReplicaName } from '~/lib/managedReplicas'
import type { Asset, Database, DatabaseReplica, ReadEndpoint, ReadEndpointChoice } from '~/types/domain'

/**
 * Streaming replicas on servers Argus manages, on the database's Replication
 * panel: what the form refuses before asking, what it sends, and how a run's
 * progress reads. The control plane decides; these cover what the page promises.
 */

const live = vi.hoisted(() => ({
  databaseReplicas: vi.fn(),
  askReplica: vi.fn(),
  readEndpoint: vi.fn(),
  setReadEndpoint: vi.fn(),
  removeReadEndpoint: vi.fn(),
  assets: vi.fn(),
  me: vi.fn(),
  changeReplica: vi.fn(),
  standbyReplay: vi.fn(),
  pauseStandby: vi.fn(),
  // The cluster panel's reads, through clusterApi.
  get: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...live,
}))

// The Standby & failover tab's own calls, kept out of live.ts.
vi.mock('~/lib/standbyApi', () => ({
  changeReplica: live.changeReplica,
  standbyReplay: live.standbyReplay,
  pauseStandby: live.pauseStandby,
}))

vi.mock('~/lib/api', async (orig) => {
  const m = await orig<typeof import('~/lib/api')>()
  return { ...m, api: { ...m.api, assets: live.assets, me: live.me } }
})

vi.mock('~/components/links', () => ({
  ButtonLink: ({ children }: { children: ReactNode }) => <a>{children}</a>,
}))

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'orders-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'orders', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const asset = (id: string, hostname: string, address: string, over: Partial<Asset> = {}): Asset => ({
  id, hostname, address, port: 22, os: 'linux', tags: [], groupId: 'g', kind: 'server', tunnelConnected: true,
  addresses: [{ address, family: 'ipv4' }], ...over,
} as Asset)

const replica = (over: Partial<DatabaseReplica> = {}): DatabaseReplica => ({
  id: 'r1', databaseId: 'db1', dbname: 'orders', primaryHostname: 'orders-db-01', assetId: 'a2', hostname: 'orders-db-02',
  name: 'orders_db_02', replicaAddress: '10.0.2.15', primaryAddress: '10.0.1.10', requestedBy: 'ann@example.com', reason: 'reports',
  state: 'running', stage: 'copying', detail: '120 GiB of 210 GiB', error: '', createdAt: '2026-11-17T08:00:00Z', ...over,
})

const endpoint = (over: Partial<ReadEndpoint> = {}): ReadEndpoint => ({
  databaseId: 'db1', accountId: 'acc1', accountName: 'payments-prod', region: 'ap-southeast-3', targetGroup: 'arn:tg/pg-read',
  targetName: 'pg-read', includePrimary: true, primaryInstance: 'i-p', note: '', setBy: 'ann@example.com',
  setAt: '2026-11-17T08:00:00Z', health: { 'i-p': 'healthy', 'i-2': 'healthy' }, ...over,
})

const choice = (over: Partial<ReadEndpointChoice> = {}): ReadEndpointChoice => ({
  accountId: 'acc1', accountName: 'payments-prod', region: 'ap-southeast-3', targetGroup: 'arn:tg/pg-read', name: 'pg-read',
  balancer: 'pg', ...over,
})

beforeEach(() => {
  live.readEndpoint.mockResolvedValue({ endpoint: null, choices: [] })
  live.me.mockResolvedValue({ email: 'ann@example.com', role: 'admin' })
  live.get.mockResolvedValue({ cluster: null, candidate: { eligible: false, replicas: [] } })
})

afterEach(() => vi.clearAllMocks())

describe('streaming replica words', () => {
  it('names a replica from its server', () => {
    expect(replicaNameFor('orders-db-02.internal')).toBe('orders_db_02')
    expect(replicaNameFor('02-db')).toBe('r_02_db')
    expect(validReplicaName('orders_db_02')).toBe(true)
    expect(validReplicaName('Orders')).toBe(false)
    expect(validReplicaName('a'.repeat(41))).toBe(false)
  })

  it('refuses a Postgres behind another server’s PgBouncer, and other engines', () => {
    expect(replicaRefusal(db)).toBeNull()
    expect(replicaRefusal({ ...db, host: '/var/run/postgresql' })).toBeNull()
    expect(replicaRefusal({ ...db, host: '10.0.3.4' })).toMatch(/PgBouncer/)
    expect(replicaRefusal({ ...db, engine: 'mysql' as Database['engine'] })).toMatch(/Postgres/)
    // The same word as the server's badge: offline when its agent went
    // silent, reconnecting when it checks in with its tunnel down.
    expect(replicaRefusal({ ...db, tunnelConnected: false })).toMatch(/is offline/)
    expect(replicaRefusal({ ...db, tunnelConnected: false, agentState: 'healthy' })).toMatch(/is reconnecting/)
  })

  it('says which servers cannot take a replica', () => {
    const busy = [replica({ assetId: 'a3', state: 'done' }), replica({ assetId: 'a4', state: 'failed' })]
    expect(targetRefusal(asset('a1', 'p', '10.0.0.1'), db, busy)).toMatch(/primary/)
    expect(targetRefusal(asset('a2', 'x', '10.0.0.2', { tunnelConnected: false }), db, busy)).toMatch(/agent offline/)
    expect(targetRefusal(asset('a2', 'x', '10.0.0.2', { tunnelConnected: false, agentState: 'healthy' }), db, busy)).toMatch(/agent reconnecting/)
    expect(targetRefusal(asset('a3', 'x', '10.0.0.3'), db, busy)).toMatch(/already/)
    expect(targetRefusal(asset('a4', 'x', '10.0.0.4'), db, busy)).toBeNull()
  })

  it('lists a server’s addresses IPv4 first, without loopback', () => {
    expect(serverAddresses(asset('a', 'x', 'x.internal', {
      addresses: [{ address: 'fd00::5', family: 'ipv6' }, { address: '127.0.0.1', family: 'ipv4' }, { address: '10.0.2.15', family: 'ipv4' }],
    } as Partial<Asset>))).toEqual(['10.0.2.15', 'fd00::5'])
  })

  it('says how a finished replica is doing, from the lag watch', () => {
    const at = '2026-11-17T08:00:00Z'
    expect(replicaHealth({ state: 'done' })).toBeNull()
    expect(replicaHealth({ state: 'done', watchedAt: at, streaming: true, lagS: 0 })).toEqual({ words: 'Streaming, caught up', color: 'teal' })
    expect(replicaHealth({ state: 'done', watchedAt: at, streaming: true, lagS: 200 })).toEqual({ words: 'Streaming, 3 min behind', color: 'amber' })
    expect(replicaHealth({ state: 'done', watchedAt: at, streaming: false, lagS: -1 })?.words).toBe('Not streaming')
  })

  it('says where a finished replica stands in the read endpoint', () => {
    const ep = endpoint()
    expect(endpointStatus({ state: 'done', endpointInstance: 'i-2' }, null)).toBeNull()
    expect(endpointStatus({ state: 'running' }, ep)).toBeNull()
    expect(endpointStatus({ state: 'done', endpointInstance: 'i-2' }, ep)).toEqual({ words: 'In pg-read · healthy', color: 'teal' })
    expect(endpointStatus({ state: 'done', endpointInstance: 'i-3' }, { ...ep, health: { 'i-3': 'unhealthy' } })?.color).toBe('amber')
    expect(endpointStatus({ state: 'done', endpointNote: 'out while it is behind' }, ep)?.words).toBe('Out of pg-read while it is behind')
    expect(endpointStatus({ state: 'done', endpointNote: 'x is not matched to an instance in a connected account' }, ep))
      .toEqual({ words: 'Not in pg-read: x is not matched to an instance in a connected account', color: 'rose' })
  })

  it('puts a run’s stage in words', () => {
    expect(replicaStage({ state: 'pending', stage: '' })).toBe('Waiting for an approver')
    expect(replicaStage({ state: 'running', stage: 'copying' })).toBe('Copying with pg_basebackup')
    expect(replicaStage({ state: 'failed', stage: 'checking' })).toBe('Failed while checking both servers')
    expect(replicaStage({ state: 'done', stage: 'done' })).toBe('Streaming')
  })
})

describe('streaming replicas tab', () => {
  it('shows each replica with where its run is, and opens a finished one', async () => {
    live.databaseReplicas.mockResolvedValue([
      replica(),
      replica({ id: 'r2', hostname: 'orders-db-03', assetId: 'a3', state: 'done', stage: 'done', replicaDatabaseId: 'db9',
        detail: 'Postgres 16, streaming from orders-db-01', streaming: false, lagS: -1, retainedBytes: 3 * 2 ** 30, watchedAt: new Date().toISOString() }),
      replica({ id: 'r3', hostname: 'orders-db-04', assetId: 'a4', state: 'failed', stage: 'checking',
        error: 'orders-db-01 needs these first, and Argus never restarts a primary: wal_level' }),
    ])
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    await waitFor(() => expect(screen.getAllByTestId('streaming-replica')).toHaveLength(3))
    expect(screen.getByText('Copying with pg_basebackup · 120 GiB of 210 GiB')).toBeInTheDocument()
    expect(screen.getByText('Failed while checking both servers')).toBeInTheDocument()
    expect(screen.getByText(/never restarts a primary/)).toBeInTheDocument()
    expect(screen.getByText(/^Not streaming/)).toBeInTheDocument()
    expect(screen.getByText(/Its slot keeps 3.00 GB of WAL on orders-db-01/)).toBeInTheDocument()
    const rows = screen.getAllByTestId('streaming-replica')
    expect(within(rows[1]!).getByText('Open')).toBeInTheDocument()
    expect(within(rows[0]!).queryByText('Open')).toBeNull()
  })

  it('keeps the button off for a Postgres it cannot copy', async () => {
    live.databaseReplicas.mockResolvedValue([])
    renderWithProviders(<StreamingReplicas database={{ ...db, host: '10.0.3.4' }} narrow={false} />)
    expect(screen.getByRole('button', { name: 'Add a node' })).toBeDisabled()
    expect(screen.getByText(/another server’s PgBouncer/)).toBeInTheDocument()
  })
})

describe('read endpoint', () => {
  const done = (over: Partial<DatabaseReplica> = {}) => replica({ state: 'done', stage: 'done', detail: '', ...over })

  it('shows the endpoint, the primary and each replica in or out, and removes it', async () => {
    live.databaseReplicas.mockResolvedValue([
      done({ endpointInstance: 'i-2' }),
      done({ id: 'r2', hostname: 'orders-db-03', assetId: 'a3', endpointNote: 'out while it is behind' }),
    ])
    live.readEndpoint.mockResolvedValue({ endpoint: endpoint(), choices: [choice()] })
    live.removeReadEndpoint.mockResolvedValue(undefined)
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    const section = await screen.findByTestId('read-endpoint')
    await waitFor(() => expect(within(section).getByText(/orders-db-01 \(the primary\) is in · healthy/)).toBeInTheDocument())
    expect(within(section).getByText(/payments-prod ap-southeast-3, kept by Argus/)).toBeInTheDocument()
    await waitFor(() => expect(screen.getAllByTestId('replica-endpoint')).toHaveLength(2))
    const marks = screen.getAllByTestId('replica-endpoint').map((n) => n.textContent)
    expect(marks).toEqual(['In pg-read · healthy', 'Out of pg-read while it is behind'])
    fireEvent.click(await within(section).findByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(live.removeReadEndpoint).toHaveBeenCalledWith('db1'))
  })

  it('sets one from a target group that fits, leaving the primary out', async () => {
    live.databaseReplicas.mockResolvedValue([done()])
    live.readEndpoint.mockResolvedValue({ endpoint: null, choices: [choice(),
      choice({ targetGroup: 'arn:tg/pg-ip', name: 'pg-ip', problem: 'it sends to ip targets; Argus registers instances' })] })
    live.setReadEndpoint.mockResolvedValue(endpoint({ includePrimary: false, primaryInstance: '' }))
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    const open = await screen.findByRole('button', { name: 'Set a read endpoint' })
    await waitFor(() => expect(open).toBeEnabled())
    fireEvent.click(open)
    fireEvent.click(screen.getAllByLabelText('Target group')[0]!)
    const ip = await screen.findByRole('option', { name: /pg-ip/, hidden: true })
    expect(ip).toHaveAttribute('data-combobox-disabled')
    fireEvent.click(await screen.findByRole('option', { name: /^pg-read \(pg\)/, hidden: true }))
    fireEvent.click(screen.getByLabelText('Include orders-db-01, the primary'))
    fireEvent.click(screen.getByRole('button', { name: 'Set read endpoint' }))
    await waitFor(() => expect(live.setReadEndpoint).toHaveBeenCalledWith('db1', {
      accountId: 'acc1', region: 'ap-southeast-3', targetGroup: 'arn:tg/pg-read', includePrimary: false,
    }))
  })

  it('shows a setting that waits for a second person, and asks no other meanwhile', async () => {
    live.databaseReplicas.mockResolvedValue([done()])
    live.readEndpoint.mockResolvedValue({ endpoint: null, choices: [choice()], pending: {
      id: 'c1', state: 'awaiting_approval', resourceName: 'pg-read', environment: 'production', reason: 'hourly reports',
      summary: 'Make pg-read the read endpoint of orders on orders-db-01: Argus keeps its replicas that are not behind in it',
      requestedBy: 'ann@example.com', requestedAt: new Date().toISOString(),
    } })
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    const box = await screen.findByTestId('read-endpoint-pending')
    expect(within(box).getByText(/Waiting for approval: Make pg-read the read endpoint of orders/)).toBeInTheDocument()
    expect(within(box).getByText(/hourly reports/)).toBeInTheDocument()
    const open = screen.getByRole('button', { name: 'Set a read endpoint' })
    await waitFor(() => expect(open).toHaveAttribute('title', 'A change to it already waits for approval'))
    expect(open).toBeDisabled()
  })

  it('keeps setting it to admins', async () => {
    live.me.mockResolvedValue({ email: 'dev@example.com', role: 'developer' })
    live.databaseReplicas.mockResolvedValue([done()])
    live.readEndpoint.mockResolvedValue({ endpoint: null, choices: [choice()] })
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    const open = await screen.findByRole('button', { name: 'Set a read endpoint' })
    await waitFor(() => expect(open).toHaveAttribute('title', expect.stringMatching(/admin or owner/)))
    expect(open).toBeDisabled()
  })
})

describe('asking for a streaming replica', () => {
  it('fills the name and addresses from the server picked, and sends the ask', async () => {
    live.assets.mockResolvedValue([
      asset('a1', 'orders-db-01', '10.0.1.10'),
      asset('a2', 'orders-db-02', '10.0.2.15'),
      asset('a3', 'orders-db-03', '10.0.3.15', { tunnelConnected: false }),
    ])
    live.askReplica.mockResolvedValue(replica({ state: 'pending' }))
    const onClose = vi.fn()
    renderWithProviders(<AskReplica database={db} replicas={[]} onClose={onClose} />)
    const send = screen.getByRole('button', { name: 'Ask to add the node' })
    expect(send).toBeDisabled()
    const pick = screen.getAllByLabelText('Server for the new node')[0]!
    await waitFor(() => expect(live.assets).toHaveBeenCalled())
    fireEvent.click(pick)
    const two = await screen.findByRole('option', { name: 'orders-db-02', hidden: true })
    expect(screen.getByRole('option', { name: 'orders-db-03 · agent offline', hidden: true })).toHaveAttribute('data-combobox-disabled')
    fireEvent.click(two)
    await waitFor(() => expect(screen.getByDisplayValue('orders_db_02')).toBeInTheDocument())
    expect(screen.getByDisplayValue('10.0.2.15')).toBeInTheDocument()
    expect(screen.getByText('Role argus_repl_orders_db_02, slot argus_replica_orders_db_02')).toBeInTheDocument()
    expect(send).toBeDisabled()
    fireEvent.change(screen.getByLabelText('Why (approvers see this)'), { target: { value: 'reports read the whole table' } })
    await waitFor(() => expect(send).toBeEnabled())
    fireEvent.click(send)
    await waitFor(() => expect(live.askReplica).toHaveBeenCalled())
    expect(live.askReplica).toHaveBeenCalledWith('db1', {
      assetId: 'a2', name: 'orders_db_02', replicaAddress: '10.0.2.15', primaryAddress: undefined, reason: 'reports read the whole table',
      purpose: 'standby', applyDelayS: 0,
    })
    await waitFor(() => expect(onClose).toHaveBeenCalled())
  })

  const fill = async () => {
    live.assets.mockResolvedValue([asset('a1', 'orders-db-01', '10.0.1.10'), asset('a2', 'orders-db-02', '10.0.2.15')])
    live.askReplica.mockResolvedValue(replica({ state: 'pending' }))
    renderWithProviders(<AskReplica database={db} replicas={[]} onClose={vi.fn()} />)
    await waitFor(() => expect(live.assets).toHaveBeenCalled())
    fireEvent.click(screen.getAllByLabelText('Server for the new node')[0]!)
    fireEvent.click(await screen.findByRole('option', { name: 'orders-db-02', hidden: true }))
    fireEvent.change(screen.getByLabelText('Why (approvers see this)'), { target: { value: 'in case' } })
  }

  it('asks for a standby that applies changes an hour late, and says what that is for', async () => {
    await fill()
    fireEvent.click(screen.getAllByLabelText('Apply changes late')[0]!)
    fireEvent.click(await screen.findByRole('option', { name: '1 hour', hidden: true }))
    expect(screen.getByText(/reach this copy only 1 h later/)).toBeInTheDocument()
    expect(screen.getByText(/set to apply changes 1 h late/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Ask to add the node' }))
    await waitFor(() => expect(live.askReplica).toHaveBeenCalledWith('db1', expect.objectContaining({ purpose: 'standby', applyDelayS: 3600 })))
  })

  it('asks for a failover node with no delay, saying it makes the cluster when there is none', async () => {
    await fill()
    fireEvent.click(screen.getAllByLabelText('Apply changes late')[0]!)
    fireEvent.click(await screen.findByRole('option', { name: '4 hours', hidden: true }))
    fireEvent.click(screen.getByTestId('purpose-failover'))
    expect(screen.queryByTestId('standby-delay')).not.toBeInTheDocument()
    expect(await screen.findByText(/Makes a cluster of orders-db-01 and this node/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Ask to add the node' }))
    await waitFor(() => expect(live.askReplica).toHaveBeenCalledWith('db1', expect.objectContaining({ purpose: 'failover', applyDelayS: 0 })))
  })

  it('names the cluster a failover node joins', async () => {
    live.get.mockResolvedValue({ cluster: { members: [
      { role: 'primary', hostname: 'orders-db-01' }, { role: 'replica', hostname: 'orders-db-03' },
    ] } })
    await fill()
    fireEvent.click(screen.getByTestId('purpose-failover'))
    expect(await screen.findByText('Joins the cluster of orders-db-01 and orders-db-03. Argus may promote it if orders-db-01 is lost.')).toBeInTheDocument()
  })
})

describe('what a node is for', () => {
  const late = (over: Partial<DatabaseReplica> = {}) => replica({ state: 'done', stage: 'done', detail: '', replicaDatabaseId: 'db2',
    purpose: 'standby', applyDelayS: 3600, streaming: true, lagS: 3610, watchedAt: '2026-12-29T04:00:00Z', ...over })

  it('labels each node, and counts a standby’s delay as on purpose', () => {
    expect(purposeLabel({})).toBe('Standby')
    expect(purposeLabel({ purpose: 'standby', applyDelayS: 1800 })).toBe('Standby · 30 min late')
    expect(purposeLabel({ purpose: 'failover' })).toBe('Failover')
    expect(standbyHealth(late())).toEqual({ words: 'Streaming, 1 h 0 min behind on purpose', color: 'teal' })
    expect(standbyHealth(late({ lagS: 3600 + 600 }))).toEqual({ words: 'Streaming, 10 min behind beyond its delay', color: 'amber' })
    expect(standbyHealth(late({ pausedAt: '2026-12-29T04:00:00Z', lagS: 9000 }))?.words).toBe('Replay paused, 2 h 30 min behind')
    expect(standbyHealth(late({ streaming: false, lagS: -1 }))?.words).toBe('Not streaming')
    expect(canRecover(late())).toBe(true)
    expect(canRecover(late({ applyDelayS: 0 }))).toBe(false)
    expect(canRecover(late({ purpose: 'failover', applyDelayS: 0 }))).toBe(false)
  })

  it('shows the purpose on each row, and Recover data only on a delayed standby', async () => {
    live.databaseReplicas.mockResolvedValue([late(), late({ id: 'r2', hostname: 'orders-db-03', purpose: 'failover', applyDelayS: 0, lagS: 0 })])
    renderWithProviders(<StreamingReplicas database={db} narrow={false} />)
    const rows = await screen.findAllByTestId('streaming-replica')
    expect(within(rows[0]!).getByTestId('replica-purpose')).toHaveTextContent('Standby · 1 h late')
    expect(within(rows[0]!).getByText('Streaming, 1 h 0 min behind on purpose · as of', { exact: false })).toBeInTheDocument()
    expect(within(rows[0]!).getByRole('button', { name: 'Recover data' })).toBeInTheDocument()
    expect(within(rows[1]!).getByTestId('replica-purpose')).toHaveTextContent('Failover')
    expect(within(rows[1]!).queryByRole('button', { name: 'Recover data' })).not.toBeInTheDocument()
  })

  it('pauses a standby from Recover data, saying what it shows', async () => {
    const r = late()
    live.standbyReplay.mockResolvedValue({ replica: r, replay: { inRecovery: true, paused: false, applyDelayS: 3600, replayedAt: '2026-12-29T03:00:00Z' } })
    live.pauseStandby.mockResolvedValue({ replica: { ...r, pausedAt: '2026-12-29T04:01:00Z' }, replay: { inRecovery: true, paused: true, applyDelayS: 3600 } })
    renderWithProviders(<RecoverData database={db} replica={r} onClose={vi.fn()} />)
    expect(await screen.findByText('Applying changes 1 h late')).toBeInTheDocument()
    await waitFor(() => expect(screen.getByTestId('standby-now')).toHaveTextContent('It shows orders-db-01 as it was at'))
    live.standbyReplay.mockResolvedValue({ replica: r, replay: { inRecovery: true, paused: true, applyDelayS: 3600, replayedAt: '2026-12-29T03:00:00Z' } })
    fireEvent.click(screen.getByRole('button', { name: 'Pause now' }))
    await waitFor(() => expect(live.pauseStandby).toHaveBeenCalledWith('db1', 'r1', true))
    expect(await screen.findByRole('button', { name: 'Resume' })).toBeInTheDocument()
  })

  it('switches a delayed standby to failover, saying its delay comes off first', async () => {
    const r = late()
    live.changeReplica.mockResolvedValue({ ...r, purpose: 'failover', applyDelayS: 0 })
    const onClose = vi.fn()
    renderWithProviders(<ChangeNode database={db} replica={r} onClose={onClose} />)
    const save = screen.getByRole('button', { name: 'Save' })
    expect(save).toBeDisabled()
    fireEvent.click(screen.getByTestId('purpose-failover'))
    expect(screen.getByText(/delay come off first/)).toBeInTheDocument()
    fireEvent.click(save)
    await waitFor(() => expect(live.changeReplica).toHaveBeenCalledWith('db1', 'r1', { purpose: 'failover', applyDelayS: 0 }))
    await waitFor(() => expect(onClose).toHaveBeenCalled())
  })
})
