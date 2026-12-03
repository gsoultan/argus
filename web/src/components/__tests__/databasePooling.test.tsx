import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { PoolingPanel, autoMaxPinned, connsWarning, formatRules, nextPoolPort, parseRules, suggestPool, type PGPool, type PGPooling, type PGPoolSizing } from '~/components/DatabasePooling'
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
    if (op.kind === 'pooling.edit') return { data: { ...list, pools: list.pools.map((p) => (p.port === op.pool!.port ? { ...p, ...op.pool, password: undefined } : p)) } }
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

  const sizing: PGPoolSizing = { cpus: 8, maxConnections: 200, reserved: 3, inUse: 57, onDatabase: 212 }

  // Server connections: 2 per core, held to half of what Postgres has free.
  // Application connections: 3 times today's, rounded up to a hundred.
  it('suggests sizes from the server and says why', () => {
    const s = suggestPool(sizing, 'hermod_db')
    expect(s.maxConns).toBe(16)
    expect(s.connsWhy).toMatch(/2 per CPU core: this server has 8\. Postgres has 140 free \(200 max, 3 reserved, 57 in use\)/)
    expect(s.maxClients).toBe(700)
    expect(s.clientsWhy).toMatch(/3 × the 212 connections to hermod_db now/)
  })

  it('holds the suggestion to half of what is free, and never below one', () => {
    expect(suggestPool({ ...sizing, inUse: 177 }, 'x').maxConns).toBe(10)
    expect(suggestPool({ ...sizing, inUse: 197 }, 'x').maxConns).toBe(1)
    expect(suggestPool({ ...sizing, inUse: 177 }, 'x').connsWhy).toMatch(/held to half/)
  })

  it('suggests at least 100 application connections for a quiet database', () => {
    const s = suggestPool({ ...sizing, onDatabase: 4 }, 'shop')
    expect(s.maxClients).toBe(100)
    expect(s.clientsWhy).toMatch(/At least 100: shop has 4 connections now/)
  })

  it('warns only past what Postgres has free', () => {
    expect(connsWarning(140, sizing)).toBeUndefined()
    expect(connsWarning(141, sizing)).toMatch(/only 140 connections free/)
    expect(connsWarning(500, undefined)).toBeUndefined()
  })

  it('fills the setup form with the suggestions and their reasons', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [], sizing })
    ui(<PoolingPanel {...base} database="hermod_db" admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Set up a pool' }))
    expect(screen.getByText(/2 per CPU core: this server has 8/)).toBeInTheDocument()
    expect(screen.getAllByText('Suggested')).toHaveLength(2)
    fireEvent.change(screen.getByLabelText('Role'), { target: { value: 'hermod_app' } })
    fireEvent.change(screen.getByLabelText('Its password'), { target: { value: 'pw' } })
    fireEvent.click(screen.getByRole('button', { name: 'Set up' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.setup')?.pool).toMatchObject({ maxConns: 16, maxClients: 700 }))
  })

  // Only what changed is sent, and the form says before saving whether the
  // change is live or restarts the pool.
  it('edits a pool live when only its server connections change', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [{ ...running, reloadable: true }], sizing })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText(/Server connections/), { target: { value: '24' } })
    expect(screen.getByText(/server connections 20 → 24, live/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.edit')?.pool).toEqual({ port: 6432, maxConns: 24 }))
    expect(await screen.findByText('8 busy, 4 idle, of 24')).toBeInTheDocument()
  })

  it('says an edit restarts the pool when it changes application connections or the password', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [{ ...running, reloadable: true }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText(/Application connections/), { target: { value: '1500' } })
    fireEvent.change(screen.getByLabelText('New password for the role'), { target: { value: 'new-pw' } })
    expect(screen.getByText(/application connections 1000 → 1500, the role’s new password, with a restart of the pool/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.edit')?.pool).toEqual({ port: 6432, maxClients: 1500, password: 'new-pw' }))
  })

  // CDC (Hermod's logical replication) cannot go through a transaction pool,
  // so a pool passes replication connections through on Postgres connections
  // of their own. Off unless asked: every client reaches Postgres as the one
  // role, so it lets anyone who can sign in read that role's WAL.
  it('sets up a pool that passes replication through only when asked', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [running] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Set up a pool' }))
    fireEvent.change(screen.getByLabelText('Role'), { target: { value: 'hermod' } })
    fireEvent.change(screen.getByLabelText('Its password'), { target: { value: 'pw' } })
    expect(screen.getByLabelText(/Replication connections/)).toHaveValue('0')
    fireEvent.change(screen.getByLabelText(/Replication connections/), { target: { value: '2' } })
    expect(screen.getByText(/needs the REPLICATION attribute/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Set up' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.setup')?.pool).toEqual(
      { port: 6433, role: 'hermod', password: 'pw', maxConns: 20, maxClients: 1000, replication: 2 }))
  })

  it('shows how many replication connections a pool passes through', async () => {
    const { admin } = fakeAdmin({ supported: true, pools: [{ ...running, replication: 2 }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    expect(await screen.findByText('passes up to 2 replication connections (CDC)')).toBeInTheDocument()
  })

  it('turns replication on in an edit, with a restart of the pool', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [{ ...running, reloadable: true, replication: 0 }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText(/Replication connections/), { target: { value: '1' } })
    expect(screen.getByText(/replication connections 0 → 1, with a restart of the pool/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.edit')?.pool).toEqual({ port: 6432, replication: 1 }))
  })

  // A pool from an older agent cannot reload, so even a server connection
  // change restarts it; the form must not promise "live".
  it('does not promise a live change to a pool that cannot reload', async () => {
    const { admin } = fakeAdmin({ supported: true, pools: [running] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText(/Server connections/), { target: { value: '24' } })
    expect(screen.getByText(/with a restart of the pool/)).toBeInTheDocument()
    expect(screen.getByText(/started by an older agent/)).toBeInTheDocument()
  })

  // A pinned client holds a server connection between transactions; the
  // table says how many are held of how many may be, and the list says who
  // and why, with the backend PID a DBA would act on.
  it('shows who is pinned, why, and what was refused at the cap', async () => {
    const pinned: PGPool = {
      ...running, reloadable: true, pinningKnown: true, pinned: 1, maxPinned: 5, pinsRefused: 2,
      pinnedClients: [{ user: 'shop_app', applicationName: 'flyway', address: '10.0.0.7:51234', since: '2026-12-03T01:00:00Z', reasons: ['advisory lock'], backendPid: 4242 }],
    }
    const { admin } = fakeAdmin({ supported: true, pools: [pinned] })
    ui(<PoolingPanel {...base} admin={admin} />)
    expect(await screen.findByText('1 of 5 pinned')).toBeInTheDocument()
    expect(screen.getByText('2 refused')).toBeInTheDocument()
    expect(screen.getByText('shop_app · flyway')).toBeInTheDocument()
    expect(screen.getByText('advisory lock')).toBeInTheDocument()
    expect(screen.getByText('4242')).toBeInTheDocument()
  })

  it('says pinning is off, or not yet running on a pool from an older agent', async () => {
    const { admin } = fakeAdmin({ supported: true, pools: [{ ...running, pinning: { off: true } }, { ...running, port: 6433 }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    expect(await screen.findByText('off')).toBeInTheDocument()
    expect(screen.getByText('not yet')).toBeInTheDocument()
    expect(screen.queryByText('Pinned applications')).not.toBeInTheDocument()
  })

  it('changes session pinning live, sending only the pinning', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [{ ...running, reloadable: true, pinningKnown: true }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText('Pinned server connections at most'), { target: { value: '4' } })
    fireEvent.change(screen.getByLabelText('Always a session for'), { target: { value: 'app:flyway*\nrole:migrate app:liquibase' } })
    expect(screen.getByText(/session pinning settings, live/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.edit')?.pool).toEqual({
      port: 6432, pinning: { maxPinned: 4, always: [{ applicationName: 'flyway*' }, { user: 'migrate', applicationName: 'liquibase' }] },
    }))
  })

  it('refuses a cap that leaves no connection to share, and turns pinning off', async () => {
    const { admin, ops } = fakeAdmin({ supported: true, pools: [{ ...running, reloadable: true }] })
    ui(<PoolingPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Edit the pool on port 6432' }))
    fireEvent.change(screen.getByLabelText('Pinned server connections at most'), { target: { value: '20' } })
    expect(screen.getByText(/fewer than the 20 server connections/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
    fireEvent.click(screen.getByLabelText('Session pinning'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pooling.edit')?.pool).toEqual({ port: 6432, pinning: { off: true } }))
  })

  it('reads always-session rules as typed, and matches the proxy\'s automatic cap', () => {
    expect(parseRules('app:flyway*\n\n role:migrate app:liquibase ').rules).toEqual([{ applicationName: 'flyway*' }, { user: 'migrate', applicationName: 'liquibase' }])
    expect(parseRules('flyway').error).toMatch(/role:NAME/)
    expect(parseRules('app:fly*way').error).toMatch(/only at the end/)
    expect(formatRules([{ applicationName: 'flyway*' }, { user: 'migrate', applicationName: 'x' }])).toBe('app:flyway*\nrole:migrate app:x')
    expect([autoMaxPinned(20), autoMaxPinned(2), autoMaxPinned(1), autoMaxPinned(3)]).toEqual([5, 1, 1, 1])
  })
})
