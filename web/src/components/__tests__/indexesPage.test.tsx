import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { IndexesPage } from '~/components/indexes/IndexesPage'
import { analyzePgIndexes } from '~/lib/indexes/postgres'
import { mongoShallow } from '~/lib/indexes/mongo'
import { explainUnused } from '~/lib/indexes/model'
import { pgDialect } from '~/lib/indexes/statements'

/*
The Indexes page is the one place indexes are shown on every engine, table
by table. Before it, Postgres showed them only in the Diagram's side panel,
MySQL and MongoDB not at all, and SQL Server as one flat list for the
whole database.
*/

const report = analyzePgIndexes(
  [['public', 'customers', '300', '8192'], ['public', 'orders', '1200', '81920']],
  [
    ['public', 'customers', 'customers_pkey', 'btree', 'true', 'true', 'true', '', '8192', '50', 'id', 'true', ''],
    ['public', 'orders', 'orders_pkey', 'btree', 'true', 'true', 'true', '', '16384', '900', 'id', 'true', ''],
    ['public', 'orders', 'orders_customer_idx', 'btree', 'false', 'false', 'true', '', '8192', '4', 'customer_id', 'false', ''],
    ['public', 'orders', 'orders_customer_date_idx', 'btree', 'false', 'false', 'true', '', '8192', '40', 'customer_id\u001fcreated_at DESC', 'false', ''],
  ],
  [], 14 * 86400,
)

const base = { busy: false, onRefresh: () => {}, narrow: false, blurb: 'Every index.' }

describe('Indexes page', () => {
  it('opens on the table with something to look at, and shows its indexes with their key in order', () => {
    ui(<IndexesPage {...base} report={report} />)
    expect(screen.getByText('orders_customer_idx is covered by orders_customer_date_idx')).toBeInTheDocument()
    const row = screen.getByText('orders_customer_date_idx').closest('tr')!
    expect(within(row).getByText('created_at ↓')).toBeInTheDocument()
    expect(within(screen.getByText('orders_customer_idx').closest('tr')!).getByText('covered')).toBeInTheDocument()
  })

  it('keeps only the tables with a note on “To look at”, and finds by index name', () => {
    ui(<IndexesPage {...base} report={report} />)
    expect(screen.getByRole('button', { name: /public\.customers/ })).toBeInTheDocument()
    fireEvent.click(screen.getByText('To look at 1'))
    expect(screen.queryByRole('button', { name: /public\.customers/ })).toBeNull()
    fireEvent.click(screen.getByText('All 2'))
    fireEvent.change(screen.getByLabelText('Find a table or index'), { target: { value: 'customers_pkey' } })
    expect(screen.queryByRole('button', { name: /public\.orders/ })).toBeNull()
  })

  it('opens where another panel sent it, by bare name, and points at the index', () => {
    ui(<IndexesPage {...base} report={report} focus={{ table: 'customers', index: 'customers_pkey' }} />)
    expect(screen.getByRole('button', { name: /public\.customers/ })).toHaveAttribute('aria-current', 'true')
    expect(screen.getByText('customers_pkey').closest('tr')).toHaveAttribute('data-focused', 'true')
  })

  it('puts a fix in a query tab, never runs it', () => {
    const open = vi.fn()
    ui(<IndexesPage {...base} report={report} onOpenFix={open} />)
    fireEvent.click(screen.getByRole('button', { name: 'Open in Query' }))
    expect(open).toHaveBeenCalledWith(expect.stringContaining('DROP INDEX CONCURRENTLY public.orders_customer_idx;'), expect.any(String))
  })

  it('reads a collection’s indexes when it is opened, below DBA on MongoDB', async () => {
    const load = vi.fn(async () => [{ name: '_id_', columns: [{ name: '_id' }], primary: true }, { name: 'email_1', columns: [{ name: 'email' }], unique: true }])
    ui(<IndexesPage {...base} report={mongoShallow([{ name: 'users', count: 3 }])} tableWord="collection" rowWord="documents" loadTable={load} />)
    expect(await screen.findByText('email_1')).toBeInTheDocument()
    expect(load).toHaveBeenCalledTimes(1)
    expect(screen.getByText('Sizes and uses need DBA; each collection’s indexes are read when you open it.')).toBeInTheDocument()
  })

  it('on a phone, lists the tables first and opens one full width', async () => {
    ui(<IndexesPage {...base} narrow report={report} />)
    fireEvent.click(screen.getByRole('button', { name: /public\.customers/ }))
    await waitFor(() => expect(screen.getByText('customers_pkey')).toBeInTheDocument())
    fireEvent.click(screen.getByRole('button', { name: 'All tables' }))
    expect(screen.getByLabelText('Find a table or index')).toBeInTheDocument()
  })
  it('shows why a never-read index may still be needed, and the answer, on its note', () => {
    // Before, the note said only "never read" and offered a DROP.
    const r = analyzePgIndexes(
      [['public', 'orders', '1200', '81920']],
      [['public', 'orders', 'orders_note_idx', 'btree', 'false', 'false', 'true', '', '8192', '0', 'note', 'false', 'CREATE INDEX orders_note_idx ON public.orders USING btree (note)']],
      [], 41 * 86400,
    )
    ui(<IndexesPage {...base} report={explainUnused(r, { replicas: 1, replicaWord: 'standby', foreignKeys: [] })} />)
    expect(screen.getByText('never read in 41 days')).toBeInTheDocument()
    const box = screen.getByRole('group', { name: 'Why orders_note_idx may still be needed' })
    expect(within(box).getByText(/1 standby read a copy of this server/)).toBeInTheDocument()
    expect(within(box).getByText('No foreign key relies on it.')).toBeInTheDocument()
    expect(within(box).getByText('Check the point marked before dropping it.')).toBeInTheDocument()
  })
  describe('changes, shown as their statements before they run', () => {
    const changes = (run = vi.fn(async () => null as string | null)) => ({
      dialect: pgDialect, needsApproval: true, run,
      loadColumns: async () => [{ name: 'id', type: 'bigint', pk: true }, { name: 'customer_id', type: 'bigint' }, { name: 'status', type: 'text' }, { name: 'created_at', type: 'timestamptz' }],
    })

    it('makes a new index by picking columns, names it, warns of one that already does the job, and asks to create it', async () => {
      const run = vi.fn(async () => null as string | null)
      const refresh = vi.fn()
      ui(<IndexesPage {...base} onRefresh={refresh} report={report} changes={changes(run)} />)
      fireEvent.click(screen.getByRole('button', { name: 'New index on orders' }))
      const dialog = await screen.findByRole('dialog')
      fireEvent.click(await within(dialog).findByText('customer_id'))
      expect(within(dialog).getByText(/Same as orders_customer_idx/)).toBeInTheDocument()
      fireEvent.click(within(dialog).getByText('status'))
      fireEvent.click(within(dialog).getByText('created_at'))
      fireEvent.click(within(dialog).getAllByText('Descending')[2]!)
      expect(within(dialog).getByDisplayValue('orders_customer_id_status_created_at_idx')).toBeInTheDocument()
      fireEvent.click(within(dialog).getByRole('button', { name: 'Ask to create' }))
      await waitFor(() => expect(run).toHaveBeenCalledWith(['CREATE INDEX CONCURRENTLY orders_customer_id_status_created_at_idx\n  ON public.orders USING btree (customer_id, status, created_at DESC);'], undefined))
      expect(refresh).toHaveBeenCalled()
    })

    it('edits an index as build, drop, rename, under one approval', async () => {
      const run = vi.fn(async () => null as string | null)
      ui(<IndexesPage {...base} report={report} changes={changes(run)} />)
      fireEvent.click(screen.getByRole('button', { name: 'Edit orders_customer_idx' }))
      const dialog = await screen.findByRole('dialog')
      fireEvent.click(await within(dialog).findByText('status'))
      expect(within(dialog).getByText('Now')).toBeInTheDocument()
      expect(within(dialog).getByText(/3 statements, run as you, recorded\. Waits for approval like a typed statement, one approval for all\./)).toBeInTheDocument()
      fireEvent.click(within(dialog).getByRole('button', { name: 'Ask to change' }))
      await waitFor(() => expect(run).toHaveBeenCalledWith([
        'CREATE INDEX CONCURRENTLY orders_customer_idx_new\n  ON public.orders USING btree (customer_id, status);',
        'DROP INDEX CONCURRENTLY public.orders_customer_idx;',
        'ALTER INDEX public.orders_customer_idx_new RENAME TO orders_customer_idx;',
      ], ['DROP INDEX CONCURRENTLY IF EXISTS public.orders_customer_idx_new;']))
    })

    it('reviews the drop a note suggests, and shows what the server said when it refused', async () => {
      const run = vi.fn(async () => 'must be owner of index orders_customer_idx')
      ui(<IndexesPage {...base} report={report} changes={changes(run)} />)
      fireEvent.click(screen.getByRole('button', { name: 'Review drop' }))
      const dialog = await screen.findByRole('dialog')
      fireEvent.click(within(dialog).getByRole('button', { name: 'Ask to drop' }))
      expect(await within(dialog).findByText('It did not run: must be owner of index orders_customer_idx')).toBeInTheDocument()
      expect(run).toHaveBeenCalledWith(['DROP INDEX CONCURRENTLY public.orders_customer_idx;'], undefined)
    })

    it('never offers to edit or drop a primary key', async () => {
      ui(<IndexesPage {...base} report={report} changes={changes()} focus={{ table: 'public.customers' }} />)
      expect(screen.getByRole('button', { name: 'Edit customers_pkey' })).toBeDisabled()
      fireEvent.click(screen.getByRole('button', { name: 'More for customers_pkey' }))
      expect(await screen.findByRole('menuitem', { name: 'Drop…' })).toBeDisabled()
    })
  })
})
