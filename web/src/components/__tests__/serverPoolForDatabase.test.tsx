import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { ServerPoolForDatabase } from '~/components/ServerPoolForDatabase'
import type { DBProxy, DBProxyAnswer, DBProxyRequest } from '~/lib/dbProxyApi'

/*
Database > Pooling once the server has a pool of its own: where the
database is pooled, and a per-database pool moved into the server's pool
without anyone typing its password again.
*/

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

// No router here: the link is a plain anchor.
vi.mock('~/components/links', () => ({
  AnchorLink: ({ children }: { children: React.ReactNode }) => <a href="#pooling">{children}</a>,
}))

const sent: DBProxyRequest[] = []
vi.mock('~/lib/dbProxyApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/dbProxyApi')>()),
  changeDBProxy: async (_: string, req: DBProxyRequest) => {
    sent.push(req)
    return { state: 'ok', result: { ok: true, supported: true, proxies: [] } } satisfies DBProxyAnswer
  },
}))

const stat = { total: 0, idle: 0, inUse: 0, waiting: 0, acquires: 0, waitedMs: 0, timeouts: 0, pinned: 0, maxPinned: 0, pinsRefused: 0 }
const server: DBProxy = { port: 6432, maxClients: 1000, running: true, clients: 0, lookup: { role: 'pool_lookup' }, routes: [
  { ...stat, name: 'crm', host: '127.0.0.1', port: 5432, database: 'crm', role: '', anyUser: true, sslmode: 'disable', maxConns: 20, pinning: {} },
] }

describe('Database > Pooling beside a server pool', () => {
  beforeEach(() => { sent.length = 0 })

  it('says where a pooled database is reached', () => {
    ui(<ServerPoolForDatabase assetId="a1" hostname="db1" database="crm" pools={[]} servers={[server]} />)
    expect(screen.getByTestId('server-pool-for-database')).toHaveTextContent('postgres://<role>@db1:6432/crm')
  })

  it('moves a per-database pool into the server pool, as any user when the pool has a lookup', async () => {
    ui(<ServerPoolForDatabase assetId="a1" hostname="db1" database="shop" pools={[{ port: 6433, role: 'shop_app' }]} servers={[server]} />)
    fireEvent.click(screen.getByRole('button', { name: 'Move into the pool on port 6432' }))
    await waitFor(() => expect(sent).toEqual([{ op: 'pool.adopt', port: 6432, from: 6433, anyUser: true }]))
    expect(await screen.findByText(/remove the pool on port 6433 here/)).toBeInTheDocument()
  })
})
