import { firewallLabel, firewallLines, privateNetworks, type PlanStep, type Reach, type ReachView } from '~/lib/redisManage'

/*
Which machines can connect to a SQL Server, as the agent reports it, and
the plan of what a choice changes: on Linux, network.ipaddress in
/var/opt/mssql/mssql.conf, the server's firewall, and a restart, since
sqlservr reads it only when it starts. On Windows the addresses live in the
registry and stay as they are (firewallOnly): only Windows Firewall changes.

network.ipaddress takes one address: a list stops SQL Server starting. So
there are two settings, the loopback or every address, and the firewall
chooses the machines. SQL logins are not tied to a machine, so any enabled
login may sign in from wherever the port is reachable.
*/

export interface MSSQLNetworkData extends ReachView {
  /** The addresses sqlservr listens on now, "*" for every one. */
  bind: string
  /** network.ipaddress at the next start, "*" when unset. */
  next: string
  pendingRestart: boolean
  version: string
  listOK: boolean
  ssl: boolean
  forceEncryption: boolean
  windowsOnly?: boolean
  remoteUsers?: string[]
  noPassRemote?: string[]
  keptIn?: string
  clients: number
  remote: number
  /** Why Argus cannot change this here (Windows, a container), or absent. */
  unchangeable?: string
  /** Why only the firewall changes here (Windows), or absent. */
  firewallOnly?: string
  reach: Reach
  host: string
  service?: string
}

const every = (b: string) => b === '*' || b === '' || b === '0.0.0.0' || b === '::'

/** network.ipaddress for a choice, as tunnel.MSSQLIPFor writes it ("*" for unset). */
export function mssqlIPFor(reach: Reach): string {
  return reach === 'local' ? '127.0.0.1' : '*'
}

export function mssqlReachPlan(n: MSSQLNetworkData, reach: Reach, sources: string[], restart: boolean): { steps: PlanStep[]; blocked: string | null } {
  const steps: PlanStep[] = []
  const host = n.host || 'this server'
  let blocked: string | null = null
  const block = (why: string) => { blocked ??= why }
  const sent = reach === 'network' ? privateNetworks(n) : reach === 'selected' ? sources : []
  const ip = mssqlIPFor(reach)

  if (n.unchangeable) block(n.unchangeable)
  if (reach !== 'local' && n.firewallError) block(`the firewall could not be read: ${n.firewallError}`)
  if (reach === 'network') block('SQL Server listens on one address or on every one, so it cannot keep the loopback and add another; choose selected machines')
  if (reach === 'selected' && sources.length === 0) block('add at least one machine')

  const key = (b: string) => (every(b) ? '*' : b)
  if (n.firewallOnly) {
    if (key(ip) !== key(n.bind)) {
      block(n.firewallOnly)
      steps.push({ state: 'blocked', title: `SQL Server listens on ${every(n.bind) ? 'every address' : n.bind}`,
        detail: `This needs it to listen on ${every(ip) ? 'every address' : ip}. ${n.firewallOnly}.` })
    } else {
      steps.push({ state: 'ok', title: `SQL Server already listens on ${every(ip) ? 'every address' : ip}`,
        detail: 'Set in SQL Server Configuration Manager; Argus leaves it as it is.' })
    }
  }
  const changes = !n.firewallOnly && key(ip) !== key(n.next)
  if (!n.firewallOnly) steps.push(changes
    ? { state: 'change', title: reach === 'local' ? `Listen on ${host} only (127.0.0.1)` : 'Listen on every address',
      detail: `Kept for the next start in ${n.keptIn ?? 'mssql.conf'}.`,
      diff: { from: every(n.next) ? 'network.ipaddress unset' : `network.ipaddress = ${n.next}`, to: every(ip) ? 'network.ipaddress unset' : `network.ipaddress = ${ip}` } }
    : { state: 'ok', title: `SQL Server already listens on ${every(ip) ? 'every address' : ip}${n.pendingRestart ? ' from its next start' : ''}` })

  if (reach !== 'local') {
    const logins = n.remoteUsers ?? []
    if ((n.noPassRemote?.length ?? 0) > 0) {
      block(`${n.noPassRemote!.join(', ')} can sign in with no password`)
      steps.push({ state: 'blocked', title: 'A login needs no password', detail: `${n.noPassRemote!.join(', ')} may sign in with none. Give it a password, or disable it, first.` })
    } else if (n.windowsOnly) {
      steps.push({ state: 'ok', title: 'Windows and Active Directory sign-ins only', detail: 'No SQL login can sign in, from here or elsewhere.' })
    } else if (logins.length) {
      steps.push({ state: logins.includes('sa') ? 'warn' : 'ok', title: `${logins.length} SQL login${logins.length === 1 ? '' : 's'} may sign in from any machine that reaches the port`,
        detail: logins.includes('sa') ? `${logins.join(', ')}. sa is enabled: it is the name every attacker tries first, so disable it or rename it.` : logins.join(', ') })
    }
    if (reach === 'any' && !n.forceEncryption) steps.push({ state: 'warn', title: 'Encryption is not forced', detail: 'A client that does not ask for encryption sends its queries in the clear. Set network.forceencryption to 1 on the server.' })
  }

  const fw = n.firewall
  const lines = firewallLines(n, reach, sent)
  if (!fw || !n.firewallActive) {
    if (reach === 'selected') {
      block('no firewall is on, so SQL Server cannot be limited to selected machines')
      steps.push({ state: 'blocked', title: 'No firewall is on', detail: `SQL Server listens on one address or on every one, so the firewall is what chooses machines. Argus changes ufw, firewalld or Windows Firewall and never turns one on, since that can cut off SSH or Remote Desktop. Turn one on on ${host} first.` })
    } else {
      steps.push({ state: 'skip', title: 'No firewall is on', detail: reach === 'local' ? undefined : 'Nothing on this server limits who reaches the port; logins and passwords do.' })
    }
  } else if (reach === 'selected' && n.firewallOpenToAll) {
    block('a firewall rule Argus did not add already lets everyone in')
    steps.push({ state: 'blocked', title: 'A rule already lets everyone in', detail: `Remove it on the server first: ${(n.firewallOthers ?? []).join('; ')}` })
  } else if (lines.length) {
    steps.push({ state: 'change', title: `Firewall on ${host} (${firewallLabel(fw)})`, lines,
      detail: reach === 'local' ? 'Only the rules Argus added are removed.' : reach === 'any' ? 'Lets everyone reach the port.' : 'Lets these in and refuses the port to everyone else.' })
  } else {
    steps.push({ state: 'ok', title: `Firewall on ${host} (${firewallLabel(fw)}): nothing to change` })
  }

  // On Windows nothing SQL Server reads changes, so it is not restarted.
  if (!n.firewallOnly && (changes || n.pendingRestart)) {
    if (!restart) steps.push({ state: 'warn', title: 'Not restarted', detail: 'SQL Server keeps listening as it does now until it is restarted on the server.' })
    else steps.push({ state: 'change', title: `Restart ${n.service || 'mssql-server.service'}`, detail: `SQL Server reads network.ipaddress only when it starts, which takes it some seconds. Ends every open connection, ${n.clients} now, this console’s included.` })
  } else {
    steps.push({ state: 'ok', title: 'No restart' })
  }
  return { steps, blocked }
}

export function mssqlNowText(n: MSSQLNetworkData): { tone: string; text: string } {
  const host = n.host || 'this server'
  const src = n.firewallSources ?? []
  const wait = n.pendingRestart ? ` From its next start it listens on ${every(n.next) ? 'every address' : n.next}.` : ''
  switch (n.reach) {
    case 'local': return { tone: 'amber', text: `Only programs on ${host} can connect. SQL Server listens on ${n.bind}, so other machines get “connection refused”.${wait}` }
    case 'selected': return { tone: 'teal', text: `${src.length} selected machine${src.length === 1 ? '' : 's'} can connect: ${src.join(', ')}.${wait}` }
    case 'network': return { tone: 'azure', text: `SQL Server listens on ${n.bind}, so machines on that network can connect.${wait}` }
    default: return { tone: 'rose', text: `SQL Server listens on every address of ${host}${n.firewallActive ? '' : ', and no firewall here narrows it'}.${wait}` }
  }
}
