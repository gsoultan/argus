import type { ChainInput } from '~/workers/chain.worker'
import { NetworkError, errorText, humanizeError, noteResponse } from '~/lib/apiError'
import type { MyServer,
  AccessRequest,
  Asset,
  AssetAssignment,
  PersonOwnSetting,
  PersonServer,
  AssetInput,
  AssetKind,
  ControlMode,
  AuditEvent,
  DirectLogin,
  DirectSsh,
  ServerLoginAccounts,
  RequestableHost,
  ServerLogin,
  ServerAndroidApps,
  ServerApplications,
  ServerSystem,
  Coverage,
  DiscoveredHost,
  FleetStats,
  HomeSnapshot,
  GatewayPolicy,
  Session,
  Team,
  TeamAccess,
  TeamAssignment,
  ServerAccount,
  TemporaryPasswordOutcome,
  User,
  BackupCatalog, BackupDestination, BackupSelection, DatabaseObjects, BackupFormat, BackupKind, BackupSchedule, BackupTest, BackupsView, CheckResult, DatabaseBackup, DatabaseReplica, ReplicaPurpose, StandbyReplay, DatabaseRestore, ReadEndpoint, ReadEndpointAsk, ReadEndpointView, TestCheck,
  Database, DBAccess, DBAssignment, DBEngine, DBLabel, DBLevel, DBPolicy, DBPoolerSetup,
  StatementAsk, StatementItem, ChangeApproval,
} from '~/types/domain'

/**
 * Live control-plane client.
 *
 * The console can be run without a control plane, against a fixture, for
 * development and demonstration. So it degrades rather
 * than breaks: when no control plane is configured or reachable, the callers
 * fall back to the in-memory fixture in `api.ts`. `isLive()` is what the UI
 * uses to say which it is showing, because silently presenting demo data as
 * real is the one thing a security console must never do.
 */

// '/' means same-origin; anything else is an absolute base. Same-origin is the
// supported shape, because the session cookie depends on it.
const RAW_BASE = import.meta.env.VITE_CONTROL_URL ?? ''
export const BASE = RAW_BASE === '/' ? '' : RAW_BASE.replace(/\/$/, '')
export const TOKEN = import.meta.env.VITE_CONTROL_TOKEN ?? ''

interface RuntimeConfig { version?: string; fleetUrl?: string }

function runtimeConfig(): RuntimeConfig | undefined {
  return (globalThis as { __ARGUS__?: RuntimeConfig }).__ARGUS__
}

/**
 * Where servers reach the control plane, for the enrollment command.
 *
 * Usually the address this console was loaded from. Not behind a Cloudflare
 * Tunnel: there the console's hostname carries browsers only, agents cannot
 * enrol through it, and `console.fleet_url` names the address they can.
 */
export function fleetURL(): string {
  const configured = runtimeConfig()?.fleetUrl
  if (configured) return configured.replace(/\/$/, '')
  return isConfigured() ? `https://${controlPlaneHost()}` : ''
}

/**
 * The serving control plane's release, when it is one ("0.2.0", not "dev"),
 * so the agent it offers to install matches it.
 */
export function controlPlaneVersion(): string | undefined {
  // A build between tags is stamped by git describe, like
  // "v0.9.0-3-gabc1234-dirty". No release carries that name, so it is read as
  // the release it was built from.
  const v = runtimeConfig()
    ?.version?.trim()
    .replace(/^v/, '')
    .replace(/-dirty$/, '')
    .replace(/-\d+-g[0-9a-f]+$/, '')
  return v && /^\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$/.test(v) ? v : undefined
}

/**
 * The serving control plane's version, as the console shows it.
 *
 * The control plane is stamped at build time from the git tag (GoReleaser's
 * `{{.Version}}`, or `git describe` in scripts/build.sh), so a release reads
 * "v0.6.0" and a build between tags reads like "v0.6.0-3-gabc1234". "dev" is
 * a binary built without a tag, or the console running with no control plane.
 */
export function argusVersion(): string {
  const v = runtimeConfig()?.version?.trim()
  if (!v || v === 'dev') return 'dev'
  return /^\d/.test(v) ? `v${v}` : v
}

export function isConfigured(): boolean {
  return RAW_BASE !== ''
}

/**
 * Where a browser terminal connects: the control plane, which relays to the
 * server's own agent, which opens and records the session on the server.
 */
export function terminalEndpoint(): string {
  return `${BASE}/api/v1/terminal`
}

/** The file browser's WebSocket endpoint, on the control plane. */
export function filesEndpoint(): string {
  return `${BASE}/api/v1/files`
}

/** Where a Remote Desktop opens, through the Windows server's agent. */
export function desktopEndpoint(): string {
  return `${BASE}/api/v1/desktop`
}

/** Where a session in flight is watched, read only. */
export function watchEndpoint(sessionId: string): string {
  return `${BASE}/api/v1/sessions/${encodeURIComponent(sessionId)}/watch`
}

/**
 * An http(s) endpoint as the WebSocket URL to open, with its query.
 *
 * Relative endpoints are the same-origin deployment, resolved against the
 * page the console was loaded from.
 */
export function socketURL(endpoint: string, params: Record<string, string>): string {
  const url = new URL(endpoint, window.location.href)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  for (const [k, v] of Object.entries(params)) url.searchParams.set(k, v)
  return url.toString()
}

/**
 * What this console is pointed at, for display in the header.
 *
 * Same-origin is the supported shape, so in the usual deployment this is the
 * host the operator already typed — which is the point: it says *which*
 * deployment they are looking at, verifiably, rather than a name someone
 * configured a UI to claim.
 */
export function controlPlaneHost(): string {
  if (!isConfigured()) return ''
  if (RAW_BASE === '/') return window.location.host
  try {
    return new URL(BASE).host
  } catch {
    return BASE
  }
}

export interface Identity {
  authenticated: boolean
  /**
   * Set when the control plane could not be reached at all.
   *
   * Distinct from "not signed in": the two look identical to a user and need
   * opposite responses. Reporting an outage as a configuration problem is how
   * someone spends an afternoon on their sign-in settings because a proxy line
   * pointed at the wrong scheme.
   */
  unreachable?: boolean
  email?: string
  displayName?: string
  role?: string
  /** True when this control plane holds accounts of its own. */
  passwordEnabled?: boolean
  /** False on a fresh install, where nobody can sign in yet. */
  accountsExist?: boolean
  /**
   * True when the control plane answered but could not read its database, so
   * it cannot say whether anyone can sign in. accountsExist is absent then:
   * an outage of the database is not a fresh install.
   */
  databaseUnreadable?: boolean
  /**
   * True when accounts have existed but every one is disabled or has no
   * password. accountsExist is false, and this is still not a fresh install.
   */
  accountsDisabled?: boolean
  /** True when a fresh install is offering its /setup page. */
  setupAvailable?: boolean
  /** True when the control plane has no configuration yet and serves only /setup. */
  installing?: boolean
  /** Whether the signed-in account has a second factor. */
  mfaEnrolled?: boolean
  /**
   * True when the account's role must have a second factor and has none. The
   * control plane refuses everything but enrolment until it does, so the
   * console shows nothing else.
   */
  mfaSetupRequired?: boolean
  /** Whether this account's role is required to have a second factor at all. */
  mfaRequiredForRole?: boolean
  /**
   * True while the account is signed in with a temporary password. The
   * control plane refuses everything but changing it, so the console shows
   * only "choose your password" -- before the second step, if one is owed.
   */
  passwordChangeRequired?: boolean
  /** When that temporary password stops working. */
  temporaryPasswordExpiresAt?: string | null
  /** Whether a person added now can be emailed their first password. */
  canEmailPeople?: boolean
  /**
   * True when more than one organization shares this control plane. The
   * sign-in form never asks which: the control plane finds it from the
   * address.
   */
  multiOrg?: boolean
  /** The organization this sign-in, or this session, is in. */
  org?: Organization
  /**
   * Every organization this sign-in can switch to, this one included: the
   * ones where the same identity has an enabled account. One entry means
   * there is nothing to switch to.
   */
  orgs?: OrganizationMembership[]
  /** True when the signed-in person's password lives in another organization. */
  shared?: boolean
  /**
   * True for an owner of the default organization: the one account that may
   * list, create and disable organizations. The control plane checks it
   * again on every such request; this only draws the menu entry.
   */
  platformOwner?: boolean
  /**
   * True for one of Global's users: the people who manage Argus itself. The
   * menu offers Global to them from any organization; platformOwner is
   * true once the session is in Global. Absent from a control plane older
   * than Global, where platformOwner said the same for the default one.
   */
  superAdmin?: boolean
  /** Monitoring has something for them: every check for the fleet roles, the ones given to them for anyone else. */
  seesChecks?: boolean
}

/** An organization the signed-in person is a member of. */
export interface OrganizationMembership extends Organization {
  role: string
  /** The organization that holds their password and second factor. */
  home: boolean
  /** The organization they chose to open when they sign in. */
  signInDefault?: boolean
}

/** One organization sharing the control plane. */
export interface Organization {
  id: string
  slug: string
  name: string
  default: boolean
  /** Global: where Argus itself is managed. Never listed among the organizations. */
  global?: boolean
  createdAt?: string
  createdBy?: string
  disabledAt?: string | null
  disabledBy?: string | null
  counts?: { servers: number; people: number }
  /** Each service's switch, and what each holds there (counts only). */
  services?: OrganizationServices
}

/* ── Services ───────────────────────────────────────────────────────────── */

/**
 * What an organization has beyond Assets, which is always on. A platform
 * administrator switches each one on per organization; when one is off its
 * pages are hidden and its routes answer 404.
 */
export type ServiceName = 'databases' | 'brokers' | 'cloud' | 'secrets' | 'websites' | 'networks'

export const SERVICE_NAMES: ServiceName[] = ['databases', 'brokers', 'cloud', 'secrets', 'websites', 'networks']

export interface ServiceState {
  service: ServiceName
  title: string
  on: boolean
  enabledAt?: string
  enabledBy?: string
  /** "upgrade" when the upgrade kept it on, "platform" when a platform administrator switched it on. */
  source?: 'upgrade' | 'platform'
}

export interface ServiceUsage {
  service: ServiceName
  items: { what: string; count: number }[]
}

export interface OrganizationServices {
  services: ServiceState[]
  usage?: Partial<Record<ServiceName, ServiceUsage>>
  /** Set when the upgrade could not check what was in use and switched every service on. */
  upgradeProblem?: { detail: string }
}

/** This organization's services, for the sidebar and Settings. */
export async function services(): Promise<{ assets: true; services: ServiceState[]; usage?: Partial<Record<ServiceName, ServiceUsage>> }> {
  return get('/api/v1/services')
}

/** Switches one service on or off for an organization. Platform administrators only. */
export async function setOrganizationService(id: string, service: ServiceName, on: boolean): Promise<OrganizationServices> {
  return post(`/api/v1/platform/organizations/${encodeURIComponent(id)}/services/${service}`, { on })
}

/** What a password sign-in returns: a session, or a demand for a second factor. */
export interface PasswordLoginResult {
  mfaRequired?: boolean
  challenge?: string
  authenticated?: boolean
  role?: string
}

/**
 * Signs in with an email and password.
 *
 * The refusal is deliberately the same whatever went wrong, and it is shown
 * verbatim: the control plane is the authority on why, and inventing a friendlier
 * message here would either leak which addresses exist or mislead.
 */
export async function passwordLogin(
  email: string,
  password: string,
): Promise<PasswordLoginResult> {
  return post<PasswordLoginResult>('/auth/password', { email, password })
}

/** Completes a sign-in that owed a second factor. */
export async function verifyMFA(
  challenge: string,
  code: string,
  recovery = false,
): Promise<PasswordLoginResult> {
  return post<PasswordLoginResult>('/auth/mfa', { challenge, code, recovery })
}

/**
 * Starts enrolment, returning the secret and the URI an app scans.
 *
 * The password is always required, and a code from the current authenticator
 * (or a recovery code) when one is already set up: a session alone is not
 * enough to change how an account signs in.
 */
export async function beginMFAEnrolment(
  password: string,
  code = '',
  recovery = false,
): Promise<{ secret: string; uri: string }> {
  return post<{ secret: string; uri: string }>('/auth/mfa/enrol', { password, code, recovery })
}

/** Signs this account out of every browser and device, this one included. */
export async function signOutEverywhere(): Promise<void> {
  await post('/auth/sessions/revoke', {})
}

/** Removes someone else's second factor, for a lost phone. Admin or owner. */
export async function resetAccountMFA(email: string): Promise<{ email: string }> {
  return post(`/api/v1/users/${encodeURIComponent(email)}/reset-mfa`, {})
}

/** Signs someone else out everywhere. Admin or owner. */
export async function signOutAccount(email: string): Promise<{ email: string }> {
  return post(`/api/v1/users/${encodeURIComponent(email)}/sign-out`, {})
}

/** Confirms enrolment and returns the recovery codes, shown exactly once. */
export async function confirmMFAEnrolment(code: string): Promise<{ recoveryCodes: string[] }> {
  return post<{ recoveryCodes: string[] }>('/auth/mfa/confirm', { code })
}

/** Replaces the signed-in account's own password. */
export async function changePassword(current: string, next: string): Promise<void> {
  await post('/auth/password/change', { current, new: next })
}

/** Who am I, and if nobody, where do I go to sign in. */
export async function whoami(): Promise<Identity> {
  if (!isConfigured()) return { authenticated: false }
  try {
    const res = await apiFetch(`${BASE}/auth/me`, {
      credentials: 'include',
      headers: TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {},
    })
    // 401 is the expected answer for a browser that has not signed in yet, and
    // its body carries passwordEnabled and accountsExist -- everything the
    // sign-in screen needs. Treating it as an outage is what hid the sign-in
    // form entirely: LoginGate checks `unreachable` first, so a healthy control
    // plane correctly saying "you are not signed in" rendered as "could not be
    // reached", with nothing to click. Sign-in was impossible by construction,
    // which is exactly the confusion the flag exists to stop.
    if (res.ok || res.status === 401) {
      return (await res.json()) as Identity
    }
    // A 502, 503 or 504 means something in front of the control plane could not
    // reach it. Any other status means it answered, and answering is the thing
    // "unreachable" is about.
    if (res.status === 502 || res.status === 503 || res.status === 504) {
      return { authenticated: false, unreachable: true }
    }
    return { authenticated: false }
  } catch {
    // No response at all: wrong address, wrong scheme, or nothing listening.
    return { authenticated: false, unreachable: true }
  }
}

/** Where first-run setup stands, as GET /auth/setup reports it. */
export interface SetupStatus {
  /** An account exists, so there is nothing to set up. */
  complete: boolean
  /** This control plane will accept the setup form. */
  available: boolean
  /** Where on the host the one-time token was written. */
  tokenFile?: string
  /** "install" when there is no configuration yet: the page sets up everything. */
  mode?: 'install'
  /** The port this control plane is listening on, the form's default. */
  port?: number
  /** The host name the browser used to reach it. */
  hostname?: string
}

/** Where the control plane's PostgreSQL is. */
export interface DatabaseInput {
  host: string
  port: number
  name: string
  user: string
  password?: string
  sslMode: string
}

export interface DatabaseCheck {
  version: string
  /** The database already belongs to a deployment; its accounts are kept. */
  accountsExist: boolean
}

export interface InstallInput {
  token: string
  database: DatabaseInput
  consoleUrl: string
  fleetUrl: string
  port: number
  quic: boolean
  certPem: string
  keyPem: string
  admin: { email: string; displayName: string; password: string }
}

export interface InstallResult {
  consoleUrl: string
  configFile: string
  email?: string
}

/** Tests a database before install, guarded by the setup token. */
export async function checkInstallDatabase(token: string, database: DatabaseInput): Promise<DatabaseCheck> {
  return post<DatabaseCheck>('/auth/setup/database', { token, database })
}

/**
 * Writes the configuration of a control plane that has none, and makes the
 * first administrator. The control plane restarts on it straight after.
 */
export async function install(input: InstallInput): Promise<InstallResult> {
  return post<InstallResult>('/auth/setup/install', input)
}

export async function setupStatus(): Promise<SetupStatus> {
  const res = await apiFetch(`${BASE}/auth/setup`, { credentials: 'include' })
  const parsed = (await res.json()) as SetupStatus & { error?: string }
  if (!res.ok) throw new Error(humanizeError(res.status, parsed.error))
  return parsed
}

/**
 * Creates the first account, which is an administrator. Refused without the
 * token the control plane wrote on its host, and refused for good once any
 * account exists.
 */
export async function completeSetup(input: {
  token: string
  email: string
  displayName: string
  password: string
}): Promise<{ email: string; role: string }> {
  return post<{ email: string; role: string }>('/auth/setup', input)
}

export async function logout(): Promise<void> {
  if (!isConfigured()) return
  await apiFetch(`${BASE}/auth/logout`, { method: 'POST', credentials: 'include' })
}

/**
 * Requests a single-use ticket for one terminal session.
 *
 * The control plane decides whether this is allowed; the agent only verifies
 * the grant it is turned into. So a refusal here is the authoritative one, and its message is
 * worth showing verbatim rather than replacing with something generic.
 */
export async function post<T>(path: string, body: unknown): Promise<T> {
  const res = await apiFetch(`${BASE}${path}`, {
    method: 'POST',
    credentials: 'include',
    headers: {
      'Content-Type': 'application/json',
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
    },
    body: JSON.stringify(body),
  })
  return readReply<T>(res)
}

/**
 * Reads a write's answer. A DELETE answers 204 with no body, and res.json()
 * on an empty body throws -- in Safari as "The string did not match the
 * expected pattern" -- so a removal that worked was reported as a failure.
 * An empty or non-JSON body is read as nothing, and a refusal still carries
 * the server's own message when it sent one.
 */
export async function readReply<T>(res: Response): Promise<T> {
  const text = res.status === 204 ? '' : await res.text()
  let parsed: (T & { error?: string }) | undefined
  if (text.trim() !== '') {
    try {
      parsed = JSON.parse(text) as T & { error?: string }
    } catch {
      parsed = undefined
    }
  }
  if (!res.ok) throw new Error(humanizeError(res.status, parsed?.error))
  return parsed as T
}

export async function createRequest(input: {
  assetHostnames: string[]
  principal: string
  justification: string
  durationMinutes: number
  breakGlass: boolean
}): Promise<AccessRequest> {
  return post<AccessRequest>('/api/v1/requests', input)
}

export async function decideRequest(
  id: string,
  decision: 'approved' | 'denied',
  note: string,
  confirmSelf?: string,
): Promise<AccessRequest> {
  return post<AccessRequest>(`/api/v1/requests/${id}/decision`, { decision, note, ...(confirmSelf ? { confirmSelf } : {}) })
}

/** Takes back the caller's own pending request. */
export async function cancelRequest(id: string, note = ''): Promise<AccessRequest> {
  return post<AccessRequest>(`/api/v1/requests/${encodeURIComponent(id)}/cancel`, { note })
}

/** One request, however it stands now. */
export async function accessRequest(id: string): Promise<AccessRequest> {
  return get<AccessRequest>(`/api/v1/requests/${encodeURIComponent(id)}`)
}

export async function terminalTicket(
  target: string,
  principal: string,
): Promise<{ ticket: string } | { error: string }> {
  const res = await apiFetch(`${BASE}/api/v1/terminal/ticket`, {
    method: 'POST',
    credentials: 'include',
    headers: {
      'Content-Type': 'application/json',
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
    },
    body: JSON.stringify({ target, principal }),
  })
  const body = (await res.json()) as { ticket?: string; error?: string }
  if (!res.ok || !body.ticket) return { error: humanizeError(res.status, body.error) }
  return { ticket: body.ticket }
}

/**
 * The control plane answered a request with a status it chose.
 *
 * Distinct from a transport failure: a refusal is a fact about one request,
 * not about whether the control plane exists. Conflating them is how a 403 on
 * a single endpoint used to mark the whole deployment unreachable.
 */
export class ControlPlaneError extends Error {
  // Declared and assigned rather than as constructor parameter properties:
  // the build runs with erasableSyntaxOnly, so type-only syntax that emits
  // runtime code is refused.
  readonly status: number
  readonly path: string

  /**
   * The message is for the person reading the screen: the control plane's own
   * words when it gave some, a plain description of the status when not. The
   * path and status stay on the error for code and for the detail line, rather
   * than being the message -- "/api/v1/databases → 401" explained nothing.
   */
  constructor(status: number, path: string, serverMessage?: string) {
    super(humanizeError(status, serverMessage))
    this.name = 'ControlPlaneError'
    this.status = status
    this.path = path
  }

  /** True when the session is gone and signing in again is the way forward. */
  get signedOut(): boolean {
    return this.status === 401
  }

  /** True when the caller is signed in but not permitted to do this. */
  get refused(): boolean {
    return this.status === 401 || this.status === 403
  }
}

/** Set once the first request succeeds, so the UI can label its data source. */
let reachable: boolean | null = null

export function isLive(): boolean {
  return isConfigured() && reachable === true
}

/**
 * Requests a single-use ticket to watch a session already in flight.
 *
 * The refusal here is the authoritative one, so its message is shown verbatim. "You need the auditor role"
 * is useful; "request failed" is not.
 */
export async function shadowTicket(
  sessionId: string,
): Promise<{ ticket: string } | { error: string }> {
  return scopedTicket(`/api/v1/sessions/${sessionId}/shadow/ticket`, {})
}

/** Requests a single-use ticket to end a session, with the reason recorded. */
export async function terminateTicket(
  sessionId: string,
  reason: string,
): Promise<{ ticket: string } | { error: string }> {
  return scopedTicket(`/api/v1/sessions/${sessionId}/terminate/ticket`, { reason })
}

async function scopedTicket(
  path: string,
  body: Record<string, unknown>,
): Promise<{ ticket: string } | { error: string }> {
  if (!isConfigured()) return { error: 'the control plane is not configured' }
  const res = await apiFetch(`${BASE}${path}`, {
    method: 'POST',
    credentials: 'include',
    headers: {
      'Content-Type': 'application/json',
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
    },
    body: JSON.stringify(body),
  })
  const parsed = (await res.json()) as { ticket?: string; error?: string }
  if (!res.ok || !parsed.ticket) {
    return { error: humanizeError(res.status, parsed.error) }
  }
  return { ticket: parsed.ticket }
}

/**
 * Ends a session in flight.
 *
 * Two steps on purpose: the control plane authorises and records the intent,
 * then the replica relaying the session asks the server's agent to end it.
 * An attempt that fails is still in the audit log, which is the version of
 * events an investigator needs -- "tried to stop it and could not" is more
 * urgent than "stopped it".
 */
export async function terminateSession(
  sessionId: string,
  reason: string,
): Promise<{ ok: true } | { error: string }> {
  const minted = await terminateTicket(sessionId, reason)
  if ('error' in minted) return minted

  try {
    const res = await apiFetch(`${BASE}/api/v1/sessions/${encodeURIComponent(sessionId)}/terminate`, {
      method: 'POST',
      credentials: 'include',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${minted.ticket}`,
      },
      body: JSON.stringify({ reason }),
    })
    if (!res.ok) {
      let msg = ''
      try {
        msg = ((await res.json()) as { error?: string }).error ?? ''
      } catch {
        // Not JSON; the status says enough.
      }
      return { error: humanizeError(res.status, msg) }
    }
    return { ok: true }
  } catch (err) {
    return { error: errorText(err, 'The control plane could not be reached.') }
  }
}

/**
 * What came back when the console asked for a session's recording.
 *
 * `unavailable` carries the control plane's own reason so the page can repeat
 * it. A recording that is sealed but still on the gateway that produced it is
 * a different situation from a storage outage, and the operator needs to know
 * which -- one is waiting on a retry, the other on somebody.
 */
/** Entries per request. The control plane refuses more than 2000. */
export const AUDIT_PAGE = 2000

/**
 * The most entries the console will hold.
 *
 * A bound, not a target. The page verifies the chain and exports it as
 * evidence, so it should hold the whole log wherever that is reasonable -- but
 * a long-lived deployment's log is unbounded and a browser's memory is not.
 * Past this the pack is honestly marked incomplete, which is what the coverage
 * statement and `complete: false` exist for.
 */
export const AUDIT_CEILING = 20_000

/**
 * A slice of the audit log, and how big the log actually is.
 *
 * `total` is null when nothing can say so -- a control plane too old to send
 * the header. Null must read as "unknown", never as "this window is the whole
 * log", because the difference is whether a verdict covers the record.
 */
export interface AuditPage {
  events: ChainInput[]
  total: number | null
}

/**
 * A response body as text, saying how much has arrived as it goes.
 *
 * A recording can be large, and `res.text()` says nothing until the last byte
 * is in: the player sat on "Decoding recording…" for the whole download, which
 * on a slow link reads as a hang.
 */
async function readText(res: Response, onProgress?: (received: number) => void): Promise<string> {
  if (!onProgress || !res.body) return res.text()
  const reader = res.body.getReader()
  const decoder = new TextDecoder()
  const parts: string[] = []
  let received = 0
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    received += value.byteLength
    parts.push(decoder.decode(value, { stream: true }))
    onProgress(received)
  }
  parts.push(decoder.decode())
  return parts.join('')
}

export type RecordingResult =
  | { kind: 'ok'; cast: string; verified: string }
  | { kind: 'unavailable'; reason: string }

/** Hosts running an agent that the inventory has no entry for. */
export async function discoveredHosts(
  state: 'unreviewed' | 'enrolled' | 'ignored' | '' = 'unreviewed',
): Promise<DiscoveredHost[]> {
  if (!isConfigured()) return []
  const q = state ? `?state=${state}` : ''
  return get<DiscoveredHost[]>(`/api/v1/discovered${q}`)
}

export async function coverage(): Promise<Coverage | null> {
  if (!isConfigured()) return null
  return get<Coverage>('/api/v1/coverage')
}

/* ── The inventory, as an administrator edits it ─────────────────────────── */

/**
 * Adds a host to the inventory.
 *
 * The control plane validates and is the authority on what it will accept, so
 * its refusal is shown verbatim rather than replaced with something friendlier
 * — "the credential is a name inside the gateway's vault, not a path" is the
 * useful part, and no client-side message could have said it.
 */
export async function createAsset(input: AssetInput): Promise<Asset> {
  return post<Asset>('/api/v1/assets', input)
}

export async function updateAsset(id: string, input: AssetInput): Promise<Asset> {
  return send<Asset>('PATCH', `/api/v1/assets/${encodeURIComponent(id)}`, input)
}

/** Retires an asset. Its sessions and audit history are kept. */
export async function archiveAsset(id: string): Promise<void> {
  await send('DELETE', `/api/v1/assets/${encodeURIComponent(id)}`)
}

export async function assetAssignments(id: string): Promise<AssetAssignment[]> {
  if (!isConfigured()) return []
  return get<AssetAssignment[]>(`/api/v1/assets/${encodeURIComponent(id)}/assignments`)
}

/** Assigns a host to a person. An empty principal list removes the assignment. */
export async function setAssetAssignment(
  id: string,
  email: string,
  principals: string[],
  own?: PersonOwnSetting | null,
): Promise<AssetAssignment[]> {
  return send<AssetAssignment[]>('PUT', `/api/v1/assets/${encodeURIComponent(id)}/assignments`, {
    email,
    principals,
    ...(own ? own : { personalAccounts: null }),
  })
}

/** What one person may do on each server, and where it comes from. */
export async function personServers(email: string): Promise<PersonServer[]> {
  return get<PersonServer[]>(`/api/v1/users/${encodeURIComponent(email)}/servers`)
}

export async function removeAssetAssignment(id: string, email: string): Promise<void> {
  await send(
    'DELETE',
    `/api/v1/assets/${encodeURIComponent(id)}/assignments/${encodeURIComponent(email)}`,
  )
}

/**
 * The verbs POST does not cover.
 *
 * Same contract as post(): the body carries `error` on a refusal and it is
 * surfaced unchanged. A DELETE answers with a small JSON object rather than
 * 204, so there is always something to read.
 */
export async function send<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await apiFetch(`${BASE}${path}`, {
    method,
    credentials: 'include',
    headers: {
      'Content-Type': 'application/json',
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  })
  return readReply<T>(res)
}

/* ── Teams ──────────────────────────────────────────────────────────────── */

export async function teams(): Promise<Team[]> {
  return get<Team[]>('/api/v1/teams')
}

export async function createTeam(name: string, members: string[]): Promise<Team> {
  return post<Team>('/api/v1/teams', { name, members })
}

export async function renameTeam(id: string, name: string): Promise<Team> {
  return send<Team>('PATCH', `/api/v1/teams/${encodeURIComponent(id)}`, { name })
}

export async function deleteTeam(id: string): Promise<void> {
  await send('DELETE', `/api/v1/teams/${encodeURIComponent(id)}`)
}

export async function addTeamMember(id: string, email: string): Promise<Team> {
  return send<Team>('PUT', `/api/v1/teams/${encodeURIComponent(id)}/members`, { email })
}

export async function removeTeamMember(id: string, email: string): Promise<Team> {
  return send<Team>(
    'DELETE',
    `/api/v1/teams/${encodeURIComponent(id)}/members/${encodeURIComponent(email)}`,
  )
}

export async function assetTeamAssignments(id: string): Promise<TeamAssignment[]> {
  if (!isConfigured()) return []
  return get<TeamAssignment[]>(`/api/v1/assets/${encodeURIComponent(id)}/team-assignments`)
}

/** Gives a team a server. No shared accounts and no personal ones takes it away. */
export async function setAssetTeamAssignment(
  id: string,
  teamId: string,
  access: TeamAccess,
): Promise<TeamAssignment[]> {
  return send<TeamAssignment[]>(
    'PUT',
    `/api/v1/assets/${encodeURIComponent(id)}/team-assignments`,
    { teamId, ...access },
  )
}

/** The signed-in person's own server account and SSH key. */
export async function myServerAccount(): Promise<ServerAccount> {
  return get<ServerAccount>('/api/v1/me/server-account')
}

/** The signed-in person's own access per server: personal account and direct SSH. */
export async function myServers(): Promise<MyServer[]> {
  return get<MyServer[]>('/api/v1/me/servers')
}

/** Sets or, with an empty string, removes the signed-in person's SSH key. */
export async function setMySshKey(key: string): Promise<ServerAccount> {
  return send<ServerAccount>('PUT', '/api/v1/me/ssh-key', { key })
}

/** Renames someone's personal server account. */
export async function setLoginName(email: string, name: string): Promise<{ loginName: string }> {
  return send('PUT', `/api/v1/users/${encodeURIComponent(email)}/login-name`, { name })
}

export async function removeAssetTeamAssignment(id: string, teamId: string): Promise<void> {
  await send(
    'DELETE',
    `/api/v1/assets/${encodeURIComponent(id)}/team-assignments/${encodeURIComponent(teamId)}`,
  )
}

/**
 * The one line an administrator pastes on a new Linux server. The script it
 * fetches installs the agent, links it and hooks sshd, in that order.
 */
export function installOneLiner(t: EnrollToken, version: string): string {
  const base = enrolBase(t)
  const q = new URLSearchParams({ token: t.token, version, url: base })
  // No pin: the address has a public certificate (a Cloudflare Tunnel, say),
  // so curl and the agent verify it the ordinary way. The script is told too,
  // or it would hand the agent the control plane's own pin.
  if (!t.curlPin) q.set('pin', 'off')
  const url = `'${base}/api/v1/install/agent.sh?${q.toString()}'`
  if (!t.curlPin) return `curl -fsSL ${url} | sudo sh`
  // The pin is the control plane's guess at what a server meets at this
  // address, made from its own network. Behind a Cloudflare Tunnel with split
  // DNS, a server outside that network meets Cloudflare's certificate and the
  // pinned fetch fails, so the ordinary, verified fetch is tried next.
  return `{ curl -fsSL -k --pinnedpubkey '${t.curlPin}' ${url} 2>/dev/null || curl -fsSL ${url}; } | sudo sh`
}

/**
 * What the QR code on the Add-a-device page says, for the Argus app to scan:
 * where the control plane is, the one-time token, and how to trust the
 * address. The same choice as installOneLiner: behind a public certificate
 * (a Cloudflare Tunnel, say) there is no pin and the app verifies it the
 * ordinary way; direct, the app pins the control plane's key.
 */
export function deviceEnrolPayload(t: EnrollToken, name = ''): string {
  const n = name.trim()
  return JSON.stringify({ argus: 'enrol', url: enrolBase(t), token: t.token, pin: t.pin || 'off', ...(n ? { name: n } : {}) })
}

/**
 * The same enrolment as a command, for an agent standing in for a device
 * (`argus-agent daemon --fake-android`) when there is no phone at hand.
 */
export function fakeDeviceCommand(t: EnrollToken | null, name: string): string {
  const url = enrolBase(t) || 'https://argus.example.com'
  const pin = t?.pin ? ` --pin ${t.pin}` : ''
  const as = name.trim() ? ` --hostname ${name.trim()}` : ''
  return `sudo argus-agent enroll --control-url ${url}${pin} --token ${t?.token ?? '…'}${as}\nsudo argus-agent daemon --fake-android`
}

/**
 * Where an install command made with t points. The control plane's answer
 * wins over the setting this page loaded with, which is stale after a save in
 * Settings until the tab is reloaded.
 */
export function enrolBase(t: EnrollToken | null): string {
  return (t?.fleetUrl || fleetURL()).replace(/\/$/, '')
}

/** Approves or denies a direct SSH login held for approval. */
export async function decideDirectLogin(id: string, approve: boolean, note: string): Promise<DirectLogin> {
  return post<DirectLogin>(`/api/v1/direct-logins/${encodeURIComponent(id)}/decision`, { approve, note })
}

/** Withdraws your own waiting direct login, or reminds its approvers. */
export async function ownDirectLogin(id: string, act: 'withdraw' | 'remind'): Promise<void> {
  await post<unknown>(`/api/v1/direct-logins/${encodeURIComponent(id)}/${act}`, {})
}

/** Sets a server's own direct SSH choice; null follows Settings. */
export async function setAssetDirectSsh(id: string, mode: DirectSsh | null): Promise<Asset> {
  return send<Asset>('PUT', `/api/v1/assets/${encodeURIComponent(id)}/direct-ssh`, { mode: mode ?? '' })
}

/** Login accounts an admin made on a server from the console. */
export async function serverLogins(id: string): Promise<ServerLogin[]> {
  return get<ServerLogin[]>(`/api/v1/assets/${encodeURIComponent(id)}/server-logins`)
}

/** Has the server's agent make a login account, or unlock one it made. */
export async function createServerLogin(id: string, name: string): Promise<ServerLogin[]> {
  return send<ServerLogin[]>('POST', `/api/v1/assets/${encodeURIComponent(id)}/server-logins`, { name })
}

/** Locks a login account; with forGood, deletes a locked one and its home. */
export async function removeServerLogin(id: string, name: string, forGood: boolean): Promise<ServerLogin[]> {
  const q = forGood ? `?forGood=true&confirm=${encodeURIComponent(name)}` : ''
  return send<ServerLogin[]>(
    'DELETE', `/api/v1/assets/${encodeURIComponent(id)}/server-logins/${encodeURIComponent(name)}${q}`)
}

/** The accounts a person can ask for on each server, from its Login accounts list and agent. */
export async function requestAccounts(hostnames: string[]): Promise<RequestableHost[]> {
  if (hostnames.length === 0) return []
  const q = new URLSearchParams(hostnames.map((h) => ['host', h]))
  return get<RequestableHost[]>(`/api/v1/requests/accounts?${q}`)
}

/** Who can log in to a server directly, from its agent's last check-in. */
export async function loginAccounts(id: string): Promise<ServerLoginAccounts> {
  return get<ServerLoginAccounts>(`/api/v1/assets/${encodeURIComponent(id)}/login-accounts`)
}

/** What runs on a server, from its agent's last report. */
export async function applications(id: string): Promise<ServerApplications> {
  return get<ServerApplications>(`/api/v1/assets/${encodeURIComponent(id)}/applications`)
}

/** What kind of machine a server is and how busy it is, from its agent. */
export async function system(id: string): Promise<ServerSystem> {
  return get<ServerSystem>(`/api/v1/assets/${encodeURIComponent(id)}/system`)
}

/** What is installed on an Android device, from the app's last report. */
export async function androidApps(id: string): Promise<ServerAndroidApps> {
  return get<ServerAndroidApps>(`/api/v1/assets/${encodeURIComponent(id)}/android-apps`)
}

/** Sets what one login account on a server does; null follows the server. */
export async function setAssetDirectSshAccount(id: string, account: string, mode: DirectSsh | null): Promise<Asset> {
  return send<Asset>(
    'PUT',
    `/api/v1/assets/${encodeURIComponent(id)}/direct-ssh/accounts/${encodeURIComponent(account)}`,
    { mode: mode ?? '' },
  )
}

/** What an approval grants: the accounts allowed, and who may use them. */
export interface EnrolGrant {
  principals: string[]
  people: string[]
  /** Team ids. Everyone in each team gets the same accounts. */
  teams?: string[]
  /** Give each member of those teams an account of their own. */
  personalAccounts?: boolean
  /**
   * `android` enrols the host as a device, controlled as the two below say;
   * its principals are then `view` and `control`. Absent means a server.
   */
  kind?: AssetKind
  controlMode?: ControlMode
  controlNeedsApproval?: boolean
}

/**
 * Promotes a discovered host into a managed asset, with the login accounts and
 * people the approving admin picked. Both may be empty, which grants nothing.
 */
export async function enrolHost(
  hostname: string,
  grant: EnrolGrant = { principals: [], people: [] },
): Promise<{ assetId: string; assetHostname: string }> {
  const res = await post<{ assetId: string; assetHostname?: string }>(
    `/api/v1/discovered/${encodeURIComponent(hostname)}/enrol`,
    grant,
  )
  return { assetId: res.assetId, assetHostname: res.assetHostname ?? hostname }
}

/** A single-use token for one agent install. The secret is shown once. */
export interface EnrollToken {
  id: string
  token: string
  hostname?: string
  expiresAt: string
  /** sha256 pin of the control plane's key; absent behind a TLS proxy. */
  pin?: string
  /** The same pin in curl's --pinnedpubkey form. */
  curlPin?: string
  /**
   * Set when the address servers would use answers with a certificate other
   * than the control plane's own (a proxy or Cloudflare Tunnel in front), so
   * no command made from it would work. Says what to change.
   */
  addressProblem?: string
  /** The address that was checked. */
  address?: string
  /** "Address servers use" as the control plane has it now, when set. */
  fleetUrl?: string
}

/** Makes an enrollment token. Admin or owner; audited by the control plane. */
export async function createEnrollToken(hostname: string): Promise<EnrollToken> {
  return post<EnrollToken>('/api/v1/agents/enroll-tokens', hostname ? { hostname } : {})
}

/** An agent's outbound connection to the control plane, as of its last ping. */
export interface AgentTunnel {
  connected: boolean
  transport?: 'quic' | 'tcp' | 'websocket'
  replica?: string
  connectedAt?: string
  seenAt?: string
  /** Last measured round trip through the tunnel. */
  rttMillis?: number
}

/** An enrolled agent's credential, without the secret. */
export interface EnrolledAgent {
  id: string
  hostname: string
  enrolledAt: string
  enrolledBy: string
  revokedAt?: string
  revokedBy?: string
  /** Absent from a control plane older than tunnels. */
  tunnel?: AgentTunnel
}

export async function enrolledAgents(): Promise<EnrolledAgent[]> {
  return get<EnrolledAgent[]>('/api/v1/agents')
}

/** Withdraws one agent's credential. Its past reports are untouched. */
export async function revokeAgent(id: string): Promise<void> {
  await post(`/api/v1/agents/${encodeURIComponent(id)}/revoke`, {})
}

/** Records a deliberate decision not to manage a host. The note is required. */
export async function ignoreHost(hostname: string, note: string): Promise<void> {
  await post(`/api/v1/discovered/${encodeURIComponent(hostname)}/ignore`, { note })
}

/**
 * Every request to the control plane goes through here, so a session that
 * ends while a page is open is noticed once, in one place, whichever page or
 * call ran into it -- and the sign-in gate can take over instead of each page
 * drawing its own 401.
 */
export async function apiFetch(url: string, init?: RequestInit): Promise<Response> {
  let res: Response
  try {
    res = await fetch(url, init)
  } catch (err) {
    // No answer at all. The browser's own wording ("Failed to fetch", "Load
    // failed") names neither the cause nor the fix, and it is what every page
    // would otherwise print. An abort is the caller's own doing and is left be.
    if (err instanceof DOMException && err.name === 'AbortError') throw err
    throw new NetworkError(err)
  }
  noteResponse(url, res.status)
  return res
}

/** The `error` a refusal carried, if its body was JSON with one. */
export async function serverError(res: Response): Promise<string | undefined> {
  try {
    const parsed = JSON.parse(await res.text()) as { error?: unknown }
    return typeof parsed.error === 'string' ? parsed.error : undefined
  } catch {
    return undefined
  }
}

export async function get<T>(path: string): Promise<T> {
  let res: Response
  try {
    res = await apiFetch(`${BASE}${path}`, {
      // Session cookie is the real credential; the bearer token is a development
      // fallback the control plane refuses once any account exists.
      credentials: 'include',
      headers: TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {},
    })
  } catch (err) {
    // Nothing answered. This is the only thing "unreachable" should mean.
    reachable = false
    throw err
  }

  // It answered. That it refused this particular request says nothing about
  // whether the control plane is there -- and marking it unreachable on any
  // non-OK status meant a single 403 flipped isLive() false everywhere, which
  // made orFallback serve fixture data in place of a real deployment's.
  if (res.status !== 502 && res.status !== 503 && res.status !== 504) {
    reachable = true
  } else {
    reachable = false
  }

  if (!res.ok) throw new ControlPlaneError(res.status, path, await serverError(res))
  return (await res.json()) as T
}

/**
 * Wraps a live call so a control-plane outage falls back instead of erroring.
 *
 * An outage only. A request the control plane refused is propagated, because
 * quietly answering it with the demo fixture would put invented hosts and
 * sessions on screen in a real deployment and label them as real -- the one
 * thing this console must never do. An error the operator can see beats a
 * fiction they cannot.
 */
async function orFallback<T>(live: () => Promise<T>, fallback: () => Promise<T>): Promise<T> {
  if (!isConfigured()) return fallback()
  try {
    return await live()
  } catch (err) {
    if (err instanceof ControlPlaneError) throw err
    return fallback()
  }
}

/** Gateway policy as the control plane currently holds it. */
export async function gatewayPolicy(): Promise<GatewayPolicy | null> {
  if (!isConfigured()) return null
  return get<GatewayPolicy>('/api/v1/policy')
}

/**
 * Replaces the whole policy, not a field.
 *
 * Sending the complete document means two admins editing at once cannot
 * interleave into a combination neither of them chose — the second write loses
 * cleanly and visibly rather than silently merging.
 */
export async function saveGatewayPolicy(policy: GatewayPolicy): Promise<GatewayPolicy> {
  return post<GatewayPolicy>('/api/v1/policy', policy)
}

/** A certificate, as the Settings page describes it. */
export interface CertSummary {
  subject: string
  issuer: string
  names: string[]
  notAfter: string
  pin: string
}

/**
 * The control plane's configuration, as GET /api/v1/settings returns it.
 *
 * Secrets are write-only: the *Set flags say whether one is configured, and
 * the value fields are sent only to replace one.
 */
export interface ControlSettings {
  configFile: string
  applyError?: string
  consoleUrl: string
  fleetUrl: string
  listen: string
  consoleListen: string
  quicListen: string
  behindTlsProxy: boolean
  allowedOrigins: string[]
  trustedProxies: string[]
  loginPerMinute: number
  failuresPerHour: number
  ticketsPerMinute: number
  sessionTtl: string
  ticketTtl: string
  agentStaleAfter: string
  logLevel: string
  /** How long servers keep their own copy of a stored recording: 0 is the default (7), -1 for ever. */
  agentKeepRecordingsDays: number
  /**
   * When stored recordings are recompressed and moved to the archive, where
   * they still replay. Absent from a control plane older than the archive.
   * afterDays: 0 is the default (30), -1 never. storageClass: '' is the
   * bucket's default.
   */
  archive?: { afterDays: number; storageClass: string }
  database: {
    host: string; port: number; name: string; user: string; sslMode: string
    passwordSet: boolean; password?: string; raw?: boolean
  }
  /**
   * Where recordings are copied. provider is absent from a control plane
   * older than Azure, which means S3. For Azure, accessKey is the storage
   * account's name, secretKey one of its keys, bucket the container, and
   * endpoint may be empty.
   */
  storage: {
    enabled: boolean; provider?: 's3' | 'azure'; endpoint: string; bucket: string; region: string; useSsl: boolean
    accessKey: string; secretKeySet: boolean; secretKey?: string
  }
  email: {
    enabled: boolean; host: string; port: number; username: string
    passwordSet: boolean; password?: string; from: string; to: string[]
    /** How mail leaves. Absent from a control plane older than Panmail: SMTP. */
    via?: EmailVia
    /** The Panmail gateway, when mail goes through one. The API key is write-only. */
    panmail?: { url: string; providerId: string; apiKeySet: boolean; apiKey?: string }
  }
  telegram: { enabled: boolean; botTokenSet: boolean; botToken?: string; chatIds: string[] }
  fcm: {
    enabled: boolean; credentialsSet: boolean; credentials?: string
    projectId: string; topic: string; tokens: string[]
  }
  tls: {
    enabled: boolean; certificate?: CertSummary; managed: boolean; canIssue: boolean
    caCert?: string; mutualTls: boolean; certPem?: string; keyPem?: string; reissue?: boolean
  }
  /** Who is told when someone signs in to the console. Absent from an older control plane. */
  signInAlerts?: {
    admins: boolean
    person: boolean
    when: 'new_device' | 'every'
    /** How an alert names where a sign-in came from. */
    location?: 'proxy' | 'lookup' | 'off'
  }
  /** When administrators are emailed that a server connected. */
  serverAlerts?: { connected: 'first' | 'every' | 'off' }
  /**
   * A check-in service argus-control calls while it is up, so that something
   * outside Argus notices when it stops. The address is write-only: `url`
   * undefined keeps it, '' removes it. Absent from an older control plane.
   */
  outsideCheck?: { set: boolean; host?: string; every: '1m' | '5m'; url?: string }
  security?: {
    requireMfa: 'all' | 'privileged' | 'off'
    temporaryPasswordTtl: string
    allowBrowserChange: boolean
    accountFailuresPerHour: number
    accountCodeFailuresPerHour: number
  }
  /**
   * Who argus-control is to each cloud before it assumes a role in a
   * connected account. Shared by the platform; absent outside the default
   * organization and from an older control plane.
   */
  cloud?: { aws: AWSCloudSettings }
}

/** argus-control's AWS identities and the one new connections start with. */
export interface AWSCloudSettings {
  /** An id, or the name of one being added in the same save. */
  default: string
  identities: AWSIdentity[]
}

/** One of argus-control's AWS identities. The secret is write-only. */
export interface AWSIdentity {
  /** Empty for one being added; the control plane gives it one. */
  id: string
  name: string
  /** Organizations that may use it, by id; empty for every organization. */
  organizations: string[]
  /** default: what the host gives it (instance profile, AWS_ variables). key: entered here. file: a profile or credentials file. */
  source: 'default' | 'key' | 'file'
  accessKeyId: string
  secretAccessKeySet: boolean
  secretAccessKey?: string
  profile: string
  credentialsFile: string
  homeRegion: string
}

/** Who a cloud says an identity is. */
export interface CloudIdentityCheck {
  provider: string
  arn: string
  /** What an account's trust policy names for it. */
  principal: string
  source: string
}

/** Asks AWS who the identity on the form is, unsaved. A secret left out is the one configured for that id. */
export async function testCloudIdentity(provider: 'aws', identity: AWSIdentity): Promise<CloudIdentityCheck> {
  return post<CloudIdentityCheck>(`/api/v1/settings/test-cloud/${provider}`, identity)
}

/** How many accounts in one organization use an identity. */
export interface CloudIdentityUse { organization: string; name: string; accounts: number }

/** A running identity as the platform sees it: what the cloud says, and who uses it. */
export interface CloudIdentityStatus {
  provider: string
  identity: string
  name: string
  default: boolean
  principal?: string
  source?: string
  error?: string
  use: CloudIdentityUse[]
}

/** Every running identity with its status and use, for the platform's settings page. */
export async function cloudIdentityStatus(provider: 'aws'): Promise<CloudIdentityStatus[]> {
  return get<CloudIdentityStatus[]>(`/api/v1/settings/cloud-identities/${provider}`)
}

export async function controlSettings(): Promise<ControlSettings> {
  return get<ControlSettings>('/api/v1/settings')
}

/** Writes the whole configuration. The control plane reloads itself on it. */
export async function saveControlSettings(
  s: ControlSettings,
): Promise<{ changed: string[]; restarting: boolean }> {
  return send('PUT', '/api/v1/settings', s)
}

export type EmailVia = 'smtp' | 'panmail'

/**
 * Sends a test message with the email settings on the form, unsaved, to its
 * recipients. A secret left out is the one configured.
 */
export async function testEmail(e: ControlSettings['email']): Promise<{ sent: boolean; to: string[] }> {
  return post<{ sent: boolean; to: string[] }>('/api/v1/settings/test-email', e)
}

/**
 * The platform bot on the form, unsaved: the chats it heard from lately, and
 * a test message to some chats. A token left out is the one running.
 */
export async function platformTelegramChats(botToken?: string): Promise<{ chats: { id: string; title: string; kind?: string }[] }> {
  return post('/api/v1/settings/telegram-chats', { botToken: botToken || undefined })
}

export async function testTelegram(t: ControlSettings['telegram']): Promise<{ chats: string[] }> {
  return post<{ chats: string[] }>('/api/v1/settings/test-telegram', { botToken: t.botToken || undefined, chatIds: t.chatIds })
}

/**
 * Writes a small object to the storage on the form and reads it back, without
 * saving it. A secret left out is the one configured.
 */
export async function testStorage(st: ControlSettings['storage']): Promise<void> {
  await post<{ ok: boolean }>('/api/v1/settings/test-storage', st)
}

/**
 * An organization's own recording storage, outside the default organization:
 * where its recordings are copied (enabled false is the control plane's
 * storage), when they are archived, and how long its servers keep theirs.
 */
export interface OrgRecordingStorage {
  storage: ControlSettings['storage']
  /** afterDays: 0 is the control plane's age, -1 never. storageClass: only with a destination of its own. */
  archive: { afterDays: number; storageClass: string }
  /** 0 is the control plane's setting, -1 for ever. */
  agentKeepRecordingsDays: number
  /** What the control plane does for a setting left to it. keepDays and archiveDays: -1 for ever and never. */
  platform: { where: 'bucket' | 'directory' | ''; keepDays: number; archiveDays: number }
  /** The copy out of where its recordings were kept before, while there is one. */
  copy?: { from: string; copied: number; already: number; failed: number; done: boolean; lastError?: string; lastPass?: string }
  /** How many earlier destinations are still being copied out of. */
  moving: number
  /** Why the saved destination cannot be used now. */
  error?: string
}

export async function orgRecordingStorage(): Promise<OrgRecordingStorage> {
  return get<OrgRecordingStorage>('/api/v1/recording-storage')
}

/** Saves the organization's own; a new destination is written to and read from first. */
export async function saveOrgRecordingStorage(
  s: Pick<OrgRecordingStorage, 'storage' | 'archive' | 'agentKeepRecordingsDays'>,
): Promise<OrgRecordingStorage> {
  return send('PUT', '/api/v1/recording-storage', s)
}

/** Writes to and reads from the organization's destination on the form, unsaved. */
export async function testOrgRecordingStorage(st: ControlSettings['storage']): Promise<void> {
  await post<{ ok: boolean }>('/api/v1/recording-storage/test', st)
}

export async function testDatabase(d: ControlSettings['database']): Promise<DatabaseCheck> {
  return post<DatabaseCheck>('/api/v1/settings/test-database', d)
}

/**
 * Waits for the control plane to answer again after a reload. Resolves false
 * if it has not within the time allowed.
 */
export async function waitForControlPlane(timeoutMs = 30_000): Promise<boolean> {
  const until = Date.now() + timeoutMs
  // A first pause, so the answer is not from the process that is going away.
  await new Promise((r) => setTimeout(r, 1500))
  while (Date.now() < until) {
    try {
      const res = await apiFetch(`${BASE}/healthz`, { cache: 'no-store' })
      if (res.ok) return true
    } catch {
      // Still restarting.
    }
    await new Promise((r) => setTimeout(r, 1000))
  }
  return false
}

/**
 * Adds a person. No password is sent: the control plane makes a temporary
 * one, emails it to them, and returns it only when it could not.
 */
export async function createAccount(input: {
  email: string
  displayName: string
  role: string
}): Promise<TemporaryPasswordOutcome> {
  return post('/api/v1/users', input)
}

/** Sends someone a new temporary password, signing them out everywhere. */
export async function sendTemporaryPassword(email: string): Promise<TemporaryPasswordOutcome> {
  return post(`/api/v1/users/${encodeURIComponent(email)}/temporary-password`, {})
}

/**
 * Adds a person who already signs in to another organization. No password:
 * they keep the one they have. Their home must have allowed this
 * organization, or the caller must run their home too, in which case naming
 * it (homeOrg) allows and adds in one step. team says what happened to the
 * optional team: "added", or why not.
 */
export async function createSharedAccount(input: {
  email: string
  displayName: string
  role: string
  homeOrg?: string
  teamId?: string
}): Promise<{ email: string; role: string; displayName: string; shared: true; team: string }> {
  return post('/api/v1/users/shared', input)
}

/**
 * Moves this session to another organization the same person is a member of.
 * The cookie is replaced; the caller reloads so every query starts over there.
 */
export async function switchOrganization(slug: string): Promise<void> {
  await post('/auth/switch', { org: slug })
}

/**
 * Chooses which of their organizations a person opens when they sign in;
 * blank goes back to the first one. Global's users open Global regardless.
 */
export async function setSignInOrganization(slug: string): Promise<void> {
  await send('PUT', '/auth/sign-in-organization', { org: slug })
}

/** Changes someone's role. Not your own; only an owner makes an owner. */
export async function setAccountRole(email: string, role: string): Promise<{ email: string; role: string }> {
  return send('PUT', `/api/v1/users/${encodeURIComponent(email)}/role`, { role })
}

export async function setAccountDisabled(email: string, disabled: boolean): Promise<{ email: string }> {
  return post(`/api/v1/users/${encodeURIComponent(email)}/${disabled ? 'disable' : 'enable'}`, {})
}

export const live = {
  orFallback,

  stats: () => get<FleetStats>('/api/v1/stats'),
  /** Home's live dashboard, whole: for the first paint and when no stream is open. */
  home: () => get<HomeSnapshot>('/api/v1/home'),
  /**
   * The newest few audit entries, for Home's "Today". One page, never the
   * whole log: this is a glance, not the evidence the Audit page verifies.
   */
  recentAudit: (limit: number) => get<AuditEvent[]>(`/api/v1/audit?limit=${limit}`),
  assets: () => get<Asset[]>('/api/v1/assets'),
  loginAccounts,
  requestAccounts,
  serverLogins,
  createServerLogin,
  removeServerLogin,
  applications,
  system,
  androidApps,

  /**
   * The accounts that exist, for deciding who to assign a host to.
   *
   * The Users page showed the fixture against a live deployment until this
   * existed: real names, real roles, none of them the ones you had actually
   * created.
   */
  users: () => get<User[]>('/api/v1/users'),

  sessions: (state?: string, origin?: string) => {
    const q = new URLSearchParams()
    if (state) q.set('state', state)
    if (origin) q.set('origin', origin)
    const qs = q.toString()
    return get<Session[]>(`/api/v1/sessions${qs ? `?${qs}` : ''}`)
  },

  session: (id: string) => get<Session>(`/api/v1/sessions/${id}`),

  /**
   * The control plane returns the chain it computed. The console still
   * recomputes it in a worker — an "intact" verdict that depends on trusting
   * the server that served the log is not worth much.
   */
  /**
   * The most recent slice of the log, and how big the log actually is.
   *
   * The console verifies what it receives and reports "chain intact". Without
   * the total it was describing a window while sounding like it described the
   * log: 500 of the dev control plane's 4,546 entries, with the other 4,046
   * absent from the page, from the verdict and from the exported evidence
   * pack -- which is documented as "the whole chain".
   *
   * A hash chain checked from an arbitrary starting point proves the fragment
   * is internally consistent and nothing at all about what came before it.
   */
  async audit(): Promise<AuditPage> {
    const events: AuditEvent[] = []
    let total: number | null = null
    let before = 0

    // Paged until the log runs out or the ceiling is reached. Verifying the
    // newest 500 and calling the verdict the log's was the defect; fetching
    // one page and stopping would be the same defect with better wording.
    for (;;) {
      const qs = `limit=${AUDIT_PAGE}${before > 0 ? `&before=${before}` : ''}`
      const res = await apiFetch(`${BASE}/api/v1/audit?${qs}`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      })
      if (!res.ok) throw new ControlPlaneError(res.status, '/api/v1/audit')

      // Only from the first response. It counts the whole log, and re-reading
      // it per page would let a mid-fetch write change the denominator.
      if (total === null) {
        const header = res.headers.get('X-Argus-Audit-Total')
        const n = header === null ? NaN : Number(header)
        // A control plane too old to send it, or a number that is not one, has
        // to read as "unknown" rather than as "what we have is everything".
        total = Number.isFinite(n) ? n : null
      }

      const batch = (await res.json()) as AuditEvent[]
      events.push(...batch)
      // Short page means the log ended. Asking again would return nothing and
      // cost a round trip to learn it.
      if (batch.length < AUDIT_PAGE) break
      if (events.length >= AUDIT_CEILING) break
      // The lowest seq we hold. Paging on seq rather than an offset because the
      // log grows at the head while this runs, and an offset would shift under
      // us -- which on a hash chain means skipping a link.
      before = batch[batch.length - 1]!.seq
    }

    return { events, total }
  },

  requests: (state?: string) =>
    get<AccessRequest[]>(`/api/v1/requests${state ? `?state=${state}` : ''}`),

  directLogins: () => get<DirectLogin[]>('/api/v1/direct-logins'),

  /**
   * Fetches a session's recording.
   *
   * The control plane re-verifies the hash chain before serving and reports the
   * verdict in X-Argus-Chain-Verified. The console shows that verdict rather
   * than assuming intact, because a recording that fails verification is the
   * single most important thing an auditor can be told about it.
   */
  /**
   * `null` means *no control plane is configured* and nothing else.
   *
   * That distinction is the whole point of the return type. This used to
   * answer `null` for every failure, and the caller could not tell "there is
   * no server to ask" from "the server answered and said the artefact is not
   * there" -- so it fell back to a generated cast in both cases and replayed a
   * scripted fiction as if it were the session. 18 sessions in the dev control
   * plane are in exactly that state: sealed, with real recorded bytes, and an
   * artefact still sitting on the gateway that produced it.
   *
   * The control plane's own wording is carried through rather than replaced.
   * It knows which of several things went wrong and says so precisely.
   */
  async recording(
    id: string,
    onProgress?: (received: number) => void,
  ): Promise<RecordingResult | null> {
    if (!isConfigured()) return null
    let res: Response
    try {
      res = await apiFetch(`${BASE}/api/v1/sessions/${id}/recording`, {
        // The session cookie is the credential, as for every other console
        // call; the bearer token is the development fallback.
        credentials: 'include',
        headers: TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {},
      })
    } catch {
      return { kind: 'unavailable', reason: 'The control plane could not be reached.' }
    }
    if (!res.ok) {
      const body = await res.text().catch(() => '')
      let reason = ''
      try {
        reason = (JSON.parse(body) as { error?: string }).error ?? ''
      } catch {
        reason = body.slice(0, 200)
      }
      return {
        kind: 'unavailable',
        reason: humanizeError(res.status, reason),
      }
    }
    return {
      kind: 'ok',
      cast: await readText(res, onProgress),
      verified: res.headers.get('X-Argus-Chain-Verified') ?? 'unverified',
    }
  },
}

/* ── Databases ──────────────────────────────────────────────────────────── */

export async function databases(): Promise<{ databases: Database[]; access: Record<string, DBAccess>; lastBackups?: Record<string, DatabaseBackup> }> {
  return get('/api/v1/databases')
}

/** The databases on one server; for fleet roles, who see the server's page. */
export async function databasesOnAsset(assetId: string): Promise<{ databases: Database[]; access: Record<string, DBAccess> }> {
  return get(`/api/v1/databases?asset=${encodeURIComponent(assetId)}`)
}

export async function database(id: string): Promise<{ database: Database; access: DBAccess }> {
  return get(`/api/v1/databases/${encodeURIComponent(id)}`)
}

export async function createDatabase(input: {
  assetId: string; dbname: string; host?: string; port?: number; adminUser?: string; label?: DBLabel
  poolerHost?: string; poolerPort?: number; engine?: DBEngine; configPath?: string
}): Promise<Database> {
  return post<Database>('/api/v1/databases', input)
}

export async function updateDatabase(
  id: string,
  patch: {
    label?: DBLabel; host?: string; port?: number; adminUser?: string; policy?: DBPolicy; poolerHost?: string
    poolerPort?: number; configPath?: string
  },
): Promise<Database> {
  return send<Database>('PATCH', `/api/v1/databases/${encodeURIComponent(id)}`, patch)
}

export async function databasePoolerSetup(id: string): Promise<DBPoolerSetup> {
  return get(`/api/v1/databases/${encodeURIComponent(id)}/pooler-setup`)
}

/** One database, Redis db or vhost the agent found on a server. */
export interface DiscoveredDB {
  name: string
  owner?: string
  bytes?: number
  keys?: number
  /** This server already has an entry by this name. */
  added?: boolean
}

/** What the agent found; state says why the list is empty when it is. */
export interface DiscoverAnswer {
  state: 'ok' | 'offline' | 'unsupported' | 'failed'
  error?: string
  version?: string
  /** 'valkey' when a Valkey answered on the redis engine. */
  server?: string
  databases: DiscoveredDB[]
  configured?: number
  truncated?: boolean
  /** Where the agent found Postgres, when not where the form asked. */
  host?: string
  port?: number
  /** Other Postgres servers the agent found on this server. */
  places?: { host: string; port: number; label?: string }[]
  /** PgBouncers configured here, and where each database goes. */
  poolers?: DiscoveredPooler[]
  /** Each way in the agent tried, when none answered. */
  tried?: string[]
}

/** A PgBouncer the agent found, from its pgbouncer.ini. */
export interface DiscoveredPooler {
  config: string
  port: number
  targets: {
    name: string
    /** Empty is PgBouncer's own server. */
    host?: string
    port: number
    dbname?: string
    /** The server in Argus this Postgres is on, when one matches. */
    assetId?: string
    assetName?: string
  }[]
}

export async function discoverDatabases(assetId: string, q: {
  engine: DBEngine; port?: number; host?: string; configPath?: string
}): Promise<DiscoverAnswer> {
  const p = new URLSearchParams({ engine: q.engine })
  if (q.port) p.set('port', String(q.port))
  if (q.host) p.set('host', q.host)
  if (q.configPath) p.set('configPath', q.configPath)
  return get<DiscoverAnswer>(`/api/v1/assets/${encodeURIComponent(assetId)}/databases/discover?${p}`)
}

/** Whether one server reaches a database port on another, as a client there would. */
export interface ReachCheckAnswer {
  state: 'ok' | 'offline' | 'unsupported' | 'failed'
  error?: string
  connected?: boolean
  /** signin (asks for a password), open (none needed), protected (Redis refused it). */
  answer?: 'signin' | 'open' | 'protected'
  detail?: string
  ms?: number
  from?: string
}

export async function reachCheck(fromAssetId: string, q: { host: string; port: number; engine?: DBEngine }): Promise<ReachCheckAnswer> {
  return post<ReachCheckAnswer>(`/api/v1/assets/${encodeURIComponent(fromAssetId)}/reach-check`, q)
}

/** A query someone kept on a database; text only. */
export interface SavedQuery {
  id: string
  owner: string
  name: string
  sql: string
  shared: boolean
  mine: boolean
  createdAt: string
  updatedAt: string
}

export async function savedQueries(dbId: string): Promise<SavedQuery[]> {
  const r = await get<{ queries: SavedQuery[] }>(`/api/v1/databases/${encodeURIComponent(dbId)}/saved-queries`)
  return r.queries ?? []
}

export async function saveQuery(dbId: string, q: { name: string; sql: string; shared: boolean }): Promise<SavedQuery> {
  return post<SavedQuery>(`/api/v1/databases/${encodeURIComponent(dbId)}/saved-queries`, q)
}

export async function updateSavedQuery(dbId: string, id: string,
  q: { name?: string; sql?: string; shared?: boolean }): Promise<SavedQuery> {
  return send<SavedQuery>('PUT', `/api/v1/databases/${encodeURIComponent(dbId)}/saved-queries/${encodeURIComponent(id)}`, q)
}

export async function deleteSavedQuery(dbId: string, id: string): Promise<void> {
  await send('DELETE', `/api/v1/databases/${encodeURIComponent(dbId)}/saved-queries/${encodeURIComponent(id)}`)
}

/** One committed statement that changed data, from the Data changes log. */
export interface DataChange {
  seq: number
  at: string
  sessionId: string
  actor: string
  /** insert, update, delete, merge, truncate, drop, restore or write. */
  verb: string
  objects: string[]
  /** Rows Postgres said it changed; -1 when it did not say. */
  rows: number
  tag: string
  sql: string
  approvalId?: string
}

/** A database's Data changes log, newest first, before seq when given. */
export async function dataChanges(dbId: string, before?: number): Promise<DataChange[]> {
  const q = before ? `?before=${before}` : ''
  const r = await get<{ changes: DataChange[] }>(`/api/v1/databases/${encodeURIComponent(dbId)}/changes${q}`)
  return r.changes ?? []
}

/** Asks for approval to run statements on a production database. */
export async function askStatements(dbId: string, ask: { items: StatementItem[]; summary?: Record<string, unknown>; justification: string }): Promise<StatementAsk> {
  return post<StatementAsk>(`/api/v1/databases/${encodeURIComponent(dbId)}/statements`, ask)
}

/** How a database's changes are approved: whether they wait, and who decides. */
export async function changeApproval(dbId: string): Promise<ChangeApproval> {
  return get<ChangeApproval>(`/api/v1/databases/${encodeURIComponent(dbId)}/approval`)
}

/** How an ask to run statements stands. */
export async function statementAsk(dbId: string, requestId: string): Promise<StatementAsk> {
  return get<StatementAsk>(`/api/v1/databases/${encodeURIComponent(dbId)}/statements/${encodeURIComponent(requestId)}`)
}

/**
 * Removes a session's stored recording. Admins only; the host name is typed
 * back and a reason given, and both the session and the audit log keep them.
 * `fileNotDeleted` says the session no longer has the recording but storage
 * would not delete the file.
 */
export async function removeRecording(
  id: string,
  confirm: string,
  reason: string,
): Promise<{ removed: boolean; fileNotDeleted?: string }> {
  return send('DELETE', `/api/v1/sessions/${encodeURIComponent(id)}/recording`, { confirm, reason })
}

export async function deleteDatabase(id: string): Promise<void> {
  await send('DELETE', `/api/v1/databases/${encodeURIComponent(id)}`)
}

export async function dbAssignments(id: string): Promise<DBAssignment[]> {
  return get<DBAssignment[]>(`/api/v1/databases/${encodeURIComponent(id)}/assignments`)
}

export async function setDBAssignment(
  id: string,
  input: { teamId?: string; userEmail?: string; level: DBLevel; needsApproval: boolean },
): Promise<DBAssignment[]> {
  return send<DBAssignment[]>('PUT', `/api/v1/databases/${encodeURIComponent(id)}/assignments`, input)
}

export async function removeDBAssignment(id: string, assignmentId: string): Promise<void> {
  await send('DELETE',
    `/api/v1/databases/${encodeURIComponent(id)}/assignments/${encodeURIComponent(assignmentId)}`)
}

export async function requestDatabaseAccess(
  id: string,
  input: { level: DBLevel; justification: string; durationMinutes: number },
): Promise<AccessRequest> {
  return post<AccessRequest>(`/api/v1/databases/${encodeURIComponent(id)}/requests`, input)
}

/**
 * A ticket to open a database. The answer names the level the session will
 * open at and the Postgres role it opens as; the WebSocket's principal is
 * `role@level`, which the ticket is bound to.
 */
export async function databaseTicket(
  id: string,
  level?: DBLevel,
): Promise<{ ticket: string; level: DBLevel; role: string } | { error: string }> {
  const res = await apiFetch(`${BASE}/api/v1/databases/${encodeURIComponent(id)}/ticket`, {
    method: 'POST',
    credentials: 'include',
    headers: {
      'Content-Type': 'application/json',
      ...(TOKEN ? { Authorization: `Bearer ${TOKEN}` } : {}),
    },
    body: JSON.stringify(level ? { level } : {}),
  })
  const body = (await res.json()) as { ticket?: string; level?: DBLevel; role?: string; error?: string }
  if (!res.ok || !body.ticket || !body.level || !body.role) {
    return { error: humanizeError(res.status, body.error) }
  }
  return { ticket: body.ticket, level: body.level, role: body.role }
}

/** The WebSocket a database session runs over. */
export const postgresEndpoint = `${BASE}/api/v1/postgres`

/* ── Updating a server's agent ─────────────────────────────────────────── */

/** What an agent says about updating itself, as it reported it. */
export interface AgentUpdateStatus {
  supported: boolean
  reason?: string
  /** Whether the agent can be restarted from the console; absent from an agent older than restarts. */
  restartable?: boolean
  restart_reason?: string
  /** The status is about a restart rather than an update. */
  restart?: boolean
  id?: string
  from?: string
  target?: string
  state?: 'downloading' | 'waiting' | 'restarting' | 'done' | 'rolled_back' | 'failed' | 'cancelled'
  message?: string
  sessions?: number
  at?: string
  /** The update changed nothing and can simply be asked again (another package install was in the way). */
  retry?: boolean
}

export interface AgentUpdateView {
  hostname: string
  enrolled: boolean
  agentVersion: string
  agentLastSeenAt: string | null
  activeSessions: number
  /**
   * The version agents are offered: the newest agent release the console
   * found, or its own version when that is newer. '' when there is neither.
   */
  latest: string
  /** This control plane's own release, '' when it was built from source. */
  consoleVersion: string
  /** Null from an agent too old to update itself from the console. */
  status: AgentUpdateStatus | null
  /** restart: a restart on the version the agent runs, rather than an update to version. */
  request: { id: string; version: string; now: boolean; restart?: boolean; requestedAt: string; requestedBy: string } | null
}

export async function agentUpdate(assetId: string): Promise<AgentUpdateView> {
  return get(`/api/v1/assets/${encodeURIComponent(assetId)}/agent/update`)
}

export async function requestAgentUpdate(assetId: string, body: { version?: string; now?: boolean }): Promise<unknown> {
  return send('POST', `/api/v1/assets/${encodeURIComponent(assetId)}/agent/update`, body)
}

export async function requestAgentRestart(assetId: string, body: { now?: boolean }): Promise<unknown> {
  return send('POST', `/api/v1/assets/${encodeURIComponent(assetId)}/agent/restart`, body)
}

export async function cancelAgentUpdate(assetId: string): Promise<unknown> {
  return send('DELETE', `/api/v1/assets/${encodeURIComponent(assetId)}/agent/update`)
}

/** Where one server's agent stands against the version agents are offered. */
export type AgentFleetState = 'current' | 'behind' | 'updating' | 'held' | 'cannot' | 'too_old' | 'not_reported'

export interface AgentFleetRow {
  assetId: string
  hostname: string
  agentVersion: string
  agentLastSeenAt: string | null
  activeSessions: number
  status: AgentUpdateStatus | null
  request: AgentUpdateView['request']
  state: AgentFleetState
  /** What keeps a held or cannot agent where it is. */
  why?: string
}

/** Every server's agent, for the Servers page. */
export interface AgentFleetView {
  latest: string
  consoleVersion: string
  /** The newest release found on GitHub; null when none was, or it does not look. */
  release: { version: string; publishedAt: string; page: string } | null
  /** When the console last looked for releases; null when it does not look. */
  checkedAt: string | null
  checkFailure?: string
  /** Whether agents update on their own when a newer version is out. */
  automatic: boolean
  servers: AgentFleetRow[]
  behind: number
  updating: number
}

export async function agentFleet(): Promise<AgentFleetView> {
  return get('/api/v1/agents/updates')
}

export interface AgentFleetUpdateResult {
  version: string
  asked: string[]
  skipped: { hostname: string; why: string }[]
}

/** Asks every agent that is behind, or the hostnames named, to update. */
export async function updateAgentFleet(body: { hostnames?: string[]; now?: boolean }): Promise<AgentFleetUpdateResult> {
  return send<AgentFleetUpdateResult>('POST', '/api/v1/agents/updates', body)
}

export async function setAgentAutoUpdate(on: boolean): Promise<unknown> {
  return send('PUT', '/api/v1/agents/updates/automatic', { on })
}

/** Whether release a comes before b: 1.9.0 before 1.10.0, 1.2.0-rc.1 before 1.2.0. */
export function versionBefore(a: string, b: string): boolean {
  const parse = (v: string) => {
    const m = /^v?(\d+)\.(\d+)\.(\d+)(?:-(.+))?$/.exec(v)
    return m ? { n: [Number(m[1]), Number(m[2]), Number(m[3])], pre: m[4] ?? '' } : null
  }
  const pa = parse(a)
  const pb = parse(b)
  if (!pa || !pb) return !pa && !!pb
  for (let i = 0; i < 3; i++) if (pa.n[i] !== pb.n[i]) return pa.n[i]! < pb.n[i]!
  if (pa.pre === pb.pre || pa.pre === '') return false
  if (pb.pre === '') return true
  return pa.pre < pb.pre
}

/* ── Database backups ───────────────────────────────────────────────────── */

export const dbPath = (id: string) => `/api/v1/databases/${encodeURIComponent(id)}`

export async function databaseBackups(id: string): Promise<BackupsView> {
  return get(`${dbPath(id)}/backups`)
}

export async function backupCatalog(id: string): Promise<{ catalog: BackupCatalog; keyId: string }> {
  return get(`${dbPath(id)}/backups/catalog`)
}

/** Starts a backup now; the answer is the running row. */
export async function startBackup(id: string, input: {
  reason?: string; destination?: BackupDestination; kind?: BackupKind; format?: BackupFormat
  /** The backup destination; '' is the control plane's storage, left out the schedule's. */
  target?: string
  /** Back up only this (a Postgres logical full); left out, the whole database. */
  selection?: BackupSelection | null
}): Promise<DatabaseBackup> {
  return post<DatabaseBackup>(`${dbPath(id)}/backups`, input)
}

/** The schemas, tables and functions a backup can be limited to (Postgres). */
export async function backupObjects(id: string): Promise<DatabaseObjects> {
  return get(`${dbPath(id)}/backups/objects`)
}

export async function cancelBackup(id: string, backupId: string): Promise<void> {
  await post(`${dbPath(id)}/backups/${encodeURIComponent(backupId)}/cancel`, {})
}

export async function deleteBackup(id: string, backupId: string): Promise<void> {
  await send('DELETE', `${dbPath(id)}/backups/${encodeURIComponent(backupId)}`)
}

export async function pinBackup(id: string, backupId: string, pinned: boolean): Promise<DatabaseBackup> {
  return post<DatabaseBackup>(`${dbPath(id)}/backups/${encodeURIComponent(backupId)}/pin`, { pinned })
}

/** The encrypted file; the browser downloads it as is. */
export function backupDownloadUrl(id: string, backupId: string): string {
  return `${BASE}${dbPath(id)}/backups/${encodeURIComponent(backupId)}/download`
}

export async function restoreBackup(id: string, backupId: string, input: {
  mode: 'new' | 'replace'; newName?: string; reason?: string; confirm?: string
  /** SQL Server: stop inside this log backup at this moment (ISO). */
  stopAt?: string
}): Promise<DatabaseRestore> {
  return post<DatabaseRestore>(`${dbPath(id)}/backups/${encodeURIComponent(backupId)}/restore`, input)
}

export async function cancelRestore(id: string, restoreId: string): Promise<void> {
  await post(`${dbPath(id)}/restores/${encodeURIComponent(restoreId)}/cancel`, {})
}

/** Puts the copy a replace kept back in place of the restored database. */
export async function undoRestore(id: string, restoreId: string, confirm: string): Promise<DatabaseRestore> {
  return post<DatabaseRestore>(`${dbPath(id)}/restores/${encodeURIComponent(restoreId)}/undo`, { confirm })
}

/* ── Streaming replicas on managed servers ──────────────────────────────── */

export async function databaseReplicas(id: string): Promise<DatabaseReplica[]> {
  return get(`${dbPath(id)}/replicas`)
}

/** Asks for a streaming replica of the database's server on another server; it waits for an approver. */
export async function askReplica(id: string, input: {
  assetId: string; name: string; replicaAddress?: string; primaryAddress?: string; reason: string
  purpose: ReplicaPurpose; applyDelayS?: number
}): Promise<DatabaseReplica> {
  return post<DatabaseReplica>(`${dbPath(id)}/replicas`, input)
}

/** Changes what a node is for, or a standby's delay. A failover node leaves or joins the cluster with it. */
export async function changeReplica(id: string, replicaId: string, input: { purpose?: ReplicaPurpose; applyDelayS?: number }): Promise<DatabaseReplica> {
  return send<DatabaseReplica>('PUT', `${dbPath(id)}/replicas/${encodeURIComponent(replicaId)}`, input)
}

/** Where a standby is, read from the standby itself. */
export async function standbyReplay(id: string, replicaId: string): Promise<StandbyReplay> {
  return get(`${dbPath(id)}/replicas/${encodeURIComponent(replicaId)}/replay`)
}

/** Stops or restarts a standby applying changes. */
export async function pauseStandby(id: string, replicaId: string, pause: boolean): Promise<StandbyReplay> {
  return post<StandbyReplay>(`${dbPath(id)}/replicas/${encodeURIComponent(replicaId)}/${pause ? 'pause' : 'resume'}`, {})
}

/** The database's read endpoint, if any, and the target groups it could be. */
export async function readEndpoint(id: string): Promise<ReadEndpointView> {
  return get(`${dbPath(id)}/read-endpoint`)
}

/**
 * Makes a target group the read endpoint. Argus puts the members in at once, or, on a production
 * account, answers with the change that waits for a second person in Approvals.
 */
export async function setReadEndpoint(id: string, input: {
  accountId: string; region: string; targetGroup: string; includePrimary: boolean; reason?: string
}): Promise<ReadEndpoint | ReadEndpointAsk> {
  return send<ReadEndpoint | ReadEndpointAsk>('PUT', `${dbPath(id)}/read-endpoint`, input)
}

/** Takes out what Argus put in and stops keeping the target group. */
export async function removeReadEndpoint(id: string): Promise<void> {
  await send('DELETE', `${dbPath(id)}/read-endpoint`)
}

export async function backupSchedule(id: string): Promise<BackupSchedule> {
  return get(`${dbPath(id)}/backup-schedule`)
}

export async function setBackupSchedule(id: string, input: Pick<BackupSchedule,
  'enabled' | 'every' | 'atHour' | 'atMinute' | 'weekday' | 'destination' | 'keepLast' | 'keepDays'>
  & Partial<Pick<BackupSchedule, 'targetId' | 'selection' | 'testEvery' | 'testHour' | 'testMinute' | 'testWeekday' | 'testChecks'
    | 'verifyAll' | 'integrity'
    | 'diffEvery' | 'diffHour' | 'diffMinute' | 'diffWeekday' | 'incrEvery' | 'incrHour' | 'incrMinute' | 'incrWeekday'>>): Promise<BackupSchedule> {
  return send<BackupSchedule>('PUT', `${dbPath(id)}/backup-schedule`, input)
}

/** Test-restores a backup now: into a throwaway copy on the same server, checked and dropped. */
export async function testBackup(id: string, backupId: string): Promise<BackupTest | { state: 'starting' }> {
  return post(`${dbPath(id)}/backups/${encodeURIComponent(backupId)}/test`, {})
}

/** One test restore with its full report, rows by table included. */
export async function backupTest(id: string, testId: string): Promise<BackupTest> {
  return get(`${dbPath(id)}/backup-tests/${encodeURIComponent(testId)}`)
}

export async function cancelBackupTest(id: string, testId: string): Promise<void> {
  await post(`${dbPath(id)}/backup-tests/${encodeURIComponent(testId)}/cancel`, {})
}

/** Runs checks against the live database, read only, so a typo shows before they are saved. */
export async function tryBackupChecks(id: string, checks: TestCheck[]): Promise<{ checks: CheckResult[] }> {
  return post(`${dbPath(id)}/backup-checks`, { checks })
}

/* ── Organizations ──────────────────────────────────────────────────────── */

/** Every organization on this control plane. Platform owners only. */
export async function organizations(): Promise<Organization[]> {
  return get<Organization[]>('/api/v1/platform/organizations')
}

/**
 * Creates an organization. The person creating it is always one of its
 * owners, signing in with the account they have; name a first owner only to
 * make a new account there for someone else.
 */
export async function createOrganization(input: {
  slug: string
  name: string
  ownerEmail?: string
  ownerName?: string
  ownerPassword?: string
}): Promise<Organization> {
  return post<Organization>('/api/v1/platform/organizations', input)
}

/** Changes an organization's display name. Its short name stays as it is. */
export async function renameOrganization(id: string, name: string): Promise<Organization> {
  return post<Organization>(`/api/v1/platform/organizations/${encodeURIComponent(id)}/name`, { name })
}

/** Switches an organization off, or back on. */
export async function setOrganizationDisabled(id: string, disabled: boolean): Promise<Organization> {
  return post<Organization>(
    `/api/v1/platform/organizations/${encodeURIComponent(id)}/${disabled ? 'disable' : 'enable'}`, {})
}

/* ── Global's users ─────────────────────────────────────────────────────── */

/**
 * One of the people who manage Argus itself: updates, backups, setup, the
 * Argus-wide settings and the organizations. Their sign-in lives in Global;
 * they are in an organization only where they joined it with a role.
 */
export interface GlobalUser {
  email: string
  displayName: string
  mfaEnrolled: boolean
  grantedAt: string
  /** "upgrade" when the upgrade that introduced Global made them one. */
  grantedBy: string
  /** The role they had where their sign-in was before the upgrade. */
  fromRole?: string
  fromOrg?: { id: string; slug: string; name: string }
  /** The organizations they are in, and as what. */
  roles: { id: string; slug: string; name: string; role: string }[]
}

export async function globalUsers(): Promise<GlobalUser[]> {
  return get<GlobalUser[]>('/api/v1/platform/users')
}

/** A new user in Global, with a password of their own. They are in no organization yet. */
export async function addGlobalUser(u: { email: string; displayName: string; password: string }): Promise<{ email: string }> {
  return post('/api/v1/platform/users', u)
}

/** Removes them from Global. Their sign-in lived there, so it stops working everywhere. */
export async function removeGlobalUser(email: string): Promise<void> {
  await send('DELETE', `/api/v1/platform/users/${encodeURIComponent(email)}`)
}

/** Adds a Global user (you, unless another is named) to an organization with a role. */
export async function joinOrganization(orgId: string, role: string, email?: string): Promise<{ org: string; role: string }> {
  return post(`/api/v1/platform/organizations/${encodeURIComponent(orgId)}/members`, { role, ...(email ? { email } : {}) })
}

/** Takes a Global user out of an organization. Its history of them stays. */
export async function leaveOrganization(orgId: string, email: string): Promise<void> {
  await send('DELETE', `/api/v1/platform/organizations/${encodeURIComponent(orgId)}/members/${encodeURIComponent(email)}`)
}

/* ── Control plane status ───────────────────────────────────────────────── */

/** How argus-control itself is doing. Platform owners only. */
export interface ControlStatus {
  version: string
  hostname: string
  startedAt: string
  uptimeSeconds: number
  checkedAt: string
  machine: {
    os?: string
    cores: number
    load1?: number
    /** Nil on the first look, which has nothing to compare against. */
    cpuBusy?: number
    memTotal?: number
    memAvailable?: number
    disks: { path: string; use: string; total: number; avail: number }[]
  }
  process: { memoryBytes: number; goroutines: number; tunnels: number; goVersion: string }
  database: {
    ok: boolean
    error?: string
    latencyMs: number
    version?: string
    name?: string
    inUse: number
    open: number
    max: number
    sizeBytes?: number
    /** The largest tables; a row with no name is everything else. */
    tables: { name: string; bytes: number }[]
    measuredAt?: string
  }
  /** Absent when the database could not be asked. */
  fleet?: {
    organizations: number
    agentsEnrolled: number
    agentsConnected: number
    sessionsActive: number
    sessionsSilent: number
    sessionsToday: number
    measuredAt: string
  }
  recordings: {
    where: '' | 'bucket' | 'directory'
    location?: string
    count: number
    bytes: number
    weekBytes: number
    oldest?: string
    measuredAt?: string
    lastUpload?: string
    lastFailure?: string
    lastUploadError?: string
    /**
     * The copy into the bucket of recordings this server kept on its own
     * disk before a bucket was configured. Absent when there is none.
     */
    fromHost?: {
      from: string; copied: number; already: number; failed: number; done: boolean
      lastError?: string; lastPass?: string
    }
  }
  certificate?: { subject: string; notAfter: string; daysLeft: number; managed: boolean }
  errors: {
    lastHour: number
    sinceStart: number
    recent: { at: string; op: string; message: string; count: number }[]
  }
  problems: StatusProblem[]
}

export interface StatusProblem {
  severity: 'critical' | 'warning'
  area: 'database' | 'disk' | 'memory' | 'certificate' | 'recordings' | 'errors'
  title: string
  detail?: string
}

export async function controlStatus(): Promise<ControlStatus> {
  return get<ControlStatus>('/api/v1/platform/status')
}

/* ── Updating the control plane itself ─────────────────────────────────── */

export type ControlUpdateState =
  | 'waiting' | 'requested' | 'downloading' | 'backing_up' | 'installing' | 'restarting'
  | 'rolling_back' | 'done' | 'rolled_back' | 'failed' | 'cancelled'

/** One update of argus-control, as its helper and the control plane report it. */
export interface ControlUpdateStatus {
  id: string
  from: string
  target: string
  requested_by?: string
  state: ControlUpdateState
  message: string
  steps?: { state: ControlUpdateState; message: string; at: string }[]
  at: string
}

/** Settings › Argus itself › Updates, as GET /api/v1/platform/update returns it. */
export interface ControlUpdateView {
  running: string
  hostname: string
  supported: boolean
  reason?: string
  newest: { version: string; publishedAt: string; page: string } | null
  newer: boolean
  /** Whether this control plane looks for releases, and so can be asked to look now. */
  releaseChecks: boolean
  checkedAt?: string
  checkFailure?: string
  rollback?: {
    known: boolean
    reason?: string
    added: number
    breaking: { name: string; why?: string }[]
  }
  sessions: { held: number; ending: number; terminals: number; desktops: number; databases: number }
  update: ControlUpdateStatus | null
  helperLate?: boolean
  /** This control plane's own clock; absent when it is not checked. */
  clock?: ControlClock
}

/* ── Server clocks ───────────────────────────────────────────────────────── */

/** What an agent says about its server's clock (tunnel.ClockBeat). */
export interface ClockBeat {
  now: string
  ntp?: boolean
  synced?: boolean
  service?: string
  source?: string
  reason?: string
  canSync: boolean
}

/** One sync of a server's clock: network time turned on and the clock stepped. */
export interface ClockSync {
  id: string
  hostname: string
  assetHostname: string
  state: 'awaiting_approval' | 'queued' | 'running' | 'done' | 'failed' | 'cancelled' | 'denied'
  auto: boolean
  reason: string
  requestedBy: string
  requestedAt: string
  decidedBy?: string
  decidedAt?: string
  sentAt?: string
  finishedAt?: string
  message: string
  commands: string[]
}

export type ClockState = 'ok' | 'off' | 'unsynced' | 'unknown' | 'stale' | 'none'

export interface ServerClock {
  assetId: string
  hostname: string
  alias?: string
  agent: string
  controlHost: boolean
  production: boolean
  beat: ClockBeat | null
  /** How far the clock is from the right time, ahead when positive. */
  offsetMs: number | null
  /** The offset is against the control plane's clock only: its own could not be checked. */
  vsControl: boolean
  at: string | null
  state: ClockState
  words: string
  sync: ClockSync | null
}

/** This control plane's own clock, against its reference on the internet. */
export interface ControlClock {
  reference: string
  offsetMs: number | null
  checkedAt: string | null
  failure?: string
  off: boolean
  words: string
}

export interface ClocksView {
  control: ControlClock | null
  servers: ServerClock[]
  wrong: number
}

export async function controlUpdate(): Promise<ControlUpdateView> {
  return get<ControlUpdateView>('/api/v1/platform/update')
}

/** Asks for the newest release now; answers with the page as it then stands. */
export async function checkControlUpdate(): Promise<ControlUpdateView> {
  return send<ControlUpdateView>('POST', '/api/v1/platform/update/check')
}

export async function requestControlUpdate(body: { version: string; when: 'idle' | 'now' }): Promise<ControlUpdateStatus> {
  return send<ControlUpdateStatus>('POST', '/api/v1/platform/update', body)
}

export async function cancelControlUpdate(): Promise<ControlUpdateStatus> {
  return send<ControlUpdateStatus>('DELETE', '/api/v1/platform/update')
}

/** Whether an update of argus-control is under way, for everyone's banner. */
export async function controlUpdateBanner(): Promise<{ active: boolean; state?: ControlUpdateState; target?: string }> {
  return get('/api/v1/control-update')
}

/* ── Console alerts (the bell) ──────────────────────────────────────────── */

export type AlertKind = 'approval' | 'signin' | 'session' | 'security' | 'server' | 'backup' | 'data' | 'updates' | 'resources' | 'cloud' | 'website' | 'network'

/** One alert under the bell, as GET /api/v1/alerts returns it. */
export interface ConsoleAlert {
  seq: number
  at: string
  kind: AlertKind
  severity: 'info' | 'warning' | 'critical'
  title: string
  detail: string
  /** A console path, or empty. */
  link: string
  read: boolean
  /**
   * Set once what the alert asked for is over: "Approved by …", "Cancelled
   * by …". A closed alert is not unread and asks nobody to act.
   */
  closed?: string
  closedAt?: string
}

export interface AlertPage {
  alerts: ConsoleAlert[]
  /** Unread alerts, counted up to 100. */
  unread: number
  more: boolean
}

/** What one person chose for their bell. Saved on their account. */
export interface AlertPrefs {
  muted: AlertKind[]
  newDevicesOnly: boolean
  popup: boolean
  sound: boolean
}

/** The server-sent events stream behind the bell. */
export function alertStreamURL(): string {
  // EventSource sends no headers, so the development token, when there is
  // one, rides in the query, where the control plane also looks for it.
  return `${BASE}/api/v1/alerts/stream${TOKEN ? `?token=${encodeURIComponent(TOKEN)}` : ''}`
}

/** The server-sent events stream of one server's usage, every couple of seconds. */
export function usageLiveURL(assetId: string): string {
  return `${BASE}/api/v1/assets/${encodeURIComponent(assetId)}/usage/live${TOKEN ? `?token=${encodeURIComponent(TOKEN)}` : ''}`
}

export async function consoleAlerts(unread: boolean, before?: number): Promise<AlertPage> {
  const q = new URLSearchParams()
  if (unread) q.set('unread', '1')
  if (before) q.set('before', String(before))
  const qs = q.toString()
  return get<AlertPage>(`/api/v1/alerts${qs ? `?${qs}` : ''}`)
}

/**
 * Switches Home's live dashboard on or off on one of this browser's alert
 * streams. On again is also how a tab that missed an update asks for all of it.
 */
export async function streamHome(stream: string, on: boolean): Promise<void> {
  await post<unknown>(`/api/v1/alerts/stream/${encodeURIComponent(stream)}/home`, { on })
}

export async function markAlertsRead(input: { seqs?: number[]; upTo?: number }): Promise<void> {
  await post<{ ok: boolean }>('/api/v1/alerts/read', input)
}

export async function alertPrefs(): Promise<AlertPrefs> {
  return get<AlertPrefs>('/api/v1/alerts/preferences')
}

export async function saveAlertPrefs(p: AlertPrefs): Promise<AlertPrefs> {
  return send<AlertPrefs>('PUT', '/api/v1/alerts/preferences', p)
}

/* ── Operating system updates ──────────────────────────────────────────── */

/** One package that can be upgraded, as the server's agent reported it. */
export interface PackageUpdate {
  name: string
  installed?: string
  available: string
  security?: boolean
  /** Where it comes from: a repository, or a security advisory and its severity. */
  origin?: string
  /** Pulled in new by an upgrade rather than upgraded itself. */
  new?: boolean
  /** Takes effect only after a reboot (a kernel, for one). */
  reboot?: boolean
}

export interface PackageReport {
  checked_at: string
  manager?: 'apt' | 'dnf' | 'yum' | 'zypper' | string
  supported: boolean
  reason?: string
  /** The last look failed; the updates are from the one before. */
  error?: string
  updates: PackageUpdate[]
  security_patches?: number
  reboot_required?: boolean
  /**
   * What dpkg left half installed or half configured, as an upgrade that failed part way leaves it. The server
   * must not be rebooted while there is any; newer agents only.
   */
  unfinished?: string[]
  /** Which hung apt the last look stopped to free apt's lock; newer agents only. */
  apt_stopped?: string
  utc_offset_minutes: number
  /** The operating system's release and the next one it can move to; absent from an older agent. */
  release?: ReleaseInfo
  /** PostgreSQL's major versions on the server; apt servers with postgresql-common, newer agents only. */
  postgres?: PostgresUpkeep
  /** What an apt_sources_fix run can put right in apt's sources; absent when nothing needs it. */
  apt_sources?: AptSourcesFix
}

/** A PostgreSQL cluster, as pg_lsclusters lists it. */
export interface PgCluster {
  version: string
  name: string
  port: number
  online: boolean
  data_dir?: string
}

/** PostgreSQL around updates: a newer client, a cluster that can move up, an old one left behind. */
export interface PostgresUpkeep {
  clusters: PgCluster[]
  /** psql from a newer major version than any cluster: harmless. */
  newer_client?: { client: string; server: string; server_psql?: string }
  /** The one running cluster a postgres_upgrade run can move to a newer major version. */
  upgrade?: {
    from: string
    cluster: string
    port: number
    to: string
    packages: string[]
    /** An empty cluster of the new version the package made, dropped first. */
    drop_empty?: boolean
    size_bytes: number
    free_bytes: number
    method: 'dump' | 'upgrade' | string
    /** Logical replication slots: subscribers elsewhere reading this cluster's changes. */
    logical_slots?: string[]
    /** Subscriptions this cluster itself has. */
    subscriptions?: string[]
    /** Logical slots pg_upgrade would refuse: no reader, or lost. They stop the run; absent from an older agent, which words them as blockers. */
    waiting_slots?: { name: string; lost?: boolean }[]
    blockers?: string[]
    /** The old version's extension packages with no build for the new one that no database uses; absent from an older agent. */
    unused?: string[]
    /** What to know that does not stop the run: a newer version passed over. */
    notes?: string[]
  }
  /** The stopped cluster an upgrade left, which a postgres_drop_old run removes. */
  old_cluster?: {
    version: string
    cluster: string
    port: number
    current: string
    packages?: string[]
    backups?: string[]
  }
  /** Clusters whose databases need their indexes rebuilt after the system's collation version changed. */
  collation?: {
    version: string
    cluster: string
    port: number
    databases: string[]
    recorded?: string
    actual?: string
  }[]
}

/**
 * Files apt ignores, apt.postgresql.org turned off or on another release, and
 * sources apt could not reach on its last refresh.
 */
export interface AptSourcesFix {
  leftovers?: { name: string; noticed?: boolean; movable: boolean; why?: string }[]
  pgdg?: { file: string; disabled?: boolean; suites: string[]; want: string }
  /** The check went on with the rest; a run can turn off the movable ones. */
  unreachable?: AptUnreachable[]
  /** Third-party sources apt refused; a run points or turns off those with an action. */
  refused?: AptRefused[]
  /** Third-party sources apt would not read for their signature; a run installs the key or turns them off. */
  unsigned?: AptUnsigned[]
  /** The country mirror apt could not reach while the main archive answers; a run points apt there. */
  mirror?: AptMirror
  fingerprint: string
}

/** A country mirror of the system's archive that stopped answering, and the main archive to use instead. */
export interface AptMirror {
  host: string
  to: string
  why: string
  /** Sources files naming the mirror, under /etc/apt. */
  files: string[]
}

/**
 * A third-party source apt would not read because it could not check the
 * repository's signature: the key its entry trusts is missing, expired,
 * revoked, or signed in a way apt no longer accepts.
 */
export interface AptUnsigned {
  uri: string
  host: string
  suite: string
  problem: 'missing' | 'expired' | 'revoked' | 'weak' | 'unverified'
  /** The key ids or fingerprints apt named. */
  keys?: string[]
  /** apt's own words about the signature. */
  why?: string
  file?: string
  /** The keyring the entry trusts now. */
  signed_by?: string
  /** Where the vendor publishes its key, when Argus knows; key_file where a run puts it. */
  key_url?: string
  key_file?: string
  /** What a run does: install the vendor's key, turn the source off, or neither (why_not). */
  action?: 'key' | 'off'
  why_not?: string
}

/**
 * A third-party source apt refused: its repository has no Release file for
 * the suite the entry names, as after a release upgrade.
 */
export interface AptRefused {
  uri: string
  host: string
  /** The suites apt refused: "noble", "noble-updates". */
  suites: string[]
  /** The codename the server runs: "resolute". */
  release?: string
  file?: string
  /** Where the repository really is, when the entry names another place. */
  address?: string
  /** The suite the repository serves, to point the entry at. */
  want?: string
  /** The repository answered Argus at all. */
  asked: boolean
  /** What a run does: point it at want, turn it off, or neither (why_not). */
  action?: 'point' | 'off'
  why_not?: string
}

/** A source apt could not reach: a dead third-party repository, say. */
export interface AptUnreachable {
  url: string
  host: string
  /** apt's own words: "Could not connect to … connection timed out". */
  why: string
  /** The sources file under /etc/apt that lists it. */
  file?: string
  movable: boolean
  why_not?: string
}

/** A server's operating system release, and the next one, as its agent works it out. */
export interface ReleaseInfo {
  distro: string
  /** What runs now: "Ubuntu 22.04.5 LTS", and its version, "22.04". */
  current: string
  version: string
  /** The version an upgrade ends on ("24.04") and how to say it; absent when none is newer. */
  next?: string
  next_name?: string
  /** What does the upgrade: do-release-upgrade, apt or leapp. */
  tool?: string
  /** Why this server cannot be upgraded from the console at all. */
  reason?: string
  /** Why not now: each something a person can fix first. */
  blockers?: string[]
  /** What is installed that no apt source offers, which the upgrade cannot carry over. */
  stranded?: StrandedPackages
  /** RabbitMQ stands in the way, and a prepare_rabbitmq run can clear it. */
  prepare_rabbitmq?: boolean
  /** What the upgrade does that does not stop it: a database vendor's apt source kept or turned off. */
  notes?: string[]
}

/** Installed packages no apt source offers: the ones the agent showed nothing uses, and why it keeps the rest. */
export interface StrandedPackages {
  count: number
  unused?: string[]
  kept?: { name: string; why: string }[]
  /** How many the upgrader will not remove (postgresql-*). */
  protected?: number
}

export type PackageMode = 'off' | 'notify' | 'security' | 'all'
export type PackageReboot = 'never' | 'if_needed'

export interface PackageRule {
  id?: string
  position: number
  /** '' is every server no other rule names. */
  tag: string
  mode: PackageMode
  /** 0 is Sunday, by the server's own clock. */
  windowDays: number[]
  windowStartMinute: number
  windowMinutes: number
  reboot: PackageReboot
  needsApproval: boolean
  /**
   * What happens when a server offers its next operating system release:
   * 'manual' (an admin upgrades it from the Updates tab) or 'auto' (Argus
   * upgrades it in the release window, once the release has been offered
   * for releaseDelayDays). Absent from an older control plane: manual.
   */
  release?: PackageReleaseMode
  releaseWindowDays?: number[]
  releaseWindowStartMinute?: number
  releaseWindowMinutes?: number
  releaseDelayDays?: number
}

export type PackageReleaseMode = 'manual' | 'auto'

/** The automatic release upgrade that failed and stopped the rest until an admin resumes them. */
export interface ReleasePause {
  runId: string
  hostname: string
  release: string
  state: 'failed' | 'interrupted'
  at: string
}

export interface PackagePolicy {
  rules: PackageRule[]
  holds: string[]
  /** The one IANA zone every window runs on, such as UTC; '' or absent for each server's own clock. */
  timeZone?: string
  /** Read only; absent when automatic release upgrades are not paused. */
  releasePause?: ReleasePause | null
}

/** When a server's rule upgrades the release it offers on its own (control: AutoRelease). */
export interface AutoRelease {
  release: string
  offeredAt: string | null
  /** When the rule's wait after the release was offered is over. */
  from: string | null
  /** The first moment at or after `from` that a release window is open. */
  nextWindow: string | null
  delayDays: number
  /** What stands in the way other than time; empty when only the clock does. */
  waiting?: string
  paused?: ReleasePause | null
}

export type PackageRunState =
  | 'awaiting_approval' | 'waiting' | 'queued' | 'running' | 'rebooting'
  | 'done' | 'failed' | 'interrupted' | 'cancelled' | 'denied'

export interface RunOutcome {
  changed: 'yes' | 'no' | 'unknown'
  why?: string
  next?: string[]
}

export interface PackageRun {
  id: string
  hostname: string
  assetHostname: string
  assetId?: string
  mode: 'all' | 'security' | 'selected' | 'reboot' | 'install' | 'remove' | 'script'
    | 'file_install' | 'app_install' | 'app_uninstall' | 'app_disable' | 'app_restore' | 'release_upgrade'
    | 'prepare_rabbitmq' | 'postgres_upgrade' | 'postgres_drop_old' | 'apt_sources_fix' | 'postgres_reindex'
  /** A release upgrade: the version it goes to, as it was approved. */
  release?: string
  /** A PostgreSQL run: "17/main:19" for an upgrade, "17/main" for removing the old cluster. */
  target?: string
  packages: string[]
  holds: string[]
  reboot: PackageReboot
  trigger: 'manual' | 'automatic'
  state: PackageRunState
  requestedBy: string
  requestedAt: string
  decidedBy: string | null
  decidedAt: string | null
  sentAt: string | null
  startedAt: string | null
  finishedAt: string | null
  updatedAt: string
  step: string
  message: string
  planned: number
  upgraded: { name: string; from?: string; to: string }[]
  restarted: string[]
  rebootRequired: boolean
  rebooted: boolean
  log?: string
  /**
   * How a run that ended badly is to be read, from the agent: whether the
   * server changed, why it stopped, what to do next (commands in backticks).
   * Absent for runs from older agents.
   */
  outcome?: RunOutcome
  /** When the run reached each step; absent from older agents. */
  steps?: { step: string; at: string }[]
  batchId: string | null
  batchPosition: number | null
  /** An install or a removal: what it was asked for, and how. */
  items?: { name: string; version?: string; label?: string }[]
  purge?: boolean
  /** A removal that deleted (or deletes) the data it kept. */
  deleteData?: boolean
  /** Database entries the removal takes out of Argus when it finishes. */
  retireDatabases?: { id: string; name: string }[]
  startServices?: boolean
  /** The services an install started. */
  started?: string[]
  previewId?: string | null
  undoOf?: string | null
  /** An app install on a device: the library file it hands the device. */
  softwareFileId?: string
  softwareFileName?: string
  /** A script run: which version, which part, its plain values, and what changed. */
  scriptVersionId?: string
  scriptName?: string
  scriptAction?: 'install' | 'uninstall'
  scriptParams?: Record<string, string>
  scriptReport?: ScriptReport
}

/** What changed on a server while a script ran. */
export interface ScriptReport {
  exit: number
  packages?: { kind: 'add' | 'upgrade' | 'downgrade' | 'remove'; name: string; from?: string; to?: string }[]
  services_added?: string[]
  services_removed?: string[]
  ports_opened?: number[]
  ports_closed?: number[]
  folders_added?: string[]
  folders_removed?: string[]
  checked?: boolean
  installed?: boolean
  check_version?: string
  check_error?: string
}

/** A server's Updates tab. */
/** The middle of how long one mode's finished runs took (control: RunTypical). */
export interface RunTypical {
  runs: number
  ms: number
  /** Per planned package, from runs that planned some. */
  perPackageMs?: number
}

export interface PackagesView {
  hostname: string
  enrolled: boolean
  /** Whether its agent has said anything about packages; an older agent never does. */
  reported: boolean
  supported: boolean
  reason?: string
  /** Its agent reboots when asked; an older one must be updated first. */
  canReboot: boolean
  /** Its agent upgrades the operating system to its next release; an older one must be updated first. */
  canUpgradeRelease: boolean
  checking: boolean
  checkAsked: boolean
  report: PackageReport | null
  rule: PackageRule
  holds: string[]
  /** The organization's zone windows run on; absent for the server's own clock. */
  timeZone?: string
  /** The UTC offset windows run on now, in minutes; absent from an older control plane. */
  clockOffsetMinutes?: number
  nextWindow: string | null
  /** When the rule upgrades the release this server offers on its own; absent when it does not. */
  autoRelease?: AutoRelease | null
  /** When the server's agent last reported; absent from an older control plane. */
  heardAt?: string | null
  runs: PackageRun[]
  /**
   * How long finished runs of each mode took across the organization: the
   * time left for a run on a server that never did one. Absent from older
   * control planes, and when it could not be read.
   */
  typical?: Partial<Record<PackageRun['mode'], RunTypical>>
}

export interface PackageFleetRow {
  assetId: string
  hostname: string
  tags: string[]
  os: string
  reported: boolean
  supported: boolean
  reason?: string
  manager: string
  checkedAt: string | null
  error?: string
  updates: number
  security: number
  rebootRequired: boolean
  canReboot: boolean
  mode: PackageMode
  run: PackageRun | null
}

/* ── Log cleanup ─────────────────────────────────────────────────────────── */

export interface LogFile {
  path: string
  bytes: number
  modified: string
}

export type LogItemKind = 'journal' | 'rotated' | 'active' | 'container' | 'files' | 'iis' | 'winlogs' | 'temp' | 'dumps' | string

/** A group of logs the agent found: the journal, rotated files, a live log, a container's. */
export interface LogItem {
  key: string
  kind: LogItemKind
  title: string
  detail?: string
  root: string
  mount?: string
  bytes: number
  count: number
  oldest?: string
  newest?: string
  files?: LogFile[]
  /** Files not listed, beyond the agent's limit. */
  more?: number
  min_age_days?: number
}

/** A file deleted from disk but still held open, so its space is not freed. */
export interface LogOpenDeleted {
  pid: number
  fd: number
  process: string
  unit?: string
  path: string
  bytes: number
}

export interface LogProtected {
  title: string
  detail: string
  bytes: number
}

export interface LogEventLog {
  name: string
  bytes: number
  max_bytes: number
  retain?: boolean
  protected?: boolean
  records?: number
}

export interface LogDisk {
  mount: string
  fs: string
  total: number
  used: number
  avail: number
}

export interface LogReport {
  scanned_at: string
  os: string
  supported: boolean
  reason?: string
  error?: string
  disks: LogDisk[]
  items: LogItem[]
  open: LogOpenDeleted[]
  protected: LogProtected[]
  event_logs?: LogEventLog[]
  active_over: number
  utc_offset_minutes: number
}

/** What cleaning an item would do under the server's rule. */
export interface LogPreview {
  key: string
  does: string
  frees: number
  files: number
  automatic: boolean
}

export type LogMode = 'off' | 'disk' | 'daily'

export interface LogCleanupRule {
  id?: string
  position: number
  /** '' is every server no other rule names. */
  tag: string
  mode: LogMode
  diskPercent: number
  windowStartMinute: number
  windowMinutes: number
  rotatedKeepDays: number
  journalKeepDays: number
  journalMaxMb: number
  /** Empty live logs bigger than this, automatically; 0 never does. */
  activeOverMb: number
  activeKeepMb: number
  needsApproval: boolean
}

export interface LogCleanupPolicy {
  rules: LogCleanupRule[]
  /** Extra paths Argus may clean, as globs. */
  paths: string[]
  /** Extra paths Argus never touches. */
  protect: string[]
}

export type LogRunState =
  | 'awaiting_approval' | 'queued' | 'running'
  | 'done' | 'failed' | 'interrupted' | 'cancelled' | 'denied'

export interface LogRemoved {
  path: string
  action: 'deleted' | 'truncated' | 'emptied' | 'vacuumed' | 'restarted' | 'resized' | string
  bytes: number
  after?: number
  modified?: string
}

export interface LogRun {
  id: string
  hostname: string
  assetHostname: string
  assetId?: string
  trigger: 'manual' | 'automatic'
  state: LogRunState
  items: string[]
  summary: string
  plannedBytes: number
  reason: string
  requestedBy: string
  requestedAt: string
  decidedBy: string | null
  decidedAt: string | null
  sentAt: string | null
  startedAt: string | null
  finishedAt: string | null
  updatedAt: string
  step: string
  message: string
  freed: number
  removedCount: number
  /** The manifest; only on a run read by itself. */
  removed?: LogRemoved[]
  removedMore: number
  skipped: { path: string; why: string }[]
}

/** A server's Logs tab. */
export interface LogsView {
  hostname: string
  enrolled: boolean
  reported: boolean
  supported: boolean
  reason: string
  scanning: boolean
  scanAsked: boolean
  /** When the scan asked for was asked; absent from an older control plane. */
  scanAskedAt?: string | null
  /** The scan asked for went unanswered for 15 minutes, and may be asked again. */
  scanLate?: boolean
  /** Why the server's agent is not acting on what Argus sends it, "" when it is. */
  ordersRefused?: string
  report: LogReport | null
  previews: LogPreview[]
  rule: LogCleanupRule
  runs: LogRun[]
  /** What an admin types to clean: the server's short name. */
  confirm: string
}

export interface LogPick {
  items: string[]
  open: { pid: number; fd: number }[]
  restart: string[]
  eventLogs: { name: string; maxMb: number }[]
}
