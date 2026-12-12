import { QueryClient } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'

const live = vi.hoisted(() => ({ switchOrganization: vi.fn(async () => {}) }))
vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  switchOrganization: live.switchOrganization,
}))

const { guardGlobal } = await import('~/lib/guard')
const { meQuery } = await import('~/lib/queries')

/*
 * Hovering the sidebar's Global entry, on the way to About or Fold menu, used
 * to move a super admin out of their organization: the router preloads a
 * link's route on hover, and the Global route's guard switched the session to
 * Global and reloaded the page during that preload. Only following the link
 * may switch.
 */
describe('the Global guard', () => {
  afterEach(() => {
    live.switchOrganization.mockClear()
    vi.unstubAllGlobals()
  })

  function signedInToAnOrganization(): QueryClient {
    const qc = new QueryClient()
    qc.setQueryData(meQuery().queryKey, {
      superAdmin: true,
      org: { slug: 'acme', global: false },
      orgs: [{ slug: 'acme', global: false }, { slug: 'global', global: true }],
    } as never)
    return qc
  }

  it('does not switch to Global when the route is only preloaded', async () => {
    await guardGlobal(signedInToAnOrganization(), true)
    expect(live.switchOrganization).not.toHaveBeenCalled()
  })

  it('switches to Global when the link is followed', async () => {
    const replace = vi.fn()
    vi.stubGlobal('location', { pathname: '/global', search: '', replace })
    void guardGlobal(signedInToAnOrganization(), false)
    await vi.waitFor(() => expect(replace).toHaveBeenCalledWith('/global'))
    expect(live.switchOrganization).toHaveBeenCalledWith('global')
  })
})
