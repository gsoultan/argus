import { dbPath, post } from '~/lib/live'
import type { BackupTest, IntegrityCheck } from '~/types/domain'

/*
 * Verify and corruption checks, kept out of live.ts so only the backups page
 * downloads them: the first screen is held to a byte budget (e2e/weight.spec.ts).
 */

/** Verifies a backup now: its copies hash to what was recorded, and the engine's own tool reads it to the end. */
export async function verifyBackup(id: string, backupId: string): Promise<BackupTest | { state: 'starting' }> {
  return post(`${dbPath(id)}/backups/${encodeURIComponent(backupId)}/verify`, {})
}

/** Checks the live database for corruption now, with the engine's own checker. */
export async function startIntegrityCheck(id: string): Promise<IntegrityCheck | { state: 'starting' }> {
  return post(`${dbPath(id)}/integrity-checks`, {})
}

export async function cancelIntegrityCheck(id: string, checkId: string): Promise<void> {
  await post(`${dbPath(id)}/integrity-checks/${encodeURIComponent(checkId)}/cancel`, {})
}
