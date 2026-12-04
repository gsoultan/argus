/*
 * The database proxies on a server. Live only: against no control plane
 * these do not run and the tab says it needs one.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { changeDBProxy, dbProxies, type DBProxyAnswer, type DBProxyRequest } from '~/lib/dbProxyApi'
import { isConfigured } from '~/lib/live'

const key = (assetId: string) => ['dbproxy', assetId] as const

export const dbProxyQuery = (assetId: string, enabled = true) =>
  queryOptions({
    queryKey: key(assetId),
    queryFn: () => dbProxies(assetId),
    enabled: isConfigured() && enabled,
    // Live counts while a proxy runs; each read asks the agent.
    refetchInterval: (q) => (q.state.data?.result?.proxies.length ? 10_000 : false),
  })

/** A change: its answer carries every proxy after it, so the list is that. */
export function useChangeDBProxy(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (req: DBProxyRequest) => changeDBProxy(assetId, req),
    onSuccess: (ans: DBProxyAnswer) => {
      if (ans.state === 'ok' && ans.result?.ok) qc.setQueryData(key(assetId), ans)
    },
  })
}
