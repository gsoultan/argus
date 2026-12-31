import { useMutation } from '@tanstack/react-query'
import { cancelBackupTest, cancelRestore, restoreBackup, testBackup, tryBackupChecks, undoRestore } from '~/lib/live'
import { useBackupMutation } from '~/lib/queries'

/* Restores and test restores. Apart from queries.ts, which every page loads, because only the backups page runs them. */

export const useRestoreBackup = () =>
  useBackupMutation(({ id, backupId, ...input }: { id: string; backupId: string } & Parameters<typeof restoreBackup>[2]) =>
    restoreBackup(id, backupId, input), (v) => v.id)
export const useCancelRestore = () =>
  useBackupMutation((v: { id: string; restoreId: string }) => cancelRestore(v.id, v.restoreId), (v) => v.id)
export const useUndoRestore = () =>
  useBackupMutation((v: { id: string; restoreId: string; confirm: string }) => undoRestore(v.id, v.restoreId, v.confirm), (v) => v.id)
export const useTestBackup = () =>
  useBackupMutation((v: { id: string; backupId: string }) => testBackup(v.id, v.backupId), (v) => v.id)
export const useCancelBackupTest = () =>
  useBackupMutation((v: { id: string; testId: string }) => cancelBackupTest(v.id, v.testId), (v) => v.id)
export const useTryBackupChecks = () =>
  useMutation({ mutationFn: (v: { id: string; checks: Parameters<typeof tryBackupChecks>[1] }) => tryBackupChecks(v.id, v.checks) })
