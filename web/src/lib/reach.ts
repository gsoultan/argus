import type { Asset } from '~/types/domain'

/**
 * A server's status and names, in a module of their own: Home's fleet map
 * needs them, and importing them from myservers pulled the whole server-card
 * module into the first visit.
 */

/**
 * Whether a server is worth trying, in words someone without the vocabulary can
 * act on. This is the one source of every server status the console shows:
 * the Assets cards and table, a server's header and Overview, its Agent tab,
 * the Connect drawer, and (through agentLinkOf) the database and broker
 * pages. Each of those used to decide for itself, from different fields, so a
 * server could read Online in its header while Connect said it was offline.
 *
 * Built from what the console was last told, never from a probe, so every label
 * is a statement about the last check rather than a promise about the next
 * connect -- the card says when that check was. Only `blocked` stops the
 * Connect button, because it is the one case Argus itself refuses: SSH to a
 * server whose host key no longer matches the pin.
 *
 * The agent tells the control plane two separate things: a heartbeat (an
 * HTTPS report every few seconds, which sets agentState and agentLastSeenAt)
 * and a tunnel (the held connection every session, terminal, desktop or
 * database, opens through). They fail separately. When the tunnel drops and
 * the heartbeat carries on -- the agent restarting its tunnel, a proxy
 * cutting long-lived connections -- the server is `reconnecting`: heard from
 * just now, and still nothing can open on it. Calling that Online is what
 * sent people to a Connect drawer that said offline.
 *
 * Online needs the tunnel. A heartbeat alone counts only when the control
 * plane is too old to say whether a tunnel is held (tunnelConnected absent).
 * `health` alone is not a live signal: it is written as "reachable" when an
 * asset is added and nothing probes it after, so trusting it showed every
 * server online, including ones switched off. A host with no agent has
 * nothing that reports on it, so it is `unknown` rather than a guess either
 * way.
 */
export type Reach = 'online' | 'slow' | 'reconnecting' | 'offline' | 'blocked' | 'unknown'

export function reachOf(a: Asset): Reach {
  if (a.protocol !== 'rdp' && a.hostKeyState === 'changed') return 'blocked'
  // A connected agent tunnel is how every session opens, terminal or desktop,
  // so it counts as reachable on its own.
  if (a.tunnelConnected === true) return 'online'
  if (a.health === 'unreachable') return 'offline'
  if (a.agentState === 'healthy') {
    if (a.tunnelConnected === false) return 'reconnecting'
    return a.health === 'degraded' ? 'slow' : 'online'
  }
  if (a.agentState === 'stale') return 'offline'
  return 'unknown'
}

/** Whether a reach counts toward "Online" in the filters and counts. */
export function isUp(r: Reach): boolean {
  return r === 'online' || r === 'slow'
}

/**
 * The one set of words for whether a server answers, the same on Home, the
 * Assets list, a server's page and the Connect drawer: Online (online or
 * slow), Reconnecting (its agent checks in but its tunnel is down, so nothing
 * opens yet), Offline (its agent went silent, it was found unreachable, or no
 * agent ever reported from it) and Blocked (its identity changed).
 *
 * There used to be a fifth, "No agent", for a server no agent ever reported
 * from. Every asset added from the console installs its agent first, so the
 * word only ever met people as a puzzle: it is Offline now, and the reason is
 * said beside it (see offlineReason). Home's counts come from the control
 * plane by the same rules; see internal/control/home_snapshot.go.
 */
export type Answer = 'online' | 'reconnecting' | 'down' | 'blocked'

export const ANSWERS: readonly Answer[] = ['online', 'reconnecting', 'down', 'blocked']

export function answerOf(a: Asset): Answer {
  return ({
    online: 'online', slow: 'online', reconnecting: 'reconnecting',
    offline: 'down', unknown: 'down', blocked: 'blocked',
  } as const)[reachOf(a)]
}

/** ?status= as a link writes it; the retired "noagent" is Offline now. */
export function parseAnswer(v: unknown): Answer | undefined {
  if (v === 'noagent') return 'down'
  return typeof v === 'string' && (ANSWERS as readonly string[]).includes(v) ? (v as Answer) : undefined
}

export const ANSWER_LABEL: Record<Answer, string> = {
  online: 'Online',
  reconnecting: 'Reconnecting',
  down: 'Offline',
  blocked: 'Blocked',
}

/** The colour each answer is drawn in, wherever it is drawn. */
export const ANSWER_COLOR: Record<Answer, string> = {
  online: 'teal',
  reconnecting: 'amber',
  down: 'rose',
  blocked: 'rose',
}

/** The word a server's status badge, Overview tile and Agent tab all use. */
export const REACH_LABEL: Record<Reach, string> = {
  online: ANSWER_LABEL.online,
  slow: 'Slow',
  reconnecting: ANSWER_LABEL.reconnecting,
  offline: ANSWER_LABEL.down,
  unknown: ANSWER_LABEL.down,
  blocked: ANSWER_LABEL.blocked,
}

/**
 * Why an asset is not online, in a few words: that its agent checks in but
 * its tunnel is down, how long since its agent was last heard from, or that
 * no agent ever reported from it. Undefined when it is online or blocked.
 */
export function offlineReason(a: Asset, rel: (iso: string) => string): string | undefined {
  const r = reachOf(a)
  if (r === 'unknown') return 'Agent never reported'
  if (r === 'reconnecting') return 'Tunnel down'
  if (r !== 'offline') return undefined
  return a.agentLastSeenAt ? `Last seen ${rel(a.agentLastSeenAt)}` : 'Not reachable'
}

/**
 * Whether a session can open on it now: the same test the Connect drawer
 * applies, so nothing offers a Connect that the drawer then refuses.
 */
export function canOpenNow(a: Asset): boolean {
  return a.tunnelConnected === true
}

/**
 * The state of the agent a database or broker is reached through, in the
 * same words its server shows: `connected` (Online), `reconnecting` (checks
 * in, tunnel down) or `offline`. Only `connected` can run anything.
 */
export type AgentLink = 'connected' | 'reconnecting' | 'offline'

export function agentLinkOf(x: { tunnelConnected?: boolean; agentState?: Asset['agentState'] }): AgentLink {
  if (x.tunnelConnected) return 'connected'
  if (x.agentState !== 'healthy') return 'offline'
  // A control plane too old to report the tunnel: the heartbeat is all there is.
  return x.tunnelConnected === undefined ? 'connected' : 'reconnecting'
}

export const AGENT_LINK_LABEL: Record<AgentLink, string> = {
  connected: 'connected',
  reconnecting: 'reconnecting',
  offline: 'offline',
}

export const AGENT_LINK_COLOR: Record<AgentLink, string> = {
  connected: 'teal',
  reconnecting: 'amber',
  offline: 'rose',
}

/**
 * Why nothing can run through a server's agent, as one sentence for a
 * disabled button's title or an alert. Undefined when it is connected.
 */
export function agentDownSentence(x: { hostname: string; tunnelConnected?: boolean; agentState?: Asset['agentState'] }): string | undefined {
  switch (agentLinkOf(x)) {
    case 'connected': return undefined
    case 'reconnecting': return `The agent on ${x.hostname} is reconnecting, so nothing can run there yet. Try again in a minute.`
    case 'offline': return `The agent on ${x.hostname} is offline, so nothing can run there.`
  }
}

/**
 * "Android", "Windows" or "Linux", which is the distinction a person picking
 * a server makes. A device says so in its kind; a server is told apart by
 * how it opens and what it reports.
 */
export function kindOf(a: Asset): 'windows' | 'linux' | 'android' {
  if (a.kind === 'android') return 'android'
  return a.protocol === 'rdp' || /windows/i.test(a.os) ? 'windows' : 'linux'
}

/**
 * What a host that checked in and is not yet added is, from the OS its agent
 * reports: the Argus app says "Android …", so finishing adding it offers a
 * device's choices rather than a server's.
 */
export function kindOfHost(h: { os?: string }): 'android' | undefined {
  return /android/i.test(h.os ?? '') ? 'android' : undefined
}

/** Whether this is an Android device driven through the Argus app on it. */
export function isDevice(a: Asset | undefined): boolean {
  return a?.kind === 'android'
}

/** The part of the hostname people say out loud. */
export function shortName(hostname: string): string {
  return hostname.split('.')[0] ?? hostname
}

