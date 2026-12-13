import { render, screen, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { Route as FleetRoute } from '~/routes/databases.maintenance'
import { theme } from '~/theme'
import { fleetDue, weekDays, windowsOn, type MaintFleet, type MaintFleetDB, type MaintWindow } from '~/lib/maintApi'

/**
 * Databases › Maintenance: what is due on every database, most severe first;
 * every plan window of the week, on the day it opens in the reader's time
 * zone; and the runs, the open ones first. Each database links to its own
 * Maintenance panel, where the work is started.
 */

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

afterEach(() => {
  vi.restoreAllMocks()
})

const at = (d: number, h: number, m = 0) => new Date(2026, 11, 14 + d, h, m).toISOString()

const pg: MaintFleetDB = {
  id: 'db-pg', dbname: 'orders', engine: 'postgres', hostname: 'db-01', label: 'production', level: 'dba', agentConnected: true,
  due: [{ id: 'dead:public.events', rule: 'dead-rows', severity: 'medium', title: 'public.events has 2 million dead rows (30%)',
    why: '', evidence: [], action: { label: 'Vacuum', kind: 'pg.vacuum', target: { schema: 'public', table: 'events' }, weight: 'heavy' } }],
  surveyedAt: at(0, 1), plans: 1, clockOffset: 0,
  windows: [
    { planId: 'p1', plan: 'Nightly', start: at(-1, 23), end: at(0, 1), work: ['stale-stats'] },
    { planId: 'p1', plan: 'Nightly', start: at(2, 23), end: at(3, 1), work: ['stale-stats'] },
  ],
}
const rd: MaintFleetDB = {
  id: 'db-rd', dbname: '0', engine: 'redis', hostname: 'cache-01', label: 'staging', level: 'read', agentConnected: true,
  due: [{ id: 'fragmentation', rule: 'fragmentation', severity: 'high', title: 'Memory is 1.7 times what the data needs', why: '', evidence: [] }],
  surveyedAt: at(0, 1), plans: 0, windows: [], clockOffset: 0,
}
const ch: MaintFleetDB = {
  id: 'db-ch', dbname: 'events', engine: 'clickhouse', hostname: 'olap-01', label: 'production', level: 'read', agentConnected: false,
  due: [], surveyError: 'the agent is not connected', plans: 0, windows: [], clockOffset: 0,
}

const fleet = (over: Partial<MaintFleet> = {}): MaintFleet => ({
  from: at(0, 8), to: at(7, 8), databases: [pg, rd, ch],
  runs: [
    { id: 'r1', databaseId: 'db-pg', kind: 'pg.vacuum', target: { schema: 'public', table: 'events' }, statement: 'VACUUM (ANALYZE) public.events',
      weight: 'heavy', state: 'done', requestedBy: 'ann@example.com', cleanedUp: [], createdAt: at(-2, 9), updatedAt: at(-2, 9) },
    { id: 'r2', databaseId: 'db-rd', kind: 'rd.memory_purge', target: {}, statement: 'MEMORY PURGE',
      weight: 'light', state: 'waiting', requestedBy: 'bo@example.com', cleanedUp: [], createdAt: at(0, 7), updatedAt: at(0, 7) },
  ],
  ...over,
})

// The page alone, under a router of its own: the whole console would stop at
// its sign-in screen once it is pointed at a control plane.
async function open(v: MaintFleet) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } })
  qc.setQueryData(['maintenance-fleet'], v)
  const root = createRootRoute()
  const page = createRoute({ getParentRoute: () => root, path: '/databases/maintenance', component: FleetRoute.options.component })
  const db = createRoute({ getParentRoute: () => root, path: '/databases/$dbId', component: () => null })
  const router = createRouter({ routeTree: root.addChildren([page, db]), history: createMemoryHistory({ initialEntries: ['/databases/maintenance'] }) })
  await router.load()
  render(
    <MantineProvider theme={theme} defaultColorScheme="light" forceColorScheme="light">
      <QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>
    </MantineProvider>,
  )
}

describe('the fleet view', () => {
  it('lists what is due everywhere, the most severe first, each linking to its database', async () => {
    await open(fleet())
    const due = (await screen.findByRole('heading', { name: 'Due' })).closest('.argus-section') as HTMLElement
    const rows = within(due).getAllByRole('row').slice(1)
    expect(rows.map((r) => within(r).getAllByRole('cell')[0]!.textContent)).toEqual(['High', 'Medium'])
    expect(within(rows[0]!).getByText('db 0')).toBeInTheDocument()
    expect(within(rows[1]!).getByText('Fix: Vacuum')).toBeInTheDocument()
    expect(within(rows[0]!).getByRole('link').getAttribute('href')).toBe('/databases/db-rd?panel=maintenance')
    // The survey that failed is named, rather than read as nothing due.
    expect(within(due).getByText("The latest survey failed on events.")).toBeInTheDocument()
  }, 15_000)

  it('lays each window on the day it opens, with the one already open on the first day', async () => {
    await open(fleet())
    const week = (await screen.findByRole('heading', { name: 'This week' })).closest('.argus-section') as HTMLElement
    const rows = within(week).getAllByRole('row').slice(1)
    // Only databases with a plan turned on have a row.
    expect(rows).toHaveLength(1)
    const cells = within(rows[0]!).getAllByRole('cell')
    expect(within(cells[1]!).getByText('Nightly')).toBeInTheDocument()
    expect(within(cells[3]!).getByText('Nightly')).toBeInTheDocument()
    expect(cells[2]!.textContent).toBe('')
  })

  it('lists the runs, the open ones first', async () => {
    await open(fleet())
    const runs = (await screen.findByRole('heading', { name: 'Runs' })).closest('.argus-section') as HTMLElement
    const rows = within(runs).getAllByRole('row').slice(1)
    expect(rows.map((r) => within(r).getAllByRole('cell')[2]!.textContent)).toEqual(['waiting for approval', 'done'])
    expect(within(runs).getByText('1 open')).toBeInTheDocument()
  })

  it('says so when nothing is due and no plan is on', async () => {
    await open(fleet({ databases: [{ ...ch, surveyError: undefined }], runs: [] }))
    expect(await screen.findByText('Nothing is due.')).toBeInTheDocument()
    expect(screen.getByText('1 database has not been surveyed yet.')).toBeInTheDocument()
    expect(screen.getByText('No plans are turned on.')).toBeInTheDocument()
    expect(screen.getByText('No runs this week.')).toBeInTheDocument()
  })

  it('says so when there is no database to look after', async () => {
    await open(fleet({ databases: [], runs: [] }))
    expect(await screen.findByText('No databases to look after.')).toBeInTheDocument()
  })
})

describe('fleet helpers', () => {
  it('orders the Due list by severity, then server', () => {
    const a = { ...rd, hostname: 'b', due: [{ ...rd.due[0]!, severity: 'low' as const }] }
    const b = { ...rd, id: 'x', hostname: 'a', due: [{ ...rd.due[0]!, severity: 'low' as const }] }
    expect(fleetDue([a, b, pg]).map((r) => `${r.due.severity} ${r.db.hostname}`)).toEqual(['medium db-01', 'low a', 'low b'])
  })

  it('gives the seven days from the first, and each window once', () => {
    const days = weekDays(at(0, 8))
    expect(days).toHaveLength(7)
    expect(days[0]!.getDate()).toBe(14)
    expect(days[6]!.getDate()).toBe(20)
    const w: MaintWindow[] = pg.windows
    expect(days.map((d, i) => windowsOn(w, d, i === 0).length)).toEqual([1, 0, 1, 0, 0, 0, 0])
  })
})
