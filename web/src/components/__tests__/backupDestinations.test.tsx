import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupSettings, BackupsPanel } from '~/components/DatabaseBackups'
import { BackupDestinations, TargetForm } from '~/components/BackupDestinations'
import { renderWithProviders } from '~/test/render'
import type { BackupTarget } from '~/lib/backupTargets'
import type { BackupSchedule, BackupsView, Database, DatabaseBackup } from '~/types/domain'

/**
 * Backup destinations: an S3-compatible bucket or an SMB share of the
 * organization's own. A backup picks one; the list names where each backup
 * is; Settings adds, checks and removes them, and never offers to move one
 * that holds backups.
 */

const live = vi.hoisted(() => ({
  databaseBackups: vi.fn(),
  backupCatalog: vi.fn(),
  startBackup: vi.fn(),
  setBackupSchedule: vi.fn(),
  get: vi.fn(),
  send: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...live,
}))

vi.mock('~/components/links', () => ({
  AnchorLink: ({ children }: { children: ReactNode }) => <a href="/settings">{children}</a>,
}))

vi.mock('@tanstack/react-router', async (orig) => ({
  ...(await orig<typeof import('@tanstack/react-router')>()),
  Link: ({ children }: { children: ReactNode }) => <a>{children}</a>,
}))

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'orders', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const schedule = (over: Partial<BackupSchedule> = {}): BackupSchedule => ({
  databaseId: 'db1', enabled: true, every: 'daily', atHour: 2, atMinute: 0, weekday: 0, destination: 'server', keepLast: 7, keepDays: 0,
  nextRunAt: null, misses: 0, updatedBy: 'ann@example.com', updatedAt: '2026-11-01T00:00:00Z', exists: true,
  testEvery: 'off', testHour: 4, testMinute: 0, testWeekday: 0, testChecks: [], ...over,
})

const backup = (id: string, over: Partial<DatabaseBackup> = {}): DatabaseBackup => ({
  id, databaseId: 'db1', startedBy: 'ann@example.com', reason: '', state: 'done', stage: '', detail: '', error: '', destination: 'both',
  onServer: true, onControl: true, bytes: 1 << 30, sha256: '', keyId: 'k', serverVersion: '17.2', dumpVersion: '17.2', verified: true,
  pinned: false, startedAt: '2026-11-05T02:00:00Z', finishedAt: '2026-11-05T02:05:00Z', reportedAt: '2026-11-05T02:05:00Z',
  kind: 'full', format: 'logical', ...over,
})

const nas = { id: 't-nas', name: 'Office NAS', kind: 'smb' as const, provider: 'smb', where: '\\\\nas.local\\backups\\argus' }
const r2 = { id: 't-r2', name: 'Offsite R2', kind: 's3' as const, provider: 'r2', where: 'acct.r2.cloudflarestorage.com/argus-backups/argus' }

const view = (over: Partial<BackupsView> = {}): BackupsView => ({
  backups: [backup('b1', { targetId: 't-nas' })], running: null, schedule: schedule(), restores: [], level: 'dba', storage: false,
  targets: [nas, r2], staleAfterS: 120, tests: [], testing: null, lastGood: null, ...over,
})

const catalog = {
  catalog: { dumpVersion: '17.2', restoreVersion: '17.2', serverVersion: '17.2', freeBytes: 1 << 40, dir: '/var/lib/argus/backups',
    compression: 'zstd', serverMajor: 17, physical: false, summarizeWal: true },
  keyId: 'k',
}

afterEach(() => vi.clearAllMocks())

describe('a share the servers write to themselves', () => {
  const share = (over: Partial<BackupTarget> = {}): BackupTarget => ({
    id: 't-nas', name: 'Office NAS', kind: 'smb', provider: 'smb', endpoint: 'nas.local', port: 445, bucket: 'backups', folder: 'argus',
    region: '', useSSL: true, accessKey: 'argus', domain: '', secretSet: true, checkError: '', backups: 3, schedules: 0,
    createdBy: 'ann@example.com', updatedBy: 'ann@example.com', updatedAt: '2026-11-01T00:00:00Z', ...over,
  })

  it('is off until an admin turns it on, even for one that holds backups', async () => {
    live.send.mockResolvedValue(share({ direct: true }))
    renderWithProviders(<TargetForm target={share()} onClose={() => {}} />)
    const on = screen.getByRole('switch', { name: /Let servers write to it themselves/ }) as HTMLInputElement
    expect(on.checked).toBe(false)
    expect(screen.getByText(/use an account that reaches only the backup folder/)).toBeTruthy()
    fireEvent.click(on)
    fireEvent.click(screen.getByText('Check and save'))
    await waitFor(() => expect(live.send).toHaveBeenCalled())
    expect(JSON.stringify(live.send.mock.calls[0])).toContain('"direct":true')
  })

  it('is not offered for a bucket, which needs no leave', () => {
    renderWithProviders(<TargetForm onClose={() => {}} />)
    expect(screen.queryByRole('switch', { name: /Let servers/ })).toBeNull()
  })
})

describe('backup destinations in the backup forms', () => {
  it('says while it runs that a share is not written to by servers, and why one fell back', async () => {
    const run = (over = {}) => backup('r', { state: 'running', stage: 'uploading', detail: '1 MB of 2 MB', targetId: 't-nas', ...over })
    live.databaseBackups.mockResolvedValue(view({ running: run() }))
    const first = renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText(/does not let servers write to it themselves/)).toBeTruthy()
    first.unmount()
    live.databaseBackups.mockResolvedValue(view({ targets: [{ ...nas, direct: true }, r2],
      running: run({ note: 'Sent through the control plane, not straight from db-01: this server cannot write to nas.local' }) }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText(/this server cannot write to nas.local/)).toBeTruthy()
    expect(screen.queryByText(/does not let servers write/)).toBeNull()
  })

  it('names the destination a backup is kept in', async () => {
    live.databaseBackups.mockResolvedValue(view())
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('server + Office NAS')).toBeTruthy()
  })

  it('says which backups the server sent to the bucket itself', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [backup('a', { targetId: 't-r2', sentFrom: 'server' }), backup('b', { targetId: 't-r2', sentFrom: 'control' })] }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findAllByText('sent straight from the server')).toHaveLength(1)
  })

  it('says when a scheduled backup lost on the way is tried again', async () => {
    const soon = new Date(Date.now() + 5 * 60_000).toISOString()
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ retryAt: soon }), backups: [backup('a', { state: 'failed', error: 'the share went away' })] }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText(/it will be tried again at/)).toBeTruthy()
    expect(await screen.findByText(/^failed; again 5m from now$/)).toBeTruthy()
  })

  it('sends a backup now to the destination picked, even with no control plane storage', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.startBackup.mockResolvedValue(backup('n', { state: 'running' }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    // Off the server is open, because there is somewhere to send it.
    fireEvent.click(await screen.findByText('Both'))
    const picker = (await screen.findAllByLabelText('Off the server, kept in'))[0]!
    // The control plane has no storage: the first destination is chosen.
    expect((picker as HTMLInputElement).value).toBe('Office NAS · SMB share')
    fireEvent.click(picker)
    fireEvent.click(await screen.findByText('Offsite R2 · Cloudflare R2'))
    fireEvent.click(screen.getByText('Back up everything now'))
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1',
      expect.objectContaining({ destination: 'both', target: 't-r2' })))
  })

  it('keeps everything on the server without a destination or storage', async () => {
    live.databaseBackups.mockResolvedValue(view({ targets: [], backups: [] }))
    live.backupCatalog.mockResolvedValue(catalog)
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    const both = (await screen.findByText('Both')).closest('label')!
    expect(both.getAttribute('data-disabled')).toBe('true')
  })

  it('saves the schedule\'s destination', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByLabelText('Off the server'))
    const picker = (await screen.findAllByLabelText('Kept in'))[0]!
    fireEvent.click(picker)
    fireEvent.click(await screen.findByText('Offsite R2 · Cloudflare R2'))
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ destination: 'control', targetId: 't-r2' })))
  })

  // The picker shows the first destination when there is no control plane
  // storage, but Save sent '' (the storage that is not there), and the control
  // plane refused a schedule that looked complete.
  it('saves the destination the picker shows when none was picked by hand', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByLabelText('Off the server'))
    expect(await screen.findByDisplayValue('Office NAS · SMB share')).toBeTruthy()
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ destination: 'control', targetId: 't-nas' })))
  })

  // After a save the form went back to the schedule from before it, with Save
  // lit: pressing it again undid what was just saved.
  it('keeps showing what was saved', async () => {
    let now = schedule()
    // Reading it again takes longer than the save's own answer, as over a network.
    live.databaseBackups.mockResolvedValueOnce(view()).mockImplementation(async () => {
      await new Promise((r) => setTimeout(r, 20))
      return view({ schedule: now })
    })
    live.backupCatalog.mockResolvedValue(catalog)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => (now = { ...now, ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByLabelText('Off the server'))
    fireEvent.click(screen.getByText('Save'))
    // Settled: saved, read again, and the button no longer loading.
    await waitFor(() => expect(live.databaseBackups.mock.calls.length).toBeGreaterThan(1))
    await act(() => new Promise((r) => setTimeout(r, 100)))
    expect(screen.getByText('Save').closest('button')!.disabled).toBe(true)
    expect((screen.getByLabelText('Off the server') as HTMLInputElement).checked).toBe(true)
  })
})

const saved = (over: Partial<BackupTarget> = {}): BackupTarget => ({
  id: 't-nas', name: 'Office NAS', kind: 'smb', provider: 'smb', endpoint: 'nas.local', port: 445, bucket: 'backups', folder: 'argus',
  region: '', useSSL: true, accessKey: 'argus', domain: '', secretSet: true, checkedAt: '2026-12-01T00:00:00Z', checkError: '',
  backups: 0, schedules: 0, createdBy: 'ann@example.com', updatedBy: 'ann@example.com', updatedAt: '2026-12-01T00:00:00Z', ...over,
})

describe('Settings › Backup destinations', () => {
  it('lists each with where it is, and will not delete one that holds backups', async () => {
    live.get.mockResolvedValue([saved({ backups: 3 }), saved({ id: 't2', name: 'Spare', backups: 0, schedules: 0, checkError: 'signing in: access denied' })])
    renderWithProviders(<BackupDestinations canEdit />)
    const row = (await screen.findByText('Office NAS')).closest('tr')!
    expect(within(row).getByText('\\\\nas.local\\backups\\argus')).toBeTruthy()
    expect(within(row).getByText('Delete').closest('button')!.disabled).toBe(true)
    const spare = screen.getByText('Spare').closest('tr')!
    expect(within(spare).getByText('failed')).toBeTruthy()
    expect(within(spare).getByText('Delete').closest('button')!.disabled).toBe(false)
  })

  it('adds a MinIO bucket: fills what the service needs, and saves it with the secret', async () => {
    live.send.mockResolvedValue(saved({ kind: 's3', provider: 'minio' }))
    renderWithProviders(<TargetForm onClose={() => {}} />)
    fireEvent.click(screen.getAllByLabelText('Service')[0]!)
    fireEvent.click(await screen.findByText('MinIO'))
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Lab MinIO' } })
    fireEvent.change(screen.getByLabelText(/^Endpoint/), { target: { value: 'https://minio.lab:9000' } })
    fireEvent.change(screen.getByLabelText(/^Bucket/), { target: { value: 'argus-backups' } })
    fireEvent.change(screen.getByLabelText('Access key id'), { target: { value: 'argus' } })
    fireEvent.change(screen.getByLabelText('Secret access key'), { target: { value: 's3cr3t' } })
    expect(screen.getByText('minio.lab:9000/argus-backups/argus')).toBeTruthy()
    fireEvent.click(screen.getByText('Check and save'))
    await waitFor(() => expect(live.send).toHaveBeenCalledWith('POST', '/api/v1/backup-targets',
      expect.objectContaining({ kind: 's3', provider: 'minio', endpoint: 'minio.lab:9000', bucket: 'argus-backups', secret: 's3cr3t' })))
  })

  it('keeps a destination with backups where it is, and its saved password when left blank', async () => {
    live.send.mockResolvedValue(saved({ backups: 2, name: 'NAS' }))
    renderWithProviders(<TargetForm target={saved({ backups: 2 })} onClose={() => {}} />)
    expect((screen.getByLabelText(/^Server/) as HTMLInputElement).disabled).toBe(true)
    expect((screen.getByLabelText(/^Share/) as HTMLInputElement).disabled).toBe(true)
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'NAS' } })
    fireEvent.click(screen.getByText('Check and save'))
    await waitFor(() => expect(live.send).toHaveBeenCalledWith('PUT', '/api/v1/backup-targets/t-nas',
      expect.objectContaining({ name: 'NAS', secret: undefined })))
  })
})
