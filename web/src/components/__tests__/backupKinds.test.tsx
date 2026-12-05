import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupSettings, BackupsPanel, presetOf } from '~/components/DatabaseBackups'
import { chainOf, restoreSentence, stopAtCheck, stopWindow } from '~/components/BackupKinds'
import { renderWithProviders } from '~/test/render'
import { toLocalInput } from '~/components/DatabasePITR'
import type { BackupCatalog, BackupSchedule, BackupsView, Database, DatabaseBackup } from '~/types/domain'

/**
 * Backup types in the console: full, differential and incremental, each in
 * plain words; a restore is a moment, and Argus says which backups it reads;
 * the schedule starts from presets and saves one rhythm per type.
 */

const live = vi.hoisted(() => ({
  databaseBackups: vi.fn(),
  backupCatalog: vi.fn(),
  startBackup: vi.fn(),
  restoreBackup: vi.fn(),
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
  dbname: 'orders', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const schedule = (over: Partial<BackupSchedule> = {}): BackupSchedule => ({
  databaseId: 'db1', enabled: true, every: 'daily', atHour: 2, atMinute: 0, weekday: 0, destination: 'server', keepLast: 7, keepDays: 0,
  nextRunAt: null, misses: 0, updatedBy: 'ann@example.com', updatedAt: '2026-11-01T00:00:00Z', exists: true,
  testEvery: 'off', testHour: 4, testMinute: 0, testWeekday: 0, testChecks: [], ...over,
})

const backup = (id: string, startedAt: string, over: Partial<DatabaseBackup> = {}): DatabaseBackup => ({
  id, databaseId: 'db1', startedBy: 'schedule:db1', reason: '', state: 'done', stage: '', detail: '', error: '', destination: 'server',
  onServer: true, onControl: false, bytes: 1 << 30, sha256: '', keyId: 'k', serverVersion: '17.2', dumpVersion: '17.2', verified: true,
  pinned: false, startedAt, finishedAt: startedAt, reportedAt: startedAt, kind: 'full', format: 'physical', ...over,
})

// Thursday's full, then Friday's and Saturday's incrementals.
const full = backup('f', '2026-11-05T02:00:00Z', { chainId: 'f' })
const fri = backup('i1', '2026-11-06T02:00:00Z', { kind: 'incremental', baseId: 'f', chainId: 'f', bytes: 1 << 26 })
const sat = backup('i2', '2026-11-07T02:00:00Z', { kind: 'incremental', baseId: 'i1', chainId: 'f', bytes: 1 << 26 })

const view = (over: Partial<BackupsView> = {}): BackupsView => ({
  backups: [sat, fri, full], running: null, schedule: schedule(), restores: [], level: 'dba', storage: false, staleAfterS: 120,
  tests: [], testing: null, lastGood: null, ...over,
})

const catalog = (over: Partial<BackupCatalog> = {}) => ({
  catalog: { dumpVersion: '17.2', restoreVersion: '17.2', serverVersion: '17.2', freeBytes: 1 << 40, dir: '/var/lib/argus/backups',
    compression: 'zstd', serverMajor: 17, physical: true, summarizeWal: true, ...over },
  keyId: 'k',
})

afterEach(() => vi.clearAllMocks())

describe('backup types', () => {
  it('finds the backups a moment needs and says so in plain words', () => {
    const { parts, missing } = chainOf([sat, fri, full], sat)
    expect(parts.map((p) => p.id)).toEqual(['f', 'i1', 'i2'])
    expect(missing).toBe(false)
    expect(restoreSentence(parts, 'orders')).toMatch(/full backup \+ the changes of .* and .* = orders as it was on/)
    // Friday's incremental deleted: Saturday's cannot be restored.
    expect(chainOf([sat, full], sat).missing).toBe(true)
  })

  it('names the preset a schedule is', () => {
    expect(presetOf(schedule())).toBe('daily-full')
    expect(presetOf(schedule({ every: 'weekly', incrEvery: 'daily' }))).toBe('weekly-incr')
    expect(presetOf(schedule({ every: 'weekly', diffEvery: 'daily' }))).toBe('weekly-diff')
    expect(presetOf(schedule({ every: 'weekly', diffEvery: 'daily', incrEvery: 'hourly' }))).toBe('custom')
  })

  it('lists each backup with its type, and the incrementals under their full', async () => {
    live.databaseBackups.mockResolvedValue(view())
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    expect((await screen.findAllByText('Incremental')).length).toBe(2)
    expect(screen.getAllByText('Full').length).toBeGreaterThan(0)
    expect(screen.getAllByText('↳').length).toBe(2)
  })

  it('backs up the changes since the last backup', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog())
    live.startBackup.mockResolvedValue(backup('n', '2026-11-08T02:00:00Z', { state: 'running', kind: 'incremental' }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    fireEvent.click(await screen.findByLabelText('Changes since the last backup'))
    const go = await screen.findByText(/^Back up changes since/)
    await waitFor(() => expect((go.closest('button') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(go)
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1',
      expect.objectContaining({ kind: 'incremental', format: 'physical' })))
  })

  it('greys the types a server cannot take, with the reason', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [backup('l', '2026-11-05T02:00:00Z', { format: 'logical' })] }))
    live.backupCatalog.mockResolvedValue(catalog({ physical: false, physicalWhy: 'needs Postgres 17 or later (this server runs 16)' }))
    renderWithProviders(<BackupsPanel database={db} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    expect((await screen.findAllByText(/needs Postgres 17 or later \(this server runs 16\)/)).length).toBe(2)
    expect((screen.getByLabelText('Changes since the last backup') as HTMLInputElement).disabled).toBe(true)
  })

  it('saves weekly fulls with daily incrementals from the preset', async () => {
    live.databaseBackups.mockResolvedValue(view())
    live.backupCatalog.mockResolvedValue(catalog({ summarizeWal: false }))
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={db} />)
    fireEvent.click(await screen.findByText('Weekly full, daily incremental'))
    expect(await screen.findByText(/turns WAL summaries on/)).toBeTruthy()
    expect(screen.getByText('and everything that builds on them')).toBeTruthy()
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ every: 'weekly', incrEvery: 'daily', diffEvery: 'off' })))
  })
})

describe('SQL Server backup types', () => {
  const ms: Database = { ...db, engine: 'mssql', port: 1433, dbname: 'Sales', adminUser: '', configPath: '' }
  const native = (b: DatabaseBackup) => ({ ...b, format: 'native' as const, serverVersion: '16.0' })
  const msCatalog = (over: Partial<BackupCatalog> = {}) => catalog({ serverMajor: undefined, summarizeWal: false, recoveryModel: 'FULL', ...over })

  it('takes a log backup as the incremental, on the chain', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [native(sat), native(fri), native(full)] }))
    live.backupCatalog.mockResolvedValue(msCatalog())
    live.startBackup.mockResolvedValue(backup('n', '2026-11-08T02:00:00Z', { state: 'running', kind: 'incremental' }))
    renderWithProviders(<BackupsPanel database={ms} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    fireEvent.click(await screen.findByLabelText('Changes since the last backup'))
    expect(await screen.findByText(/BACKUP LOG: what happened since the last backup/)).toBeTruthy()
    const go = await screen.findByText(/^Back up changes since/)
    await waitFor(() => expect((go.closest('button') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(go)
    await waitFor(() => expect(live.startBackup).toHaveBeenCalledWith('db1',
      expect.objectContaining({ kind: 'incremental', format: 'native' })))
  })

  it('says when another tool owns the log, and greys the incremental', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [native(full)] }))
    live.backupCatalog.mockResolvedValue(msCatalog({ logWhy: 'another tool backed up its log on 30 Nov 23:00' }))
    renderWithProviders(<BackupsPanel database={ms} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click(await screen.findByText('Back up now'))
    expect(await screen.findByText(/Not here: another tool backed up its log/)).toBeTruthy()
    expect((screen.getByLabelText('Changes since the last backup') as HTMLInputElement).disabled).toBe(true)
    expect((screen.getByLabelText('Changes since the last full') as HTMLInputElement).disabled).toBe(false)
  })

  it('warns that incrementals put a SIMPLE database in FULL', async () => {
    live.databaseBackups.mockResolvedValue(view({ backups: [], schedule: schedule() }))
    live.backupCatalog.mockResolvedValue(msCatalog({ recoveryModel: 'SIMPLE' }))
    live.setBackupSchedule.mockImplementation(async (_id: string, s: Partial<BackupSchedule>) => ({ ...schedule(), ...s }))
    renderWithProviders(<BackupSettings db={ms} />)
    fireEvent.click(await screen.findByText('Weekly full, daily incremental'))
    expect(await screen.findByText(/is in the SIMPLE recovery model/)).toBeTruthy()
    expect(screen.queryByText(/WAL summaries/)).toBeNull()
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(live.setBackupSchedule).toHaveBeenCalledWith('db1',
      expect.objectContaining({ every: 'weekly', incrEvery: 'daily' })))
  })

  it('stops a log backup\'s restore at a moment inside it (STOPAT)', async () => {
    const chain = [native(sat), native(fri), native(full)]
    const w = stopWindow(chain, chain[0]!)
    expect(w).toEqual({ from: fri.startedAt, to: sat.startedAt })
    expect(stopWindow(chain, chain[2]!)).toBeNull()
    expect(stopWindow([sat, fri, full], sat)).toBeNull()
    expect(stopAtCheck(w!, toLocalInput('2026-11-06T14:30:05Z'))).toEqual({ ok: true, iso: '2026-11-06T14:30:05Z' })
    expect(stopAtCheck(w!, toLocalInput('2026-11-05T14:30:00Z')).ok).toBe(false)

    live.databaseBackups.mockResolvedValue(view({ backups: chain }))
    live.backupCatalog.mockResolvedValue(msCatalog())
    live.restoreBackup.mockResolvedValue({ state: 'running' })
    renderWithProviders(<BackupsPanel database={ms} level="dba" narrow={false} onBack={() => {}} admin />)
    fireEvent.click((await screen.findAllByText('Restore'))[0]!)
    fireEvent.click(await screen.findByLabelText('Stop at an exact moment inside this log backup'))
    const moment = screen.getByLabelText('Moment (your time)')
    const go = () => screen.getByText('Restore into a new database').closest('button') as HTMLButtonElement
    fireEvent.change(moment, { target: { value: toLocalInput('2026-11-01T00:00:00Z') } })
    expect(await screen.findByText(/Pick a moment between/)).toBeTruthy()
    expect(go().disabled).toBe(true)
    fireEvent.change(moment, { target: { value: toLocalInput('2026-11-06T14:30:05Z') } })
    expect(await screen.findByText(/SQL Server replays the log up to this moment/)).toBeTruthy()
    await waitFor(() => expect(go().disabled).toBe(false))
    fireEvent.click(go())
    await waitFor(() => expect(live.restoreBackup).toHaveBeenCalledWith('db1', 'i2',
      expect.objectContaining({ mode: 'new', stopAt: '2026-11-06T14:30:05Z' })))
  })
})
