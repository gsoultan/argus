import { queryOptions, useQueryClient } from '@tanstack/react-query'
import { useRef, useState } from 'react'
import { BASE, TOKEN, backupDownloadUrl, dbPath, get, isConfigured } from '~/lib/live'
import { humanizeError } from '~/lib/apiError'
import { backupqk } from '~/lib/queries'
import type { DatabaseBackup, RestoreTarget } from '~/types/domain'

/*
Backups that leave their server, and pg_dump files that arrive from
elsewhere. Apart from live.ts because only the backups page needs it.
*/

/** The other Postgres servers this person may restore onto. */
export const restoreTargetsQuery = (id: string) =>
  queryOptions({ queryKey: ['database', id, 'restore-targets'] as const, queryFn: () => get<RestoreTarget[]>(`${dbPath(id)}/restore-targets`),
    enabled: isConfigured(), staleTime: 30_000 })

/** The pg_dump archive inside a backup, decrypted by the control plane as it is sent. */
export const plainDownloadUrl = (id: string, backupId: string) => `${backupDownloadUrl(id, backupId)}?plain=1`

/**
 * Whether a backup kept only on its server can be read from there now;
 * rejects with why not. A download link that fails would show a page of JSON.
 */
export const checkDownload = (id: string, backupId: string) => get<unknown>(`${dbPath(id)}/backups/${backupId}/download?check=1`)

/** Sends a file as a backup. XMLHttpRequest, because fetch cannot say how much has been sent. */
function sendFile(id: string, file: File, reason: string, onSent: (sent: number) => void, xhr: XMLHttpRequest): Promise<DatabaseBackup> {
  return new Promise((resolve, reject) => {
    const q = new URLSearchParams({ name: file.name, reason })
    xhr.open('POST', `${BASE}${dbPath(id)}/backups/upload?${q}`)
    xhr.withCredentials = true
    xhr.setRequestHeader('Content-Type', 'application/octet-stream')
    if (TOKEN) xhr.setRequestHeader('Authorization', `Bearer ${TOKEN}`)
    xhr.upload.onprogress = (e) => onSent(e.loaded)
    xhr.onload = () => {
      let reply: (DatabaseBackup & { error?: string }) | undefined
      try { reply = JSON.parse(xhr.responseText) as DatabaseBackup & { error?: string } } catch { /* a proxy's page, not ours */ }
      if (xhr.status >= 200 && xhr.status < 300 && reply) resolve(reply)
      else if (xhr.status === 413) reject(new Error('Something between you and Argus (a proxy or tunnel) refuses files this large. Raise its upload limit, or upload from a network that reaches the control plane directly.'))
      else reject(new Error(humanizeError(xhr.status, reply?.error)))
    }
    xhr.onerror = () => reject(new Error('The connection ended before the file was all sent. If it is large, a proxy or tunnel in front of Argus may be limiting uploads.'))
    xhr.onabort = () => reject(new DOMException('stopped', 'AbortError'))
    xhr.send(file)
  })
}

/** Uploading one file: how much is sent, and a way to stop. */
export function useUploadBackup(id: string) {
  const qc = useQueryClient()
  const xhr = useRef<XMLHttpRequest | null>(null)
  const [sent, setSent] = useState<number | null>(null)
  const start = async (file: File, reason: string) => {
    xhr.current = new XMLHttpRequest()
    setSent(0)
    try {
      return await sendFile(id, file, reason, setSent, xhr.current)
    } finally {
      xhr.current = null
      setSent(null)
      void qc.invalidateQueries({ queryKey: backupqk.backups(id) })
    }
  }
  return { start, sent, stop: () => xhr.current?.abort() }
}

/** The first number of a version: 16 of "16.4 (Ubuntu …)", or null. */
export function majorOf(version: string | undefined): number | null {
  const m = /^(\d+)/.exec(version ?? '')
  return m ? Number(m[1]) : null
}

/** What stops a chosen file being a pg_dump custom archive, from its first bytes; null when it is one. */
export function dumpFileProblem(head: Uint8Array): string | null {
  const text = new TextDecoder('latin1').decode(head)
  if (text.startsWith('PGDMP') && head[10] === 1) return null
  if (text.startsWith('ARGUSDUMP')) return 'This is an encrypted Argus backup. Open the database it was taken of and use Restore there: it can go onto another server.'
  if (text.slice(257, 262) === 'ustar') return 'This is a tar-format dump. Make it again in the custom format, with pg_dump -Fc.'
  if (text.startsWith('PGDMP')) return 'This is one file of a directory-format dump. Make the dump again in the custom format, with pg_dump -Fc.'
  return 'This is not a pg_dump custom-format file. A plain .sql dump cannot be restored this way: make it again with pg_dump -Fc (in pgAdmin, Format: Custom).'
}
