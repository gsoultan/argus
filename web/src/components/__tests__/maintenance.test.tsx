import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MaintenancePanel } from '~/components/DatabaseMaintenance'
import {
  autovacuumOptions, chOptions, maintCalls, msOptions, myOptions, rdOptions, planRefusal, planRuleLabel, planRulesFor, progressWords, runRefusal, savedWords, surveyRefusal,
  targetFor, windowWords,
  type MaintDue, type MaintPlan, type MaintRun, type MaintView,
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
  runs, agentConnected: true, due: [], surveying: false, surveyEvery: '6h', plans: [], clockOffset: 0,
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

const plan = (over: Partial<MaintPlan> = {}): MaintPlan => ({
  id: 'p1', databaseId: 'db1', name: 'Nightly upkeep', enabled: true, windowDays: [0, 3], windowStart: 120, windowLen: 180,
  work: [{ rule: 'dead-rows' }, { rule: 'stale-stats' }], version: 2, changedBy: 'ann@example.com', approvedBy: 'lee@example.com',
  createdAt: '2026-12-01T00:00:00Z', updatedAt: '2026-12-01T00:00:00Z', nextWindow: new Date(Date.now() + 3 * 86_400_000).toISOString(), ...over,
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
    // A run waiting for its window holds no slot.
    expect(runRefusal('dba', view([run({ state: 'scheduled' })]))).toBeNull()
  })

  it('says a window on the server clock, and what a plan still lacks', () => {
    expect(windowWords({ windowDays: [0, 3], windowStart: 120, windowLen: 180 })).toBe('Sun, Wed 02:00 to 05:00 server time')
    expect(windowWords({ windowDays: [0, 1, 2, 3, 4, 5, 6], windowStart: 1380, windowLen: 180 })).toBe('Every day 23:00 to 02:00 server time')
    expect(planRefusal({ ...plan(), work: [] })).toMatch(/something for it to do/)
    expect(planRefusal({ ...plan(), windowDays: [] })).toMatch(/one day/)
    expect(planRefusal(plan())).toBeNull()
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

  it('lists plans with their window and approver, and a change that waits', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], {
      plans: [plan(), plan({ id: 'p2', name: 'Weekend rebuilds', pending: { ...plan(), name: 'Weekend rebuilds', work: [{ rule: 'index-bloat' }], by: 'ann@example.com' }, requestId: 'q9' })],
      nextWindow: plan().nextWindow,
    }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    fireEvent.click(await screen.findByRole('tab', { name: 'Plans (2)' }))
    const plans = await screen.findAllByTestId('maint-plan')
    expect(within(plans[0]!).getByText(/Sun, Wed 02:00 to 05:00 server time · opens 3d from now/)).toBeInTheDocument()
    expect(within(plans[0]!).getByText('version 2, approved by lee@example.com')).toBeInTheDocument()
    expect(within(plans[1]!).getByText(/waits for approval/)).toBeInTheDocument()
    expect(within(plans[1]!).getByRole('button', { name: 'Edit' })).toBeDisabled()
  })

  it('adds a plan, asking for approval where changes wait', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([]))
    const create = vi.spyOn(maintCalls, 'createPlan').mockResolvedValue(plan({ version: 0, enabled: false, pending: { ...plan(), by: 'ann@example.com' } }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false} />)
    fireEvent.click(await screen.findByRole('tab', { name: 'Plans' }))
    fireEvent.click(await screen.findByRole('button', { name: 'New plan' }))
    fireEvent.click(await screen.findByRole('button', { name: 'Wed' }))
    fireEvent.click(screen.getByLabelText('Freeze old tables'))
    fireEvent.click(screen.getByLabelText('Rebuild bloated indexes'))
    expect(screen.getByText(/Needs an approver/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Ask to save' }))
    await waitFor(() => expect(create).toHaveBeenCalledWith('db1', {
      name: 'Nightly upkeep', enabled: true, windowDays: [0, 3], windowStart: 120, windowLen: 180,
      work: [{ rule: 'stale-stats' }, { rule: 'dead-rows' }, { rule: 'index-bloat' }],
    }))
  })

  it('sends a run to the next window', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { plans: [plan()], nextWindow: plan().nextWindow }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r8', state: 'waiting' }))
    renderWithProviders(<MaintenancePanel database={db} level="dba" narrow={false}
      seed={{ kind: 'pg.vacuum', target: { schema: 'public', table: 'orders' } }} />)
    fireEvent.click(await screen.findByText('In the next window'))
    expect(screen.getByText(/The next window opens 3d from now/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Ask to run' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', {
      kind: 'pg.vacuum', target: { schema: 'public', table: 'orders' }, reason: undefined, when: 'window',
    }))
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

  it('runs SQL Server maintenance: a resumable rebuild of one index, after a pause', async () => {
    const fragmented: MaintDue = {
      id: 'frag:dbo.orders.IX_orders_customer', rule: 'fragmented-index', severity: 'medium', title: 'dbo.orders IX_orders_customer is 48% fragmented',
      why: 'Out-of-order pages make range scans read more.', evidence: ['12,000 pages.'],
      action: { label: 'Rebuild online', kind: 'ms.rebuild', target: { schema: 'dbo', table: 'orders', index: 'IX_orders_customer' }, weight: 'heavy',
        options: { resumable: 'on' } },
    }
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([
      run({ id: 'r9', kind: 'ms.rebuild', state: 'cancelled', stage: 'paused', target: { schema: 'dbo', table: 'orders', index: 'IX_orders_customer' },
        statement: 'ALTER INDEX [IX_orders_customer] ON [dbo].[orders] REBUILD WITH (ONLINE = ON, RESUMABLE = ON)' }),
    ], {
      due: [fragmented], surveyedAt: new Date().toISOString(), server: { edition: 'Developer Edition (64-bit)', online: true, resumable: true },
      kinds: [
        { kind: 'ms.stats', weight: 'light', approval: false },
        { kind: 'ms.reorganize', weight: 'heavy', approval: true },
        { kind: 'ms.rebuild', weight: 'heavy', approval: true },
        { kind: 'ms.rebuild_offline', weight: 'locks', approval: true },
        { kind: 'ms.checkdb', weight: 'heavy', approval: true },
      ],
    }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r10', kind: 'ms.rebuild', state: 'waiting' }))
    renderWithProviders(<MaintenancePanel database={{ ...db, engine: 'mssql' }} level="dba" narrow={false} />)
    expect(await screen.findByText(/from SQL Server’s catalog/)).toBeInTheDocument()
    fireEvent.click(await screen.findByRole('button', { name: /^Rebuild online/ }))
    expect(await screen.findByLabelText('Index')).toHaveValue('IX_orders_customer')
    expect(screen.getByLabelText('Table')).toHaveValue('orders')
    expect(screen.getByLabelText(/Resumable/)).toBeChecked()
    fireEvent.click(screen.getByRole('button', { name: 'Ask to run' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'ms.rebuild', target: { schema: 'dbo', table: 'orders', index: 'IX_orders_customer' }, options: { resumable: 'on' },
    })))
    fireEvent.click(screen.getByRole('tab', { name: 'History' }))
    expect(await screen.findByText(/paused; Due offers to resume it/)).toBeInTheDocument()
  })

  it('says an offline SQL Server rebuild locks the table', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: [{ kind: 'ms.rebuild_offline', weight: 'locks', approval: true }] }))
    renderWithProviders(<MaintenancePanel database={{ ...db, engine: 'mssql' }} level="dba" narrow={false}
      seed={{ kind: 'ms.rebuild_offline', target: { schema: 'dbo', table: 'orders' } }} />)
    expect(await screen.findByText(/An offline rebuild locks dbo.orders/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('I understand dbo.orders is locked while it runs'))
    expect(ask).toBeEnabled()
  })
})

describe('SQL Server maintenance words', () => {
  it('targets a table and an optional index, or nothing', () => {
    expect(targetFor('ms.stats', 'dbo', 'orders', false).target).toEqual({ schema: 'dbo', table: 'orders' })
    expect(targetFor('ms.reorganize', 'dbo', 'orders', false, 'IX_a').target).toEqual({ schema: 'dbo', table: 'orders', index: 'IX_a' })
    expect(targetFor('ms.resume', 'dbo', 'orders', false).why).toMatch(/Name the index/)
    expect(targetFor('ms.stats', 'dbo', '', false).why).toMatch(/Name the table/)
    expect(targetFor('ms.checkdb', '', '', false).target).toEqual({})
  })

  it('sends only the options a kind takes', () => {
    const o = { sample: 'default', resumable: false, physicalOnly: false, days: '90' }
    expect(msOptions('ms.stats', o, '')).toEqual({})
    expect(msOptions('ms.stats', { ...o, sample: 'fullscan' }, '')).toEqual({ options: { sample: 'fullscan' } })
    expect(msOptions('ms.stats', { ...o, sample: '250' }, '').why).toMatch(/1 to 100/)
    expect(msOptions('ms.rebuild', { ...o, resumable: true }, '').why).toMatch(/one index/)
    expect(msOptions('ms.rebuild', { ...o, resumable: true }, 'IX_a')).toEqual({ options: { resumable: 'on' } })
    expect(msOptions('ms.checkdb', { ...o, physicalOnly: true }, '')).toEqual({ options: { physicalOnly: 'on' } })
  })

  it('shows a percent as a percent, and SQL Server’s plan rules', () => {
    expect(progressWords({ phase: 'rebuilding', done: 620, total: 1000, unit: 'percent' })).toBe('rebuilding · 62%')
    expect(planRulesFor('mssql').map((r) => r.rule)).toContain('checkdb')
    expect(planRulesFor('postgres').map((r) => r.rule)).not.toContain('checkdb')
    expect(planRuleLabel('mssql', 'fragmented-index')).toMatch(/fragmented indexes/)
  })
})

describe('MySQL maintenance', () => {
  const mydb: Database = { ...db, engine: 'mysql', dbname: 'shop', port: 3306 }
  const myKinds: MaintView['kinds'] = [
    { kind: 'my.analyze', weight: 'light', approval: false },
    { kind: 'my.histogram', weight: 'light', approval: false },
    { kind: 'my.optimize', weight: 'heavy', approval: true },
    { kind: 'my.check', weight: 'locks', approval: true },
    { kind: 'my.rebuild_offline', weight: 'locks', approval: true },
  ]

  it('targets a table in this database, with only the options a kind takes', () => {
    expect(targetFor('my.optimize', 'shop', 'orders', false).target).toEqual({ schema: 'shop', table: 'orders' })
    expect(targetFor('my.analyze', 'shop', '', false).why).toMatch(/Name the table/)
    const o = { local: false, persistent: false, columns: '', buckets: '', mode: '' }
    expect(myOptions('my.analyze', o)).toEqual({})
    expect(myOptions('my.optimize', { ...o, local: true, persistent: true })).toEqual({ options: { local: 'on' } })
    expect(myOptions('my.rebuild_offline', { ...o, local: true })).toEqual({})
    expect(myOptions('my.histogram', o).why).toMatch(/Name the columns/)
    expect(myOptions('my.histogram', { ...o, columns: 'status, country ', buckets: '32' })).toEqual({ options: { columns: 'status,country', buckets: '32' } })
    expect(myOptions('my.histogram', { ...o, columns: 'a,a' }).why).toMatch(/twice/)
    expect(myOptions('my.check', { ...o, mode: 'extended' })).toEqual({ options: { mode: 'extended' } })
    expect(planRulesFor('mysql').map((r) => r.rule)).toEqual(['stale-stats', 'data-free'])
  })

  it('optimizes a table with much free space, from Due', async () => {
    const free: MaintDue = {
      id: 'free:shop.orders', rule: 'data-free', severity: 'medium', title: 'shop.orders is 62% free space',
      why: 'Deleted rows leave their space allocated to the table.', evidence: ['3.1 GiB of its 5.0 GiB is allocated but holds nothing (DATA_FREE).'],
      action: { label: 'Optimize online', kind: 'my.optimize', target: { schema: 'shop', table: 'orders' }, weight: 'heavy' },
    }
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: myKinds, due: [free], surveyedAt: new Date().toISOString(),
      server: { edition: '8.4.3', online: true, resumable: false, histograms: true } }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r11', kind: 'my.optimize', state: 'waiting' }))
    renderWithProviders(<MaintenancePanel database={mydb} level="dba" narrow={false} />)
    expect(await screen.findByText(/give back the space deleted rows left/)).toBeInTheDocument()
    fireEvent.click(await screen.findByRole('button', { name: /^Optimize online/ }))
    expect(await screen.findByLabelText('Database')).toHaveValue('shop')
    expect(screen.getByLabelText('Table')).toHaveValue('orders')
    fireEvent.click(screen.getByLabelText(/This server only/))
    fireEvent.click(screen.getByRole('button', { name: 'Ask to run' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'my.optimize', target: { schema: 'shop', table: 'orders' }, options: { local: 'on' },
    })))
  })

  it('says a rebuild that copies the table holds writes, and runs it only once that is ticked', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: myKinds }))
    renderWithProviders(<MaintenancePanel database={mydb} level="dba" narrow={false}
      seed={{ kind: 'my.rebuild_offline', target: { schema: 'shop', table: 'docs' } }} />)
    expect(await screen.findByText(/every write to it waits until the copy ends/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('I understand writes to shop.docs wait while it runs'))
    expect(ask).toBeEnabled()
  })
})

describe('MongoDB maintenance', () => {
  const modb: Database = { ...db, engine: 'mongodb', dbname: 'shop', port: 27017 }
  const moKinds: MaintView['kinds'] = [
    { kind: 'mo.validate', weight: 'light', approval: false },
    { kind: 'mo.plan_cache_clear', weight: 'light', approval: false },
    { kind: 'mo.compact', weight: 'heavy', approval: false },
    { kind: 'mo.compact_primary', weight: 'locks', approval: true },
    { kind: 'mo.rebuild_index', weight: 'drops', approval: true },
  ]
  const replicaSet = { edition: '7.0.14', online: true, resumable: false, replicaSet: 'rs0', secondaries: 2 }

  it('targets a collection, or an index on one, in this database', () => {
    expect(targetFor('mo.compact', 'shop', 'orders', false).target).toEqual({ schema: 'shop', table: 'orders' })
    expect(targetFor('mo.validate', 'shop', '', false).why).toMatch(/Name the collection/)
    expect(targetFor('mo.validate', 'shop', 'system.views', false).why).toMatch(/not a collection Argus maintains/)
    expect(targetFor('mo.rebuild_index', 'shop', 'orders', false, '').why).toMatch(/Name the index/)
    expect(targetFor('mo.rebuild_index', 'shop', 'orders', false, '_id_').why).toMatch(/cannot be dropped/)
    expect(targetFor('mo.rebuild_index', 'shop', 'orders', false, 'status_1').target).toEqual({ schema: 'shop', table: 'orders', index: 'status_1' })
    expect(planRulesFor('mongodb').map((r) => r.rule)).toEqual(['validate', 'free-space'])
  })

  it('compacts the secondaries from Due, and offers the primary’s step down beside it', async () => {
    const free: MaintDue = {
      id: 'free:shop.orders', rule: 'free-space', severity: 'medium', title: 'shop.orders is 48% free space',
      why: 'Deleted documents leave their space in the collection’s files.', evidence: ['1.5 GiB of its 3.1 GiB on disk is free.'],
      action: { label: 'Compact the secondaries', kind: 'mo.compact', target: { schema: 'shop', table: 'orders' }, weight: 'heavy' },
      also: [{ label: 'Step down and compact the primary…', kind: 'mo.compact_primary', target: { schema: 'shop', table: 'orders' }, weight: 'locks' }],
    }
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: moKinds, due: [free], surveyedAt: new Date().toISOString(), server: replicaSet }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r21', kind: 'mo.compact', state: 'running' }))
    renderWithProviders(<MaintenancePanel database={modb} level="dba" narrow={false} />)
    expect(await screen.findByText(/a member at a time/)).toBeInTheDocument()
    expect(await screen.findByRole('button', { name: /^Step down and compact the primary/ })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /^Compact the secondaries/ }))
    expect(await screen.findByLabelText('Database')).toHaveValue('shop')
    expect(screen.getByLabelText('Collection')).toHaveValue('orders')
    fireEvent.click(screen.getByRole('button', { name: 'Run now' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'mo.compact', target: { schema: 'shop', table: 'orders' },
    })))
  })

  it('says the primary steps down, and asks only once that is ticked', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: moKinds, server: replicaSet }))
    renderWithProviders(<MaintenancePanel database={modb} level="dba" narrow={false}
      seed={{ kind: 'mo.compact_primary', target: { schema: 'shop', table: 'orders' } }} />)
    expect(await screen.findByText(/writes stop for the moment an election takes/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('I understand the primary steps down'))
    expect(ask).toBeEnabled()
  })

  it('names the index a rebuild drops, and says a cancel after the drop does not stop it', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: moKinds, server: replicaSet }))
    renderWithProviders(<MaintenancePanel database={modb} level="dba" narrow={false}
      seed={{ kind: 'mo.rebuild_index', target: { schema: 'shop', table: 'orders', index: 'status_1' } }} />)
    expect(await screen.findByLabelText('Index')).toHaveValue('status_1')
    expect(screen.getByText(/A cancel is honoured only before the drop/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('Drop and rebuild status_1 on shop.orders'))
    expect(ask).toBeEnabled()
  })
})

describe('ClickHouse maintenance', () => {
  const chdb: Database = { ...db, engine: 'clickhouse', dbname: 'logs', port: 9000 }
  const chKinds: MaintView['kinds'] = [
    { kind: 'ch.optimize', weight: 'heavy', approval: false },
    { kind: 'ch.materialize_ttl', weight: 'heavy', approval: false },
    { kind: 'ch.optimize_final', weight: 'locks', approval: true },
    { kind: 'ch.kill_mutation', weight: 'drops', approval: true },
    { kind: 'ch.drop_detached', weight: 'drops', approval: true },
  ]

  it('targets a table in this database, with the partition, mutation or parts a kind takes', () => {
    expect(targetFor('ch.optimize', 'logs', 'events', false).target).toEqual({ schema: 'logs', table: 'events' })
    expect(targetFor('ch.optimize', 'logs', '', false).why).toMatch(/Name the table/)
    expect(targetFor('ch.optimize', 'logs', 'a/b', false).why).toMatch(/not a table name/)
    expect(chOptions('ch.optimize', { partition: '', mutation: '', parts: '' }).why).toMatch(/partition’s ID/)
    expect(chOptions('ch.optimize', { partition: '202612', mutation: '', parts: '' }).options).toEqual({ partition: '202612' })
    expect(chOptions('ch.optimize_final', { partition: '', mutation: '', parts: '' }).options).toBeUndefined()
    expect(chOptions('ch.optimize_final', { partition: "x' OR 1", mutation: '', parts: '' }).why).toMatch(/not a partition ID/)
    expect(chOptions('ch.kill_mutation', { partition: '', mutation: 'mutation_7.txt', parts: '' }).options).toEqual({ mutation: 'mutation_7.txt' })
    expect(chOptions('ch.drop_detached', { partition: '', mutation: '', parts: 'ignored_all_1_1_0,\nbroken_all_2_2_0 ignored_all_1_1_0' }).options)
      .toEqual({ parts: 'ignored_all_1_1_0,broken_all_2_2_0' })
    expect(chOptions('ch.drop_detached', { partition: '', mutation: '', parts: '../x' }).why).toMatch(/not a detached part/)
    expect(planRulesFor('clickhouse').map((r) => r.rule)).toEqual(['parts'])
  })

  it('merges a partition from Due, with its ID carried into the form', async () => {
    const parts: MaintDue = {
      id: 'parts:logs.events:202612', rule: 'parts', severity: 'high', title: 'Partition 202612 of logs.events has 1,200 parts',
      why: 'Every insert writes a new part.', evidence: ['Partition 202612 holds 1,200 active parts.'],
      action: { label: 'Merge the partition', kind: 'ch.optimize', target: { schema: 'logs', table: 'events' }, options: { partition: '202612' }, weight: 'heavy' },
      also: [{ label: 'Merge it into one part (FINAL)…', kind: 'ch.optimize_final', target: { schema: 'logs', table: 'events' }, options: { partition: '202612' }, weight: 'locks' }],
    }
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: chKinds, due: [parts], surveyedAt: new Date().toISOString(),
      server: { edition: '24.8.14.39', online: true, resumable: false } }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r31', kind: 'ch.optimize', state: 'running' }))
    renderWithProviders(<MaintenancePanel database={chdb} level="dba" narrow={false} />)
    expect(await screen.findByText(/system.merges and system.mutations/)).toBeInTheDocument()
    expect(await screen.findByRole('button', { name: /^Merge it into one part/ })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /^Merge the partition/ }))
    expect(await screen.findByLabelText('Database')).toHaveValue('logs')
    expect(screen.getByLabelText('Table')).toHaveValue('events')
    expect(screen.getByLabelText('Partition ID')).toHaveValue('202612')
    fireEvent.click(screen.getByRole('button', { name: 'Run now' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'ch.optimize', target: { schema: 'logs', table: 'events' }, options: { partition: '202612' },
    })))
  })

  it('says killing a mutation keeps what it rewrote, and asks only once that is ticked', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: chKinds }))
    renderWithProviders(<MaintenancePanel database={chdb} level="dba" narrow={false}
      seed={{ kind: 'ch.kill_mutation', target: { schema: 'logs', table: 'events' }, options: { mutation: 'mutation_7.txt' } }} />)
    expect(await screen.findByText(/the parts it already rewrote stay rewritten/)).toBeInTheDocument()
    const ask = screen.getByRole('button', { name: 'Ask to run' })
    expect(ask).toBeDisabled()
    fireEvent.click(screen.getByLabelText('Kill mutation mutation_7.txt on logs.events'))
    expect(ask).toBeEnabled()
  })

  it('counts the detached parts it deletes', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: chKinds }))
    renderWithProviders(<MaintenancePanel database={chdb} level="dba" narrow={false}
      seed={{ kind: 'ch.drop_detached', target: { schema: 'logs', table: 'events' }, options: { parts: 'ignored_all_1_1_0,broken_all_2_2_0' } }} />)
    expect(await screen.findByLabelText('Delete 2 detached parts of logs.events')).toBeInTheDocument()
    expect(screen.getByText(/drop only parts you are sure nobody wants back/)).toBeInTheDocument()
  })
})

describe('Redis maintenance', () => {
  const rdb: Database = { ...db, engine: 'redis', dbname: '0', port: 6379 }
  const rdKinds: MaintView['kinds'] = [
    { kind: 'rd.memory_purge', weight: 'light', approval: false },
    { kind: 'rd.aof_rewrite', weight: 'heavy', approval: false },
    { kind: 'rd.defrag', weight: 'heavy', approval: false },
  ]

  it('runs on the whole server, with only a time limit to set', () => {
    expect(targetFor('rd.aof_rewrite', '0', '', false).target).toEqual({})
    expect(rdOptions('rd.defrag', '').options).toBeUndefined()
    expect(rdOptions('rd.defrag', '45').options).toEqual({ maxMinutes: '45' })
    expect(rdOptions('rd.defrag', '0').why).toMatch(/1 to 240 minutes/)
    expect(rdOptions('rd.defrag', '30m').why).toMatch(/1 to 240 minutes/)
    expect(rdOptions('rd.aof_rewrite', '45').options).toBeUndefined()
    expect(planRulesFor('redis').map((r) => r.rule)).toEqual(['aof', 'fragmentation'])
  })

  it('defragments from Due, for the whole server, with the time limit it was given', async () => {
    const frag: MaintDue = {
      id: 'fragmentation', rule: 'fragmentation', severity: 'medium', title: 'Valkey holds 700.0 MiB more memory than its data needs',
      why: 'When keys are deleted, the allocator keeps the pages.', evidence: ['Valkey allocated 1000.0 MiB, and the system gives it 1.7 GiB.'],
      action: { label: 'Defragment for up to 30 minutes', kind: 'rd.defrag', target: {}, weight: 'heavy' },
      also: [{ label: 'Give empty pages back (MEMORY PURGE)', kind: 'rd.memory_purge', target: {}, weight: 'light' }],
    }
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: rdKinds, due: [frag], surveyedAt: new Date().toISOString(),
      server: { edition: 'Valkey 8.1.1', online: true, resumable: false, jemalloc: true, aof: true } }))
    const start = vi.spyOn(maintCalls, 'run').mockResolvedValue(run({ id: 'r41', kind: 'rd.defrag', state: 'running' }))
    renderWithProviders(<MaintenancePanel database={rdb} level="dba" narrow={false} />)
    expect(await screen.findByText(/the server’s INFO and MEMORY DOCTOR/)).toBeInTheDocument()
    expect(screen.getByText(/whichever db it is opened from/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^Give empty pages back/ })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /^Defragment for up to 30 minutes/ }))
    expect(await screen.findByText('This runs on the whole server, not only db 0.')).toBeInTheDocument()
    const limit = screen.getByLabelText('Time limit, minutes')
    fireEvent.change(limit, { target: { value: '500' } })
    expect(screen.getByText('The time limit is 1 to 240 minutes.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Run now' })).toBeDisabled()
    fireEvent.change(limit, { target: { value: '45' } })
    fireEvent.click(screen.getByRole('button', { name: 'Run now' }))
    await waitFor(() => expect(start).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'rd.defrag', target: {}, options: { maxMinutes: '45' },
    })))
  })

  it('says beforehand what the server cannot do', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: rdKinds,
      server: { edition: 'Redis 7.0.15', online: true, resumable: false, jemalloc: false, aof: false } }))
    renderWithProviders(<MaintenancePanel database={rdb} level="dba" narrow={false} seed={{ kind: 'rd.aof_rewrite', target: {} }} />)
    expect(await screen.findByText(/keeps no append-only file \(appendonly no\)/)).toBeInTheDocument()
    expect(screen.queryByText(/not built with jemalloc/)).not.toBeInTheDocument()
  })

  it('says defragmenting needs jemalloc, and that it is on already', async () => {
    vi.spyOn(maintCalls, 'read').mockResolvedValue(view([], { kinds: rdKinds,
      server: { edition: 'Redis 7.0.15', online: true, resumable: false, jemalloc: false, aof: true, activeDefrag: true } }))
    renderWithProviders(<MaintenancePanel database={rdb} level="dba" narrow={false} seed={{ kind: 'rd.defrag', target: {} }} />)
    expect(await screen.findByText(/not built with jemalloc/)).toBeInTheDocument()
    expect(screen.getByText(/activedefrag is on already/)).toBeInTheDocument()
    expect(screen.queryByText(/keeps no append-only file/)).not.toBeInTheDocument()
  })
})
