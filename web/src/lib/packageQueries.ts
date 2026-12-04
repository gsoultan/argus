import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import {
  assetPackages,
  checkPackages,
  decidePackageRun,
  packageFleet,
  packagePolicy,
  packageRun,
  resumeReleaseUpgrades,
  runFinished,
  savePackagePolicy,
  startPackageRun,
  startPackageRuns,
} from '~/lib/packageApi'
import { followRun } from '~/lib/afterChange'
import { isConfigured, type PackagePolicy, type PackageRun } from '~/lib/live'

const viewKey = (assetId: string) => ['packages', 'asset', assetId] as const
const fleetKey = ['packages', 'fleet'] as const
const policyKey = ['packages', 'policy'] as const
const runKey = (id: string) => ['packages', 'run', id] as const

/**
 * Fast while a look or a run is going, so its steps show as they happen;
 * every 15 s otherwise, so a run asked from elsewhere or a new report shows
 * without a reload. Paused while the browser tab is hidden.
 */
export const assetPackagesQuery = (assetId: string) =>
  queryOptions({
    queryKey: viewKey(assetId),
    queryFn: () => assetPackages(assetId),
    enabled: isConfigured(),
    refetchInterval: (q) => {
      const v = q.state.data
      if (!v) return false
      const moving = v.checking || v.checkAsked || v.runs.some((r) => !runFinished(r.state))
      return moving ? 3_000 : 15_000
    },
  })

export const packageRunQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: runKey(id),
    queryFn: () => packageRun(id),
    enabled: isConfigured() && enabled && id !== '',
    refetchInterval: (q) => (q.state.data && !runFinished(q.state.data.state) ? 3_000 : false),
  })

export const packageFleetQuery = () =>
  queryOptions({
    queryKey: fleetKey,
    queryFn: packageFleet,
    enabled: isConfigured(),
    refetchInterval: (q) => (q.state.data?.some((r) => r.run !== null) ? 5_000 : 120_000),
  })

export const packagePolicyQuery = () =>
  queryOptions({ queryKey: policyKey, queryFn: packagePolicy, enabled: isConfigured() })

function useInvalidate() {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: ['packages'] })
}

/** Follows a run to its end, then every tab reads what it changed again. */
function useFollow() {
  const qc = useQueryClient()
  return (run: PackageRun | undefined) =>
    followRun(qc, run?.assetId, run?.id, () => qc.fetchQuery({ ...packageRunQuery(run?.id ?? ''), staleTime: 0 }), runFinished)
}

export function useCheckPackages(assetId: string) {
  const done = useInvalidate()
  return useMutation({ mutationFn: () => checkPackages(assetId), onSettled: done })
}

export function useStartPackageRun(assetId: string) {
  const done = useInvalidate()
  const follow = useFollow()
  return useMutation({
    mutationFn: (body: Parameters<typeof startPackageRun>[1]) => startPackageRun(assetId, body),
    onSuccess: (run) => follow({ ...run, assetId: run.assetId ?? assetId }),
    onSettled: done,
  })
}

export function useStartPackageRuns() {
  const done = useInvalidate()
  return useMutation({ mutationFn: startPackageRuns, onSettled: done })
}

export function useDecidePackageRun() {
  const done = useInvalidate()
  const follow = useFollow()
  return useMutation({
    mutationFn: (v: { id: string; action: 'approve' | 'deny' | 'cancel'; confirmSelf?: string }) => decidePackageRun(v.id, v.action, v.confirmSelf),
    onSuccess: (run, v) => { if (v.action === 'approve') follow(run) },
    onSettled: done,
  })
}

export function useSavePackagePolicy() {
  const done = useInvalidate()
  return useMutation({ mutationFn: (p: PackagePolicy) => savePackagePolicy(p), onSettled: done })
}

export function useResumeReleaseUpgrades() {
  const done = useInvalidate()
  return useMutation({ mutationFn: resumeReleaseUpgrades, onSettled: done })
}
