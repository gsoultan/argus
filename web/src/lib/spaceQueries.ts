/*
 * What uses each disk's space. Live only: against no control plane these
 * queries do not run and the view says it needs one.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { isConfigured } from '~/lib/live'
import { assetDiskSpace, scanDiskSpace } from '~/lib/spaceApi'

const viewKey = (assetId: string) => ['disk-space', 'asset', assetId] as const

/** Fast while a walk is asked for or going, so it shows as soon as it lands. */
export const assetDiskSpaceQuery = (assetId: string, enabled = true) =>
  queryOptions({
    queryKey: viewKey(assetId),
    queryFn: () => assetDiskSpace(assetId),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => {
      const v = q.state.data
      if (!v) return false
      return v.scanning || v.scanAsked ? 3_000 : 60_000
    },
  })

export function useScanDiskSpace(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => scanDiskSpace(assetId),
    onSettled: () => void qc.invalidateQueries({ queryKey: viewKey(assetId) }),
  })
}
