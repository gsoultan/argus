import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { BackupsPanel } from '~/components/DatabaseBackups'
import { dumpFileProblem } from '~/lib/backupElsewhere'
import { renderWithProviders } from '~/test/render'
import type { BackupSchedule, BackupsView, Database, DatabaseBackup, DatabaseRestore, RestoreTarget } from '~/types/domain'

/**
 * Moving a database between servers with its backups: a restore onto another
 * server, a download pg_restore reads, and a pg_dump file uploaded. The
 * other servers are the ones the control plane says this person may use.
 */

const live = vi.hoisted(() => ({
  databaseBackups: vi.fn(),
  backupCatalog: vi.fn(),
  startBackup: vi.fn(),
  restoreBackup: vi.fn(),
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
  Link: ({ children, to }: { children: ReactNode; to: string }) => <a href={to}>{children}</a>,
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

const other: RestoreTarget = { databaseId: 'db9', hostname: 'db-02', dbname: 'app', port: 5432, label: 'staging', tunnelConnected: true }

const show = (v: BackupsView, admin = true, database = db) => {
  live.databaseBackups.mockResolvedValue(v)
  live.backupCatalog.mockImplementation((id: string) => Promise.resolve(id === 'db9'
    ? { ...catalog, catalog: { ...catalog.catalog, restoreVersion: '16.4' } } : catalog))
  live.get.mockResolvedValue([other])
  renderWithProviders(<BackupsPanel database={database} level="dba" narrow={false} onBack={() => {}} admin={admin} />)
}

describe('restoring onto another server', () => {
  it('creates the database there under its own name, never a replace, and warns of an older pg_restore', async () => {
    live.restoreBackup.mockResolvedValue({ id: 'r1', state: 'running' })
    show(view())
    fireEvent.click(await screen.findByText('Restore'))
    const server = (await screen.findAllByLabelText('Server'))[0]!
    await waitFor(() => expect((server as HTMLInputElement).disabled).toBe(false))
    fireEvent.click(await screen.findByText('Replace orders'))
    fireEvent.click(server)
    fireEvent.click(await screen.findByRole('option', { name: 'db-02 · staging', hidden: true }))
    expect(screen.queryByText('Replace orders')).toBeNull()
    expect((screen.getByLabelText('New database name') as HTMLInputElement).value).toBe('orders')
    expect(await screen.findByText(/made by pg_dump 17, and db-02 has pg_restore 16/)).toBeTruthy()
    fireEvent.click(screen.getByText('Restore into a new database'))
    await waitFor(() => expect(live.restoreBackup).toHaveBeenCalledWith('db1', 'b1',
      expect.objectContaining({ mode: 'new', newName: 'orders', targetDatabaseId: 'db9' })))
  })

  it('sends a backup kept only on its server from there, while its agent is connected', async () => {
    show(view({ backups: [backup('b1', { onControl: false })] }))
    fireEvent.click(await screen.findByText('Restore'))
    const server = (await screen.findAllByLabelText('Server'))[0]!
    await waitFor(() => expect((server as HTMLInputElement).disabled).toBe(false))
    fireEvent.click(server)
    fireEvent.click(await screen.findByRole('option', { name: 'db-02 · staging', hidden: true }))
    expect(await screen.findByText(/sent from db-01 to db-02/)).toBeTruthy()
  })

  it('says why not when that agent is away', async () => {
    show(view({ backups: [backup('b1', { onControl: false })] }), true, { ...db, tunnelConnected: false })
    fireEvent.click(await screen.findByText('Restore'))
    expect(await screen.findByText(/only on db-01, whose agent is not connected/)).toBeTruthy()
    expect((screen.getAllByLabelText('Server')[0] as HTMLInputElement).disabled).toBe(true)
  })

  it('says how a restore ended: where the database is, what was skipped, or why it failed', async () => {
    const ended = (id: string, over: Partial<DatabaseRestore>): DatabaseRestore => ({
      id, backupId: 'b1', databaseId: 'db1', mode: 'new', newName: 'orders', requestedBy: 'ann@example.com', reason: '', state: 'done', stage: '',
      detail: '', error: '', renamedTo: '', keptDropped: false, warnings: 0, createdAt: new Date().toISOString(), finishedAt: new Date().toISOString(),
      reportedAt: new Date().toISOString(), backupStartedAt: '2026-11-05T02:00:00Z', backupBytes: 1, backupReason: '', backupBy: '', dbname: 'orders',
      hostname: 'db-01', targetHostname: 'db-02', ...over })
    show(view({ restores: [
      ended('r1', { createdDatabaseId: 'made', warnings: 1, detail: 'ERROR:  extension "postgis" is not available' }),
      ended('r2', { state: 'failed', newName: 'orders2', error: 'unsupported version (1.16) in file header' }),
      ended('r3', { newName: 'last_week', finishedAt: '2026-11-05T03:00:00Z' }),
    ] }))
    expect(await screen.findByText('Restored into orders on db-02')).toBeTruthy()
    expect(screen.getByText('Open it').closest('a')!.getAttribute('href')).toBe('/databases/made')
    expect(screen.getByText(/1 statement could not be applied.*postgis/)).toBeTruthy()
    expect(screen.getByText('Restore into orders2 on db-02 failed')).toBeTruthy()
    expect(screen.getByText(/unsupported version/)).toBeTruthy()
    expect(screen.queryByText(/last_week/)).toBeNull()
  })
})

describe('files in and out', () => {
  it('downloads for pg_restore or encrypted; a whole-server backup only encrypted', async () => {
    show(view())
    fireEvent.click(await screen.findByText('Download'))
    expect((await screen.findByText('For pg_restore or pgAdmin')).closest('a')!.getAttribute('href')).toMatch(/b1\/download\?plain=1$/)
    expect(screen.getByText('Encrypted').closest('a')!.getAttribute('href')).toMatch(/b1\/download$/)
  })

  // It used to have no Download at all: only a copy kept off the server did.
  it('downloads a backup kept only on its server, and says why when it cannot be read', async () => {
    const went = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    show(view({ backups: [backup('b1', { onControl: false })] }))
    fireEvent.click(await screen.findByText('Download'))
    expect(await screen.findByText(/Kept only on db-01/)).toBeTruthy()
    fireEvent.click(screen.getByText('For pg_restore or pgAdmin'))
    await waitFor(() => expect(went).toHaveBeenCalledTimes(1))
    expect(live.get).toHaveBeenCalledWith('/api/v1/databases/db1/backups/b1/download?check=1')
    expect((went.mock.contexts[0] as HTMLAnchorElement).href).toMatch(/b1\/download\?plain=1$/)

    live.get.mockRejectedValue(new Error('the agent on db-01 is too old'))
    fireEvent.click(screen.getByText('Download'))
    fireEvent.click(await screen.findByText('Encrypted'))
    await waitFor(() => expect(live.get.mock.calls.filter(([p]) => String(p).endsWith('check=1'))).toHaveLength(2))
    await waitFor(() => expect(screen.getByText('Download').closest('button')!.hasAttribute('data-loading')).toBe(false))
    expect(went).toHaveBeenCalledTimes(1)
    went.mockRestore()
  })

  it('offers an upload to admins only', async () => {
    show(view(), false)
    await screen.findByText('Back up now')
    expect(screen.queryByText('Upload a dump')).toBeNull()
  })

  it('refuses a plain SQL file before sending it', async () => {
    show(view())
    fireEvent.click(await screen.findByText('Upload a dump'))
    const file = new File(['--\n-- PostgreSQL database dump\n'], 'mydb.sql')
    fireEvent.change(await screen.findByLabelText('pg_dump file'), { target: { files: [file] } })
    expect(await screen.findByText(/A plain .sql dump cannot be restored this way/)).toBeTruthy()
    expect(screen.getByText('Upload').closest('button')!.disabled).toBe(true)
  })

  it('knows a custom archive from the other formats', () => {
    const b = (s: string, at = 0) => { const a = new Uint8Array(512); a.set([...s].map((c) => c.charCodeAt(0)), at); return a }
    expect(dumpFileProblem(b('PGDMP\x01\x0f\x00\x04\x08\x01\x01'))).toBeNull()
    expect(dumpFileProblem(b('PGDMP\x01\x0f\x00\x04\x08\x03\x01'))).toMatch(/directory-format/)
    expect(dumpFileProblem(b('ustar', 257))).toMatch(/tar-format/)
    expect(dumpFileProblem(b('ARGUSDUMP1'))).toMatch(/encrypted Argus backup/)
  })
})
