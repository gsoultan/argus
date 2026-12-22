import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { CDCPanel } from '~/components/DatabaseCDC'
import { withCDCCount } from '~/components/DatabaseWorkspace'
import { renderWithProviders } from '~/test/render'
import { cdcCount, serverProblems, slotStatus } from '~/lib/cdc'
import type { CDCServer, CDCSlot, Database } from '~/types/domain'

/**
 * The Change capture panel (plans/cdc-watch/design.md, pictures 01, 02 and
 * 05): what it says about each slot, who can fix what, and that a drop goes
 * through the admin operation the database's approval guards.
 */

const live = vi.hoisted(() => ({
  databaseCDC: vi.fn(),
  refreshCDC: vi.fn(),
  setCDCSettings: vi.fn(),
  quietCDCSlot: vi.fn(),
}))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
}))

vi.mock('~/lib/cdcApi', async (orig) => {
  const m = await orig<typeof import('~/lib/cdcApi')>()
  Object.assign(m.cdcCalls, { read: live.databaseCDC, refresh: live.refreshCDC, settings: live.setCDCSettings, quiet: live.quietCDCSlot })
  return m
})

const NOW = Date.parse('2026-12-01T08:14:00Z')
const ago = (min: number) => new Date(NOW - min * 60_000).toISOString()
const GB = 1024 ** 3

const db: Database = {
  id: 'db1', assetId: 'a1', hostname: 'athena-db-01', engine: 'postgres', host: '127.0.0.1', port: 5432, poolerHost: '', poolerPort: 0,
  dbname: 'athena_etl_db', adminUser: 'postgres', label: 'production' as Database['label'], policy: {} as Database['policy'],
  createdBy: 'ann@example.com', createdAt: '2026-10-01T00:00:00Z', tunnelConnected: true,
}

const slot = (over: Partial<CDCSlot>): CDCSlot => ({
  name: 's', type: 'logical', plugin: 'pgoutput', database: 'athena_etl_db', active: true, retainedBytes: 18 * 1024 ** 2, lagBytes: 0,
  firstSeen: ago(60 * 24), growthBph: 0, ...over,
})

const server = (over: Partial<CDCServer> = {}): CDCServer => ({
  assetId: 'a1', port: 5432, hostname: 'athena-db-01', database: 'athena_etl_db', canSettings: true,
  settings: { idleMin: 30, keepGb: 10, fullH: 24, guard: false, guardFullH: 2, guardIdleH: 24, autofix: true, awayPct: 50 },
  watchedAt: ago(1), version: '17.2', walLevel: 'logical', maxSlots: 10, keepLimitBytes: -1, standbys: 0, inRecovery: false,
  walFreeBytes: 86 * GB, walDiskBytes: 120 * GB, unkeyed: [], hoursLeft: 9,
  slots: [
    slot({ name: 'debezium_orders', active: false, idleSince: ago(192), lastReadAt: ago(192), retainedBytes: 31.4 * GB,
      growthBph: 9.6 * GB, readerApp: 'Debezium', readerAddr: '10.0.4.17' }),
    slot({ name: 'athena_slot', readerApp: 'athena_sub', readerAddr: '10.0.2.20', readerHost: 'etl-02' }),
    slot({ name: 'argus_replica_db02', type: 'physical', plugin: '', replica: true, readerAddr: '10.0.2.15', readerHost: 'db-02' }),
    slot({ name: 'old_kafka_connect', active: false, idleSince: ago(60 * 24), walStatus: 'lost', retainedBytes: 0, plugin: 'wal2json' }),
  ],
  ...over,
})

afterEach(() => vi.clearAllMocks())

describe('change capture words', () => {
  const set = server().settings
  it('says when a slot needs someone, and who', () => {
    const s = server().slots
    expect(slotStatus(s[0]!, set, NOW)).toMatchObject({ label: 'No reader · 3 h 12 m', color: 'rose', fix: 'approval' })
    expect(slotStatus(s[1]!, set, NOW)).toMatchObject({ label: 'Reading', color: 'teal' })
    expect(slotStatus(s[1]!, set, NOW).fix).toBeUndefined()
    expect(slotStatus(s[2]!, set, NOW)).toMatchObject({ label: 'Streaming' })
    expect(slotStatus(s[3]!, set, NOW)).toMatchObject({ color: 'rose', fix: 'approval' })
    // Under the bell's limit, a slot without a reader is the reader's owner's to fix.
    expect(slotStatus(slot({ active: false, idleSince: ago(10) }), set, NOW)).toMatchObject({ color: 'amber', fix: 'you' })
    expect(slotStatus(slot({ retainedBytes: 12 * GB }), set, NOW)).toMatchObject({ label: 'Falling behind', fix: 'you' })
  })

  it('finds a published table with no key, and slots a failover would strand', () => {
    const p = serverProblems(server({
      unkeyed: ['athena_etl_db: public.order_events', 'billing: public.audit'], standbys: 1,
      slots: [slot({ name: 'a', failover: false }), slot({ name: 'b', failover: true })],
    }))
    expect(p.map((x) => x.key)).toEqual(['unkeyed:athena_etl_db: public.order_events', 'unkeyed:billing: public.audit', 'failover', 'keep-limit'])
    expect(p[0]).toMatchObject({ title: 'public.order_events is published without a key', sql: 'ALTER TABLE public.order_events REPLICA IDENTITY FULL;' })
    expect(p[1]!.title).toContain('(in billing)')
    // Postgres 16 has no failover slots: nothing to say.
    expect(serverProblems(server({ version: '16.4', standbys: 1, slots: [slot({ failover: false })] })).some((x) => x.key === 'failover')).toBe(false)
  })

  it('counts problems on the rail, red when the disk fills or a slot is lost, and not a quieted one', () => {
    expect(cdcCount(server(), NOW)).toEqual({ text: '2', tone: 'denied' })
    const calm = server({ hoursLeft: undefined, slots: [slot({ name: 'x', active: false, idleSince: ago(10) })] })
    expect(cdcCount(calm, NOW)).toEqual({ text: '1', tone: 'pending' })
    const quiet = server({ hoursLeft: undefined, slots: [slot({ active: false, idleSince: ago(300), quietUntil: new Date(NOW + 86_400_000).toISOString() })] })
    expect(cdcCount(quiet, NOW)).toBeUndefined()
    const items = withCDCCount([{ key: 'cdc', label: 'Change capture', icon: (() => null) as never, hint: '', group: 'care' }], server(), NOW)
    expect(items[0]!.count).toEqual({ text: '2', tone: 'denied' })
  })
})

describe('the change capture panel', () => {
  const props = { database: db, narrow: false, level: 'dba' as const }

  it('names the worst slot, its reader and its fix', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(NOW)
    live.databaseCDC.mockResolvedValue(server())
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} />)
    const banner = await screen.findByTestId('cdc-banner')
    expect(banner).toHaveTextContent('debezium_orders has had no reader for 3 h 12 m and keeps 31.40 GB.')
    expect(banner).toHaveTextContent('the disk is full in about 9 h')
    const rows = screen.getAllByTestId('cdc-slot')
    expect(rows).toHaveLength(4)
    expect(within(rows[0]!).getByText('Debezium at 10.0.4.17')).toBeInTheDocument()
    expect(within(rows[0]!).getByText('One click')).toBeInTheDocument()
    expect(within(rows[2]!).getByText('Streaming replica db-02')).toBeInTheDocument()
    expect(within(rows[3]!).getByText('Lost · can’t resume')).toBeInTheDocument()
    vi.useRealTimers()
  })

  // A subscription's table-copy workers are named pg_<sub>_sync_<rel>_<sysid>
  // and read as that same name. The row said it twice, once as the slot and
  // again in brackets after "copying a table", both as one unbreakable token,
  // so the table grew past its panel and the Fix column went off the edge.
  it('keeps a table-copy worker’s long name to one place in its row, breakable', async () => {
    const name = 'pg_16997487_sync_4925382_7711685147554975361'
    live.databaseCDC.mockResolvedValue(server({ slots: [
      slot({ name, active: false, idleSince: ago(300), lastReadAt: ago(300), readerApp: name, readerAddr: '10.0.2.158' }),
    ] }))
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} />)
    const [row] = await screen.findAllByTestId('cdc-slot')
    expect(row!.textContent!.split(name)).toHaveLength(2)
    expect(within(row!).getByText('Postgres subscription (copying a table) at 10.0.2.158')).toBeInTheDocument()
    expect(within(row!).getByText(name).querySelectorAll('wbr')).toHaveLength(4)
    expect(within(row!).getByText('One click')).toBeInTheDocument()
  })

  it('puts the status under the name on a phone, with no column of its own', async () => {
    live.databaseCDC.mockResolvedValue(server())
    renderWithProviders(<CDCPanel {...props} narrow admin={vi.fn()} />)
    const rows = await screen.findAllByTestId('cdc-slot')
    expect(screen.queryByRole('columnheader', { name: 'Status' })).toBeNull()
    expect(rows[1]!.querySelectorAll('td')).toHaveLength(3)
    expect(within(rows[1]!).getByText('Reading')).toBeInTheDocument()
  })

  it('drops a slot through the admin operation, which asks for approval', async () => {
    live.databaseCDC.mockResolvedValue(server())
    live.refreshCDC.mockResolvedValue(server({ slots: server().slots.slice(1) }))
    const admin = vi.fn().mockResolvedValue({ tag: 'SELECT 1' })
    renderWithProviders(<CDCPanel {...props} admin={admin} />)
    fireEvent.click(await screen.findByText('debezium_orders'))
    fireEvent.click(await screen.findByRole('button', { name: 'Drop slot…' }))
    expect(await screen.findByText(/waits for someone else to approve it/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Drop slot' }))
    await waitFor(() => expect(admin).toHaveBeenCalledWith({ kind: 'slot.drop', name: 'debezium_orders' }))
    await waitFor(() => expect(live.refreshCDC).toHaveBeenCalledWith('db1'))
  })

  // The PostgreSQL upgrade card links here with ?slot= for each slot in its way.
  it('opens the slot it was linked to', async () => {
    live.databaseCDC.mockResolvedValue(server())
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} initialSlot="debezium_orders" />)
    expect(await screen.findByRole('button', { name: 'Drop slot…' })).toBeInTheDocument()
    expect(screen.getByRole('dialog')).toHaveTextContent('debezium_orders')
  })

  it('offers no drop or quiet below DBA, and no drop at all for a replica’s slot', async () => {
    live.databaseCDC.mockResolvedValue(server())
    renderWithProviders(<CDCPanel {...props} level="read" admin={vi.fn()} />)
    fireEvent.click(await screen.findByText('debezium_orders'))
    expect(await screen.findByRole('button', { name: 'Drop slot…' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Quiet…' })).toBeDisabled()
  })

  it('quiets a slot for a day', async () => {
    live.databaseCDC.mockResolvedValue(server())
    live.quietCDCSlot.mockResolvedValue(server())
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} />)
    fireEvent.click(await screen.findByText('debezium_orders'))
    fireEvent.click(await screen.findByRole('button', { name: 'Quiet…' }))
    fireEvent.click(await screen.findByText('1 day'))
    await waitFor(() => expect(live.quietCDCSlot).toHaveBeenCalledWith('db1', 'debezium_orders', 1))
  })

  it('lets only an admin turn the disk guard on', async () => {
    live.databaseCDC.mockResolvedValue(server({ canSettings: false }))
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Watch settings' }))
    expect(await screen.findByRole('switch', { name: 'Disk guard' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })

  it('saves the settings an admin changes', async () => {
    live.databaseCDC.mockResolvedValue(server())
    live.setCDCSettings.mockImplementation(async (_id: string, s: CDCServer['settings']) => server({ settings: s }))
    renderWithProviders(<CDCPanel {...props} admin={vi.fn()} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Watch settings' }))
    fireEvent.click(await screen.findByRole('switch', { name: 'Disk guard' }))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.setCDCSettings).toHaveBeenCalledWith('db1', expect.objectContaining({ guard: true, guardFullH: 2, guardIdleH: 24 })))
  })
})

/*
A reader catching up is not a stopped one, and one that reconnects before it
confirms anything starts over every time. Both read "Falling behind" with
"Restart the reader … nothing is lost" as the fix, which for the second is
what kept it stuck: Hermod on class_slot reconnected every 90 s with 12 GB to
read, and was restarted by hand on Argus's advice.
*/
describe('a reader catching up, or starting over', () => {
  const MB = 1024 ** 2
  const catchUp = { leftBytes: 12544 * MB, readBytes: 108 * MB, pct: 0, rateBps: 1.2 * MB, etaS: 10453, ageS: 90, timeout: '6h' }
  const classSlot = (over: Partial<CDCSlot>) => slot({
    name: 'class_slot', database: 'academic_db', retainedBytes: 12.38 * GB, lagBytes: 12.38 * GB, growthBph: 6.1 * MB,
    readerApp: 'hermod-cdc-imp-autocont-api-class_slot-284570-60bbe78f', readerAddr: '10.0.0.161', readerUser: 'osiris',
    sentBehindBytes: 12544 * MB, readBytes: 108 * MB, readerAgeS: 90, catchUp, restarts: 0, ...over,
  })
  const set = server().settings

  it('calls a reader with WAL to read catching up, and one that keeps reconnecting starting over', () => {
    expect(slotStatus(classSlot({}), set, NOW)).toMatchObject({ label: 'Catching up · 12.25 GB left', color: 'amber' })
    expect(slotStatus(classSlot({}), set, NOW).fix).toBeUndefined()
    expect(slotStatus(classSlot({ retainedBytes: 2 * GB }), set, NOW)).toMatchObject({ color: 'teal' })
    expect(slotStatus(classSlot({ restarts: 4, restartsSince: ago(25) }), set, NOW)).toMatchObject({ label: 'Starting over', color: 'rose', fix: 'you' })
    // Caught between two connections, it is still a loop, not a lost reader.
    expect(slotStatus(classSlot({ restarts: 4, restartsSince: ago(25), active: false, idleSince: ago(5), catchUp: undefined }), set, NOW))
      .toMatchObject({ label: 'Starting over' })
  })

  it('tells a looping reader’s owner to raise the timeout, not to restart it', async () => {
    live.databaseCDC.mockResolvedValue(server({ hoursLeft: undefined, slots: [classSlot({ restarts: 4, restartsSince: ago(25) })] }))
    renderWithProviders(<CDCPanel database={db} narrow={false} level="dba" admin={vi.fn()} initialSlot="class_slot" />)
    const drawer = await screen.findByRole('dialog')
    expect(drawer).toHaveTextContent('Reconnected 4 times')
    expect(drawer).toHaveTextContent('nothing confirmed')
    expect(drawer).toHaveTextContent('ALTER ROLE osiris SET wal_sender_timeout = \'6h\';')
    expect(drawer).toHaveTextContent('options=-c%20wal_sender_timeout%3D6h')
    expect(drawer).toHaveTextContent('42501')
    expect(drawer).not.toHaveTextContent('Bring the reader back')
    expect(drawer).not.toHaveTextContent('nothing is lost')
    expect(screen.queryByRole('button', { name: 'Quiet…' })).toBeNull()
    expect(await screen.findByTestId('cdc-banner')).toHaveTextContent('class_slot’s reader keeps starting over')
  })

  it('tells a catching-up reader’s owner to leave it running, with its progress', async () => {
    live.databaseCDC.mockResolvedValue(server({ hoursLeft: undefined, slots: [classSlot({})] }))
    renderWithProviders(<CDCPanel database={db} narrow={false} level="dba" admin={vi.fn()} initialSlot="class_slot" />)
    const drawer = await screen.findByRole('dialog')
    expect(drawer).toHaveTextContent('Leave the reader running')
    expect(drawer).toHaveTextContent('12.25 GB left')
    expect(drawer).toHaveTextContent('about 2 h 54 m')
    expect(drawer).toHaveTextContent('starts the read over')
    expect(drawer).not.toHaveTextContent('Bring the reader back')
  })
})
