import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MySQLAccess } from '~/components/DatabaseMySQLAccess'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'
import type { MyAccounts } from '~/lib/mysqlAccess'

/*
MySQL and MariaDB's Roles & access reads one fixed operation, shows who holds
what here and through which role, leaves alone an account that reaches past
this database, and changes things only through the agent's own statements.
*/

const reading: MyAccounts = {
  flavor: 'mariadb', version: '10.11.14-MariaDB', roles: true,
  accounts: [
    { user: 'reader', role: true, database: ['SELECT', 'SHOW VIEW'], members: [{ user: 'ana', host: '%' }] },
    { user: 'ana', host: '%', tables: [{ table: 'orders', privileges: ['UPDATE'] }], memberOf: [{ role: { user: 'reader' }, default: true }] },
    { user: 'ops', host: '%', database: ['SELECT'], elsewhere: ['billing'] },
    { user: 'argus-ana-dba-1', host: 'localhost', argus: true, database: ['ALL PRIVILEGES'] },
  ],
  others: [{ user: 'bob', host: 'localhost' }],
}

function fakeAdmin(): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'mysql.accounts') return { data: reading }
    if (op.kind === 'mysql.objects') return { data: { tables: [{ name: 'orders' }] } }
    if (op.preview) {
      if (op.kind === 'mysql.user.create') return { data: { sql: `CREATE USER '${op.myAccount?.user}'@'${op.myAccount?.host}' IDENTIFIED BY [redacted]` } }
      return { data: { sql: `-- ${op.kind}` } }
    }
    return { data: {}, ms: 2 }
  }) as Admin
  return { admin, ops }
}
const noSql = vi.fn<Collect>(async () => ({ cols: [], rows: [] }))
const base = { levels: {}, self: 'argus-ana-dba-1', narrow: false, collect: noSql }

describe('MySQL Roles & access', () => {
  it('lists who holds what, and what an account holds through its role', async () => {
    const { admin } = fakeAdmin()
    ui(<MySQLAccess {...base} level="dba" admin={admin} />)
    fireEvent.click(await screen.findByText('ana@%'))
    expect(await screen.findByText('through reader')).toBeInTheDocument()
    expect(screen.getByText('active on sign-in')).toBeInTheDocument()
    expect(screen.getByText('orders')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Drop…' })).toBeInTheDocument()
  })

  it('does not offer to change or drop an account that holds another database', async () => {
    const { admin } = fakeAdmin()
    ui(<MySQLAccess {...base} level="dba" admin={admin} />)
    fireEvent.click(await screen.findByText('ops@%'))
    expect(await screen.findByText(/also holds privileges on billing/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Drop…' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Password or lock…' })).toBeNull()
    expect(screen.getAllByRole('button', { name: 'Grant…' })).toHaveLength(2)
  })

  it('makes an account through the agent, its password never shown', async () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLAccess {...base} level="dba" admin={admin} />)
    fireEvent.click(await screen.findByRole('button', { name: 'New account' }))
    fireEvent.change(screen.getByLabelText('User name'), { target: { value: 'carol' } })
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'pa55-word' } })
    expect(await screen.findByText("CREATE USER 'carol'@'%' IDENTIFIED BY [redacted]")).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Create account' }))
    await vi.waitFor(() => expect(ops.some((o) => o.kind === 'mysql.user.create' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'mysql.user.create' && !o.preview)?.myAccount).toEqual({ user: 'carol', host: '%', password: 'pa55-word', roles: [] })
    expect(document.body.textContent).not.toContain('pa55-word')
    expect(noSql).not.toHaveBeenCalled()
  })

  it('asks for DBA below it and reads nothing', () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLAccess {...base} level="write" admin={admin} />)
    expect(screen.getByText(/Other people’s accounts/)).toBeInTheDocument()
    expect(ops).toHaveLength(0)
  })
})
