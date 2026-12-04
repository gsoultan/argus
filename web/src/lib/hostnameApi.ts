import { send } from '~/lib/live'
import type { Asset } from '~/types/domain'

/*
 * Changing a Linux server's own hostname from its Settings tab, through its
 * agent (internal/control/hostname_routes.go). Here rather than in live.ts,
 * which every page loads. Live only: a hostname is the server's, and the
 * fixture has no server to ask.
 */

export interface HostsLine {
  /** The line as it is; absent for a line the change adds. */
  before?: string
  after: string
}

export interface HostnameServer {
  ok: boolean
  error?: string
  /** The server's hostname before the change. */
  before?: string
  /** The running hostname once a change has run. */
  after?: string
  /** "hostnamectl", or "/etc/hostname" where hostnamed is not running. */
  tool?: string
  hosts?: HostsLine[]
  /** The cloud-init drop-in written; absent when cloud-init is not installed. */
  cloudInit?: string
  /** A part that did not take on a server that was renamed. */
  warning?: string
  commands?: string[]
}

export interface HostnameAnswer {
  state: 'ok' | 'offline' | 'unsupported' | 'failed'
  error?: string
  server: HostnameServer
  /** The server's name in Argus afterwards, when it is renamed there too. */
  argusName: string
  /** Why the server cannot take that name in Argus. */
  argusTaken?: string
  /** The name its agent goes on reporting under. */
  agentName: string
  /** An alias dropped because it only repeated the old name. */
  aliasCleared?: string
  /** Renaming it in Argus failed after the server itself was renamed. */
  argusError?: string
  asset?: Asset
}

const base = (assetId: string) => `/api/v1/assets/${encodeURIComponent(assetId)}/hostname`

export async function planHostname(assetId: string, name: string): Promise<HostnameAnswer> {
  return send('POST', `${base(assetId)}/plan`, { name })
}

export async function changeHostname(assetId: string, v: { name: string; expect: string; keepArgusName: boolean }): Promise<HostnameAnswer> {
  return send('POST', base(assetId), v)
}

/**
 * Why name cannot be a hostname, or undefined. The same rules as the control
 * plane's (tunnel.ValidHostname), so the person hears it while typing; the
 * control plane and the agent check again.
 */
export function hostnameProblem(name: string): string | undefined {
  if (name === '') return undefined
  if (name.length > 64) return 'At most 64 characters, the longest Linux keeps.'
  if (name !== name.toLowerCase()) return 'Use lower case.'
  if (name.startsWith('localhost')) return 'localhost names the machine itself on every server.'
  const labels = name.split('.')
  for (const l of labels) {
    if (l === '') return 'No leading, trailing or double dots.'
    if (l.length > 63) return 'Each part between dots is at most 63 characters.'
    if (!/^[a-z0-9-]+$/.test(l)) return 'Only letters a to z, digits, hyphens and dots.'
    if (l.startsWith('-') || l.endsWith('-')) return 'A part cannot start or end with a hyphen.'
  }
  if (/^[0-9]+$/.test(labels[labels.length - 1]!)) return 'It cannot end in a number-only part, which reads as an IP address.'
  return undefined
}

/** Whether this asset's hostname may be changed from the console at all. */
export function hostnameChangeable(asset: Asset): boolean {
  return asset.kind !== 'android' && asset.protocol !== 'rdp' && !/windows/i.test(asset.os) && !asset.controlHost
}
