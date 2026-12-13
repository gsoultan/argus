import { Alert, Badge, Box, Card, Group, Skeleton, Stack, Table, Text } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { IconCalendarTime, IconCircleCheck, IconListCheck, IconTool } from '@tabler/icons-react'
import { EmptyState, PageBody, PageHeader, SectionCard } from '~/components/page'
import { EngineMark } from '~/components/EngineMark'
import { relTime } from '~/components/primitives'
import { isConfigured } from '~/lib/live'
import {
  fleetDue, isOpen, KIND_WORDS, maintFleetQuery, planRuleLabel, SEVERITY_WORDS, STATE_COLOR, STATE_WORDS, weekDays, windowsOn,
  type MaintFleetDB, type MaintRun, type MaintWindow,
} from '~/lib/maintApi'
import { FS, SP } from '~/theme'

/**
 * Databases › Maintenance: the maintenance of every database this person may
 * read, on one page. What each one's latest survey says is due, most severe
 * first; every plan window in the coming week; and the runs waiting, going,
 * or ended in the week before. Each database links to its own Maintenance
 * panel, where the runs are started and the plans edited.
 */
export const Route = createFileRoute('/databases/maintenance')({
  component: FleetMaintenance,
})

const dbName = (d: MaintFleetDB) => (d.engine === 'redis' ? `db ${d.dbname}` : d.dbname)

const hm = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })

function DBLink({ db }: { db: MaintFleetDB }) {
  return (
    <Link to="/databases/$dbId" params={{ dbId: db.id }} search={{ panel: 'maintenance' }}>
      <Group gap={SP.snug} wrap="nowrap">
        <EngineMark engine={db.engine} size={18} />
        <Box style={{ minWidth: 0 }}>
          <Text size="sm" fw={600} truncate>{dbName(db)}</Text>
          <Text size={FS.micro} c="dimmed" ff="monospace" truncate>{db.hostname}</Text>
        </Box>
      </Group>
    </Link>
  )
}

function FleetMaintenance() {
  const { data: v, isLoading, error } = useQuery(maintFleetQuery())

  return (
    <Box>
      <PageHeader
        crumbs={[{ label: 'Databases', to: '/databases' }, { label: 'Maintenance' }]}
        title="Maintenance"
        description="What every database you can open needs, each plan's windows this week, and the runs waiting, going or just ended. Each database's own Maintenance panel has the details and starts the runs."
      />
      <PageBody>
        {!isConfigured() ? (
          <Alert color="slate"><Text size={FS.body}>Connect this console to Argus to see maintenance across your databases.</Text></Alert>
        ) : isLoading ? (
          <Skeleton h={320} />
        ) : error || !v ? (
          <Alert color="rose"><Text size={FS.body}>Could not read maintenance: {error?.message}</Text></Alert>
        ) : v.databases.length === 0 ? (
          <Card>
            <EmptyState icon={IconTool} title="No databases to look after."
              description="Maintenance covers Postgres, SQL Server, MySQL, MongoDB, ClickHouse, Redis and Valkey databases you have been given." />
          </Card>
        ) : (
          <Stack gap="lg">
            <DueCard dbs={v.databases} />
            <WeekCard dbs={v.databases} from={v.from} />
            <RunsCard dbs={v.databases} runs={v.runs} />
          </Stack>
        )}
      </PageBody>
    </Box>
  )
}

function DueCard({ dbs }: { dbs: MaintFleetDB[] }) {
  const rows = fleetDue(dbs)
  // The worst item's colour, as its row shows it.
  const worst = rows[0] ? SEVERITY_WORDS[rows[0].due.severity].color : undefined
  const unread = dbs.filter((d) => !d.surveyedAt && !d.surveyError)
  const failed = dbs.filter((d) => d.surveyError)
  return (
    <SectionCard title="Due" icon={IconListCheck} iconColor={worst ?? 'azure'} flush
      badge={rows.length > 0 ? <Badge color={worst} variant="light">{rows.length}</Badge> : undefined}
      description="From each database's latest survey, read every 6 hours.">
      {rows.length === 0 ? (
        <EmptyState compact icon={IconCircleCheck} title="Nothing is due."
          description={unread.length > 0 ? `${unread.length} ${unread.length === 1 ? 'database has' : 'databases have'} not been surveyed yet.` : undefined} />
      ) : (
        <Table.ScrollContainer minWidth={640}>
          <Table verticalSpacing="xs">
            <Table.Thead>
              <Table.Tr>
                <Table.Th w={90}>Severity</Table.Th>
                <Table.Th w={220}>Database</Table.Th>
                <Table.Th>What</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.map(({ db, due }) => (
                <Table.Tr key={`${db.id}/${due.id}`}>
                  <Table.Td>
                    <Badge size="sm" variant="light" color={SEVERITY_WORDS[due.severity].color}>{SEVERITY_WORDS[due.severity].label}</Badge>
                  </Table.Td>
                  <Table.Td><DBLink db={db} /></Table.Td>
                  <Table.Td>
                    <Text size="sm">{due.title}</Text>
                    {due.action && <Text size={FS.micro} c="dimmed">Fix: {due.action.label}</Text>}
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      )}
      {(failed.length > 0 || (rows.length > 0 && unread.length > 0)) && (
        <Text size={FS.micro} c="dimmed" px="md" pb="md" pt={SP.cozy}>
          {[
            rows.length > 0 && unread.length > 0 ? `${unread.length} not surveyed yet` : '',
            failed.length > 0 ? `the latest survey failed on ${failed.map(dbName).join(', ')}` : '',
          ].filter(Boolean).join('; ').replace(/^./, (c) => c.toUpperCase())}.
        </Text>
      )}
    </SectionCard>
  )
}

function WindowLine({ w, db }: { w: MaintWindow; db: MaintFleetDB }) {
  const work = w.work.map((r) => planRuleLabel(db.engine, r)).join(', ')
  return (
    <Box title={`${w.plan}: ${work}`}>
      <Text size={FS.micro} fw={600} style={{ whiteSpace: 'nowrap' }}>{hm(w.start)}–{hm(w.end)}</Text>
      <Text size={FS.micro} c="dimmed" truncate>{w.plan}</Text>
    </Box>
  )
}

function WeekCard({ dbs, from }: { dbs: MaintFleetDB[]; from: string }) {
  const days = weekDays(from)
  const planned = dbs.filter((d) => d.plans > 0)
  const windows = planned.reduce((n, d) => n + d.windows.length, 0)
  return (
    <SectionCard title="This week" icon={IconCalendarTime} flush
      badge={windows > 0 ? <Badge color="violet" variant="light">{windows}</Badge> : undefined}
      description="Every window of the plans turned on, in your time zone. A plan's own times are on its server's clock.">
      {planned.length === 0 ? (
        <EmptyState compact title="No plans are turned on."
          description="A plan runs a database's fixes by itself, in a weekly window. Make one on a database's Maintenance panel." />
      ) : (
        <Table.ScrollContainer minWidth={900}>
          <Table verticalSpacing="xs">
            <Table.Thead>
              <Table.Tr>
                <Table.Th w={200}>Database</Table.Th>
                {days.map((d) => (
                  <Table.Th key={d.toISOString()}>
                    {d.toLocaleDateString([], { weekday: 'short', day: 'numeric' })}
                  </Table.Th>
                ))}
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {planned.map((db) => (
                <Table.Tr key={db.id}>
                  <Table.Td><DBLink db={db} /></Table.Td>
                  {days.map((d, i) => (
                    <Table.Td key={d.toISOString()} style={{ verticalAlign: 'top' }}>
                      <Stack gap={SP.tight}>
                        {windowsOn(db.windows, d, i === 0).map((w) => <WindowLine key={`${w.planId}/${w.start}`} w={w} db={db} />)}
                      </Stack>
                    </Table.Td>
                  ))}
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      )}
    </SectionCard>
  )
}

function RunsCard({ dbs, runs }: { dbs: MaintFleetDB[]; runs: MaintRun[] }) {
  const byId = new Map(dbs.map((d) => [d.id, d]))
  const open = runs.filter(isOpen)
  const ended = runs.filter((r) => !isOpen(r))
  const list = [...open, ...ended].filter((r) => byId.has(r.databaseId))
  return (
    <SectionCard title="Runs" icon={IconTool} flush
      badge={open.length > 0 ? <Badge color="azure" variant="light">{open.length} open</Badge> : undefined}
      description="Waiting, going, or ended in the past week.">
      {list.length === 0 ? (
        <EmptyState compact title="No runs this week." />
      ) : (
        <Table.ScrollContainer minWidth={640}>
          <Table verticalSpacing="xs">
            <Table.Thead>
              <Table.Tr>
                <Table.Th w={220}>Database</Table.Th>
                <Table.Th>Run</Table.Th>
                <Table.Th w={170}>State</Table.Th>
                <Table.Th w={110}>When</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {list.map((r) => (
                <Table.Tr key={r.id}>
                  <Table.Td><DBLink db={byId.get(r.databaseId)!} /></Table.Td>
                  <Table.Td>
                    <Text size="sm">{KIND_WORDS[r.kind]?.label ?? r.kind}</Text>
                    <Text size={FS.micro} c="dimmed" ff="monospace" truncate maw={360}>{r.statement}</Text>
                  </Table.Td>
                  <Table.Td>
                    <Badge size="sm" variant="light" color={STATE_COLOR[r.state]}>{STATE_WORDS[r.state]}</Badge>
                  </Table.Td>
                  <Table.Td><Text size={FS.micro} c="dimmed">{relTime(r.startedAt ?? r.createdAt)}</Text></Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      )}
    </SectionCard>
  )
}
