import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it } from 'vitest'
import { qk, shareAssets } from '~/lib/queries'
import { logonsKey } from '~/lib/logonsApi'
import type { Asset } from '~/types/domain'

const asset = (id: string, status: string) => ({ id, status }) as unknown as Asset

describe('shareAssets', () => {
  // A server's page refetches the one asset and writes it into every cache
  // under 'assets'. Its sign-ins (['assets', id, 'logons']) share that prefix
  // and hold an object, so the page crashed with "e?.map is not a function".
  it('leaves caches that are not asset lists alone', () => {
    const client = new QueryClient()
    const logons = { platform: 'windows', logons: [], canSignOut: true }
    const outage = { afterMinutes: 15, groups: [] }
    client.setQueryData(logonsKey('a1'), logons)
    client.setQueryData(['assets', 'a1', 'outage-logins'], outage)

    expect(() => shareAssets(client, [asset('a1', 'online')])).not.toThrow()
    expect(client.getQueryData(logonsKey('a1'))).toBe(logons)
    expect(client.getQueryData(['assets', 'a1', 'outage-logins'])).toBe(outage)
  })

  it('writes the fresh reading into every asset list and the asset itself', () => {
    const client = new QueryClient()
    client.setQueryData(qk.assets({}), [asset('a1', 'offline'), asset('a2', 'online')])
    client.setQueryData(qk.asset('a1'), asset('a1', 'offline'))

    shareAssets(client, [asset('a1', 'online')])

    expect(client.getQueryData<Asset[]>(qk.assets({}))?.map((a) => (a as unknown as { status: string }).status))
      .toEqual(['online', 'online'])
    expect((client.getQueryData(qk.asset('a1')) as unknown as { status: string }).status).toBe('online')
  })
})
