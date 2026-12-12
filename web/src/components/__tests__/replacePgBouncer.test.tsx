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
const sent: DBProxyRequest[] = []
vi.mock('~/lib/dbProxyApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/dbProxyApi')>()),
  dbProxies: async () => current,
  changeDBProxy: async (_: string, req: DBProxyRequest) => {
    sent.push(req)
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
  beforeEach(() => { sent.length = 0 })

  it('shows what carries over and rehearses as PgBouncer’s auth_user', async () => {
    current = ok([], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByText('carried, any user')).toBeInTheDocument()
    expect(within(screen.getByTestId('pgbouncer-db-reports')).getByText('on another server')).toBeInTheDocument()
    const form = screen.getByTestId('rehearse-form')
    expect(within(form).getByLabelText('Lookup role')).toHaveValue('pgbouncer_auth')
    fireEvent.change(within(form).getByLabelText('Lookup role’s password'), { target: { value: 'auth-pw' } })
    fireEvent.click(within(form).getByRole('button', { name: 'Rehearse' }))
    await waitFor(() => expect(sent).toHaveLength(1))
    expect(sent[0]).toEqual({ op: 'pgbouncer.rehearse', bouncer: bouncer.config, port: 16432,
      lookup: { role: 'pgbouncer_auth', port: 5432, database: 'postgres' }, password: 'auth-pw' })
  })

  it('cuts over only after a second, explicit click', async () => {
    current = ok([rehearsal], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Cut over to port 6432…' }))
    expect(sent).toHaveLength(0)
    const confirm = screen.getByTestId('cutover-confirm')
    expect(confirm).toHaveTextContent('finishes the transactions in flight')
    fireEvent.click(within(confirm).getByRole('button', { name: 'Cut over' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.cutover', bouncer: bouncer.config, port: 16432 }]))
  })

  it('after a cutover, watches, retires, and rolls back on a second click', async () => {
    current = ok([{ ...rehearsal, port: 6432 }], [{ ...bouncer, running: false, replaced: 6432, watchUntil: new Date(Date.now() + 600_000).toISOString() }])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByTestId('pgbouncer-watch')).toHaveTextContent('put back by itself')
    fireEvent.click(screen.getByRole('button', { name: 'Retire PgBouncer' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pgbouncer.retire', bouncer: bouncer.config }]))
    fireEvent.click(screen.getByRole('button', { name: 'Roll back to PgBouncer…' }))
    fireEvent.click(screen.getByRole('button', { name: 'Roll back' }))
    await waitFor(() => expect(sent[1]).toEqual({ op: 'pgbouncer.rollback', bouncer: bouncer.config }))
  })
})

describe('PgBouncer on the port the pool wants', () => {
  beforeEach(() => { sent.length = 0 })

  // A PgBouncer with only "*" used to show "add each one by name" and no
  // Rehearse button, so its port could not be taken over at all.
  it('rehearses a PgBouncer that only has *, carrying every database here', async () => {
    current = ok([], [{ ...bouncer, databases: [{ name: '*', host: 'localhost', port: 5432, carry: 'each-database', why: 'every database on this Postgres' }] }])
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByText('every database here, any user')).toBeInTheDocument()
    expect(screen.getByTestId('rehearse-form')).toBeInTheDocument()
  })

  // Setting up a pool on PgBouncer's port used to end in "port 6432 is in
  // use on this server"; it now leads to the replacement, which keeps a way back.
  it('sends a pool on PgBouncer’s port to Replace PgBouncer instead of refusing', async () => {
    current = ok([], [bouncer])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Set up pooling' }))
    expect(screen.getByLabelText('Port')).toHaveValue('6432')
    expect(screen.getByTestId('dbproxy-port-pgbouncer')).toHaveTextContent('Cut over then lets PgBouncer finish its transactions')
    expect(screen.getByRole('button', { name: 'Set up' })).toBeDisabled()
    fireEvent.click(screen.getByRole('button', { name: 'Replace PgBouncer' }))
    expect(screen.queryByTestId('dbproxy-port-pgbouncer')).not.toBeInTheDocument()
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
