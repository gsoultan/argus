import { queryOptions, useMutation, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api, type AssetQuery } from '~/lib/api'
import { SERVICE_NAMES, services as liveServices, type ServiceName } from '~/lib/live'
import {
  coverage as fetchCoverage,
  createEnrollToken,
  discoveredHosts,
  enrolHost,
  type EnrolGrant,
  enrolledAgents,
  revokeAgent,
  ignoreHost,
  isConfigured,
  databases as liveDatabases,
  databasesOnAsset as liveDatabasesOnAsset,
  database as liveDatabase,
  changeApproval as liveChangeApproval,
  databasePoolerSetup as liveDatabasePoolerSetup,
  dbAssignments as liveDBAssignments,
  createDatabase as liveCreateDatabase,
  updateDatabase as liveUpdateDatabase,
  deleteDatabase as liveDeleteDatabase,
  setDBAssignment as liveSetDBAssignment,
  removeDBAssignment as liveRemoveDBAssignment,
  requestDatabaseAccess as liveRequestDatabaseAccess,
  agentUpdate as liveAgentUpdate,
  requestAgentUpdate as liveRequestAgentUpdate,
  cancelAgentUpdate as liveCancelAgentUpdate,
  requestAgentRestart as liveRequestAgentRestart,
  agentFleet as liveAgentFleet,
  updateAgentFleet as liveUpdateAgentFleet,
  setAgentAutoUpdate as liveSetAgentAutoUpdate,
  databaseBackups as liveDatabaseBackups,
  backupCatalog as liveBackupCatalog,
  backupObjects as liveBackupObjects,
  startBackup as liveStartBackup,
  cancelBackup as liveCancelBackup,
  deleteBackup as liveDeleteBackup,
  pinBackup as livePinBackup,
  restoreBackup as liveRestoreBackup,
  cancelRestore as liveCancelRestore,
  undoRestore as liveUndoRestore,
  setBackupSchedule as liveSetBackupSchedule,
  testBackup as liveTestBackup,
  backupTest as liveBackupTest,
  cancelBackupTest as liveCancelBackupTest,
  tryBackupChecks as liveTryBackupChecks,
  databaseReplicas as liveDatabaseReplicas,
  askReplica as liveAskReplica,
  changeReplica as liveChangeReplica,
  standbyReplay as liveStandbyReplay,
  pauseStandby as livePauseStandby,
  readEndpoint as liveReadEndpoint,
  setReadEndpoint as liveSetReadEndpoint,
  removeReadEndpoint as liveRemoveReadEndpoint,
  savedQueries as liveSavedQueries,
  saveQuery as liveSaveQuery,
  updateSavedQuery as liveUpdateSavedQuery,
  deleteSavedQuery as liveDeleteSavedQuery,
  controlStatus,
  requestControlUpdate as liveRequestControlUpdate,
  cancelControlUpdate as liveCancelControlUpdate,
  checkControlUpdate as liveCheckControlUpdate,
  removeRecording as removeRecordingLive,
} from '~/lib/live'
import type { AccessRequest, Asset, AssetInput, BackupsView, DatabaseReplica, ReplicaPurpose, DirectSsh, PersonOwnSetting, Session, TeamAccess, User } from '~/types/domain'

export const qk = {
  me: ['me'] as const,
  users: ['users'] as const,
  stats: ['stats'] as const,
  groups: ['groups'] as const,
  assets: (q: AssetQuery) => ['assets', q] as const,
  asset: (id: string) => ['asset', id] as const,
  sessions: (state?: Session['state']) => ['sessions', state ?? 'all'] as const,
  session: (id: string) => ['session', id] as const,
  requests: (state?: AccessRequest['state']) => ['requests', state ?? 'all'] as const,
  audit: ['audit'] as const,
}

export const meQuery = () => queryOptions({ queryKey: qk.me, queryFn: api.me })

/**
 * The services this organization has on, as a set. Every service while no
 * control plane is configured (the fixture has them all), and while the
 * answer is not in yet, so a menu does not flicker away and back.
 */
export const servicesQuery = () =>
  queryOptions({
    queryKey: ['services'] as const,
    queryFn: async (): Promise<ReadonlySet<ServiceName>> => {
      if (!isConfigured()) return new Set(SERVICE_NAMES)
      const r = await liveServices()
      return new Set(r.services.filter((x) => x.on).map((x) => x.service))
    },
    staleTime: 30_000,
  })

export const usersQuery = () => queryOptions({ queryKey: qk.users, queryFn: api.users })
export const groupsQuery = () => queryOptions({ queryKey: qk.groups, queryFn: api.groups })

export const statsQuery = () =>
  queryOptions({ queryKey: qk.stats, queryFn: api.stats, refetchInterval: 15_000 })

/**
 * How often a server's status is read again while its page is open: the
 * agent checks in every 30 s, so Online / Not answering moves at that pace.
 * Not read while the browser tab is hidden.
 */
export const ASSETS_EVERY = 30_000

/*
 * A server's status is read from two caches: the list (cards, table, the
 * Connect drawer) and the one asset (its page). Each polls on its own, so a
 * server whose tunnel had just dropped could read Online on its page and
 * offline in the drawer opened over it, both "just now". Whichever is fetched
 * is written into the other, so every view of a server holds the newest
 * reading and they cannot disagree.
 */
export function shareAssets(client: QueryClient, fresh: Asset[]) {
  const byId = new Map(fresh.map((a) => [a.id, a]))
  // Only the lists, ['assets', query]. A server's sign-ins and outage logins
  // (['assets', id, 'logons'], ['assets', id, 'outage-logins']) share the
  // prefix and hold an object: mapping over one threw "e?.map is not a
  // function" and took the server's page down.
  client.setQueriesData<Asset[]>({ queryKey: ['assets'], predicate: (q) => q.queryKey.length === 2 }, (list) =>
    Array.isArray(list) ? list.map((a) => byId.get(a.id) ?? a) : list)
  for (const a of fresh) {
    if (client.getQueryData(qk.asset(a.id)) !== undefined) client.setQueryData(qk.asset(a.id), a)
  }
}

export const assetsQuery = (q: AssetQuery = {}) =>
  queryOptions({
    queryKey: qk.assets(q),
    queryFn: async ({ client }) => {
      const list = await api.assets(q)
      for (const a of list) {
        if (client.getQueryData(qk.asset(a.id)) !== undefined) client.setQueryData(qk.asset(a.id), a)
      }
      return list
    },
    refetchInterval: ASSETS_EVERY,
  })

export const assetQuery = (id: string) =>
  queryOptions({
    queryKey: qk.asset(id),
    queryFn: async ({ client }) => {
      const a = await api.asset(id)
      if (a) shareAssets(client, [a])
      return a
    },
    refetchInterval: ASSETS_EVERY,
  })

/** Who can log in to a server directly; whoever sees the whole fleet. */
export const loginAccountsQuery = (id: string) =>
  queryOptions({ queryKey: ['asset', id, 'login-accounts'] as const, queryFn: () => api.loginAccounts(id) })

/** Login accounts an admin made on a server from the console. */
export const serverLoginsQuery = (id: string) =>
  queryOptions({ queryKey: ['asset', id, 'server-logins'] as const, queryFn: () => api.serverLogins(id) })

/** Makes, locks or deletes a console-made login; the server's lists follow. */
export function useServerLoginAction() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; name: string; action: 'create' | 'lock' | 'delete' }) =>
      v.action === 'create'
        ? api.createServerLogin(v.id, v.name)
        : api.removeServerLogin(v.id, v.name, v.action === 'delete'),
    onSuccess: (list, v) => {
      qc.setQueryData(['asset', v.id, 'server-logins'], list)
      void qc.invalidateQueries({ queryKey: qk.asset(v.id) })
      void qc.invalidateQueries({ queryKey: ['assets'] })
      void qc.invalidateQueries({ queryKey: ['asset', v.id, 'login-accounts'] })
    },
  })
}

/** The accounts a person can ask for on the servers they picked. */
export const requestAccountsQuery = (hostnames: string[]) =>
  queryOptions({
    queryKey: ['request-accounts', [...hostnames].sort()] as const,
    queryFn: () => api.requestAccounts(hostnames),
    enabled: hostnames.length > 0,
  })

/** What runs on a server, from its agent's last report. */
export const applicationsQuery = (id: string) =>
  queryOptions({ queryKey: ['asset', id, 'applications'] as const, queryFn: () => api.applications(id) })

export const sessionsQuery = (state?: Session['state']) =>
  queryOptions({
    queryKey: qk.sessions(state),
    queryFn: () => api.sessions(state),
    // Live sessions need to feel live; history does not.
    refetchInterval: state === 'active' ? 5_000 : false,
  })

export const sessionQuery = (id: string) =>
  queryOptions({ queryKey: qk.session(id), queryFn: () => api.session(id) })

export const requestsQuery = (state?: AccessRequest['state']) =>
  queryOptions({
    queryKey: qk.requests(state),
    queryFn: () => api.requests(state),
    // The bell's stream refreshes this the moment a request is asked for,
    // decided or taken back. The interval is the net under it, for a stream
    // that is down, so a queue never shows a request as waiting for long
    // after it stopped.
    refetchInterval: state === 'pending' ? 30_000 : false,
  })

/** One request, as it stands now: what an alert's link opens. */
export const requestQuery = (id: string) =>
  queryOptions({ queryKey: ['requests', 'one', id] as const, queryFn: () => api.request(id), retry: false })

/** Direct SSH logins: polled, since someone is waiting at a terminal. */
export const directLoginsQuery = () =>
  queryOptions({ queryKey: ['direct-logins'], queryFn: api.directLogins, refetchInterval: 3_000 })

export const policyQuery = () =>
  queryOptions({ queryKey: ['policy'], queryFn: api.policy })

/** The newest audit entries, for Home. Polled: it is the page's "what just happened". */
/** argus-control's own health (Settings › Status, and Home's summary of it). */
export const statusKey = ['platform', 'status'] as const
export const controlStatusQuery = () =>
  queryOptions({ queryKey: statusKey, queryFn: controlStatus, refetchInterval: 60_000 })

export const controlUpdateKey = ['platform', 'update'] as const

export function useRequestControlUpdate() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: liveRequestControlUpdate,
    onSettled: () => void qc.invalidateQueries({ queryKey: controlUpdateKey }),
  })
}

/** Looks for a newer release now, and shows the page as that answer leaves it. */
export function useCheckControlUpdate() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: liveCheckControlUpdate,
    onSuccess: (v) => qc.setQueryData(controlUpdateKey, v),
  })
}

export function useCancelControlUpdate() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: liveCancelControlUpdate,
    onSettled: () => void qc.invalidateQueries({ queryKey: controlUpdateKey }),
  })
}

export const recentAuditQuery = (limit = 6) =>
  queryOptions({ queryKey: ['audit', 'recent', limit] as const, queryFn: () => api.recentAudit(limit), refetchInterval: 30_000 })

export const auditQuery = () =>
  queryOptions({ queryKey: qk.audit, queryFn: api.auditSkeleton, staleTime: 5 * 60_000 })

/* ── Mutations ───────────────────────────────────────────────────────────── */

export function usePinHostKey() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.pinHostKey,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['assets'] })
      void qc.invalidateQueries({ queryKey: ['asset'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
    },
  })
}

export function useRotateCredential() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.rotateCredential,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['assets'] })
      void qc.invalidateQueries({ queryKey: ['asset'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
    },
  })
}

export function useRemoveRecording() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; confirm: string; reason: string }) =>
      removeRecordingLive(v.id, v.confirm, v.reason),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['sessions'] })
      void qc.invalidateQueries({ queryKey: ['session'] })
    },
  })
}

export function useTerminateSession() {
  const qc = useQueryClient()
  return useMutation({
    // The reason is part of the call, not an afterthought: the gateway refuses
    // a termination without one, because a session cut short and unexplained is
    // a gap in the record rather than an entry in it.
    mutationFn: (v: { id: string; reason: string }) => api.terminateSession(v.id, v.reason),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['sessions'] })
      void qc.invalidateQueries({ queryKey: ['session'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
    },
  })
}

export function coverageQuery() {
  return queryOptions({
    queryKey: ['coverage'],
    queryFn: () => fetchCoverage(),
    // Coverage is what someone checks when they want to know whether the fleet
    // is watched, so a stale answer is worse than a slow one.
    refetchInterval: 30_000,
  })
}

export function discoveredQuery(state: 'unreviewed' | 'enrolled' | 'ignored' | '') {
  return queryOptions({
    queryKey: ['discovered', state],
    queryFn: () => discoveredHosts(state),
    refetchInterval: 30_000,
  })
}

function invalidateCoverage(qc: ReturnType<typeof useQueryClient>) {
  void qc.invalidateQueries({ queryKey: ['coverage'] })
  void qc.invalidateQueries({ queryKey: ['discovered'] })
  void qc.invalidateQueries({ queryKey: ['assets'] })
  void qc.invalidateQueries({ queryKey: qk.stats })
}

export function useEnrolHost() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ hostname, grant }: { hostname: string; grant?: EnrolGrant }) =>
      enrolHost(hostname, grant),
    onSuccess: () => invalidateCoverage(qc),
  })
}

export function useCreateEnrollToken() {
  return useMutation({ mutationFn: (hostname: string) => createEnrollToken(hostname) })
}

export function enrolledAgentsQuery() {
  return queryOptions({
    queryKey: ['enrolled-agents'],
    queryFn: enrolledAgents,
    enabled: isConfigured(),
  })
}

export function useRevokeAgent() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => revokeAgent(id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['enrolled-agents'] }),
  })
}

export function useIgnoreHost() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { hostname: string; note: string }) => ignoreHost(v.hostname, v.note),
    onSuccess: () => invalidateCoverage(qc),
  })
}

export function useSavePolicy() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.savePolicy,
    // Replaced with the server's answer rather than the draft, so a field the
    // control plane refused to change is visible immediately instead of looking
    // saved until the next reload.
    onSuccess: (saved) => qc.setQueryData(['policy'], saved),
  })
}

export function useCreateRequest() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.createRequest,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['requests'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
    },
  })
}

export function useDecideRequest() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; decision: 'approved' | 'denied'; note: string; confirmSelf?: string }) =>
      api.decideRequest(v.id, v.decision, v.note, v.confirmSelf),
    // Settled, not only succeeded: a refusal because someone else decided it,
    // or the asker took it back, is news the list has to show too.
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['requests'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
      void qc.invalidateQueries({ queryKey: ['alerts', 'list'] })
    },
  })
}

/** Takes back the caller's own pending request. */
export function useCancelRequest() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => api.cancelRequest(id),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['requests'] })
      void qc.invalidateQueries({ queryKey: qk.stats })
    },
  })
}

export function useDecideDirectLogin() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; approve: boolean; note: string }) =>
      api.decideDirectLogin(v.id, v.approve, v.note),
    onSettled: () => void qc.invalidateQueries({ queryKey: ['direct-logins'] }),
  })
}

/** Withdraws your own waiting direct login, or reminds its approvers. */
export function useOwnDirectLogin(act: 'withdraw' | 'remind') {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => api.ownDirectLogin(id, act),
    onSettled: () => void qc.invalidateQueries({ queryKey: ['direct-logins'] }),
  })
}

export function useSetAssetDirectSsh() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; mode: DirectSsh | null }) => api.setAssetDirectSsh(v.id, v.mode),
    onSuccess: (asset) => {
      qc.setQueryData(qk.asset(asset.id), asset)
      void qc.invalidateQueries({ queryKey: ['assets'] })
    },
  })
}

export function useSetAssetDirectSshAccount() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; account: string; mode: DirectSsh | null }) =>
      api.setAssetDirectSshAccount(v.id, v.account, v.mode),
    onSuccess: (asset) => {
      qc.setQueryData(qk.asset(asset.id), asset)
      void qc.invalidateQueries({ queryKey: ['assets'] })
    },
  })
}

/* ── The inventory ───────────────────────────────────────────────────────── */

export const assignmentsQuery = (assetId: string) =>
  queryOptions({
    queryKey: ['assignments', assetId],
    queryFn: () => api.assignments(assetId),
  })

/**
 * Everything the inventory touches, invalidated together.
 *
 * Assignment changes what each person sees in `assets`, and an edit changes the
 * fleet counts on the Overview. Refreshing one and not the others is how a
 * console ends up showing two different answers to the same question on two
 * pages.
 */
function invalidateInventory(qc: ReturnType<typeof useQueryClient>) {
  void qc.invalidateQueries({ queryKey: ['assets'] })
  void qc.invalidateQueries({ queryKey: ['asset'] })
  void qc.invalidateQueries({ queryKey: ['assignments'] })
  void qc.invalidateQueries({ queryKey: qk.stats })
}

export function useCreateAsset() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (input: AssetInput) => api.createAsset(input),
    onSuccess: () => invalidateInventory(qc),
  })
}

export function useUpdateAsset() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; input: AssetInput }) => api.updateAsset(v.id, v.input),
    onSuccess: () => invalidateInventory(qc),
  })
}

export function useArchiveAsset() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => api.archiveAsset(id),
    onSuccess: () => invalidateInventory(qc),
  })
}

export function useSetAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { assetId: string; email: string; principals: string[]; own?: PersonOwnSetting | null }) =>
      api.setAssignment(v.assetId, v.email, v.principals, v.own),
    onSuccess: () => {
      invalidateInventory(qc)
      void qc.invalidateQueries({ queryKey: ['person-servers'] })
    },
  })
}

export function useRemoveAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { assetId: string; email: string }) =>
      api.removeAssignment(v.assetId, v.email),
    onSuccess: () => invalidateInventory(qc),
  })
}

/* ── Teams ───────────────────────────────────────────────────────────────── */

export const personServersQuery = (email: string) =>
  queryOptions({ queryKey: ['person-servers', email], queryFn: () => api.personServers(email) })

export const teamsQuery = () => queryOptions({ queryKey: ['teams'], queryFn: api.teams })

export const teamAssignmentsQuery = (assetId: string) =>
  queryOptions({
    queryKey: ['team-assignments', assetId],
    queryFn: () => api.teamAssignments(assetId),
  })

/** Teams change who reaches which server, so the inventory refreshes with them. */
function invalidateTeams(qc: ReturnType<typeof useQueryClient>) {
  void qc.invalidateQueries({ queryKey: ['teams'] })
  void qc.invalidateQueries({ queryKey: ['team-assignments'] })
  void qc.invalidateQueries({ queryKey: ['person-servers'] })
  invalidateInventory(qc)
}

export function useCreateTeam() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { name: string; members: string[] }) => api.createTeam(v.name, v.members),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useRenameTeam() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; name: string }) => api.renameTeam(v.id, v.name),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useDeleteTeam() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => api.deleteTeam(id),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useAddTeamMember() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; email: string }) => api.addTeamMember(v.id, v.email),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useRemoveTeamMember() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; email: string }) => api.removeTeamMember(v.id, v.email),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useSetTeamAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { assetId: string; teamId: string; access: TeamAccess }) =>
      api.setTeamAssignment(v.assetId, v.teamId, v.access),
    onSuccess: () => invalidateTeams(qc),
  })
}

export function useRemoveTeamAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { assetId: string; teamId: string }) =>
      api.removeTeamAssignment(v.assetId, v.teamId),
    onSuccess: () => invalidateTeams(qc),
  })
}

/* ── People ──────────────────────────────────────────────────────────────── */

export function useSetRole() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { email: string; role: User['role'] }) => api.setRole(v.email, v.role),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

export const myServersQuery = () =>
  queryOptions({ queryKey: ['me', 'servers'] as const, queryFn: () => api.myServers(), staleTime: 60_000 })

export const myServerAccountQuery = () =>
  queryOptions({ queryKey: ['me', 'server-account'] as const, queryFn: () => api.myServerAccount() })

export function useSetMySshKey() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (key: string) => api.setMySshKey(key),
    onSuccess: (acct) => {
      qc.setQueryData(['me', 'server-account'], acct)
      void qc.invalidateQueries({ queryKey: qk.users })
    },
  })
}

export function useSetLoginName() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { email: string; name: string }) => api.setLoginName(v.email, v.name),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

export function useResetMFA() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (email: string) => api.resetMFA(email),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

export function useSignOutAccount() {
  return useMutation({ mutationFn: (email: string) => api.signOutAccount(email) })
}

export function useAddSharedAccount() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.addSharedAccount,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.users })
      void qc.invalidateQueries({ queryKey: ['from-organizations'] })
      void qc.invalidateQueries({ queryKey: ['teams'] })
    },
  })
}

export function useSetDisabled() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { email: string; disabled: boolean }) => api.setDisabled(v.email, v.disabled),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

export function useAddAccount() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.addAccount,
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

export function useSendTemporaryPassword() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: api.sendTemporaryPassword,
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.users }),
  })
}

/* ── Databases ──────────────────────────────────────────────────────────── */

export const dbqk = {
  databases: ['databases'] as const,
  database: (id: string) => ['database', id] as const,
  dbAssignments: (id: string) => ['database', id, 'assignments'] as const,
}

export const savedQueriesQuery = (dbId: string) =>
  queryOptions({ queryKey: [...dbqk.database(dbId), 'saved-queries'] as const, queryFn: () => liveSavedQueries(dbId), enabled: isConfigured() })

export function useSaveQuery(dbId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (q: { id?: string; name: string; sql: string; shared: boolean }) =>
      q.id ? liveUpdateSavedQuery(dbId, q.id, { name: q.name, sql: q.sql, shared: q.shared })
        : liveSaveQuery(dbId, { name: q.name, sql: q.sql, shared: q.shared }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: [...dbqk.database(dbId), 'saved-queries'] }),
  })
}

export function useDeleteSavedQuery(dbId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => liveDeleteSavedQuery(dbId, id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: [...dbqk.database(dbId), 'saved-queries'] }),
  })
}

export const databasesQuery = () =>
  queryOptions({ queryKey: dbqk.databases, queryFn: liveDatabases, enabled: isConfigured() })

export const databasesOnAssetQuery = (assetId: string) =>
  queryOptions({ queryKey: [...dbqk.databases, 'asset', assetId] as const, queryFn: () => liveDatabasesOnAsset(assetId), enabled: isConfigured() })

export const databaseQuery = (id: string) =>
  queryOptions({ queryKey: dbqk.database(id), queryFn: () => liveDatabase(id), enabled: isConfigured() })
export const databasePoolerSetupQuery = (id: string) =>
  queryOptions({ queryKey: [...dbqk.database(id), 'pooler-setup'] as const, queryFn: () => liveDatabasePoolerSetup(id), enabled: isConfigured() })

/** Whether a database's changes wait for approval, and who decides them. */
export const changeApprovalQuery = (id: string) =>
  queryOptions({ queryKey: [...dbqk.database(id), 'approval'] as const, queryFn: () => liveChangeApproval(id), enabled: isConfigured() })

export const dbAssignmentsQuery = (id: string) =>
  queryOptions({ queryKey: dbqk.dbAssignments(id), queryFn: () => liveDBAssignments(id), enabled: isConfigured() })

export function useCreateDatabase() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: liveCreateDatabase,
    onSuccess: () => void qc.invalidateQueries({ queryKey: dbqk.databases }),
  })
}

export function useUpdateDatabase() {
  const qc = useQueryClient()
  return useMutation({
    // The id goes in the path only; the control plane refuses unknown fields.
    mutationFn: ({ id, ...patch }: { id: string } & Parameters<typeof liveUpdateDatabase>[1]) =>
      liveUpdateDatabase(id, patch),
    onSuccess: (_d, v) => {
      void qc.invalidateQueries({ queryKey: dbqk.databases })
      void qc.invalidateQueries({ queryKey: dbqk.database(v.id) })
    },
  })
}

export function useDeleteDatabase() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: liveDeleteDatabase,
    onSuccess: () => void qc.invalidateQueries({ queryKey: dbqk.databases }),
  })
}

export function useSetDBAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, ...input }: { id: string } & Parameters<typeof liveSetDBAssignment>[1]) =>
      liveSetDBAssignment(id, input),
    onSuccess: (_d, v) => {
      void qc.invalidateQueries({ queryKey: dbqk.dbAssignments(v.id) })
      void qc.invalidateQueries({ queryKey: dbqk.databases })
      void qc.invalidateQueries({ queryKey: ['database-access'] })
    },
  })
}

export function useRemoveDBAssignment() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { id: string; assignmentId: string }) => liveRemoveDBAssignment(v.id, v.assignmentId),
    onSuccess: (_d, v) => {
      void qc.invalidateQueries({ queryKey: dbqk.dbAssignments(v.id) })
      void qc.invalidateQueries({ queryKey: dbqk.databases })
      void qc.invalidateQueries({ queryKey: ['database-access'] })
    },
  })
}

export function useRequestDatabaseAccess() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, ...input }: { id: string } & Parameters<typeof liveRequestDatabaseAccess>[1]) =>
      liveRequestDatabaseAccess(id, input),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['requests'] }),
  })
}

/* ── Updating a server's agent ─────────────────────────────────────────── */

const agentUpdateKey = (assetId: string) => ['agent-update', assetId] as const

/** Polled fast while an update is under way, so the steps show as they happen. */
export const agentUpdateQuery = (assetId: string) =>
  queryOptions({
    queryKey: agentUpdateKey(assetId),
    queryFn: () => liveAgentUpdate(assetId),
    enabled: isConfigured(),
    refetchInterval: (q) => {
      const v = q.state.data
      if (!v) return false
      const s = v.status?.state
      const moving = v.request !== null || s === 'downloading' || s === 'waiting' || s === 'restarting'
      return moving ? 2_000 : 30_000
    },
  })

export function useRequestAgentUpdate(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { version?: string; now?: boolean }) => liveRequestAgentUpdate(assetId, body),
    onSettled: () => void qc.invalidateQueries({ queryKey: agentUpdateKey(assetId) }),
  })
}

export function useRequestAgentRestart(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { now?: boolean }) => liveRequestAgentRestart(assetId, body),
    onSettled: () => void qc.invalidateQueries({ queryKey: agentUpdateKey(assetId) }),
  })
}

export function useCancelAgentUpdate(assetId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => liveCancelAgentUpdate(assetId),
    onSettled: () => void qc.invalidateQueries({ queryKey: agentUpdateKey(assetId) }),
  })
}

/** Every server's agent. Polled fast while any is updating. */
export const agentFleetQuery = () =>
  queryOptions({
    queryKey: ['agent-fleet'] as const,
    queryFn: () => liveAgentFleet(),
    enabled: isConfigured(),
    refetchInterval: (q) => ((q.state.data?.updating ?? 0) > 0 ? 3_000 : 60_000),
  })

export function useUpdateAgentFleet() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { hostnames?: string[]; now?: boolean }) => liveUpdateAgentFleet(body),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: ['agent-fleet'] })
      void qc.invalidateQueries({ queryKey: ['agent-update'] })
    },
  })
}

export function useSetAgentAutoUpdate() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (on: boolean) => liveSetAgentAutoUpdate(on),
    onSettled: () => void qc.invalidateQueries({ queryKey: ['agent-fleet'] }),
  })
}
/* ── Database backups ───────────────────────────────────────────────────── */

export const backupqk = {
  backups: (id: string) => ['database', id, 'backups'] as const,
  catalog: (id: string) => ['database', id, 'backups', 'catalog'] as const,
  test: (id: string, testId: string) => ['database', id, 'backups', 'test', testId] as const,
}

/** Polled every 2 s while a backup, restore or test restore runs, otherwise every 30 s. */
export const databaseBackupsQuery = (id: string) =>
  queryOptions({
    queryKey: backupqk.backups(id),
    queryFn: () => liveDatabaseBackups(id),
    enabled: isConfigured(),
    refetchInterval: (q) => {
      const v = q.state.data as BackupsView | undefined
      const busy = Boolean(v?.running) || Boolean(v?.testing) || (v?.restores ?? []).some((r) => r.state === 'running')
      return busy ? 2_000 : 30_000
    },
  })

/** One test restore with its report; polled while it runs. */
export const backupTestQuery = (id: string, testId: string) =>
  queryOptions({
    queryKey: backupqk.test(id, testId),
    queryFn: () => liveBackupTest(id, testId),
    enabled: isConfigured() && Boolean(testId),
    refetchInterval: (q) => ((q.state.data as { state?: string } | undefined)?.state === 'running' ? 2_000 : false),
  })

export const backupCatalogQuery = (id: string) =>
  queryOptions({ queryKey: backupqk.catalog(id), queryFn: () => liveBackupCatalog(id), enabled: isConfigured(), staleTime: 60_000 })

/** What a Postgres database holds, for picking what to back up. Asked of the agent, so only when shown. */
export const backupObjectsQuery = (id: string) =>
  queryOptions({ queryKey: ['database', id, 'backup-objects'] as const, queryFn: () => liveBackupObjects(id),
    enabled: isConfigured(), staleTime: 60_000, retry: false })

export function useBackupMutation<V, R>(fn: (v: V) => Promise<R>, idOf: (v: V) => string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: backupqk.backups(idOf(v)) })
      void qc.invalidateQueries({ queryKey: dbqk.databases })
      void qc.invalidateQueries({ queryKey: ['requests'] })
    },
  })
}

export const useStartBackup = () =>
  useBackupMutation((v: { id: string } & Parameters<typeof liveStartBackup>[1]) =>
    liveStartBackup(v.id, { reason: v.reason, destination: v.destination, kind: v.kind, format: v.format, target: v.target, selection: v.selection }), (v) => v.id)
export const useCancelBackup = () =>
  useBackupMutation((v: { id: string; backupId: string }) => liveCancelBackup(v.id, v.backupId), (v) => v.id)
export const useDeleteBackup = () =>
  useBackupMutation((v: { id: string; backupId: string }) => liveDeleteBackup(v.id, v.backupId), (v) => v.id)
export const usePinBackup = () =>
  useBackupMutation((v: { id: string; backupId: string; pinned: boolean }) => livePinBackup(v.id, v.backupId, v.pinned), (v) => v.id)
export const useRestoreBackup = () =>
  useBackupMutation((v: { id: string; backupId: string } & Parameters<typeof liveRestoreBackup>[2]) =>
    liveRestoreBackup(v.id, v.backupId, v), (v) => v.id)
export const useCancelRestore = () =>
  useBackupMutation((v: { id: string; restoreId: string }) => liveCancelRestore(v.id, v.restoreId), (v) => v.id)
export const useUndoRestore = () =>
  useBackupMutation((v: { id: string; restoreId: string; confirm: string }) => liveUndoRestore(v.id, v.restoreId, v.confirm), (v) => v.id)
export const useTestBackup = () =>
  useBackupMutation((v: { id: string; backupId: string }) => liveTestBackup(v.id, v.backupId), (v) => v.id)
export const useCancelBackupTest = () =>
  useBackupMutation((v: { id: string; testId: string }) => liveCancelBackupTest(v.id, v.testId), (v) => v.id)
export const useTryBackupChecks = () =>
  useMutation({ mutationFn: (v: { id: string; checks: Parameters<typeof liveTryBackupChecks>[1] }) => liveTryBackupChecks(v.id, v.checks) })
/** Streaming replicas of a database's server: every 3 s while one waits or runs, otherwise every 30 s. */
export const databaseReplicasQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'replicas'] as const,
    queryFn: () => liveDatabaseReplicas(id),
    enabled: isConfigured() && enabled,
    refetchInterval: (q) => ((q.state.data as DatabaseReplica[] | undefined)?.some((r) => r.state === 'running' || r.state === 'pending')
      ? 3_000 : 30_000),
  })

export function useAskReplica() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, ...input }: { id: string } & Parameters<typeof liveAskReplica>[1]) => liveAskReplica(id, input),
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'replicas'] })
      void qc.invalidateQueries({ queryKey: ['requests'] })
    },
  })
}

function useReplicaMutation<V extends { id: string }, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'replicas'] })
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'cluster'] })
    },
  })
}

/** What a node is for, or a standby's delay. */
export const useChangeReplica = () =>
  useReplicaMutation(({ id, replicaId, ...input }: { id: string; replicaId: string; purpose?: ReplicaPurpose; applyDelayS?: number }) =>
    liveChangeReplica(id, replicaId, input))

/** Pause or resume a standby's replay. */
export const usePauseStandby = () =>
  useReplicaMutation(({ id, replicaId, pause }: { id: string; replicaId: string; pause: boolean }) => livePauseStandby(id, replicaId, pause))

/** Where a standby is, from the standby; every 10 s while it is shown. */
export const standbyReplayQuery = (id: string, replicaId: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'replicas', replicaId, 'replay'] as const,
    queryFn: () => liveStandbyReplay(id, replicaId),
    enabled: isConfigured() && enabled,
    refetchInterval: 10_000,
  })

/** A database's read endpoint and the target groups it could be; it follows the replicas' 30 s rhythm. */
export const readEndpointQuery = (id: string, enabled = true) =>
  queryOptions({
    queryKey: ['database', id, 'read-endpoint'] as const,
    queryFn: () => liveReadEndpoint(id),
    enabled: isConfigured() && enabled,
    refetchInterval: 30_000,
  })

function useReadEndpointMutation<V extends { id: string }, R>(fn: (v: V) => Promise<R>) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fn,
    onSettled: (_d, _e, v) => {
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'read-endpoint'] })
      void qc.invalidateQueries({ queryKey: ['database', v.id, 'replicas'] })
    },
  })
}

export const useSetReadEndpoint = () =>
  useReadEndpointMutation(({ id, ...input }: { id: string } & Parameters<typeof liveSetReadEndpoint>[1]) => liveSetReadEndpoint(id, input))
export const useRemoveReadEndpoint = () =>
  useReadEndpointMutation((v: { id: string }) => liveRemoveReadEndpoint(v.id))

export const useSetBackupSchedule = () =>
  useBackupMutation((v: { id: string } & Parameters<typeof liveSetBackupSchedule>[1]) =>
    liveSetBackupSchedule(v.id, v), (v) => v.id)
