import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { ClockFleetCard, ServerClockCard } from '~/components/ClockCard'
import type { ClocksView, ServerClock } from '~/lib/live'
import { theme } from '~/theme'

/**
 * Server clocks: the Servers page's Clocks card and a server's Clock card.
 * A wrong clock is shown with what is wrong, can be put right, and a
 * Production sync waiting for approval can be approved or denied.
 */

const live = vi.hoisted(() => ({
  clocks: vi.fn(),
  syncClock: vi.fn(),
  decideClockSync: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

vi.mock('~/lib/clocks', async (orig) => {
  const real = await orig<typeof import('~/lib/clocks')>()
  Object.assign(real.clocksApi, live)
  return real
})

vi.mock('~/components/links', () => ({
  AnchorLink: ({ children }: { children: ReactNode }) => <a href="/assets">{children}</a>,
}))

const kept = { now: '2026-12-21T10:00:00Z', ntp: true, synced: true, service: 'chronyd', canSync: true }

const clock = (over: Partial<ServerClock>): ServerClock => ({
  assetId: over.hostname ?? 'a', hostname: 'web-01', agent: over.hostname ?? 'web-01', controlHost: false,
  production: false, beat: kept, offsetMs: 120, vsControl: false, at: '2026-12-21T10:00:00Z',
  state: 'ok', words: 'Within 30s of the right time; kept by chronyd.', sync: null, ...over,
})

const fleet: ClocksView = {
  control: { reference: 'https://api.github.com', offsetMs: 20_280_000, checkedAt: '2026-12-21T10:00:00Z', off: true,
    words: "This control plane's clock is 5h38m0s ahead of https://api.github.com." },
  wrong: 2,
  servers: [
    clock({ hostname: 'imp-argus', controlHost: true, state: 'off', offsetMs: 20_280_000,
      words: '5h38m0s ahead of the right time; kept by chronyd.' }),
    clock({ hostname: 'db-01', production: true, state: 'unsynced', beat: { ...kept, ntp: false, synced: false },
      words: 'Network time is off.',
      sync: { id: 's1', hostname: 'db-01', assetHostname: 'db-01', state: 'awaiting_approval', auto: true,
        reason: 'Network time is off.', requestedBy: 'Argus', requestedAt: '2026-12-21T09:59:00Z', message: '',
        commands: [] } }),
    clock({ hostname: 'web-02' }),
    clock({ hostname: 'old-01', state: 'none', beat: null, offsetMs: null }),
  ],
}

function renderIt(node: ReactNode) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MantineProvider theme={theme}>{node}</MantineProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => vi.clearAllMocks())

describe('ClockFleetCard', () => {
  it("lists the wrong clocks, the control plane's own server among them, and says the rest are right", async () => {
    live.clocks.mockResolvedValue(fleet)
    renderIt(<ClockFleetCard canEdit />)
    const rows = await screen.findAllByTestId('clock-row')
    expect(rows.map((r) => r.getAttribute('data-state'))).toEqual(['off', 'unsynced'])
    expect(screen.getByText(/5h38m0s ahead of https:\/\/api.github.com/)).toBeTruthy()
    expect(screen.getByText('control plane')).toBeTruthy()
    expect(screen.getByText(/1 other server has the right time; 1 agent is too old/)).toBeTruthy()
    expect(screen.getByText(/Argus asked to put it right .* waits for an admin/)).toBeTruthy()
  })

  it('puts a clock right, and approves a Production sync', async () => {
    live.clocks.mockResolvedValue(fleet)
    live.syncClock.mockResolvedValue({ ...fleet.servers[1]!.sync!, id: 's2', state: 'queued' })
    live.decideClockSync.mockResolvedValue({ ...fleet.servers[1]!.sync!, state: 'queued' })
    renderIt(<ClockFleetCard canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Put it right' }))
    await waitFor(() => expect(live.syncClock).toHaveBeenCalledWith('imp-argus'))
    fireEvent.click(screen.getByRole('button', { name: 'Approve' }))
    await waitFor(() => expect(live.decideClockSync).toHaveBeenCalledWith('s1', true))
  })

  it('offers nothing to someone who cannot act', async () => {
    live.clocks.mockResolvedValue(fleet)
    renderIt(<ClockFleetCard canEdit={false} />)
    await screen.findAllByTestId('clock-row')
    expect(screen.queryByRole('button')).toBeNull()
  })

  it('stays out of the way while every clock is right', async () => {
    live.clocks.mockResolvedValue({ control: { ...fleet.control!, off: false, offsetMs: 10, words: 'Agrees.' }, wrong: 0,
      servers: [clock({ hostname: 'web-02' })] })
    renderIt(<ClockFleetCard canEdit />)
    await waitFor(() => expect(live.clocks).toHaveBeenCalled())
    expect(screen.queryByTestId('clock-fleet')).toBeNull()
  })
})

describe('ServerClockCard', () => {
  it("shows one server's clock and a Sync now while it is right", async () => {
    live.clocks.mockResolvedValue({ control: null, wrong: 0, servers: [clock({ hostname: 'web-02' })] })
    renderIt(<ServerClockCard assetId="web-02" canEdit />)
    expect(await screen.findByText('Right')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Sync now' })).toBeTruthy()
    expect(live.clocks).toHaveBeenCalledWith('web-02')
  })
})
