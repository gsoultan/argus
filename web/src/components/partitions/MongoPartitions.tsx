import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Checkbox, Code, CopyButton, Group, Loader, Modal, NumberInput, Paper, ScrollArea, Select, SimpleGrid,
  Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import { IconCheck, IconCopy, IconInfoCircle, IconPlus, IconRefresh } from '@tabler/icons-react'
import { FS, SP } from '~/theme'
import { PanelFrame } from '~/components/DatabaseAdmin'
import type { StoreSession } from '~/components/useStoreSession'
import { Evidence } from '~/components/partitions/PartitionForms'
import { count } from '~/lib/pgPerformance'
import type { PtNote } from '~/lib/partitions/model'
import {
  asDoc, copyToSeries, fieldKind, mcoll, mongoAdvice, outMakesSeries, plainOf, seriesOf, shardLine, shardedOf, topologyOf,
  type MongoDoc, type MongoSeries, type MongoSharded, type MongoTopology, type SeriesSpec,
} from '~/lib/partitions/mongo'

/*
MongoDB's Partitions page. MongoDB has no table partitions, and the page
says so first; then it shows the two things that do the same work. Time
series collections are listed, made, and filled from an existing collection
as the person's own user, every command recorded like a typed one. Sharding
is a cluster change on the admin database, which this session cannot reach,
so the page writes the command for a cluster admin and never runs it.
*/

interface Read {
  topology: MongoTopology
  series: MongoSeries[]
  plain: string[]
  sharded: MongoSharded[]
  error?: string
}

const docsOf = (data: unknown): unknown[] => Array.isArray(data) ? data : []

function days(s?: number): string {
  if (s === undefined) return 'for ever'
  const d = s / 86400
  return d >= 1 && Number.isInteger(d) ? `${d} ${d === 1 ? 'day' : 'days'}` : `${count(s)} s`
}

const TOPOLOGY: Record<MongoTopology, string> = {
  sharded: 'This session reaches a sharded cluster through mongos.',
  'replica-set': 'This is a replica set, not a sharded cluster: every member holds every document. Sharding starts with turning it into one.',
  standalone: 'This is a single server, not a sharded cluster. Sharding needs one.',
}

export function MongoPartitions({ s, db, level, opened, onClose, narrow, collections, onMade }: {
  s: StoreSession
  db: string
  level: string
  opened: boolean
  onClose: () => void
  narrow: boolean
  collections: { name: string; count?: number }[]
  /** Called after a collection was made, so the list beside refreshes. */
  onMade: () => void
}) {
  const [read, setRead] = useState<Read | null>(null)
  const [busy, setBusy] = useState(false)
  const [advice, setAdvice] = useState<PtNote[] | null>(null)
  const [samples, setSamples] = useState<Record<string, MongoDoc | null>>({})
  const [dialog, setDialog] = useState<null | { kind: 'copy'; from?: string; spec?: Partial<SeriesSpec> } | { kind: 'shard'; coll?: string }>(null)
  const canChange = level !== 'read' && level !== ''
  const version = s.ready?.version

  const run = useCallback(async (command: string) => s.ask({ op: 'run', command }), [s])

  const load = useCallback(async () => {
    setBusy(true)
    setAdvice(null)
    try {
      const hello = await run('db.runCommand({ hello: 1 })')
      const topology = topologyOf(hello.type === 'result' ? asDoc(docsOf(hello.data)[0]) : null)
      const infos = await run('db.getCollectionInfos()')
      if (infos.type !== 'result') { setRead({ topology, series: [], plain: [], sharded: [], error: infos.error ?? 'MongoDB did not list the collections' }); return }
      const list = docsOf(infos.data)
      const plain = plainOf(list)
      const sharded: MongoSharded[] = []
      if (topology === 'sharded') {
        for (const name of plain.slice(0, 50)) {
          const st = await run(`db.runCommand({ collStats: ${JSON.stringify(name)}, scale: 1 })`)
          if (st.type === 'result') sharded.push(shardedOf(name, asDoc(docsOf(st.data)[0])))
        }
      }
      setRead({ topology, series: seriesOf(list), plain, sharded: sharded.filter((x) => x.sharded) })
    } finally {
      setBusy(false)
    }
  }, [run])

  useEffect(() => { if (opened && s.status === 'ready') void load() }, [opened, s.status, load])

  // The suggestions: the ten biggest plain collections, each sized, sampled and its indexes read.
  useEffect(() => {
    if (!read || read.error) return
    let live = true
    const big = collections.filter((c) => read.plain.includes(c.name)).sort((a, b) => (b.count ?? 0) - (a.count ?? 0)).slice(0, 10)
    void (async () => {
      const cs = []
      const got: Record<string, MongoDoc | null> = {}
      for (const c of big) {
        const st = await run(`${mcoll(c.name)}.aggregate([{ $collStats: { storageStats: {} } }])`)
        const per = st.type === 'result' ? docsOf(st.data).map(asDoc) : []
        const sizes = per.map((d) => asDoc(d?.storageStats)).filter((x): x is MongoDoc => !!x)
        const size = sizes.length ? sizes.reduce((n, x) => n + Number(x.size ?? 0) + Number(x.totalIndexSize ?? 0), 0) : undefined
        const docs = sizes.length ? sizes.reduce((n, x) => n + Number(x.count ?? 0), 0) : c.count
        const one = await run(`${mcoll(c.name)}.findOne()`)
        const sample = one.type === 'result' ? asDoc(docsOf(one.data)[0]) : null
        const ix = await run(`${mcoll(c.name)}.getIndexes()`)
        const indexed = ix.type === 'result' ? docsOf(ix.data).map((d) => Object.keys(asDoc(asDoc(d)?.key) ?? {})[0] ?? '') : []
        got[c.name] = sample
        cs.push({ name: c.name, ...(docs !== undefined ? { count: docs } : {}), ...(size !== undefined ? { bytes: size } : {}), sample, indexed })
      }
      if (!live) return
      setSamples(got)
      setAdvice(mongoAdvice(cs))
    })()
    return () => { live = false }
  }, [read, collections, run])

  const [making, setMaking] = useState(false)
  return (
    <Modal opened={opened} onClose={onClose} size="90%" fullScreen={narrow} withCloseButton={false} padding={0}>
      <Box style={{ display: 'flex', flexDirection: 'column', height: narrow ? '100dvh' : '85dvh' }}>
        <PanelFrame title="Partitions" narrow={narrow} onBack={onClose}
          blurb="Time series collections and sharding, the two ways MongoDB splits a collection. Commands run as your MongoDB user and are recorded."
          right={<Tooltip label="Read again"><ActionIcon variant="subtle" onClick={() => void load()} loading={busy} aria-label="Read again"><IconRefresh size={16} /></ActionIcon></Tooltip>}>
        <ScrollArea style={{ flex: 1 }}>
          <Stack gap="md" p="md">
            <Alert variant="light" color="sky" icon={<IconInfoCircle size={18} />} title="MongoDB has no table partitions">
              <Text size={FS.meta}>
                It splits a collection two ways. A <b>time series collection</b> stores documents in buckets by time, and drops old buckets whole once
                they pass the keep time, which is what dropping an old partition does. <b>Sharding</b> spreads a collection over several servers by a
                shard key; it is a cluster change that a cluster admin makes on mongos, so Argus writes that command out for you to hand over.
              </Text>
            </Alert>
            {!read && busy && <Group gap="xs"><Loader size="xs" /><Text size={FS.meta} c="dimmed">Reading the collections…</Text></Group>}
            {read?.error && <Alert color="rose" variant="light" title="MongoDB refused this">{read.error}</Alert>}
            {read && !read.error && (
              <>
                <Text size={FS.meta}>{TOPOLOGY[read.topology]}</Text>
                <Section title="Time series collections" count={read.series.length}
                  right={canChange && (
                    <Group gap={6}>
                      <Button size="compact-xs" variant="default" leftSection={<IconPlus size={12} />} onClick={() => setMaking(true)}>New time series</Button>
                      <Button size="compact-xs" variant="default" disabled={!read.plain.length || !outMakesSeries(version)} onClick={() => setDialog({ kind: 'copy' })}
                        title={outMakesSeries(version) ? undefined : `Copying into a time series needs MongoDB 7.0.3 or later${version ? `; this is ${version}` : ''}.`}>
                        Copy a collection into one…
                      </Button>
                    </Group>
                  )}>
                  {read.series.length ? <SeriesTable rows={read.series} narrow={narrow} /> : <Text size={FS.meta} c="dimmed">None in this database.</Text>}
                </Section>
                <Section title="Suggested" count={advice?.length}>
                  {advice === null ? <Group gap="xs"><Loader size="xs" /><Text size={FS.meta} c="dimmed">Sizing the biggest collections…</Text></Group>
                    : advice.length === 0 ? <Text size={FS.meta} c="dimmed">No collection here is big enough, with a time in its documents, for a time series to pay.</Text>
                      : advice.map((n) => (
                        <Paper key={n.id} withBorder radius="md" p="sm" style={{ borderLeft: '3px solid var(--mantine-color-sky-6)' }}>
                          <Group gap="sm" align="flex-start" wrap="wrap">
                            <Box style={{ flex: 1, minWidth: 220 }}>
                              <Group gap={6}><Text size={FS.body} fw={600}>{n.title}</Text><Badge size="xs" variant="light" color="sky">suggested</Badge></Group>
                              <Text size={FS.meta} c="dimmed" mt={2}>{n.why}</Text>
                              {n.evidence && <Evidence lines={n.evidence} />}
                            </Box>
                            {canChange && outMakesSeries(version) && (
                              <Button size="compact-xs" onClick={() => setDialog({ kind: 'copy', from: n.table, spec: { timeField: n.spec?.column ?? '', keepDays: '' } })}>Copy it into one…</Button>
                            )}
                          </Group>
                        </Paper>
                      ))}
                </Section>
                <Section title="Sharding" count={read.topology === 'sharded' ? read.sharded.length : undefined}
                  right={<Button size="compact-xs" variant="default" onClick={() => setDialog({ kind: 'shard' })} disabled={!read.plain.length}>Write the command…</Button>}>
                  {read.topology !== 'sharded'
                    ? <Text size={FS.meta} c="dimmed">Nothing here is sharded: {TOPOLOGY[read.topology].charAt(0).toLowerCase() + TOPOLOGY[read.topology].slice(1)}</Text>
                    : read.sharded.length
                      ? <ShardTable rows={read.sharded} />
                      : <Text size={FS.meta} c="dimmed">No collection in this database is sharded yet.</Text>}
                </Section>
                {!canChange && <Text size={FS.micro} c="dimmed">Your level here is {level ? level.toUpperCase() : 'not known yet'}: you can see everything here. Making collections needs Write or above.</Text>}
              </>
            )}
          </Stack>
        </ScrollArea>
        </PanelFrame>
      </Box>
      {dialog?.kind === 'copy' && read && (
        <CopyForm db={db} plain={read.plain} taken={[...read.plain, ...read.series.map((x) => x.name)]} from={dialog.from} spec={dialog.spec}
          samples={samples} run={run} onClose={() => setDialog(null)} onDone={() => { setDialog(null); onMade(); void load() }} />
      )}
      {dialog?.kind === 'shard' && read && (
        <ShardForm db={db} plain={read.plain} samples={samples} topology={read.topology} onClose={() => setDialog(null)} />
      )}
      {making && <MakeSeries run={run} onClose={() => setMaking(false)} onDone={() => { setMaking(false); onMade(); void load() }} />}
    </Modal>
  )
}

function Section({ title, count: n, right, children }: { title: string; count?: number; right?: React.ReactNode; children: React.ReactNode }) {
  return (
    <Stack gap={SP.cozy}>
      <Group justify="space-between" wrap="wrap" gap="xs">
        <Group gap={6}><Text fw={600} size={FS.body}>{title}</Text>{n !== undefined && <Badge size="xs" variant="light" color="gray">{n}</Badge>}</Group>
        {right}
      </Group>
      {children}
    </Stack>
  )
}

function SeriesTable({ rows, narrow }: { rows: MongoSeries[]; narrow: boolean }) {
  return (
    <Table.ScrollContainer minWidth={narrow ? 0 : 560}>
      <Table fz={FS.meta} verticalSpacing={4}>
        <Table.Thead><Table.Tr><Table.Th>Collection</Table.Th><Table.Th>Time field</Table.Th><Table.Th>Meta field</Table.Th><Table.Th>Buckets</Table.Th><Table.Th>Kept</Table.Th></Table.Tr></Table.Thead>
        <Table.Tbody>
          {rows.map((r) => (
            <Table.Tr key={r.name}>
              <Table.Td ff="monospace">{r.name}</Table.Td>
              <Table.Td ff="monospace">{r.timeField}</Table.Td>
              <Table.Td ff="monospace">{r.metaField ?? '—'}</Table.Td>
              <Table.Td>{r.granularity ?? (r.bucketSpanS ? `${count(r.bucketSpanS)} s` : 'seconds')}</Table.Td>
              <Table.Td>{days(r.expireS)}</Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Table.ScrollContainer>
  )
}

function ShardTable({ rows }: { rows: MongoSharded[] }) {
  return (
    <Table fz={FS.meta} verticalSpacing={4}>
      <Table.Thead><Table.Tr><Table.Th>Collection</Table.Th><Table.Th>Shards</Table.Th><Table.Th>Chunks</Table.Th></Table.Tr></Table.Thead>
      <Table.Tbody>
        {rows.map((r) => (
          <Table.Tr key={r.name}><Table.Td ff="monospace">{r.name}</Table.Td><Table.Td>{r.shards.join(', ') || '—'}</Table.Td><Table.Td>{r.chunks !== undefined ? count(r.chunks) : '—'}</Table.Td></Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  )
}

/** Runs each command in turn; the first refusal stops it and is the answer. */
async function runAll(run: (c: string) => Promise<{ type: string; error?: string; needsConfirm?: boolean }>, steps: string[]): Promise<string | null> {
  for (let k = 0; k < steps.length; k++) {
    const a = await run(steps[k]!)
    const at = steps.length > 1 ? `step ${k + 1}: ` : ''
    if (a.needsConfirm) return `${at}MongoDB wants this confirmed by name; run it from the command line.`
    if (a.type !== 'result') return `${at}${a.error ?? 'MongoDB refused it'}`
  }
  return null
}

function datesIn(d: MongoDoc | null | undefined): string[] {
  return d ? Object.entries(d).filter(([, v]) => fieldKind(v) === 'date').map(([k]) => k) : []
}
function fieldsIn(d: MongoDoc | null | undefined): string[] {
  return d ? Object.entries(d).filter(([k, v]) => k !== '_id' && ['string', 'object', 'oid', 'number', 'numberInt', 'numberLong'].includes(fieldKind(v))).map(([k]) => k) : []
}

function SeriesFields({ v, set, dates, metas }: { v: SeriesSpec; set: (p: Partial<SeriesSpec>) => void; dates: string[]; metas: string[] }) {
  return (
    <SimpleGrid cols={{ base: 1, sm: 2 }}>
      {dates.length ? (
        <Select label="Time field" value={v.timeField || null} onChange={(x) => set({ timeField: x ?? '' })} data={dates} searchable
          description="A date in every document." />
      ) : (
        <TextInput label="Time field" value={v.timeField} onChange={(e) => set({ timeField: e.currentTarget.value })} description="A date in every document." />
      )}
      <Select label="Meta field" value={v.metaField || null} onChange={(x) => set({ metaField: x ?? '' })} data={metas} clearable searchable
        placeholder="Optional" description="What a document is about: a sensor, a customer." />
      <Select label="Granularity" value={v.granularity || null} onChange={(x) => set({ granularity: x ?? '' })} clearable
        placeholder="seconds (default)" data={['seconds', 'minutes', 'hours']} description="How far apart a source’s documents usually are." />
      <NumberInput label="Keep for (days)" value={v.keepDays} onChange={(x) => set({ keepDays: x })} min={1} placeholder="For ever"
        description="Older buckets drop on their own." />
    </SimpleGrid>
  )
}

function Commands({ steps }: { steps: string[] }) {
  return <Code block style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{steps.join('\n')}</Code>
}

function CopyForm({ db, plain, taken, from: first, spec, samples, run, onClose, onDone }: {
  db: string; plain: string[]; taken: string[]; from?: string; spec?: Partial<SeriesSpec>; samples: Record<string, MongoDoc | null>
  run: (c: string) => Promise<{ type: string; data?: unknown; error?: string; needsConfirm?: boolean }>; onClose: () => void; onDone: () => void
}) {
  const [from, setFrom] = useState(first ?? plain[0] ?? '')
  const [sample, setSample] = useState<MongoDoc | null | undefined>(samples[from])
  const [v, setV] = useState<SeriesSpec>({ name: `${from}_series`, timeField: '', metaField: '', granularity: '', keepDays: '', ...spec })
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  useEffect(() => {
    if (samples[from] !== undefined) { setSample(samples[from]); return }
    let live = true
    void run(`${mcoll(from)}.findOne()`).then((a) => { if (live) setSample(a.type === 'result' ? asDoc(docsOf(a.data)[0]) : null) })
    return () => { live = false }
  }, [from, samples, run])
  const dates = useMemo(() => datesIn(sample), [sample])
  useEffect(() => { if (!v.timeField && dates[0]) setV((x) => ({ ...x, timeField: dates[0]! })) }, [dates, v.timeField])
  const { steps, problem } = copyToSeries(db, from, v, taken)
  const go = async () => {
    setBusy(true); setErr(null)
    const e = await runAll(run, steps)
    setBusy(false)
    if (e) setErr(e); else onDone()
  }
  return (
    <Modal opened onClose={onClose} title="Copy a collection into a time series" centered size="lg">
      <Stack gap="sm">
        <SimpleGrid cols={{ base: 1, sm: 2 }}>
          <Select label="From" value={from} onChange={(x) => { if (x) { setFrom(x); setV((o) => ({ ...o, name: `${x}_series`, timeField: '' })) } }} data={plain} searchable />
          <TextInput label="New collection" value={v.name} onChange={(e) => setV({ ...v, name: e.currentTarget.value })} styles={{ input: { fontFamily: 'var(--font-mono)' } }} />
        </SimpleGrid>
        <SeriesFields v={v} set={(p) => setV({ ...v, ...p })} dates={dates} metas={fieldsIn(sample)} />
        {problem ? <Text size={FS.meta} c="rose">{problem}</Text> : <Commands steps={steps} />}
        <Evidence lines={[
          `Every document of ${from} needs a date in ${v.timeField || 'the time field'}; one without it stops the copy, and nothing is written.`,
          `${from} is read whole, and stays as it is. Its indexes are not copied: add the ones queries need, then point the application at the new collection and drop the old one when you are sure.`,
          'A time series collection takes inserts and deletes well; changing a document after it is written is limited.',
        ]} />
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Text size={FS.micro} c="dimmed">Runs as your MongoDB user, recorded like a typed command.</Text>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button disabled={!!problem} loading={busy} onClick={() => void go()}>Copy</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function MakeSeries({ run, onClose, onDone }: { run: (c: string) => Promise<{ type: string; error?: string; needsConfirm?: boolean }>; onClose: () => void; onDone: () => void }) {
  const [v, setV] = useState<SeriesSpec>({ name: '', timeField: 'ts', metaField: '', granularity: '', keepDays: '' })
  const [meta, setMeta] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)
  const spec = { ...v, metaField: meta }
  // copyToSeries' checks, then createCollection instead of $out.
  const name = spec.name.trim()
  const problem = !name ? '' : name.startsWith('system.') || name.includes('$') || name.length > 120 ? 'Not system., no $, at most 120 characters.'
    : !spec.timeField.trim() ? 'Name the time field.' : meta && meta === spec.timeField ? 'The meta field cannot be the time field.' : ''
  const ts = [`timeField: ${JSON.stringify(spec.timeField.trim())}`, ...(meta.trim() ? [`metaField: ${JSON.stringify(meta.trim())}`] : []), ...(spec.granularity ? [`granularity: ${JSON.stringify(spec.granularity)}`] : [])]
  const line = name && !problem ? `db.createCollection(${JSON.stringify(name)}, { timeseries: { ${ts.join(', ')} }${Number(spec.keepDays) > 0 ? `, expireAfterSeconds: ${Math.round(Number(spec.keepDays) * 86400)}` : ''} })` : ''
  const go = async () => { setBusy(true); setErr(null); const e = await runAll(run, [line]); setBusy(false); if (e) setErr(e); else onDone() }
  return (
    <Modal opened onClose={onClose} title="New time series collection" centered size="lg">
      <Stack gap="sm">
        <TextInput label="Name" value={v.name} onChange={(e) => setV({ ...v, name: e.currentTarget.value })} data-autofocus styles={{ input: { fontFamily: 'var(--font-mono)' } }} error={problem || undefined} />
        <SimpleGrid cols={{ base: 1, sm: 2 }}>
          <TextInput label="Time field" value={v.timeField} onChange={(e) => setV({ ...v, timeField: e.currentTarget.value })} description="A date in every document." />
          <TextInput label="Meta field" value={meta} onChange={(e) => setMeta(e.currentTarget.value)} placeholder="Optional, e.g. sensor" description="What a document is about." />
          <Select label="Granularity" value={v.granularity || null} onChange={(x) => setV({ ...v, granularity: x ?? '' })} clearable placeholder="seconds (default)" data={['seconds', 'minutes', 'hours']} />
          <NumberInput label="Keep for (days)" value={v.keepDays} onChange={(x) => setV({ ...v, keepDays: x })} min={1} placeholder="For ever" />
        </SimpleGrid>
        {line && <Commands steps={[line]} />}
        {err && <Text size={FS.meta} c="rose">{err}</Text>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button disabled={!line} loading={busy} onClick={() => void go()}>Create</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function ShardForm({ db, plain, samples, topology, onClose }: { db: string; plain: string[]; samples: Record<string, MongoDoc | null>; topology: MongoTopology; onClose: () => void }) {
  const [coll, setColl] = useState(plain[0] ?? '')
  const [fields, setFields] = useState('')
  const [hashed, setHashed] = useState(true)
  const { line, warning } = shardLine(db, coll, { fields: fields.split(','), hashed })
  const known = [...fieldsIn(samples[coll]), ...datesIn(samples[coll])]
  return (
    <Modal opened onClose={onClose} title="Shard a collection" centered size="lg">
      <Stack gap="sm">
        <Text size={FS.meta} c="dimmed">
          Sharding runs on the admin database through mongos, as a cluster admin. This session is one database’s user, so Argus writes the
          command for you to hand over and does not run it.{topology !== 'sharded' && ' This database is not behind mongos yet, so it needs a sharded cluster first.'}
        </Text>
        <SimpleGrid cols={{ base: 1, sm: 2 }}>
          <Select label="Collection" value={coll} onChange={(x) => setColl(x ?? '')} data={plain} searchable />
          <TextInput label="Shard key" value={fields} onChange={(e) => setFields(e.currentTarget.value)} placeholder={known[0] ? `e.g. ${known.slice(0, 2).join(', ')}` : 'customer_id'}
            description="One field, or several separated by commas." styles={{ input: { fontFamily: 'var(--font-mono)' } }} />
        </SimpleGrid>
        <Checkbox checked={hashed} onChange={(e) => setHashed(e.currentTarget.checked)} label="Hash the first field"
          description="Spreads writes evenly over the shards; a query for a range of it then reads every shard." />
        {line && (
          <Group gap="xs" wrap="nowrap" align="flex-start">
            <Code block style={{ flex: 1, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{line}</Code>
            <CopyButton value={line}>{({ copied, copy }) => (
              <Tooltip label={copied ? 'Copied' : 'Copy'}><ActionIcon variant="subtle" onClick={copy} aria-label="Copy the command">{copied ? <IconCheck size={16} /> : <IconCopy size={16} />}</ActionIcon></Tooltip>
            )}</CopyButton>
          </Group>
        )}
        {warning && <Text size={FS.meta} c="amber">{warning}</Text>}
        <Evidence lines={[
          'The key should be in most queries, so each reads one shard, and have many values, so chunks can split.',
          'The collection needs an index that starts with the key; for a hashed key, a hashed index on that field.',
          'A shard key can be refined later with refineCollectionShardKey, or changed with reshardCollection (MongoDB 5.0 and later).',
        ]} />
        <Group justify="flex-end"><Button variant="default" onClick={onClose}>Close</Button></Group>
      </Stack>
    </Modal>
  )
}

