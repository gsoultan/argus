import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupSettings, BackupsPanel } from '~/components/DatabaseBackups'
import { namePatternError, renderBackupName, typeWord } from '~/components/BackupFileName'
import { renderWithProviders } from '~/test/render'
import type { BackupSchedule, BackupsView, Database, DatabaseBackup } from '~/types/domain'

/**
 * File names: a schedule names the copy that leaves the server by a pattern
 * of placeholders ({db} {type} {YYYYMMDD} ...), with a live preview of each
 * kind it takes, and the list shows the name each backup was given.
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

describe('backup file names', () => {
  it('fills each placeholder as the control plane does', () => {
    const at = new Date(2026, 11, 23, 2, 0, 7)
    const v = { db: 'Sales DB', server: 'db1.example.com', engine: 'postgres', type: 'full', id: '0a1b2c3d-4e5f-6789', at }
    expect(renderBackupName('{db}_{type}_{YYYYMMDD}_{HHmmss}', v)).toBe('Sales_DB_full_20261223_020007')
    expect(renderBackupName('{server}/{engine}/{YYYY}-{MM}-{DD}/{YY}{HH}{mm}{ss}-{id}', v)).toBe('db1_example_com/postgres/2026-12-23/26020007-0a1b2c3d')
    expect(renderBackupName('{db}', { ...v, db: '../../etc' })).toBe('etc')
    expect([typeWord('full'), typeWord('differential'), typeWord('incremental'), typeWord('full', true)]).toEqual(['full', 'diff', 'incr', 'part'])
  })

  it('refuses what the control plane refuses', () => {
    expect(namePatternError('')).toBeNull()
    expect(namePatternError('{db}/{YYYY}/{db}_{type}_{YYYYMMDD}_{HHmmss}')).toBeNull()
    expect(namePatternError('{db}_{date}')).toMatch('{date} is not a placeholder')
    expect(namePatternError('../{db}_{YYYYMMDD}')).toMatch('dot')
    expect(namePatternError('/{db}')).toMatch('both sides')
    expect(namePatternError('{db} {YYYYMMDD}')).toMatch('letters')
    expect(namePatternError('nightly')).toMatch('placeholder')
  })

  it('previews each kind the schedule takes, and saves the pattern', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ destination: 'control', targetId: 't-nas', diffEvery: 'daily', diffHour: 3, incrEvery: 'hourly', incrMinute: 30 }) }))
    live.backupCatalog.mockResolvedValue(catalog)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    const field = await screen.findByLabelText('File name')
    fireEvent.change(field, { target: { value: '{db}_{type}_{YYYYMMDD}' } })
    const preview = screen.getByLabelText('File name preview')
    const d = new Date()
    const day = `${d.getFullYear()}${String(d.getMonth() + 1).padStart(2, '0')}${String(d.getDate()).padStart(2, '0')}`
    expect(within(preview).getByText(/In Office NAS, backups taken today/)).toBeTruthy()
    for (const t of ['full', 'diff', 'incr']) expect(within(preview).getByText(`orders_${t}_${day}.argusdump`)).toBeTruthy()
    // A placeholder chip adds itself to the end.
    fireEvent.click(screen.getByLabelText('Add {HHmmss}'))
    expect((field as HTMLInputElement).value).toBe('{db}_{type}_{YYYYMMDD}{HHmmss}')
    expect(within(preview).getByText(`orders_full_${day}020000.argusdump`)).toBeTruthy()
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ namePattern: '{db}_{type}_{YYYYMMDD}{HHmmss}', targetId: 't-nas' })))
  })

  it('will not save a pattern the control plane would refuse', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ destination: 'control', targetId: 't-nas' }) }))
    live.backupCatalog.mockResolvedValue(catalog)
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.change(await screen.findByLabelText('File name'), { target: { value: '{db}_{date}' } })
    expect(screen.getByText('{date} is not a placeholder')).toBeTruthy()
    expect(screen.getByText('Save').closest('button')!.disabled).toBe(true)
  })

  it('shows the name a backup was stored under', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [backup('b1', { targetId: 't-nas', fileName: 'orders_full_20261105_020000.argusdump' })] }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('orders_full_20261105_020000.argusdump')).toBeTruthy()
  })

  it('names a backup started by hand: the schedule\'s pattern to start with, a suggestion or its own for this run', async () => {
    const pattern = '{db}_{type}_{YYYYMMDD}_{HHmmss}'
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ destination: 'control', targetId: 't-nas', namePattern: pattern }) }))
    live.backupCatalog.mockResolvedValue(catalog)
    live.startBackup.mockResolvedValue(backup('n', { state: 'running' }))
    const { unmount } = renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    const dialog = await screen.findByRole('dialog')
    const field = within(dialog).getByLabelText('File name') as HTMLInputElement
    expect(field.value).toBe(pattern)
    expect(within(dialog).getByText(/The schedule's file name. Change it to name this backup only/)).toBeTruthy()
    const preview = within(dialog).getByLabelText('File name preview')
    expect(preview.textContent).toMatch(/In Office NAS, about:orders_full_\d{8}_\d{6}\.argusdump/)
    // Untouched, the control plane uses the schedule's own.
    fireEvent.click(within(dialog).getByText('Back up everything now'))
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1', expect.objectContaining({ namePattern: undefined })))
    unmount()
    live.startBackup.mockClear()

    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    const d2 = await screen.findByRole('dialog')
    fireEvent.click(within(d2).getByText('{db}_manual_{YYYYMMDD}_{HHmmss}'))
    expect(within(d2).getByLabelText('File name preview').textContent).toMatch(/orders_manual_\d{8}_\d{6}\.argusdump/)
    // A placeholder the control plane does not know keeps the button off.
    fireEvent.change(within(d2).getByLabelText('File name'), { target: { value: 'before_upgrade_{date}' } })
    expect(within(d2).getByText('Back up everything now').closest('button')!.disabled).toBe(true)
    fireEvent.change(within(d2).getByLabelText('File name'), { target: { value: 'before_upgrade_' } })
    fireEvent.click(within(d2).getByLabelText('Add {YYYYMMDD}'))
    fireEvent.click(within(d2).getByText('Back up everything now'))
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1', expect.objectContaining({ namePattern: 'before_upgrade_{YYYYMMDD}' })))
  })
})
