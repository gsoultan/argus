import { useCallback } from 'react'
import { queryOptions, useMutation, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { followRun, refreshAfterChange } from '~/lib/afterChange'
import { isConfigured, type PackageRun } from '~/lib/live'
import { runFinished } from '~/lib/packageApi'
import { packageRunQuery } from '~/lib/packageQueries'
import {
  installedSoftware,
  previewSoftware,
  searchSoftware,
  softwareRuns,
  startSoftwareRun,
  undoSoftwareRun,
  checkScript,
  createScript,
  removeScript,
  reviewScript,
  runScript,
  runAndroidApp, runSoftwareFile, startSoftwareBatch,
  softwareFiles,
  uploadSoftwareFile,
  removeSoftwareFile,
  type AppAction,
  saveScriptVersion,
  script,
  scriptRules,
  scripts,
  type ScriptPlatform,
  type ScriptVersionInput,
  type SoftwareItem,
} from '~/lib/softwareApi'

const installedKey = (assetId: string, all: boolean) => ['software', 'installed', assetId, all] as const
const runsKey = (assetId: string) => ['software', 'runs', assetId] as const

/** Asked of the agent while the person looks, so not refetched on a timer. */
export const installedSoftwareQuery = (assetId: string, all: boolean, enabled = true) =>
  queryOptions({
    queryKey: installedKey(assetId, all),
    queryFn: () => installedSoftware(assetId, all),
    enabled: isConfigured() && enabled,
    staleTime: 60_000,
    retry: false,
  })

export const searchSoftwareQuery = (assetId: string, q: string) =>
  queryOptions({
    queryKey: ['software', 'search', assetId, q] as const,
    queryFn: () => searchSoftware(assetId, q),
    enabled: isConfigured() && q.trim().length >= 2,
    staleTime: 5 * 60_000,
    retry: false,
  })

/** Fast while one is going, so its state shows as it changes. */
export const softwareRunsQuery = (assetId: string, enabled = true) =>
  queryOptions({
    queryKey: runsKey(assetId),
    queryFn: () => softwareRuns(assetId),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => (q.state.data?.runs.some((r) => !runFinished(r.state)) ? 3_000 : 60_000),
  })

/** Follows a software run until it ends, then reads again what it changed. */
export function followSoftwareRun(qc: QueryClient, assetId: string, run: PackageRun | undefined) {
  const id = run?.id ?? ''
  followRun(qc, assetId, id, () => qc.fetchQuery({ ...packageRunQuery(id), staleTime: 0 }), runFinished)
}

export function usePreviewSoftware(assetId: string) {
  return useMutation({
    mutationFn: (body: { action: 'install' | 'remove'; items: SoftwareItem[]; purge?: boolean; deleteData?: boolean; startServices?: boolean }) =>
      previewSoftware(assetId, body),
  })
}

export function useUndoSoftwareRun() {
  return useMutation({ mutationFn: (id: string) => undoSoftwareRun(id) })
}

export function useStartSoftwareRun(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (arg: string | { previewId: string; retireDatabases?: string[] }) =>
      typeof arg === 'string' ? startSoftwareRun(assetId, arg) : startSoftwareRun(assetId, arg.previewId, arg.retireDatabases),
    onSuccess: (run) => followSoftwareRun(qc, assetId, run),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['software'] })
      void qc.invalidateQueries({ queryKey: ['packages'] })
    },
  })
}

/**
 * After a run ends, what is installed has changed, and so has what runs
 * there, its free space and its updates: every tab reads again
 * (lib/afterChange.ts), a device's apps among them.
 */
export function useRefreshSoftware(assetId: string) {
  const qc = useQueryClient()
  return useCallback(() => refreshAfterChange(qc, assetId), [qc, assetId])
}

/* ── Install scripts ─────────────────────────────────────────────────────── */

export const scriptsQuery = (enabled = true) =>
  queryOptions({ queryKey: ['software', 'scripts'] as const, queryFn: scripts, enabled: isConfigured() && enabled })

export const scriptQuery = (id: string) =>
  queryOptions({ queryKey: ['software', 'scripts', id] as const, queryFn: () => script(id), enabled: isConfigured() && id !== '' })

export const scriptRulesQuery = (platform: ScriptPlatform) =>
  queryOptions({ queryKey: ['software', 'script-rules', platform] as const, queryFn: () => scriptRules(platform),
    enabled: isConfigured(), staleTime: Infinity })

function useScriptMutation<V, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({ mutationFn: (v: V) => fn(v), onSettled: () => void qc.invalidateQueries({ queryKey: ['software'] }) })
}

export const useCreateScript = () => useScriptMutation(createScript)
export const useSaveScriptVersion = () =>
  useScriptMutation((v: { id: string; body: ScriptVersionInput }) => saveScriptVersion(v.id, v.body))
export const useRemoveScript = () => useScriptMutation((id: string) => removeScript(id))
export const useReviewScript = () =>
  useScriptMutation((v: { versionId: string; accepted: { key: string; reason: string }[]; confirmSelf?: string }) =>
    reviewScript(v.versionId, { accepted: v.accepted, confirmSelf: v.confirmSelf }))
export const useRunScript = (assetId: string) => {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { versionId: string; action: 'install' | 'uninstall'; params: Record<string, string> }) => runScript(assetId, v),
    onSuccess: (run) => followSoftwareRun(qc, assetId, run),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['software'] })
      void qc.invalidateQueries({ queryKey: ['packages'] })
    },
  })
}
export const useCheckScript = () =>
  useMutation({ mutationFn: (v: Parameters<typeof checkScript>[0]) => checkScript(v) })

/* ── Library files and apps on devices ───────────────────────────────────── */

export const softwareFilesQuery = (platform?: 'android' | 'windows') =>
  queryOptions({ queryKey: ['software', 'files', platform ?? 'all'] as const, queryFn: () => softwareFiles(platform) })

export const useUploadSoftwareFile = () =>
  useScriptMutation((v: { file: File; note: string; name?: string; args?: string }) =>
    uploadSoftwareFile(v.file, v.note, { name: v.name, args: v.args }))
export const useRemoveSoftwareFile = () => useScriptMutation((id: string) => removeSoftwareFile(id))

export const useSoftwareBatch = () => {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: Parameters<typeof startSoftwareBatch>[0]) => startSoftwareBatch(v),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['software'] })
      void qc.invalidateQueries({ queryKey: ['packages'] })
    },
  })
}

export const useFileInstall = (assetId: string) => {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (fileId: string) => runSoftwareFile(assetId, fileId),
    onSuccess: (run) => followSoftwareRun(qc, assetId, run),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['software'] })
      void qc.invalidateQueries({ queryKey: ['packages'] })
    },
  })
}

export const useAndroidAppRun = (assetId: string) => {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { action: AppAction; fileId?: string; package?: string }) => runAndroidApp(assetId, v),
    onSuccess: (run) => followSoftwareRun(qc, assetId, run),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['software'] })
      void qc.invalidateQueries({ queryKey: ['asset', assetId] })
    },
  })
}
