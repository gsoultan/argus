import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { ClusterPanel } from '~/components/DatabaseCluster'
import { renderWithProviders } from '~/test/render'
import { canStart, memberHealth, primaryDown, probeServer, switchRefusal, validWindow, type ClusterMember, type DatabaseCluster } from '~/lib/clusterApi'
import type { Database } from '~/types/domain'

/**
 * The Cluster panel: what each member is doing, which change each one
 * offers, and what goes to the control plane. The control plane decides
 * whether a change is safe; these cover what the page promises.
 */

const live = vi.hoisted(() => ({ get: vi.fn(), post: vi.fn(), send: vi.fn() }))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...live,
}))

vi.mock('~/components/links', () => ({
  ButtonLink: ({ children }: { children: ReactNode }) => <a>{children}</a>,
}))

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'orders-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'orders', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const member = (over: Partial<ClusterMember>): ClusterMember => ({
  databaseId: 'db1', assetId: 'a1', hostname: 'orders-db-01', port: 5432, dbname: 'orders', name: 'orders_db_01', address: '10.0.1.10',
  priority: 0, preferred: false, role: 'primary', connected: true, reachable: true, lagBytes: 0,
  probe: { running: true, inRecovery: false, lsn: 9000, receiving: false, streaming: 1 }, ...over,
})

const replica = (over: Partial<ClusterMember> = {}) => member({
  databaseId: 'db2', assetId: 'a2', hostname: 'orders-db-02', name: 'r1', address: '10.0.1.20', role: 'replica',
  probe: { running: true, inRecovery: true, lsn: 9000, receiving: true, streaming: 0 }, ...over,
})

const cluster = (over: Partial<DatabaseCluster> = {}): DatabaseCluster => ({
  id: 'c1', primaryDatabaseId: 'db1', autoFailover: false, failoverAfterS: 30, maxLagBytes: 16 << 20, autoFailback: false,
  failbackWindow: '', term: 3, primaryLsn: 9000, witnessReachable: true, state: 'healthy', reason: '', createdBy: 'ann@example.com',
  createdAt: '2026-11-29T00:00:00Z', members: [member({ preferred: true }), replica()],
  upgrade: { running: false },
  connect: 'postgresql://10.0.1.10:5432,10.0.1.20:5432/orders?target_session_attrs=read-write', ...over,
})

const panel = (level: 'dba' | 'read' = 'dba') => renderWithProviders(
  <ClusterPanel narrow={false} onBack={() => {}} level={level} levels={{}} self="ann" collect={vi.fn()} admin={vi.fn()} database={db} />,
)

afterEach(() => vi.clearAllMocks())

describe('cluster words', () => {
  it('says what a member is doing', () => {
    expect(memberHealth(member({})).words).toMatch(/taking writes · 1 streaming/)
    expect(memberHealth(replica({ lagBytes: 2048 }), (n) => `${n / 1024} KiB`).words).toBe('streaming · 2 KiB behind')
    expect(memberHealth(replica({ probe: { running: true, inRecovery: true, lsn: 1, receiving: false, streaming: 0 } })).color).toBe('amber')
    expect(memberHealth(member({ role: 'fenced' })).words).toMatch(/rejoin/)
    expect(memberHealth(member({ connected: false })).color).toBe('rose')
    expect(memberHealth(member({ probe: { running: false, inRecovery: false, lsn: 0, receiving: false, streaming: 0, fenced: true,
      fenceReason: 'the lease ran out' } })).words).toBe('fenced itself: the lease ran out')
  })

  // MySQL and MariaDB positions count transactions, not bytes, and each
  // engine's server is named as it is.
  it('speaks each engine', () => {
    expect(memberHealth(replica({ lagBytes: 3 }), (n) => `${n} B`, 'mysql').words).toBe('streaming · 3 transactions behind')
    expect(memberHealth(replica({ lagBytes: 1 }), (n) => `${n} B`, 'mysql').words).toBe('streaming · 1 transaction behind')
    expect(memberHealth(replica({ lagBytes: 512 }), (n) => `${n} B`, 'mssql').words).toBe('streaming · 512 B behind')
    expect(memberHealth(member({ probe: { running: false, inRecovery: false, lsn: 0, receiving: false, streaming: 0, engine: 'mariadb' } })).words)
      .toBe('MariaDB does not answer')
    expect(probeServer({ running: true, inRecovery: false, lsn: 0, receiving: true, streaming: 0, engine: 'mssql' })).toBe('SQL Server')
    expect(probeServer(undefined)).toBe('Postgres')
    expect(memberHealth(replica({ probe: { running: true, inRecovery: true, lsn: 1, receiving: false, streaming: 0, engine: 'mssql' } })).words)
      .toBe('not replicating')
  })

  it('knows when a switchover, a failover and a start are the way', () => {
    const c = cluster()
    expect(switchRefusal(c, c.members[1]!)).toBeUndefined()
    expect(switchRefusal(c, c.members[0]!)).toMatch(/Only a replica/)
    expect(switchRefusal(cluster({ busySince: '2026-11-29T00:00:00Z' }), c.members[1]!)).toMatch(/Another change/)
    const down = cluster({ members: [member({ probe: { running: false, inRecovery: false, lsn: 0, receiving: false, streaming: 0,
      fenced: true, fencedTerm: 3 } }), replica()] })
    expect(primaryDown(c)).toBe(false)
    expect(primaryDown(down)).toBe(true)
    expect(switchRefusal(down, down.members[1]!)).toMatch(/fail over instead/)
    expect(canStart(down)).toBe(true)
    // Fenced in an older term: something may have been promoted since.
    expect(canStart({ ...down, term: 4 })).toBe(false)
    expect(validWindow('02:00-04:30')).toBe(true)
    expect(validWindow('')).toBe(true)
    expect(validWindow('24:00-01:00')).toBe(false)
  })
})

describe('the Cluster panel', () => {
  it('offers to make a cluster when there are replicas', async () => {
    live.get.mockResolvedValue({ cluster: null, candidate: { eligible: true, replicas: [{ hostname: 'orders-db-02' }] } })
    live.post.mockResolvedValue({})
    panel()
    fireEvent.click(await screen.findByRole('button', { name: 'Make a cluster' }))
    await waitFor(() => expect(live.post).toHaveBeenCalledWith('/api/v1/databases/db1/cluster', {}))
  })

  it('says why not when there is nothing to make one of', async () => {
    live.get.mockResolvedValue({ cluster: null, candidate: { eligible: false, why: 'a cluster needs at least one streaming replica', replicas: [] } })
    panel()
    expect(await screen.findByText(/needs at least one streaming replica/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Make a cluster' })).not.toBeInTheDocument()
  })

  it('switches over to a streaming replica while the primary runs', async () => {
    live.get.mockResolvedValue({ cluster: cluster() })
    live.post.mockResolvedValue({})
    panel()
    const rows = await screen.findAllByTestId('cluster-member')
    expect(within(rows[0]!).getByText('primary')).toBeInTheDocument()
    expect(within(rows[0]!).getByText('preferred')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /Fail over to it/ })).not.toBeInTheDocument()
    fireEvent.click(within(rows[1]!).getByRole('button', { name: /Make primary/ }))
    await waitFor(() => expect(live.post).toHaveBeenCalledWith('/api/v1/databases/db1/cluster/switchover', { to: 'r1' }))
    expect(screen.getByTestId('cluster-connect')).toHaveTextContent('target_session_attrs=read-write')
  })

  it('fails over only after a second click that names the loss', async () => {
    live.get.mockResolvedValue({ cluster: cluster({ state: 'refused', reason: 'automatic failover is off',
      members: [member({ probe: { running: false, inRecovery: false, lsn: 0, receiving: false, streaming: 0 } }), replica({ lagBytes: 4096 })] }) })
    live.post.mockResolvedValue({})
    panel()
    expect(await screen.findByText('automatic failover is off')).toBeInTheDocument()
    fireEvent.click(await screen.findByRole('button', { name: 'Fail over to it' }))
    expect(live.post).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: /Confirm: lose up to 4/ }))
    await waitFor(() => expect(live.post).toHaveBeenCalledWith('/api/v1/databases/db1/cluster/failover', { to: 'r1', confirm: true }))
  })

  it('rejoins a fenced former primary, and saves settings', async () => {
    live.get.mockResolvedValue({ cluster: cluster({ primaryDatabaseId: 'db2', state: 'degraded',
      members: [replica({ role: 'primary', probe: { running: true, inRecovery: false, lsn: 9, receiving: false, streaming: 0 } }),
        member({ role: 'fenced', probe: { running: false, inRecovery: false, lsn: 0, receiving: false, streaming: 0, fenced: true, fencedTerm: 2 } })] }) })
    live.post.mockResolvedValue({})
    live.send.mockResolvedValue({})
    panel()
    fireEvent.click(await screen.findByRole('button', { name: 'Rejoin as a replica' }))
    await waitFor(() => expect(live.post).toHaveBeenCalledWith('/api/v1/databases/db1/cluster/rejoin', { member: 'orders_db_01' }))
    fireEvent.click(screen.getByLabelText('Fail over automatically when the primary is lost'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.send).toHaveBeenCalledWith('PUT', '/api/v1/databases/db1/cluster', expect.objectContaining({
      autoFailover: true, failoverAfterS: 30, maxLagBytes: 16 << 20 })))
  })

  it('shows what a rolling upgrade would do, and starts it on a second click', async () => {
    const plan = [
      { action: 'upgrade', member: 'r1', hostname: 'orders-db-02', packages: ['libpq5', 'postgresql-16'], state: 'waiting' },
      { action: 'switchover', member: 'r1', hostname: 'orders-db-02', state: 'waiting' },
      { action: 'upgrade', member: 'orders_db_01', hostname: 'orders-db-01', packages: ['postgresql-16'], state: 'waiting' },
      { action: 'switchback', member: 'orders_db_01', hostname: 'orders-db-01', state: 'waiting' },
    ]
    live.get.mockImplementation((p: string) => Promise.resolve(p.endsWith('/upgrade')
      ? { upgrade: { running: false }, plan } : { cluster: cluster() }))
    live.post.mockResolvedValue({})
    panel()
    const steps = await screen.findByTestId('cluster-upgrade-steps')
    expect(steps).toHaveTextContent('Install libpq5, postgresql-16 on orders-db-02')
    expect(steps).toHaveTextContent('Switch over to orders-db-02')
    expect(steps).toHaveTextContent('Switch back over to orders-db-01')
    fireEvent.click(screen.getByRole('button', { name: 'Upgrade the members' }))
    expect(live.post).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Confirm: start the upgrade' }))
    await waitFor(() => expect(live.post).toHaveBeenCalledWith('/api/v1/databases/db1/cluster/upgrade', {}))
  })

  it('says where an upgrade stopped, and why there is nothing to do', async () => {
    live.get.mockImplementation((p: string) => Promise.resolve(p.endsWith('/upgrade')
      ? { upgrade: { running: false, error: 'orders-db-02: the install ended failed', startedBy: 'ann@example.com',
        steps: [{ action: 'upgrade', member: 'r1', hostname: 'orders-db-02', packages: ['postgresql-16'], state: 'failed',
          detail: 'dpkg was interrupted' }] },
        why: "every member's Postgres packages are up to date" }
      : { cluster: cluster() }))
    panel()
    expect(await screen.findByText('orders-db-02: the install ended failed')).toBeInTheDocument()
    expect(screen.getByText('dpkg was interrupted')).toBeInTheDocument()
    expect(screen.getByText(/up to date/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Upgrade the members' })).not.toBeInTheDocument()
  })

  it('shows a reader the cluster without its changes', async () => {
    live.get.mockResolvedValue({ cluster: cluster() })
    panel('read')
    expect(await screen.findAllByTestId('cluster-member')).toHaveLength(2)
    expect(screen.queryByRole('button', { name: /Make primary/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Save' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Upgrade the members' })).not.toBeInTheDocument()
  })
})
