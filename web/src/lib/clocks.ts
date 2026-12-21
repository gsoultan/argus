/*
 * Server clocks: the calls, queries and mutations behind the Servers page's
 * Clocks card and a server's Clock card. Apart from live.ts and queries.ts,
 * which every page loads, so only the pages that show a clock pay for them.
 * The types stay in live.ts, where they cost nothing.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, send, type ClockSync, type ClocksView } from '~/lib/live'

/** The calls; an object so tests can stub one. */
export const clocksApi = {
  /** Every server's clock, or one server's when assetId is given. */
  clocks(assetId?: string): Promise<ClocksView> {
    return get<ClocksView>('/api/v1/clocks' + (assetId ? `?asset=${encodeURIComponent(assetId)}` : ''))
  },
  /** Asks for a server's clock to be put right: network time on, clock stepped. */
  syncClock(assetId: string): Promise<ClockSync> {
    return send<ClockSync>('POST', `/api/v1/assets/${encodeURIComponent(assetId)}/clock/sync`)
  },
  decideClockSync(id: string, approve: boolean): Promise<ClockSync> {
    return send<ClockSync>('POST', `/api/v1/clock-syncs/${encodeURIComponent(id)}/${approve ? 'approve' : 'deny'}`)
  },
}

const syncing = (v: ClocksView | undefined) =>
  // servers is checked, not assumed: an answer of another shape (an older
  // control plane, a proxy's error page) must not take the page down with it.
  Array.isArray(v?.servers) && v.servers.some((s) => s.sync && ['queued', 'running'].includes(s.sync.state))

/** Every server's clock, or one server's when assetId is given. */
export const clocksQuery = (assetId?: string) =>
  queryOptions({
    queryKey: ['clocks', assetId ?? ''] as const,
    queryFn: () => clocksApi.clocks(assetId),
    enabled: isConfigured(),
    refetchInterval: (q) => (syncing(q.state.data) ? 5_000 : 60_000),
  })

export function useSyncClock() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (assetId: string) => clocksApi.syncClock(assetId),
    onSettled: () => void qc.invalidateQueries({ queryKey: ['clocks'] }),
  })
}

export function useDecideClockSync() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, approve }: { id: string; approve: boolean }) => clocksApi.decideClockSync(id, approve),
    onSettled: () => void qc.invalidateQueries({ queryKey: ['clocks'] }),
  })
}
