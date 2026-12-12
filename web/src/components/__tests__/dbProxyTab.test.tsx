import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { DBProxyTab, answerError } from '~/components/server/DBProxyTab'
import { parseReplicas, type DBProxy, type DBProxyAnswer, type DBProxyRequest, type DBProxyRoute } from '~/lib/dbProxyApi'
import { assets } from '~/lib/seed'

/*
The Database proxy tab lists the proxies on a server with every database
behind them, each server's role as the proxy last found it, and adds a
database with its replicas. The password goes in the request and nowhere
the page keeps.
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
    return { state: 'ok', result: { ...current.result!, ok: true, applied: 'live' } } satisfies DBProxyAnswer
  },
}))

const stat = { total: 6, idle: 2, inUse: 4, waiting: 0, acquires: 100, waitedMs: 0, timeouts: 0, pinned: 0, maxPinned: 5, pinsRefused: 0 }
const shop: DBProxyRoute = {
  ...stat, name: 'shop', host: '10.0.0.5', port: 5432, database: 'shop', role: 'app', sslmode: 'require', maxConns: 20,
  pinning: {}, replicas: ['10.0.0.6:5432'], readName: 'shop_ro', readMaxConns: 20, read: { ...stat, inUse: 1, idle: 3 },
  servers: [{ address: '10.0.0.5:5432', role: 'standby' }, { address: '10.0.0.6:5432', role: 'primary' }],
}
const proxy: DBProxy = { port: 6432, maxClients: 1000, clientTls: true, running: true, clients: 42, routes: [shop] }
const ok = (proxies: DBProxy[]): DBProxyAnswer => ({ state: 'ok', result: { ok: true, supported: true, proxies } })
const asset = assets.find((a) => a.protocol !== 'rdp')!

describe('Database proxy tab', () => {
  beforeEach(() => { sent.length = 0 })

  it('shows each database, where applications connect, and which server is the primary now', async () => {
    current = ok([proxy])
    ui(<DBProxyTab asset={asset} />)
    const row = await screen.findByTestId('dbproxy-route-shop')
    expect(within(row).getByText(`postgres://app@${asset.hostname}:6432/shop`)).toBeInTheDocument()
    expect(within(row).getByText('shop_ro')).toBeInTheDocument()
    // After a failover the first server is a replica; the badge says so.
    expect(within(row).getByText('primary')).toBeInTheDocument()
    expect(within(row).getByText('replica')).toBeInTheDocument()
    expect(within(row).getByText('4 busy, 2 idle, of 20')).toBeInTheDocument()
    expect(screen.getByText('running')).toBeInTheDocument()
    // How the proxy performs: its own charts, by its port.
    expect(screen.getByTestId('pooler-metrics-6432')).toHaveTextContent('How the proxy on port 6432 performs')
  })

  it('says why when the agent cannot be asked', async () => {
    current = { state: 'offline', error: 'the agent on db-proxy is not connected; the database proxy needs it' }
    ui(<DBProxyTab asset={asset} />)
    expect(await screen.findByTestId('dbproxy-unreachable')).toHaveTextContent('not connected')
  })

  it('adds a database with its replicas, sending only what it needs', async () => {
    current = ok([{ ...proxy, routes: [] }])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Add a database' }))
    const form = screen.getByTestId('dbproxy-route-form')
    fireEvent.click(within(form).getByText('Another server'))
    const type = (label: string | RegExp, value: string) =>
      fireEvent.change(within(form).getByLabelText(label), { target: { value } })
    type('Name applications use', 'orders')
    type('Server', 'db1.internal')
    type('Database on it', 'orders')
    type('Role', 'orders_app')
    type('Its password', 'pw-123')
    type('Replicas and failover servers', '10.0.0.6:5432\n10.0.0.7')
    expect(within(form).getByPlaceholderText('orders_ro')).toBeInTheDocument()
    fireEvent.click(within(form).getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(sent).toHaveLength(1))
    expect(sent[0]).toEqual({
      op: 'route.add', port: 6432, password: 'pw-123',
      route: { name: 'orders', host: 'db1.internal', port: 5432, database: 'orders', role: 'orders_app', sslmode: 'require', maxConns: 20,
        replicas: ['10.0.0.6:5432', '10.0.0.7'] },
    })
  })

  it('adds a database on this server that any user signs in to, with no role or password', async () => {
    current = ok([{ ...proxy, routes: [], lookup: { role: 'pool_lookup', port: 5432, database: 'postgres' } }])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Add a database' }))
    const form = screen.getByTestId('dbproxy-route-form')
    expect(within(form).queryByLabelText('Role')).toBeNull()
    expect(within(form).queryByLabelText('Its password')).toBeNull()
    fireEvent.change(within(form).getByLabelText('Name applications use'), { target: { value: 'crm' } })
    fireEvent.change(within(form).getByLabelText('Database on it'), { target: { value: 'crm' } })
    fireEvent.click(within(form).getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(sent).toHaveLength(1))
    expect(sent[0]).toEqual({
      op: 'route.add', port: 6432,
      route: { name: 'crm', host: '127.0.0.1', port: 5432, database: 'crm', sslmode: 'disable', maxConns: 20, anyUser: true },
    })
  })

  it('sets the lookup role with its password, and will not clear it under an any-user database', async () => {
    current = ok([proxy])
    ui(<DBProxyTab asset={asset} />)
    const panel = await screen.findByTestId('dbproxy-lookup')
    fireEvent.click(within(panel).getByRole('button', { name: 'Set a lookup role' }))
    fireEvent.change(within(panel).getByLabelText('Lookup role'), { target: { value: 'pool_lookup' } })
    fireEvent.change(within(panel).getByLabelText('Lookup role’s password'), { target: { value: 'look-pw' } })
    fireEvent.click(within(panel).getByRole('button', { name: 'Check and save' }))
    await waitFor(() => expect(sent).toHaveLength(1))
    expect(sent[0]).toEqual({ op: 'lookup.set', port: 6432, lookup: { role: 'pool_lookup', port: 5432, database: 'postgres' }, password: 'look-pw' })
  })

  it('shows an any-user database with a role placeholder in its address', async () => {
    const crm: DBProxyRoute = { ...stat, name: 'crm', host: '127.0.0.1', port: 5432, database: 'crm', role: '', anyUser: true, users: 3,
      sslmode: 'disable', maxConns: 10, pinning: {} }
    current = ok([{ ...proxy, routes: [crm], lookup: { role: 'pool_lookup', port: 5432 } }])
    ui(<DBProxyTab asset={asset} />)
    const row = await screen.findByTestId('dbproxy-route-crm')
    expect(within(row).getByText(`postgres://<role>@${asset.hostname}:6432/crm`)).toBeInTheDocument()
    expect(within(row).getByText('any user')).toBeInTheDocument()
    expect(within(row).getByText('3 roles connected so far')).toBeInTheDocument()
    expect(within(row).getByText('this server, port 5432')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Clear' })).toBeDisabled()
  })

  it('changes only what changed, and keeps the password unless one is typed', async () => {
    current = ok([proxy])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit shop' }))
    const form = screen.getByTestId('dbproxy-route-form')
    fireEvent.change(within(form).getByLabelText('Server connections'), { target: { value: '30' } })
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(sent).toHaveLength(1))
    expect(sent[0]).toEqual({ op: 'route.edit', port: 6432, route: { name: 'shop', maxConns: 30 } })
  })

  it('removes a database only after a second click', async () => {
    current = ok([proxy])
    ui(<DBProxyTab asset={asset} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Remove shop' }))
    expect(sent).toHaveLength(0)
    fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'route.remove', port: 6432, route: { name: 'shop' } }]))
  })
})

describe('database proxy helpers', () => {
  it('reads servers one a line or by comma, and refuses what is not host:port', () => {
    expect(parseReplicas('a:5432, b\n\n[::1]:5433').replicas).toEqual(['a:5432', 'b', '[::1]:5433'])
    expect(parseReplicas('a; rm -rf /').error).toMatch(/host:port/)
  })
  it('says what went wrong in an answer', () => {
    expect(answerError({ state: 'offline', error: 'gone' })).toBe('gone')
    expect(answerError({ state: 'ok', result: { ok: false, error: 'refused', supported: true, proxies: [] } })).toBe('refused')
    expect(answerError({ state: 'ok', result: { ok: true, supported: true, proxies: [] } })).toBeNull()
  })
})
