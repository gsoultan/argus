import { useState } from 'react'
import {
  Alert, Badge, Button, Grid, Group, Modal, NumberInput, PasswordInput, Select, Skeleton, Stack, Switch, Table, Text, TextInput,
  ThemeIcon, Tooltip,
} from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { IconAlertTriangle, IconBucket, IconCheck, IconFolderShare, IconPencil, IconPlus, IconServer2, IconTrash } from '@tabler/icons-react'
import { SectionCard } from '~/components/page'
import { absTime } from '~/components/primitives'
import {
  PROVIDERS, backupTargetsQuery, emptyTarget, inputOf, providerDefaults, samePlace, testBackupTarget, useDeleteBackupTarget,
  useSaveBackupTarget, whereOf, type BackupTarget, type TargetInput, type TargetProvider,
} from '~/lib/backupTargets'
import { isConfigured } from '~/lib/live'
import { notifyError, notifyOk, run } from '~/lib/notify'
import { FS } from '~/theme'

const label = (p: TargetProvider) => PROVIDERS.find((x) => x.value === p)?.label ?? p

/**
 * Settings › Backup destinations: the organization's own S3-compatible
 * buckets (Amazon S3, Cloudflare R2, MinIO, Synology) and SMB shares that a
 * database backup can be sent to instead of the control plane's storage.
 * Each is checked by writing, reading back and deleting a file before it is
 * saved, because a destination that cannot take a file fails every backup
 * sent there.
 */
export function BackupDestinations({ canEdit }: { canEdit: boolean }) {
  const { data, isLoading, error } = useQuery(backupTargetsQuery())
  const [editing, setEditing] = useState<BackupTarget | 'new' | null>(null)
  const del = useDeleteBackupTarget()

  if (!isConfigured()) {
    return <Alert color="slate"><Text size={FS.body}>Backup destinations are kept by a control plane. Connect this console to Argus to add one.</Text></Alert>
  }
  if (isLoading) return <Skeleton h={200} />
  if (error) return <Alert color="rose">{(error as Error).message}</Alert>
  const list = data ?? []

  return (
    <>
      <SectionCard title="Backup destinations" icon={IconBucket} flush={list.length > 0}
        description="Where database backups can go besides the database's own server: a bucket on Amazon S3, Cloudflare R2, MinIO or a Synology, or an SMB share on a NAS or Windows file server. Pick one in a database's backup settings or when backing up now. Files are encrypted before they leave the server, so the destination holds only ciphertext; a server sends its backup straight to a bucket it can reach, through links the control plane signs, or to a share set to take backups from the servers, and through the control plane otherwise, which passes it on as it arrives and keeps nothing on its own disk. The key or password never reaches a database server."
        action={canEdit && <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEditing('new')}>Add destination</Button>}>
        {list.length === 0 ? (
          <Text size={FS.meta} c="dimmed">
            None yet. Backups go to the database's server, or to the control plane's storage.{canEdit ? ' Add a bucket or share to keep them somewhere of your own.' : ''}
          </Text>
        ) : (
          <Table.ScrollContainer minWidth={640}>
            <Table verticalSpacing="xs" fz={FS.meta}>
              <Table.Thead>
                <Table.Tr><Table.Th>Destination</Table.Th><Table.Th>Where</Table.Th><Table.Th>In use</Table.Th><Table.Th>Last check</Table.Th><Table.Th /></Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {list.map((t) => (
                  <Table.Tr key={t.id}>
                    <Table.Td>
                      <Group gap="xs" wrap="nowrap">
                        <ThemeIcon size="sm" variant="light" color={t.kind === 'smb' ? 'grape' : 'azure'}>
                          {t.kind === 'smb' ? <IconFolderShare size={12} /> : <IconBucket size={12} />}
                        </ThemeIcon>
                        <Stack gap={0}>
                          <Text fw={600} size={FS.body}>{t.name}</Text>
                          <Text size={FS.micro} c="dimmed">{label(t.provider)} · signs in as {t.accessKey}{t.domain ? ` (${t.domain})` : ''}</Text>
                        </Stack>
                      </Group>
                    </Table.Td>
                    <Table.Td><Text size={FS.meta} ff="monospace">{whereOf(t)}</Text></Table.Td>
                    <Table.Td>
                      <Text size={FS.meta}>{t.backups} backup{t.backups === 1 ? '' : 's'}</Text>
                      <Text size={FS.micro} c="dimmed">{t.schedules} schedule{t.schedules === 1 ? '' : 's'} send{t.schedules === 1 ? 's' : ''} here</Text>
                    </Table.Td>
                    <Table.Td>
                      {t.checkError
                        ? <Tooltip label={t.checkError} multiline w={320} withArrow><Badge size="sm" color="rose" variant="light" leftSection={<IconAlertTriangle size={10} />}>failed</Badge></Tooltip>
                        : <Badge size="sm" color="teal" variant="light" leftSection={<IconCheck size={10} />}>works</Badge>}
                      {t.checkedAt && <Text size={FS.micro} c="dimmed">{absTime(t.checkedAt)}</Text>}
                    </Table.Td>
                    <Table.Td>
                      {canEdit && (
                        <Group gap={4} justify="flex-end" wrap="nowrap">
                          <Button size="compact-xs" variant="default" leftSection={<IconPencil size={12} />} onClick={() => setEditing(t)}>Edit</Button>
                          <Tooltip withArrow multiline w={260} disabled={t.backups === 0 && t.schedules === 0}
                            label={t.backups > 0 ? 'Backups are kept here. Delete them, or let retention remove them, first.' : 'A schedule sends its backups here. Point it somewhere else first.'}>
                            <Button size="compact-xs" variant="subtle" color="rose" leftSection={<IconTrash size={12} />}
                              disabled={t.backups > 0 || t.schedules > 0} loading={del.isPending && del.variables === t.id}
                              onClick={() => void run(() => del.mutateAsync(t.id),
                                { failure: 'Not deleted', success: ['Destination deleted', `${t.name} is no longer offered for backups.`] })}>
                              Delete
                            </Button>
                          </Tooltip>
                        </Group>
                      )}
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        )}
      </SectionCard>
      <Text size={FS.micro} c="dimmed">
        Give Argus a key or account that can write, read and delete in this one bucket or folder: retention deletes backups past their keep, and a restore reads them back.
      </Text>
      {editing && <TargetForm target={editing === 'new' ? undefined : editing} onClose={() => setEditing(null)} />}
    </>
  )
}

/** Add or change one destination. Saving checks it first. */
export function TargetForm({ target, onClose }: { target?: BackupTarget; onClose: () => void }) {
  const [f, setF] = useState<TargetInput>(() => (target ? inputOf(target) : emptyTarget()))
  const [testing, setTesting] = useState(false)
  const save = useSaveBackupTarget()
  const set = (p: Partial<TargetInput>) => setF((cur) => ({ ...cur, ...p }))
  const smb = f.kind === 'smb'
  const provider = PROVIDERS.find((p) => p.value === f.provider) ?? PROVIDERS[0]!
  // A destination holding backups keeps its place: the server refuses a move.
  const fixed = Boolean(target && target.backups > 0)
  const moved = target ? !samePlace(f, inputOf(target)) : false
  const keepsSecret = Boolean(target?.secretSet) && !moved && f.accessKey === target?.accessKey
  const ready = f.name.trim() !== '' && f.endpoint.trim() !== '' && f.bucket.trim() !== '' && f.accessKey.trim() !== '' &&
    (Boolean(f.secret) || keepsSecret) && !(fixed && moved)
  const test = async () => {
    setTesting(true)
    try {
      await testBackupTarget(f, target?.id)
      notifyOk('It works', `Argus wrote a file to ${whereOf(f)}, read it back and deleted it.`)
    } catch (err) {
      notifyError('It did not work', err)
    } finally {
      setTesting(false)
    }
  }
  const submit = () => void run(async () => {
    await save.mutateAsync({ id: target?.id, input: f })
    onClose()
  }, { failure: 'Not saved', success: ['Destination saved', `${f.name} works and can be picked for backups.`] })

  return (
    <Modal opened onClose={onClose} title={target ? `Change ${target.name}` : 'Add a backup destination'} size="lg" centered>
      <Stack gap="sm">
        <Select label="Service" allowDeselect={false} disabled={fixed}
          data={PROVIDERS.map((p) => ({ value: p.value, label: p.label }))} value={f.provider}
          onChange={(v) => v && set({ ...providerDefaults(v as TargetProvider), ...(((v === 'smb') !== smb) ? { secret: '', accessKey: '' } : {}) })} />
        <Text size={FS.micro} c="dimmed">{provider.hint}</Text>
        {fixed && (
          <Alert color="azure" variant="light" p="xs">
            <Text size={FS.micro}>{target!.backups} backup{target!.backups === 1 ? ' is' : 's are'} kept here, so where it is stays as it is. The name and the key or password can change. To send backups somewhere else, add a new destination.</Text>
          </Alert>
        )}
        <TextInput label="Name" placeholder={smb ? 'Office NAS' : 'Offsite bucket'} value={f.name} maxLength={80}
          onChange={(e) => set({ name: e.currentTarget.value })} />
        <Grid gap="xs">
          <Grid.Col span={{ base: 12, sm: smb ? 8 : 8 }}>
            <TextInput label={smb ? 'Server' : 'Endpoint'} placeholder={provider.endpoint} value={f.endpoint} disabled={fixed}
              description={smb ? 'Its name or address, without \\\\ in front.' : 'Host name, with a port if it needs one; no https:// in front.'}
              onChange={(e) => set({ endpoint: e.currentTarget.value.trim().replace(/^https?:\/\//, '').replace(/^\\\\/, '') })} />
          </Grid.Col>
          <Grid.Col span={{ base: 12, sm: 4 }}>
            {smb
              ? <NumberInput label="Port" value={f.port || 445} min={1} max={65535} disabled={fixed} onChange={(v) => set({ port: Number(v) || 445 })} />
              : <TextInput label="Region" value={f.region} placeholder={f.provider === 'r2' ? 'auto' : f.provider === 'aws' ? 'us-east-1' : 'optional'}
                onChange={(e) => set({ region: e.currentTarget.value })} />}
          </Grid.Col>
          <Grid.Col span={{ base: 12, sm: 6 }}>
            <TextInput label={smb ? 'Share' : 'Bucket'} placeholder={smb ? 'backups' : 'argus-backups'} value={f.bucket} disabled={fixed}
              description={smb ? 'The shared folder\'s name alone.' : 'It must exist, or the key must be allowed to make it.'}
              onChange={(e) => set({ bucket: e.currentTarget.value })} />
          </Grid.Col>
          <Grid.Col span={{ base: 12, sm: 6 }}>
            <TextInput label="Folder" placeholder="argus" value={f.folder} disabled={fixed}
              description="Backups go under it, in a folder per database."
              onChange={(e) => set({ folder: e.currentTarget.value })} />
          </Grid.Col>
          <Grid.Col span={{ base: 12, sm: smb ? 4 : 6 }}>
            <TextInput label={smb ? 'Account' : 'Access key id'} value={f.accessKey} autoComplete="off"
              onChange={(e) => set({ accessKey: e.currentTarget.value })} />
          </Grid.Col>
          {smb && (
            <Grid.Col span={{ base: 12, sm: 3 }}>
              <TextInput label="Domain" placeholder="optional" value={f.domain} autoComplete="off"
                onChange={(e) => set({ domain: e.currentTarget.value })} />
            </Grid.Col>
          )}
          <Grid.Col span={{ base: 12, sm: smb ? 5 : 6 }}>
            <PasswordInput label={smb ? 'Password' : 'Secret access key'} value={f.secret ?? ''} autoComplete="new-password"
              placeholder={keepsSecret ? 'saved; type to replace' : ''}
              onChange={(e) => set({ secret: e.currentTarget.value })} />
          </Grid.Col>
        </Grid>
        {!smb && f.provider !== 'aws' && f.provider !== 'r2' && (
          <Switch size="xs" label="TLS (https)" checked={f.useSSL} onChange={(e) => set({ useSSL: e.currentTarget.checked })} />
        )}
        {smb && (
          <Switch size="xs" label="Let servers write to it themselves" checked={f.direct ?? false}
            description="A backup goes straight from the database's server to the share when it can reach it, not through the control plane. The control plane signs the server in, and the password stays here. While a copy runs, that server can do on the share whatever this account can, so use an account that reaches only the backup folder."
            onChange={(e) => set({ direct: e.currentTarget.checked })} />
        )}
        <Group gap={6} wrap="nowrap">
          {smb ? <IconFolderShare size={14} /> : <IconServer2 size={14} />}
          <Text size={FS.micro} ff="monospace">{f.endpoint && f.bucket ? whereOf(f) : 'Fill in the place above.'}</Text>
        </Group>
        <Group justify="space-between">
          <Group gap="xs">
            <Button onClick={submit} loading={save.isPending} disabled={!ready}>Check and save</Button>
            <Button variant="default" onClick={() => void test()} loading={testing} disabled={!ready}>Check only</Button>
          </Group>
          <Button variant="subtle" color="slate" onClick={onClose}>Cancel</Button>
        </Group>
        <Text size={FS.micro} c="dimmed">The check writes a small file, reads it back and deletes it, so a key that cannot delete is found now rather than when retention runs.</Text>
      </Stack>
    </Modal>
  )
}
