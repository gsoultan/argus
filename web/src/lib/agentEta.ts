import type { AgentFleetRow } from '~/lib/live'
import { keyOf, recall, remember, typical } from '~/lib/eta'

/*
How long an agent update takes, from asking to the agent saying it is done.
The fleet view shows each agent's latest update only, so what it shows is
learned in this browser as well, once per update, and the two are pooled.
*/

const KEY = keyOf('agent-update')

function finished(r: AgentFleetRow): { id: string; ms: number } | null {
  const st = r.status, rq = r.request
  if (!st || !rq || st.restart || st.state !== 'done' || !st.at || !st.id || st.id !== rq.id) return null
  const ms = Date.parse(st.at) - Date.parse(rq.requestedAt)
  return ms > 0 ? { id: st.id, ms } : null
}

export function agentUpdateExpect(rows: readonly AgentFleetRow[]): number | null {
  const seen = rows.map(finished).filter((x): x is { id: string; ms: number } => x !== null)
  for (const x of seen) {
    const k = keyOf('agent-update-seen', x.id)
    if (!recall(k).length) { remember(k, 1); remember(KEY, x.ms) }
  }
  const learned = recall(KEY)
  return typical(learned.length ? learned : seen.map((x) => x.ms))
}

/** What this browser has learned an agent update takes, for one server's page. */
export function learnedAgentUpdateMs(): number | null {
  return typical(recall(KEY))
}
