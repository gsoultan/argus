/*
 * The change capture watch's calls and queries (internal/control/cdc_routes.go).
 * Apart from live.ts and queries.ts, which every page loads, so only a
 * database's workspace pays for them.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, post, send } from '~/lib/live'
import type { CDCSettings, CDCView } from '~/types/domain'

const cdcPath = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}/cdc`

/** The calls; an object so tests can stub one. */
export const cdcCalls = {
  /** The watch's last reading: the database's Postgres server, or the SQL Server database itself. */
  read: (id: string): Promise<CDCView> => get(cdcPath(id)),
  /** Reads the server's slots now instead of at the next round. */
  refresh: (id: string): Promise<CDCView> => post<CDCView>(`${cdcPath(id)}/refresh`, {}),
  /** When the watch rings, and the disk guard; an admin's. */
  settings: (id: string, settings: CDCSettings): Promise<CDCView> => send<CDCView>('PUT', `${cdcPath(id)}/settings`, settings),
  /** Stops the bell for one slot for some days; 0 lets it ring again. */
  quiet: (id: string, slot: string, days: number): Promise<CDCView> =>
    post<CDCView>(`${cdcPath(id)}/slots/${encodeURIComponent(slot)}/quiet`, { days }),
}

/** The change capture watch's reading of a database's Postgres server; the watch reads every 5 minutes. */
export const databaseCDCQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'cdc'] as const,
    queryFn: () => cdcCalls.read(id),
    enabled: isConfigured() && enabled,
    refetchInterval: 60_000,
  })

function useCDCMutation<V extends { id: string }>(fn: (v: V) => Promise<CDCView>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSuccess: (srv, v) => qc.setQueryData(['database', v.id, 'cdc'], srv),
  })
}

export const useRefreshCDC = () => useCDCMutation((v: { id: string }) => cdcCalls.refresh(v.id))
export const useSetCDCSettings = () =>
  useCDCMutation((v: { id: string; settings: CDCSettings }) => cdcCalls.settings(v.id, v.settings))
export const useQuietCDCSlot = () =>
  useCDCMutation((v: { id: string; slot: string; days: number }) => cdcCalls.quiet(v.id, v.slot, v.days))
