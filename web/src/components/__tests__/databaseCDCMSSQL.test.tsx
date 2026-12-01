import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { MSSQLCDCPanel, newInstanceSQL, readerStatus } from '~/components/DatabaseCDCMSSQL'
import { renderWithProviders } from '~/test/render'
import { cdcCount } from '~/lib/cdc'
import type { CDCMSView, Database } from '~/types/domain'

/**
 * Change capture on SQL Server (plans/cdc-watch/design.md, PR 2): what the
 * panel says about the jobs and the readers, who fixes each problem, and
 * that a statement opens in the editor, where the database's approval
 * guards it, rather than running from here.
 */

const live = vi.hoisted(() => ({
  databaseCDC: vi.fn(),
  refreshCDC: vi.fn(),
  setCDCSettings: vi.fn(),
  quietCDCSlot: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

vi.mock('~/lib/cdcApi', async (orig) => {
  const m = await orig<typeof import('~/lib/cdcApi')>()
  Object.assign(m.cdcCalls, { read: live.databaseCDC, refresh: live.refreshCDC, settings: live.setCDCSettings, quiet: live.quietCDCSlot })
  return m
})

const NOW = Date.parse('2026-12-01T08:14:00Z')
const ago = (min: number) => new Date(NOW - min * 60_000).toISOString()

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'sql-01', engine: 'mssql', host: '127.0.0.1', port: 1433, poolerHost: '', poolerPort: 0,
  dbname: 'sales', adminUser: 'sa', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const view = (over: Partial<CDCMSView> = {}): CDCMSView => ({
  engine: 'mssql', hostname: 'sql-01', port: 1433, database: 'sales', canSettings: true,
  settings: { idleMin: 30, keepGb: 10, fullH: 24, guard: false, guardFullH: 2, guardIdleH: 24, autofix: true, awayPct: 50 },
  watchedAt: ago(1),
  reading: {
    version: '16.0', platform: 'Linux', enabled: true, agentState: 'Running', logReuseWait: 'REPLICATION', recovery: 'FULL',
    latencyS: 3, scanErrors: 0, logUsedPct: 12, lastChangeAt: ago(2),
    jobs: [
      { type: 'capture', name: 'cdc.sales_capture', enabled: true, running: true },
      { type: 'cleanup', name: 'cdc.sales_cleanup', enabled: true, running: false, lastOutcome: 'succeeded', lastRunAt: ago(300), retentionMin: 4320 },
    ],
    instances: [
      { name: 'dbo_orders', source: '[dbo].[orders]', missing: 1, missingCol: 'discount' },
      { name: 'dbo_customers', source: '[dbo].[customers]', missing: 0 },
    ],
    readers: [],
  },
  readers: [
    { app: 'Debezium', host: 'kafka-connect-01', login: 'cdc_reader', firstSeen: ago(60 * 24 * 9), lastSeen: ago(1), here: true },
    { app: 'Airbyte', host: 'etl-02', login: 'etl', firstSeen: ago(60 * 24 * 20), lastSeen: ago(60 * 40), here: false },
  ],
  restarts: [
    { at: ago(60), what: 'the capture job cdc.sales_capture', job: 'capture', ok: true },
  ],
  problems: [
    { kind: 'away:Airbyte|etl-02|etl', severity: 'warning', title: 'Airbyte on etl-02 has not read changes from sales for 40 h',
      detail: 'In about 32 h the cleanup job deletes changes it has not read yet.', fix: 'approval',
      sql: "EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = 8640;" },
  ],
  ...over,
})

afterEach(() => { vi.clearAllMocks(); vi.useRealTimers() })

describe('SQL Server change capture words', () => {
  it('says how long a reader has been away, red past the share of the retention', () => {
    const v = view()
    expect(readerStatus(v.readers![0]!, 4320, 50, NOW)).toEqual({ label: 'Reading', color: 'teal' })
    expect(readerStatus(v.readers![1]!, 4320, 50, NOW)).toEqual({ label: 'Away 40 h', color: 'rose' })
    expect(readerStatus({ ...v.readers![1]!, lastSeen: ago(60 * 10) }, 4320, 50, NOW)).toEqual({ label: 'Away 10 h', color: 'amber' })
    expect(readerStatus({ ...v.readers![1]!, lastSeen: ago(60 * 80) }, 4320, 50, NOW).label).toBe('Changes lost')
  })

  it('makes a second capture instance for a table with new columns, quoting the names', () => {
    expect(newInstanceSQL({ name: 'dbo_orders', source: '[dbo].[orders]', missing: 1 }))
      .toBe("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'orders', @role_name = NULL, @capture_instance = N'dbo_orders_v2';")
    expect(newInstanceSQL({ name: "o'x", source: "[sales].[o'x]", missing: 1 })).toContain("@source_name = N'o''x'")
  })

  it('counts problems on the rail, red for a critical one', () => {
    expect(cdcCount(view(), NOW)).toEqual({ text: '1', tone: 'pending' })
    expect(cdcCount(view({ problems: [{ kind: 'agent', severity: 'critical', title: 'x', detail: '' }] }), NOW)).toEqual({ text: '1', tone: 'denied' })
    expect(cdcCount(view({ problems: [] }), NOW)).toBeUndefined()
  })
})

describe('the SQL Server change capture panel', () => {
  const props = { database: db, narrow: false, level: 'dba' as const, admin: vi.fn() }

  it('shows the jobs, the readers, the columns not captured and what Argus did', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(NOW)
    live.databaseCDC.mockResolvedValue(view())
    renderWithProviders(<MSSQLCDCPanel {...props} />)
    expect(await screen.findByText('3 s behind')).toBeInTheDocument()
    expect(screen.getByText('3 days')).toBeInTheDocument()
    const readers = screen.getAllByTestId('cdc-reader')
    expect(within(readers[0]!).getByText('Debezium on kafka-connect-01')).toBeInTheDocument()
    expect(within(readers[1]!).getByText('Away 40 h')).toBeInTheDocument()
    const inst = screen.getAllByTestId('cdc-instance')
    expect(within(inst[0]!).getByText('discount not captured')).toBeInTheDocument()
    expect(within(inst[1]!).getByText('all captured')).toBeInTheDocument()
    expect(screen.getByTestId('cdc-restarts')).toHaveTextContent('Started the capture job cdc.sales_capture again')
    expect(within(screen.getByTestId('cdc-problems')).getByText('One click · approval')).toBeInTheDocument()
  })

  it('opens a fix in the editor for a DBA, and only offers to copy it below DBA', async () => {
    live.databaseCDC.mockResolvedValue(view())
    const onOpenSql = vi.fn()
    const { unmount } = renderWithProviders(<MSSQLCDCPanel {...props} onOpenSql={onOpenSql} />)
    const problems = await screen.findByTestId('cdc-problems')
    fireEvent.click(within(problems).getByRole('button', { name: 'Open in editor' }))
    expect(onOpenSql).toHaveBeenCalledWith("EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = 8640;", 'Change capture')
    unmount()
    renderWithProviders(<MSSQLCDCPanel {...props} level="read" onOpenSql={onOpenSql} />)
    const p2 = await screen.findByTestId('cdc-problems')
    expect(within(p2).queryByRole('button', { name: 'Open in editor' })).toBeNull()
    expect(within(p2).getByRole('button', { name: 'Copy SQL' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Read now' })).toBeDisabled()
  })

  it('says when Argus fixes a problem by itself', async () => {
    live.databaseCDC.mockResolvedValue(view({ problems: [{ kind: 'capture', severity: 'warning', title: 'The capture job of sales is not running', detail: 'x', fix: 'argus' }] }))
    renderWithProviders(<MSSQLCDCPanel {...props} />)
    expect(await screen.findByText('Argus fixes')).toBeInTheDocument()
  })

  it('offers to turn change data capture on when it is off', async () => {
    live.databaseCDC.mockResolvedValue(view({ reading: { ...view().reading!, enabled: false }, problems: [] }))
    const onOpenSql = vi.fn()
    renderWithProviders(<MSSQLCDCPanel {...props} onOpenSql={onOpenSql} />)
    expect(await screen.findByText('Change data capture is off for sales')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Open in editor' }))
    expect(onOpenSql).toHaveBeenCalledWith('EXEC sys.sp_cdc_enable_db;', 'Change data capture')
  })

  it('saves "fix what loses nothing" and the reader share, keeping the rest', async () => {
    live.databaseCDC.mockResolvedValue(view())
    live.setCDCSettings.mockResolvedValue(view())
    renderWithProviders(<MSSQLCDCPanel {...props} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Watch settings' }))
    fireEvent.click(await screen.findByLabelText('Fix what loses nothing'))
    fireEvent.change(screen.getByLabelText('awayPct'), { target: { value: '75' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.setCDCSettings).toHaveBeenCalledWith('db1', expect.objectContaining({ autofix: false, awayPct: 75, keepGb: 10 })))
  })

  it('lets someone below admin read the settings but not change them', async () => {
    live.databaseCDC.mockResolvedValue(view({ canSettings: false }))
    renderWithProviders(<MSSQLCDCPanel {...props} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Watch settings' }))
    expect(await screen.findByLabelText('Fix what loses nothing')).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })
})
