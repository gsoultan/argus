import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ActionIcon, Alert, Badge, Box, Button, Checkbox, Code, Group, Loader, MultiSelect, PasswordInput,
  ScrollArea, SegmentedControl, Select, Table, Text, TextInput,
} from '@mantine/core'
import { IconKey, IconPlus, IconRefresh } from '@tabler/icons-react'
import { FS, INK } from '~/theme'
import { notifyOk } from '~/lib/notify'
import { usePreview } from '~/components/DatabaseExtensions'
import {
  AdminRefused, NeedsDBA, PanelFrame, type Admin, type AdminFailure, type AdminOp, type AdminPanelProps, type MyRef,
} from '~/components/DatabaseAdmin'
import {
  MY_COMMON, MY_PRIVILEGES, myKey, myName, myRef, outOfReach, sameAccount, sortAccounts, throughRoles,
  type MyAccount, type MyAccounts,
} from '~/lib/mysqlAccess'
import { NOT_A_SIGN_IN } from '~/lib/autofill'

/*
Accounts, roles and privileges for one MySQL or MariaDB database. Accounts
are the server's, so the list is who holds something here, every role, and
whoever holds a role that does; an account or role that also holds another
database, or every one, is shown but not changed, locked or dropped here.

Every change goes to the agent as a fixed operation (see
internal/tunnel/mysqlaccess.go), never SQL composed here. The agent runs it
as the server's administrator, recorded before it runs. Each form shows the
agent's own preview above its button; a password reads [redacted] there,
in the recording and in an approval.
*/

type On = 'database' | 'table'
type Kind = 'mysql.grant' | 'mysql.revoke'
interface GrantPreset { kind?: Kind; grantee?: MyRef; on?: On; tables?: string[]; privileges?: string[] }

type View =
  | { mode: 'list' }
  | { mode: 'one'; key: string }
  | { mode: 'new-user' }
  | { mode: 'new-role' }
  | { mode: 'edit'; a: MyAccount }
  | { mode: 'drop'; a: MyAccount }
  | { mode: 'member'; account: MyAccount; take?: MyRef }
  | { mode: 'grant'; preset: GrantPreset; back: View }

export function MySQLAccess(props: AdminPanelProps) {
  if (props.level !== 'dba') {
    return (
      <PanelFrame title="Roles & access" narrow={props.narrow} onBack={props.onBack}
        blurb="Who holds which of this database’s privileges, and making accounts, roles and grants.">
        <NeedsDBA level={props.level} what="Other people’s accounts and what they hold" account="administrator account" onAskForAccess={props.onAskForAccess} />
      </PanelFrame>
    )
  }
  return <Access {...props} />
}

function Access({ admin, narrow, onBack }: AdminPanelProps) {
  const [data, setData] = useState<MyAccounts | null>(null)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const [busy, setBusy] = useState(false)
  const [filter, setFilter] = useState('')
  const [view, setView] = useState<View>({ mode: 'list' })
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const refresh = useCallback(async () => {
    setBusy(true)
    const r = await admin<MyAccounts>({ kind: 'mysql.accounts' })
    if (!alive.current) return
    if (r.error) setFailure(r.error)
    else { setFailure(null); setData(r.data ?? null) }
    setBusy(false)
  }, [admin])
  useEffect(() => { void refresh() }, [refresh])

  const all = sortAccounts(data?.accounts ?? [])
  const roles = all.filter((a) => a.role)
  const grantees: MyRef[] = [...all.filter((a) => !a.argus), ...(data?.others ?? [])]
  const done = (next: View = { mode: 'list' }) => { setView(next); void refresh() }
  const canRoles = data?.roles ?? false
  const header = (
    <Group gap={6} wrap="nowrap">
      <Button size="compact-sm" variant="default" leftSection={<IconKey size={14} />}
        onClick={() => setView({ mode: 'grant', preset: {}, back: { mode: 'list' } })}>Grant…</Button>
      {canRoles && <Button size="compact-sm" variant="default" leftSection={<IconPlus size={14} />} onClick={() => setView({ mode: 'new-role' })}>New role</Button>}
      <Button size="compact-sm" leftSection={<IconPlus size={14} />} onClick={() => setView({ mode: 'new-user' })}>New account</Button>
      <ActionIcon variant="subtle" onClick={() => void refresh()} loading={busy} aria-label="Refresh"><IconRefresh size={16} /></ActionIcon>
    </Group>
  )
  const frame = (title: string, blurb: string, body: React.ReactNode, right?: React.ReactNode) => (
    <PanelFrame title={title} narrow={narrow} onBack={onBack} blurb={blurb} right={right}>{body}</PanelFrame>
  )

  if (view.mode === 'new-user' || view.mode === 'new-role' || view.mode === 'edit') {
    const a = view.mode === 'edit' ? view.a : undefined
    const role = view.mode === 'new-role'
    return frame(a ? `Change ${myName(a)}` : role ? 'New role' : 'New account',
      role ? 'A role gathers privileges; the accounts that hold it hold them.' : 'An account is a name and the hosts it may sign in from, with its own password.',
      <AccountForm admin={admin} account={a} role={role} roles={roles} flavor={data?.flavor ?? 'mysql'} canRoles={canRoles}
        onCancel={() => setView(a ? { mode: 'one', key: myKey(a) } : { mode: 'list' })}
        onDone={(ref) => done(role ? { mode: 'grant', preset: { grantee: ref }, back: { mode: 'one', key: myKey(ref) } } : { mode: 'one', key: myKey(ref) })} />)
  }
  if (view.mode === 'drop') {
    return frame(`Drop ${myName(view.a)}`, 'Removing an account or role from the server.',
      <DropForm admin={admin} a={view.a} onCancel={() => setView({ mode: 'one', key: myKey(view.a) })} onDone={() => done()} />)
  }
  if (view.mode === 'member') {
    return frame(view.take ? `Take ${myName(view.take)} from ${myName(view.account)}` : `Give ${myName(view.account)} a role`,
      'What a role holds, its holders hold while it is active.',
      <MemberForm admin={admin} account={view.account} take={view.take} roles={roles} flavor={data?.flavor ?? 'mysql'}
        onCancel={() => setView({ mode: 'one', key: myKey(view.account) })} onDone={() => done({ mode: 'one', key: myKey(view.account) })} />)
  }
  if (view.mode === 'grant') {
    return frame('Grant or revoke', 'Privileges on this database or tables in it. Runs as the server’s administrator.',
      <GrantForm admin={admin} grantees={grantees} preset={view.preset} roleUseBug={data?.roleUseBug} onCancel={() => setView(view.back)}
        onDone={(g) => done(g ? { mode: 'one', key: myKey(g) } : view.back)} />)
  }
  if (view.mode === 'one') {
    const a = all.find((x) => myKey(x) === view.key)
    const name = a ? myName(a) : view.key.replace('\u0000', '@')
    return frame(name, 'What this is, which roles it holds, and what it can do in this database.', !a
      ? <Text size={FS.meta} c="dimmed" p="md">It no longer holds anything here.</Text>
      : <Detail a={a} all={all} narrow={narrow} canRoles={canRoles}
          onGrant={(preset) => setView({ mode: 'grant', preset, back: { mode: 'one', key: view.key } })}
          onMember={(take) => setView({ mode: 'member', account: a, take })}
          onEdit={() => setView({ mode: 'edit', a })} onDrop={() => setView({ mode: 'drop', a })}
          onBack={() => setView({ mode: 'list' })} />, header)
  }

  const q = filter.trim().toLowerCase()
  const shown = all.filter((a) => !q || myName(a).toLowerCase().includes(q))
  const open = (a: MyAccount) => setView({ mode: 'one', key: myKey(a) })
  return (
    <PanelFrame title="Roles & access" narrow={narrow} onBack={onBack} right={header}
      blurb="The accounts and roles that hold this database’s privileges: create and change them, give roles, grant and revoke.">
      <Group gap="sm" px="md" py={6} style={{ borderBottom: '1px solid var(--color-line)' }}>
        <TextInput size="xs" placeholder={`Filter ${all.length || ''} accounts and roles…`} value={filter}
          onChange={(e) => setFilter(e.currentTarget.value)} w={narrow ? '100%' : 260} aria-label="Filter accounts and roles" />
        {data && <Text size={FS.micro} c="dimmed">{data.flavor === 'mariadb' ? 'MariaDB' : 'MySQL'} {data.version}{data.roles ? '' : ' · no roles before MySQL 8'}</Text>}
      </Group>
      {failure ? <Box p="md"><AdminRefused error={failure} who={data?.flavor === 'mariadb' ? 'MariaDB' : 'MySQL'} /></Box> : !data ? <Loader size={16} m="md" /> : (
        <ScrollArea style={{ flex: 1 }} type="auto">
          {data.missing?.length ? <Text size={FS.micro} c="dimmed" px="md" pt={6}>Not read: {data.missing.join('; ')}</Text> : null}
          <Table verticalSpacing={4} fz={12} striped highlightOnHover>
            <Table.Thead style={{ position: 'sticky', top: 0, background: 'var(--color-raised)', zIndex: 1 }}>
              <Table.Tr>
                <Table.Th>Name</Table.Th><Table.Th>Kind</Table.Th><Table.Th>On this database</Table.Th>
                {!narrow && <Table.Th>Tables</Table.Th>}{!narrow && canRoles && <Table.Th>Roles</Table.Th>}{!narrow && <Table.Th>Elsewhere</Table.Th>}
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {shown.map((a) => (
                <Table.Tr key={myKey(a)}>
                  <Table.Td>
                    <Text size={FS.meta} ff="monospace" fw={600} c={INK.brand} style={{ cursor: 'pointer' }} role="button" tabIndex={0}
                      onClick={() => open(a)} onKeyDown={(e) => { if (e.key === 'Enter') open(a) }}>{myName(a)}</Text>
                  </Table.Td>
                  <Table.Td><KindBadges a={a} /></Table.Td>
                  <Table.Td><Privs list={a.database} grant={a.databaseGrant} /></Table.Td>
                  {!narrow && <Table.Td>{a.tables?.length ? `${a.tables.length} table${a.tables.length === 1 ? '' : 's'}` : <Dash />}</Table.Td>}
                  {!narrow && canRoles && (
                    <Table.Td>
                      {a.role ? <Text size={FS.micro} c="dimmed">{a.members?.length ? `held by ${a.members.length}` : 'held by nobody'}</Text> : (
                        <Group gap={4}>{(a.memberOf ?? []).map((h) => <Badge key={myKey(h.role)} size="xs" variant="outline" color="slate" radius="sm" tt="none" ff="monospace">{myName(h.role)}</Badge>)}</Group>
                      )}
                    </Table.Td>
                  )}
                  {!narrow && <Table.Td>{a.global?.length ? 'every database' : a.elsewhere?.length ? a.elsewhere.join(', ') : <Dash />}</Table.Td>}
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
          {shown.length === 0 && <Text size={FS.meta} c="dimmed" p="md">Nothing matches.</Text>}
          <Text size={FS.micro} c="dimmed" p="md">
            People who open this database through Argus get their level from its settings, not here; their accounts are locked between sessions.
            Every change on this page runs as the server’s administrator and is in this session’s recording.
          </Text>
        </ScrollArea>
      )}
    </PanelFrame>
  )
}

const Dash = () => <span style={{ color: 'var(--mantine-color-dimmed)' }}>—</span>

function KindBadges({ a }: { a: MyAccount }) {
  return (
    <Group gap={4} wrap="nowrap">
      <Badge size="xs" variant="light" color={a.argus ? 'slate' : a.role ? 'violet' : 'blue'} radius="sm">{a.argus ? 'Argus' : a.role ? 'role' : 'account'}</Badge>
      {a.locked && !a.argus && <Badge size="xs" variant="outline" color="amber" radius="sm">locked</Badge>}
    </Group>
  )
}

function Privs({ list, grant }: { list?: string[]; grant?: boolean }) {
  if (!list?.length) return <Dash />
  return (
    <Text size={FS.meta} ff="monospace" style={{ wordBreak: 'break-word' }}>
      {list.join(', ')}{grant && <Badge size="xs" variant="outline" color="amber" radius="sm" ml={4}>may grant</Badge>}
    </Text>
  )
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return <Box mt="md"><Text size={FS.meta} fw={600} mb={4}>{title}</Text>{children}</Box>
}

/* ── One account or role ────────────────────────────────────────────────── */

function Detail({ a, all, narrow, canRoles, onGrant, onMember, onEdit, onDrop, onBack }: {
  a: MyAccount; all: MyAccount[]; narrow: boolean; canRoles: boolean
  onGrant: (p: GrantPreset) => void; onMember: (take?: MyRef) => void; onEdit: () => void; onDrop: () => void; onBack: () => void
}) {
  const why = outOfReach(a)
  const held = throughRoles(a, all)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={860}>
        <Group gap="xs">
          <KindBadges a={a} />
          <Button size="compact-xs" variant="subtle" onClick={onBack}>All accounts</Button>
        </Group>
        {why && <Alert mt="sm" color="slate" variant="light" p="xs"><Text size={FS.meta}>{why}, so it is not changed, locked or dropped from here. What it holds on this database can still be granted and revoked.</Text></Alert>}
        {!a.argus && (
          <Group gap="xs" mt="sm">
            <Button size="compact-xs" variant="default" onClick={() => onGrant({ grantee: myRef(a) })}>Grant…</Button>
            {canRoles && <Button size="compact-xs" variant="default" onClick={() => onMember()}>Give a role…</Button>}
            {!a.role && !why && <Button size="compact-xs" variant="default" onClick={onEdit}>Password or lock…</Button>}
            {!why && <Button size="compact-xs" variant="light" color="rose" onClick={onDrop}>Drop…</Button>}
          </Group>
        )}

        <Section title="On this database">
          {held.length === 0 ? <Text size={FS.meta} c="dimmed">Nothing on the whole database.</Text> : (
            <Table verticalSpacing={4} fz={12}>
              <Table.Tbody>
                {held.map((h) => (
                  <Table.Tr key={h.via ?? ''}>
                    <Table.Td w={narrow ? 120 : 200}><Text size={FS.micro} c="dimmed">{h.via ? `through ${h.via}` : 'its own'}</Text></Table.Td>
                    <Table.Td><Privs list={h.privileges} grant={!h.via && a.databaseGrant} /></Table.Td>
                    <Table.Td w={90}>{!h.via && !a.argus && (
                      <Button size="compact-xs" variant="subtle" color="rose"
                        onClick={() => onGrant({ kind: 'mysql.revoke', grantee: myRef(a), on: 'database', privileges: h.privileges.filter((p) => MY_PRIVILEGES.database.includes(p)) })}>Revoke…</Button>
                    )}</Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          )}
        </Section>

        {(a.tables?.length ?? 0) > 0 && (
          <Section title="On tables">
            <Table verticalSpacing={4} fz={12}>
              <Table.Tbody>
                {a.tables!.map((t) => (
                  <Table.Tr key={t.table}>
                    <Table.Td w={narrow ? 120 : 200}><Text size={FS.meta} ff="monospace">{t.table}</Text></Table.Td>
                    <Table.Td><Privs list={t.privileges} grant={t.grant} /></Table.Td>
                    <Table.Td w={90}>{!a.argus && (
                      <Button size="compact-xs" variant="subtle" color="rose"
                        onClick={() => onGrant({ kind: 'mysql.revoke', grantee: myRef(a), on: 'table', tables: [t.table], privileges: t.privileges.filter((p) => MY_PRIVILEGES.table.includes(p)) })}>Revoke…</Button>
                    )}</Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Section>
        )}

        {canRoles && !a.role && (
          <Section title="Roles it holds">
            {!a.memberOf?.length ? <Text size={FS.meta} c="dimmed">None.</Text> : (
              <Group gap="xs">
                {a.memberOf.map((h) => (
                  <Group key={myKey(h.role)} gap={4} wrap="nowrap">
                    <Badge size="sm" variant="outline" color="slate" radius="sm" tt="none" ff="monospace">{myName(h.role)}</Badge>
                    {h.default && <Text size={FS.micro} c="dimmed">active on sign-in</Text>}
                    {!h.default && <Text size={FS.micro} c={INK.pending}>not active until SET ROLE</Text>}
                    {h.admin && <Text size={FS.micro} c="dimmed">· may give it on</Text>}
                    {!a.argus && <Button size="compact-xs" variant="subtle" color="rose" onClick={() => onMember(h.role)}>Take…</Button>}
                  </Group>
                ))}
              </Group>
            )}
          </Section>
        )}
        {a.role && (
          <Section title="Held by">
            {!a.members?.length ? <Text size={FS.meta} c="dimmed">Nobody.</Text>
              : <Group gap={4}>{a.members.map((m) => <Badge key={myKey(m)} size="sm" variant="outline" color="slate" radius="sm" tt="none" ff="monospace">{myName(m)}</Badge>)}</Group>}
          </Section>
        )}
        {(a.global?.length || a.elsewhere?.length) ? (
          <Section title="Beyond this database">
            {a.global?.length ? <Text size={FS.meta}>On every database: <Text span ff="monospace">{a.global.join(', ')}</Text></Text> : null}
            {a.elsewhere?.length ? <Text size={FS.meta}>Also on: <Text span ff="monospace">{a.elsewhere.join(', ')}</Text></Text> : null}
          </Section>
        ) : null}
      </Box>
    </ScrollArea>
  )
}

/* ── Forms ──────────────────────────────────────────────────────────────── */

function FormFoot({ sql, previewError, failure, busy, canRun, verb, danger, onRun, onCancel }: {
  sql: string; previewError?: AdminFailure; failure: AdminFailure | null; busy: boolean; canRun: boolean; verb: string; danger?: boolean
  onRun: () => void; onCancel: () => void
}) {
  return (
    <>
      <Text size={FS.micro} c="dimmed" mt="md">This runs as the server’s administrator and is recorded in this session. On a database whose changes wait for approval, it is asked for first.</Text>
      <Code block mt={4} fz={12} style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{sql || (previewError ? `— ${previewError.error}` : '…')}</Code>
      {failure && <Box mt="sm"><AdminRefused error={failure} who="The server" /></Box>}
      <Group mt="md" gap="xs">
        <Button size="xs" color={danger ? 'rose' : undefined} onClick={onRun} disabled={!canRun || !sql} loading={busy}>{verb}</Button>
        <Button size="xs" variant="default" onClick={onCancel}>Cancel</Button>
      </Group>
    </>
  )
}

function useRun(admin: Admin, done: () => void) {
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState<AdminFailure | null>(null)
  const run = async (op: AdminOp | null, title: string, words: string) => {
    if (!op) return
    setBusy(true)
    const r = await admin(op)
    setBusy(false)
    if (r.error) { setFailure(r.error); return }
    notifyOk(title, words)
    done()
  }
  return { busy, failure, run }
}

const roleOptions = (roles: MyAccount[]) => roles.map((r) => ({ value: myKey(r), label: myName(r) }))
const roleRefs = (roles: MyAccount[], keys: string[]) => roles.filter((r) => keys.includes(myKey(r))).map(myRef)

function AccountForm({ admin, account, role, roles, flavor, canRoles, onCancel, onDone }: {
  admin: Admin; account?: MyAccount; role: boolean; roles: MyAccount[]; flavor: string; canRoles: boolean
  onCancel: () => void; onDone: (ref: MyRef) => void
}) {
  const [user, setUser] = useState(account?.user ?? '')
  const [host, setHost] = useState(account?.host ?? (role ? (flavor === 'mysql' ? '%' : '') : '%'))
  const [password, setPassword] = useState('')
  const [locked, setLocked] = useState<'' | 'lock' | 'unlock'>('')
  const [give, setGive] = useState<string[]>([])
  const u = user.trim()
  const ref: MyRef = host ? { user: u, host } : { user: u }
  const { busy, failure, run } = useRun(admin, () => onDone(ref))
  const op: AdminOp | null = !u ? null : account
    ? (password || locked ? { kind: 'mysql.user.alter', myAccount: { ...ref, password: password || undefined, locked: locked ? locked === 'lock' : undefined } } : null)
    : role ? { kind: 'mysql.role.create', myAccount: { ...ref, roles: roleRefs(roles, give) } }
      : password ? { kind: 'mysql.user.create', myAccount: { ...ref, password, roles: roleRefs(roles, give) } } : null
  const preview = usePreview(admin, op)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={640}>
        <Group gap="sm" align="flex-end">
          <TextInput size="xs" label={role ? 'Role name' : 'User name'} value={user} disabled={!!account} onChange={(e) => setUser(e.currentTarget.value)} w={240} {...NOT_A_SIGN_IN} />
          {!(role && flavor === 'mariadb') && (
            <TextInput size="xs" label={role ? 'Host' : 'Signs in from'} value={host} disabled={!!account || role} onChange={(e) => setHost(e.currentTarget.value)} w={200} {...NOT_A_SIGN_IN}
              description={role ? undefined : '% anywhere; localhost; an address, or a pattern like 10.0.%'} />
          )}
        </Group>
        {!role && (
          <PasswordInput size="xs" mt="sm" label={account ? 'New password' : 'Password'} value={password} onChange={(e) => setPassword(e.currentTarget.value)} w={320}
            description={account ? 'Leave empty to keep it' : 'Sent to the server by the agent; never shown, recorded or stored by Argus'} autoComplete="new-password" />
        )}
        {account && (
          <SegmentedControl size="xs" mt="sm" value={locked} onChange={(v) => setLocked(v as typeof locked)}
            data={[{ value: '', label: account.locked ? 'Stays locked' : 'Stays unlocked' }, { value: account.locked ? 'unlock' : 'lock', label: account.locked ? 'Unlock' : 'Lock' }]} />
        )}
        {!account && canRoles && roles.length > 0 && (
          <MultiSelect size="xs" mt="sm" label={role ? 'Itself holds' : 'Roles'} searchable w={480} data={roleOptions(roles.filter((r) => !outOfReach(r)))} value={give} onChange={setGive}
            description="Optional. A role given here is not active on sign-in until it is made a default; do that from the account" />
        )}
        <FormFoot sql={preview.sql} previewError={preview.error} failure={failure} busy={busy} canRun={!!op}
          verb={account ? 'Change' : role ? 'Create role' : 'Create account'} onRun={() => void run(op, account ? 'Changed' : 'Created', myName(ref))} onCancel={onCancel} />
      </Box>
    </ScrollArea>
  )
}

function DropForm({ admin, a, onCancel, onDone }: { admin: Admin; a: MyAccount; onCancel: () => void; onDone: () => void }) {
  const { busy, failure, run } = useRun(admin, onDone)
  const op: AdminOp = { kind: a.role ? 'mysql.role.drop' : 'mysql.user.drop', myAccount: myRef(a) }
  const preview = usePreview(admin, op)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={640}>
        <Text size={FS.body}>
          {a.role ? `Drops the role ${myName(a)}; whoever holds it loses what it held. ` : `Drops the account ${myName(a)} from the server; its open connections carry on until they end. `}
          {a.role && a.members?.length ? `It is held by ${a.members.map(myName).join(', ')}. ` : ''}
        </Text>
        <FormFoot sql={preview.sql} previewError={preview.error} failure={failure} busy={busy} canRun verb={`Drop ${a.role ? 'role' : 'account'}`} danger
          onRun={() => void run(op, 'Dropped', myName(a))} onCancel={onCancel} />
      </Box>
    </ScrollArea>
  )
}

function MemberForm({ admin, account, take, roles, flavor, onCancel, onDone }: {
  admin: Admin; account: MyAccount; take?: MyRef; roles: MyAccount[]; flavor: string; onCancel: () => void; onDone: () => void
}) {
  const choices = roles.filter((r) => !sameAccount(r, account) && !outOfReach(r) && !account.memberOf?.some((h) => sameAccount(h.role, r)))
  const [role, setRole] = useState<string | null>(null)
  const [isDefault, setDefault] = useState(true)
  const [adminOption, setAdmin] = useState(false)
  const picked = take ?? roles.find((r) => myKey(r) === role)
  const { busy, failure, run } = useRun(admin, onDone)
  const op: AdminOp | null = !picked ? null : take
    ? { kind: 'mysql.unmember', myMember: { role: myRef(take), account: myRef(account) } }
    : { kind: 'mysql.member', myMember: { role: myRef(picked), account: myRef(account), default: isDefault || undefined, admin: adminOption || undefined, flavor } }
  const preview = usePreview(admin, op)
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={640}>
        {take ? <Text size={FS.body}>{myName(account)} no longer holds {myName(take)}, nor what it holds. Connections already open keep it until they end.</Text> : <>
          <Select size="xs" label="Role" placeholder={choices.length ? 'Choose a role' : 'No role to give: make one first'} searchable w={320}
            data={roleOptions(choices)} value={role} onChange={setRole}
            description="Only roles that hold nothing past this database are given from here" />
          {!account.role && (
            <Checkbox size="xs" mt="sm" checked={isDefault} onChange={(e) => setDefault(e.currentTarget.checked)}
              label="Active when it signs in"
              description={flavor === 'mariadb' ? 'MariaDB has one default role per account: this replaces any other' : 'MySQL makes every role the account holds active on sign-in'} />
          )}
          <Checkbox size="xs" mt="sm" checked={adminOption} onChange={(e) => setAdmin(e.currentTarget.checked)}
            label="It may give this role to others (WITH ADMIN OPTION)" />
          {adminOption && <Alert mt="sm" color="amber" variant="light" p="xs"><Text size={FS.meta}>Passing a role on waits for someone else’s approval on every database.</Text></Alert>}
        </>}
        <FormFoot sql={preview.sql} previewError={preview.error} failure={failure} busy={busy} canRun={!!op}
          verb={take ? 'Take role' : 'Give role'} danger={!!take} onRun={() => void run(op, take ? 'Taken' : 'Given', myName(account))} onCancel={onCancel} />
      </Box>
    </ScrollArea>
  )
}

function useTables(admin: Admin, want: boolean): { name: string; view?: boolean }[] | null {
  const [tables, setTables] = useState<{ name: string; view?: boolean }[] | null>(null)
  useEffect(() => {
    if (!want) return
    let live = true
    void admin<{ tables: { name: string; view?: boolean }[] }>({ kind: 'mysql.objects' }).then((r) => { if (live && r.data) setTables(r.data.tables) })
    return () => { live = false }
  }, [admin, want])
  return tables
}

function GrantForm({ admin, grantees, preset, roleUseBug, onCancel, onDone }: {
  admin: Admin; grantees: MyRef[]; preset: GrantPreset; roleUseBug?: boolean; onCancel: () => void; onDone: (grantee?: MyRef) => void
}) {
  const [kind, setKind] = useState<Kind>(preset.kind ?? 'mysql.grant')
  const [grantee, setGrantee] = useState<string | null>(preset.grantee ? myKey(preset.grantee) : null)
  const [on, setOn] = useState<On>(preset.on ?? 'database')
  const [tables, setTables] = useState<string[]>(preset.tables ?? [])
  const [privs, setPrivs] = useState<string[]>(preset.privileges ?? ['SELECT'])
  const [more, setMore] = useState(false)
  const [withGrant, setWithGrant] = useState(false)
  const cat = useTables(admin, on === 'table')
  const who = grantees.find((g) => myKey(g) === grantee) ?? preset.grantee
  const { busy, failure, run } = useRun(admin, () => onDone(who))
  const listed = more ? MY_PRIVILEGES[on] : MY_PRIVILEGES[on].filter((p) => MY_COMMON.includes(p) || privs.includes(p))
  const op: AdminOp | null = who && (privs.length || (kind === 'mysql.revoke' && withGrant)) && (on === 'database' || tables.length)
    ? { kind, myGrant: { grantee: myRef(who), on, tables: on === 'table' ? tables : undefined, privileges: privs, withGrant: withGrant || undefined } }
    : null
  const preview = usePreview(admin, op)
  const options = grantees.map((g) => ({ value: myKey(g), label: myName(g) }))
  if (preset.grantee && !options.some((o) => o.value === myKey(preset.grantee!))) options.unshift({ value: myKey(preset.grantee), label: myName(preset.grantee) })
  const toRole = who && !who.host
  return (
    <ScrollArea style={{ flex: 1 }} type="auto">
      <Box p="md" maw={720}>
        <SegmentedControl size="xs" value={kind} onChange={(v) => setKind(v as Kind)}
          data={[{ value: 'mysql.grant', label: 'Grant' }, { value: 'mysql.revoke', label: 'Revoke' }]} />
        <Select size="xs" mt="sm" label={kind === 'mysql.grant' ? 'Give to' : 'Take from'} placeholder="Choose an account or role"
          searchable w={360} data={options} value={grantee} onChange={setGrantee}
          description="People’s Argus accounts get levels from the database’s settings" />
        <Text size={FS.meta} fw={600} mt="md">On</Text>
        <SegmentedControl size="xs" mt={4} value={on} onChange={(v) => { setOn(v as On); setTables([]); setPrivs(['SELECT']) }}
          data={[{ value: 'database', label: 'The whole database' }, { value: 'table', label: 'Tables or views' }]} />
        {on === 'table' && (
          <MultiSelect size="xs" mt="sm" label="Which" searchable clearable maxDropdownHeight={260}
            data={(cat ?? []).map((t) => ({ value: t.name, label: t.view ? `${t.name} (view)` : t.name }))}
            value={tables} onChange={setTables} nothingFoundMessage={cat ? 'None' : 'Loading…'} />
        )}
        <Group mt="md" gap="xs"><Text size={FS.meta} fw={600}>Privileges</Text>
          <Button size="compact-xs" variant="subtle" onClick={() => setMore((m) => !m)}>{more ? 'Fewer' : 'All privileges'}</Button></Group>
        <Group gap="md" mt={4}>
          {listed.map((p) => (
            <Checkbox key={p} size="xs" label={p} checked={privs.includes(p)}
              onChange={(e) => { const c = e.currentTarget.checked; setPrivs((x) => (c ? MY_PRIVILEGES[on].filter((y) => x.includes(y) || y === p) : x.filter((y) => y !== p))) }} />
          ))}
        </Group>
        {kind === 'mysql.grant' && on === 'database' && privs.includes('ALL PRIVILEGES') && (
          <Alert mt="sm" color="amber" variant="light" p="xs"><Text size={FS.meta}>This is the whole database: it waits for someone else’s approval on every database.</Text></Alert>
        )}
        {kind === 'mysql.grant' && toRole && roleUseBug && on === 'database' && (
          <Alert mt="sm" color="slate" variant="light" p="xs"><Text size={FS.meta}>
            MySQL 8 has a bug (110582) with a database whose name holds _ or %: an account holding this through a role can name its tables, as database.table, but cannot choose it on sign-in. Grant to the account itself where that matters.
          </Text></Alert>
        )}
        <Checkbox size="xs" mt="md" checked={withGrant} onChange={(e) => setWithGrant(e.currentTarget.checked)}
          label={kind === 'mysql.revoke' ? 'Also take away its right to pass privileges on (GRANT OPTION)' : 'It may pass these on to others (WITH GRANT OPTION)'} />
        {kind === 'mysql.grant' && withGrant && <Text size={FS.micro} c={INK.pending} mt={4}>Passing privileges on waits for someone else’s approval on every database.</Text>}
        <FormFoot sql={preview.sql} previewError={preview.error} failure={failure} busy={busy} canRun={!!op} verb={kind === 'mysql.grant' ? 'Grant' : 'Revoke'}
          danger={kind === 'mysql.revoke'} onRun={() => void run(op, kind === 'mysql.grant' ? 'Granted' : 'Revoked', who ? myName(who) : '')} onCancel={onCancel} />
        <Text size={FS.micro} c="dimmed" mt="md">Only this database’s privileges are here. Server-wide privileges (ON *.*) are not granted from a database.</Text>
      </Box>
    </ScrollArea>
  )
}
