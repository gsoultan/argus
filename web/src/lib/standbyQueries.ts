import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { isConfigured } from '~/lib/live'
import { changeReplica, pauseStandby, standbyReplay } from '~/lib/standbyApi'
import type { ReplicaPurpose } from '~/types/domain'

function useReplicaMutation<V extends { id: string }, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'replicas'] })
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'cluster'] })
    },
  })
}

/** What a node is for, or a standby's delay. */
export const useChangeReplica = () =>
  useReplicaMutation(({ id, replicaId, ...input }: { id: string; replicaId: string; purpose?: ReplicaPurpose; applyDelayS?: number }) =>
    changeReplica(id, replicaId, input))

/** Pause or resume a standby's replay. */
export const usePauseStandby = () =>
  useReplicaMutation(({ id, replicaId, pause }: { id: string; replicaId: string; pause: boolean }) => pauseStandby(id, replicaId, pause))

/** Where a standby is, from the standby; every 10 s while it is shown. */
export const standbyReplayQuery = (id: string, replicaId: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'replicas', replicaId, 'replay'] as const,
    queryFn: () => standbyReplay(id, replicaId),
    enabled: isConfigured() && enabled,
    refetchInterval: 10_000,
  })
