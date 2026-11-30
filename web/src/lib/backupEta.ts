import type { BackupTest, BackupsView, DatabaseBackup, DatabaseRestore } from '~/types/domain'
import { scaledExpect } from '~/lib/eta'

/*
Time left for a database's backups, restores and test restores, from what
the backups view already holds (see lib/eta.ts for how it is said).
*/

const took = (a?: string, b?: string) => (a && b ? Date.parse(b) - Date.parse(a) : NaN)

/** The newest finished backup other than `b`: its size and time are the best guide, since backups get faster or smaller as Argus changes how it takes them. */
export function previousBackup(view: BackupsView, b: DatabaseBackup): DatabaseBackup | undefined {
  return view.backups
    .filter((x) => x.state === 'done' && x.id !== b.id && x.finishedAt && x.bytes > 0)
    .sort((x, y) => y.startedAt.localeCompare(x.startedAt))[0]
}

/** A running backup: share done by bytes against the last one, and that one's time. */
export function backupEta(view: BackupsView, b: DatabaseBackup): { fraction: number | null; expectedMs: number | null } {
  const last = previousBackup(view, b)
  if (!last) return { fraction: null, expectedMs: null }
  const ms = took(last.startedAt, last.finishedAt)
  return { fraction: Math.min(0.99, b.bytes / last.bytes), expectedMs: ms > 0 ? ms : null }
}

const sizeOf = (view: BackupsView, backupId: string) => view.backups.find((b) => b.id === backupId)?.bytes

/**
 * A restore: a test restore of the same backup is the measured answer;
 * otherwise earlier restores and test restores, per byte of backup.
 */
export function restoreExpect(view: BackupsView, r: DatabaseRestore): number | null {
  const same = view.tests.find((t) => t.backupId === r.backupId && t.restoreMs > 0)
  if (same) return same.restoreMs
  const runs = [
    ...view.restores.filter((x) => x.state === 'done' && x.id !== r.id)
      .map((x) => ({ ms: took(x.startedAt, x.finishedAt), size: x.backupBytes })),
    ...view.tests.filter((t) => t.restoreMs > 0).map((t) => ({ ms: t.restoreMs, size: sizeOf(view, t.backupId) })),
  ].filter((x) => x.ms > 0)
  return scaledExpect(runs, r.backupBytes)
}

/** A test restore: earlier tests, per byte of the backup each restored, plus their checks. */
export function testExpect(view: BackupsView, t: BackupTest): number | null {
  const runs = view.tests.filter((x) => x.id !== t.id && x.state !== 'running' && x.state !== 'skipped')
    .map((x) => ({ ms: took(x.startedAt, x.finishedAt), size: sizeOf(view, x.backupId) }))
    .filter((x) => x.ms > 0)
  return scaledExpect(runs, sizeOf(view, t.backupId))
}
