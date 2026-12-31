import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DatabaseWorkspace } from '~/components/DatabaseWorkspace'
import { renderWithProviders } from '~/test/render'
import type { DBLevel, Database } from '~/types/domain'
import { TABLE_DDL_SQL } from '~/lib/sqlGen'
import { TARGET_BY_NAME_SQL } from '~/lib/rowEdit'
import { OWNER_ROLES_SQL, SCHEMA_OWNERS_SQL } from '~/lib/pgOwners'
import { maintCalls } from '~/lib/maintApi'

/**
 * The schema tree's generators: an object's DDL, or a statement for a table,
 * opens in a new tab; the table designer writes a CREATE TABLE. Nothing runs
 * but the catalogue reads.
 */

class FakeSocket {
  static last: FakeSocket | null = null
  static OPEN = 1
  readyState = 1
  binaryType = ''
  sent: Record<string, unknown>[] = []
  onmessage: ((ev: { data: unknown }) => void) | null = null
  onclose: (() => void) | null = null
  url: string
  constructor(url: string) { this.url = url; FakeSocket.last = this }
  send(frame: string) { this.sent.push((JSON.parse(frame) as { req: Record<string, unknown> }).req) }
  close() {}
  push(m: unknown) { act(() => { this.onmessage?.({ data: typeof m === 'string' || m instanceof ArrayBuffer ? m : JSON.stringify(m) }) }) }
  answer(ans: Record<string, unknown>) { this.push({ type: 'ans', ans }) }
}

function batch(id: number, rows: (string | null)[][]): ArrayBuffer {
  const out: number[] = [(id >>> 24) & 255, (id >>> 16) & 255, (id >>> 8) & 255, id & 255]
  const enc = new TextEncoder()
  for (const r of rows) for (const c of r) {
    if (c === null) { out.push(0); continue }
    const b = enc.encode(c)
    let v = b.length * 2 + 1
    while (v >= 0x80) { out.push((v & 0x7f) | 0x80); v = Math.floor(v / 128) }
    out.push(v, ...b)
  }
  return new Uint8Array(out).buffer
}

const db: Database = {
  id: 'd1', assetId: 'a1', hostname: 'core-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'orders', adminUser: '', label: 'staging', policy: {},
  createdBy: '', createdAt: '2026-11-02T00:00:00Z', tunnelConnected: true,
}

async function open(level: DBLevel = 'owner') {
  renderWithProviders(
    <DatabaseWorkspace database={db} access={{ level }} endpoint="/api/v1/postgres"
      getTicket={async () => ({ ticket: 't', role: 'ana', level })} />,
  )
  await waitFor(() => expect(FakeSocket.last).not.toBeNull())
  const ws = FakeSocket.last!
  ws.push({ type: 'ready' })
  ws.answer({ id: 0, type: 'ready', level, role: `ana@${level}`, version: '16.4',
    levels: { read: 'argus_read_orders', write: 'argus_write_orders', owner: 'argus_owner_orders', dba: 'argus_dba_orders' } })
  // The tree: one schema with one table.
  await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'schemas')).toBe(true))
  for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'schemas')) ws.answer({ id: r.id, type: 'schema', objects: [{ name: 'public', kind: 'schema' }] })
  await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'objects')).toBe(true))
  for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'objects')) ws.answer({ id: r.id, type: 'schema', objects: [{ name: 'orders', kind: 'table', owner: 'shop' }] })
  return ws
}

const runOf = (ws: FakeSocket, sql: string) => ws.sent.find((r) => r.op === 'run' && r.sql === sql)

async function answerRows(ws: FakeSocket, sql: string, rows: (string | null)[][], ncols: number) {
  await waitFor(() => expect(runOf(ws, sql)).toBeDefined())
  const r = runOf(ws, sql)!
  ws.answer({ id: r.id, type: 'cols', cols: Array.from({ length: ncols }, (_, i) => ({ name: `c${i}`, type: 'text' })) })
  ws.push(batch(r.id as number, rows))
  ws.answer({ id: r.id, type: 'done', tag: `SELECT ${rows.length}` })
  return r
}

describe('Generators in the schema tree', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  it('opens a table\'s DDL in a new tab', async () => {
    const ws = await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText(/DDL \(CREATE TABLE\)/))
    const r = await answerRows(ws, TABLE_DDL_SQL, [['CREATE TABLE public.orders (\n    id bigint\n);']], 1)
    expect(r.params).toEqual(['public.orders'])
    expect(await screen.findByText('orders DDL')).toBeInTheDocument()
  })

  it('writes an UPDATE for the table with parameters for its values', async () => {
    const ws = await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText('UPDATE'))
    await answerRows(ws, TARGET_BY_NAME_SQL, [
      ['public.orders', '1', 'id', 'bigint', 'true', 'true', 'false', null, '1', 'a'],
      ['public.orders', '2', 'note', 'text', 'false', 'false', 'false', null, '1', ''],
    ], 10)
    expect(await screen.findByText('update orders')).toBeInTheDocument()
    // The tab's parameters show a field for each :name.
    expect(await screen.findByLabelText('Value for :note')).toBeInTheDocument()
    expect(screen.getByLabelText('Value for :id')).toBeInTheDocument()
    expect(ws.sent.some((r) => r.op === 'run' && typeof r.sql === 'string' && /^UPDATE/.test(r.sql))).toBe(false)
  })

  it('designs a new table and opens its CREATE TABLE', async () => {
    const ws = await open()
    fireEvent.click(await screen.findByRole('button', { name: 'New table in public' }))
    await answerRows(ws, SCHEMA_OWNERS_SQL, [['public', 'postgres', 'false'], ['shop', 'shop', 'true']], 3)
    const dialog = await screen.findByRole('dialog')
    fireEvent.change(within(dialog).getByLabelText('Table name'), { target: { value: 'invoices' } })
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add column' }))
    fireEvent.change(within(dialog).getByLabelText('Name of column 2'), { target: { value: 'amount' } })
    expect(within(dialog).getByText((_, el) => el?.tagName === 'PRE' && el.textContent ===
      'CREATE TABLE public.invoices (\n    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,\n    amount text\n);')).toBeInTheDocument()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Open in a new tab' }))
    expect(await screen.findByText('create invoices')).toBeInTheDocument()
  })

  // The + on a schema row shows only on hover, which is no way to find
  // it: New table is a button with words above the tree, and the new table
  // may go in any schema.
  it('makes New table a visible button, with the schema to put it in', async () => {
    const ws = await open()
    fireEvent.click(screen.getByRole('button', { name: 'New table' }))
    await answerRows(ws, SCHEMA_OWNERS_SQL, [['public', 'postgres', 'false'], ['shop', 'shop', 'true']], 3)
    const dialog = await screen.findByRole('dialog', { name: 'New table in public' })
    fireEvent.click(within(dialog).getByLabelText('Schema'))
    fireEvent.click(await screen.findByRole('option', { name: 'shop', hidden: true }))
    fireEvent.change(within(dialog).getByLabelText('Table name'), { target: { value: 'invoices' } })
    expect(within(dialog).getByText((_, el) => el?.tagName === 'PRE' && el.textContent?.startsWith('CREATE TABLE shop.invoices (') === true)).toBeInTheDocument()
    // Below DBA a table belongs to the level, and opens in a tab as before.
    expect(within(dialog).queryByText('Who owns the new table')).toBeNull()
    expect(within(dialog).getByRole('button', { name: 'Open in a new tab' })).toBeEnabled()
  })

  // A table a DBA typed into a tab belonged to Argus's DBA level, which the
  // application could not use, and handing it over meant typing ALTER …
  // OWNER TO and waiting for the refusal to offer it. At DBA the designer
  // offers the schema's owner and sends the CREATE TABLE to Argus for it.
  it('at DBA, asks Argus to make the new table as its schema’s owner', async () => {
    const sql = 'CREATE TABLE shop.invoices (\n    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY\n);'
    const target = { object: 'schema' as const, schema: 'shop' }
    const check = vi.spyOn(maintCalls, 'check').mockResolvedValue({ statement: sql.replace(/;$/, ''), target, weight: 'locks', waits: true })
    const sent = vi.spyOn(maintCalls, 'run').mockResolvedValue({ id: 'r1', databaseId: 'd1', kind: 'pg.as_owner', target, statement: sql,
      weight: 'locks', state: 'waiting', requestedBy: 'ana@corp.example', cleanedUp: [], createdAt: '', updatedAt: '' })
    const ws = await open('dba')
    fireEvent.click(screen.getByRole('button', { name: 'New table' }))
    await answerRows(ws, SCHEMA_OWNERS_SQL, [['shop', 'shop', 'true'], ['public', 'postgres', 'false']], 3)
    const dialog = await screen.findByRole('dialog', { name: 'New table in shop' })
    fireEvent.change(within(dialog).getByLabelText('Table name'), { target: { value: 'invoices' } })
    // Running it now, as the level, needs nobody: that is the default.
    expect(within(dialog).getByRole('radio', { name: /Argus’s level, argus_dba_orders/ })).toBeChecked()
    expect(within(dialog).getByRole('button', { name: 'Open in a new tab' })).toBeEnabled()
    fireEvent.click(within(dialog).getByRole('radio', { name: /The schema’s owner, shop/ }))
    fireEvent.click(within(dialog).getByRole('button', { name: 'Ask Argus to make it…' }))
    await waitFor(() => expect(check).toHaveBeenCalledWith('d1', { kind: 'pg.as_owner', options: { sql } }))
    const ask = await screen.findByRole('dialog', { name: 'Make the table as its schema’s owner' })
    expect(within(ask).getByTestId('as-owner-create')).toHaveTextContent(/owner of schema shop, so it belongs to that role/)
    fireEvent.click(within(ask).getByRole('button', { name: 'Send for approval' }))
    await waitFor(() => expect(sent).toHaveBeenCalledWith('d1', { kind: 'pg.as_owner', target, options: { sql }, reason: undefined }))
    expect(ws.sent.some((r) => r.op === 'run' && typeof r.sql === 'string' && /^CREATE TABLE/.test(r.sql))).toBe(false)
    check.mockRestore()
    sent.mockRestore()
  })

  it('at DBA, says a table in a schema Argus will not act for belongs to the level', async () => {
    const ws = await open('dba')
    fireEvent.click(screen.getByRole('button', { name: 'New table' }))
    await answerRows(ws, SCHEMA_OWNERS_SQL, [['public', 'postgres', 'false']], 3)
    const dialog = await screen.findByRole('dialog', { name: 'New table in public' })
    expect(within(dialog).getByTestId('designer-owner-note')).toHaveTextContent(/belong to Argus’s level \(argus_dba_orders\), because Argus does not act as postgres/)
    expect(within(dialog).getByRole('button', { name: 'Open in a new tab' })).toBeInTheDocument()
  })

  // Changing an owner was only offered under the "must be owner" refusal
  // of an ALTER … OWNER TO someone had to know to type.
  it('at DBA, changes a table\'s owner from its menu, with approval', async () => {
    const target = { object: 'relation' as const, schema: 'public', table: 'orders' }
    const check = vi.spyOn(maintCalls, 'check').mockResolvedValue({ statement: 'ALTER TABLE public.orders OWNER TO billing', target, weight: 'locks', waits: true, handsTo: 'billing' })
    const ws = await open('dba')
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText('Change owner…'))
    await answerRows(ws, OWNER_ROLES_SQL, [['billing', 'true'], ['shop', 'true'], ['reporting', 'false']], 2)
    const dialog = await screen.findByRole('dialog', { name: 'Change the owner of public.orders' })
    expect(within(dialog).getByText('shop')).toBeInTheDocument()
    fireEvent.click(await within(dialog).findByLabelText('New owner'))
    const billing = await screen.findByRole('option', { name: 'billing (signs in)', hidden: true })
    // The present owner is not offered.
    expect(screen.getByRole('option', { name: 'reporting', hidden: true })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /^shop/, hidden: true })).toBeNull()
    fireEvent.click(billing)
    expect(within(dialog).getByText('ALTER TABLE public.orders OWNER TO billing;')).toBeInTheDocument()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Continue' }))
    await waitFor(() => expect(check).toHaveBeenCalledWith('d1', { kind: 'pg.as_owner', options: { sql: 'ALTER TABLE public.orders OWNER TO billing;' } }))
    const ask = await screen.findByRole('dialog', { name: 'Change the owner' })
    expect(within(ask).getByTestId('as-owner-handover')).toHaveTextContent(/hands public\.orders to billing/)
    check.mockRestore()
  })

  it('opens the Indexes page at the table from its menu', async () => {
    await open('dba')
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText('Indexes, new index…'))
    expect(await screen.findByText('Reading the indexes…')).toBeInTheDocument()
  })

  it('offers Change owner… at DBA only', async () => {
    await open('owner')
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    expect(await screen.findByText('Design table…')).toBeInTheDocument()
    expect(screen.queryByText('Change owner…')).toBeNull()
  })

  it('offers no designer at read access', async () => {
    await open('read')
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    expect(await screen.findByText(/DDL \(CREATE TABLE\)/)).toBeInTheDocument()
    expect(screen.queryByText('Design table…')).toBeNull()
    expect(screen.queryByRole('button', { name: 'New table in public' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'New table' })).toBeNull()
  })

  it('imports a CSV file into a table in one transaction', async () => {
    const ws = await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText('Import from CSV or Excel…'))
    await answerRows(ws, TARGET_BY_NAME_SQL, [
      ['public.orders', '1', 'id', 'integer', 'true', 'false', 'false', null, '1', ''],
      ['public.orders', '2', 'note', 'text', 'false', 'false', 'false', null, '1', ''],
    ], 10)
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByRole('button', { name: 'Excel template' })).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: 'CSV template' })).toBeInTheDocument()
    const input = dialog.ownerDocument.querySelector('input[type=file]') as HTMLInputElement
    const file = new File(['id,note\n1,first\n2,"second, with a comma"\n'], 'orders.csv', { type: 'text/csv' })
    fireEvent.change(input, { target: { files: [file] } })
    expect(await within(dialog).findByText('2 rows')).toBeInTheDocument()
    expect(within(dialog).getByText('second, with a comma')).toBeInTheDocument()
    const before = ws.sent.filter((r) => r.op === 'run').length
    fireEvent.click(within(dialog).getByRole('button', { name: 'Import 2 rows' }))
    const nth = async (n: number, ans: Record<string, unknown>) => {
      await waitFor(() => expect(ws.sent.filter((r) => r.op === 'run').length).toBeGreaterThanOrEqual(before + n))
      const r = ws.sent.filter((x) => x.op === 'run')[before + n - 1]!
      ws.answer({ id: r.id, ...ans })
      return r
    }
    expect((await nth(1, { type: 'done', tag: 'BEGIN' })).sql).toBe('BEGIN')
    const ins = await nth(2, { type: 'done', tag: 'INSERT 0 2' })
    expect(ins.sql).toBe('INSERT INTO public.orders (id, note)\nVALUES (CAST($1 AS integer), CAST($2 AS text)),\n       (CAST($3 AS integer), CAST($4 AS text))')
    expect(ins.params).toEqual(['1', 'first', '2', 'second, with a comma'])
    expect((await nth(3, { type: 'done', tag: 'COMMIT' })).sql).toBe('COMMIT')
    expect(await within(dialog).findByText(/Imported: 2 rows went into public.orders/)).toBeInTheDocument()
  })

  it('will not import a file with problems, and says where they are', async () => {
    const ws = await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Generate for orders' }))
    fireEvent.click(await screen.findByText('Import from CSV or Excel…'))
    await answerRows(ws, TARGET_BY_NAME_SQL, [
      ['public.orders', '1', 'id', 'integer', 'true', 'false', 'false', null, '1', ''],
    ], 10)
    const dialog = await screen.findByRole('dialog')
    const input = dialog.ownerDocument.querySelector('input[type=file]') as HTMLInputElement
    fireEvent.change(input, { target: { files: [new File(['id\nseven\n'], 'x.csv')] } })
    expect(await within(dialog).findByText('Row 2, id: must be a whole number')).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: /^Import/ })).toBeDisabled()
  })
})
