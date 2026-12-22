import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { railFit } from '~/components/DatabaseShell'
import { DatabaseWorkspace, railCountQueries, railFor, usualOwner, withBackupAge, withCounts } from '~/components/DatabaseWorkspace'
import { renderWithProviders } from '~/test/render'
import type { DBLevel, Database, DatabaseBackup } from '~/types/domain'
import { compactCount } from '~/components/DatabaseWorkspace'

/**
 * The workspace's layout: one header, and one rail holding the editor, the
 * diagram and every administration panel (plans/database-page-layout).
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

const db: Database = {
  id: 'd1', assetId: 'a1', hostname: 'core-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'orders', adminUser: '', label: 'staging', policy: {},
  createdBy: '', createdAt: '2026-11-02T00:00:00Z', tunnelConnected: true,
}

async function open(level: DBLevel = 'owner', database: Database = db, initialPanel?: string,
  schemas: Record<string, unknown>[] = [{ name: 'public', kind: 'schema' }]) {
  renderWithProviders(
    <DatabaseWorkspace database={database} access={{ level }} endpoint="/api/v1/postgres" initialPanel={initialPanel}
      getTicket={async () => ({ ticket: 't', role: 'ana', level })} />,
  )
  await waitFor(() => expect(FakeSocket.last).not.toBeNull())
  const ws = FakeSocket.last!
  ws.push({ type: 'ready' })
  ws.answer({ id: 0, type: 'ready', level, role: `ana@${level}`, version: '16.4' })
  // Opened on a Manage panel, the tree is not on screen to ask for anything.
  if (initialPanel) return ws
  // The tree: one schema with one table.
  await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'schemas')).toBe(true))
  for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'schemas')) ws.answer({ id: r.id, type: 'schema', objects: schemas })
  await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'objects')).toBe(true))
  for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'objects')) ws.answer({ id: r.id, type: 'schema', objects: [{ name: 'orders', kind: 'table', detail: '48 MB', count: 214_118 }] })
  return ws
}


describe('Workspace layout', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  const rail = () => screen.getByRole('navigation', { name: 'Database' })

  it('keeps the object tree to the schema and puts every panel on one rail', async () => {
    await open()
    // On the editor the rail is folded to icons, Query current.
    expect(within(rail()).getByRole('button', { name: 'Query' })).toHaveAttribute('aria-current', 'page')
    expect(screen.queryByRole('tablist', { name: 'View' })).not.toBeInTheDocument()
    // The tree has the table, with its estimated rows, and no admin links.
    expect(await screen.findByLabelText('about 214,118 rows')).toHaveTextContent('≈214k')
    expect(screen.queryByText('Administration')).not.toBeInTheDocument()

    // A panel opens straight from the rail, which then opens wide.
    fireEvent.click(within(rail()).getByRole('button', { name: 'Trash' }))
    expect(within(rail()).getByRole('button', { name: /Trash/ })).toHaveAttribute('aria-current', 'page')
    expect(within(rail()).getByText('Look after')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Back to the query editor' })).not.toBeInTheDocument()
    expect(screen.queryByLabelText('about 214,118 rows')).not.toBeInTheDocument()

    // Query goes back to the editor and its tree.
    fireEvent.click(within(rail()).getByRole('button', { name: /Query/ }))
    expect(screen.getByLabelText('SQL')).toBeInTheDocument()
    expect(within(rail()).getByRole('button', { name: 'Query' })).toHaveAttribute('aria-current', 'page')
  })

  it('lists every Postgres panel, Diagram included, in its section', async () => {
    await open('owner', db, 'backups')
    const names = within(rail()).getAllByRole('button').map((b) => b.textContent).filter(Boolean)
    expect(names).toEqual([
      'Query', 'Diagram', 'Activity & locks', 'Performance', 'Indexes', 'Partitions', 'Maintenance', 'Change capture', 'Backups', 'Point-in-time', 'Data changes', 'Trash',
      'Tuning', 'Connections', 'Pooling', 'Roles & access', 'Extensions', 'Replication', 'Cluster', 'Network', 'Sign-in rules',
    ])
    // Below DBA the DBA section says so once, and each of its items carries a lock.
    expect(within(rail()).getByText('Needs DBA')).toBeInTheDocument()
    expect(within(rail()).getAllByLabelText('needs DBA access')).toHaveLength(10)
  })

  it('names a schema owner once above the tree, and on a row only when it differs', async () => {
    // Every row used to read "owner argus_dba_osiris_prod · 5", the same long
    // role 27 times, cut with "…" at a different point on each row, which put
    // the counts and the + buttons in a ragged column.
    await open('owner', db, undefined, [
      { name: 'public', kind: 'schema', detail: 'app_owner' },
      { name: 'audit', kind: 'schema', detail: 'app_owner', count: 5 },
      { name: 'argus_auth', kind: 'schema', detail: 'postgres' },
    ])
    expect(await screen.findByText(/unless shown/)).toHaveTextContent('Owner app_owner unless shown')
    expect(screen.queryByText('owner app_owner')).not.toBeInTheDocument()
    expect(screen.getByText('owner postgres')).toBeInTheDocument()
    // The count has one column of its own, and says what it counts.
    expect(screen.getByLabelText('5 tables')).toHaveTextContent('5')
    // The owner is still on the row, in its hover text.
    expect(screen.getByTitle('audit · owner app_owner · 5 tables')).toBeInTheDocument()
  })

  it('finds the owner most schemas share, and none when no two do', () => {
    const s = (detail?: string) => ({ name: 'x', kind: 'schema', detail })
    expect(usualOwner([s('a'), s('b'), s('a')])).toBe('a')
    expect(usualOwner([s('a'), s('b')])).toBeUndefined()
    expect(usualOwner([s('a')])).toBe('a')
    expect(usualOwner([s(), s()])).toBeUndefined()
    expect(usualOwner(null)).toBeUndefined()
  })

  it('fits the folded rail to the window, the rest under More, the current panel always shown', () => {
    // On a short window the folded rail ran its icons off the bottom of the
    // page, and then scrolled them with the last one cut in half.
    const items = railFor('postgres')
    expect(railFit(items, 'query', 0).more).toEqual([])
    expect(railFit(items, 'query', 2000).more).toEqual([])
    const short = railFit(items, 'query', 420)
    expect(short.more.length).toBeGreaterThan(0)
    expect(short.shown.length + short.more.length).toBe(items.length)
    expect(short.shown.map((i) => i.key)).toContain('query')
    // A panel that would have gone under More stays on the rail while open.
    const last = items[items.length - 1]!.key
    expect(railFit(items, last, 420).shown.map((i) => i.key)).toContain(last)
  })

  it('gives MySQL and MariaDB their own Activity & locks, once, at DBA', () => {
    // MySQL had no Activity panel: Postgres's reads pg_stat_activity, and the
    // person's MySQL user sees only its own threads.
    const my = railFor('mysql').filter((i) => i.key === 'activity')
    expect(my).toHaveLength(1)
    expect(my[0]!.dba).toBe(true)
    expect(railFor('postgres').filter((i) => i.key === 'activity')).toHaveLength(1)
    expect(railFor('postgres').find((i) => i.key === 'activity')!.dba).toBeFalsy()
  })

  it('gives MySQL and MariaDB their own Roles & access, once, at DBA', () => {
    // Postgres's Roles & access reads pg_roles; MySQL's accounts and grants
    // are its own, read by the agent as the administrator.
    const my = railFor('mysql').filter((i) => i.key === 'roles')
    expect(my).toHaveLength(1)
    expect(my[0]!.dba).toBe(true)
    expect(my[0]!.hint).toMatch(/accounts/)
    expect(railFor('postgres').filter((i) => i.key === 'roles')).toHaveLength(1)
  })

  it('gives MySQL and MariaDB Integrity and Events at DBA, and Postgres neither', () => {
    // Postgres has no Integrity panel and no events; SQL Server's Integrity is
    // DBCC CHECKDB, in its own list.
    const keys = railFor('mysql').filter((i) => i.key === 'integrity' || i.key === 'events')
    expect(keys.map((i) => i.key)).toEqual(['integrity', 'events'])
    expect(keys.every((i) => i.dba)).toBe(true)
    expect(railFor('postgres').some((i) => i.key === 'integrity' || i.key === 'events')).toBe(false)
  })

  it('gives ClickHouse one Maintenance, beside Performance', () => {
    const keys = railFor('clickhouse').map((i) => i.key)
    expect(keys.filter((k) => k === 'maintenance')).toHaveLength(1)
    expect(keys.indexOf('maintenance')).toBe(keys.indexOf('performance') + 1)
    expect(railFor('clickhouse').find((i) => i.key === 'maintenance')!.hint).toMatch(/detached parts/)
  })

  it('opens on the panel a link names', async () => {
    await open('owner', db, 'backups')
    expect(within(rail()).getByRole('button', { name: /Backups/ })).toHaveAttribute('aria-current', 'page')
  })

  it('keeps the rail where the person pinned it', async () => {
    await open()
    // Folded on the editor; pinning it open survives a reload.
    fireEvent.click(screen.getByRole('button', { name: 'Open the menu' }))
    expect(within(rail()).getByText('Work')).toBeInTheDocument()
    expect(localStorage.getItem('argus-db-rail')).toBe('open')
  })

  it('marks a production database across the top of the header', async () => {
    await open('read', { ...db, label: 'production' })
    const header = screen.getByRole('banner')
    expect(header).toHaveAttribute('data-env', 'production')
    expect(header.style.boxShadow).toContain('rose')
    expect(within(header).getByText('orders')).toBeInTheDocument()
    expect(within(header).getByText('core-db-01')).toBeInTheDocument()
    expect(within(header).getByText(/Postgres 16\.4/)).toBeInTheDocument()
    // One strip: the approval rule, the level and the recording.
    const strip = within(header).getByTestId('trust-strip')
    expect(strip).toHaveTextContent(/Changes need approval/)
    expect(strip).toHaveTextContent(/You can READ/)
    expect(strip).toHaveTextContent(/Recorded/)
  })
})

describe('MySQL workspace', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  it('shows the panels it has on the rail, Activity & locks among them', async () => {
    await open('owner', { ...db, engine: 'mysql', port: 3306 }, 'network')
    const names = within(screen.getByRole('navigation', { name: 'Database' })).getAllByRole('button').map((b) => b.textContent).filter(Boolean)
    expect(names).toEqual(['Query', 'Diagram', 'Activity & locks', 'Performance', 'Indexes', 'Partitions', 'Integrity', 'Maintenance', 'Change capture', 'Backups', 'Tuning', 'Roles & access', 'Replication', 'Events', 'Cluster', 'Network'])
  })

  it('draws the Diagram from MySQL’s own catalogue, on the session’s database', async () => {
    // The Diagram was Postgres's alone: its statements read pg_class.
    const ws = await open('read', { ...db, engine: 'mysql', port: 3306, dbname: 'shop' }, undefined, [{ name: 'shop', kind: 'schema' }])
    fireEvent.click(within(screen.getByRole('navigation', { name: 'Database' })).getByRole('button', { name: 'Diagram' }))
    await waitFor(() => expect(ws.sent.filter((r) => r.op === 'schema' && r.kind === 'schemas').length).toBeGreaterThan(1))
    for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'schemas')) ws.answer({ id: r.id, type: 'schema', objects: [{ name: 'shop', kind: 'schema' }] })
    await waitFor(() => expect(ws.sent.some((r) => r.op === 'run' && String(r.sql).includes('information_schema.TABLES'))).toBe(true))
    const sql = String(ws.sent.find((r) => r.op === 'run' && String(r.sql).includes('information_schema.TABLES'))!.sql)
    expect(sql).toContain("TABLE_SCHEMA = 'shop'")
    expect(ws.sent.some((r) => r.op === 'run' && String(r.sql).includes('pg_class'))).toBe(false)
  })
})

describe('SQL Server workspace', () => {
  beforeEach(() => { localStorage.clear(); vi.stubGlobal('WebSocket', FakeSocket) })
  afterEach(() => { vi.unstubAllGlobals(); FakeSocket.last = null })

  it('lists its own panels, opens dbo, and names the release', async () => {
    const ms: Database = { ...db, engine: 'mssql', port: 1433, dbname: 'sales' }
    renderWithProviders(
      <DatabaseWorkspace database={ms} access={{ level: 'write' }} endpoint="/api/v1/postgres"
        getTicket={async () => ({ ticket: 't', role: 'ana', level: 'write' })} />,
    )
    await waitFor(() => expect(FakeSocket.last).not.toBeNull())
    const ws = FakeSocket.last!
    ws.push({ type: 'ready' })
    ws.answer({ id: 0, type: 'ready', level: 'write', role: 'ana@write', version: '16.0.4135.4' })
    expect(screen.getByText(/SQL Server 2022 \(16\.0\.4135\.4\)/)).toBeInTheDocument()
    await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'schemas')).toBe(true))
    for (const r of ws.sent.filter((x) => x.op === 'schema' && x.kind === 'schemas')) ws.answer({ id: r.id, type: 'schema', objects: [{ name: 'dbo', kind: 'schema' }, { name: 'sales', kind: 'schema' }] })
    // dbo opens by itself, as public does on Postgres; other schemas wait for a click.
    await waitFor(() => expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'objects' && r.schema === 'dbo')).toBe(true))
    expect(ws.sent.some((r) => r.op === 'schema' && r.kind === 'objects' && r.schema === 'sales')).toBe(false)

    // SQL Server's own panels, and the Diagram from its catalogue; each but
    // Change capture and Backups at DBA only.
    const rail = () => screen.getByRole('navigation', { name: 'Database' })
    fireEvent.click(within(rail()).getByRole('button', { name: 'Activity & blocking' }))
    expect(within(rail()).getAllByRole('button').map((b) => b.textContent).filter(Boolean)).toEqual([
      'Query', 'Diagram', 'Activity & blocking', 'Performance', 'Indexes', 'Partitions', 'Integrity', 'Maintenance', 'Change capture', 'Backups',
      'Agent jobs', 'Replication', 'Cluster', 'Logins & access', 'Settings', 'Network', 'Tuning',
    ])
    expect(within(rail()).getAllByLabelText('needs DBA access')).toHaveLength(11)
    expect(await screen.findByText('Activity & blocking needs DBA access')).toBeInTheDocument()
    fireEvent.click(within(rail()).getByRole('button', { name: /Logins & access/ }))
    expect(await screen.findByText('Logins & access needs DBA access')).toBeInTheDocument()
    expect(ws.sent.some((r) => r.op === 'admin')).toBe(false)
  })
})

describe('compactCount', () => {
  it('shortens without rounding up into the next unit', () => {
    expect(compactCount(940)).toBe('940')
    expect(compactCount(12_400)).toBe('12k')
    expect(compactCount(1_240)).toBe('1.2k')
    expect(compactCount(999_400)).toBe('999k')
    expect(compactCount(999_800)).toBe('1M')
    expect(compactCount(1_200_000)).toBe('1.2M')
  })
})

describe('withBackupAge', () => {
  const now = Date.parse('2026-11-28T12:00:00Z')
  const items = railFor('postgres')
  const b = (state: string, at: string) => ({ state, startedAt: at, finishedAt: at } as unknown as DatabaseBackup)
  it('shows the age of a recent backup beside Backups only', () => {
    const out = withBackupAge(items, b('done', '2026-11-28T10:00:00Z'), now)
    expect(out.find((i) => i.key === 'backups')?.count).toEqual({ text: '2h ago', tone: undefined })
    expect(out.filter((i) => i.count)).toHaveLength(1)
  })
  it('flags a day-old backup and a failed one', () => {
    expect(withBackupAge(items, b('done', '2026-11-26T12:00:00Z'), now).find((i) => i.key === 'backups')?.count?.tone).toBe('pending')
    expect(withBackupAge(items, b('failed', '2026-11-28T11:00:00Z'), now).find((i) => i.key === 'backups')?.count).toEqual({ text: 'failed', tone: 'denied' })
  })
  it('leaves the rail alone with no backup', () => {
    expect(withBackupAge(items, undefined, now)).toBe(items)
  })
})

describe('rail counts', () => {
  const read = (key: string, row: (string | null)[], level: DBLevel = 'dba') =>
    railCountQueries('postgres', level).find((q) => q.key === key)?.read(row)
  it('names connections waiting on a lock first, then idle transactions', () => {
    expect(read('activity', ['1', '3'])).toEqual({ text: '1 waiting', tone: 'denied' })
    expect(read('activity', ['0', '2'])).toEqual({ text: '2 idle in tx', tone: 'pending' })
    expect(read('activity', ['0', '0'])).toBeUndefined()
  })
  it('counts replication only for a DBA, and flags a subscription that is off', () => {
    expect(railCountQueries('postgres', 'write').map((q) => q.key)).toEqual(['activity'])
    expect(read('replication', ['2', '4', '0', '1'])).toEqual({ text: '7' })
    expect(read('replication', ['2', '4', '2', '1'])).toEqual({ text: '2 off', tone: 'denied' })
  })
  it('asks nothing of MySQL, and SQL Server only for a DBA', () => {
    expect(railCountQueries('mysql', 'dba')).toEqual([])
    expect(railCountQueries('mssql', 'read')).toEqual([])
    expect(railCountQueries('mssql', 'dba').map((q) => q.key)).toEqual(['activity'])
  })
  it('puts a count on its item and keeps the backup age', () => {
    const items = withBackupAge(railFor('postgres'), { state: 'done', startedAt: new Date().toISOString() } as unknown as DatabaseBackup)
    const out = withCounts(items, { activity: { text: '1 waiting', tone: 'denied' }, backups: { text: 'x' } })
    expect(out.find((i) => i.key === 'activity')?.count?.text).toBe('1 waiting')
    expect(out.find((i) => i.key === 'backups')?.count?.text).toBe('0m ago')
  })
})
