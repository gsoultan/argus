import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MaintenancePanel } from '~/components/DatabaseMaintenance'
import { maintCalls, progressWords, runRefusal, savedWords, targetFor, type MaintRun, type MaintView } from '~/lib/maintApi'
import { renderWithProviders } from '~/test/render'
import type { Database } from '~/types/domain'

/**
 * The Maintenance page: what runs now and what ran, a run's drawer with its
 * progress and a cancel, the form that runs one or asks for approval, and
 * the Performance finding that opens the form filled in.
 */

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'shop', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const run = (over: Partial<MaintRun>): MaintRun => ({
  id: '0b3f5c1e-0000-4000-8000-000000000001', databaseId: 'db1', kind: 'pg.vacuum', target: { schema: 'public', table: 'orders' },
  statement: 'VACUUM (ANALYZE) public.orders', weight: 'heavy', state: 'done', requestedBy: 'ann@example.com', cleanedUp: [],
  createdAt: '2026-12-10T08:00:00Z', updatedAt: '2026-12-10T08:05:00Z', ...over,
})

const view = (runs: MaintRun[], over: Partial<MaintView> = {}): MaintView => ({
  runs, agentConnected: true,
  kinds: [
    { kind: 'pg.analyze', weight: 'light', approval: false },
    { kind: 'pg.vacuum', weight: 'heavy', approval: true },
    { kind: 'pg.freeze', weight: 'heavy', approval: true },
    { kind: 'pg.reindex', weight: 'heavy', approval: true },
  ],
  ...over,
})

afterEach(() => vi.restoreAllMocks())

describe('maintenance words', () => {
  it('says where a run got to and what it saved', () => {
    expect(progressWords({ phase: 'scanning heap', done: 250, total: 1000, unit: 'blocks' })).toBe('scanning heap · 25% of 1,000 blocks')
    expect(progressWords({ phase: 'waiting for old snapshots' })).toBe('waiting for old snapshots')
    const b = (n: number) => `${n / (1 << 20)} MB`
    expect(savedWords({ bytesBefore: 8 << 20, bytesAfter: 6 << 20 }, b)).toBe('8 MB → 6 MB, 2 MB smaller')
    expect(savedWords({ bytesBefore: 0, bytesAfter: 0 }, b)).toBeNull()
  })

  it('never builds a whole-database rebuild, and wants a schema with a name', () => {
    expect(targetFor('pg.reindex', 'public', '', false).why).toMatch(/never rebuilds a whole database/)
    expect(targetFor('pg.analyze', 'public', '', false).target).toEqual({})
    expect(targetFor('pg.analyze', '', 'orders', false).why).toMatch(/schema/)
    expect(targetFor('pg.reindex', 'public', 'orders_pkey', true).target).toEqual({ schema: 'public', index: 'orders_pkey' })
    expect(targetFor('pg.reindex', 'public', 'orders', false).target).toEqual({ schema: 'public', table: 'orders' })
  })

  it('runs only at DBA, on a connected agent, one at a time', () => {
    expect(runRefusal('owner', view([]))).toMatch(/DBA/)
    expect(runRefusal('dba', view([], { agentConnected: false }))).toMatch(/not connected/)
    expect(runRefusal('dba', view([run({ state: 'running' })]))).toMatch(/One run at a time/)
    expect(runRefusal('dba', view([run({ state: 'waiting' })]))).toBeNull()
  })
})

describe('MaintenancePanel', () => {
  it('shows what runs and what ran, and a running one’s progress and cancel', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([
      run({ id: 'r2', state: 'running', kind: 'pg.reindex', statement: 'REINDEX INDEX CONCURRENTLY public.orders_pkey', startedAt: '2026-12-11T08:00:00Z',
        progress: { phase: 'building index', done: 40, total: 100, unit: 'blocks', pid: 4242, waiting: '2 of 3 older transactions still to finish' } }),
      run({ id: 'r1', bytesBefore: 8 << 20, bytesAfter: 6 << 20, finishedAt: '2026-12-10T08:05:00Z' }),
    ]))
    const cancel = vi.spyOn(maintCalls, 'cancel').mockResolvedValue(run({ id: 'r2', state: 'cancelling' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    await waitFor(() => expect(screen.getAllByTestId('maint-run')).toHaveLength(2))
    expect(screen.getByText(/waiting for 2 of 3 older transactions/)).toBeInTheDocument()
    expect(screen.getByText(/smaller$/)).toBeInTheDocument()
    // One at a time: the button says why it is off.
    expect(screen.getByRole('button', { name: 'Run maintenance' })).toBeDisabled()

    fireEvent.click(within(screen.getAllByTestId('maint-run')[0]!).getByRole('button', { name: 'Open' }))
    const drawer = await screen.findByTestId('maint-drawer')
    expect(within(drawer).getByText('REINDEX INDEX CONCURRENTLY public.orders_pkey')).toBeInTheDocument()
    expect(within(drawer).getByRole('progressbar', { name: '40% done' })).toBeInTheDocument()
    fireEvent.click(within(drawer).getByRole('button', { name: 'Cancel run' }))
    await waitFor(() => expect(cancel).toHaveBeenCalledWith('db1', 'r2'))
  })

  it('opens filled in from a Performance finding, and asks for approval on production', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([]))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r3', state: 'waiting', requestId: 'q1' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false}
      seed={{ kind: 'pg.vacuum', target: { schema: 'public', table: 'orders' } }} />)
    const table = await screen.findByLabelText('Table')
    expect(table).toHaveValue('orders')
    expect(screen.getByText(/Needs an approver/)).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText(/Why/), { target: { value: 'dead rows doubled after the import' } })
    fireEvent.click(screen.getByRole('button', { name: 'Ask to run' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', {
      kind: 'pg.vacuum', target: { schema: 'public', table: 'orders' }, reason: 'dead rows doubled after the import',
    }))
  })

  it('hides running from someone without DBA access', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([]))
    renderWithProviders(<MaintenancePanel database={db} level="read" narrow />)
    expect(await screen.findByText(/No maintenance was run on shop/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Run maintenance' })).toBeDisabled()
  })
})
