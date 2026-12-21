import { describe, expect, it, vi } from 'vitest'
import { screen, waitFor, fireEvent, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { ExtensionsPanel, updateTarget } from '~/components/DatabaseExtensions'
import { ReplicationPanel, fmtLag, slotReader, slotState, subscriptionStatus, type PGSlot, type PGSubscription } from '~/components/DatabaseReplication'
import type { Database } from '~/types/domain'
import { parseRecording } from '~/components/PostgresReplay'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'

/*
The two panels are gated at DBA, send the agent fixed operations rather than
SQL, and never show a publisher's password. The agent is the authority on all
three; these tests cover what the console promises on top.
*/

const collect: Collect = async () => ({ cols: [], rows: [] })
const sub: PGSubscription = {
  name: 'orders_from_eu', enabled: true, publisher: 'replicator@eu-db-01:5432/orders',
  conninfo: 'host=eu-db-01 port=5432 dbname=orders user=replicator password=[redacted] sslmode=require',
  publications: ['orders_pub'], slot: 'orders_from_eu', owner: 'postgres', setUpBy: 'r.hakim@corp.example',
  workerPid: 48213, applyLagS: 1, tablesReady: 4, tablesSyncing: 0, tablesWaiting: 0, applyErrors: 0, syncErrors: 0,
  syncCommit: 'off', binary: 'off', streaming: 'off', disableOnError: 'off',
}
const foreignPub = { name: 'legacy_pub', owner: 'postgres', allTables: true, publish: ['insert', 'update', 'delete', 'truncate'], viaRoot: false }

function fakeAdmin(answers: (op: AdminOp) => unknown): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.preview) return { data: { sql: `-- preview of ${op.kind}` } }
    return { data: answers(op), tag: 'OK' }
  }) as Admin
  return { admin, ops }
}

const base = { collect, levels: {}, self: 'r_hakim', narrow: false, onBack: () => {} }


// The subscription's menu: the ⋯ beside its main button.
async function pickAction(name: string, item: string) {
  fireEvent.click(screen.getByLabelText(`More for ${name}`))
  fireEvent.click(await screen.findByRole('menuitem', { name: item }))
}

describe('Extensions panel', () => {
  it('is labelled, not hidden, below DBA and asks the agent for nothing', async () => {
    const { admin, ops } = fakeAdmin(() => [])
    const ask = vi.fn()
    ui(<ExtensionsPanel {...base} admin={admin} level="owner" onAskForAccess={ask} />)
    expect(screen.getByText('Needs DBA access')).toBeInTheDocument()
    fireEvent.click(screen.getByText('Ask for access'))
    expect(ask).toHaveBeenCalled()
    expect(ops).toHaveLength(0)
  })

  it('lists installed and available extensions from the helper, with the update it offers', async () => {
    const { admin, ops } = fakeAdmin(() => [
      { name: 'plpgsql', installedVersion: '1.0', defaultVersion: '1.0', versions: ['1.0'], schema: 'pg_catalog' },
      { name: 'pg_stat_statements', installedVersion: '1.10', defaultVersion: '1.11', versions: ['1.8', '1.9', '1.10', '1.11'], schema: 'public' },
      { name: 'hstore', defaultVersion: '1.8', versions: ['1.8'], trusted: true, comment: 'key/value pairs' },
    ])
    ui(<ExtensionsPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('hstore')).toBeInTheDocument())
    expect(ops[0]).toEqual({ kind: 'extension.list' })
    expect(screen.getByText('update to 1.11')).toBeInTheDocument()
    expect(screen.getByText('trusted')).toBeInTheDocument()
    expect(screen.getByText('built in')).toBeInTheDocument()
    // Install opens the form, which shows the agent's preview before the button.
    fireEvent.click(screen.getByText('Install'))
    await waitFor(() => expect(screen.getByText('-- preview of extension.create')).toBeInTheDocument())
    expect(ops.at(-1)).toMatchObject({ kind: 'extension.create', name: 'hstore', preview: true })
  })

  it('installs pg_stat_statements through the full setup, and asks before restarting Postgres', async () => {
    const ops: AdminOp[] = []
    const admin = (async (op: AdminOp) => {
      ops.push(op)
      if (op.kind === 'extension.list') {
        return { data: [{ name: 'pg_stat_statements', defaultVersion: '1.10', versions: ['1.10'], preload: 'pg_stat_statements', comment: 'track statistics' }] }
      }
      const preload = { library: 'pg_stat_statements', running: ['auto_explain'], configured: ['auto_explain'], loaded: false, listed: false, clients: 4 }
      if (op.preview) return { data: { sql: op.restart ? '-- with RESTART POSTGRES' : '-- setup', preload, service: 'postgresql@16-main.service' } }
      return { data: { sql: '', preload: { ...preload, running: ['auto_explain', 'pg_stat_statements'], loaded: true, listed: true }, restarted: true, installed: true } }
    }) as Admin
    ui(<ExtensionsPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('loads at start')).toBeInTheDocument())
    fireEvent.click(screen.getByText('Install'))
    await waitFor(() => expect(screen.getByText('-- setup')).toBeInTheDocument())
    expect(ops.at(-1)).toMatchObject({ kind: 'extension.setup', name: 'pg_stat_statements', preview: true })
    expect(screen.getByText(/Keeps what is there: auto_explain/)).toBeInTheDocument()
    // Nothing is chosen for the person: a restart ends every connection.
    expect(screen.getByRole('button', { name: 'Install' })).toBeDisabled()
    expect(screen.getByText(/4 now, this session included/)).toBeInTheDocument()
    fireEvent.click(screen.getByLabelText(/Restart Postgres now/))
    await waitFor(() => expect(screen.getByText('-- with RESTART POSTGRES')).toBeInTheDocument())
    fireEvent.click(screen.getByRole('button', { name: 'Set up and restart Postgres' }))
    await waitFor(() => expect(screen.getByText(/pg_stat_statements works now/)).toBeInTheDocument())
    expect(ops.find((o) => o.kind === 'extension.setup' && !o.preview)).toMatchObject({ restart: true, schema: 'public' })
  })

  it('says when an installed extension is waiting for a restart, and offers to finish', async () => {
    const { admin } = fakeAdmin(() => [
      { name: 'pg_stat_statements', installedVersion: '1.10', defaultVersion: '1.10', versions: ['1.10'], schema: 'public', preload: 'pg_stat_statements', listed: true },
    ])
    ui(<ExtensionsPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('waiting for a restart')).toBeInTheDocument())
    expect(screen.getByText(/has not restarted since/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Finish setup' })).toBeInTheDocument()
  })

  it('offers an update only when the server has a newer version', () => {
    expect(updateTarget({ name: 'a', installedVersion: '1.10', versions: ['1.9', '1.10', '1.11'] })).toBe('1.11')
    expect(updateTarget({ name: 'a', installedVersion: '1.11', versions: ['1.9', '1.10', '1.11'] })).toBeUndefined()
    expect(updateTarget({ name: 'a', versions: ['1.0'] })).toBeUndefined()
  })
})

describe('Replication panel', () => {
  it('lists a publication made outside Argus and lets its options be changed, not its tables', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'publication.list' ? [foreignPub] : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('legacy_pub')).toBeInTheDocument())
    expect(screen.getByText('postgres · not through Argus')).toBeInTheDocument()
    expect(screen.queryByText('Change tables')).not.toBeInTheDocument()
    fireEvent.click(screen.getByText('Options'))
    const button = await screen.findByRole('button', { name: 'Set options' })
    expect(button).toBeDisabled() // nothing changed yet
    fireEvent.click(screen.getByLabelText('truncate'))
    await waitFor(() => expect(screen.getByText('-- preview of publication.options')).toBeInTheDocument())
    expect(ops.at(-1)).toMatchObject({ kind: 'publication.options', name: 'legacy_pub', publish: ['insert', 'update', 'delete'], preview: true })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Set options' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Set options' }))
    await waitFor(() => expect(ops.some((o) => o.kind === 'publication.options' && !o.preview)).toBe(true))
  })

  it('re-points a subscription at other publications and sends only the options that changed', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [sub] : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('Subscriptions · 1')).toBeInTheDocument())
    fireEvent.click(screen.getByText('Subscriptions · 1'))
    await waitFor(() => expect(screen.getByLabelText('More for orders_from_eu')).toBeInTheDocument())
    await pickAction('orders_from_eu', 'Change publications…')
    const field = await screen.findByLabelText(/Publications on the publisher/)
    expect(field).toHaveValue('orders_pub')
    fireEvent.change(field, { target: { value: 'orders_pub, customers_pub' } })
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'subscription.publications', publications: ['orders_pub', 'customers_pub'], refresh: true, copyData: true, preview: true }))
    fireEvent.click(screen.getByText('Cancel'))
    await pickAction('orders_from_eu', 'Options…')
    const button = await screen.findByRole('button', { name: 'Set options' })
    expect(button).toBeDisabled()
    fireEvent.click(screen.getByLabelText(/binary/))
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'subscription.options', name: 'orders_from_eu', binary: true, preview: true }))
    const last = ops.at(-1)!
    expect(last.syncCommit).toBeUndefined()
    expect(last.slotName).toBeUndefined()
    expect(last.streaming).toBeUndefined()
  })

  it('shows a subscription with its status and lag and never a password', async () => {
    const { admin } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [sub] : []))
    const { container } = ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('Subscriptions · 1')).toBeInTheDocument())
    fireEvent.click(screen.getByText('Subscriptions · 1'))
    await waitFor(() => expect(screen.getByText('orders_from_eu')).toBeInTheDocument())
    expect(screen.getByText('streaming')).toBeInTheDocument()
    expect(screen.getByText('password not shown')).toBeInTheDocument()
    expect(container.innerHTML).not.toMatch(/password=(?!\[redacted\])/)
  })

  it('opens a subscription in a drawer with its connection, tables and actions, and no password', async () => {
    const { admin } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [sub] : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    fireEvent.click(await screen.findByText('Subscriptions · 1'))
    fireEvent.click(await screen.findByText('orders_from_eu'))
    const drawer = await screen.findByRole('dialog')
    expect(within(drawer).getByText('Connection')).toBeInTheDocument()
    expect(within(drawer).getByText('set, never shown')).toBeInTheDocument()
    expect(within(drawer).getByRole('button', { name: 'Change connection' })).toBeInTheDocument()
    expect(drawer.innerHTML).not.toMatch(/password=(?!\[redacted\])/)
  })

  it('requires typing the name before a drop, and sends the publisher-gone flag', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [sub] : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    await waitFor(() => expect(screen.getByText('Subscriptions · 1')).toBeInTheDocument())
    fireEvent.click(screen.getByText('Subscriptions · 1'))
    await waitFor(() => expect(screen.getByLabelText('More for orders_from_eu')).toBeInTheDocument())
    await pickAction('orders_from_eu', 'Drop…')
    const button = await screen.findByRole('button', { name: 'Drop subscription' })
    await waitFor(() => expect(screen.getByText('-- preview of subscription.drop')).toBeInTheDocument())
    expect(button).toBeDisabled()
    fireEvent.click(screen.getByLabelText(/The publisher is gone/))
    fireEvent.change(screen.getByLabelText('Type orders_from_eu to confirm'), { target: { value: 'orders_from_eu' } })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Drop subscription' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Drop subscription' }))
    await waitFor(() => expect(ops.some((o) => o.kind === 'subscription.drop' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'subscription.drop' && !o.preview)).toMatchObject({ name: 'orders_from_eu', publisherGone: true })
  })

  it('names the states a subscription can be in', () => {
    expect(subscriptionStatus(sub).label).toBe('streaming')
    expect(subscriptionStatus({ ...sub, enabled: false }).label).toBe('disabled')
    expect(subscriptionStatus({ ...sub, workerPid: 0 }).label).toBe('enabled, no worker')
    expect(subscriptionStatus({ ...sub, applyLagS: 900 }).label).toBe('streaming, behind')
    expect(fmtLag(0)).toBe('0 s')
    expect(fmtLag(840)).toBe('14 min')
    expect(fmtLag(null)).toBe('—')
  })
})

describe('Replay', () => {
  it('shows an admin line as a statement run as the server’s account', () => {
    const text = [
      '{"seq":1,"t":"2026-11-02T07:00:00Z","kind":"open","actor":"a@b","role":"r","level":"dba","prev":""}',
      '{"seq":2,"t":"2026-11-02T07:00:01Z","kind":"admin","req":3,"sql":"CREATE SUBSCRIPTION \\"s\\" CONNECTION E\'host=\'\'h\'\' password=[redacted]\' PUBLICATION \\"p\\"","prev":"x"}',
      '{"seq":3,"t":"2026-11-02T07:00:02Z","kind":"done","req":3,"tag":"CREATE SUBSCRIPTION","ms":40,"prev":"y"}',
    ].join('\n')
    const { statements } = parseRecording(text)
    expect(statements).toHaveLength(1)
    expect(statements[0]).toMatchObject({ admin: true, tag: 'CREATE SUBSCRIPTION', ms: 40 })
    expect(statements[0]!.sql).toContain('password=[redacted]')
  })
})

describe('A subscription that turns itself off', () => {
  const stopped: PGSubscription = { ...sub, name: 'athena_sub', enabled: false, workerPid: undefined, applyErrors: 4, syncErrors: 0, disableOnError: 'on' }
  const why = {
    name: 'athena_sub', enabled: false, disableOnError: 'on', owner: 'rangga.rudiyanto', origin: 'pg_16429', errors: 4,
    log: '/var/log/postgresql/postgresql-19-main.log', turnedOff: true, turnedOffAt: '2026-11-28 09:56:22.434 UTC',
    error: {
      at: '2026-11-28 09:56:22.434 UTC', severity: 'ERROR', code: '23505', message: 'duplicate key value violates unique constraint "orders_pkey"',
      detail: 'Key (id)=(5) already exists.', table: 'public.orders', change: 'INSERT', xid: '739', lsn: '0/1D5B8F0',
      constraint: 'orders_pkey', keyColumns: 'id', keyValues: '5',
    },
  }

  it('says why under it, with the fix, and opens the fix in the editor without running it', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [stopped] : op.kind === 'subscription.why' ? why : []))
    const open = vi.fn()
    ui(<ReplicationPanel {...base} admin={admin} level="dba" onOpenSql={open} />)
    fireEvent.click(await screen.findByText('Subscriptions · 1'))
    await waitFor(() => expect(screen.getByText(/turned itself off after an error/)).toBeInTheDocument())
    expect(ops.filter((o) => o.kind === 'subscription.why')).toEqual([{ kind: 'subscription.why', name: 'athena_sub' }])
    expect(screen.getByText('turned itself off')).toBeInTheDocument()
    expect(screen.getByText(/already has a row with that key/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Open the fix in the editor' }))
    expect(open).toHaveBeenCalledWith(expect.stringContaining("SELECT * FROM public.orders WHERE (id) = ('5');"), 'Fix athena_sub')
    expect(ops.some((o) => o.kind === 'subscription.enable' || o.kind === 'subscription.skip')).toBe(false)
  })

  it('says so right away when Enable does not stick', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [stopped] : op.kind === 'subscription.why' ? why : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    fireEvent.click(await screen.findByText('Subscriptions · 1'))
    const enable = (await screen.findAllByRole('button', { name: 'Enable' }))[0]!
    fireEvent.click(enable)
    await waitFor(() => expect(screen.getByText(/You enabled it and it turned itself off again about \d+ s later/)).toBeInTheDocument(), { timeout: 5000 })
    expect(ops.some((o) => o.kind === 'subscription.enable' && o.name === 'athena_sub')).toBe(true)
  })

  it('skips the failed transaction only after the consequence is acknowledged, by its LSN', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'subscription.list' ? [stopped] : op.kind === 'subscription.why' ? why : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" />)
    fireEvent.click(await screen.findByText('Subscriptions · 1'))
    fireEvent.click(await screen.findByRole('button', { name: 'Skip this transaction…' }))
    const go = await screen.findByRole('button', { name: 'Skip it and enable' })
    expect(go).toBeDisabled()
    expect(ops.some((o) => o.kind === 'subscription.skip')).toBe(false)
    fireEvent.click(screen.getByLabelText(/will not reach this database/))
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'subscription.skip', name: 'athena_sub', lsn: '0/1D5B8F0', preview: true }))
    await waitFor(() => expect(screen.getByRole('button', { name: 'Skip it and enable' })).toBeEnabled())
  })
})

describe('Replication slots', () => {
  const pg = { id: 'db1', engine: 'postgres', hostname: 'db-01', port: 5432, dbname: 'orders' } as Database
  const slots: PGSlot[] = [
    { name: 'debezium_orders', type: 'logical', plugin: 'pgoutput', database: 'orders', active: true, retainedBytes: 4096,
      readerApp: 'Debezium', readerAddr: '10.0.0.5', readerUser: 'cdc', readerState: 'streaming' },
    { name: 'old_connector', type: 'logical', plugin: 'pgoutput', database: 'orders', active: false, retainedBytes: 3 * 1024 ** 3 },
    { name: 'argus_replica_db02', type: 'physical', active: true, retainedBytes: 0 },
  ]

  it('says whether a slot is active, lost, or has no reader', () => {
    expect(slotState(slots[0]!)).toEqual({ label: 'active', color: 'teal' })
    expect(slotState(slots[1]!)).toEqual({ label: 'not active', color: 'amber' })
    expect(slotState({ ...slots[1]!, walStatus: 'lost' }).label).toBe('lost')
    expect(slotReader(slots[0]!)).toBe('Debezium as cdc from 10.0.0.5 · streaming')
    expect(slotReader(slots[1]!)).toBe('No reader connected')
  })

  // A connector that stopped leaves its slot not active. Before, the tab said
  // only "No reader connected", which reads like an abandoned slot; now it
  // says which tool last read it, from where, and when, as Change capture
  // remembered it.
  it('names the last reader of a slot nobody reads now, by its tool', () => {
    const at = new Date(Date.now() - 3 * 3600_000).toISOString()
    const seen = { name: 'old_connector', type: 'logical', active: false, retainedBytes: 0, lagBytes: -1, growthBph: 0,
      firstSeen: at, lastReadAt: at, readerApp: 'hermod-cdc', readerAddr: '10.0.2.15' }
    expect(slotReader(slots[1]!, seen)).toMatch(/^Last read by Hermod \(hermod-cdc\) at 10\.0\.2\.15, \S/)
    expect(slotReader(slots[1]!, { ...seen, readerApp: undefined, readerAddr: undefined })).toMatch(/^Last read .+ by a reader with no name$/)
    expect(slotReader(slots[1]!, { ...seen, lastReadAt: undefined })).toMatch(/^Never seen reading, since /)
  })

  // Gembit could not see which slots exist or which are in use: they were
  // only under Change capture, read every 5 minutes. The Replication page
  // lists them live, every one on the server.
  it('lists every slot on the server live, with its status, and opens one in Change capture', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'slot.list' ? slots : []))
    const open = vi.fn()
    ui(<ReplicationPanel {...base} admin={admin} level="dba" database={pg} onOpenSlot={open} />)
    fireEvent.click(await screen.findByText('Slots · 3'))
    expect(ops.some((o) => o.kind === 'slot.list')).toBe(true)
    const row = screen.getByText('old_connector').closest('tr')!
    expect(within(row).getByText('not active')).toBeInTheDocument()
    expect(within(row).getByText('No reader connected')).toBeInTheDocument()
    expect(within(screen.getByText('debezium_orders').closest('tr')!).getByText('active')).toBeInTheDocument()
    // A streaming replica Argus made is removed with the replica, not here.
    expect(within(screen.getByText('argus_replica_db02').closest('tr')!).queryByRole('button', { name: 'Drop' })).toBeNull()
    fireEvent.click(within(row).getByRole('button', { name: 'Change capture' }))
    expect(open).toHaveBeenCalledWith('old_connector')
  })

  it('has no Slots tab off Postgres and asks for no slots there', async () => {
    const { admin, ops } = fakeAdmin(() => [])
    ui(<ReplicationPanel {...base} admin={admin} level="dba" database={{ ...pg, engine: 'mysql' } as Database} />)
    await waitFor(() => expect(screen.getByText('Publications · 0')).toBeInTheDocument())
    expect(screen.queryByText(/^Slots/)).toBeNull()
    expect(ops.some((o) => o.kind === 'slot.list')).toBe(false)
  })

  it('creates a logical or physical slot through the agent', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'slot.list' ? slots : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" database={pg} />)
    fireEvent.click(await screen.findByText('Slots · 3'))
    fireEvent.click(screen.getByRole('button', { name: 'Create slot' }))
    fireEvent.change(await screen.findByLabelText(/^Name/), { target: { value: 'orders_cdc' } })
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'slot.create', name: 'orders_cdc', slotType: 'logical', plugin: 'pgoutput', preview: true }))
    fireEvent.click(screen.getByText('Physical'))
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'slot.create', name: 'orders_cdc', slotType: 'physical', preview: true }))
    expect(ops.at(-1)!.plugin).toBeUndefined()
    const go = screen.getAllByRole('button', { name: 'Create slot' }).at(-1)!
    await waitFor(() => expect(go).toBeEnabled())
    fireEvent.click(go)
    await waitFor(() => expect(ops.some((o) => o.kind === 'slot.create' && !o.preview)).toBe(true))
  })

  it('drops a slot only after its name is typed', async () => {
    const { admin, ops } = fakeAdmin((op) => (op.kind === 'slot.list' ? slots : []))
    ui(<ReplicationPanel {...base} admin={admin} level="dba" database={pg} />)
    fireEvent.click(await screen.findByText('Slots · 3'))
    fireEvent.click(within(screen.getByText('old_connector').closest('tr')!).getByRole('button', { name: 'Drop' }))
    const go = await screen.findByRole('button', { name: 'Drop slot' })
    await waitFor(() => expect(ops.at(-1)).toMatchObject({ kind: 'slot.drop', name: 'old_connector', preview: true }))
    expect(go).toBeDisabled()
    fireEvent.change(screen.getByLabelText('Type old_connector to confirm'), { target: { value: 'old_connector' } })
    await waitFor(() => expect(go).toBeEnabled())
    fireEvent.click(go)
    await waitFor(() => expect(ops.some((o) => o.kind === 'slot.drop' && !o.preview)).toBe(true))
  })
})
