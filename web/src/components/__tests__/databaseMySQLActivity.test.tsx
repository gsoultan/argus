import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MySQLActivityPanel } from '~/components/DatabaseMySQLActivity'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'
import type { MySQLActivity } from '~/lib/mysqlActivity'

/*
MySQL and MariaDB's Activity & locks reads one fixed operation, shows who
waits on whose lock, and ends a thread only through a confirmation that
shows the agent's own KILL statement.
*/

const reading: MySQLActivity = {
  lockWaitTimeout: 50,
  threads: [
    { id: 42, user: 'app', host: '10.0.0.7:51000', db: 'shop', command: 'Query', state: 'updating', timeS: 12, info: "UPDATE items SET name = 'waits' WHERE id = 1", blockedBy: [41] },
    { id: 41, user: 'report', host: '10.0.0.5:51234', db: 'shop', command: 'Sleep', timeS: 30, trxS: 125, trxRows: 4000 },
    { id: 7, user: 'argus-ana-dba-0a1b2c3d', host: 'localhost', db: 'shop', command: 'Sleep', timeS: 1, yours: true },
  ],
}

function fakeAdmin(): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'mysql.activity') return { data: reading }
    if (op.preview) return { data: { sql: `KILL ${op.myKill?.query ? 'QUERY' : 'CONNECTION'} ${op.myKill?.thread}` } }
    return { data: {}, ms: 3 }
  }) as Admin
  return { admin, ops }
}
const noSql = vi.fn<Collect>(async () => ({ cols: [], rows: [] }))
const base = { levels: {}, self: 'argus-ana-dba-0a1b2c3d', narrow: false, collect: noSql }

describe('MySQL Activity & locks', () => {
  it('shows the blocking chain and ends the head blocker after a confirmation', async () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLActivityPanel {...base} level="dba" admin={admin} />)
    expect(await screen.findByText('head blocker')).toBeInTheDocument()
    expect(screen.getByText('idle in transaction')).toBeInTheDocument()
    expect(screen.getByText('2 min 5 s · 4,000 rows locked')).toBeInTheDocument()
    expect(screen.getByText('longest 12 s of 50 s')).toBeInTheDocument()
    // The session's own connection cannot be ended from here.
    const own = screen.getByText('you').closest('tr')!
    expect(within(own).queryByText('End')).toBeNull()

    const head = screen.getByText('head blocker').closest('tr')!
    // Nothing runs on the idle thread, so there is no statement to stop.
    expect(within(head).getByText('Stop').closest('button')).toBeDisabled()
    fireEvent.click(within(head).getByText('End'))
    expect(await screen.findByText(/is rolled back, which can take about as long/)).toBeInTheDocument()
    expect(await screen.findByText('KILL CONNECTION 41')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'End connection' }))
    await vi.waitFor(() => expect(ops.some((o) => o.kind === 'mysql.kill' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'mysql.kill' && !o.preview)?.myKill).toEqual({ thread: 41 })
    expect(noSql).not.toHaveBeenCalled()
  })

  it('asks for DBA below it and reads nothing', () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLActivityPanel {...base} level="write" admin={admin} />)
    expect(screen.getByText(/Other people’s connections/)).toBeInTheDocument()
    expect(ops).toHaveLength(0)
  })
})
