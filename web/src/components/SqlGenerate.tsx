import { createContext, useContext, useMemo, useState } from 'react'
import {
  ActionIcon, Alert, Autocomplete, Box, Button, Checkbox, Code, Group, Menu, Modal, Radio, ScrollArea, Select, Stack, Table, Text, TextInput, Tooltip,
} from '@mantine/core'
import {
  IconCode, IconDots, IconFileImport, IconFolderPlus, IconListSearch, IconPlus, IconTableOptions, IconTablePlus, IconUserShield, IconX, IconAdjustmentsHorizontal,
} from '@tabler/icons-react'
import { FS } from '~/theme'
import { ident } from '~/lib/resultView'
import { OWNABLE, type SchemaOwner } from '~/lib/pgOwners'
import {
  COMMON_TYPES, DML_LABEL, alterTable, blankColumn, createTable, designProblems, type Design, type DesignColumn, type DmlKind,
} from '~/lib/sqlGen'

/*
The schema tree's generators: a menu on each object that writes its DDL or a
statement for it into a new tab, and the table designer. The workspace does
the reading (as the person's role, recorded like anything else) and opens
the tab; nothing here runs anything.
*/

export type GenAction =
  | { what: 'ddl' | DmlKind | 'design' | 'import' | 'build'; kind: string; schema: string; name: string }
  | { what: 'new-table'; schema?: string }
  | { what: 'new-schema' }
  | { what: 'indexes'; schema: string; name: string }
  | { what: 'owner'; kind: string; schema: string; name: string; owner?: string }

export interface GenContext {
  act: (a: GenAction) => void
  /** The person may change the database: the designer is offered. */
  canWrite: boolean
  /**
   * Argus's Owner level role here, when the person is at Owner or above: it
   * may create schemas (CREATE on the database), and a new schema is made
   * owned by it so it outlives the person's session role.
   */
  ownerRole?: string
  /** The person is at DBA: Change owner… is offered, and a new table may be made as its schema's owner. */
  dba?: boolean
}

export const GenerateContext = createContext<GenContext | null>(null)

const DML: DmlKind[] = ['select', 'insert', 'update', 'delete', 'upsert']
const HAS_DDL = new Set(['table', 'partitioned table', 'view', 'matview', 'function', 'procedure', 'sequence'])

/** The ⋯ menu beside an object in the tree. */
export function ObjectGenMenu({ kind, schema, name, owner }: { kind: string; schema: string; name: string; owner?: string }) {
  const g = useContext(GenerateContext)
  if (!g || !HAS_DDL.has(kind)) return null
  const table = kind === 'table' || kind === 'partitioned table'
  const go = (what: GenAction['what']) => g.act({ what, kind, schema, name } as GenAction)
  return (
    <Menu position="bottom-end" withinPortal shadow="md">
      <Menu.Target>
        <ActionIcon size="xs" variant="subtle" aria-label={`Generate for ${name}`}><IconDots size={11} /></ActionIcon>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Label>Open in a new tab</Menu.Label>
        <Menu.Item leftSection={<IconCode size={13} />} onClick={() => go('ddl')}>DDL (CREATE {kind === 'matview' ? 'MATERIALIZED VIEW' : kind.toUpperCase()})</Menu.Item>
        {table && DML.map((k) => <Menu.Item key={k} onClick={() => go(k)}>{DML_LABEL[k]}</Menu.Item>)}
        {(table || kind === 'view' || kind === 'matview') && <Menu.Item leftSection={<IconAdjustmentsHorizontal size={13} />} onClick={() => go('build')}>Build a query…</Menu.Item>}
        {table && g.canWrite && (
          <>
            <Menu.Divider />
            <Menu.Item leftSection={<IconTableOptions size={13} />} onClick={() => go('design')}>Design table…</Menu.Item>
            {kind !== 'partitioned table' && <Menu.Item leftSection={<IconListSearch size={13} />} onClick={() => g.act({ what: 'indexes', schema, name })}>Indexes, new index…</Menu.Item>}
            <Menu.Item leftSection={<IconFileImport size={13} />} onClick={() => go('import')}>Import from CSV or Excel…</Menu.Item>
          </>
        )}
        {g.dba && OWNABLE.has(kind) && (
          <>
            <Menu.Divider />
            <Menu.Item leftSection={<IconUserShield size={13} />} onClick={() => g.act({ what: 'owner', kind, schema, name, owner })}>Change owner…</Menu.Item>
          </>
        )}
      </Menu.Dropdown>
    </Menu>
  )
}

/** The + beside a schema: a new table there. */
export function NewTableButton({ schema }: { schema: string }) {
  const g = useContext(GenerateContext)
  if (!g?.canWrite) return null
  return (
    <Tooltip label={`New table in ${schema}`} withArrow>
      <ActionIcon size="xs" variant="subtle" aria-label={`New table in ${schema}`} onClick={() => g.act({ what: 'new-table', schema })}>
        <IconPlus size={11} />
      </ActionIcon>
    </Tooltip>
  )
}

/** The ⋯ beside a schema: a new table there, and at DBA its owner. */
export function SchemaGenMenu({ schema, owner }: { schema: string; owner?: string }) {
  const g = useContext(GenerateContext)
  if (!g?.dba) return null
  return (
    <Menu position="bottom-end" withinPortal shadow="md">
      <Menu.Target>
        <ActionIcon size="xs" variant="subtle" aria-label={`More for schema ${schema}`}><IconDots size={11} /></ActionIcon>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Item leftSection={<IconTablePlus size={13} />} onClick={() => g.act({ what: 'new-table', schema })}>New table…</Menu.Item>
        <Menu.Item leftSection={<IconUserShield size={13} />} onClick={() => g.act({ what: 'owner', kind: 'schema', schema, name: schema, owner })}>Change owner…</Menu.Item>
      </Menu.Dropdown>
    </Menu>
  )
}

/**
 * New table and New schema as buttons with words, above the tree: the +
 * on each schema row shows only on hover, which is no way to find them.
 */
export function NewObjectsBar() {
  const g = useContext(GenerateContext)
  if (!g?.canWrite) return null
  return (
    <Group gap={6} px={4} pb={4}>
      <Button size="compact-xs" variant="light" leftSection={<IconTablePlus size={13} />} onClick={() => g.act({ what: 'new-table' })}>New table</Button>
      {g.ownerRole && (
        <Button size="compact-xs" variant="subtle" leftSection={<IconFolderPlus size={13} />} onClick={() => g.act({ what: 'new-schema' })}>New schema</Button>
      )}
    </Group>
  )
}

/** CREATE SCHEMA for a name, owned by Argus's Owner level (or the role given). */
export function createSchema(name: string, owner: string, comment: string): string {
  const lines = [`CREATE SCHEMA ${ident(name)} AUTHORIZATION ${ident(owner)};`]
  if (comment.trim()) lines.push(`COMMENT ON SCHEMA ${ident(name)} IS '${comment.trim().replace(/'/g, "''")}';`)
  return lines.join('\n')
}

/** Asks for the name; the statement then opens in a new tab, to be read and run there. */
export function NewSchemaDialog({ ownerRole, onClose, onOpen }: {
  ownerRole: string; onClose: () => void; onOpen: (sql: string, name: string) => void
}) {
  const [name, setName] = useState('')
  const [comment, setComment] = useState('')
  const n = name.trim()
  const bad = n.length > 63 ? 'At most 63 characters.' : /^pg_/i.test(n) ? 'Names starting pg_ are Postgres’s own.' : ''
  const sql = n && !bad ? createSchema(n, ownerRole, comment) : ''
  return (
    <Modal opened onClose={onClose} title="New schema" centered>
      <Stack gap="sm">
        <TextInput label="Name" value={name} onChange={(e) => setName(e.currentTarget.value)} data-autofocus ff="monospace"
          error={bad || undefined} description="Lowercase letters, digits and _ need no quoting in SQL." />
        <TextInput label="Comment" value={comment} onChange={(e) => setComment(e.currentTarget.value)} placeholder="Optional" />
        {sql && <Code block>{sql}</Code>}
        <Text size={FS.micro} c="dimmed">
          Owned by Argus’s Owner level ({ownerRole}), so whoever is given Owner here can create tables in it, and it stays when your session ends.
          It opens in a new tab to run.
        </Text>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button disabled={!sql} onClick={() => { onOpen(sql, `create schema ${n}`); onClose() }}>Open in a tab</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/**
 * The table designer. Opened on a table it writes the ALTER TABLE statements
 * that change it; opened on a schema, the CREATE TABLE. Either way the
 * statements open in a new tab, to be read and run there.
 */
export function TableDesigner({ start, narrow, onClose, onOpen, schemas, levelRole, onAskAsOwner }: {
  /** The table as it is, or a blank design for a new one (no `was` on its columns). */
  start: Design
  narrow: boolean
  onClose: () => void
  onOpen: (sql: string, name: string) => void
  /** For a new table: the schemas it may go in, with who owns each. */
  schemas?: SchemaOwner[]
  /** The role a table made in a query tab belongs to: the person's level's. */
  levelRole?: string
  /** At DBA: asks Argus to make the table as its schema's owner; resolves with a refusal, or null. */
  onAskAsOwner?: (sql: string) => Promise<string | null>
}) {
  const creating = start.columns.every((c) => c.was === undefined)
  const [d, setD] = useState<Design>(start)
  const here = schemas?.find((s) => s.schema === d.schema)
  // The schema's owner can be lent only when it is not already the level.
  const canLend = Boolean(creating && onAskAsOwner && here?.lendable && here.owner !== levelRole)
  const [asSchemaOwner, setAsSchemaOwner] = useState(false)
  const lending = canLend && asSchemaOwner
  const [asking, setAsking] = useState(false)
  const [refused, setRefused] = useState<string | null>(null)
  const ask = async () => {
    if (!onAskAsOwner) return
    setAsking(true)
    setRefused(null)
    const why = await onAskAsOwner(sql)
    setAsking(false)
    if (why) setRefused(why)
  }
  const set = (i: number, patch: Partial<DesignColumn>) =>
    setD((x) => ({ ...x, columns: x.columns.map((c, j) => (j === i ? { ...c, ...patch, ...(patch.pk ? { notNull: true } : {}) } : c)) }))
  const problems = designProblems(d)
  const sql = useMemo(() => (problems.length ? '' : creating ? createTable(d) : alterTable(start, d).join('\n')), [d, start, creating, problems.length])

  const nameCell = (c: DesignColumn, i: number) => (
    <TextInput size="xs" value={c.name} aria-label={`Name of column ${i + 1}`} ff="monospace"
      onChange={(e) => set(i, { name: e.currentTarget.value })} />
  )
  const typeCell = (c: DesignColumn, i: number) => (
    <Autocomplete size="xs" value={c.type} data={COMMON_TYPES} aria-label={`Type of ${c.name || `column ${i + 1}`}`} ff="monospace"
      onChange={(v) => set(i, { type: v })} comboboxProps={{ withinPortal: true }} />
  )
  const defaultCell = (c: DesignColumn, i: number) => (
    <TextInput size="xs" value={c.default} placeholder="none" aria-label={`Default of ${c.name || `column ${i + 1}`}`} ff="monospace"
      onChange={(e) => set(i, { default: e.currentTarget.value })} />
  )
  const keyBox = (c: DesignColumn, i: number) => (
    <Checkbox size="xs" label={narrow ? 'Key' : undefined} aria-label={`${c.name} is in the primary key`} checked={c.pk} onChange={(e) => set(i, { pk: e.currentTarget.checked })} />
  )
  const notNullBox = (c: DesignColumn, i: number) => (
    <Checkbox size="xs" label={narrow ? 'Not null' : undefined} aria-label={`${c.name} is not null`} checked={c.notNull || c.pk} disabled={c.pk}
      onChange={(e) => set(i, { notNull: e.currentTarget.checked })} />
  )
  const uniqueBox = (c: DesignColumn, i: number) => (
    <Checkbox size="xs" label={narrow ? 'Unique' : undefined} aria-label={`${c.name} is unique`} checked={c.unique} disabled={c.pk}
      onChange={(e) => set(i, { unique: e.currentTarget.checked })} />
  )
  const remove = (c: DesignColumn, i: number) => (
    <ActionIcon size="sm" variant="subtle" color="rose" aria-label={`Remove ${c.name || `column ${i + 1}`}`}
      onClick={() => setD((x) => ({ ...x, columns: x.columns.filter((_, j) => j !== i) }))}><IconX size={13} /></ActionIcon>
  )

  return (
    <Modal opened onClose={onClose} size="xl" fullScreen={narrow} centered
      title={<Text fw={650}>{creating ? `New table in ${d.schema}` : `Design ${d.schema}.${d.name}`}</Text>}>
      <Stack gap="sm">
        {creating && (
          <Group gap="sm" grow align="flex-start">
            {schemas && schemas.length > 0 && (
              <Select label="Schema" value={d.schema} data={schemas.map((s) => s.schema)} searchable allowDeselect={false}
                comboboxProps={{ withinPortal: true }} onChange={(v) => { if (v) setD((x) => ({ ...x, schema: v })) }} />
            )}
            <TextInput label="Table name" value={d.name} styles={{ input: { fontFamily: 'var(--mantine-font-family-monospace)' } }} data-autofocus
              onChange={(e) => { const name = e.currentTarget.value; setD((x) => ({ ...x, name })) }} />
          </Group>
        )}
        {narrow ? (
          <Stack gap="xs">
            {d.columns.map((c, i) => (
              <Box key={i} p="xs" style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
                <Group gap="xs" wrap="nowrap" align="flex-end">
                  <Box style={{ flex: 1 }}>{nameCell(c, i)}</Box>{remove(c, i)}
                </Group>
                <Group gap="xs" mt={6} grow>{typeCell(c, i)}{defaultCell(c, i)}</Group>
                <Group gap="md" mt={6}>{keyBox(c, i)}{notNullBox(c, i)}{uniqueBox(c, i)}</Group>
              </Box>
            ))}
          </Stack>
        ) : (
          <ScrollArea.Autosize mah={360} type="auto">
            <Table verticalSpacing={4} fz={FS.meta}>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Column</Table.Th><Table.Th>Type</Table.Th><Table.Th>Default</Table.Th>
                  <Table.Th ta="center">Key</Table.Th><Table.Th ta="center">Not null</Table.Th><Table.Th ta="center">Unique</Table.Th><Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {d.columns.map((c, i) => (
                  <Table.Tr key={i}>
                    <Table.Td>{nameCell(c, i)}</Table.Td><Table.Td w={180}>{typeCell(c, i)}</Table.Td><Table.Td>{defaultCell(c, i)}</Table.Td>
                    <Table.Td><Group justify="center">{keyBox(c, i)}</Group></Table.Td>
                    <Table.Td><Group justify="center">{notNullBox(c, i)}</Group></Table.Td>
                    <Table.Td><Group justify="center">{uniqueBox(c, i)}</Group></Table.Td>
                    <Table.Td>{remove(c, i)}</Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </ScrollArea.Autosize>
        )}
        <Button size="xs" variant="light" leftSection={<IconPlus size={13} />} style={{ alignSelf: 'flex-start' }}
          onClick={() => setD((x) => ({ ...x, columns: [...x.columns, blankColumn(x.columns.length + 1)] }))}>Add column</Button>
        {problems.length > 0 && <Alert color="amber" variant="light">{problems.join(' ')}</Alert>}
        {!problems.length && (
          <Box>
            <Text size={FS.micro} c="dimmed" mb={4}>
              {creating ? 'The statement:' : sql ? 'The statements, in the order they run:' : 'Nothing has changed yet.'}
            </Text>
            {sql && <ScrollArea.Autosize mah={200} type="auto"><Code block style={{ whiteSpace: 'pre-wrap', fontSize: 12 }}>{sql}</Code></ScrollArea.Autosize>}
          </Box>
        )}
        {canLend && here && (
          <Radio.Group label="Who owns the new table" value={asSchemaOwner ? 'schema' : 'level'} onChange={(v) => setAsSchemaOwner(v === 'schema')}>
            <Stack gap={6} mt={4}>
              <Radio value="level" label={<>Argus’s level{levelRole ? <>, <Text span ff="monospace" inherit>{levelRole}</Text></> : ''}</>}
                description="Opens in a tab to run now. Other roles, the application’s included, need a grant to use it, or Change owner… later, with approval." />
              <Radio value="schema" label={<>The schema’s owner, <Text span ff="monospace" inherit>{here.owner}</Text></>}
                description="Argus makes it as that role after someone else approves it, so the application that owns the schema owns the table too." />
            </Stack>
          </Radio.Group>
        )}
        {creating && onAskAsOwner && here && !canLend && (
          <Text size={FS.micro} c="dimmed" data-testid="designer-owner-note">
            It will belong to Argus’s level{levelRole ? ` (${levelRole})` : ''}
            {here.owner && here.owner !== levelRole ? `, because Argus does not act as ${here.owner}, the owner of ${here.schema}` : ''}.
            To give it to an application’s role, use Change owner… in the table’s ⋯ menu once it exists; that is approved like any hand-over.
          </Text>
        )}
        <Text size={FS.micro} c="dimmed">
          {lending
            ? 'This shows the approver exactly the statement above before anything is sent. Who asked, who approved and who it ran as are recorded.'
            : 'This writes the SQL and opens it in a new tab; nothing changes until you run it there, where it is checked, recorded and, on production, approved like anything else.'}
          {!creating && ' Changing a column’s type rewrites the table and locks it while it does.'}
        </Text>
        {refused && <Alert color="rose" variant="light" p="xs"><Text size={FS.meta}>Argus will not make it as the owner: {refused}</Text></Alert>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          {lending
            ? <Button disabled={!sql} loading={asking} onClick={() => void ask()}>Ask Argus to make it…</Button>
            : <Button disabled={!sql} onClick={() => onOpen(sql, creating ? `create ${d.name}` : `alter ${d.name}`)}>Open in a new tab</Button>}
        </Group>
      </Stack>
    </Modal>
  )
}
