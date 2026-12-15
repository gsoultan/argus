import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AgentUpdateCard } from '~/components/AgentUpdate'
import type { AgentUpdateView } from '~/lib/live'
import { theme } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * Taking an agent update back. Cancel used to be offered, and to report
 * "the agent stays on the version it runs", for an update the agent was
 * already installing; it then carried on to the new version, and the card
 * went blank while it did.
 */

const live = vi.hoisted(() => ({
  agentUpdate: vi.fn(),
  requestAgentRestart: vi.fn(),
  requestAgentUpdate: vi.fn(),
  cancelAgentUpdate: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...live,
}))

const asset = { id: 'a1', hostname: 'web-01' } as Asset

const view = (over: Partial<AgentUpdateView>): AgentUpdateView => ({
  hostname: 'web-01', enrolled: true, agentVersion: '1.0.0', agentLastSeenAt: null, activeSessions: 0,
  latest: '1.1.0', consoleVersion: '1.1.0', status: { supported: true, restartable: true }, request: null, ...over,
})

const asked = { id: 'r1', version: '1.1.0', now: false, restart: false, requestedAt: '2026-12-15T11:00:00Z', requestedBy: 'ada@example.com' }

function renderCard() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MantineProvider theme={theme}>
        <AgentUpdateCard asset={asset} canEdit />
      </MantineProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => vi.clearAllMocks())

describe('AgentUpdateCard cancel', () => {
  it('takes back an update that is still waiting', async () => {
    live.agentUpdate.mockResolvedValue(view({
      request: asked,
      status: { supported: true, id: 'r1', from: '1.0.0', target: '1.1.0', state: 'waiting', sessions: 1 },
    }))
    live.cancelAgentUpdate.mockResolvedValue({ status: 'cancelled' })
    renderCard()
    fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(live.cancelAgentUpdate).toHaveBeenCalledWith('a1'))
  })

  it('offers no cancel once the agent is installing, and says why', async () => {
    live.agentUpdate.mockResolvedValue(view({
      request: asked,
      status: { supported: true, id: 'r1', from: '1.0.0', target: '1.1.0', state: 'restarting', message: 'installing 1.1.0' },
    }))
    renderCard()
    expect(await screen.findByText(/This can no longer be cancelled: the agent is installing 1.1.0/)).toBeTruthy()
    expect(screen.getByText(/goes back to 1.0.0 on its own/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull()
  })

  it('says a taken-back update is stopping until the agent has stopped it', async () => {
    live.agentUpdate.mockResolvedValue(view({
      status: { supported: true, id: 'r1', from: '1.0.0', target: '1.1.0', state: 'waiting', sessions: 1 },
    }))
    renderCard()
    expect(await screen.findByText('Stopping the update')).toBeTruthy()
    expect(screen.getByText(/stops at its next check-in/)).toBeTruthy()
  })

  it('says an update that was already installing goes on to its end', async () => {
    live.agentUpdate.mockResolvedValue(view({
      status: { supported: true, id: 'r1', from: '1.0.0', target: '1.1.0', state: 'restarting' },
    }))
    renderCard()
    expect(await screen.findByText('The update is finishing')).toBeTruthy()
    expect(screen.getByText(/already begun installing 1.1.0, which cannot be stopped half way/)).toBeTruthy()
  })
})
