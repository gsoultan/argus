import { useState } from 'react'
import { Alert, Box, Button, Card, Checkbox, Code, Group, Modal, Stack, Table, Text, TextInput } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { IconAlertTriangle, IconCursorText, IconInfoCircle } from '@tabler/icons-react'
import { AssetDialogTitle, Mono } from '~/components/primitives'
import { changeHostname, hostnameProblem, planHostname, type HostnameAnswer } from '~/lib/hostnameApi'
import { assetName } from '~/lib/assetType'
import { notifyError, notifyOk, notifyWarn } from '~/lib/notify'
import { FS, INK, SP } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * The server's own hostname, changed the way an administrator would at its
 * shell: hostnamectl, the lines of /etc/hosts that name it, and cloud-init
 * told to keep it. The agent keeps the name it was enrolled under, so
 * nothing disconnects; the server is renamed in Argus to match unless the
 * person says not to. Linux servers only (hostnameChangeable).
 */
export function HostnameCard({ asset }: { asset: Asset }) {
  const [open, setOpen] = useState(false)
  const connected = asset.tunnelConnected === true
  return (
    <Card padding="md">
      <Group justify="space-between" wrap="wrap" gap="md">
        <Text size={FS.body} lh={1.5} style={{ flex: '1 1 260px' }}>
          Renames the server itself: its static hostname, the lines in /etc/hosts that name it, and
          cloud-init where it is installed, so the name survives a reboot. Its agent keeps reporting as{' '}
          <Mono>{asset.agentHostname || asset.hostname}</Mono>, so nothing disconnects.
        </Text>
        <Button variant="default" leftSection={<IconCursorText size={16} />} disabled={!connected} onClick={() => setOpen(true)}>
          Change hostname
        </Button>
      </Group>
      {!connected && (
        <Text size={FS.micro} c="dimmed" mt={SP.cozy}>
          The agent is not connected right now. The hostname is changed through it, so this waits until it is.
        </Text>
      )}
      {open && <HostnameDialog asset={asset} onClose={() => setOpen(false)} />}
    </Card>
  )
}

function HostnameDialog({ asset, onClose }: { asset: Asset; onClose: () => void }) {
  const qc = useQueryClient()
  const [name, setName] = useState('')
  const [plan, setPlan] = useState<HostnameAnswer>()
  const [planned, setPlanned] = useState('')
  const [keepArgusName, setKeep] = useState(false)
  const [busy, setBusy] = useState<'plan' | 'change'>()
  const [failure, setFailure] = useState<string>()
  const typed = name.trim()
  const problem = hostnameProblem(typed)
  const fresh = plan !== undefined && planned === typed && plan.state === 'ok'
  const taken = fresh ? plan.argusTaken : undefined
  const renamesInArgus = fresh && !keepArgusName && !taken && plan.argusName.toLowerCase() !== asset.hostname.toLowerCase()

  const check = async () => {
    setBusy('plan')
    setFailure(undefined)
    try {
      const p = await planHostname(asset.id, typed)
      setPlan(p)
      setPlanned(typed)
      setKeep(Boolean(p.argusTaken))
      if (p.state !== 'ok') setFailure(p.error)
    } catch (err) {
      setFailure(err instanceof Error ? err.message : 'The control plane did not answer.')
    } finally {
      setBusy(undefined)
    }
  }

  const change = async () => {
    if (!fresh) return
    setBusy('change')
    setFailure(undefined)
    try {
      const r = await changeHostname(asset.id, { name: typed, expect: plan.server.before ?? '', keepArgusName: keepArgusName || Boolean(taken) })
      if (r.state !== 'ok') {
        // Nothing changed on the server: the dialog stays, saying why.
        setFailure(r.error)
        return
      }
      void qc.invalidateQueries({ queryKey: ['assets'] })
      void qc.invalidateQueries({ queryKey: ['asset'] })
      const server = `${r.server.before} is now ${r.server.after} on the server.`
      if (r.argusError) {
        notifyWarn('Renamed on the server only', `${server} Renaming it in Argus failed: ${r.argusError}`)
      } else if (r.server.warning) {
        notifyWarn('Hostname changed, with a warning', `${server} ${r.server.warning}.`)
      } else {
        notifyOk('Hostname changed', r.asset ? `${server} In Argus it is now ${r.asset.hostname}.` : server)
      }
      onClose()
    } catch (err) {
      notifyError('Hostname not changed', err)
    } finally {
      setBusy(undefined)
    }
  }

  return (
    <Modal opened onClose={onClose} size="lg"
      title={<AssetDialogTitle text={`Change the hostname of ${assetName(asset)}`} name={assetName(asset)} hostname={asset.hostname} />}>
      <Stack gap="md">
        <Group align="flex-start" gap="sm" wrap="nowrap">
          <TextInput
            style={{ flex: 1 }}
            label="New hostname"
            description="A short name like web-02, or a full one like web-02.corp.example."
            placeholder="web-02"
            value={name}
            error={problem}
            data-autofocus
            autoComplete="off"
            spellCheck={false}
            styles={{ input: { fontFamily: 'var(--mantine-font-family-monospace)' } }}
            onChange={(e) => setName(e.currentTarget.value)}
            onKeyDown={(e) => { if (e.key === 'Enter' && typed && !problem) void check() }}
          />
          <Button mt={25} variant={fresh ? 'default' : 'filled'} loading={busy === 'plan'} disabled={!typed || Boolean(problem)} onClick={() => void check()}>
            Check
          </Button>
        </Group>

        {failure && (
          <Alert color="rose" p="xs" icon={<IconAlertTriangle size={16} />} title="Nothing was changed">
            <Text size={FS.body} style={{ overflowWrap: 'anywhere' }}>{failure}</Text>
          </Alert>
        )}

        {fresh && <PlanView asset={asset} plan={plan} name={typed} />}

        {fresh && (
          <Stack gap={SP.cozy}>
            <Text size={FS.body} fw={600}>In Argus</Text>
            {taken ? (
              <Alert color="amber" p="xs" icon={<IconInfoCircle size={16} />}>
                <Text size={FS.body}>{taken}, so it keeps the name <Mono>{asset.hostname}</Mono> here.</Text>
              </Alert>
            ) : plan.argusName.toLowerCase() === asset.hostname.toLowerCase() ? (
              <Text size={FS.body} c="dimmed">Its name in Argus stays <Mono>{asset.hostname}</Mono>.</Text>
            ) : (
              <Checkbox
                checked={!keepArgusName}
                onChange={(e) => setKeep(!e.currentTarget.checked)}
                label={<Text size={FS.body}>Rename it in Argus too: <Mono>{asset.hostname}</Mono> → <Mono>{plan.argusName}</Mono></Text>}
                description="Open access requests move to the new name. Sessions and the audit log keep the name they were made under."
              />
            )}
            {renamesInArgus && plan.aliasCleared && (
              <Text size={FS.meta} c="dimmed">
                Its alias &ldquo;{plan.aliasCleared}&rdquo; only repeats the old name, so it is removed and the console shows the new hostname.
              </Text>
            )}
            <Text size={FS.meta} c="dimmed">
              Its agent keeps reporting as <Mono>{plan.agentName}</Mono>, the name it was enrolled under. The address
              Argus has for it, <Mono>{asset.address}</Mono>, stays as it is; DNS records are not changed.
            </Text>
          </Stack>
        )}

        <Group justify="space-between" gap="sm" wrap="wrap">
          <Text size={FS.micro} c="dimmed">If the server was renamed since the check, nothing is changed.</Text>
          <Group gap="sm">
            <Button variant="default" onClick={onClose}>Cancel</Button>
            <Button color="amber" data-testid="hostname-change" loading={busy === 'change'} disabled={!fresh || busy === 'plan'} onClick={() => void change()}>
              Change hostname
            </Button>
          </Group>
        </Group>
      </Stack>
    </Modal>
  )
}

function PlanView({ asset, plan, name }: { asset: Asset; plan: HostnameAnswer; name: string }) {
  const s = plan.server
  const hosts = s.hosts ?? []
  return (
    <Stack gap="sm" data-testid="hostname-plan">
      <Table withRowBorders={false} striped={false} highlightOnHover={false} verticalSpacing={2} fz="sm">
        <Table.Tbody>
          <Table.Tr>
            <Table.Td w={130} c="dimmed">On the server</Table.Td>
            <Table.Td style={{ overflowWrap: 'anywhere' }}>
              <Mono>{s.before}</Mono> → <Text span ff="monospace" fw={600} c={INK.verified}>{name}</Text>
            </Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td c="dimmed">/etc/hosts</Table.Td>
            <Table.Td>{hosts.length === 0 ? 'No change' : hosts.length === 1 ? 'One line' : `${hosts.length} lines`}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td c="dimmed">cloud-init</Table.Td>
            <Table.Td style={{ overflowWrap: 'anywhere' }}>
              {s.cloudInit ? <>Told to keep the name: <Mono>{s.cloudInit}</Mono></> : 'Not installed'}
            </Table.Td>
          </Table.Tr>
        </Table.Tbody>
      </Table>
      {hosts.length > 0 && (
        <Code block style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }} data-testid="hostname-hosts">
          {hosts.map((l) => `${l.before ? `- ${l.before}\n` : ''}+ ${l.after}`).join('\n')}
        </Code>
      )}
      {(s.commands?.length ?? 0) > 0 && (
        <Box>
          <Text size={FS.body} fw={600} mb={SP.snug}>What runs, as root, on {asset.hostname.split('.')[0]}</Text>
          <Code block style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{s.commands!.join('\n')}</Code>
        </Box>
      )}
    </Stack>
  )
}
