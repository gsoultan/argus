import { useEffect, useRef } from 'react'
import type { Query, QueryClient } from '@tanstack/react-query'

/*
After a change on a server ends, every tab that shows what it changed reads
again, not only the tab it was started from.

A removal on the Software tab changes what Apps lists, the free space Disks,
Logs and Metrics show, and what Updates offers. Those are read from what
the agent reports, which it sends a few seconds after the change ends (a
facts pass, a disk and a log scan), so they are read again at once and then
a few times over the next minute and a half, until the agent's report has
landed. The installed list is asked of the agent itself, so it is read once.

The run is followed from where it was started, whichever tab is open when
it ends: leaving the Software tab for Apps while a removal runs still
refreshes Apps when it is done. Runs started elsewhere (another admin, a
schedule) are noticed by the tab that lists them, by useOnRunsEnded.
*/

/** How long after a change ends the agent's reports are read again. */
export const AGENT_LAG_MS = [5_000, 15_000, 40_000, 90_000] as const

const later = new Map<string, ReturnType<typeof setTimeout>[]>()

/** The queries of assetId that come from what its agent reports. */
const reportedBy = (assetId: string) => (q: Query) => {
  const [a, b, c] = q.queryKey as unknown[]
  if (a === 'asset' && b === assetId) {
    return q.queryKey.length === 2 || c === 'applications' || c === 'system' || c === 'android-apps' || c === 'metrics'
  }
  return (a === 'disks' || a === 'logs' || a === 'packages') && b === 'asset' && c === assetId
}

/** Reads again what a change that just ended on assetId can have moved. */
export function refreshAfterChange(qc: QueryClient, assetId: string) {
  void qc.invalidateQueries({ queryKey: ['software'] })
  void qc.invalidateQueries({ queryKey: ['packages'] })
  const again = () => void qc.invalidateQueries({ predicate: reportedBy(assetId) })
  again()
  for (const t of later.get(assetId) ?? []) clearTimeout(t)
  later.set(assetId, AGENT_LAG_MS.map((ms) => setTimeout(again, ms)))
}

const following = new Set<string>()

/**
 * Follows a run someone just started or approved until it ends, then
 * refreshes. read fetches the run (through the query cache, so its own view
 * updates too); finished says whether a state is an end.
 */
export function followRun<S extends string>(qc: QueryClient, assetId: string | undefined, runId: string | undefined,
  read: () => Promise<{ state: S }>, finished: (s: S) => boolean) {
  if (!assetId || !runId || following.has(runId)) return
  following.add(runId)
  const since = Date.now()
  const look = async () => {
    try {
      if (finished((await read()).state)) {
        following.delete(runId)
        refreshAfterChange(qc, assetId)
        return
      }
    } catch {
      // Not answered this time: look again.
    }
    const age = Date.now() - since
    if (age > 2 * 60 * 60_000) {
      following.delete(runId)
      return
    }
    // Most changes end within minutes; one waiting for approval can wait long.
    setTimeout(() => void look(), age < 10 * 60_000 ? 3_000 : 30_000)
  }
  setTimeout(() => void look(), 3_000)
}

/** The ids of the runs that have ended, for useOnRunsEnded. */
export const endedIds = <R extends { id: string; state: S }, S extends string>(runs: readonly R[] | undefined,
  finished: (s: S) => boolean): string[] | undefined =>
  runs?.filter((r) => finished(r.state)).map((r) => r.id)

const seen = new Map<string, Set<string>>()

/**
 * Calls onEnd when a run in a tab's list has ended since the list was last
 * seen. What was seen is kept per scope, not per mount, so a tab left while
 * a run went and opened again after it ended still refreshes. ended is
 * undefined while the list is loading, which neither counts nor resets.
 */
export function useOnRunsEnded(scope: string, ended: string[] | undefined, onEnd: () => void) {
  const cb = useRef(onEnd)
  cb.current = onEnd
  const key = ended?.join(',')
  useEffect(() => {
    if (ended === undefined) return
    const before = seen.get(scope)
    seen.set(scope, new Set(ended))
    if (before && ended.some((id) => !before.has(id))) cb.current()
    // eslint-disable-next-line react-hooks/exhaustive-deps -- key is ended's content
  }, [scope, key])
}

/** For tests: forget what was seen and followed. */
export function resetAfterChange() {
  seen.clear()
  following.clear()
  for (const ts of later.values()) for (const t of ts) clearTimeout(t)
  later.clear()
}
