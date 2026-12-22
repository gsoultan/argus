import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { ResultsGrid, type GridResult } from '~/components/ResultsGrid'
import type { Admin, AdminOp, Collected } from '~/components/DatabaseAdmin'
import { renderWithProviders } from '~/test/render'
import { maintCalls } from '~/lib/maintApi'

/**
 * The results grid works on the rows it has: sort, filter, Copy as and the
 * row panel run nothing. A foreign key value opens the row it points at,
 * read with a bound parameter.
 */

const result: GridResult = {
  id: 1,
  sql: 'SELECT * FROM orders',
  cols: [
    { name: 'id', type: 'integer', table: 42, attnum: 1 },
    { name: 'customer_id', type: 'integer', table: 42, attnum: 2 },
    { name: 'meta', type: 'jsonb', table: 42, attnum: 3 },
  ],
  rows: [
    ['1', '7', '{"tags":["a","b"],"n":1}'],
    ['2', '8', null],
    ['3', '7', '[1,2,3]'],
  ],
  done: { tag: 'SELECT 3', ms: 4 },
}

const rowNumbers = () => screen.getAllByRole('button', { name: /^Open row \d+$/ }).map((b) => b.textContent)

function setup(collect?: (sql: string, max?: number, params?: (string | null)[]) => Promise<Collected>) {
  const onAdd = vi.fn()
  renderWithProviders(<ResultsGrid result={result} narrow={false} collect={collect} onAddToQuery={onAdd} />)
  return onAdd
}

describe('Results grid', () => {
  it('sorts and filters the loaded rows, and hands the same thing to the query as SQL', async () => {
    const onAdd = setup()
    expect(rowNumbers()).toEqual(['1', '2', '3'])
    fireEvent.click(screen.getByRole('button', { name: 'Column id' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Sort descending' }))
    await waitFor(() => expect(rowNumbers()).toEqual(['3', '2', '1']))

    fireEvent.click(screen.getByRole('button', { name: 'Column customer_id' }))
    const input = await screen.findByLabelText('Filter customer_id')
    fireEvent.change(input, { target: { value: '7' } })
    fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(rowNumbers()).toEqual(['3', '1']))
    expect(screen.getByText('2 of 3 loaded rows')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: 'Add to the query' }))
    expect(onAdd).toHaveBeenCalledWith(
      "SELECT *\nFROM (\nSELECT * FROM orders\n) q\nWHERE q.customer_id::text ILIKE '%' || :f_customer_id || '%'\nORDER BY q.id DESC NULLS LAST",
      { f_customer_id: '7' })
  })

  it('shows every field of a row, JSON as a tree or laid-out text, and steps through rows', async () => {
    setup()
    fireEvent.click(screen.getByRole('button', { name: 'Open row 1' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('Row 1')).toBeInTheDocument()
    fireEvent.click(await within(dialog).findByRole('button', { name: 'Open tags' }))
    expect(within(dialog).getByText('b')).toBeInTheDocument()
    fireEvent.click(within(dialog).getByText('Text'))
    expect(dialog.textContent).toContain('"tags": [\n    "a",')
    fireEvent.click(within(dialog).getByRole('button', { name: 'Next row' }))
    await waitFor(() => expect(within(dialog).getByText('Row 2')).toBeInTheDocument())
    expect(within(dialog).getByText('NULL')).toBeInTheDocument()
  })

  it('copies the rows as shown', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    setup()
    fireEvent.click(screen.getByRole('button', { name: /Copy as/ }))
    fireEvent.click(await screen.findByRole('menuitem', { name: 'INSERT statements' }))
    await waitFor(() => expect(writeText).toHaveBeenCalled())
    expect(writeText.mock.calls[0]![0]).toBe(
      `INSERT INTO orders (id, customer_id, meta) VALUES (1, 7, '{"tags":["a","b"],"n":1}');\n`
      + 'INSERT INTO orders (id, customer_id, meta) VALUES (2, 8, NULL);\n'
      + `INSERT INTO orders (id, customer_id, meta) VALUES (3, 7, '[1,2,3]');`)
  })

  it('opens the row a foreign key points at, with the value as a parameter', async () => {
    const collect = vi.fn(async (sql: string, _max?: number, params?: (string | null)[]): Promise<Collected> => {
      if (sql.includes('pg_constraint')) {
        expect(params).toEqual(['{42}'])
        return { cols: [], rows: [['42', '2', 'public.customers', 'id']] }
      }
      return { cols: [{ name: 'id', type: 'integer' }, { name: 'email', type: 'text' }], rows: [[params?.[0] ?? null, 'ana@example.com']] }
    })
    setup(collect)
    const link = (await screen.findAllByRole('button', { name: 'Open public.customers row 7' }))[0]!
    fireEvent.click(link)
    const dialog = await screen.findByRole('dialog')
    await within(dialog).findByText('ana@example.com')
    expect(collect).toHaveBeenLastCalledWith('SELECT * FROM public.customers WHERE id = $1 LIMIT 1', 1, ['7'])
    fireEvent.click(within(dialog).getByRole('button', { name: 'Back' }))
    await waitFor(() => expect(within(dialog).getByText('Row 1')).toBeInTheDocument())
  })

  it('marks a value the agent cut at its size limit, in the grid and the row panel', async () => {
    renderWithProviders(<ResultsGrid result={{ ...result, cut: new Set(['0:2']) }} narrow={false} />)
    expect(screen.getAllByText('cut')).toHaveLength(1)
    fireEvent.click(screen.getByRole('button', { name: 'Open row 1' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('cut')).toBeInTheDocument()
    expect(within(dialog).getByText(/loaded only the first part of this value/)).toBeInTheDocument()
  })

  it('says what a permission error means at the session\'s level, and offers more access only where it helps', () => {
    const refused: GridResult = { id: 2, sql: 'ALTER TABLE quotations ADD c int', cols: [], rows: [],
      error: { error: 'must be owner of table quotations', code: '42501' } }
    const { unmount } = renderWithProviders(<ResultsGrid result={refused} narrow={false} level="owner" canAsk />)
    expect(screen.getByText(/You already have OWNER access, so asking for more will not help/)).toBeInTheDocument()
    expect(screen.queryByText(/Ask for write access/)).not.toBeInTheDocument()
    unmount()
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="read" canAsk />)
    expect(screen.getByText(/Use Ask for write access above/)).toBeInTheDocument()
  })
  // A DBA ran the Performance panel's fix for track_io_timing in the editor and
  // Postgres refused it (42501): ALTER SYSTEM needs a superuser. The refusal
  // said Argus would not help; at DBA it now offers to apply it as postgres.
  it('offers to apply a refused ALTER SYSTEM as the postgres account at DBA', async () => {
    const refused: GridResult = { id: 3, sql: "ALTER SYSTEM SET track_io_timing = on;\nSELECT pg_reload_conf();", cols: [], rows: [],
      error: { error: 'permission denied to set parameter "track_io_timing"', code: '42501' } }
    const ops: AdminOp[] = []
    const admin = (async (op: AdminOp) => { ops.push(op); return { data: { sql: '' } } }) as Admin
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={admin} />)
    expect(screen.queryByText(/does not lend out/)).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /Apply as postgres/ }))
    await waitFor(() => expect(ops).toEqual([{ kind: 'settings.set', settings: [{ name: 'track_io_timing', value: 'on' }] }]))
    expect(await screen.findByText(/Postgres reloaded and is using it now/)).toBeInTheDocument()
  })

  // A DBA ran ALTER ROLE on an application's role and Postgres refused it
  // (42501): the DBA level role holds no ADMIN OPTION on a role it did not
  // create. The refusal said Argus would not help; at DBA it now offers the
  // Roles & access change, as postgres.
  it('offers to change a refused ALTER ROLE as the postgres account at DBA', async () => {
    const refused: GridResult = { id: 5, sql: "ALTER ROLE app WITH LOGIN PASSWORD 's3cret'", cols: [], rows: [],
      error: { error: 'permission denied to alter role', code: '42501' } }
    const ops: AdminOp[] = []
    const admin = (async (op: AdminOp) => { ops.push(op); return { tag: 'ALTER ROLE' } }) as Admin
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={admin} />)
    expect(screen.queryByText(/does not lend out/)).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /Change as postgres/ }))
    await waitFor(() => expect(ops).toEqual([{ kind: 'role.alter', role: { name: 'app', login: true, password: 's3cret' } }]))
    expect(await screen.findByText(/app changed as the postgres account/)).toBeInTheDocument()
  })

  // ALTER ROLE … SET is not something Roles & access carries, and used to
  // end at "has to be run by whoever runs this Postgres". Argus now runs it
  // as the role itself, once someone else approves it.
  it('offers a refused ALTER ROLE … SET as the role itself, not as postgres', () => {
    const refused: GridResult = { id: 6, sql: "ALTER ROLE app SET search_path = 'x'", cols: [], rows: [],
      error: { error: 'permission denied to alter role', code: '42501' } }
    const admin = (async () => ({})) as Admin
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={admin} databaseId="db-1" />)
    expect(screen.queryByRole('button', { name: /Change as postgres/ })).not.toBeInTheDocument()
    expect(screen.getByText(/ALTER ROLE … SET or RESET Argus can run as the role itself/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Ask Argus to run it as the owner/ })).toBeInTheDocument()
  })

  // The reason pg.as_owner exists: an application's table belongs to the
  // application's role, and a DBA's ALTER TABLE on it ended at "You already
  // have DBA access", with nothing to do but find whoever runs Postgres.
  it('asks for a refused ALTER TABLE to be run as the table\'s owner, showing what the approver will see', async () => {
    const refused: GridResult = { id: 7, sql: 'ALTER TABLE orders ADD COLUMN note text', cols: [], rows: [],
      error: { error: 'must be owner of table orders', code: '42501' } }
    const check = vi.spyOn(maintCalls, 'check').mockResolvedValue({ statement: 'ALTER TABLE orders ADD COLUMN note text',
      target: { object: 'relation', schema: 'public', table: 'orders' }, weight: 'locks', waits: true })
    const sent = vi.spyOn(maintCalls, 'run').mockResolvedValue({ id: 'r1', databaseId: 'db-1', kind: 'pg.as_owner',
      target: { object: 'relation', schema: 'public', table: 'orders' }, statement: 'ALTER TABLE orders ADD COLUMN note text', weight: 'locks',
      state: 'waiting', requestedBy: 'dewi@corp.example', cleanedUp: [], createdAt: '', updatedAt: '' })
    const admin = (async () => ({})) as Admin
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={admin} databaseId="db-1" />)
    expect(screen.queryByText(/You already have DBA access/)).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /Ask Argus to run it as the owner/ }))
    const dialog = await screen.findByRole('dialog')
    expect(check).toHaveBeenCalledWith('db-1', { kind: 'pg.as_owner', options: { sql: 'ALTER TABLE orders ADD COLUMN note text' } })
    expect(within(dialog).getByText('public.orders')).toBeInTheDocument()
    expect(within(dialog).getByText(/never as a superuser/)).toBeInTheDocument()
    fireEvent.change(within(dialog).getByLabelText(/Why/), { target: { value: 'notes for support' } })
    fireEvent.click(within(dialog).getByRole('button', { name: 'Send for approval' }))
    await waitFor(() => expect(sent).toHaveBeenCalledWith('db-1', { kind: 'pg.as_owner',
      target: { object: 'relation', schema: 'public', table: 'orders' }, options: { sql: 'ALTER TABLE orders ADD COLUMN note text' }, reason: 'notes for support' }))
    expect(await screen.findByText(/once someone else approves it in Approvals/)).toBeInTheDocument()
    check.mockRestore()
    sent.mockRestore()
  })

  // ALTER … OWNER TO failed even as the owner ("must be able to SET ROLE"),
  // and on a table a superuser made it was refused outright. Argus hands the
  // table over on its admin account; the dialog says so, and to whom.
  it('asks for a refused OWNER TO as a change of owner, saying who it goes to', async () => {
    const sql = 'ALTER TABLE orders OWNER TO shop_owner'
    const refused: GridResult = { id: 9, sql, cols: [], rows: [], error: { error: 'must be owner of table orders', code: '42501' } }
    const target = { object: 'relation' as const, schema: 'public', table: 'orders' }
    const check = vi.spyOn(maintCalls, 'check').mockResolvedValue({ statement: 'ALTER TABLE "public".orders OWNER TO shop_owner',
      target, weight: 'locks', waits: true, handsTo: 'shop_owner' })
    const sent = vi.spyOn(maintCalls, 'run').mockResolvedValue({ id: 'r2', databaseId: 'db-1', kind: 'pg.as_owner', target,
      statement: 'ALTER TABLE "public".orders OWNER TO shop_owner', weight: 'locks', state: 'waiting', requestedBy: 'dewi@corp.example',
      cleanedUp: [], createdAt: '', updatedAt: '' })
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={(async () => ({})) as Admin} databaseId="db-1" />)
    fireEvent.click(screen.getByRole('button', { name: /Ask Argus to change the owner/ }))
    const dialog = await screen.findByRole('dialog', { name: 'Change the owner' })
    expect(within(dialog).getByTestId('as-owner-handover')).toHaveTextContent(/hands public\.orders to shop_owner/)
    expect(within(dialog).getByText('ALTER TABLE "public".orders OWNER TO shop_owner')).toBeInTheDocument()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Send for approval' }))
    await waitFor(() => expect(sent).toHaveBeenCalledWith('db-1', { kind: 'pg.as_owner', target, options: { sql }, reason: undefined }))
    expect(await screen.findByText(/Argus hands public\.orders to shop_owner once someone else approves it/)).toBeInTheDocument()
    check.mockRestore()
    sent.mockRestore()
  })

  it('says why Argus will not run a statement as the owner, in the control plane\'s words', async () => {
    const refused: GridResult = { id: 8, sql: 'GRANT SELECT ON ALL TABLES IN SCHEMA app TO reporting', cols: [], rows: [],
      error: { error: 'permission denied for table orders', code: '42501' } }
    const check = vi.spyOn(maintCalls, 'check').mockRejectedValue(new Error('ALL … IN SCHEMA can cover objects with different owners'))
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={(async () => ({})) as Admin} databaseId="db-1" />)
    fireEvent.click(screen.getByRole('button', { name: /Ask Argus to run it as the owner/ }))
    expect(await screen.findByText(/Argus will not run this as the owner: ALL … IN SCHEMA can cover objects with different owners/)).toBeInTheDocument()
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    check.mockRestore()
  })

  it('does not offer it for anything but settings Argus may change', () => {
    const refused: GridResult = { id: 4, sql: "ALTER SYSTEM SET archive_command = 'x'", cols: [], rows: [],
      error: { error: 'permission denied to set parameter "archive_command"', code: '42501' } }
    const admin = (async () => ({})) as Admin
    renderWithProviders(<ResultsGrid result={refused} narrow={false} level="dba" admin={admin} />)
    expect(screen.queryByRole('button', { name: /Apply as postgres/ })).not.toBeInTheDocument()
    expect(screen.getByText(/You already have DBA access/)).toBeInTheDocument()
  })
})
