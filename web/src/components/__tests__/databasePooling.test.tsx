import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { PoolingPanel, nextPoolPort, type PGPool, type PGPooling } from '~/components/DatabasePooling'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'

// The fixes link to the server's page; no router here.
vi.mock('~/components/links', () => ({
  AnchorLink: ({ children, params }: { children: React.ReactNode; params: { assetId: string } }) => <a href={`/assets/${params.assetId}`}>{children}</a>,
}))

/*
The Pooling panel lists this database's argus-dbproxy pools, sets one up
with the role and its password, and removes one only after a second click.
Everything it changes goes through the agent's admin operations.
*/

const running: PGPool = {
  port: 6432, database: 'shop', role: 'shop_app', maxConns: 20, maxClients: 1000, running: true,
  clients: 140, waiting: 0, total: 12, idle: 4, inUse: 8, acquires: 9000, waitedMs: 0, timeouts: 0,
}

function fakeAdmin(list: PGPooling): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'pooling.setup') return { data: { ...list, pools: [...list.pools, { ...running, port: op.pool!.port }] } }
    if (op.kind === 'pooling.remove') return { data: { ...list, pools: [] } }
    return { data: list }
  }) as Admin
  return { admin, ops }
}

const collect: Collect = async () => ({ cols: [], rows: [] })
const base = { collect, level: 'dba' as const, levels: {}, self: 'me', narrow: false, hostname: 'db1', database: 'shop', pgPort: 5432 }

describe('PoolingPanel', () => {
  it('shows each pool live, with the address applications use', async () => {
    const { admin } = fakeAdmin({ supported: true, pools: [running] })
    ui(<PoolingPanel {...base} admin={admin} />)
    expect(await screen.findByText('shop_app on port 6432')).toBeInTheDocument()
    expect(screen.getByText('postgres://shop_app@db1:6432/shop')).toBeInTheDocument()
    expect(screen.getByText('140 of up to 1000')).toBeInTheDocument()
    expect(screen.getByText('8 busy, 4 idle, of 20')).toBeInTheDocument()
  })

  it('says why pooling is not available on this server', async () => {
    const { admin } = fakeAdmin({ supported: false, why: 'this server does not run systemd, which argus-dbproxy runs under', pools: [] })
    ui(<PoolingPanel {...base} admin={admin} />)
    expect(await screen.findByText(/does not run systemd/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Set up a pool' })).not.toBeInTheDocument()
  })

  it('sets up a pool on the next free port with the role and its password', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [running] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Set up a pool' }))
    fireEvent.change(screen.getByLabelText('Role'), { target: { value: 'reports' } })
    fireEvent.change(screen.getByLabelText('Its password'), { target: { value: 'pw' } })
    fireEvent.click(screen.getByRole('button', { name: 'Set up' }))
    await waitFor(() => expect(ops.some((o) => o.kind === 'pooling.setup')).toBe(true))
    expect(ops.find((o) => o.kind === 'pooling.setup')?.pool).toEqual({ port: 6433, role: 'reports', password: 'pw', maxConns: 20, maxClients: 1000 })
  })

  // Removing drops every application on that port, so it takes a second click.
  it('removes a pool only when asked twice', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [running] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Remove the pool on port 6432' }))
    expect(ops.some((o) => o.kind === 'pooling.remove')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.remove')?.pool).toEqual({ port: 6432 }))
  })

  it('picks a port neither Postgres nor a pool has', () => {
    expect(nextPoolPort(5432, [])).toBe(6432)
    expect(nextPoolPort(6432, [{ ...running, port: 6433 }])).toBe(6434)
  })

  // A database Argus reaches through PgBouncer has PgBouncer on 6432, and the
  // form used to offer 6432 anyway: the agent then refused the port as taken.
  it('does not offer the port of the PgBouncer this database goes through', () => {
    expect(nextPoolPort(5432, [], 6432)).toBe(6433)
  })

  it('starts the setup form beside PgBouncer, and says it runs beside it', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [] })
    ui(<PoolingPanel {...base} admin={admin} poolerPort={6432} />)
    expect(await screen.findByText(/through PgBouncer on port 6432/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Set up a pool' }))
    fireEvent.change(screen.getByLabelText('Role'), { target: { value: 'reports' } })
    fireEvent.change(screen.getByLabelText('Its password'), { target: { value: 'pw' } })
    fireEvent.click(screen.getByRole('button', { name: 'Set up' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.setup')?.pool?.port).toBe(6433))
  })

  it('names the fix for a reason the server can change, with a way to its page', async () => {
    const { admin } = fakeAdmin({ supported: false, reason: 'not_root', why: 'the agent does not run as root here, so it cannot install a service', pools: [] })
    ui(<PoolingPanel {...base} admin={admin} assetId="a1" />)
    expect(await screen.findByText('Pooling can’t run for this database')).toBeInTheDocument()
    expect(screen.getByText(/Run the agent as root/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open the server' })).toHaveAttribute('href', '/assets/a1')
  })

  it('offers no server page for a reason nothing on the server changes', async () => {
    const { admin } = fakeAdmin({ supported: false, reason: 'elsewhere', why: 'argus-dbproxy runs on the database’s own server', pools: [] })
    ui(<PoolingPanel {...base} admin={admin} assetId="a1" />)
    expect(await screen.findByText(/Add that server’s Postgres to Argus/)).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Open the server' })).not.toBeInTheDocument()
  })
})
