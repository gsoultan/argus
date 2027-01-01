import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupSettings, BackupsPanel } from '~/components/DatabaseBackups'
import { renderWithProviders } from '~/test/render'
import type { BackupSchedule, BackupsView, Database, DatabaseBackup } from '~/types/domain'

/**
 * Selective backups: a Postgres full of the schemas, tables and functions
 * picked. The picker lists what the agent says the database holds; a backup
 * of part of a database says so in the list and restores into a new
 * database only; a schedule can hold a selection when it takes fulls only.
 */

const live = vi.hoisted(() => ({
  databaseBackups: vi.fn(),
  backupCatalog: vi.fn(),
  startBackup: vi.fn(),
  setBackupSchedule: vi.fn(),
  backupObjects: vi.fn(),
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

const objects = {
  schemas: ['app', 'rpt'],
  tables: [{ schema: 'app', name: 'orders' }, { schema: 'app', name: 'customers' }, { schema: 'rpt', name: 'daily' }],
  functions: [{ schema: 'app', name: 'add(integer, integer)' }],
}

const choose = async (label: string, option: string) => {
  fireEvent.click((await screen.findAllByLabelText(label))[0]!)
  fireEvent.click(await screen.findByRole('option', { name: option, hidden: true }))
}

describe('selective backups', () => {
  it('backs up only what is picked, and folds a table into its picked schema', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.backupObjects.mockResolvedValue(objects)
    live.startBackup.mockResolvedValue(backup('n', { state: 'running' }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    fireEvent.click(await screen.findByText('Only what I pick'))
    // Nothing picked yet: nothing to back up.
    expect((await screen.findByText('Pick at least one schema, table or function.'))).toBeTruthy()
    expect(screen.getByText('Back up everything now').closest('button')!.disabled).toBe(true)
    await choose('Tables', 'app.orders')
    await choose('Tables', 'rpt.daily')
    await choose('Schemas, all of them', 'rpt')
    await choose('Functions', 'app.add(integer, integer)')
    const go = await screen.findByText('Back up 1 schema, 1 table, 1 function now')
    fireEvent.click(go)
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'full', format: 'logical',
      selection: { schemas: ['rpt'], tables: [{ schema: 'app', name: 'orders' }], functions: [{ schema: 'app', name: 'add(integer, integer)' }] },
    })))
  })

  it('backs up the whole database unless asked, and never asks the server what it holds', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.startBackup.mockResolvedValue(backup('n', { state: 'running' }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    fireEvent.click(await screen.findByText('Back up everything now'))
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1', expect.objectContaining({ selection: null })))
    expect(live.backupObjects).not.toHaveBeenCalled()
  })

  it('marks a backup of part of the database, and restores it into a new database only', async () => {
    const part = backup('b2', { selection: { tables: [{ schema: 'app', name: 'orders' }] } })
    live.databaseBackups.mockResolvedValue(view({ backups: [part] }))
    live.backupCatalog.mockResolvedValue(catalog)
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('Part: 1 table')).toBeTruthy()
    fireEvent.click(screen.getByText('Restore'))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/so it restores into a new database, never over orders/)).toBeTruthy()
    expect(within(dialog).queryByText('Replace orders')).toBeNull()
  })

  it('keeps a schedule with incrementals whole, and saves a selection otherwise', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ incrEvery: 'daily' }) }))
    live.backupCatalog.mockResolvedValue(catalog)
    const { unmount } = renderWithProviders(<BackupSettings db={db} />)
    expect(await screen.findByText(/Turn them off to back up only part of the database/)).toBeTruthy()
    unmount()

    live.databaseBackups.mockResolvedValue(view())
    live.backupObjects.mockResolvedValue(objects)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByText('Only what I pick'))
    await choose('Schemas, all of them', 'app')
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ selection: { schemas: ['app'], tables: [], functions: [] } })))
  })

  it('excludes tables by keeping them without their rows, in Back up now and in the schedule', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog)
    live.backupObjects.mockResolvedValue(objects)
    live.startBackup.mockResolvedValue(backup('n', { state: 'running' }))
    const { unmount } = renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    fireEvent.click(await screen.findByText('Exclude tables'))
    expect(await screen.findByText('Pick at least one table to exclude.')).toBeTruthy()
    expect(screen.getByText('Back up everything now').closest('button')!.disabled).toBe(true)
    expect(screen.getByText(/stays in the backup, with its columns, indexes, keys and triggers, but none of its rows/)).toBeTruthy()
    await choose('Tables to exclude', 'app.customers')
    await choose('Tables to exclude', 'rpt.daily')
    fireEvent.click(await screen.findByText('Back up now, 2 tables without rows'))
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1', expect.objectContaining({
      kind: 'full', format: 'logical',
      selection: { excludeData: [{ schema: 'app', name: 'customers' }, { schema: 'rpt', name: 'daily' }] },
    })))
    unmount()

    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByText('Exclude tables'))
    await choose('Tables to exclude', 'app.orders')
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ selection: { excludeData: [{ schema: 'app', name: 'orders' }] } })))
  })

  // "Exclude tables" used to be greyed out whenever test restores were on.
  it('excludes tables with test restores on, and offers no pick while they are', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'weekly' }) }))
    live.backupCatalog.mockResolvedValue(catalog)
    live.backupObjects.mockResolvedValue(objects)
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    expect(await screen.findByText(/Turn them off to back up only what you pick/)).toBeTruthy()
    expect(screen.getByText('Only what I pick').closest('label')!.hasAttribute('data-disabled')).toBe(true)
    expect(screen.getByText('Exclude tables').closest('label')!.hasAttribute('data-disabled')).toBe(false)
    fireEvent.click(screen.getByText('Exclude tables'))
    await choose('Tables to exclude', 'app.orders')
    expect(screen.getByText(/left out of the checks too/)).toBeTruthy()
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1', expect.objectContaining({
      testEvery: 'weekly', selection: { excludeData: [{ schema: 'app', name: 'orders' }] },
    })))
  })

  // "02:00" did not say whose 02:00: it is the control plane's zone.
  it('names the time zone the schedule runs in beside each time', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'daily' }), clock: { zone: 'Asia/Jakarta', offsetS: 25200 } }))
    live.backupCatalog.mockResolvedValue(catalog)
    renderWithProviders(<BackupSettings db={db} />)
    expect(await screen.findByText(/time zone, Asia\/Jakarta, UTC\+7/)).toBeTruthy()
    expect(screen.getByText('UTC+7')).toBeTruthy()
    expect(screen.getByLabelText('At (UTC+7)')).toBeTruthy()
  })

  it('marks a backup with tables excluded, naming them on hover, and restores it into a new database only', async () => {
    const part = backup('b2', { selection: { excludeData: [{ schema: 'app', name: 'audit_log' }] } })
    live.databaseBackups.mockResolvedValue(view({ backups: [part] }))
    live.backupCatalog.mockResolvedValue(catalog)
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('Rows excluded: 1 table')).toBeTruthy()
    fireEvent.click(screen.getByText('Restore'))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).queryByText('Replace orders')).toBeNull()
  })
})
