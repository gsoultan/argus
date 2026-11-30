import { describe, expect, it } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { PITRPanel, restorable, type PGPITR } from '~/components/DatabasePITR'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'

/*
The Point-in-time panel turns WAL archiving on, takes base backups, and
restores a copy of the server as of a moment within what the archive holds.
It never offers a moment outside that range.
*/

const ready: PGPITR = {
  supported: true, archiving: true, keep: 7, failed: 0, walBytes: 50_000_000,
  lastArchived: '2026-11-29T12:00:00Z', earliest: '2026-11-29T08:00:00Z', latest: '2026-11-29T12:00:00Z',
  bases: [{ name: '20261129T075900Z', started: '2026-11-29T07:59:00Z', finished: '2026-11-29T08:00:00Z', bytes: 3_000_000, startWal: '000000010000000000000002' }],
  copies: [],
}

function fakeAdmin(st: PGPITR): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => { ops.push(op); return { data: st } }) as Admin
  return { admin, ops }
}

const collect: Collect = async () => ({ cols: [], rows: [] })
const base = { collect, level: 'dba' as const, levels: {}, self: 'me', narrow: false, pgPort: 5432 }

describe('restorable', () => {
  it('allows only moments the archive covers', () => {
    expect(restorable(ready, '2026-11-29T10:00:00Z'.slice(0, 19)).ok).toBe(true)
    expect(restorable({ ...ready, earliest: undefined }, '2026-11-29T10:00').why).toMatch(/base backup first/)
    expect(restorable(ready, '2026-11-29T07:00:00').ok).toBe(false)
    expect(restorable(ready, '2026-11-29T13:00:00').ok).toBe(false)
  })
})

describe('PITRPanel', () => {
  it('turns archiving on with a restart when asked', async () => {
    const { admin, ops } = fakeAdmin({ ...ready, archiving: false, bases: [], earliest: undefined, latest: undefined })
    ui(<PITRPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByLabelText('Restart Postgres now'))
    fireEvent.click(screen.getByRole('button', { name: 'Turn on archiving' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pitr.enable')?.pitr).toEqual({ keep: 7, restart: true }))
  })

  it('will not replace an archive_command the server already has', async () => {
    const { admin } = fakeAdmin({ ...ready, archiving: false, otherArchiveCommand: 'wal-g wal-push %p' })
    ui(<PITRPanel {...base} admin={admin} />)
    expect(await screen.findByText(/wal-g wal-push/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Turn on archiving' })).not.toBeInTheDocument()
  })

  it('takes a base backup and restores a copy on another port', async () => {
    const { admin, ops } = fakeAdmin(ready)
    ui(<PITRPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Take one now' }))
    await waitFor(() => expect(ops.some((o) => o.kind === 'pitr.base')).toBe(true))
    fireEvent.change(screen.getByLabelText('Moment (your time)'), { target: { value: '2026-11-29T10:00:00' } })
    fireEvent.click(screen.getByRole('button', { name: 'Restore a copy' }))
    await waitFor(() => expect(ops.some((o) => o.kind === 'pitr.restore')).toBe(true))
    const r = ops.find((o) => o.kind === 'pitr.restore')!.pitr!
    expect(r.port).toBe(15432)
    expect(new Date(r.target!).getTime()).toBe(new Date('2026-11-29T10:00:00').getTime())
  })

  it('removes a copy only when asked twice', async () => {
    const { admin, ops } = fakeAdmin({ ...ready, copies: [{ name: '20261129T100000Z-15432', target: '2026-11-29T10:00:00Z', port: 15432, running: true }] })
    ui(<PITRPanel {...base} admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Remove the copy as of 2026-11-29T10:00:00Z' }))
    expect(ops.some((o) => o.kind === 'pitr.drop')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(ops.find((o) => o.kind === 'pitr.drop')?.pitr).toEqual({ copy: '20261129T100000Z-15432' }))
  })
})
