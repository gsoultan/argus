import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { RedisPartitions } from '~/components/redis/RedisPartitions'
import {
  ActionIcon, Anchor, Badge, Box, Button, Checkbox, Drawer, Group, Loader, ScrollArea, SegmentedControl, Select, Stack, Table,
  Text, TextInput, Tooltip, UnstyledButton,
} from '@mantine/core'
import { useDisclosure, useMediaQuery } from '@mantine/hooks'
import { IconGauge, IconKey, IconTool, IconLayoutColumns, IconNetwork, IconSettings, IconUsersGroup, IconFolder, IconList, IconMenu2, IconPlayerStop, IconPlus, IconRefresh, IconSearch, IconSitemap, IconStack2 } from '@tabler/icons-react'
import { redisArg } from '~/lib/redisArg'
import { FS, SP } from '~/theme'
import type { DBAccess, DBLevel, Database } from '~/types/domain'
import { useCompletion } from '~/components/Autocomplete'
import { completeRedis } from '~/lib/redisComplete'
import { ConfirmByName, FatalBanner } from '~/components/StoreChrome'
import { useFrameHeight } from '~/components/useFrameHeight'
import { DatabaseHeader, DatabaseRail, RailPicker, useRailFold, type RailItem } from '~/components/DatabaseShell'
import { formatRedis, plain, useStoreSession, type RedisKey, type RedisValue, type StoreAnswer, type StoreRequest } from '~/components/useStoreSession'
import { useRedisChange } from '~/components/redis/useRedisChange'
import { RedisKeyEditor } from '~/components/redis/RedisKeyEditor'
import { RedisStreamGroups } from '~/components/redis/RedisStreamGroups'
import { treeLevel, ttlText } from '~/lib/redisManage'
import { notifyOk, notifyWarn } from '~/lib/notify'

/*
Redis in the browser: a key browser on the left (SCAN, never KEYS), the
selected key's value at the top, and a command line like redis-cli below it.

Nothing here decides what the person may do: Redis's ACL user for their level
does, and a refusal is Redis's own NOPERM, shown as it came. The one thing the
console adds is asking for the server's name before a command the agent will
only run confirmed.
*/

const NewKey = lazy(() => import('~/components/redis/RedisNewKey').then((m) => ({ default: m.NewKey })))
const RedisOverview = lazy(() => import('~/components/redis/RedisOverview').then((m) => ({ default: m.RedisOverview })))
const RedisConfig = lazy(() => import('~/components/redis/RedisConfig').then((m) => ({ default: m.RedisConfig })))
const RedisUsers = lazy(() => import('~/components/redis/RedisUsers').then((m) => ({ default: m.RedisUsers })))
const RedisNetwork = lazy(() => import('~/components/redis/RedisNetwork').then((m) => ({ default: m.RedisNetwork })))
const MaintenancePanel = lazy(() => import('~/components/DatabaseMaintenance').then((m) => ({ default: m.MaintenancePanel })))
const RedisBulk = lazy(() => import('~/components/redis/RedisBulk').then((m) => ({ default: m.RedisBulk })))

type Tab = 'overview' | 'keys' | 'partitions' | 'maintenance' | 'config' | 'users' | 'network'

export interface RedisWorkspaceProps {
  database: Database
  access: DBAccess
  getTicket: (level?: DBLevel) => Promise<{ ticket: string; role: string; level: DBLevel } | null>
  endpoint: string
  onAskForAccess?: () => void
  /** A tab to open first, as ?panel=network does from a server's applications. */
  initialPanel?: string
}

// Key types are not findings, so they stay neutral: the semantic colours
// are kept for verified, pending, denied and live.
const typeBadge = { variant: 'outline', color: 'slate', radius: 'sm' } as const

interface Line { id: number; cmd: string; out: string; error?: boolean; ms?: number }

export function RedisWorkspace({ database, access, getTicket, endpoint, onAskForAccess, initialPanel }: RedisWorkspaceProps) {
  const narrow = useMediaQuery('(max-width: 48em)') ?? false
  const frame = useRef<HTMLDivElement>(null)
  const frameHeight = useFrameHeight(frame, Boolean(narrow), 'calc(100dvh - 120px)')
  const [keysOpen, keysDrawer] = useDisclosure(false)
  const s = useStoreSession(database, getTicket, endpoint)
  const level = s.ready?.level ?? access.level
  const ops = s.ready?.ops ?? []
  const can = (op: string) => ops.includes(op)
  const { change, dialog: approvalDialog } = useRedisChange(s, database)
  const [tab, setTab] = useState<Tab>(initialPanel === 'network' || initialPanel === 'maintenance' ? initialPanel : 'keys')
  // The rail: what used to be the row of tabs, each shown only when the
  // session's user may run what it needs.
  const railItems: RailItem[] = [
    { key: 'keys', label: 'Keys', icon: IconKey, hint: 'Find, read and change keys; the command line', group: 'work' },
    ...(can('info') ? [{ key: 'overview', label: 'Overview', icon: IconGauge, hint: 'Memory, operations, hit rate, saves and replicas', group: 'care' as const }] : []),
    { key: 'partitions', label: 'Partitions', icon: IconLayoutColumns, hint: 'Why Redis has none to manage, and what does the same work', group: 'care' },
    { key: 'maintenance', label: 'Maintenance', icon: IconTool, hint: 'Rewrite the append-only file, defragment memory and give empty pages back, with plans that run in a window', group: 'care' },
    ...(can('config_get') ? [{ key: 'config', label: 'Configuration', icon: IconSettings, hint: 'The server’s settings, and changing them', group: 'dba' as const }] : []),
    ...(can('acl_list') ? [{ key: 'users', label: 'Users & ACL', icon: IconUsersGroup, hint: 'Users, what each may run, and changing them', group: 'dba' as const }] : []),
    ...(can('network') ? [{ key: 'network', label: 'Network', icon: IconNetwork, hint: 'Where it listens and which machines can connect', group: 'dba' as const }] : []),
  ]
  const [railOpen, toggleRail] = useRailFold(tab === 'keys')
  const [view, setView] = useState<'list' | 'tree'>('list')
  const [prefix, setPrefix] = useState('')
  const [picked, setPicked] = useState<Set<string>>(new Set())
  const [bulk, setBulk] = useState<string | null>(null)

  // Key browser.
  const [pattern, setPattern] = useState('*')
  const [type, setType] = useState<string | null>(null)
  const [keys, setKeys] = useState<RedisKey[]>([])
  const [cursor, setCursor] = useState<string>('0')
  const [total, setTotal] = useState<number | undefined>()
  const [scanning, setScanning] = useState(false)
  const [scanErr, setScanErr] = useState<string | null>(null)

  const scan = useCallback(async (from: string, append: boolean) => {
    setScanning(true)
    // A few SCAN steps until a page is full or the walk ends, so a sparse
    // pattern does not show an empty first page.
    let c = from
    const found: RedisKey[] = []
    for (let step = 0; step < 10; step++) {
      const a = await s.ask({ op: 'scan', cursor: c, pattern, type: type ?? '', count: 200 })
      if (a.type !== 'result') {
        setScanErr(a.error ?? 'the scan failed')
        setScanning(false)
        return
      }
      if (c === '0' && a.total !== undefined) setTotal(a.total)
      found.push(...(a.keys ?? []))
      c = a.cursor ?? '0'
      if (c === '0' || found.length >= 100) break
    }
    setScanErr(null)
    setKeys((k) => (append ? [...k, ...found] : found))
    setCursor(c)
    setScanning(false)
  }, [s, pattern, type])

  useEffect(() => {
    if (s.status === 'ready') void scan('0', false)
    // Only when the session becomes ready; later scans are the person's.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s.status])

  // The selected key's value.
  const [selected, setSelected] = useState<RedisKey | null>(null)
  const [value, setValue] = useState<StoreAnswer | null>(null)
  const open = useCallback(async (k: RedisKey) => {
    setSelected(k)
    setValue(null)
    if (narrow) keysDrawer.close()
    setValue(await s.ask({ op: 'value', key: k.name, keyQ: k.q ?? false, count: 200 }))
  }, [s, narrow, keysDrawer])

  const afterEdit = useCallback((name: string | null) => {
    void scan('0', false)
    if (name === null) { setSelected(null); setValue(null) }
    else void open({ ...(selected ?? { type: '', ttl: -1 }), name })
  }, [scan, open, selected])

  const [dropping, setDropping] = useState(false)
  const dropPicked = async () => {
    setDropping(true)
    let ok = 0
    let failed = ''
    for (const name of picked) {
      const a = await change({ op: 'edit', key: name, edits: [['UNLINK', name]], undo: true })
      if (a.type === 'result') ok++
      else { failed = `${name}: ${a.error ?? 'failed'}`; break }
    }
    setDropping(false)
    setPicked(new Set())
    if (failed) notifyWarn(`${ok} deleted, then one failed`, failed)
    else notifyOk(`${ok} key${ok === 1 ? '' : 's'} deleted`, 'A copy of each is kept for a day; Change many → Undo copies puts them back.')
    if (selected && picked.has(selected.name)) { setSelected(null); setValue(null) }
    void scan('0', false)
  }

  // The command line.
  const [cmd, setCmd] = useState('')
  const [lines, setLines] = useState<Line[]>([])
  const [running, setRunning] = useState<number | null>(null)
  const [hist, setHist] = useState<string[]>([])
  const [histAt, setHistAt] = useState(-1)
  const [confirming, setConfirming] = useState<{ cmd: string; why: string } | null>(null)
  const outRef = useRef<HTMLDivElement | null>(null)

  const runCmd = useCallback(async (text: string, confirm?: string): Promise<boolean> => {
    const c = text.trim()
    if (!c) return false
    const a = s.ask({ op: 'run', command: c, ...(confirm ? { confirm } : {}) })
    const id = s.lastId()
    setRunning(id)
    const ans = await a
    setRunning(null)
    if (ans.needsConfirm) {
      setConfirming({ cmd: c, why: ans.error ?? '' })
      return false
    }
    const out = ans.type === 'result' ? formatRedis(ans.value) : `(refused) ${ans.error ?? 'failed'}`
    const bad = ans.type !== 'result' || ans.value?.t === 'e'
    setLines((l) => [...l, { id, cmd: c, out, error: bad, ms: ans.ms }].slice(-200))
    requestAnimationFrame(() => { const el = outRef.current; if (el) el.scrollTop = el.scrollHeight })
    return !bad
  }, [s])
  const [making, setMaking] = useState(false)
  const keyExists = useCallback(async (k: string) => {
    const a = await s.ask({ op: 'run', command: `EXISTS ${redisArg(k)}` })
    return a.type === 'result' && a.value?.t === 'i' && (a.value.i ?? 0) > 0
  }, [s])

  const submit = () => {
    const c = cmd.trim()
    if (!c || running !== null) return
    setHist((h) => [c, ...h.filter((x) => x !== c)].slice(0, 50))
    setHistAt(-1)
    setCmd('')
    void runCmd(c)
  }
  // Autocomplete: commands, subcommands, and the key names the browser on
  // the left has already listed. Nothing extra is fetched for it.
  const cmdRef = useRef<HTMLInputElement | null>(null)
  const keyNames = useMemo(() => keys.map((k) => k.name), [keys])
  const completeHere = useCallback((t: string, c: number, explicit: boolean) =>
    completeRedis(t, c, keyNames, explicit), [keyNames])
  const completion = useCompletion({ ref: cmdRef, value: cmd, setValue: setCmd, complete: completeHere })

  const onKey = (e: React.KeyboardEvent<HTMLInputElement>) => {
    // An open list takes Enter and the arrows; history needs it closed.
    if (completion.onKeyDown(e)) return
    if (e.key === 'Enter') { e.preventDefault(); submit() }
    if (e.key === 'ArrowUp' && hist.length) {
      e.preventDefault()
      const i = Math.min(histAt + 1, hist.length - 1)
      setHistAt(i); setCmd(hist[i]!)
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      const i = histAt - 1
      setHistAt(Math.max(i, -1)); setCmd(i >= 0 ? hist[i]! : '')
    }
  }

  const canEdit = can('edit')
  const keyRow = (k: RedisKey, label?: string) => (
    <Group key={(k.q ? 'q:' : '') + k.name} gap={4} wrap="nowrap" px={2}
      style={{ borderRadius: 6, background: selected?.name === k.name ? 'var(--color-brand-soft, var(--mantine-color-azure-light))' : undefined }}>
      {canEdit && !k.q && (
        <Checkbox size="xs" aria-label={`Pick ${k.name}`} checked={picked.has(k.name)}
          onChange={(e) => { const on = e.currentTarget.checked; setPicked((p) => { const n = new Set(p); if (on) n.add(k.name); else n.delete(k.name); return n }) }} />
      )}
      <UnstyledButton onClick={() => void open(k)} px={4} py={4} style={{ flex: 1, minWidth: 0 }}>
        <Group gap={6} wrap="nowrap">
          <Badge size="xs" {...typeBadge} w={52}>{k.type}</Badge>
          <Text size={FS.meta} ff="monospace" truncate style={{ flex: 1 }} title={k.name}>{label ?? k.name}</Text>
          {k.ttl >= 0 && <Text size={FS.micro} c="dimmed">{ttlText(k.ttl)}</Text>}
        </Group>
      </UnstyledButton>
    </Group>
  )
  const crumbs = prefix ? prefix.split(':').filter(Boolean) : []

  const browser = (
    <Stack gap={SP.cozy} p="xs" h="100%">
      <Group gap={6} wrap="nowrap">
        <TextInput size="xs" value={pattern} onChange={(e) => setPattern(e.currentTarget.value)} style={{ flex: 1 }}
          leftSection={<IconSearch size={12} />} placeholder="user:*" aria-label="Key pattern"
          onKeyDown={(e) => { if (e.key === 'Enter') void scan('0', false) }} />
        <ActionIcon variant="default" onClick={() => void scan('0', false)} aria-label="Find keys" loading={scanning}>
          <IconRefresh size={14} />
        </ActionIcon>
      </Group>
      <Group gap={6} wrap="nowrap">
        <Select size="xs" placeholder="Every type" clearable value={type} onChange={setType} aria-label="Key type" style={{ flex: 1 }}
          data={['string', 'hash', 'list', 'set', 'zset', 'stream']} />
        <SegmentedControl size="xs" value={view} onChange={(v) => { setView(v as 'list' | 'tree'); setPrefix('') }} aria-label="Key view"
          data={[{ value: 'list', label: <IconList size={12} aria-label="List" /> }, { value: 'tree', label: <IconSitemap size={12} aria-label="Tree" /> }]} />
        {s.status === 'ready' && level !== 'read' && (
          <Button size="xs" variant="default" leftSection={<IconPlus size={12} />} onClick={() => setMaking(true)}>Key</Button>
        )}
      </Group>
      <Text size={FS.micro} c="dimmed">
        {total !== undefined ? `${total.toLocaleString()} keys in db ${database.dbname}` : 'Keys'} · found with SCAN, so Redis never stops for it
      </Text>
      {(picked.size > 0 || can('bulk')) && (
        <Group gap={6} wrap="nowrap">
          {picked.size > 0 && (
            <>
              <Text size={FS.micro}>{picked.size} picked</Text>
              <Button size="compact-xs" color="rose" variant="light" loading={dropping} onClick={() => void dropPicked()}>Delete</Button>
              <Button size="compact-xs" variant="subtle" onClick={() => setPicked(new Set())}>Clear</Button>
            </>
          )}
          {can('bulk') && (
            <Tooltip label="Count the keys a pattern matches, then delete or expire them">
              <Button size="compact-xs" variant="default" ml="auto" leftSection={<IconStack2 size={12} />}
                onClick={() => setBulk(view === 'tree' && prefix ? `${prefix}*` : pattern)}>Change many</Button>
            </Tooltip>
          )}
        </Group>
      )}
      {scanErr && <Text size={FS.micro} c="rose">{scanErr}</Text>}
      {view === 'tree' && (
        <Group gap={4} wrap="wrap">
          <Anchor size={FS.micro} onClick={() => setPrefix('')}>all</Anchor>
          {crumbs.map((c, i) => (
            <Text key={i} size={FS.micro} span>
              {' / '}<Anchor size={FS.micro} onClick={() => setPrefix(crumbs.slice(0, i + 1).join(':') + ':')}>{c}</Anchor>
            </Text>
          ))}
        </Group>
      )}
      <ScrollArea style={{ flex: 1 }} type="auto">
        <Stack gap={0}>
          {view === 'list' ? keys.map((k) => keyRow(k)) : treeLevel(keys, prefix).map((n) => n.kind === 'folder' ? (
            <UnstyledButton key={'f:' + n.path} onClick={() => setPrefix(n.path)} px={6} py={4} style={{ borderRadius: 6 }}>
              <Group gap={6} wrap="nowrap">
                <IconFolder size={14} color="var(--mantine-color-dimmed)" />
                <Text size={FS.meta} ff="monospace" truncate style={{ flex: 1 }}>{n.label}:</Text>
                <Text size={FS.micro} c="dimmed">{n.count.toLocaleString()}</Text>
              </Group>
            </UnstyledButton>
          ) : keyRow(n.key!, n.label))}
          {keys.length === 0 && !scanning && <Text size={FS.meta} c="dimmed" p={6}>No keys match.</Text>}
        </Stack>
        {cursor !== '0' && (
          <Button size="compact-xs" variant="subtle" mt={6} onClick={() => void scan(cursor, true)} loading={scanning}>
            More
          </Button>
        )}
        {view === 'tree' && cursor !== '0' && <Text size={FS.micro} c="dimmed">Folders count the keys listed so far.</Text>}
      </ScrollArea>
    </Stack>
  )

  const keysPane = (
    <Box style={{ display: 'flex', flex: 1, minHeight: 0 }}>
      {narrow ? (
        <Drawer opened={keysOpen} onClose={keysDrawer.close} size="85%" padding="xs" title="Keys">{browser}</Drawer>
      ) : (
        <Box w={300} style={{ flexShrink: 0, borderRight: '1px solid var(--color-line)', overflow: 'hidden' }}>{browser}</Box>
      )}
      <Box style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
        <Box style={{ flex: '1 1 50%', minHeight: narrow ? 200 : 0, overflow: 'auto', borderBottom: '1px solid var(--color-line)' }} p="md">
          {selected && canEdit ? (
            <RedisKeyEditor selected={selected} value={value} change={change} ask={can('stream_groups') ? s.ask : undefined} onChanged={afterEdit} onReload={() => void open(selected)} />
          ) : (
            <ValueView selected={selected} value={value} onReload={selected ? () => void open(selected) : undefined} ask={can('stream_groups') ? s.ask : undefined} />
          )}
        </Box>

        <Box style={{ flex: '1 1 50%', minHeight: narrow ? 260 : 0, display: 'flex', flexDirection: 'column', background: 'var(--color-surface-sunken, #0f1115)' }}>
          <Box ref={outRef} style={{ flex: 1, overflow: 'auto', padding: 12, fontFamily: 'var(--font-mono)', fontSize: 12.5, lineHeight: '19px', color: '#d6dae1' }}>
            {lines.length === 0 && (
              <div style={{ color: '#8b93a1' }}>
                Commands run as your own Redis user at {level || '…'}. Every one is recorded before it runs.
                Try <span style={{ color: '#d6dae1' }}>GET user:1</span> or <span style={{ color: '#d6dae1' }}>TTL user:1</span>.
              </div>
            )}
            {lines.map((l) => (
              <div key={l.id} style={{ marginBottom: 6 }}>
                <div><span style={{ color: '#6aa9ff' }}>{database.hostname.split('.')[0]}[{database.dbname}]&gt;</span> {l.cmd}</div>
                <pre style={{ margin: 0, whiteSpace: 'pre-wrap', wordBreak: 'break-all', color: l.error ? '#ff8a8a' : undefined }}>{l.out}</pre>
              </div>
            ))}
          </Box>
          <Group gap={6} p={8} wrap="nowrap" style={{ borderTop: '1px solid #262a33' }}>
            <TextInput ref={cmdRef} {...completion.editorProps} value={cmd} onChange={(e) => { completion.onTyped(); setCmd(e.currentTarget.value) }} onKeyDown={onKey} style={{ flex: 1 }}
              placeholder="GET user:1   (Enter runs, ↑ for history, Ctrl+Space suggests)" aria-label="Redis command" spellCheck={false}
              autoCapitalize="off" autoCorrect="off" disabled={s.status !== 'ready'}
              styles={{ input: { fontFamily: 'var(--font-mono)', background: '#171a21', color: '#e7eaf0', borderColor: '#2b303b' } }} />
            {running !== null ? (
              <Button size="xs" variant="default" leftSection={<IconPlayerStop size={14} />} onClick={() => s.cancel(running)}>Cancel</Button>
            ) : (
              <Button size="xs" onClick={submit} disabled={s.status !== 'ready' || !cmd.trim()}>Run</Button>
            )}
            {completion.popup}
          </Group>
        </Box>
      </Box>
    </Box>
  )

  return (
    <Box ref={frame} style={{ display: 'flex', flexDirection: 'column', height: frameHeight, minHeight: 480 }}>
      <DatabaseHeader database={database} narrow={narrow} level={level} status={s.status} where={database.hostname}
        detail={[s.ready?.version ? `${s.ready.server === 'valkey' ? 'Valkey' : 'Redis'} ${s.ready.version}` : '', `db ${database.dbname}`, s.ready?.user ? `as ${s.ready.user}` : ''].filter(Boolean).join(' · ')}
        canAsk={Boolean(access.approvable && onAskForAccess)} askLabel={`Ask for ${access.approvable}`} onAskForAccess={onAskForAccess}
        left={narrow && tab === 'keys' ? <ActionIcon variant="subtle" onClick={keysDrawer.open} aria-label="Open the key browser"><IconMenu2 size={18} /></ActionIcon> : undefined} />
      {narrow && railItems.length > 1 && <RailPicker items={railItems} active={tab} level={level} onPick={(k) => setTab(k as Tab)} />}
      <Box style={{ display: 'flex', flex: 1, minHeight: 0 }}>
      {!narrow && railItems.length > 1 && (
        <DatabaseRail items={railItems} active={tab} level={level} open={railOpen} onPick={(k) => setTab(k as Tab)} onToggle={toggleRail} />
      )}
      <Box style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
      <FatalBanner fatal={s.fatal} />
      {tab === 'keys' ? keysPane : (
        <Box style={{ flex: 1, minHeight: 0, overflow: 'auto' }}>
          <Suspense fallback={<Loader size="sm" m="md" />}>
            {tab === 'overview' && <RedisOverview s={s} canSave={can('save')} change={change} go={setTab} />}
            {tab === 'partitions' && <RedisPartitions server={s.ready?.server} />}
            {tab === 'maintenance' && <MaintenancePanel database={database} level={level || undefined} narrow={narrow} />}
            {tab === 'config' && <RedisConfig s={s} canSet={can('config_set')} change={change} />}
            {tab === 'users' && <RedisUsers s={s} database={database} canManage={can('acl_setuser')} canCheck={can('acl_dryrun')} change={change} />}
            {tab === 'network' && <RedisNetwork s={s} canChange={can('network_set')} change={change} assetId={database.assetId} />}
          </Suspense>
        </Box>
      )}
      </Box>
      </Box>
      {making && (
        <Suspense fallback={null}>
          <NewKey opened onClose={() => { setMaking(false); void scan('0', false) }} exists={keyExists} onRun={(l) => runCmd(l)} />
        </Suspense>
      )}
      <ConfirmByName opened={confirming !== null} hostname={database.hostname}
        what={confirming ? `${confirming.cmd} on ${database.hostname}.` : ''}
        onCancel={() => {
          if (confirming) setLines((l) => [...l, { id: Date.now(), cmd: confirming.cmd, out: '(not run) you cancelled the confirm', error: true }])
          setConfirming(null)
        }}
        onConfirm={(typed) => { const c = confirming; setConfirming(null); if (c) void runCmd(c.cmd, typed) }} />
      {bulk !== null && (
        <Suspense fallback={null}>
          <RedisBulk opened onClose={() => setBulk(null)} s={s} change={change} initialPattern={bulk} onDone={() => void scan('0', false)} />
        </Suspense>
      )}
      {approvalDialog}
    </Box>
  )
}

function ValueView({ selected, value, onReload, ask }: {
  selected: RedisKey | null; value: StoreAnswer | null; onReload?: () => void; ask?: (req: StoreRequest) => Promise<StoreAnswer>
}) {
  if (!selected) {
    return <Text size={FS.meta} c="dimmed">Pick a key on the left to see its value. Reading a value is recorded, like a command.</Text>
  }
  if (!value) return <Loader size="sm" />
  const head = (
    <Group gap="xs" mb="sm" wrap="wrap">
      <Text fw={650} ff="monospace" size={FS.body} style={{ wordBreak: 'break-all' }}>{selected.name}</Text>
      {value.keyType && <Badge size="sm" {...typeBadge}>{value.keyType}</Badge>}
      <Text size={FS.micro} c="dimmed">
        {value.ttl !== undefined && value.ttl >= 0 ? `expires in ${ttlText(value.ttl)}` : 'no expiry'}
        {value.total !== undefined && value.keyType !== 'string' ? ` · ${value.total.toLocaleString()} items` : ''}
        {value.truncated ? ' · showing the first ones' : ''}
        {value.ms !== undefined ? ` · ${value.ms} ms` : ''}
      </Text>
      {onReload && <Button size="compact-xs" variant="subtle" onClick={onReload}>Reload</Button>}
    </Group>
  )
  if (value.type !== 'result') return <>{head}<Text size={FS.meta} c="rose">{value.error}</Text></>
  if (value.error) return <>{head}<Text size={FS.meta} c="dimmed">{value.error}</Text></>
  const v = value.value
  const items = v?.a ?? []
  const pairs = (vs: RedisValue[]) => {
    const out: [RedisValue, RedisValue][] = []
    for (let i = 0; i + 1 < vs.length; i += 2) out.push([vs[i]!, vs[i + 1]!])
    return out
  }
  const mono = { fontFamily: 'var(--font-mono)', fontSize: 12.5, whiteSpace: 'pre-wrap' as const, wordBreak: 'break-all' as const }
  switch (value.keyType) {
    case 'string':
      return <>{head}<Box p="sm" style={{ ...mono, border: '1px solid var(--color-line)', borderRadius: 8 }}>{plain(v)}{v?.cut ? ' …(cut)' : ''}</Box></>
    case 'hash':
    case 'zset':
      return (
        <>{head}
          <Table withTableBorder verticalSpacing={4} fz="xs">
            <Table.Thead><Table.Tr><Table.Th>{value.keyType === 'hash' ? 'Field' : 'Member'}</Table.Th><Table.Th>{value.keyType === 'hash' ? 'Value' : 'Score'}</Table.Th></Table.Tr></Table.Thead>
            <Table.Tbody>
              {pairs(items).map(([a, b], i) => (
                <Table.Tr key={i}><Table.Td style={mono}>{plain(a)}</Table.Td><Table.Td style={mono}>{plain(b)}</Table.Td></Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </>
      )
    case 'list':
    case 'set':
      return (
        <>{head}
          <Table withTableBorder verticalSpacing={4} fz="xs">
            <Table.Tbody>
              {items.map((e, i) => (
                <Table.Tr key={i}>
                  {value.keyType === 'list' && <Table.Td w={60} c="dimmed">{i}</Table.Td>}
                  <Table.Td style={mono}>{plain(e)}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </>
      )
    case 'stream':
      return (
        <>{head}
          <Box style={mono}>{formatRedis(v)}</Box>
          {ask && selected && (
            <Box mt="md">
              <Text fw={600} size={FS.body} mb="xs">Consumer groups</Text>
              <RedisStreamGroups streamKey={selected.name} keyQ={selected.q} ask={ask} version={value} />
            </Box>
          )}
        </>
      )
    default:
      return <>{head}<Box style={mono}>{formatRedis(v)}</Box></>
  }
}
