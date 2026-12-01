import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { renderRoute } from '~/test/renderRoute'
import { api } from '~/lib/api'
import { EPOCH, assets, currentUser } from '~/lib/seed'
import { answerOf, isUp, reachOf } from '~/components/myservers'
import type { AccessRequest, Asset, User } from '~/types/domain'

/**
 * Servers: what someone who was given servers sees first.
 *
 * The list is whatever the control plane sent -- it narrows it to assignments
 * on the server -- so these assert the page shows that list faithfully, never
 * claims a server works when Argus would refuse it, and always says what to do
 * when there is nothing to show.
 */

const ssh = assets.find((a) => a.protocol !== 'rdp')!
// An agent that checks in holds its tunnel unless a test says otherwise:
// a heartbeat with the tunnel down is Reconnecting, not Online.
const host = (name: string, o: Partial<Asset> = {}): Asset => {
  const a: Asset = {
    ...ssh,
    id: `id-${name}`,
    hostname: `${name}.prod.northwind.id`,
    health: 'reachable',
    hostKeyState: 'pinned',
    agentState: 'healthy',
    principals: ['ops', 'deploy'],
    ...o,
  }
  return { ...a, tunnelConnected: 'tunnelConnected' in o ? o.tunnelConnected : a.agentState === 'healthy' && a.health !== 'unreachable' }
}

const MINE = [
  host('web-01'),
  host('db-02', { health: 'unreachable' }),
  host('pay-03', { hostKeyState: 'changed' }),
]

function signedInAs(role: User['role'], list: Asset[] = MINE, approved: AccessRequest[] = []) {
  vi.spyOn(api, 'me').mockResolvedValue({ ...currentUser, role })
  vi.spyOn(api, 'assets').mockResolvedValue(list)
  vi.spyOn(api, 'requests').mockResolvedValue(approved)
}

afterEach(() => {
  vi.restoreAllMocks()
  // A layout choice one test made must not reach the next.
  localStorage.clear()
})

describe('the servers someone can reach', () => {
  it('lists exactly what the control plane sent, with a way onto each', async () => {
    signedInAs('operator')
    await renderRoute('/mine')
    const cards = await screen.findAllByRole('heading', { level: 3 })
    // Blocked first, then offline, then by name: what needs someone leads.
    expect(cards.map((c) => c.textContent)).toEqual(['pay-03', 'db-02', 'web-01'])
    // Clicking an account opens the session, rather than a form that asks again.
    const asDeploy = screen.getByRole('link', { name: 'Connect to web-01 as deploy' })
    expect(asDeploy.getAttribute('href')).toBe('/connect?host=web-01.prod.northwind.id&as=deploy&open=true')
    // The card itself opens the first account.
    const open = screen.getByRole('link', { name: 'Connect to web-01' })
    expect(open).toHaveClass('argus-stretch')
    expect(open.getAttribute('href')).toContain('open=true')
  }, 15_000)

  // Argus refuses SSH to a host whose key no longer matches its pin, so a
  // Connect button there would be a control that cannot work.
  it('does not offer to connect to a server Argus will refuse', async () => {
    signedInAs('operator')
    await renderRoute('/mine')
    const card = (await screen.findByRole('heading', { name: 'pay-03' })).closest('.argus-server')!
    expect(within(card as HTMLElement).getByRole('button', { name: 'Open terminal' })).toBeDisabled()
    expect(card).toHaveTextContent(/identity changed/i)
    expect(screen.getByRole('link', { name: 'Connect to web-01' })).toBeInTheDocument()
  })

  it('narrows by name and by status, and undoes it in one press', async () => {
    signedInAs('operator')
    await renderRoute('/mine')
    await screen.findByRole('heading', { name: 'web-01' })

    fireEvent.change(screen.getByRole('textbox', { name: 'Find a server' }), { target: { value: 'nothing-like-this' } })
    expect(await screen.findByText('No server matches.')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Show all servers' }))
    expect(await screen.findAllByRole('heading', { level: 3 })).toHaveLength(3)

    fireEvent.click(screen.getByRole('button', { name: /^Offline \d/ }))
    await waitFor(() =>
      expect(screen.getAllByRole('heading', { level: 3 }).map((c) => c.textContent)).toEqual(['db-02']),
    )
    // A server whose identity changed answers; it is Blocked, not down.
    fireEvent.click(screen.getByRole('button', { name: /^Blocked \d/ }))
    await waitFor(() =>
      expect(screen.getAllByRole('heading', { level: 3 }).map((c) => c.textContent)).toEqual(['pay-03']),
    )
  })

  // The request form can only offer servers the control plane sent, which here
  // is none, so the page names the person who can help instead of a form that
  // would open empty.
  it('tells someone with nothing assigned who can give them access', async () => {
    signedInAs('operator', [])
    await renderRoute('/mine')
    expect(await screen.findByText(/no servers have been given to you yet/i)).toBeInTheDocument()
    expect(screen.getByText(/ask your admin/i)).toBeInTheDocument()
  })

  it('says an administrator is seeing every server, not their assignments', async () => {
    signedInAs('admin')
    await renderRoute('/mine')
    expect(await screen.findByText(/every server, workstation and device in argus/i)).toBeInTheDocument()
  })
})

describe('temporary access', () => {
  const grant = (o: Partial<AccessRequest>): AccessRequest => ({
    id: `r-${Math.random()}`,
    requesterId: currentUser.id,
    assetIds: [],
    justification: 'deploy hotfix',
    durationMinutes: 60,
    createdAt: new Date(EPOCH - 15 * 60_000).toISOString(),
    decidedAt: new Date(EPOCH - 10 * 60_000).toISOString(),
    decidedByEmail: 'tomas.lie@northwind.id',
    decisionNote: null,
    breakGlass: false,
    state: 'approved',
    requesterEmail: currentUser.email,
    assetHostnames: ['batch-09.prod.northwind.id'],
    principal: 'root',
    expiresAt: new Date(EPOCH + 45 * 60_000).toISOString(),
    ...o,
  })

  it('shows my unexpired grants and nobody else’s', async () => {
    signedInAs('operator', MINE, [
      grant({}),
      grant({ requesterEmail: 'someone.else@northwind.id', assetHostnames: ['theirs-01'] }),
      grant({ assetHostnames: ['old-01'], expiresAt: new Date(EPOCH - 60_000).toISOString() }),
      // Already theirs by assignment, so a second card would add nothing.
      grant({ assetHostnames: ['web-01.prod.northwind.id'], principal: 'ops' }),
    ])
    await renderRoute('/mine')
    expect(await screen.findByRole('heading', { name: 'Temporary access' })).toBeInTheDocument()
    const link = screen.getByRole('link', { name: 'Connect to batch-09 as root' })
    expect(link.getAttribute('href')).toBe('/connect?host=batch-09.prod.northwind.id&as=root&open=true')
    expect(screen.queryByText('theirs-01')).not.toBeInTheDocument()
    expect(screen.queryByText('old-01')).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Connect to web-01 as ops' })).toBeInTheDocument()
    expect(screen.getAllByRole('heading', { name: 'web-01' })).toHaveLength(1)
  })
})

describe('asking for more', () => {
  const pending = (email: string): AccessRequest => ({
    id: `r-${email}`,
    requesterId: 'u',
    assetIds: [],
    justification: 'rotating the replica after the failover',
    durationMinutes: 60,
    createdAt: new Date(EPOCH - 5 * 60_000).toISOString(),
    decidedAt: null,
    decidedByEmail: null,
    decisionNote: null,
    breakGlass: false,
    state: 'pending',
    requesterEmail: email,
    assetHostnames: ['batch-09.prod.northwind.id'],
    principal: 'root',
    expiresAt: null,
  })

  // The API refuses an operator's decision, so an Approve button there would
  // be a control that cannot work.
  it('shows an operator their own requests, without buttons they cannot use', async () => {
    signedInAs('operator', MINE, [pending(currentUser.email)])
    await renderRoute('/mine')
    fireEvent.click(await screen.findByRole('link', { name: /ask for access/i }))
    expect(await screen.findByRole('heading', { name: 'My requests' })).toBeInTheDocument()
    expect(await screen.findByText('Waiting for an approver.')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /approve/i })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /deny/i })).not.toBeInTheDocument()
  })

  it('lets an approver decide someone else’s request but not their own', async () => {
    signedInAs('approver', MINE, [pending('someone.else@northwind.id'), pending(currentUser.email)])
    await renderRoute('/approvals')
    expect(await screen.findByRole('heading', { name: 'Approvals' })).toBeInTheDocument()
    expect(await screen.findAllByRole('button', { name: /approve/i })).toHaveLength(1)
    expect(screen.getByText('Waiting for an approver.')).toBeInTheDocument()
  })
})

describe('cards or a table', () => {
  beforeEach(() => localStorage.clear())

  it('shows the same assets as a table, grouped by what needs you, and opens a row in place', async () => {
    signedInAs('admin', [...MINE, host('ok-04'), host('ok-05')])
    await renderRoute('/assets')
    await screen.findByRole('heading', { name: 'web-01' })
    fireEvent.click(screen.getByText('Table'))
    const table = await screen.findByTestId('asset-table', {}, { timeout: 5_000 })
    // Blocked, then offline, first; the rest after.
    const groups = [...table.querySelectorAll('[data-group]')].map((g) => g.getAttribute('data-group'))
    expect(groups.slice(0, 2)).toEqual(['blocked', 'offline'])
    expect(within(table).getByText('pay-03')).toBeInTheDocument()
    expect(within(table).getByText('db-02')).toBeInTheDocument()

    // Search narrows the table exactly as it narrows the cards.
    fireEvent.change(screen.getByRole('textbox', { name: 'Find a server' }), { target: { value: 'db-02' } })
    await waitFor(() => expect(within(screen.getByTestId('asset-table')).getAllByTestId('asset-row')).toHaveLength(1))
    fireEvent.click(within(screen.getByTestId('asset-table')).getByRole('button', { name: /Show more about db-02/ }))
    const detail = screen.getByTestId('asset-row-detail')
    expect(within(detail).getByText('Log in as')).toBeInTheDocument()
    expect(within(detail).getByRole('link', { name: /Connect to db-02 as deploy/ })).toBeInTheDocument()
  }, 15_000)

  it('keeps the choice for next time', async () => {
    signedInAs('admin')
    const first = await renderRoute('/assets')
    await screen.findByRole('heading', { name: 'web-01' })
    fireEvent.click(screen.getByText('Table'))
    await screen.findByTestId('asset-table', {}, { timeout: 5_000 })
    first.unmount()
    // A fresh page, as after signing in again, opens on the table.
    await renderRoute('/assets')
    expect(await screen.findByTestId('asset-table', {}, { timeout: 5_000 })).toBeInTheDocument()
  }, 15_000)
})

describe('the menu follows the role', () => {
  const menu = async () => {
    const nav = await screen.findByRole('navigation', { name: 'Main' })
    await within(nav).findByRole('link', { name: /^assets/i })
    return within(nav).getAllByRole('link').map((l) => l.textContent?.replace(/\d+$/, ''))
  }

  // Asked for in so many words: an ordinary user's console is their servers,
  // the databases and message brokers they were given, their own devices on the
  // staff VPN, and what they did on them.
  it('shows a member Home, Assets, Databases, Brokers, Secrets, My VPN and My sessions', async () => {
    signedInAs('operator')
    await renderRoute('/assets')
    expect(await menu()).toEqual(['Home', 'Assets', 'Databases', 'Brokers', 'Secrets', 'My VPN', 'My sessions'])
    expect(screen.queryByRole('button', { name: /search/i })).not.toBeInTheDocument()
  })

  // Approvals are an approver's job, so they stay theirs.
  it('adds Approvals for an approver', async () => {
    signedInAs('approver')
    await renderRoute('/assets')
    expect(await menu()).toEqual(['Home', 'Approvals', 'Assets', 'Databases', 'Brokers', 'Secrets', 'My VPN', 'My sessions'])
  })

  it('shows an administrator the whole menu', async () => {
    signedInAs('admin')
    await renderRoute('/assets')
    expect(await menu()).toEqual(['Home', 'Approvals', 'Assets', 'Databases', 'Brokers', 'Secrets', 'Websites', 'Network devices', 'VPNs and tunnels', 'WireGuard', 'My VPN',
      'Overview', 'Resources', 'Costs', 'Schedules', 'Console access', 'People', 'Teams', 'Sessions', 'Audit log'])
  })

  it('folds to icons, each named for a screen reader and on hover, and stays folded next time', async () => {
    signedInAs('admin')
    const first = await renderRoute('/assets')
    await menu()
    fireEvent.click(screen.getByTestId('sidebar-fold'))
    await waitFor(() => expect(screen.getByTestId('sidebar')).toHaveAttribute('data-folded'))
    const nav = screen.getByRole('navigation', { name: 'Main' })
    // No visible words, but every entry still has its name.
    expect(within(nav).getByRole('link', { name: 'Assets' })).toBeInTheDocument()
    expect(within(nav).getByRole('link', { name: 'Audit log' })).toBeInTheDocument()
    first.unmount()
    await renderRoute('/assets')
    expect(await screen.findByTestId('sidebar')).toHaveAttribute('data-folded')
  }, 15_000)

  it.each([
    ['/assets/add', 'auditor'], ['/audit', 'operator'], ['/settings', 'operator'],
    ['/teams', 'operator'], ['/assets/id-web-01', 'operator'], ['/websites', 'operator'],
  ] as const)('sends %s to Assets for an %s', async (path, role) => {
    signedInAs(role)
    await renderRoute(path)
    expect(await screen.findByRole('heading', { name: 'Assets' })).toBeInTheDocument()
  })

  it.each(['/mine', '/coverage', '/requests'] as const)('keeps the old address %s working', async (path) => {
    signedInAs('admin')
    await renderRoute(path)
    expect(await screen.findByRole('heading', { name: /Assets|Approvals/ })).toBeInTheDocument()
  })
})

describe('connecting from a card', () => {
  const online = [host('web-01', { tunnelConnected: true })]

  it('arrives with the account already chosen', async () => {
    signedInAs('operator', online)
    await renderRoute('/connect?host=web-01.prod.northwind.id&as=deploy')
    expect(await screen.findByRole('radio', { name: /^deploy/ })).toBeChecked()
  })

  // Only a preselection: an account the server does not list for this person
  // falls back to one it does, rather than being sent to the control plane.
  it('drops an account the server does not offer', async () => {
    signedInAs('operator', online)
    await renderRoute('/connect?host=web-01.prod.northwind.id&as=root')
    expect(await screen.findByRole('radio', { name: /^ops/ })).toBeChecked()
  })
})

describe('reachOf', () => {
  it('counts a connected agent as online even when the gateway cannot reach the host', () => {
    expect(reachOf(host('x', { health: 'unreachable', tunnelConnected: true }))).toBe('online')
  })
  it('puts a changed key ahead of everything else for SSH', () => {
    expect(reachOf(host('x', { hostKeyState: 'changed', tunnelConnected: true }))).toBe('blocked')
  })
  it('does not apply SSH host keys to Remote Desktop', () => {
    expect(reachOf(host('x', { protocol: 'rdp', hostKeyState: 'changed' }))).toBe('online')
  })
  // health is written "reachable" when an asset is added and nothing probes
  // it after, so it must never make a silent server look online.
  it('calls a server offline once its agent stops checking in, whatever health says', () => {
    expect(reachOf(host('x', { agentState: 'stale', health: 'reachable' }))).toBe('offline')
  })
  it('does not guess for a server with no agent', () => {
    expect(reachOf(host('x', { agentState: 'absent', health: 'reachable' }))).toBe('unknown')
  })
  // From a control plane too old to say whether the tunnel is held, the
  // heartbeat is all there is.
  it('counts a heartbeating agent as online on an older control plane, and slow when it was seen degraded', () => {
    expect(reachOf(host('x', { agentState: 'healthy', tunnelConnected: undefined }))).toBe('online')
    expect(reachOf(host('x', { agentState: 'healthy', health: 'degraded', tunnelConnected: undefined }))).toBe('slow')
  })
  // Regression: a server whose agent kept checking in while its tunnel was
  // down read Online on its page and in the list, while the Connect drawer
  // said it was offline "since just now". Both are wrong: it is reconnecting.
  it('calls a heartbeating agent with its tunnel down reconnecting, never online', () => {
    const a = host('x', { agentState: 'healthy', tunnelConnected: false })
    expect(reachOf(a)).toBe('reconnecting')
    expect(answerOf(a)).toBe('reconnecting')
    expect(isUp(reachOf(a))).toBe(false)
  })
  it('lists a silent server and one no agent ever reported from as Offline, never Online', async () => {
    signedInAs('operator', [
      host('up-01'),
      host('gone-02', { agentState: 'stale' }),
      host('bare-03', { agentState: 'absent' }),
    ])
    await renderRoute('/mine')
    await screen.findByRole('heading', { name: 'up-01' })
    fireEvent.click(screen.getByRole('button', { name: /^Online \d/ }))
    await waitFor(() =>
      expect(screen.getAllByRole('heading', { level: 3 }).map((c) => c.textContent)).toEqual(['up-01']),
    )
    // The same word as Home, so the counts agree with its tiles.
    expect(screen.getByRole('button', { name: 'Offline 2' })).toBeInTheDocument()
    expect(screen.queryByText(/No agent|Not answering/)).toBeNull()
    expect(screen.queryByRole('button', { name: /^Blocked/ })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Offline 2' }))
    await waitFor(() =>
      expect(screen.getAllByRole('heading', { level: 3 }).map((c) => c.textContent)).toEqual(['bare-03', 'gone-02']),
    )
  })
})
