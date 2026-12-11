import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MaintenancePanel } from '~/components/DatabaseMaintenance'
import {
  autovacuumOptions, maintCalls, progressWords, runRefusal, savedWords, surveyRefusal, targetFor, type MaintDue, type MaintRun, type MaintView,
} from '~/lib/maintApi'
import { renderWithProviders } from '~/test/render'
import type { Database } from '~/types/domain'

/**
 * The Maintenance page: what the latest survey says is due and the run that
 * fixes each, what runs now and what ran, a run's drawer with its progress,
 * a cancel and an undo, the form that runs one or asks for approval (and
 * says out loud what locks or drops), and the Performance finding that
 * opens the form filled in.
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
  runs, agentConnected: true, due: [], surveying: false, surveyEvery: '6h',
  kinds: [
    { kind: 'pg.analyze', weight: 'light', approval: false },
    { kind: 'pg.vacuum', weight: 'heavy', approval: true },
    { kind: 'pg.freeze', weight: 'heavy', approval: true },
    { kind: 'pg.reindex', weight: 'heavy', approval: true },
    { kind: 'pg.vacuum_full', weight: 'locks', approval: true },
    { kind: 'pg.drop_invalid', weight: 'drops', approval: true },
    { kind: 'pg.autovacuum', weight: 'light', approval: true },
  ],
  ...over,
})

const deadRows: MaintDue = {
  id: 'dead:public.events', rule: 'dead-rows', severity: 'high', title: 'public.events has 20 million dead rows (40%)',
  why: 'An UPDATE or DELETE leaves the old row behind until VACUUM removes it.', evidence: ['Last vacuumed 9 days ago.'],
  action: { label: 'Vacuum', kind: 'pg.vacuum', target: { schema: 'public', table: 'events' }, weight: 'heavy' },
  also: [{ label: 'Make autovacuum visit it sooner', kind: 'pg.autovacuum', target: { schema: 'public', table: 'events' }, weight: 'light',
    options: { autovacuum_vacuum_scale_factor: '0.02', autovacuum_analyze_scale_factor: '0.01' } }],
}
const bloat: MaintDue = {
  id: 'bloat:public.audit', rule: 'table-bloat', severity: 'medium', estimate: true, title: 'public.audit is about 70% empty space',
  why: 'VACUUM FULL rewrites the table.', evidence: ['About 7.0 GiB of its 10.0 GiB heap is empty space.'],
  action: { label: 'VACUUM FULL…', kind: 'pg.vacuum_full', target: { schema: 'public', table: 'audit' }, weight: 'locks' },
}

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
    // One table, never the database; an index, always an index.
    expect(targetFor('pg.vacuum_full', 'public', '', false).why).toMatch(/one table/)
    expect(targetFor('pg.autovacuum', 'public', '', false).why).toMatch(/one table/)
    expect(targetFor('pg.drop_invalid', 'public', 'orders_pkey_ccnew', false).target).toEqual({ schema: 'public', index: 'orders_pkey_ccnew' })
  })

  it('sends only the autovacuum settings typed, as plain numbers in range', () => {
    expect(autovacuumOptions({ autovacuum_vacuum_scale_factor: '0.02', autovacuum_vacuum_threshold: ' ' }))
      .toEqual({ options: { autovacuum_vacuum_scale_factor: '0.02' } })
    expect(autovacuumOptions({}).why).toMatch(/at least one/)
    expect(autovacuumOptions({ autovacuum_vacuum_scale_factor: '1e2' }).why).toMatch(/plain number/)
    expect(autovacuumOptions({ autovacuum_vacuum_threshold: '1.5' }).why).toMatch(/whole number/)
    expect(autovacuumOptions({ autovacuum_vacuum_cost_delay: '500' }).why).toMatch(/between -1 and 100/)
  })

  it('runs only at DBA, on a connected agent, one at a time', () => {
    expect(runRefusal('owner', view([]))).toMatch(/DBA/)
    expect(runRefusal('dba', view([], { agentConnected: false }))).toMatch(/not connected/)
    expect(runRefusal('dba', view([run({ state: 'running' })]))).toMatch(/One run at a time/)
    expect(runRefusal('dba', view([run({ state: 'waiting' })]))).toBeNull()
    expect(surveyRefusal('read', view([]))).toMatch(/DBA/)
    expect(surveyRefusal('dba', view([], { surveying: true }))).toMatch(/reading/)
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
    // With a run going, the page opens on it.
    await waitFor(() => expect(screen.getAllByTestId('maint-run')).toHaveLength(1))
    expect(screen.getByText(/waiting for 2 of 3 older transactions/)).toBeInTheDocument()
    // One at a time: the button says why it is off.
    expect(screen.getByRole('button', { name: 'Run maintenance' })).toBeDisabled()
    fireEvent.click(screen.getByRole('tab', { name: 'History' }))
    expect(await screen.findByText(/smaller$/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('tab', { name: /Running/ }))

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
    expect(await screen.findByText(/first read comes within minutes/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Run maintenance' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Survey now' })).toBeDisabled()
    fireEvent.click(screen.getByRole('tab', { name: 'History' }))
    expect(await screen.findByText(/No maintenance was run on shop/)).toBeInTheDocument()
  })

  it('lists what is due, and runs a fix with its settings', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { due: [deadRows, bloat], surveyedAt: new Date().toISOString() }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r4', kind: 'pg.autovacuum', state: 'waiting' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    await waitFor(() => expect(screen.getAllByTestId('maint-due-item')).toHaveLength(2))
    expect(screen.getByRole('tab', { name: 'Due (2)' })).toBeInTheDocument()
    expect(screen.getByText('Estimate')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /Make autovacuum visit it sooner/ }))
    expect(await screen.findByLabelText('autovacuum_vacuum_scale_factor')).toHaveValue('0.02')
    expect(screen.getByLabelText('Table')).toHaveValue('events')
    fireEvent.change(screen.getByLabelText('autovacuum_vacuum_threshold'), { target: { value: '1000' } })
    fireEvent.click(screen.getByRole('button', { name: 'Ask to run' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', {
      kind: 'pg.autovacuum', target: { schema: 'public', table: 'events' },
      options: { autovacuum_vacuum_scale_factor: '0.02', autovacuum_vacuum_threshold: '1000', autovacuum_analyze_scale_factor: '0.01' },
      reason: undefined,
    }))
  })

  it('says VACUUM FULL locks the table, and runs it only once that is ticked', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { due: [bloat], surveyedAt: new Date().toISOString() }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r5', kind: 'pg.vacuum_full', state: 'waiting' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    fireEvent.click(await screen.findByRole('button', { name: /VACUUM FULL…/ }))
    expect(await screen.findByText(/nobody can read or write public.audit/)).toBeInTheDocument()
    expect(screen.getByText(/it locks a table/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('I understand public.audit is locked while it runs'))
    expect(ask).toBeEnabled()
    fireEvent.click(ask)
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({ kind: 'pg.vacuum_full', target: { schema: 'public', table: 'audit' } })))
  })

  it('asks for a survey, and says when the last one failed', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], {
      due: [deadRows], surveyedAt: new Date(Date.now() - 7 * 3600_000).toISOString(), surveyError: 'permission denied for table pg_class',
    }))
    const survey = vi.spyOn(maintCalls, 'survey').mockResolvedValue({ surveying: true })
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    expect(await screen.findByText(/failed: permission denied for table pg_class/)).toBeInTheDocument()
    expect(screen.getByText(/from the one before/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Survey now' }))
    await waitFor(() => expect(survey).toHaveBeenCalledWith('db1'))
  })

  it('undoes a settings run by setting back what it kept', async () => {
    const set = run({ id: 'r6', kind: 'pg.autovacuum', weight: 'light', target: { schema: 'public', table: 'events' },
      statement: 'ALTER TABLE public.events SET (autovacuum_vacuum_scale_factor = 0.02);',
      options: { autovacuum_vacuum_scale_factor: '0.02' }, undo: { autovacuum_vacuum_scale_factor: '' } })
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([set]))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r7', kind: 'pg.autovacuum', state: 'queued' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    fireEvent.click(await screen.findByRole('tab', { name: 'History' }))
    fireEvent.click(await screen.findByRole('button', { name: 'Open' }))
    const drawer = await screen.findByTestId('maint-drawer')
    expect(within(drawer).getByText('autovacuum_vacuum_scale_factor = not set')).toBeInTheDocument()
    fireEvent.click(within(drawer).getByRole('button', { name: /Undo/ }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', {
      kind: 'pg.autovacuum', target: { schema: 'public', table: 'events' }, options: { autovacuum_vacuum_scale_factor: '' }, reason: 'Undo of run r6',
    }))
  })
})
