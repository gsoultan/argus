import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MySQLTuningPanel } from '~/components/DatabaseMySQLTuning'
import type { Admin, Collect } from '~/components/DatabaseAdmin'

/*
The MySQL Tuning panel reads the server's variables as the person's own
account, sizes them from the memory its agent reports, and opens the
statements in the editor: nothing is changed from the panel.
*/

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  system: vi.fn(async () => ({ system: { memoryBytes: 16 * 1024 ** 3, cpus: 8 } })),
}))

const MB = 1024 ** 2

function server(version: string): Collect {
  return vi.fn<Collect>(async (sql: string) => {
    if (sql.startsWith('SHOW GLOBAL VARIABLES')) {
      return { cols: [], rows: [
        ['innodb_buffer_pool_size', String(128 * MB)], ['innodb_io_capacity', '200'], ['innodb_io_capacity_max', '2000'],
        ['tmp_table_size', String(16 * MB)], ['max_heap_table_size', String(16 * MB)], ['table_open_cache', '4000'],
      ] }
    }
    if (sql === 'SELECT VERSION()') return { cols: [], rows: [[version]] }
    if (sql.includes('variables_info')) return { cols: [], rows: [] }
    return { cols: [], rows: [] }
  })
}

const base = { levels: {}, self: 'r_hakim', narrow: false, admin: vi.fn() as unknown as Admin, level: 'dba' as const, assetId: 'a1' }

describe('MySQL Tuning', () => {
  it('recommends from the server size and opens SET PERSIST on MySQL 8', async () => {
    const open = vi.fn()
    const collect = server('8.0.36')
    ui(<MySQLTuningPanel {...base} collect={collect} onOpenSql={open} />)
    expect(await screen.findByText('innodb_buffer_pool_size')).toBeInTheDocument()
    expect(screen.getByText('11.1 GB')).toBeInTheDocument()
    expect(screen.getByText(/SET PERSIST changes a setting now/)).toBeInTheDocument()
    fireEvent.click(screen.getByText('Open in editor'))
    expect(open.mock.calls[0]?.[0]).toMatch(/^SET PERSIST innodb_buffer_pool_size = \d+;/)
    fireEvent.click(screen.getByText('Open undo'))
    expect(open.mock.calls[1]?.[0]).toContain(`SET GLOBAL innodb_buffer_pool_size = ${128 * MB};`)
    // Every statement it ran was a read.
    for (const [sql] of vi.mocked(collect).mock.calls) expect(sql).toMatch(/^(SHOW|SELECT)/)
  })

  it('says MariaDB keeps SET GLOBAL only until a restart, and leaves out what is unticked', async () => {
    const open = vi.fn()
    ui(<MySQLTuningPanel {...base} collect={server('10.11.6-MariaDB')} onOpenSql={open} />)
    expect(await screen.findByText(/has no SET PERSIST/)).toBeInTheDocument()
    fireEvent.click(screen.getByLabelText('Include innodb_buffer_pool_size'))
    fireEvent.click(screen.getByText('Open in editor'))
    const sql = String(open.mock.calls[0]?.[0])
    expect(sql).not.toContain('PERSIST')
    expect(sql).not.toContain('innodb_buffer_pool_size')
    expect(sql).toContain('SET GLOBAL innodb_io_capacity = 2000;')
  })
})
