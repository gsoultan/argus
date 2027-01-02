import { useState, type MouseEvent } from 'react'
import { ActionIcon, Alert, Anchor, Box, Button, Code, FileButton, Group, Menu, Modal, Progress, Select, Stack, Text, TextInput, Tooltip } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { IconAlertTriangle, IconCheck, IconDownload, IconUpload, IconX } from '@tabler/icons-react'
import { absTime, bytes, relTime } from '~/components/primitives'
import { chained } from '~/components/BackupKinds'
import { backupDownloadUrl } from '~/lib/live'
import { backupCatalogQuery } from '~/lib/queries'
import { checkDownload, dumpFileProblem, majorOf, plainDownloadUrl, restoreTargetsQuery, useUploadBackup } from '~/lib/backupElsewhere'
import { notifyError, notifyOk } from '~/lib/notify'
import { FS } from '~/theme'
import type { Database, DatabaseBackup, DatabaseRestore, RestoreTarget } from '~/types/domain'

/*
Moving a database between servers with its backups: download one ready for
pg_restore, restore one onto another server Argus manages, or upload a
pg_dump file made anywhere. Postgres only.
*/

/** Whether b is a pg_dump archive: a logical Postgres backup, not part of a whole-server chain. */
export const isPgDump = (d: Pick<Database, 'engine'>, b: DatabaseBackup) => d.engine === 'postgres' && !chained(b)

/**
 * Download: encrypted, or for a pg_dump backup also ready for pg_restore. One
 * kept only on its server is sent from there, so its agent is asked first.
 */
export function DownloadBackup({ database, b }: { database: Database; b: DatabaseBackup }) {
  const encrypted = backupDownloadUrl(database.id, b.id)
  const [asking, setAsking] = useState(false)
  const fromServer = !b.onControl
  const ask = async (e: MouseEvent<HTMLAnchorElement>) => {
    if (!fromServer) return
    e.preventDefault()
    const { href } = e.currentTarget
    setAsking(true)
    try {
      await checkDownload(database.id, b.id)
      const a = document.createElement('a')
      a.href = href
      // Kept as a download whatever comes back, so one that fails after all
      // leaves this page where it is. The file's name is the server's.
      a.download = ''
      a.click()
      notifyOk('Downloading', `The file is being sent from ${database.hostname}. Its agent has to stay connected until it is all here.`)
    } catch (err) {
      notifyError('Not downloaded', err)
    } finally {
      setAsking(false)
    }
  }
  if (fromServer && !database.tunnelConnected) {
    return (
      <Tooltip label={`This backup is only on ${database.hostname}, whose agent is not connected. Connect it to download.`} withArrow multiline w={260}>
        <Button size="compact-xs" variant="subtle" data-disabled aria-disabled onClick={(e) => e.preventDefault()} leftSection={<IconDownload size={12} />} className="argus-compact" aria-label="Download">Download</Button>
      </Tooltip>
    )
  }
  if (!isPgDump(database, b)) {
    return <Button size="compact-xs" variant="subtle" component="a" href={encrypted} loading={asking} onClick={(e) => void ask(e)} leftSection={<IconDownload size={12} />} className="argus-compact" aria-label="Download" title="Download">Download</Button>
  }
  return (
    <Menu position="bottom-end" withinPortal width={320}>
      <Menu.Target><Button size="compact-xs" variant="subtle" loading={asking} leftSection={<IconDownload size={12} />} className="argus-compact" aria-label="Download" title="Download">Download</Button></Menu.Target>
      <Menu.Dropdown>
        <Menu.Item component="a" href={plainDownloadUrl(database.id, b.id)} onClick={(e) => void ask(e)}>
          <Text size={FS.meta} fw={600}>For pg_restore or pgAdmin</Text>
          <Text size={FS.micro} c="dimmed">A .dump file, not encrypted. Anyone who has it can read the data.</Text>
        </Menu.Item>
        <Menu.Item component="a" href={encrypted} onClick={(e) => void ask(e)}>
          <Text size={FS.meta} fw={600}>Encrypted</Text>
          <Text size={FS.micro} c="dimmed">An .argusdump file, for keeping. Only this organization’s key opens it.</Text>
        </Menu.Item>
        {fromServer && (
          <Menu.Label fw={400} fz={FS.micro}>
            Kept only on {database.hostname}, so it is sent from there.
          </Menu.Label>
        )}
      </Menu.Dropdown>
    </Menu>
  )
}

/** Which server a restore goes to: the backup's own, or another the person may create a database on. */
export function RestoreServer({ database, b, value, onChange }: {
  database: Database; b: DatabaseBackup; value: RestoreTarget | null; onChange: (t: RestoreTarget | null) => void
}) {
  const { data: targets, error } = useQuery(restoreTargetsQuery(database.id))
  const { data: cat } = useQuery({ ...backupCatalogQuery(value?.databaseId ?? ''), enabled: value !== null && value.tunnelConnected })
  const nameOf = (t: RestoreTarget) => `${t.hostname}${t.port !== 5432 ? `:${t.port}` : ''}${t.label ? ` · ${t.label}` : ''}`
  const why = chained(b) ? 'A whole-server backup restores on its own server only. To restore onto another one, pick a full of this database alone.'
    : !b.onControl && !database.tunnelConnected ? `This backup is only on ${database.hostname}, whose agent is not connected, so it cannot be read.`
    : error ? `The other servers could not be listed: ${(error as Error).message}`
    : targets?.length === 0 ? 'To restore onto another server, you need Owner access to a Postgres database there.' : null
  const made = majorOf(b.dumpVersion)
  const reads = majorOf(cat?.catalog.restoreVersion)
  return (
    <Box>
      <Select label="Server" allowDeselect={false} searchable value={value?.databaseId ?? ''} disabled={why !== null}
        onChange={(v) => onChange(targets?.find((t) => t.databaseId === v) ?? null)}
        data={[{ value: '', label: `${database.hostname} (${b.uploadedName ? 'this database’s server' : 'where it was taken'})` },
          ...(targets ?? []).map((t) => ({ value: t.databaseId, label: `${nameOf(t)}${t.tunnelConnected ? '' : ' · agent not connected'}`, disabled: !t.tunnelConnected }))]} />
      {why && <Text size={FS.micro} c="dimmed" mt={4}>{why}</Text>}
      {value && (
        <Text size={FS.micro} c="dimmed" mt={4}>
          The data is sent {b.onControl ? '' : `from ${database.hostname} `}to {value.hostname}. Roles are not copied, and permissions granted to them are left out: the new database belongs to
          {' '}{value.hostname}’s admin account until you grant access.
        </Text>
      )}
      {value && made !== null && reads !== null && (
        made > reads
          ? <Alert color="amber" variant="light" p="xs" mt={6} icon={<IconAlertTriangle size={14} />}>
            This backup was made by pg_dump {made}, and {value.hostname} has pg_restore {reads}, which may not read it. If it cannot, nothing is created.
            Installing postgresql-client-{made} there fixes it.
          </Alert>
          : <Alert color="teal" variant="light" p="xs" mt={6} icon={<IconCheck size={14} />}>pg_restore {reads} on {value.hostname} can read this backup (pg_dump {made}).</Alert>
      )}
    </Box>
  )
}

/** Uploads a pg_dump file as a backup of this database. */
export function UploadBackupModal({ database, opened, onClose, onUploaded }: {
  database: Database; opened: boolean; onClose: () => void; onUploaded: (b: DatabaseBackup) => void
}) {
  const { start, sent, stop } = useUploadBackup(database.id)
  const [file, setFile] = useState<File | null>(null)
  const [problem, setProblem] = useState<string | null>(null)
  const [reason, setReason] = useState('')
  const sending = sent !== null
  const pick = async (f: File | null) => {
    if (!f) return
    setFile(f)
    setProblem(null)
    try {
      setProblem(dumpFileProblem(new Uint8Array(await f.slice(0, 512).arrayBuffer())))
    } catch (err) {
      setProblem(`The file could not be read: ${(err as Error).message}`)
    }
  }
  const close = () => { setFile(null); setProblem(null); setReason(''); onClose() }
  const submit = async () => {
    if (!file) return
    try {
      const b = await start(file, reason.trim())
      notifyOk('Uploaded', `${file.name} is kept as a backup of ${database.dbname}. Choose where to restore it.`)
      close()
      onUploaded(b)
    } catch (err) {
      if ((err as Error).name === 'AbortError') return
      notifyError('Not uploaded', err)
    }
  }
  const pct = file && sending ? Math.min(100, Math.floor((sent / Math.max(1, file.size)) * 100)) : 0
  return (
    <Modal opened={opened} onClose={sending ? () => {} : close} withCloseButton={!sending} title="Upload a pg_dump file" centered>
      <Stack gap="sm">
        <Text size={FS.meta}>
          Bring in a dump made outside Argus. It is encrypted as it arrives and kept with the backups of {database.dbname} until you delete it.
          Nothing is restored yet: you choose where next.
        </Text>
        <Box>
          <Text size={FS.meta} c="dimmed" mb={4}>Make the file in the custom format (in pgAdmin: Backup…, Format Custom):</Text>
          <Code block>pg_dump -Fc -h old-server -U postgres -f mydb.dump mydb</Code>
        </Box>
        <Group gap="sm" wrap="nowrap">
          <FileButton onChange={(f) => void pick(f)} inputProps={{ 'aria-label': 'pg_dump file' }}>
            {(props) => <Button {...props} variant="default" size="xs" disabled={sending}>{file ? 'Choose another file' : 'Choose file'}</Button>}
          </FileButton>
          {file && <Text size={FS.meta} lineClamp={1} style={{ minWidth: 0 }}>{file.name} · {bytes(file.size)}</Text>}
        </Group>
        {problem && <Alert color="rose" variant="light" p="xs" icon={<IconAlertTriangle size={14} />}>{problem}</Alert>}
        <TextInput label="Note (optional)" placeholder="Moving off the old host" value={reason} maxLength={200} disabled={sending}
          onChange={(e) => setReason(e.currentTarget.value)} />
        <Text size={FS.micro} c="dimmed">
          Restoring runs everything in the file as the server’s Postgres admin account, so upload only dumps you trust.
        </Text>
        {sending && file && (
          <Box>
            <Progress value={pct} animated size="sm" aria-label="Upload progress" />
            <Text size={FS.micro} c="dimmed" mt={4}>
              {sent < file.size ? `${bytes(sent)} of ${bytes(file.size)} · ${pct} %. Keep this page open.` : 'All sent. Argus is storing it.'}
            </Text>
          </Box>
        )}
        <Group gap="xs">
          <Button onClick={() => void submit()} loading={sending} disabled={!file || problem !== null} leftSection={<IconUpload size={14} />}>Upload</Button>
          <Button variant="default" onClick={sending ? stop : close}>{sending ? 'Stop' : 'Cancel'}</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

const DAY = 24 * 3600_000

/** Restores that ended in the last day: where each new database is, or why it is not there. */
export function RestoreOutcomes({ restores }: { restores: DatabaseRestore[] }) {
  const [hidden, setHidden] = useState<string[]>([])
  const ended = restores.filter((r) => r.finishedAt && Date.now() - Date.parse(r.finishedAt) < DAY && !hidden.includes(r.id)
    && (r.state === 'failed' || (r.state === 'done' && (r.mode === 'new' || r.warnings > 0))))
  return (
    <>
      {ended.map((r) => {
        const failed = r.state === 'failed'
        const color = failed ? 'rose' : r.warnings > 0 ? 'amber' : 'teal'
        const what = r.mode === 'new' ? `${r.newName} on ${r.targetHostname || r.hostname}` : r.dbname
        return (
          <Box key={r.id} px="sm" py="xs" style={{ border: `1px solid var(--mantine-color-${color}-4)`, borderRadius: 8 }}>
            <Group gap="xs" wrap="nowrap" align="flex-start">
              <Box style={{ minWidth: 0, flex: 1 }}>
                <Text size={FS.meta}>
                  <b>{failed ? `Restore into ${what} failed` : `Restored into ${what}`}</b>
                  {' '}{relTime(r.finishedAt!)}, from the backup of {absTime(r.backupStartedAt)}.
                  {!failed && r.createdDatabaseId && <>{' '}<Anchor component={Link} to={`/databases/${r.createdDatabaseId}`} size={FS.meta}>Open it</Anchor></>}
                </Text>
                {failed && <Text size={FS.micro} c="rose" style={{ overflowWrap: 'anywhere' }}>{r.error}</Text>}
                {!failed && r.warnings > 0 && (
                  <Text size={FS.micro} c="dimmed" style={{ overflowWrap: 'anywhere' }}>
                    {r.warnings} {r.warnings === 1 ? 'statement' : 'statements'} could not be applied, so something may be missing{r.detail ? `: ${r.detail}` : '.'}
                  </Text>
                )}
              </Box>
              <ActionIcon variant="subtle" size="sm" aria-label="Hide" onClick={() => setHidden((h) => [...h, r.id])}><IconX size={12} /></ActionIcon>
            </Group>
          </Box>
        )
      })}
    </>
  )
}
