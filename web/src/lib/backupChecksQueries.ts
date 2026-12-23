import { cancelIntegrityCheck, startIntegrityCheck, verifyBackup } from '~/lib/backupChecks'
import { useBackupMutation } from '~/lib/queries'

/* Mutations for verify and corruption checks; see backupChecks.ts for why they live apart. */

export const useVerifyBackup = () =>
  useBackupMutation((v: { id: string; backupId: string }) => verifyBackup(v.id, v.backupId), (v) => v.id)
export const useStartIntegrityCheck = () =>
  useBackupMutation((v: { id: string }) => startIntegrityCheck(v.id), (v) => v.id)
export const useCancelIntegrityCheck = () =>
  useBackupMutation((v: { id: string; checkId: string }) => cancelIntegrityCheck(v.id, v.checkId), (v) => v.id)
