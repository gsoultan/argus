import { dbPath, get, post, send } from '~/lib/live'
import type { DatabaseReplica, ReplicaPurpose, StandbyReplay } from '~/types/domain'

// Calls only the Standby & failover tab makes. They live here rather than in
// live.ts so the shared bundle every first visit loads does not carry them
// (e2e/weight.spec.ts).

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
