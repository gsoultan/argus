import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MSSQLTuningPanel } from '~/components/DatabaseMSSQLTuning'
import type { Admin, Collect } from '~/components/DatabaseAdmin'

/*
The SQL Server Tuning panel reads sys.configurations as the person's own
login, sizes max server memory and parallelism from what the agent reports,
and opens the sp_configure statements in the editor: nothing is changed
from the panel. The rows are what SQL Server 2022 Developer returned.
*/

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  system: vi.fn(async () => ({ system: { memoryBytes: 16 * 1024 ** 3, cpus: 8 } })),
}))

function server(edition: number): Collect {
  return vi.fn<Collect>(async (sql: string) => {
    if (sql.includes('sys.configurations')) {
      return { cols: [], rows: [
        ['show advanced options', '0'], ['cost threshold for parallelism', '5'], ['max degree of parallelism', '0'],
        ['max server memory (MB)', '2147483647'], ['backup compression default', '0'], ['optimize for ad hoc workloads', '0'],
      ] }
    }
    if (sql.includes('SERVERPROPERTY')) return { cols: [], rows: [['16.0.4325.4', String(edition)]] }
    return { cols: [], rows: [] }
  })
}

const base = { levels: {}, self: 'r_hakim', narrow: false, admin: vi.fn() as unknown as Admin, level: 'dba' as const, assetId: 'a1' }

describe('SQL Server Tuning', () => {
  it('caps memory and parallelism, and opens sp_configure and its undo', async () => {
    const open = vi.fn()
    const collect = server(3)
    ui(<MSSQLTuningPanel {...base} collect={collect} onOpenSql={open} />)
    expect(await screen.findByText('max server memory (MB)')).toBeInTheDocument()
    expect(screen.getByText('no limit')).toBeInTheDocument()
    expect(screen.getByText('12 GB')).toBeInTheDocument()
    fireEvent.click(screen.getByText('Open in editor'))
    expect(open.mock.calls[0]?.[0]).toMatch(/^EXEC sp_configure N'show advanced options', 1;\nRECONFIGURE;\nEXEC sp_configure N'max server memory \(MB\)', 12288;/)
    fireEvent.click(screen.getByText('Open undo'))
    expect(open.mock.calls[1]?.[0]).toContain("EXEC sp_configure N'max server memory (MB)', 2147483647;")
    for (const [sql] of vi.mocked(collect).mock.calls) expect(sql).toMatch(/^SELECT/)
  })

  it('leaves backup compression alone on Express, and out what is unticked', async () => {
    const open = vi.fn()
    ui(<MSSQLTuningPanel {...base} collect={server(4)} onOpenSql={open} />)
    expect(await screen.findByText('max degree of parallelism')).toBeInTheDocument()
    expect(screen.queryByText('backup compression default')).toBeNull()
    fireEvent.click(screen.getByLabelText('Include max server memory (MB)'))
    fireEvent.click(screen.getByText('Open in editor'))
    expect(String(open.mock.calls[0]?.[0])).not.toContain('max server memory')
  })
})
