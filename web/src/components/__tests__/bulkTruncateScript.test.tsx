import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DatabaseWorkspace } from '~/components/DatabaseWorkspace'
import { TRUNCATE_FACTS_SQL, truncateFactsSQL, truncateSet } from '~/lib/bulkTruncate'
import { renderWithProviders } from '~/test/render'
import { setEditor } from '~/test/editor'
import type { Database } from '~/types/domain'

// The backup step, as a button: what it does is the backups' own test.
vi.mock('~/components/WriteCheck', async (orig) => ({
  ...(await orig<typeof import('~/components/WriteCheck')>()),
  BackupFirst: ({ label, disabled, onGo }: { label: string; disabled: boolean; onGo: () => void }) => (
    <button type="button" disabled={disabled} onClick={onGo}>{label}</button>
  ),
}))

/**
 * A pasted script of TRUNCATE … CASCADE statements stops once, not once per
 * statement: one look at the tables, one phrase, and one TRUNCATE sent with
 * it, without the table PostGIS owns. Before, each statement asked on its
 * own and the trash refused any table another one pointed at.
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
  push(m: unknown) { act(() => { this.onmessage?.({ data: m instanceof ArrayBuffer ? m : JSON.stringify(m) }) }) }
  answer(ans: Record<string, unknown>) { this.push({ type: 'ans', ans }) }
}

function batch(id: number, rows: (string | null)[][]): ArrayBuffer {
  const out: number[] = [(id >>> 24) & 255, (id >>> 16) & 255, (id >>> 8) & 255, id & 255]
  const enc = new TextEncoder()
  for (const r of rows) {
    for (const c of r) {
      if (c === null) { out.push(0); continue }
      const b = enc.encode(c)
      let v = b.length * 2 + 1
      while (v >= 0x80) { out.push((v & 0x7f) | 0x80); v = Math.floor(v / 128) }
      out.push(v)
      out.push(...b)
    }
  }
  return new Uint8Array(out).buffer
}

const db: Database = {
  id: 'd1', assetId: 'a1', hostname: 'core-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'crm', adminUser: '', label: 'staging', policy: {},
  createdBy: '', createdAt: '2026-11-02T00:00:00Z', tunnelConnected: true,
}

const names = ['roles', 'role_permissions', 'users', 'sales', 'spatial_ref_sys']
const script = names.map((n) => `TRUNCATE public.${n} CASCADE;`).join('\n')

describe('A script that only empties tables', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  it('is checked and confirmed once, and runs as one TRUNCATE', async () => {
    renderWithProviders(
      <DatabaseWorkspace database={db} access={{ level: 'write' }} endpoint="/api/v1/postgres"
        getTicket={async () => ({ ticket: 't', role: 'ana', level: 'write' })} />,
    )
    await waitFor(() => expect(FakeSocket.last).not.toBeNull())
    const ws = FakeSocket.last!
    ws.push({ type: 'ready' })
    ws.answer({ id: 0, type: 'ready', level: 'write', role: 'ana@write', version: '16.4' })

    setEditor(script)
    fireEvent.keyDown(screen.getByLabelText('SQL'), { key: 'Enter', ctrlKey: true })

    await waitFor(() => expect(ws.sent.some((r) => r.sql === TRUNCATE_FACTS_SQL)).toBe(true))
    const look = ws.sent.find((r) => r.sql === TRUNCATE_FACTS_SQL)!
    expect(look.params).toEqual(['{' + names.map((n) => `"public.${n}"`).join(',') + '}'])
    ws.answer({ id: look.id, type: 'cols', cols: Array.from({ length: 8 }, (_, i) => ({ name: `c${i}`, type: 'text' })) })
    ws.push(batch(look.id as number, [
      ...names.map((n) => ['table', n, `public.${n}`, '10', '8192', n === 'spatial_ref_sys' ? 'postgis' : null, 'true', null]),
      ...names.map((n) => ['name', n, `public.${n}`, null, null, null, null, null]),
      ['edge', 'role_permissions', null, null, null, null, null, 'roles'],
    ]))
    ws.answer({ id: look.id, type: 'done', tag: 'SELECT 11' })

    expect(await screen.findByText('Empty 4 tables?')).toBeInTheDocument()
    expect(screen.getByText(/Left out: public.spatial_ref_sys\./)).toBeInTheDocument()
    // Nothing that empties anything has been sent yet.
    expect(ws.sent.some((r) => r.op === 'run' && /^TRUNCATE/.test(String(r.sql)))).toBe(false)
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'crm/4 tables' } })
    fireEvent.click(screen.getByRole('button', { name: 'Empty 4 tables' }))

    await waitFor(() => expect(ws.sent.filter((r) => r.op === 'run' && /^TRUNCATE/.test(String(r.sql)))).toHaveLength(1))
    const run = ws.sent.find((r) => r.op === 'run' && /^TRUNCATE/.test(String(r.sql)))!
    expect(run.sql).toBe('TRUNCATE public.roles, public.role_permissions, public.users, public.sales CASCADE')
    expect(run.confirm).toBe('crm/4 tables')
    ws.answer({ id: run.id, type: 'done', tag: 'TRUNCATE TABLE', rows: 40,
      trash: names.slice(0, 4).map((n, i) => ({ id: 50 + i, kind: 'empty', source: `public.${n}`, rows: 10, expires: '2026-12-06T06:00:00Z' })) })
    expect(await screen.findByText(/Emptied 4 tables in one transaction \(40 rows\)/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Put all back' })).toBeInTheDocument()
  })

  // Opens the session as level, sends the script, answers the look, and
  // confirms the four tables; returns the socket and the TRUNCATE sent.
  async function confirmed(level: 'write' | 'owner') {
    renderWithProviders(
      <DatabaseWorkspace database={db} access={{ level }} endpoint="/api/v1/postgres"
        getTicket={async () => ({ ticket: 't', role: 'ana', level })} />,
    )
    await waitFor(() => expect(FakeSocket.last).not.toBeNull())
    const ws = FakeSocket.last!
    ws.push({ type: 'ready' })
    ws.answer({ id: 0, type: 'ready', level, role: `ana@${level}`, version: '16.4' })
    setEditor(script)
    fireEvent.keyDown(screen.getByLabelText('SQL'), { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(ws.sent.some((r) => r.sql === TRUNCATE_FACTS_SQL)).toBe(true))
    const look = ws.sent.find((r) => r.sql === TRUNCATE_FACTS_SQL)!
    ws.answer({ id: look.id, type: 'cols', cols: Array.from({ length: 8 }, (_, i) => ({ name: `c${i}`, type: 'text' })) })
    ws.push(batch(look.id as number, [
      ...names.map((n) => ['table', n, `public.${n}`, '10', '8192', n === 'spatial_ref_sys' ? 'postgis' : null, 'true', null]),
      ...names.map((n) => ['name', n, `public.${n}`, null, null, null, null, null]),
    ]))
    ws.answer({ id: look.id, type: 'done', tag: 'SELECT 10' })
    fireEvent.change(await screen.findByLabelText(/to go ahead/), { target: { value: 'crm/4 tables' } })
    fireEvent.click(screen.getByRole('button', { name: 'Empty 4 tables' }))
    const truncates = () => ws.sent.filter((r) => r.op === 'run' && /^TRUNCATE/.test(String(r.sql)))
    await waitFor(() => expect(truncates()).toHaveLength(1))
    return { ws, truncates }
  }
  const noRoom = { type: 'error', code: 'AR009', error: "A copy of these tables needs about 9 GB, and the database server's disk has 3 GB to spare, so nothing was emptied." }

  it('asks to continue without a copy when the disk has no room, and sends its phrase', async () => {
    const { ws, truncates } = await confirmed('owner')
    ws.answer({ id: truncates()[0]!.id, ...noRoom })
    expect(await screen.findByText('No room for a copy in Trash')).toBeInTheDocument()
    expect(screen.getAllByText(/needs about 9 GB/).length).toBeGreaterThan(0)
    fireEvent.click(screen.getByRole('button', { name: 'Continue without a copy' }))
    await waitFor(() => expect(truncates()).toHaveLength(2))
    expect(truncates()[1]!.confirm).toBe('crm/4 tables without a copy')
    ws.answer({ id: truncates()[1]!.id, type: 'done', tag: 'TRUNCATE TABLE' })
    expect(await screen.findByText(/All 1 statements ran/)).toBeInTheDocument()
  })

  it('stops, emptying nothing, when the person says so', async () => {
    const { ws, truncates } = await confirmed('owner')
    ws.answer({ id: truncates()[0]!.id, ...noRoom })
    fireEvent.click(await screen.findByRole('button', { name: 'Stop' }))
    expect(await screen.findByText(/Trash had no room for a copy, so nothing was emptied/)).toBeInTheDocument()
    expect(truncates()).toHaveLength(1)
  })
})

/*
On MySQL and SQL Server the same script used to stop on every TRUNCATE for
its phrase, and MySQL refused the first table a foreign key pointed at. Now
it is looked at and confirmed once, then runs one TRUNCATE at a time, each
answering its own guard with the phrase the agent asks for.
*/
describe('A script that only empties tables, on MySQL and SQL Server', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  async function open(engine: 'mysql' | 'mssql', stmts: string[], facts: (string | null)[][]) {
    renderWithProviders(
      <DatabaseWorkspace database={{ ...db, engine, dbname: 'shop' }} access={{ level: 'write' }} endpoint="/api/v1/postgres"
        getTicket={async () => ({ ticket: 't', role: 'ana', level: 'write' })} />,
    )
    await waitFor(() => expect(FakeSocket.last).not.toBeNull())
    const ws = FakeSocket.last!
    ws.push({ type: 'ready' })
    ws.answer({ id: 0, type: 'ready', level: 'write', role: 'ana@write', version: '8.0.46' })
    setEditor(stmts.join('\n'))
    fireEvent.keyDown(screen.getByLabelText('SQL'), { key: 'Enter', ctrlKey: true })
    const want = truncateFactsSQL(truncateSet(stmts, engine)!).sql
    await waitFor(() => expect(ws.sent.some((r) => r.sql === want)).toBe(true))
    const look = ws.sent.find((r) => r.sql === want)!
    ws.answer({ id: look.id, type: 'cols', cols: Array.from({ length: 8 }, (_, i) => ({ name: `c${i}`, type: 'text' })) })
    ws.push(batch(look.id as number, facts))
    ws.answer({ id: look.id, type: 'done', tag: 'SELECT' })
    const runs = () => ws.sent.filter((r) => r.op === 'run' && r.sql !== want)
    return { ws, runs }
  }
  const tableRow = (key: string) => ['table', key, null, '5', '16384', null, 'true', null]
  const nameRow = (name: string, key: string) => ['name', key, name, null, null, null, null, null]

  it('empties a MySQL parent and child with key checks off, answering each guard', async () => {
    const { ws, runs } = await open('mysql', ['TRUNCATE parent;', 'TRUNCATE child;'], [
      tableRow('shop.parent'), tableRow('shop.child'), ['edge', 'shop.child', null, null, null, null, null, 'shop.parent'],
      nameRow('parent', 'shop.parent'), nameRow('child', 'shop.child'),
    ])
    expect(await screen.findByText(/their checks are off for this session/)).toBeInTheDocument()
    expect(screen.getByText(/Nothing goes to Trash/)).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'shop/parent, child' } })
    fireEvent.click(screen.getByRole('button', { name: 'Empty 2 tables' }))

    await waitFor(() => expect(runs()).toHaveLength(1))
    expect(runs()[0]!.sql).toBe('SET @argus_fk_checks = @@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS = 0')
    ws.answer({ id: runs()[0]!.id, type: 'done', tag: 'SET' })
    await waitFor(() => expect(runs()).toHaveLength(2))
    expect(runs()[1]).toMatchObject({ sql: 'TRUNCATE TABLE parent' })
    expect(runs()[1]!.confirm).toBeUndefined()
    ws.answer({ id: runs()[1]!.id, type: 'error', code: 'AR002', error: 'TRUNCATE empties parent',
      guard: { code: 'AR002', verb: 'truncate', targets: ['parent'], confirm: 'shop/parent', reason: 'TRUNCATE empties parent' } })
    // No dialog: the person confirmed the set, so the guard's phrase goes back.
    await waitFor(() => expect(runs()).toHaveLength(3))
    expect(runs()[2]).toMatchObject({ sql: 'TRUNCATE TABLE parent', confirm: 'shop/parent' })
    ws.answer({ id: runs()[2]!.id, type: 'done', tag: 'TRUNCATE' })
    await waitFor(() => expect(runs()).toHaveLength(4))
    // The child fails: the checks are put back before the script stops.
    ws.answer({ id: runs()[3]!.id, type: 'error', error: 'Lock wait timeout exceeded' })
    await waitFor(() => expect(runs()).toHaveLength(5))
    expect(runs()[4]!.sql).toBe('SET FOREIGN_KEY_CHECKS = @argus_fk_checks')
    ws.answer({ id: runs()[4]!.id, type: 'done', tag: 'SET' })
    expect(await screen.findByText(/Foreign key checks are back as they were/)).toBeInTheDocument()
  })

  it('refuses a SQL Server set a foreign key points into, and sends nothing', async () => {
    const { runs } = await open('mssql', ['TRUNCATE TABLE parent;', 'TRUNCATE TABLE child;'], [
      tableRow('dbo.parent'), tableRow('dbo.child'), ['edge', 'dbo.child', null, null, null, null, null, 'dbo.parent'],
      nameRow('parent', 'dbo.parent'), nameRow('child', 'dbo.child'),
    ])
    expect(await screen.findByText(/SQL Server will not TRUNCATE a table a foreign key points at/)).toBeInTheDocument()
    expect(screen.queryByLabelText(/to go ahead/)).toBeNull()
    expect(runs()).toHaveLength(0)
  })

  it('runs a SQL Server set in one transaction and rolls it back when one fails', async () => {
    const { ws, runs } = await open('mssql', ['TRUNCATE TABLE a;', 'TRUNCATE TABLE b;'], [
      tableRow('dbo.a'), tableRow('dbo.b'), nameRow('a', 'dbo.a'), nameRow('b', 'dbo.b'),
    ])
    expect(await screen.findByText(/every table is emptied, or none is/)).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'shop/a, b' } })
    fireEvent.click(screen.getByRole('button', { name: 'Empty 2 tables' }))
    await waitFor(() => expect(runs()).toHaveLength(1))
    expect(runs()[0]!.sql).toBe('BEGIN TRANSACTION')
    ws.answer({ id: runs()[0]!.id, type: 'done', tag: '' })
    await waitFor(() => expect(runs()).toHaveLength(2))
    ws.answer({ id: runs()[1]!.id, type: 'done', tag: '' })
    await waitFor(() => expect(runs()).toHaveLength(3))
    ws.answer({ id: runs()[2]!.id, type: 'error', error: 'Cannot truncate table because it is published for replication' })
    await waitFor(() => expect(runs()).toHaveLength(4))
    expect(runs()[3]!.sql).toBe('IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION')
    ws.answer({ id: runs()[3]!.id, type: 'done', tag: '' })
    expect(await screen.findByText(/The transaction was rolled back, so no table was emptied/)).toBeInTheDocument()
  })
})
