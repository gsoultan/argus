import { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import {
  ActionIcon, Anchor, Badge, Box, Button, Checkbox, Code, Drawer, Group, Loader, Menu, NumberInput, PasswordInput, Popover, ScrollArea,
  SegmentedControl, Select, Stack, Switch, Table, Text, Textarea, TextInput, Tooltip,
} from '@mantine/core'
import { IconDots, IconRefresh } from '@tabler/icons-react'
import { SummaryTiles } from '~/components/DatabaseShell'
import { useQuery } from '@tanstack/react-query'
import { bytes, relTime } from '~/components/primitives'
import { databaseCDCQuery } from '~/lib/cdcApi'
import { readerName } from '~/lib/cdc'
import { FS, INK } from '~/theme'
import { notifyOk, notifyWarn } from '~/lib/notify'
import { explain, needsWhy, whenLogged, type PGSubscriptionWhy, type WhyAction } from '~/lib/pgSubscriptionWhy'
import {
  AdminRefused, NeedsDBA, PanelFrame, type Admin, type AdminFailure, type AdminOp, type AdminPanelProps,
  type ConnInfo,
} from '~/components/DatabaseAdmin'
import { usePreview } from '~/components/DatabaseExtensions'
import { StreamingReplicas } from '~/components/DatabaseStreamingReplicas'
import { isLogCDC, isMSCDC, type CDCSlot, type Database } from '~/types/domain'
import { NOT_A_SIGN_IN } from '~/lib/autofill'

/*
Logical replication: what this database publishes and what it subscribes to.

The subscription forms take the publisher's password. It goes, inside one
request, to the agent and its helper, which puts it in the statement Postgres
runs; the statement that is previewed here, recorded and audited has it as
[redacted], and the list never carries it. Argus keeps no copy: Postgres holds
the connection string in pg_subscription as it does for every subscription.
*/

export interface PGPublication {
  name: string
  owner: string
  allTables: boolean
  tables?: string[]
  publish: string[]
  viaRoot?: boolean
  setUpBy?: string
}

export interface PGSubscription {
  name: string
  enabled: boolean
  publisher: string
  conninfo: string
  publications: string[]
  slot?: string
  owner: string
  setUpBy?: string
  workerPid?: number
  receivedLsn?: string
  latestEndLsn?: string
  lastMessageAt?: string
  latestEndAt?: string
  applyLagS?: number | null
  tablesReady: number
  tablesSyncing: number
  tablesWaiting: number
  applyErrors?: number | null
  syncErrors?: number | null
  syncCommit?: string
  binary?: string
  streaming?: string
  disableOnError?: string
}

/** One replication slot on the server now: slot.list. */
export interface PGSlot {
  name: string
  type: string
  plugin?: string
  database?: string
  active: boolean
  walStatus?: string
  retainedBytes: number
  readerApp?: string
  readerAddr?: string
  readerUser?: string
  readerState?: string
}

/** Slots Argus made for its own streaming replicas: removed with the replica, not here. */
export const REPLICA_SLOT = 'argus_replica_'

/** A slot's state as the Slots tab shows it. */
export function slotState(s: PGSlot): { label: string; color: string } {
  if (s.walStatus === 'lost') return { label: 'lost', color: 'rose' }
  if (s.active) return { label: 'active', color: 'teal' }
  return { label: 'not active', color: 'amber' }
}

/**
Who reads a slot now, in words; for a slot nobody reads now, who Change
capture last saw reading it and when, so a paused connector is not taken
for an abandoned slot.
*/
export function slotReader(s: PGSlot, seen?: CDCSlot): string {
  if (!s.active) {
    if (seen?.lastReadAt && (seen.readerApp || seen.readerAddr)) {
      const at = seen.readerHost || seen.readerAddr
      return `Last read by ${readerName(seen.readerApp, s.name, s.type, s.plugin)}${at ? ` at ${at}` : ''}, ${relTime(seen.lastReadAt)}`
    }
    if (seen?.lastReadAt) return `Last read ${relTime(seen.lastReadAt)} by a reader with no name`
    if (seen?.firstSeen) return `Never seen reading, since ${relTime(seen.firstSeen)}`
    return 'No reader connected'
  }
  const who = [readerName(s.readerApp, s.name, s.type, s.plugin), s.readerUser && `as ${s.readerUser}`,
    s.readerAddr ? `from ${s.readerAddr}` : 'over the local socket'].filter(Boolean).join(' ')
  return s.readerState ? `${who} · ${s.readerState}` : who
}

type Form =
  | { mode: 'new-publication' }
  | { mode: 'publication-tables'; pub: PGPublication }
  | { mode: 'publication-options'; pub: PGPublication }
  | { mode: 'drop-publication'; pub: PGPublication }
  | { mode: 'new-subscription' }
  | { mode: 'subscription-connection'; sub: PGSubscription }
  | { mode: 'refresh-subscription'; sub: PGSubscription }
  | { mode: 'subscription-publications'; sub: PGSubscription }
  | { mode: 'subscription-options'; sub: PGSubscription }
  | { mode: 'drop-subscription'; sub: PGSubscription }
  | { mode: 'skip-subscription'; sub: PGSubscription; why: PGSubscriptionWhy }
  | { mode: 'new-slot' }
  | { mode: 'drop-slot'; slot: PGSlot }

const REFRESH_MS = 10_000
/** After Enable, how long and how often the list is read to see it stays on. */
const WATCH_MS = 12_000
const WATCH_EVERY_MS = 1_500

/** One subscription's why, as last read, and the error count it was read at. */
interface WhyState { why?: PGSubscriptionWhy; failure?: AdminFailure; errs: number; loading: boolean }

export function fmtLag(s: number | null | undefined): string {
  if (s === null || s === undefined) return '—'
  if (s < 60) return `${s} s`
  if (s < 3600) return `${Math.floor(s / 60)} min`
  return `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} min`
}

export function subscriptionStatus(s: PGSubscription): { label: string; color: string } {
  if (!s.enabled) return { label: 'disabled', color: 'slate' }
  if (!s.workerPid) return { label: 'enabled, no worker', color: 'amber' }
  if ((s.applyLagS ?? 0) > 300) return { label: 'streaming, behind', color: 'amber' }
  return { label: 'streaming', color: 'teal' }
}

export function ReplicationPanel({ admin, level, narrow, onBack, onAskForAccess, onOpenSql, database, onOpenSlot }: AdminPanelProps & {
  database?: Database
  /** Opens a slot in Change capture, with its history and bells. */
  onOpenSlot?: (name: string) => void
}) {
  const [tab, setTab] = useState<string | null>('publications')
  const [pubs, setPubs] = useState<PGPublication[] | null>(null)
  const [subs, setSubs] = useState<PGSubscription[] | null>(null)
  const [slots, setSlots] = useState<PGSlot[] | null>(null)
  const [slotsFailure, setSlotsFailure] = useState<AdminFailure | null>(null)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [asOf, setAsOf] = useState<Date | null>(null)
  const [auto, setAuto] = useState(true)
  const [busy, setBusy] = useState(false)
  const [form, setForm] = useState<Form | null>(null)
  const [picked, setPicked] = useState<string | null>(null)
  const [whys, setWhys] = useState<Record<string, WhyState>>({})
  // Subscriptions that turned off again right after Enable, with when.
  const [bounced, setBounced] = useState<Record<string, number>>({})
  const [watching, setWatching] = useState<string | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const loadWhy = useCallback(async (name: string, errs: number) => {
    setWhys((w) => ({ ...w, [name]: { ...w[name], errs, loading: true } }))
    const r = await admin<PGSubscriptionWhy>({ kind: 'subscription.why', name })
    if (!alive.current) return
    setWhys((w) => ({ ...w, [name]: { why: r.data, failure: r.error, errs, loading: false } }))
  }, [admin])
  // A stopped subscription's reason is read once per error count, not on
  // every refresh: it reads the server's log.
  useEffect(() => {
    for (const s of subs ?? []) {
      const errs = (s.applyErrors ?? 0) + (s.syncErrors ?? 0)
      if ((needsWhy(s) || bounced[s.name]) && (!whys[s.name] || (whys[s.name]!.errs !== errs && !whys[s.name]!.loading))) {
        void loadWhy(s.name, errs)
      }
    }
  }, [subs, whys, bounced, loadWhy])
  const refresh = useCallback(async () => {
    setBusy(true)
    const [p, s] = await Promise.all([
      admin<PGPublication[]>({ kind: 'publication.list' }),
      admin<PGSubscription[]>({ kind: 'subscription.list' }),
    ])
    if (!alive.current) return
    const err = p.error ?? s.error
    if (err) setFailure(err)
    else { setFailure(null); setPubs(p.data ?? []); setSubs(s.data ?? []) }
    // Slots are the server's, not this database's, and only Postgres has
    // them; an agent too old to list them leaves the tab with its refusal.
    if (database?.engine === 'postgres') {
      const sl = await admin<PGSlot[]>({ kind: 'slot.list' })
      if (!alive.current) return
      setSlotsFailure(sl.error ?? null)
      if (!sl.error) setSlots(sl.data ?? [])
    }
    setAsOf(new Date())
    setBusy(false)
  }, [admin, database?.engine])
  useEffect(() => { if (level === 'dba') void refresh() }, [refresh, level])
  useEffect(() => {
    if (!auto || level !== 'dba' || form) return
    const t = setInterval(() => void refresh(), REFRESH_MS)
    return () => clearInterval(t)
  }, [auto, refresh, level, form])

  if (level !== 'dba') {
    return (
      <PanelFrame title="Replication" narrow={narrow} onBack={onBack} blurb="What this database publishes and what it subscribes to.">
        <NeedsDBA level={level} what="Publications and subscriptions" onAskForAccess={onAskForAccess} />
      </PanelFrame>
    )
  }

  const act = async (op: AdminOp, done: string) => {
    const r = await admin(op)
    if (r.error) { setFailure(r.error); return }
    setFailure(null)
    notifyOk(done, r.tag ?? 'Done')
    void refresh()
  }
  // Enable says it worked when Postgres accepts it, which it always does;
  // whether the subscription stays on is only known seconds later. So the
  // list is read again until the worker runs or the subscription is off
  // again, and the answer is said either way.
  const watch = async (name: string) => {
    setWatching(name)
    setBounced((b) => { const { [name]: _, ...rest } = b; return rest })
    const started = Date.now()
    let running = 0
    while (alive.current && Date.now() - started < WATCH_MS) {
      await new Promise((res) => setTimeout(res, WATCH_EVERY_MS))
      if (!alive.current) return
      const r = await admin<PGSubscription[]>({ kind: 'subscription.list' })
      if (!alive.current) return
      const s = r.data?.find((x) => x.name === name)
      if (!s) break
      setSubs(r.data ?? null)
      setAsOf(new Date())
      if (!s.enabled) {
        const after = Math.max(1, Math.round((Date.now() - started) / 1000))
        setBounced((b) => ({ ...b, [name]: after }))
        void loadWhy(name, (s.applyErrors ?? 0) + (s.syncErrors ?? 0))
        notifyWarn(`${name} turned itself off again`, `About ${after} s after it was enabled. The reason is under it in the list.`)
        setWatching(null)
        return
      }
      running = s.workerPid ? running + 1 : 0
      if (running >= 2 && !needsWhy(s)) break
    }
    if (alive.current) {
      setWatching(null)
      notifyOk(`${name} is running`, 'Its worker is applying changes from the publisher.')
      setWhys((w) => { const { [name]: _, ...rest } = w; return rest })
    }
  }
  const enable = async (name: string) => {
    const r = await admin({ kind: 'subscription.enable', name })
    if (r.error) { setFailure(r.error); return }
    setFailure(null)
    void watch(name)
  }
  const closeForm = () => { setForm(null); void refresh() }
  const whyAction = (s: PGSubscription, why: PGSubscriptionWhy, a: WhyAction, sql?: { text: string; name: string }) => {
    if (a === 'enable') void enable(s.name)
    if (a === 'skip') setForm({ mode: 'skip-subscription', sub: s, why })
    if (a === 'sql' && sql && onOpenSql) onOpenSql(sql.text, sql.name)
    if (a === 'connection') setForm({ mode: 'subscription-connection', sub: s })
    if (a === 'publications') setForm({ mode: 'subscription-publications', sub: s })
    if (a === 'refresh') setForm({ mode: 'refresh-subscription', sub: s })
    if (a === 'options') setForm({ mode: 'subscription-options', sub: s })
  }
  const subAction = (s: PGSubscription, v: SubAction) => {
    const errs = (s.applyErrors ?? 0) + (s.syncErrors ?? 0)
    if (v === 'enable') void enable(s.name)
    if (v === 'why') { setPicked('s:' + s.name); void loadWhy(s.name, errs) }
    if (v === 'disable') void act({ kind: 'subscription.disable', name: s.name }, `${s.name} disabled`)
    if (v === 'refresh') setForm({ mode: 'refresh-subscription', sub: s })
    if (v === 'connection') setForm({ mode: 'subscription-connection', sub: s })
    if (v === 'publications') setForm({ mode: 'subscription-publications', sub: s })
    if (v === 'options') setForm({ mode: 'subscription-options', sub: s })
    if (v === 'drop') setForm({ mode: 'drop-subscription', sub: s })
  }
  const pickedSub = picked?.startsWith('s:') && !form ? subs?.find((x) => 's:' + x.name === picked) : undefined
  const streaming = database?.engine === 'postgres'
  const newButton = tab === 'publications'
    ? <Button size="xs" onClick={() => setForm({ mode: 'new-publication' })}>New publication</Button>
    : tab === 'subscriptions' ? <Button size="xs" onClick={() => setForm({ mode: 'new-subscription' })}>New subscription</Button>
    : tab === 'slots' ? <Button size="xs" onClick={() => setForm({ mode: 'new-slot' })}>Create slot</Button>
    : null

  return (
    <PanelFrame title="Replication" narrow={narrow} onBack={onBack}
      blurb={streaming
        ? 'What this database publishes and subscribes to, and the standby and failover nodes of its server. Every change runs through the server’s postgres account and is recorded.'
        : 'What this database publishes and what it subscribes to. Logical replication only; every change runs through the server’s postgres account and is recorded.'}
      right={!form ? (
        <Group gap="xs" wrap="nowrap">
          <Switch size="xs" label={narrow ? '' : 'Every 10 s'} checked={auto} onChange={(e) => setAuto(e.currentTarget.checked)} aria-label="Refresh automatically" />
          <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Refresh"><IconRefresh size={16} /></ActionIcon>
          {newButton}
        </Group>
      ) : undefined}>
      {form ? (
        <ReplicationForm form={form} admin={admin} pubs={pubs ?? []} onCancel={() => setForm(null)}
          onDone={() => { const f = form; closeForm(); if (f.mode === 'skip-subscription') void watch(f.sub.name) }} />
      ) : (
        <>
          {pubs && subs && <ReplicationTiles pubs={pubs} subs={subs} narrow={narrow} />}
          <Group px="md" py="xs" gap="sm" wrap="wrap">
            <SegmentedControl size="xs" value={tab ?? 'publications'} onChange={setTab} fullWidth={narrow} aria-label="Replication views"
              data={[
                { value: 'publications', label: `Publications${pubs ? ` · ${pubs.length}` : ''}` },
                { value: 'subscriptions', label: `Subscriptions${subs ? ` · ${subs.length}` : ''}` },
                ...(streaming ? [{ value: 'slots', label: `Slots${slots ? ` · ${slots.length}` : ''}` }] : []),
                ...(streaming ? [{ value: 'streaming', label: 'Standby & failover' }] : []),
              ]} />
            {asOf && <Text size={FS.micro} c="dimmed" ml="auto">as of {asOf.toLocaleTimeString()}</Text>}
          </Group>
          {tab === 'streaming' && streaming && database ? (
            <ScrollArea style={{ flex: 1 }} type="auto"><StreamingReplicas database={database} narrow={narrow} /></ScrollArea>
          ) : tab === 'slots' && streaming ? (
            <SlotList slots={slots} failure={slotsFailure} narrow={narrow} onOpen={onOpenSlot} databaseId={database?.id}
              onDrop={(slot) => setForm({ mode: 'drop-slot', slot })} />
          ) : <>
          {failure && <Box p="md"><AdminRefused error={failure} /></Box>}
          {!pubs || !subs ? (!failure && <Loader size={16} m="md" />) : (
            <ScrollArea style={{ flex: 1 }} type="auto">
              {tab === 'publications' && (
                <>
                  <Table verticalSpacing={4} fz={12} striped highlightOnHover>
                    <Table.Thead>
                      <Table.Tr><Table.Th>Publication</Table.Th><Table.Th>Tables</Table.Th>{!narrow && <Table.Th>Publishes</Table.Th>}{!narrow && <Table.Th>Set up by</Table.Th>}<Table.Th></Table.Th></Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {pubs.map((p) => (
                        <Table.Tr key={p.name} onClick={() => setPicked(picked === 'p:' + p.name ? null : 'p:' + p.name)} style={{ cursor: 'pointer' }}>
                          <Table.Td><Text size={FS.meta} ff="monospace" fw={600}>{p.name}</Text></Table.Td>
                          <Table.Td>
                            <Text size={FS.meta} fw={600}>{p.allTables ? 'All tables' : `${p.tables?.length ?? 0} table${p.tables?.length === 1 ? '' : 's'}`}</Text>
                            <Text size={FS.micro} c="dimmed" ff="monospace" lineClamp={1}>{p.allTables ? 'every table in this database, now and later' : p.tables?.join(', ')}</Text>
                          </Table.Td>
                          {!narrow && <Table.Td><Text size={FS.meta} ff="monospace">{p.publish.join(', ')}</Text></Table.Td>}
                          {!narrow && <Table.Td><Text size={FS.micro} c="dimmed">{p.setUpBy ?? `${p.owner} · not through Argus`}</Text></Table.Td>}
                          <Table.Td ta="right">
                            <Group gap={4} justify="flex-end" wrap="nowrap" onClick={(e) => e.stopPropagation()}>
                              {!p.allTables && <Button size="compact-xs" variant="default" onClick={() => setForm({ mode: 'publication-tables', pub: p })}>Change tables</Button>}
                              <Button size="compact-xs" variant="default" onClick={() => setForm({ mode: 'publication-options', pub: p })}>Options</Button>
                              <Button size="compact-xs" variant="subtle" color="rose" onClick={() => setForm({ mode: 'drop-publication', pub: p })}>Drop</Button>
                            </Group>
                          </Table.Td>
                        </Table.Tr>
                      ))}
                    </Table.Tbody>
                  </Table>
                  {pubs.length === 0 && <Text size={FS.meta} c="dimmed" p="md">This database publishes nothing yet.</Text>}
                  <WhereFrom>
                    Every publication on this server is listed, whoever made it; one set up outside Argus can be changed here the same way, and the change is recorded. Which tables an all-tables publication covers cannot be changed, only what it publishes. Publishing all tables needs superuser, which the helper has.
                  </WhereFrom>
                </>
              )}
              {tab === 'subscriptions' && (
                <>
                  <Table verticalSpacing={4} fz={12} striped highlightOnHover>
                    <Table.Thead>
                      <Table.Tr><Table.Th>Subscription</Table.Th><Table.Th>Publisher</Table.Th>{!narrow && <Table.Th>Publications</Table.Th>}<Table.Th>Status</Table.Th><Table.Th>Tables</Table.Th>{!narrow && <Table.Th>Errors</Table.Th>}<Table.Th></Table.Th></Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {subs.map((s) => {
                        const ws = whys[s.name]
                        const showWhy = needsWhy(s) || !!bounced[s.name]
                        const st = ws?.why?.turnedOff && !s.enabled ? { label: 'turned itself off', color: 'rose' } : subscriptionStatus(s)
                        const errs = (s.applyErrors ?? 0) + (s.syncErrors ?? 0)
                        return (
                          <Fragment key={s.name}>
                          <Table.Tr onClick={() => setPicked('s:' + s.name)} style={{ cursor: 'pointer' }}>
                            <Table.Td>
                              <Text size={FS.meta} ff="monospace" fw={600}>{s.name}</Text>
                              <Text size={FS.micro} c="dimmed">{s.slot ? `slot ${s.slot}` : 'no slot'}{s.setUpBy ? ` · ${s.setUpBy}` : ` · ${s.owner} · not through Argus`}</Text>
                            </Table.Td>
                            <Table.Td>
                              <Text size={FS.meta} ff="monospace">{s.publisher || '—'}</Text>
                              <Tooltip label={s.conninfo} withArrow multiline maw={420}>
                                <Text size={FS.micro} c="dimmed">{s.conninfo.includes('password=[redacted]') ? 'password not shown' : 'no password in the connection'}</Text>
                              </Tooltip>
                            </Table.Td>
                            {!narrow && <Table.Td><Text size={FS.meta} ff="monospace">{s.publications.join(', ')}</Text></Table.Td>}
                            <Table.Td>
                              <Badge size="xs" variant="light" color={st.color} radius="sm">{st.label}</Badge>
                              <Text size={FS.micro} c="dimmed">
                                {s.enabled && <>lag <b style={{ color: (s.applyLagS ?? 0) > 300 ? INK.denied : undefined }}>{fmtLag(s.applyLagS)}</b></>}
                                {s.workerPid ? ` · worker ${s.workerPid}` : ''}
                                {s.lastMessageAt ? ` · last message ${new Date(s.lastMessageAt).toLocaleTimeString()}` : ''}
                              </Text>
                            </Table.Td>
                            <Table.Td>
                              <Text size={FS.meta}><b>{s.tablesReady}</b> ready{s.tablesSyncing ? <> · <b style={{ color: INK.pending }}>{s.tablesSyncing}</b> copying</> : null}{s.tablesWaiting ? <> · {s.tablesWaiting} waiting</> : null}</Text>
                            </Table.Td>
                            {!narrow && (
                              <Table.Td>
                                {s.applyErrors === null || s.applyErrors === undefined ? <Text size={FS.micro} c="dimmed">—</Text>
                                  : errs ? (
                                    <Tooltip label={`${s.applyErrors} while applying · ${s.syncErrors} while copying tables`} withArrow>
                                      <Badge size="sm" variant="light" color="rose" radius="sm" style={{ cursor: 'pointer' }}
                                        onClick={(e) => { e.stopPropagation(); setPicked('s:' + s.name); if (needsWhy(s)) void loadWhy(s.name, errs) }}>
                                        {errs} error{errs === 1 ? '' : 's'}
                                      </Badge>
                                    </Tooltip>
                                  )
                                    : <Text size={FS.micro} c="dimmed">none</Text>}
                              </Table.Td>
                            )}
                            <Table.Td ta="right">
                              <SubscriptionActions s={s} onPick={(v) => subAction(s, v)} />
                            </Table.Td>
                          </Table.Tr>
                          {showWhy && (
                            <Table.Tr>
                              <Table.Td colSpan={narrow ? 5 : 7} style={{ background: 'transparent' }}>
                                <WhyCard sub={s} state={ws} bouncedAfter={bounced[s.name]} watching={watching === s.name}
                                  canOpenSql={!!onOpenSql} onAction={(why, a, sql) => whyAction(s, why, a, sql)} />
                              </Table.Td>
                            </Table.Tr>
                          )}
                          {watching === s.name && !showWhy && (
                            <Table.Tr>
                              <Table.Td colSpan={narrow ? 5 : 7}>
                                <Group gap="xs"><Loader size={12} /><Text size={FS.meta}>Enabled. Watching {s.name} for a few seconds to see that it stays on…</Text></Group>
                              </Table.Td>
                            </Table.Tr>
                          )}
                          </Fragment>
                        )
                      })}
                    </Table.Tbody>
                  </Table>
                  {subs.length === 0 && <Text size={FS.meta} c="dimmed" p="md">This database subscribes to nothing yet.</Text>}
                  <WhereFrom>
                    Every subscription of this database is listed, whoever made it. Status is the server’s: pg_stat_subscription and the state of each table. Lag is now minus the last applied transaction’s commit time. Error counts come from pg_stat_subscription_stats (Postgres 15 and later). When one stops, Argus reads the reason from the server’s own log and shows it under the subscription.
                    The publisher’s password is never shown: the list strips it before anything leaves the server.
                  </WhereFrom>
                </>
              )}
            </ScrollArea>
          )}
          </>}
        </>
      )}
      <Drawer opened={!!pickedSub} onClose={() => setPicked(null)} position={narrow ? 'bottom' : 'right'} size={narrow ? '85%' : 460}
        title={pickedSub ? <Text ff="monospace" fw={650}>{pickedSub.name}</Text> : null}>
        {pickedSub && (
          <SubscriptionDetail s={pickedSub} why={whys[pickedSub.name]} bouncedAfter={bounced[pickedSub.name]} watching={watching === pickedSub.name}
            canOpenSql={!!onOpenSql} onWhyAction={(why, a, sql) => { setPicked(null); whyAction(pickedSub, why, a, sql) }}
            onPick={(v) => { if (v !== 'why') setPicked(null); subAction(pickedSub, v) }} />
        )}
      </Drawer>
    </PanelFrame>
  )
}

type SubAction = 'enable' | 'disable' | 'why' | 'refresh' | 'connection' | 'publications' | 'options' | 'drop'

/** The next step as a button, and the rest in a menu. */
function SubscriptionActions({ s, onPick, full }: { s: PGSubscription; onPick: (v: SubAction) => void; full?: boolean }) {
  return (
    <Group gap={4} justify="flex-end" wrap="nowrap" onClick={(e) => e.stopPropagation()}>
      {s.enabled
        ? <Button size="compact-xs" variant="default" onClick={() => onPick('disable')}>Disable</Button>
        : <Button size="compact-xs" onClick={() => onPick('enable')}>Enable</Button>}
      {full && <Button size="compact-xs" variant="default" onClick={() => onPick('connection')}>Change connection</Button>}
      <Menu position="bottom-end" withinPortal shadow="md">
        <Menu.Target>
          <ActionIcon variant="subtle" color="slate" size="sm" aria-label={`More for ${s.name}`}><IconDots size={15} /></ActionIcon>
        </Menu.Target>
        <Menu.Dropdown>
          {needsWhy(s) && !full && <Menu.Item onClick={() => onPick('why')}>Why did it stop?</Menu.Item>}
          <Menu.Item disabled={!s.enabled} onClick={() => onPick('refresh')}>Refresh publication</Menu.Item>
          {!full && <Menu.Item onClick={() => onPick('connection')}>Change connection…</Menu.Item>}
          <Menu.Item onClick={() => onPick('publications')}>Change publications…</Menu.Item>
          <Menu.Item onClick={() => onPick('options')}>Options…</Menu.Item>
          <Menu.Divider />
          <Menu.Item color="rose" onClick={() => onPick('drop')}>Drop…</Menu.Item>
        </Menu.Dropdown>
      </Menu>
    </Group>
  )
}

function ReplicationTiles({ pubs, subs, narrow }: { pubs: PGPublication[]; subs: PGSubscription[]; narrow: boolean }) {
  const off = subs.filter((s) => !s.enabled).length
  const errs = subs.reduce((n, s) => n + (s.applyErrors ?? 0) + (s.syncErrors ?? 0), 0)
  const lags = subs.filter((s) => s.enabled && s.applyLagS !== null && s.applyLagS !== undefined).map((s) => s.applyLagS as number)
  const lag = lags.length ? Math.max(...lags) : null
  return (
    <Box px="md" pt="sm">
      <SummaryTiles narrow={narrow} tiles={[
        { label: 'Publications', value: String(pubs.length) },
        { label: 'Subscriptions', value: String(subs.length), note: subs.length ? `${subs.length - off} running` : undefined },
        { label: 'Stopped', value: String(off), note: off ? (errs ? `${errs} errors so far` : 'disabled') : 'none', tone: off ? 'denied' : undefined },
        { label: 'Most behind', value: lag === null ? '—' : fmtLag(lag), note: lag === null ? 'nothing running' : 'apply lag', tone: lag !== null && lag > 300 ? 'pending' : undefined },
      ]} />
    </Box>
  )
}

/** The small print behind a table, one click away. */
function SlotList({ slots, failure, narrow, onOpen, onDrop, databaseId }: {
  slots: PGSlot[] | null; failure: AdminFailure | null; narrow?: boolean
  onOpen?: (name: string) => void; onDrop: (slot: PGSlot) => void; databaseId?: string
}) {
  // What Change capture remembers of each slot: who last read it and when.
  const { data: view } = useQuery(databaseCDCQuery(databaseId ?? '', Boolean(databaseId)))
  const seen = new Map((view && !isMSCDC(view) && !isLogCDC(view) ? view.slots : []).map((x) => [x.name, x]))
  if (failure && !slots) return <Box p="md"><AdminRefused error={failure} /></Box>
  if (!slots) return <Loader size={16} m="md" />
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Table verticalSpacing={4} fz={12} striped highlightOnHover>
        <Table.Thead>
          <Table.Tr><Table.Th>Slot</Table.Th><Table.Th>Status</Table.Th>{!narrow && <Table.Th>Reader</Table.Th>}<Table.Th>WAL kept</Table.Th><Table.Th></Table.Th></Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {slots.map((s) => {
            const st = slotState(s)
            const replica = s.name.startsWith(REPLICA_SLOT)
            return (
              <Table.Tr key={s.name}>
                <Table.Td>
                  <Text size={FS.meta} ff="monospace" fw={600}>{s.name}</Text>
                  <Text size={FS.micro} c="dimmed">{[s.type, s.plugin, s.database].filter(Boolean).join(' · ')}</Text>
                </Table.Td>
                <Table.Td><Badge size="xs" variant="light" color={st.color} radius="sm">{st.label}</Badge></Table.Td>
                {!narrow && <Table.Td><Text size={FS.micro} c={s.active ? undefined : 'dimmed'}>{slotReader(s, seen.get(s.name))}</Text></Table.Td>}
                <Table.Td><Text size={FS.meta} ff="monospace">{bytes(s.retainedBytes)}</Text></Table.Td>
                <Table.Td ta="right">
                  <Group gap={4} justify="flex-end" wrap="nowrap">
                    {onOpen && <Button size="compact-xs" variant="default" onClick={() => onOpen(s.name)}>Change capture</Button>}
                    {replica
                      ? <Tooltip label="A streaming replica Argus made keeps this slot; remove the replica instead" withArrow><Text size={FS.micro} c="dimmed">replica’s</Text></Tooltip>
                      : <Button size="compact-xs" variant="subtle" color="rose" onClick={() => onDrop(s)}>Drop</Button>}
                  </Group>
                </Table.Td>
              </Table.Tr>
            )
          })}
        </Table.Tbody>
      </Table>
      {slots.length === 0 && <Text size={FS.meta} c="dimmed" p="md">No replication slots on this server.</Text>}
      {failure && <Box p="md"><AdminRefused error={failure} /></Box>}
      <WhereFrom>
        Every replication slot on this server is listed, whoever made it, read live from pg_replication_slots; temporary slots are left out. Active means a reader is connected to it now; the tool is named from the application name it connected with. For a slot that is not active, the reader is the last one Change capture saw, which reads every slot every 5 minutes. A slot that is not active still keeps WAL for its reader. Lost means the WAL its reader needs is gone and it can never resume.
      </WhereFrom>
    </ScrollArea>
  )
}

function WhereFrom({ children }: { children: React.ReactNode }) {
  return (
    <Box p="md">
      <Popover width={420} position="top-start" withArrow shadow="md">
        <Popover.Target>
          <Anchor component="button" type="button" size={FS.micro} c="dimmed" td="underline">Where these numbers come from</Anchor>
        </Popover.Target>
        <Popover.Dropdown><Text size={FS.micro}>{children}</Text></Popover.Dropdown>
      </Popover>
    </Box>
  )
}

function DetailRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <Group gap="sm" wrap="nowrap" align="flex-start">
      <Text size={FS.micro} c="dimmed" w={110} style={{ flexShrink: 0 }}>{label}</Text>
      <Box style={{ minWidth: 0, flex: 1 }}>{children}</Box>
    </Group>
  )
}

/** One subscription: why it stopped first, then how it connects, its tables, and what you can do. */
function SubscriptionDetail({ s, why, bouncedAfter, watching, canOpenSql, onWhyAction, onPick }: {
  s: PGSubscription
  why?: WhyState
  bouncedAfter?: number
  watching: boolean
  canOpenSql: boolean
  onWhyAction: (why: PGSubscriptionWhy, a: WhyAction, sql?: { text: string; name: string }) => void
  onPick: (v: SubAction) => void
}) {
  const st = why?.why?.turnedOff && !s.enabled ? { label: 'turned itself off', color: 'rose' } : subscriptionStatus(s)
  const total = s.tablesReady + s.tablesSyncing + s.tablesWaiting
  const H = ({ children }: { children: React.ReactNode }) => <Text size={FS.micro} c="dimmed" tt="uppercase" fw={650} mt="xs" style={{ letterSpacing: '.07em' }}>{children}</Text>
  return (
    <Stack gap="sm">
      <Group gap="xs"><Badge size="sm" variant="light" color={st.color} radius="sm">{st.label}</Badge>
        {s.enabled && <Text size={FS.meta} c="dimmed">lag {fmtLag(s.applyLagS)}</Text>}</Group>
      {(needsWhy(s) || bouncedAfter) && (
        <>
          <H>Why it stopped</H>
          <WhyCard sub={s} state={why} bouncedAfter={bouncedAfter} watching={watching} canOpenSql={canOpenSql} onAction={onWhyAction} />
        </>
      )}
      <H>Connection</H>
      <DetailRow label="Publisher"><Text size={FS.meta} ff="monospace">{s.publisher || '—'}</Text></DetailRow>
      <DetailRow label="Password"><Text size={FS.meta}>{s.conninfo.includes('password=[redacted]') ? 'set, never shown' : 'none in the connection'}</Text></DetailRow>
      <DetailRow label="Slot"><Text size={FS.meta} ff="monospace">{s.slot || 'no slot'}</Text></DetailRow>
      <DetailRow label="Publications"><Text size={FS.meta} ff="monospace">{s.publications.join(', ')}</Text></DetailRow>
      <DetailRow label="Set up by"><Text size={FS.meta}>{s.setUpBy ?? `${s.owner}, not through Argus`}</Text></DetailRow>
      {s.lastMessageAt && <DetailRow label="Last message"><Text size={FS.meta}>{new Date(s.lastMessageAt).toLocaleString()}</Text></DetailRow>}
      {(s.syncCommit || s.streaming || s.binary || s.disableOnError) && (
        <DetailRow label="Options"><Text size={FS.meta} ff="monospace">
          {[s.syncCommit && `synchronous_commit=${s.syncCommit}`, s.streaming && `streaming=${s.streaming}`, s.binary && `binary=${s.binary}`, s.disableOnError && `disable_on_error=${s.disableOnError}`].filter(Boolean).join(' · ')}
        </Text></DetailRow>
      )}
      <H>Tables</H>
      <Text size={FS.meta}><b>{s.tablesReady}</b> of {total} ready{s.tablesSyncing ? <> · <b style={{ color: INK.pending }}>{s.tablesSyncing}</b> copying</> : null}{s.tablesWaiting ? <> · {s.tablesWaiting} waiting</> : null}</Text>
      <Box h={4} style={{ borderRadius: 4, background: 'var(--color-line)', overflow: 'hidden' }}>
        <Box h={4} w={`${total ? (s.tablesReady / total) * 100 : 0}%`} style={{ background: 'var(--color-verified)' }} />
      </Box>
      {s.applyErrors !== null && s.applyErrors !== undefined && (
        <DetailRow label="Errors so far"><Text size={FS.meta} c={(s.applyErrors ?? 0) + (s.syncErrors ?? 0) ? 'rose' : 'dimmed'}>{s.applyErrors} while applying · {s.syncErrors} while copying tables</Text></DetailRow>
      )}
      <Box pt="sm" style={{ borderTop: '1px solid var(--color-line)' }}>
        <SubscriptionActions s={s} onPick={onPick} full />
      </Box>
    </Stack>
  )
}

/* ── Why it stopped ───────────────────────────────────────────────────── */

const ACTION_LABEL: Record<WhyAction, string> = {
  sql: 'Open the fix in the editor', enable: 'Enable', skip: 'Skip this transaction…', connection: 'Change connection…',
  publications: 'Change publications…', refresh: 'Refresh publication…', options: 'Options…',
}

/** Under a stopped subscription: what happened, the server's own message,
 *  and the one fix for it, with the buttons that do it. */
export function WhyCard({ sub, state, bouncedAfter, watching, canOpenSql, onAction }: {
  sub: PGSubscription; state?: WhyState; bouncedAfter?: number; watching: boolean; canOpenSql: boolean
  onAction: (why: PGSubscriptionWhy, a: WhyAction, sql?: { text: string; name: string }) => void
}) {
  const [raw, setRaw] = useState(false)
  // Sticky and no wider than the screen: on a phone the table scrolls
  // sideways, and the reason must not scroll away with it.
  const box = { borderRadius: 8, border: '1px solid var(--mantine-color-rose-light-color)', background: 'var(--mantine-color-rose-light)', padding: '10px 12px',
    position: 'sticky' as const, left: 0, maxWidth: 'calc(100vw - 40px)' }
  if (!state || (state.loading && !state.why)) {
    return <Group gap="xs" p={4}><Loader size={12} /><Text size={FS.meta}>Reading why {sub.name} stopped from the server’s log…</Text></Group>
  }
  if (state.failure || !state.why) {
    return <Box style={box}><Text size={FS.meta}>Argus could not read why {sub.name} stopped: {state.failure?.error ?? 'no answer'}. An agent older than this console does not have this; the counts above are all it reports.</Text></Box>
  }
  const w = state.why
  const x = explain(w)
  const e = w.error
  const actions = x.actions.filter((a) => (a !== 'sql' || (canOpenSql && x.sql)) && (a !== 'enable' || !sub.enabled))
  return (
    <Box style={box} role="region" aria-label={`Why ${sub.name} stopped`}>
      {bouncedAfter && <Text size={FS.meta} fw={700} mb={4}>You enabled it and it turned itself off again about {bouncedAfter} s later.</Text>}
      <Text size={FS.meta} fw={600}>{x.headline}</Text>
      <Text size={FS.meta} mt={6}><b>What went wrong:</b> {x.cause}</Text>
      <Text size={FS.meta} mt={6}><b>Fix:</b> {x.fix}</Text>
      {e && (
        <Group gap="md" mt={6} wrap="wrap">
          {e.table && <Text size={FS.micro}>Table <Code fz={11}>{e.table}</Code></Text>}
          {e.change && <Text size={FS.micro}>Change <Code fz={11}>{e.change}</Code></Text>}
          {e.xid && <Text size={FS.micro}>Publisher transaction <Code fz={11}>{e.xid}</Code></Text>}
          {e.lsn && <Text size={FS.micro}>Finished at <Code fz={11}>{e.lsn}</Code></Text>}
          {w.errors > 1 && <Text size={FS.micro}>{w.errors} errors since {whenLogged(w.firstAt)}</Text>}
        </Group>
      )}
      {actions.length > 0 && (
        <Group gap="xs" mt="sm">
          {actions.map((a, i) => (
            <Button key={a} size="compact-xs" variant={i === 0 ? 'filled' : 'default'} color={a === 'skip' ? 'rose' : undefined}
              loading={a === 'enable' && watching} onClick={() => onAction(w, a, x.sql)}>{ACTION_LABEL[a]}</Button>
          ))}
        </Group>
      )}
      {e && (
        <>
          <Button size="compact-xs" variant="subtle" mt={6} px={0} onClick={() => setRaw(!raw)}>{raw ? 'Hide' : 'Show'} the server’s message</Button>
          {raw && (
            <Code block fz={11} mt={4} style={{ whiteSpace: 'pre-wrap' }}>
              {[`${e.severity}:  ${e.message}${e.code ? ` (${e.code})` : ''}`, e.detail && `DETAIL:  ${e.detail}`, e.hint && `HINT:  ${e.hint}`,
                e.context && `CONTEXT:  ${e.context}`].filter(Boolean).join('\n')}
            </Code>
          )}
        </>
      )}
      <Text size={FS.micro} c="dimmed" mt={6}>
        {w.log ? `From the server’s log, ${w.log}${e?.at ? `, written ${whenLogged(e.at)}` : ''}.` : w.logNote}
        {w.disableOnError === 'on' ? ' disable_on_error is on: the subscription turns itself off at the first error instead of retrying.' : ''}
      </Text>
    </Box>
  )
}

/* ── Forms ─────────────────────────────────────────────────────────────── */

function ConnFields({ conn, setConn, note }: { conn: ConnInfo; setConn: (c: ConnInfo) => void; note?: string }) {
  return (
    <>
      <Group grow mt="sm" align="flex-start">
        <TextInput size="xs" label="Publisher host" value={conn.host} onChange={(e) => setConn({ ...conn, host: e.currentTarget.value })} placeholder="eu-db-01.internal" style={{ flex: 3 }} {...NOT_A_SIGN_IN} />
        <NumberInput size="xs" label="Port" value={conn.port ?? 5432} min={1} max={65535} onChange={(v) => setConn({ ...conn, port: typeof v === 'number' ? v : 5432 })} style={{ flex: 1 }} />
        <TextInput size="xs" label="Database" value={conn.dbname} onChange={(e) => setConn({ ...conn, dbname: e.currentTarget.value })} style={{ flex: 2 }} {...NOT_A_SIGN_IN} />
      </Group>
      <Group grow mt="xs" align="flex-start">
        <TextInput size="xs" label="User" value={conn.user} onChange={(e) => setConn({ ...conn, user: e.currentTarget.value })} {...NOT_A_SIGN_IN} />
        <PasswordInput size="xs" label="Password" value={conn.password ?? ''} onChange={(e) => setConn({ ...conn, password: e.currentTarget.value })} autoComplete="new-password" />
        <Select size="xs" label="SSL" data={['require', 'verify-ca', 'verify-full', 'prefer', 'disable']} value={conn.sslmode ?? 'require'} onChange={(v) => setConn({ ...conn, sslmode: v ?? 'require' })} />
      </Group>
      <Text size={FS.micro} c="dimmed" mt={6}>
        {note ?? 'Postgres stores this connection string on the server, as it does for every subscription; Argus does not keep a copy and will not show it again. Leave the password empty to use a .pgpass entry or a client certificate on the server.'}
      </Text>
    </>
  )
}

function ReplicationForm({ form, admin, pubs, onDone, onCancel }: {
  form: Form; admin: Admin; pubs: PGPublication[]; onDone: () => void; onCancel: () => void
}) {
  const [name, setName] = useState('')
  const [allTables, setAllTables] = useState(false)
  const [tables, setTables] = useState(form.mode === 'publication-tables' ? (form.pub.tables ?? []).join('\n') : '')
  const [publish, setPublish] = useState<string[]>(form.mode === 'publication-options' ? form.pub.publish : ['insert', 'update', 'delete', 'truncate'])
  const [viaRoot, setViaRoot] = useState(form.mode === 'publication-options' ? !!form.pub.viaRoot : false)
  const [conn, setConn] = useState<ConnInfo>({ host: '', port: 5432, dbname: '', user: '', password: '', sslmode: 'require' })
  const [publications, setPublications] = useState(form.mode === 'subscription-publications' ? form.sub.publications.join(', ') : '')
  const [refresh, setRefresh] = useState(form.mode === 'subscription-publications' ? form.sub.enabled : true)
  const [slotName, setSlotName] = useState(form.mode === 'subscription-options' ? (form.sub.slot ?? '') : '')
  const [syncCommit, setSyncCommit] = useState(form.mode === 'subscription-options' ? (form.sub.syncCommit || 'off') : 'off')
  const [streaming, setStreaming] = useState(form.mode === 'subscription-options' ? (form.sub.streaming || 'off') : 'off')
  const [binary, setBinary] = useState(form.mode === 'subscription-options' ? form.sub.binary === 'on' : false)
  const [disableOnError, setDisableOnError] = useState(form.mode === 'subscription-options' ? form.sub.disableOnError === 'on' : false)
  const [copyData, setCopyData] = useState(true)
  const [createSlot, setCreateSlot] = useState(true)
  const [enabled, setEnabled] = useState(true)
  const [publisherGone, setPublisherGone] = useState(false)
  const [slotType, setSlotType] = useState<'logical' | 'physical'>('logical')
  const [plugin, setPlugin] = useState('pgoutput')
  const [typed, setTyped] = useState('')
  const [understood, setUnderstood] = useState(false)
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState<AdminFailure | null>(null)

  const tableList = tables.split(/[\n,]/).map((t) => t.trim()).filter(Boolean)
  const pubList = publications.split(/[\n,]/).map((t) => t.trim()).filter(Boolean)
  let op: AdminOp | null = null
  let title = ''
  let verb = ''
  let confirmName = ''
  let danger = false
  switch (form.mode) {
    case 'new-publication':
      title = 'New publication'; verb = 'Create publication'
      op = name && (allTables || tableList.length) ? { kind: 'publication.create', name, allTables, tables: allTables ? undefined : tableList, publish } : null
      break
    case 'publication-tables':
      title = `Change the tables of ${form.pub.name}`; verb = 'Set tables'
      op = tableList.length ? { kind: 'publication.tables', name: form.pub.name, tables: tableList } : null
      break
    case 'publication-options': {
      title = `Options of ${form.pub.name}`; verb = 'Set options'
      const changed = publish.join() !== form.pub.publish.join() || viaRoot !== !!form.pub.viaRoot
      op = changed && publish.length ? { kind: 'publication.options', name: form.pub.name, publish, viaRoot } : null
      break
    }
    case 'drop-publication':
      title = `Drop ${form.pub.name}`; verb = 'Drop publication'; confirmName = form.pub.name; danger = true
      op = { kind: 'publication.drop', name: form.pub.name }
      break
    case 'new-subscription':
      title = 'New subscription'; verb = 'Create subscription'
      op = name && conn.host && conn.dbname && conn.user && pubList.length
        ? { kind: 'subscription.create', name, conn, publications: pubList, copyData, createSlot, enabled }
        : null
      break
    case 'subscription-connection':
      title = `Change the connection of ${form.sub.name}`; verb = 'Change connection'
      op = conn.host && conn.dbname && conn.user ? { kind: 'subscription.connection', name: form.sub.name, conn } : null
      break
    case 'refresh-subscription':
      title = `Refresh ${form.sub.name}`; verb = 'Refresh publication'
      op = { kind: 'subscription.refresh', name: form.sub.name, copyData }
      break
    case 'subscription-publications':
      title = `Change the publications of ${form.sub.name}`; verb = 'Set publications'
      op = pubList.length ? { kind: 'subscription.publications', name: form.sub.name, publications: pubList, refresh, copyData: refresh ? copyData : undefined } : null
      break
    case 'subscription-options': {
      title = `Options of ${form.sub.name}`; verb = 'Set options'
      const o: AdminOp = { kind: 'subscription.options', name: form.sub.name }
      const slot = slotName.trim()
      if (slot !== (form.sub.slot ?? '')) o.slotName = slot || 'NONE'
      if (syncCommit !== (form.sub.syncCommit || 'off')) o.syncCommit = syncCommit
      if (form.sub.streaming && streaming !== form.sub.streaming) o.streaming = streaming
      if (form.sub.binary && binary !== (form.sub.binary === 'on')) o.binary = binary
      if (form.sub.disableOnError && disableOnError !== (form.sub.disableOnError === 'on')) o.disableOnError = disableOnError
      op = Object.keys(o).length > 2 ? o : null
      break
    }
    case 'drop-subscription':
      title = `Drop ${form.sub.name}`; verb = 'Drop subscription'; confirmName = form.sub.name; danger = true
      op = { kind: 'subscription.drop', name: form.sub.name, publisherGone }
      break
    case 'new-slot':
      title = 'Create a replication slot'; verb = 'Create slot'
      op = name ? { kind: 'slot.create', name, slotType, plugin: slotType === 'logical' ? plugin.trim() || 'pgoutput' : undefined } : null
      break
    case 'drop-slot':
      title = `Drop ${form.slot.name}`; verb = 'Drop slot'; confirmName = form.slot.name; danger = true
      op = { kind: 'slot.drop', name: form.slot.name }
      break
    case 'skip-subscription':
      title = `Skip the transaction ${form.sub.name} stops on`; verb = 'Skip it and enable'; danger = true
      op = form.why.error?.lsn && understood ? { kind: 'subscription.skip', name: form.sub.name, lsn: form.why.error.lsn } : null
      break
  }
  const preview = usePreview(admin, op)
  const canRun = !busy && !!op && !!preview.sql && (!confirmName || typed === confirmName)

  const run = async () => {
    if (!op) return
    setBusy(true)
    const r = await admin(op)
    setBusy(false)
    if (r.error) { setFailure(r.error); return }
    notifyOk(title, r.tag ?? 'Done')
    onDone()
  }
  const toggle = (o: string) => setPublish((p) => (p.includes(o) ? p.filter((x) => x !== o) : [...p, o]))

  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={720}>
        <Text fw={650} size={FS.body}>{title}</Text>
        {form.mode === 'new-publication' && (
          <>
            <TextInput size="xs" mt="sm" label="Name" value={name} onChange={(e) => setName(e.currentTarget.value)} placeholder="orders_pub" autoComplete="off" />
            <Checkbox size="xs" mt="sm" checked={allTables} onChange={(e) => setAllTables(e.currentTarget.checked)}
              label="All tables: every table in this database, now and later (FOR ALL TABLES)" />
            {!allTables && (
              <Textarea size="xs" mt="sm" label="Tables, one per line, as schema.table" value={tables} onChange={(e) => setTables(e.currentTarget.value)} autosize minRows={3} placeholder={'public.orders\npublic.order_items'} />
            )}
            <Group mt="sm" gap="md">
              <Text size={FS.meta}>Publish:</Text>
              {['insert', 'update', 'delete', 'truncate'].map((o) => (
                <Checkbox key={o} size="xs" label={o} checked={publish.includes(o)} onChange={() => toggle(o)} />
              ))}
            </Group>
          </>
        )}
        {form.mode === 'publication-tables' && (
          <Textarea size="xs" mt="sm" label="Tables, one per line, as schema.table. This replaces the list." value={tables} onChange={(e) => setTables(e.currentTarget.value)} autosize minRows={3} />
        )}
        {form.mode === 'publication-options' && (
          <>
            <Group mt="sm" gap="md">
              <Text size={FS.meta}>Publish:</Text>
              {['insert', 'update', 'delete', 'truncate'].map((o) => (
                <Checkbox key={o} size="xs" label={o} checked={publish.includes(o)} onChange={() => toggle(o)} />
              ))}
            </Group>
            <Checkbox size="xs" mt="sm" checked={viaRoot} onChange={(e) => setViaRoot(e.currentTarget.checked)}
              label="Publish partitioned tables as their root (publish_via_partition_root)" />
            {form.pub.allTables && <Text size={FS.micro} c="dimmed" mt="xs">An all-tables publication keeps covering every table; only what it publishes can change.</Text>}
          </>
        )}
        {form.mode === 'drop-publication' && (
          <Text size={FS.meta} c="dimmed" mt="xs">Subscribers of this publication on other servers keep failing until someone drops their subscriptions there.</Text>
        )}
        {form.mode === 'new-subscription' && (
          <>
            <TextInput size="xs" mt="sm" label="Name" value={name} onChange={(e) => setName(e.currentTarget.value)} placeholder="orders_from_eu" autoComplete="off" />
            <ConnFields conn={conn} setConn={setConn} />
            <TextInput size="xs" mt="sm" label="Publications on the publisher, comma-separated" value={publications} onChange={(e) => setPublications(e.currentTarget.value)} placeholder="orders_pub" autoComplete="off" />
            <Checkbox size="xs" mt="sm" checked={copyData} onChange={(e) => setCopyData(e.currentTarget.checked)} label="Copy existing rows first (copy_data). Off when the tables are already in sync." />
            <Checkbox size="xs" mt="xs" checked={createSlot} onChange={(e) => setCreateSlot(e.currentTarget.checked)} label="Create the replication slot on the publisher (create_slot)" />
            <Checkbox size="xs" mt="xs" checked={enabled} onChange={(e) => setEnabled(e.currentTarget.checked)} label="Start it now (enabled)" />
          </>
        )}
        {form.mode === 'subscription-connection' && (
          <ConnFields conn={conn} setConn={setConn} note="Enter the whole connection again, including the password; the previous one is not shown and is replaced." />
        )}
        {form.mode === 'refresh-subscription' && (
          <>
            <Text size={FS.meta} c="dimmed" mt="xs">Picks up tables added to the publication since. The subscription must be enabled.</Text>
            <Checkbox size="xs" mt="sm" checked={copyData} onChange={(e) => setCopyData(e.currentTarget.checked)} label="Copy the new tables’ existing rows (copy_data)" />
          </>
        )}
        {form.mode === 'subscription-publications' && (
          <>
            <TextInput size="xs" mt="sm" label="Publications on the publisher, comma-separated. This replaces the list." value={publications} onChange={(e) => setPublications(e.currentTarget.value)} autoComplete="off" />
            <Checkbox size="xs" mt="sm" checked={refresh} onChange={(e) => setRefresh(e.currentTarget.checked)} disabled={!form.sub.enabled}
              label={form.sub.enabled ? 'Refresh now: pick up the new publications’ tables (refresh)' : 'Refresh now (refresh): needs the subscription enabled; refresh it after enabling'} />
            {refresh && <Checkbox size="xs" mt="xs" checked={copyData} onChange={(e) => setCopyData(e.currentTarget.checked)} label="Copy the new tables’ existing rows (copy_data)" />}
          </>
        )}
        {form.mode === 'subscription-options' && (
          <>
            <TextInput size="xs" mt="sm" label="Replication slot on the publisher (slot_name); empty forgets it, which needs the subscription disabled" value={slotName} onChange={(e) => setSlotName(e.currentTarget.value)} autoComplete="off" />
            <Select size="xs" mt="sm" label="synchronous_commit" data={['off', 'local', 'remote_write', 'on', 'remote_apply']} value={syncCommit} onChange={(v) => setSyncCommit(v ?? 'off')} />
            {form.sub.streaming
              ? <Select size="xs" mt="sm" label="Stream large transactions before they commit (streaming)" data={['off', 'on', 'parallel']} value={streaming} onChange={(v) => setStreaming(v ?? 'off')} />
              : <Text size={FS.micro} c="dimmed" mt="xs">Streaming and binary need Postgres 14; disable_on_error needs 15.</Text>}
            {form.sub.binary && <Checkbox size="xs" mt="sm" checked={binary} onChange={(e) => setBinary(e.currentTarget.checked)} label="Receive data in binary form (binary)" />}
            {form.sub.disableOnError && <Checkbox size="xs" mt="xs" checked={disableOnError} onChange={(e) => setDisableOnError(e.currentTarget.checked)} label="Disable the subscription when applying fails instead of retrying (disable_on_error)" />}
          </>
        )}
        {form.mode === 'drop-subscription' && (
          <Checkbox size="xs" mt="sm" checked={publisherGone} onChange={(e) => setPublisherGone(e.currentTarget.checked)}
            label="The publisher is gone: don’t try to remove its slot. The slot on the publisher is then yours to drop by hand, or it keeps WAL there." />
        )}
        {form.mode === 'new-slot' && (
          <>
            <TextInput size="xs" mt="sm" label="Name: lower-case letters, digits and underscores" value={name} onChange={(e) => setName(e.currentTarget.value)} placeholder="debezium_orders" autoComplete="off" />
            <SegmentedControl size="xs" mt="sm" value={slotType} onChange={(v) => setSlotType(v as 'logical' | 'physical')} aria-label="Slot type"
              data={[{ value: 'logical', label: 'Logical' }, { value: 'physical', label: 'Physical' }]} />
            {slotType === 'logical' ? (
              <>
                <TextInput size="xs" mt="sm" label="Output plugin" value={plugin} onChange={(e) => setPlugin(e.currentTarget.value)} autoComplete="off" />
                <Text size={FS.micro} c="dimmed" mt={4}>
                  For a change capture reader (Debezium, a subscription on another server) of this database. pgoutput is built in; another plugin, such as wal2json, must be installed on the server. Needs wal_level = logical.
                </Text>
              </>
            ) : (
              <Text size={FS.micro} c="dimmed" mt="xs">For a standby or pg_basebackup that streams the whole server. It keeps WAL from its first reader on.</Text>
            )}
            <Text size={FS.meta} c="amber" mt="sm">
              A slot keeps WAL for its reader until it is read or dropped. One nobody reads fills the disk; Change capture rings a bell for it.
            </Text>
          </>
        )}
        {form.mode === 'drop-slot' && (
          <Text size={FS.meta} mt="xs">
            {form.slot.active ? 'Its reader is connected now and is cut off. ' : ''}Its reader loses its place and must start again from a new snapshot if it comes back. The WAL it keeps, {bytes(form.slot.retainedBytes)}, is freed at the next checkpoint.
          </Text>
        )}
        {(form.mode === 'new-slot' || form.mode === 'drop-slot') && (
          <Text size={FS.micro} c="dimmed" mt={4}>On a database whose changes wait for approval, this is asked for first.</Text>
        )}
        {form.mode === 'skip-subscription' && (
          <>
            <Text size={FS.meta} mt="xs">
              {form.sub.name} throws away publisher transaction {form.why.error?.xid ?? ''} (finished at {form.why.error?.lsn}) and goes on with the next one.
              Every change in it is missing here for good, not only {form.why.error?.table ? `the row in ${form.why.error.table}` : 'the row that failed'}; the publisher keeps its own.
            </Text>
            <Text size={FS.meta} c="dimmed" mt={4}>Use it when this server’s copy is the one to keep. To keep the publisher’s change, fix the row here and Enable instead.</Text>
            <Checkbox size="xs" mt="sm" checked={understood} onChange={(e) => setUnderstood(e.currentTarget.checked)}
              label={`I understand transaction ${form.why.error?.xid ?? ''}’s changes will not reach this database`} />
            <Text size={FS.micro} c="dimmed" mt={4}>On a database whose changes wait for approval, this is asked for first.</Text>
          </>
        )}
        {confirmName && (
          <TextInput size="xs" mt="sm" label={`Type ${confirmName} to confirm`} value={typed} onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" />
        )}
        <Text size={FS.micro} c="dimmed" mt="md">Recorded as</Text>
        <Code block mt={4} fz={12}>{preview.sql || (preview.error ? `— ${preview.error.error}` : 'Fill the form to see the statement.')}</Code>
        {(form.mode === 'new-subscription' || form.mode === 'subscription-connection') && (
          <Text size={FS.micro} c="dimmed" mt={4}>
            The password travels inside this one request to the agent on the server, which hands it to the helper. It is not written to the recording, the audit log, or Argus’s database.
            If the subscription cannot connect, check the publisher has wal_level = logical, a free replication slot, and a pg_hba.conf line letting this user in from this server.
          </Text>
        )}
        {pubs.length > 0 && (form.mode === 'new-subscription' || form.mode === 'subscription-publications') && (
          <Text size={FS.micro} c="dimmed" mt={4}>Publications must exist on the publisher, not here.</Text>
        )}
        {failure && <Box mt="sm"><AdminRefused error={failure} /></Box>}
        <Group mt="md" gap="xs">
          <Button size="xs" color={danger ? 'rose' : undefined} onClick={() => void run()} disabled={!canRun} loading={busy}>{verb}</Button>
          <Button size="xs" variant="default" onClick={onCancel}>Cancel</Button>
        </Group>
      </Box>
    </ScrollArea>
  )
}
