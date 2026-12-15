import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { DBProxyTab } from '~/components/server/DBProxyTab'
import type { DBProxy, DBProxyAnswer, DBProxyRequest, PgBouncerFound } from '~/lib/dbProxyApi'
import { assets } from '~/lib/seed'

/*
Replacing a PgBouncer from the Pooling tab: what carries over, a rehearsal
beside it, a cutover only after a second, explicit click, then retire or
roll back. The lookup role's password goes in the request and nowhere else.
*/

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

let current: DBProxyAnswer
let answer: (() => DBProxyAnswer) | null = null
const sent: DBProxyRequest[] = []
vi.mock('~/lib/dbProxyApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/dbProxyApi')>()),
  dbProxies: async () => current,
  changeDBProxy: async (_: string, req: DBProxyRequest) => {
    sent.push(req)
    if (answer) return answer()
    return { state: 'ok', result: { ...current.result!, ok: true } } satisfies DBProxyAnswer
  },
}))

const bouncer: PgBouncerFound = {
  config: '/etc/pgbouncer/pgbouncer.ini', port: 6432, socket: '/var/run/postgresql', poolMode: 'transaction', authType: 'scram-sha-256',
  authUser: 'pgbouncer_auth', unit: 'pgbouncer.service', running: true, enabled: true,
  databases: [
    { name: 'crm', host: '127.0.0.1', port: 5432, carry: 'any-user' },
    { name: 'reports', host: 'db2.internal', port: 5432, carry: 'skip', why: 'on another server' },
  ],
  notes: ['Through the lookup, the people Argus made can sign in'],
}
const rehearsal: DBProxy = { port: 16432, maxClients: 1000, running: true, clients: 0, routes: [
  { total: 0, idle: 0, inUse: 0, waiting: 0, acquires: 0, waitedMs: 0, timeouts: 0, pinned: 0, maxPinned: 0, pinsRefused: 0,
    name: 'crm', host: '127.0.0.1', port: 5432, database: 'crm', role: '', anyUser: true, sslmode: 'disable', maxConns: 20, pinning: {} },
] }
const ok = (proxies: DBProxy[], pgbouncers: PgBouncerFound[]): DBProxyAnswer =>
  ({ state: 'ok', result: { ok: true, supported: true, proxies, pgbouncers } })
const asset = assets.find((a) => a.protocol !== 'rdp')!

describe('Replacing PgBouncer', () => {
  beforeEach(() => { sent.length = 0; answer = null })

  // Replacing used to need PgBouncer's auth_user and its password, and failed
  // until a lookup function had been set up elsewhere. Now one button asks
  // for nothing: the agent makes its own sign-in check.
  it('replaces in one step after saying what happens, asking for no role or password', async () => {
    current = ok([], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByTestId('pgbouncer-carries')).toHaveTextContent('Carries over: crm · stays with PgBouncer: reports')
    expect(screen.queryByLabelText(/password/i)).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Replace PgBouncer…' }))
    expect(sent).toHaveLength(0)
    const confirm = screen.getByTestId('replace-confirm')
    expect(confirm).toHaveTextContent('Argus sets up its own sign-in check in Postgres (role argus_pool_lookup)')
    expect(confirm).toHaveTextContent('PgBouncer finishes the queries in flight and stops')
    fireEvent.click(within(confirm).getByRole('button', { name: 'Replace now' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.replace', bouncer: bouncer.config, port: 16432 }]))
  })

  it('can try the pool beside PgBouncer first, then replace with it', async () => {
    current = ok([], [bouncer])
    const { unmount } = ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Try it beside PgBouncer first' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.rehearse', bouncer: bouncer.config, port: 16432 }]))
    unmount()
    sent.length = 0
    current = ok([rehearsal], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByText(/psql -h/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Replace PgBouncer…' }))
    fireEvent.click(within(screen.getByTestId('replace-confirm')).getByRole('button', { name: 'Replace now' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.replace', bouncer: bouncer.config, port: 16432 }]))
  })

  it('after replacing, watches, keeps the pool, and rolls back on a second click', async () => {
    current = ok([{ ...rehearsal, port: 6432 }], [{ ...bouncer, running: false, replaced: 6432, watchUntil: new Date(Date.now() + 600_000).toISOString() }])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByTestId('pgbouncer-watch')).toHaveTextContent('put back by itself')
    fireEvent.click(screen.getByRole('button', { name: 'Keep the pool' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.retire', bouncer: bouncer.config }]))
    fireEvent.click(screen.getByRole('button', { name: 'Roll back to PgBouncer…' }))
    fireEvent.click(screen.getByRole('button', { name: 'Roll back' }))
    await waitFor(() => expect(sent[1]).toEqual({ op: 'pgbouncer.rollback', bouncer: bouncer.config }))
  })
})

// Replace now showed only a spinner on its button for up to two minutes, so
// a wait for PgBouncer's open transactions looked like a hang. Each step is
// shown as the agent reports it, with a bar and the time taken.
describe('Progress while replacing', () => {
  beforeEach(() => { sent.length = 0; answer = null })
  const started = new Date(Date.now() - 12_000).toISOString()
  const steps = (stop: 'running' | 'failed') => [
    { id: 'lookup', text: 'Set up Argus’s sign-in check in Postgres', state: 'done' as const },
    { id: 'beside', text: 'Start the pool beside PgBouncer', state: 'done' as const },
    { id: 'stop', text: 'Let PgBouncer finish its queries and stop', state: stop, started, detail: 'pgbouncer.service, waiting up to 30s for open transactions' },
    { id: 'move', text: 'Move the pool onto PgBouncer’s port', state: 'waiting' as const },
    { id: 'check', text: 'Check the pool can sign in to Postgres', state: 'waiting' as const },
  ]

  it('shows each step, a bar and the time while a replacement runs', async () => {
    current = ok([], [{ ...bouncer, progress: { op: 'pgbouncer.replace', started, steps: steps('running') } }])
    ui(<DBProxyTab asset={asset} />)
    const panel = await screen.findByTestId('replace-progress')
    expect(panel).toHaveTextContent('Replacing PgBouncer…')
    expect(within(panel).getByTestId('replace-step-beside')).toHaveAttribute('data-state', 'done')
    expect(within(panel).getByTestId('replace-step-stop')).toHaveAttribute('data-state', 'running')
    expect(within(panel).getByTestId('replace-step-stop')).toHaveTextContent('waiting up to 30s for open transactions')
    expect(within(panel).getByTestId('replace-step-move')).toHaveAttribute('data-state', 'waiting')
    expect(within(panel).getByLabelText('50% done')).toBeInTheDocument()
    expect(within(panel).getByTestId('replace-elapsed')).toHaveTextContent(/1\d s/)
    expect(screen.queryByRole('button', { name: 'Replace PgBouncer…' })).not.toBeInTheDocument()
  })

  it('shows the step that failed after Replace now', async () => {
    current = ok([], [bouncer])
    answer = () => {
      current = ok([], [{ ...bouncer, progress: { op: 'pgbouncer.replace', started, finished: new Date().toISOString(), error: 'boom', steps: steps('failed') } }])
      return { state: 'ok', result: { ...current.result!, ok: false, error: 'PgBouncer did not stop' } }
    }
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Replace PgBouncer…' }))
    fireEvent.click(within(screen.getByTestId('replace-confirm')).getByRole('button', { name: 'Replace now' }))
    expect(await screen.findByText('PgBouncer did not stop')).toBeInTheDocument()
    await waitFor(() => expect(screen.getByTestId('replace-progress')).toHaveTextContent('Replacing stopped'), { timeout: 4000 })
    expect(screen.getByTestId('replace-step-stop')).toHaveAttribute('data-state', 'failed')
  })
})

describe('PgBouncer on the port the pool wants', () => {
  beforeEach(() => { sent.length = 0 })

  // A PgBouncer with only "*" used to carry nothing, so its port could not
  // be taken over at all.
  it('replaces a PgBouncer that only has *, carrying every database here', async () => {
    current = ok([], [{ ...bouncer, databases: [{ name: '*', host: 'localhost', port: 5432, carry: 'each-database', why: 'every database on this Postgres' }] }])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByTestId('pgbouncer-carries')).toHaveTextContent('every database on this Postgres')
    fireEvent.click(screen.getByRole('button', { name: 'Details' }))
    expect(screen.getByText('every database here, any user')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Replace PgBouncer…' })).toBeInTheDocument()
  })

  // The pool form used to start on PgBouncer's port and read as a second
  // way to replace it; it now offers a pool beside it, on the next port.
  it('offers a pool beside PgBouncer, and sends its own port to the card', async () => {
    current = ok([], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'A pool beside PgBouncer' }))
    expect(screen.getByLabelText('Port')).toHaveValue('6433')
    fireEvent.change(screen.getByLabelText('Port'), { target: { value: '6432' } })
    expect(screen.getByTestId('dbproxy-port-pgbouncer')).toHaveTextContent('use Replace PgBouncer on its card above')
    expect(screen.getByRole('button', { name: 'Set up' })).toBeDisabled()
    expect(sent).toHaveLength(0)
  })
})

describe('Pool limits', () => {
  beforeEach(() => { sent.length = 0 })

  it('changes the application limit only after saying the pool restarts', async () => {
    current = ok([{ ...rehearsal, port: 6432 }], [])
    ui(<DBProxyTab asset={asset} />)
    const limits = await screen.findByTestId('dbproxy-limits')
    expect(limits).toHaveTextContent('20 for each role signed in')
    fireEvent.click(within(limits).getByRole('button', { name: 'Change' }))
    expect(limits).toHaveTextContent('applications connected now reconnect')
    fireEvent.change(within(limits).getByLabelText('Application connections'), { target: { value: '2500' } })
    fireEvent.click(within(limits).getByRole('button', { name: 'Save and restart' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'settings', port: 6432, maxClients: 2500 }]))
  })
})
