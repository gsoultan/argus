import { useCallback, useEffect, useRef, useState } from 'react'
import { ActionIcon, Box, Button, Code, Group, Loader, Paper, ScrollArea, Stack, Table, Text, Tooltip } from '@mantine/core'
import { IconPlayerPlay, IconRefresh } from '@tabler/icons-react'
import { FS, INK } from '~/theme'
import { AdminRefused, NeedsDBA, PanelFrame, type AdminFailure, type AdminPanelProps } from '~/components/DatabaseAdmin'
import { FindingsList, Stat } from '~/components/DatabasePerformance'
import { bytes, count, duration, ms, oneLine } from '~/lib/pgPerformance'
import {
  analyzeClickHouse, diagnoseQuery, explainQuery, queryTable, type CHReport, type ClickHousePerf,
} from '~/lib/clickhousePerformance'

/*
The Performance panel for ClickHouse. Like MySQL's, it cannot read as the
person's user: system.query_log, system.parts and the server's metrics show
every database, and the person's user is granted one database only. So it is
one read-only admin operation, clickhouse.perf, that the agent runs as the
server's administrator, at DBA only (the control plane and the agent both
refuse it below). The analysis is lib/clickhousePerformance; fixes open in the
editor and are never run from here.
*/

export interface ClickHousePerformanceProps extends AdminPanelProps {
  database: string
  onOpenSql: (sql: string, name: string) => void
}

export function ClickHousePerformancePanel(props: ClickHousePerformanceProps) {
  const { admin, level, narrow, onBack, onAskForAccess, onOpenSql } = props
  const [data, setData] = useState<{ perf: ClickHousePerf; report: CHReport; asOf: Date } | null>(null)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [busy, setBusy] = useState(false)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await admin<ClickHousePerf>({ kind: 'clickhouse.perf' })
    if (!alive.current) return
    setBusy(false)
    if (r.error || !r.data) { setFailure(r.error ?? { error: 'no answer' }); return }
    setFailure(null)
    setData({ perf: r.data, report: analyzeClickHouse(r.data), asOf: new Date() })
  }, [admin])
  const dba = level === 'dba'
  useEffect(() => { if (dba) void refresh() }, [dba, refresh])

  return (
    <PanelFrame title="Performance" narrow={narrow} onBack={onBack}
      blurb="Why this database is slow or heavy, and what to change. Read from the server's own statistics; nothing is changed unless you run it."
      right={dba ? (
        <Group gap="xs" wrap="nowrap">
          {data && !narrow && <Text size={FS.micro} c="dimmed">as of {data.asOf.toLocaleTimeString()}</Text>}
          <Tooltip label="Analyze again" withArrow>
            <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Analyze again"><IconRefresh size={16} /></ActionIcon>
          </Tooltip>
        </Group>
      ) : undefined}>
      {!dba ? (
        <NeedsDBA level={level} what="The server’s query log and parts cover every database and" account="administrator account" onAskForAccess={onAskForAccess} />
      ) : failure ? (
        <Box p="md"><AdminRefused error={failure} who="The agent" /></Box>
      ) : !data ? (
        <Group gap="xs" p="md"><Loader size={16} /><Text size={FS.meta} c="dimmed">Reading the server’s statistics…</Text></Group>
      ) : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          <Stack gap="md" p="md" maw={1100}>
            <Summary perf={data.perf} report={data.report} />
            <FindingsList findings={data.report.findings} narrow={narrow} onOpenSql={onOpenSql} countingS={data.report.countingS}
              engine="ClickHouse" connLabel="Connections" onShowIndexes={props.onShowIndexes} />
            {data.report.queries.length > 0 && <CostliestStatements report={data.report} narrow={narrow} onOpenSql={onOpenSql} />}
          </Stack>
        </ScrollArea>
      )}
    </PanelFrame>
  )
}

function Summary({ perf, report }: { perf: ClickHousePerf; report: CHReport }) {
  const high = report.findings.filter((f) => f.severity === 'high').length
  const medium = report.findings.filter((f) => f.severity === 'medium').length
  const size = report.tables.reduce((a, t) => a + t.bytes, 0)
  const { used, limit } = report.memory
  return (
    <Paper withBorder p="sm" radius="md">
      <Group gap="lg" wrap="wrap">
        <Stat label="Findings" value={high || medium ? `${high} high, ${medium} medium` : 'none serious'}
          tone={high ? INK.denied : medium ? INK.pending : INK.verified} />
        <Stat label="Memory" value={limit > 0 ? `${bytes(used)} of ${bytes(limit)}` : bytes(used)}
          tone={limit > 0 && used / limit >= 0.8 ? INK.pending : undefined} />
        <Stat label="Running now" value={perf.metrics.Query ?? '—'} />
        <Stat label="Active parts" value={count(report.parts)} />
        <Stat label="Size" value={bytes(size)} />
        <Stat label="Server" value={`ClickHouse ${perf.version}`} />
      </Group>
      <Text size={FS.micro} c="dimmed" mt={8}>
        Up for {duration(report.countingS)}; statements are from the last day of system.query_log.
        {perf.missing?.length ? ` Not read: ${perf.missing.join('; ')}.` : ''}
      </Text>
    </Paper>
  )
}

function CostliestStatements({ report, narrow, onOpenSql }: { report: CHReport; narrow: boolean; onOpenSql: (sql: string, name: string) => void }) {
  const [open, setOpen] = useState<number | null>(null)
  const byName = new Map(report.tables.map((t) => [t.name, t]))
  return (
    <Box>
      <Text fw={650} size={FS.body} mb={2}>Costliest statements</Text>
      <Text size={FS.micro} c="dimmed" mb={6}>From system.query_log, by total time over the last day, for this database. Pick one to see why it costs what it does.</Text>
      <Paper withBorder radius="md" style={{ overflowX: 'auto' }}>
        <Table verticalSpacing={4} fz={12} highlightOnHover>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Statement</Table.Th>
              <Table.Th ta="right">Share</Table.Th>
              {!narrow && <Table.Th ta="right">Calls</Table.Th>}
              <Table.Th ta="right">Average</Table.Th>
              {!narrow && <Table.Th ta="right">Rows read</Table.Th>}
              {!narrow && <Table.Th ta="right">Memory</Table.Th>}
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {report.queries.map((q, i) => {
              const on = open === i
              const dx = on ? diagnoseQuery(q, byName.get(queryTable(q.text) ?? '')) : null
              return [
                <Table.Tr key={i} onClick={() => setOpen(on ? null : i)} style={{ cursor: 'pointer' }} aria-expanded={on}>
                  <Table.Td style={{ fontFamily: 'var(--font-mono)', maxWidth: narrow ? 180 : 520, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={q.text}>
                    {oneLine(q.text, 160)}
                  </Table.Td>
                  <Table.Td ta="right" style={{ color: q.share >= 0.2 ? INK.pending : undefined, fontWeight: q.share >= 0.2 ? 600 : undefined }}>{(q.share * 100).toFixed(1)}%</Table.Td>
                  {!narrow && <Table.Td ta="right">{count(q.calls)}</Table.Td>}
                  <Table.Td ta="right">{ms(q.avgMs)}</Table.Td>
                  {!narrow && <Table.Td ta="right">{count(q.readRows)}</Table.Td>}
                  {!narrow && <Table.Td ta="right">{bytes(q.maxMemory)}</Table.Td>}
                </Table.Tr>,
                on && dx && (
                  <Table.Tr key={`${i}-why`}>
                    <Table.Td colSpan={narrow ? 3 : 6} style={{ background: 'var(--color-raised)' }}>
                      <Code block style={{ fontSize: 12, whiteSpace: 'pre-wrap', maxHeight: 200, overflow: 'auto' }}>{q.text}</Code>
                      {dx.reasons.length > 0 ? (
                        <Box component="ul" m={0} mt={6} pl={18} style={{ listStyle: 'disc' }}>
                          {dx.reasons.map((r, k) => <Text key={k} component="li" size={FS.meta}>{r}</Text>)}
                        </Box>
                      ) : <Text size={FS.meta} c="dimmed" mt={6}>Nothing about this statement stands out on its own.</Text>}
                      {dx.fixes.length > 0 && <Text size={FS.meta} mt={6}><b>What to change: </b>{dx.fixes.join(' ')}</Text>}
                      {q.kind === 'Select' && (
                        <Button mt={8} size="compact-xs" variant="light" leftSection={<IconPlayerPlay size={12} />}
                          onClick={() => onOpenSql(explainQuery(q), 'Explain')}>Explain in editor</Button>
                      )}
                    </Table.Td>
                  </Table.Tr>
                ),
              ]
            })}
          </Table.Tbody>
        </Table>
      </Paper>
    </Box>
  )
}
