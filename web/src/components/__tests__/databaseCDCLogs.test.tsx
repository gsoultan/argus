import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MongoCDC, MySQLCDCPanel, logReaderStatus, logReaderWho } from '~/components/DatabaseCDCLogs'
import { renderWithProviders } from '~/test/render'
import { cdcCount } from '~/lib/cdc'
import type { CDCLogView, Database } from '~/types/domain'

/**
 * Change capture on MySQL and MongoDB (plans/cdc-watch/design.md, PR 3):
 * neither server remembers its readers, so the panel shows the ones Argus
 * remembers and how long one that went away has left. A MySQL setting
 * opens in the editor, where the database's approval guards it; a MongoDB
 * command runs on the admin database, which the editor does not, so it is
 * only offered to copy.
 */

const live = vi.hoisted(() => ({ databaseCDC: vi.fn(), refreshCDC: vi.fn(), setCDCSettings: vi.fn() }))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

vi.mock('~/lib/cdcApi', async (orig) => {
  const m = await orig<typeof import('~/lib/cdcApi')>()
  Object.assign(m.cdcCalls, { read: live.databaseCDC, refresh: live.refreshCDC, settings: live.setCDCSettings })
  return m
})

const NOW = Date.parse('2026-12-01T08:14:00Z')
const ago = (min: number) => new Date(NOW - min * 60_000).toISOString()

const mysqlDB: Database = {
  id: 'db1', assetId: 'a1', hostname: 'shop-db', engine: 'mysql', host: '127.0.0.1', port: 3306, poolerHost: '', poolerPort: 0,
  dbname: 'shop', adminUser: '', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}
const mongoDB: Database = { ...mysqlDB, id: 'm1', engine: 'mongodb', port: 27017, hostname: 'docs-01' }

const settings = { idleMin: 30, keepGb: 10, fullH: 24, guard: false, guardFullH: 2, guardIdleH: 24, autofix: true, awayPct: 50 }

const myView = (over: Partial<CDCLogView> = {}): CDCLogView => ({
  engine: 'mysql', hostname: 'shop-db', port: 3306, database: 'shop', canSettings: true, settings, watchedAt: ago(1), windowS: 3 * 86400,
  my: {
    version: '8.4.3', mariadb: false, logBin: true, format: 'ROW', rowImage: 'MINIMAL', gtidMode: 'ON', expireSeconds: 3 * 86400,
    replica: false, logReplicaUpdates: false, logs: 12, logsBytes: 3 * 1024 ** 3, readers: [],
  },
  readers: [
    { user: 'repl', host: '10.0.0.4', argusHost: 'shop-db-2', what: 'GTID', firstSeen: ago(60 * 24 * 9), lastSeen: ago(1), here: true },
    { user: 'debezium', host: '10.0.0.9', what: 'GTID', firstSeen: ago(60 * 24 * 20), lastSeen: ago(60 * 40), here: false },
  ],
  problems: [
    { kind: 'away:|debezium|10.0.0.9|GTID', severity: 'warning', title: 'debezium on 10.0.0.9 has not read the binary logs of shop-db for 40 h',
      detail: 'In about 32 h the server removes binary logs it has not read yet.', fix: 'approval', sql: 'SET PERSIST binlog_expire_logs_seconds = 518400;' },
    { kind: 'row-image', severity: 'warning', title: 'The binary log of shop-db keeps minimal row images', detail: 'x', fix: 'approval', sql: "SET PERSIST binlog_row_image = 'FULL';" },
  ],
  ...over,
})

const mongoView = (): CDCLogView => ({
  engine: 'mongodb', hostname: 'docs-01', port: 27017, database: 'shop', canSettings: true, settings, watchedAt: ago(1), windowS: 7200,
  mongo: {
    version: '7.0.14', replicaSet: 'rs0', state: 'PRIMARY', members: 3, oplogMaxBytes: 1024 ** 3, oplogBytes: 900 * 1024 ** 2,
    windowSeconds: 7200, preImages: 0, preImageBytes: 0, readers: [],
  },
  readers: [{ app: 'debezium-orders', user: 'cdc', host: '10.0.0.9', what: 'shop.orders', firstSeen: ago(600), lastSeen: ago(90), here: false }],
  problems: [{ kind: 'away:debezium-orders|cdc|10.0.0.9|shop.orders', severity: 'warning', title: 'debezium-orders on 10.0.0.9 has not read the oplog of docs-01 for 90 min',
    detail: 'x', fix: 'you', sql: 'db.adminCommand({ replSetResizeOplog: 1, size: 2048 })' }],
})

afterEach(() => { vi.clearAllMocks(); vi.useRealTimers() })

describe('MySQL and MongoDB change capture words', () => {
  it('says how long a reader that went away has left, and when its place is gone', () => {
    const r = myView().readers![1]!
    expect(logReaderStatus(myView().readers![0]!, 3 * 86400, 50, NOW)).toEqual({ label: 'Reading', color: 'teal' })
    expect(logReaderStatus(r, 3 * 86400, 50, NOW)).toEqual({ label: '32 h left', color: 'rose' })
    expect(logReaderStatus({ ...r, lastSeen: ago(60 * 10) }, 3 * 86400, 50, NOW)).toEqual({ label: 'Away 10 h', color: 'amber' })
    expect(logReaderStatus({ ...r, lastSeen: ago(60 * 80) }, 3 * 86400, 50, NOW).label).toBe('Place lost')
    // A binary log kept for ever: away, never lost.
    expect(logReaderStatus({ ...r, lastSeen: ago(60 * 800) }, 0, 50, NOW).color).toBe('amber')
  })

  it('names a reader by the Argus server it reads from', () => {
    expect(logReaderWho(myView().readers![0]!)).toBe('repl on shop-db-2')
    expect(logReaderWho({ firstSeen: '', lastSeen: '', here: false })).toBe('A change stream with no name')
  })

  it('counts problems on the rail, but not notes', () => {
    expect(cdcCount(myView(), NOW)).toEqual({ text: '2', tone: 'pending' })
    expect(cdcCount(myView({ problems: [{ kind: 'gtid', severity: 'info', title: 'x', detail: '' }] }), NOW)).toBeUndefined()
  })
})

describe('the MySQL change capture panel', () => {
  const props = { database: mysqlDB, narrow: false, level: 'dba' as const, admin: vi.fn() }

  it('shows the readers Argus remembers, what the server keeps, and opens a fix in the editor', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(NOW)
    live.databaseCDC.mockResolvedValue(myView())
    const onOpenSql = vi.fn()
    renderWithProviders(<MySQLCDCPanel {...props} onOpenSql={onOpenSql} />)
    expect(await screen.findByText('Binary logs kept')).toBeInTheDocument()
    expect(screen.getByText('12 logs · 3.00 GB')).toBeInTheDocument()
    const readers = screen.getAllByTestId('cdc-reader')
    expect(within(readers[0]!).getByText('repl on shop-db-2')).toBeInTheDocument()
    expect(within(readers[1]!).getByText('32 h left')).toBeInTheDocument()
    const problems = screen.getByTestId('cdc-problems')
    fireEvent.click(within(problems).getAllByRole('button', { name: 'Open in editor' })[0]!)
    expect(onOpenSql).toHaveBeenCalledWith('SET PERSIST binlog_expire_logs_seconds = 518400;', 'Change capture')
  })

  it('saves the reader share, keeping the rest', async () => {
    live.databaseCDC.mockResolvedValue(myView())
    live.setCDCSettings.mockResolvedValue(myView())
    renderWithProviders(<MySQLCDCPanel {...props} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Watch settings' }))
    fireEvent.change(await screen.findByLabelText('awayPct'), { target: { value: '75' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.setCDCSettings).toHaveBeenCalledWith('db1', expect.objectContaining({ awayPct: 75, autofix: true, keepGb: 10 })))
  })

  it('says when the server has not been read yet', async () => {
    live.databaseCDC.mockResolvedValue(myView({ watchedAt: undefined, my: undefined, watchError: 'the agent on shop-db is not connected' }))
    renderWithProviders(<MySQLCDCPanel {...props} />)
    expect(await screen.findByText('Not read yet')).toBeInTheDocument()
    expect(screen.getByText(/the agent on shop-db is not connected/)).toBeInTheDocument()
  })
})

describe('MongoDB change capture', () => {
  it('shows the oplog window, and only offers to copy a command on the admin database', async () => {
    live.databaseCDC.mockResolvedValue(mongoView())
    renderWithProviders(<MongoCDC database={mongoDB} level="dba" opened onClose={vi.fn()} narrow={false} />)
    expect(await screen.findByText('Oplog window')).toBeInTheDocument()
    expect(screen.getByText('debezium-orders on 10.0.0.9')).toBeInTheDocument()
    const problems = screen.getByTestId('cdc-problems')
    expect(within(problems).queryByRole('button', { name: 'Open in editor' })).toBeNull()
    expect(within(problems).getByRole('button', { name: 'Copy command' })).toBeInTheDocument()
    expect(within(problems).getByText('You fix')).toBeInTheDocument()
  })
})
