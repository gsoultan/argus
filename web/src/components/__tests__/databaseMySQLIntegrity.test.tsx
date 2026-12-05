import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MySQLEventsPanel, MySQLIntegrityPanel, checkVerdict, type MySQLEventsReading, type MySQLIntegrityReading } from '~/components/DatabaseMySQLIntegrity'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'

/*
MySQL and MariaDB's Integrity runs CHECK TABLE only on the tables picked,
through a confirmation that shows the agent's statement, and shows what the
server answered; Events turns an event on or off the same way.
*/

const integrity: MySQLIntegrityReading = {
  version: '8.0.46', innodbChecksums: 'crc32',
  tables: [
    { name: 'items', engine: 'InnoDB', rows: 1200, bytes: 98304, kind: 'table' },
    { name: 'orders', engine: 'InnoDB', rows: 50, bytes: 16384, kind: 'table' },
    { name: 'recent', rows: 0, bytes: 0, kind: 'view' },
  ],
}
const events: MySQLEventsReading = {
  scheduler: 'OFF',
  events: [
    { name: 'purge_old', definer: 'app@%', status: 'ENABLED', schedule: 'every 1 DAY', lastRun: '2026-12-04T03:00:00', onCompletion: 'PRESERVE', body: 'DELETE FROM items WHERE old' },
    { name: 'once', definer: 'app@%', status: 'DISABLED', schedule: 'at 2027-01-01 00:00:00', onCompletion: 'NOT PRESERVE' },
  ],
}

function fakeAdmin(): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'mysql.integrity') return { data: integrity }
    if (op.kind === 'mysql.events') return { data: events }
    if (op.preview && op.kind === 'mysql.check') return { data: { sql: `CHECK TABLE ${op.myCheck!.tables.map((t) => `\`app\`.\`${t}\``).join(', ')}` } }
    if (op.preview) return { data: { sql: `ALTER EVENT \`app\`.\`${op.myEvent!.event}\` ${op.myEvent!.enabled ? 'ENABLE' : 'DISABLE'}` } }
    if (op.kind === 'mysql.check') {
      return { data: { sql: 'CHECK TABLE `app`.`orders`', ms: 3, rows: [
        { table: 'orders', msgType: 'warning', text: 'InnoDB: Index PRIMARY is marked as corrupted' },
        { table: 'orders', msgType: 'error', text: 'Corrupt' },
      ] }, ms: 3 }
    }
    return { data: {}, ms: 2 }
  }) as Admin
  return { admin, ops }
}
const noSql = vi.fn<Collect>(async () => ({ cols: [], rows: [] }))
const base = { levels: {}, self: 'argus-ana-dba-1', narrow: false, collect: noSql }

describe('MySQL Integrity', () => {
  it('checks only the tables picked, after a confirmation, and shows what was found', async () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLIntegrityPanel {...base} level="dba" admin={admin} />)
    expect(await screen.findByText('items')).toBeInTheDocument()
    // Views are not offered.
    expect(screen.queryByText('recent')).toBeNull()
    expect(screen.getByRole('button', { name: 'Check…' })).toBeDisabled()
    fireEvent.click(screen.getByRole('checkbox', { name: 'Pick orders' }))
    fireEvent.click(screen.getByRole('button', { name: 'Check 1 table…' }))
    expect(await screen.findByText('CHECK TABLE `app`.`orders`')).toBeInTheDocument()
    expect(screen.getByText(/stops the server rather than serve bad data/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Check' }))
    await vi.waitFor(() => expect(ops.some((o) => o.kind === 'mysql.check' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'mysql.check' && !o.preview)?.myCheck).toEqual({ tables: ['orders'] })
    expect(await screen.findByText('A table is damaged')).toBeInTheDocument()
    expect(screen.getByText('damaged')).toBeInTheDocument()
  })

  it('reads a table’s verdict', () => {
    expect(checkVerdict([{ table: 't', msgType: 'status', text: 'OK' }], 't').word).toBe('ok')
    expect(checkVerdict([{ table: 't', msgType: 'warning', text: 'x' }, { table: 't', msgType: 'status', text: 'OK' }], 't').word).toBe('ok, with warnings')
    expect(checkVerdict([{ table: 't', msgType: 'error', text: 'Corrupt' }], 't').word).toBe('damaged')
    expect(checkVerdict([{ table: 't', msgType: 'note', text: "The storage engine for the table doesn't support check" }], 't').word).toBe('not checkable')
  })

  it('asks for DBA below it and reads nothing', () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLIntegrityPanel {...base} level="owner" admin={admin} />)
    expect(screen.getByText(/Checking tables/)).toBeInTheDocument()
    expect(ops).toHaveLength(0)
  })
})

describe('MySQL Events', () => {
  it('warns when the scheduler is off, and turns an event off after a confirmation', async () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLEventsPanel {...base} level="dba" admin={admin} />)
    expect(await screen.findByText('purge_old')).toBeInTheDocument()
    expect(screen.getByText('The event scheduler is off')).toBeInTheDocument()
    expect(screen.getByText(/dropped when it ends/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Turn off' }))
    expect(await screen.findByText('ALTER EVENT `app`.`purge_old` DISABLE')).toBeInTheDocument()
    const run = within(await screen.findByRole('dialog')).getByRole('button', { name: 'Turn off' })
    await vi.waitFor(() => expect(run).toBeEnabled())
    fireEvent.click(run)
    await vi.waitFor(() => expect(ops.some((o) => o.kind === 'mysql.event.enable' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'mysql.event.enable' && !o.preview)?.myEvent).toEqual({ event: 'purge_old', enabled: false })
  })

  it('asks for DBA below it and reads nothing', () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLEventsPanel {...base} level="read" admin={admin} />)
    expect(ops).toHaveLength(0)
  })
})
