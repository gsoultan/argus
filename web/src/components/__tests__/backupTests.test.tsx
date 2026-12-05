import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupSettings, BackupsPanel, describeTests, dur, restoreNameOk, suggestName } from '~/components/DatabaseBackups'
import { KIND_PLAIN } from '~/components/BackupKinds'
import { renderWithProviders } from '~/test/render'
import type { BackupSchedule, BackupTest, BackupsView, Database, DatabaseBackup } from '~/types/domain'

/**
 * Test restores in the console: the backups list says which backup is proven
 * to restore and how long it took, a report opens from it, and Settings says
 * when tests run and lets an admin try their checks before saving them.
 */

const live = vi.hoisted(() => ({
  databaseBackups: vi.fn(),
  backupCatalog: vi.fn(),
  backupTest: vi.fn(),
  testBackup: vi.fn(),
  tryBackupChecks: vi.fn(),
  setBackupSchedule: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...live,
}))

vi.mock('@tanstack/react-router', async (orig) => ({
  ...(await orig<typeof import('@tanstack/react-router')>()),
  Link: ({ children }: { children: ReactNode }) => <a>{children}</a>,
}))

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'shop', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const schedule = (over: Partial<BackupSchedule> = {}): BackupSchedule => ({
  databaseId: 'db1', enabled: true, every: 'daily', atHour: 2, atMinute: 0, weekday: 0, destination: 'server', keepLast: 7, keepDays: 0,
  nextRunAt: null, misses: 0, updatedBy: 'ann@example.com', updatedAt: '2026-11-01T00:00:00Z', exists: true,
  testEvery: 'weekly', testHour: 4, testMinute: 0, testWeekday: 0, testChecks: [], ...over,
})

const backup = (id: string, startedAt: string): DatabaseBackup => ({
  id, databaseId: 'db1', startedBy: 'schedule:db1', reason: '', state: 'done', stage: '', detail: '', error: '', destination: 'server',
  onServer: true, onControl: false, bytes: 1 << 30, sha256: '', keyId: 'k', serverVersion: '16.4', dumpVersion: '16.4', verified: true,
  pinned: false, startedAt, finishedAt: startedAt, reportedAt: startedAt,
})

const test = (over: Partial<BackupTest>): BackupTest => ({
  id: 't1', backupId: 'b1', databaseId: 'db1', startedBy: 'schedule:db1', state: 'passed', stage: '', detail: '', error: '',
  scratchName: 'argus_test_0a1b2c3d', scratchDropped: true, restoreMs: 252_000, tables: 41, totalRows: 1_204_311, bytes: 2 << 30,
  report: {
    steps: [{ name: 'Restore', ok: true, ms: 252_000 }],
    checks: [
      { name: 'Every table is there', kind: 'builtin', state: 'ok', value: '41 of 41' },
      { name: 'Paid orders', kind: 'custom', state: 'ok', value: 'true' },
    ],
    tables: null, tablesTotal: 41, indexes: 120, invalidIndexes: 0, warnings: 0, needBytes: 0, freeBytes: 0, sourceBytes: 0,
  },
  startedAt: '2026-11-02T04:00:00Z', finishedAt: '2026-11-02T04:05:00Z', reportedAt: '2026-11-02T04:05:00Z',
  backupStartedAt: '2026-11-02T02:00:00Z', ...over,
})

const view = (over: Partial<BackupsView> = {}): BackupsView => ({
  backups: [backup('b2', '2026-11-03T02:00:00Z'), backup('b1', '2026-11-02T02:00:00Z')],
  running: null, schedule: schedule(), restores: [], level: 'dba', storage: false, staleAfterS: 120,
  tests: [test({ id: 't2', backupId: 'b2', state: 'failed', error: 'orders is missing', restoreMs: 0 }), test({})],
  testing: null, lastGood: test({}), ...over,
})

afterEach(() => vi.clearAllMocks())

describe('test restores', () => {
  it('words the schedule and durations', () => {
    expect(describeTests(schedule())).toBe('test restore every Sunday at 04:00')
    expect(describeTests(schedule({ testEvery: 'after' }))).toBe('test restore after every backup')
    expect(describeTests(schedule({ testEvery: 'off' }))).toBe('no test restores')
    expect(dur(850)).toBe('850 ms')
    expect(dur(252_000)).toBe('4 min 12 s')
    expect(dur(3_780_000)).toBe('1 h 3 min')
  })

  it('shows the last known good, the Tested column and a failure since', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupTest.mockResolvedValue({ ...test({}), report: { ...test({}).report, tables: [{ name: 'public.orders', rows: 900_000, previous: 880_000 }] } })
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('Last known good:')).toBeTruthy()
    expect(screen.getByText('test failed')).toBeTruthy()
    expect(screen.getByText('last known good')).toBeTruthy()
    expect(screen.getByText(/test restore every Sunday at 04:00/)).toBeTruthy()
    expect(screen.getByText(/failed .*orders is missing/)).toBeTruthy()

    fireEvent.click(screen.getByText('restored in 4 min 12 s'))
    expect(await screen.findByText('public.orders')).toBeTruthy()
    expect(live.backupTest).toHaveBeenCalledWith('db1', 't1')
    expect(screen.getByText('Paid orders')).toBeTruthy()
  })

  it('nudges when backups are scheduled and never tested', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'off' }), tests: [], lastGood: null }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findByText('never test-restored on a schedule')).toBeTruthy()
    expect(screen.queryByText('Last known good:')).toBeNull()
  })

  it('tries checks on the live database and saves them with the schedule', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockRejectedValue(new Error('offline'))
    live.tryBackupChecks.mockResolvedValue({ checks: [{ name: 'Paid orders', ok: true, value: 'true' }] })
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByText('Add a check'))
    fireEvent.change(screen.getByLabelText('Check name'), { target: { value: 'Paid orders' } })
    fireEvent.change(screen.getByLabelText('Check SQL'), { target: { value: "SELECT count(*) > 0 FROM orders WHERE state = 'paid'" } })
    fireEvent.click(screen.getByText('Try them on the live database'))
    expect(await screen.findByText('true on the live database now')).toBeTruthy()
    expect(live.tryBackupChecks).toHaveBeenCalledWith('db1', [{ name: 'Paid orders', sql: "SELECT count(*) > 0 FROM orders WHERE state = 'paid'" }])

    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalled())
    expect(live.setBackupSchedule.mock.calls[0]?.[1]).toMatchObject({
      testEvery: 'weekly', testWeekday: 0, testHour: 4,
      testChecks: [{ name: 'Paid orders', sql: "SELECT count(*) > 0 FROM orders WHERE state = 'paid'" }],
    })
  })
})

describe('SQL Server backups', () => {
  const ms: Database = { ...db, engine: 'mssql', port: 1433, dbname: 'Sales', adminUser: '', configPath: '' }

  it('names a restored database as SQL Server allows', () => {
    expect(restoreNameOk('Sales Copy', 'mssql')).toBe(true)
    expect(restoreNameOk('Sales Copy', 'postgres')).toBe(false)
    expect(restoreNameOk('msdb', 'mssql')).toBe(false)
    expect(restoreNameOk(' padded', 'mssql')).toBe(false)
    expect(restoreNameOk('x'.repeat(64), 'mssql')).toBe(false)
    expect(suggestName('Sales DB', 'mssql')).toMatch(/^Sales DB_\d{4}_\d{2}_\d{2}$/)
  })

  it('has no test restores, and words the backup as SQL Server', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'off' }), tests: [], lastGood: null }))
    renderWithProviders(<BackupsPanel database={ms} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findAllByText('Restore')).toBeTruthy()
    expect(screen.queryByText('never test-restored on a schedule')).toBeNull()
    expect(screen.queryByText(/passed a test restore/)).toBeNull()
    fireEvent.click(screen.getByText('Back up now'))
    expect(await screen.findByText(/a copy-only BACKUP DATABASE, so the backups you already take/)).toBeTruthy()
  })

  it('saves a schedule with test restores off and shows no test settings', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'weekly' }) }))
    live.backupCatalog.mockResolvedValue({ keyId: 'k', catalog: { dumpVersion: 'SQL Server 16.0', restoreVersion: 'SQL Server 16.0',
      serverVersion: '16.0.4135.4', freeBytes: 1 << 30, dir: '/var/lib/argus/backups', compression: 'sqlserver' } })
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={ms} />)
    expect(await screen.findByText('16.0.4135.4 · compressed')).toBeTruthy()
    expect(screen.queryByText('Test restores')).toBeNull()
    fireEvent.click(screen.getByLabelText('Scheduled backups'))
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalled())
    expect(live.setBackupSchedule.mock.calls[0]?.[1]).toMatchObject({ testEvery: 'off' })
  })
})

describe('MySQL backups', () => {
  const my: Database = { ...db, engine: 'mysql', port: 3306, dbname: 'Shop', adminUser: '', configPath: '' }

  it('names a restored database as MySQL allows', () => {
    expect(restoreNameOk('Shop_Copy', 'mysql')).toBe(true)
    expect(restoreNameOk('mysql', 'mysql')).toBe(false)
    expect(restoreNameOk('shop.copy', 'mysql')).toBe(false)
    expect(restoreNameOk('trailing ', 'mysql')).toBe(false)
    expect(restoreNameOk('x'.repeat(64), 'mysql')).toBe(true)
    expect(restoreNameOk('x'.repeat(65), 'mysql')).toBe(false)
    expect(suggestName('Shop', 'mysql')).toMatch(/^Shop_\d{4}_\d{2}_\d{2}$/)
  })

  it('names a restored database as ClickHouse allows', () => {
    expect(restoreNameOk('Events copy', 'clickhouse')).toBe(true)
    expect(restoreNameOk('system', 'clickhouse')).toBe(false)
    expect(restoreNameOk('events.copy', 'clickhouse')).toBe(false)
    expect(restoreNameOk('a`b', 'clickhouse')).toBe(false)
    expect(restoreNameOk('x'.repeat(64), 'clickhouse')).toBe(false)
    expect(suggestName('ev.log', 'clickhouse')).toMatch(/^ev_log_\d{4}_\d{2}_\d{2}$/)
  })

  // MySQL took full backups only; incrementals and differentials now copy
  // the binary log, where the server keeps one Argus can use.
  it('offers incrementals only where the binary log allows, and no test restores', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'off' }), tests: [], lastGood: null }))
    live.backupCatalog.mockResolvedValue({ keyId: 'k', catalog: { dumpVersion: 'mysqldump  Ver 8.4.13', restoreVersion: '8.4.13',
      serverVersion: '8.4.13', freeBytes: 1 << 30, dir: '/var/lib/argus/backups', compression: 'zstd',
      physical: false, physicalWhy: 'binary logging is off (log_bin)' } })
    renderWithProviders(<BackupsPanel database={my} level="dba" narrow={false} onBack={() => {}} admin />)
    expect(await screen.findAllByText('Restore')).toBeTruthy()
    expect(screen.queryByText('never test-restored on a schedule')).toBeNull()
    fireEvent.click(screen.getByText('Back up now'))
    expect(await screen.findByText(/mysqldump --single-transaction/)).toBeTruthy()
    expect((await screen.findAllByText('Not on this server: binary logging is off (log_bin)')).length).toBe(2)
  })

  it('backs up the binary log as an incremental', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'off' }), tests: [], lastGood: null }))
    live.backupCatalog.mockResolvedValue({ keyId: 'k', catalog: { dumpVersion: 'mysqldump  Ver 8.4.13', restoreVersion: '8.4.13',
      serverVersion: '8.4.13', freeBytes: 1 << 30, dir: '/var/lib/argus/backups', compression: 'zstd', physical: true } })
    renderWithProviders(<BackupsPanel database={my} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    const incr = await screen.findByLabelText(KIND_PLAIN.incremental)
    await waitFor(() => expect((incr as HTMLInputElement).disabled).toBe(false))
    fireEvent.click(incr)
    expect(await screen.findByText(/mysqlbinlog copies the closed files/)).toBeTruthy()
    expect(screen.getAllByText(/Needs a full that kept its binary log position first/).length).toBeGreaterThan(0)
  })

  // Replacing used to be refused for MySQL, which cannot rename a database;
  // the agent copies the current one to the kept name now, and says so.
  it('replaces the database, saying the current one is copied and kept', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'off' }), tests: [], lastGood: null }))
    renderWithProviders(<BackupsPanel database={my} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click((await screen.findAllByText('Restore'))[0]!)
    expect(await screen.findByText(/Replace Shop/)).toBeTruthy()
    expect(screen.getByText(/MySQL cannot rename a database, so the current one is/)).toBeTruthy()
    expect(screen.getByText(/copied to Shop_before_restore_/)).toBeTruthy()
  })

  it('saves a schedule with differentials and incrementals but no test restores', async () => {
    live.databaseBackups.mockResolvedValue(view({ schedule: schedule({ testEvery: 'weekly' }) }))
    live.backupCatalog.mockResolvedValue({ keyId: 'k', catalog: { dumpVersion: 'mysqldump  Ver 8.4.13', restoreVersion: '8.4.13',
      serverVersion: '8.4.13', freeBytes: 1 << 30, dir: '/var/lib/argus/backups', compression: 'zstd', physical: true } })
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={my} />)
    expect(await screen.findByText('root · socket auth')).toBeTruthy()
    expect(screen.getByText(/on, ROW: incrementals and restores to a moment work/)).toBeTruthy()
    expect(screen.getByLabelText('differential backups')).toBeTruthy()
    expect(screen.getByLabelText('incremental backups')).toBeTruthy()
    expect(screen.queryByText('Test restores')).toBeNull()
    fireEvent.click(screen.getByLabelText('Scheduled backups'))
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalled())
    expect(live.setBackupSchedule.mock.calls[0]?.[1]).toMatchObject({ testEvery: 'off' })
  })
})
