/*
 * Backup destinations: an organization's own S3-compatible buckets and SMB
 * shares that database backups can be sent to (backup_targets.go). Here
 * rather than in live.ts, which every page loads. Live only: a sample
 * bucket shown as if real would invite sending backups to it.
 */
import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { get, isConfigured, send } from '~/lib/live'

export type TargetKind = 's3' | 'smb'
/** What the S3 form was filled in for; only the endpoint is used to connect. */
export type TargetProvider = 'aws' | 'r2' | 'minio' | 'synology' | 'other' | 'smb'

export interface BackupTarget {
  id: string
  name: string
  kind: TargetKind
  provider: TargetProvider
  /** The S3 endpoint (host[:port]) or the SMB server. */
  endpoint: string
  port: number
  /** The bucket, or the SMB share. */
  bucket: string
  folder: string
  region: string
  useSSL: boolean
  /** The access key id, or the SMB account. */
  accessKey: string
  domain: string
  /** A share the databases' servers write to themselves, signed in by the control plane. */
  direct?: boolean
  secretSet: boolean
  checkedAt?: string
  checkError: string
  /** Backups with a file there, and schedules sending theirs there. */
  backups: number
  schedules: number
  createdBy: string
  updatedBy: string
  updatedAt: string
}

/** The form. secret left out or blank keeps the saved one, for the same place only. */
export interface TargetInput {
  name: string
  kind: TargetKind
  provider: TargetProvider
  endpoint: string
  port: number
  bucket: string
  folder: string
  region: string
  useSSL: boolean
  accessKey: string
  domain: string
  direct?: boolean
  secret?: string
}

export interface ProviderChoice {
  value: TargetProvider
  label: string
  /** What the endpoint looks like, for the placeholder. */
  endpoint: string
  hint: string
}

/** The services the form offers by name, each with what tells it apart. */
export const PROVIDERS: ProviderChoice[] = [
  { value: 'aws', label: 'Amazon S3', endpoint: 's3.amazonaws.com',
    hint: 'Use s3.<region>.amazonaws.com for a bucket outside us-east-1, and give the region.' },
  { value: 'r2', label: 'Cloudflare R2', endpoint: '<account id>.r2.cloudflarestorage.com',
    hint: 'An R2 API token with Object Read & Write on this bucket. The region is auto.' },
  { value: 'minio', label: 'MinIO', endpoint: 'minio.internal:9000',
    hint: 'The S3 API port (9000 by default), not the console\'s. Turn TLS off only for a server without a certificate.' },
  { value: 'synology', label: 'Synology', endpoint: 'nas.local:9000',
    hint: 'C2 Object Storage\'s endpoint, or MinIO running on the NAS. For a shared folder on the NAS itself, choose SMB share.' },
  { value: 'other', label: 'Other S3-compatible', endpoint: 's3.example.com',
    hint: 'Backblaze B2, Wasabi, Ceph and the rest: their S3 endpoint and a key for the bucket.' },
  { value: 'smb', label: 'SMB share', endpoint: 'nas.local',
    hint: 'A Windows file share, a Samba server, or a Synology or QNAP shared folder. Signing is required, as Windows and DSM allow by default.' },
]

/** The fields that change when the operator picks a service. */
export function providerDefaults(p: TargetProvider): Partial<TargetInput> {
  switch (p) {
    case 'aws': return { kind: 's3', provider: p, endpoint: 's3.amazonaws.com', region: '', useSSL: true, port: 0, domain: '' }
    case 'r2': return { kind: 's3', provider: p, endpoint: '', region: 'auto', useSSL: true, port: 0, domain: '' }
    case 'smb': return { kind: 'smb', provider: p, endpoint: '', region: '', useSSL: true, port: 445 }
    default: return { kind: 's3', provider: p, endpoint: '', region: '', useSSL: true, port: 0, domain: '' }
  }
}

export const emptyTarget = (): TargetInput => ({
  name: '', kind: 's3', provider: 'aws', endpoint: 's3.amazonaws.com', port: 0, bucket: '', folder: 'argus',
  region: '', useSSL: true, accessKey: '', domain: '', direct: false, secret: '',
})

export const inputOf = (t: BackupTarget): TargetInput => ({
  name: t.name, kind: t.kind, provider: t.provider, endpoint: t.endpoint, port: t.port, bucket: t.bucket,
  folder: t.folder, region: t.region, useSSL: t.useSSL, accessKey: t.accessKey, domain: t.domain, direct: t.direct ?? false, secret: '',
})

/** Where a destination is, as a person would write it (BackupTarget.Where). */
export function whereOf(t: Pick<TargetInput, 'kind' | 'endpoint' | 'bucket' | 'folder'>): string {
  if (t.kind === 'smb') {
    return `\\\\${t.endpoint}\\${t.bucket}${t.folder ? `\\${t.folder.replace(/\//g, '\\')}` : ''}`
  }
  return `${t.endpoint}/${t.bucket}${t.folder ? `/${t.folder}` : ''}`
}

/** The same place: a destination holding backups may change only its name and secret. */
export const samePlace = (a: Pick<TargetInput, 'kind' | 'endpoint' | 'port' | 'bucket' | 'folder'>, b: typeof a) =>
  a.kind === b.kind && a.endpoint.toLowerCase() === b.endpoint.toLowerCase() && (a.port || 0) === (b.port || 0) &&
  a.bucket === b.bucket && a.folder === b.folder

const key = ['backup-targets'] as const

/** Every database's backups view, which lists the destinations by name. */
const backupViews = (q: { queryKey: readonly unknown[] }) => q.queryKey[0] === 'database' && q.queryKey[2] === 'backups'

export const backupTargetsQuery = () =>
  queryOptions({ queryKey: key, queryFn: () => get<BackupTarget[]>('/api/v1/backup-targets'), enabled: isConfigured() })

const body = (t: TargetInput) => ({ ...t, secret: t.secret ? t.secret : undefined })

export function useSaveBackupTarget() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id?: string; input: TargetInput }) => id
      ? send<BackupTarget>('PUT', `/api/v1/backup-targets/${encodeURIComponent(id)}`, body(input))
      : send<BackupTarget>('POST', '/api/v1/backup-targets', body(input)),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: key }); void qc.invalidateQueries({ predicate: backupViews }) },
  })
}

export function useDeleteBackupTarget() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => send<void>('DELETE', `/api/v1/backup-targets/${encodeURIComponent(id)}`),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: key }); void qc.invalidateQueries({ predicate: backupViews }) },
  })
}

/** Checks the form without saving it; with id, a blank secret is the saved one. */
export function testBackupTarget(input: TargetInput, id?: string): Promise<{ ok: true }> {
  return send('POST', `/api/v1/backup-targets/test${id ? `?id=${encodeURIComponent(id)}` : ''}`, body(input))
}
