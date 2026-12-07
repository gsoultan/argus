/*
 * What uses each disk's space. Live only: against no control plane these
 * queries do not run and the view says it needs one.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { isConfigured } from '~/lib/live'
import { assetDiskSpace, decideSpaceRun, deleteSpaceFiles, scanDiskSpace, spaceRunFinished } from '~/lib/spaceApi'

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
      const going = v.runs?.some((r) => !spaceRunFinished(r.state) && r.state !== 'awaiting_approval')
      return v.scanning || v.scanAsked || going ? 3_000 : 60_000
    },
  })

export function useScanDiskSpace(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => scanDiskSpace(assetId),
    onSettled: () => void qc.invalidateQueries({ queryKey: viewKey(assetId) }),
  })
}

export function useDeleteSpaceFiles(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { mount: string; paths: string[]; confirm: string }) => deleteSpaceFiles(assetId, body),
    onSettled: () => void qc.invalidateQueries({ queryKey: viewKey(assetId) }),
  })
}

export function useDecideSpaceRun(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; action: 'approve' | 'deny' | 'cancel'; confirmSelf?: string }) =>
      decideSpaceRun(v.id, v.action, v.confirmSelf),
    onSettled: () => void qc.invalidateQueries({ queryKey: viewKey(assetId) }),
  })
}
