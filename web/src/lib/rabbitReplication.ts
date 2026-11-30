/*
RabbitMQ replication: where each queue of a vhost keeps its copies, and what
the cluster can lose before a queue stops.

A quorum queue or a stream is a Raft group: it has a leader and members, and
takes writes while a majority of its members are online. A classic queue
lives on one node and nowhere else. The agent's replication read gives the
nodes (when the session's user has RabbitMQ's monitoring tag) and, per
queue, its type, node, leader, members and online members. Pure and tested
(lib/__tests__/rabbitReplication.test.ts): nothing here asks the broker.
*/

export interface RepNode {
  name: string
  running?: boolean
  /** Nodes this one cannot reach: a network partition. */
  partitions?: string[]
}

export interface RepQueue {
  name: string
  type?: string
  /** The node a classic queue lives on, or a quorum queue's leader. */
  node?: string
  leader?: string
  members?: string[]
  online?: string[]
  state?: string
  messages?: number
  consumers?: number
}

export type Risk = 'lost' | 'degraded' | 'under' | 'single' | 'ok'

export interface RepRow {
  name: string
  type: string
  replicated: boolean
  leader: string
  members: string[]
  online: string[]
  missing: string[]
  /** How many more of its nodes it can lose and keep taking writes. */
  survives: number
  risk: Risk
  why: string
}

export interface NodeRow {
  name: string
  running: boolean
  partitions: string[]
  leaders: number
  members: number
  /** Classic queues that live only here. */
  classic: number
}

export interface Replication {
  nodes: NodeRow[]
  /** Whether the node list came from RabbitMQ, or was worked out from the queues. */
  known: boolean
  rows: RepRow[]
  partitioned: boolean
  counts: Record<Risk, number>
}

const RANK: Record<Risk, number> = { lost: 0, degraded: 1, under: 2, single: 3, ok: 4 }

export function isReplicated(type: string | undefined): boolean {
  return type === 'quorum' || type === 'stream'
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`
}

/** One queue's copies, judged against a cluster of size nodes, with these down. */
export function judge(q: RepQueue, size: number, down: Set<string>): RepRow {
  const type = q.type ?? 'classic'
  const base = { name: q.name, type }
  if (!isReplicated(type)) {
    const node = q.node ?? ''
    const off = down.has(node) || q.state === 'down'
    return {
      ...base, replicated: false, leader: node, members: node ? [node] : [], online: off || !node ? [] : [node],
      missing: off && node ? [node] : [], survives: 0,
      risk: off ? 'lost' : size > 1 ? 'single' : 'ok',
      why: off ? `Its node ${node || '(unknown)'} is down, so the queue is unavailable until it is back.`
        : size > 1 ? `Lives only on ${node || 'one node'}: if that node goes down, so does the queue, and a lost disk loses its messages.`
          : 'A single-node broker: there is nowhere else for a copy to live.',
    }
  }
  const members = [...(q.members ?? [])].sort()
  const on = new Set(q.online ?? members.filter((m) => !down.has(m)))
  const online = members.filter((m) => on.has(m) && !down.has(m))
  const missing = members.filter((m) => !online.includes(m))
  const n = members.length
  const majority = Math.floor(n / 2) + 1
  const survives = Math.max(0, online.length - majority)
  const leader = q.leader ?? q.node ?? ''
  const row = { ...base, replicated: true, leader, members, online, missing, survives }
  if (n === 0) return { ...row, risk: 'lost', why: 'RabbitMQ lists no members for it.' }
  if (online.length < majority) {
    return { ...row, risk: 'lost', why: `Has no majority: ${online.length} of ${n} members online, so it takes no writes until ${majority - online.length} more ${majority - online.length === 1 ? 'is' : 'are'} back.` }
  }
  if (missing.length) {
    return { ...row, risk: 'degraded', why: `Running on ${online.length} of ${n} members, without ${missing.join(', ')}. ${survives === 0 ? 'One more node down stops it.' : `It can lose ${plural(survives, 'more node')}.`}` }
  }
  if (n < Math.min(3, size)) {
    return { ...row, risk: 'under', why: `Has ${plural(n, 'copy', 'copies')} on a cluster of ${size} nodes, so losing ${n === 1 ? 'its node' : 'any one of them'} stops it. Grow it with rabbitmq-queues grow, or set a policy with a target group size of 3.` }
  }
  return { ...row, risk: 'ok', why: `${n} copies, all online. It can lose ${plural(survives, 'node')} and keep going.` }
}

/** The cluster and every queue's copies. nodes is null when RabbitMQ refused the node list. */
export function replication(nodes: RepNode[] | null, queues: RepQueue[]): Replication {
  const known = Array.isArray(nodes) && nodes.length > 0
  const names = new Set<string>(known ? nodes!.map((n) => n.name) : [])
  if (!known) {
    for (const q of queues) {
      for (const m of q.members ?? []) names.add(m)
      if (q.node) names.add(q.node)
    }
  }
  const down = new Set<string>(known ? nodes!.filter((n) => n.running === false).map((n) => n.name) : [])
  const size = names.size
  const rows = queues.map((q) => judge(q, size, down))
    .sort((a, b) => RANK[a.risk] - RANK[b.risk] || a.name.localeCompare(b.name))
  const byNode = new Map<string, NodeRow>()
  for (const name of [...names].sort()) {
    const n = known ? nodes!.find((x) => x.name === name) : undefined
    byNode.set(name, { name, running: !down.has(name), partitions: n?.partitions ?? [], leaders: 0, members: 0, classic: 0 })
  }
  for (const r of rows) {
    if (r.replicated) {
      for (const m of r.members) { const n = byNode.get(m); if (n) n.members++ }
      const l = byNode.get(r.leader); if (l) l.leaders++
    } else {
      const n = byNode.get(r.leader); if (n) n.classic++
    }
  }
  const counts: Record<Risk, number> = { lost: 0, degraded: 0, under: 0, single: 0, ok: 0 }
  for (const r of rows) counts[r.risk]++
  const list = [...byNode.values()]
  return { nodes: list, known, rows, partitioned: list.some((n) => n.partitions.length > 0), counts }
}

/** Whether one node leads far more quorum queues than its share. */
export function leadersLopsided(nodes: NodeRow[]): NodeRow | null {
  const up = nodes.filter((n) => n.running)
  const total = up.reduce((s, n) => s + n.leaders, 0)
  if (up.length < 2 || total < up.length * 2) return null
  const top = up.reduce((a, b) => (b.leaders > a.leaders ? b : a))
  return top.leaders > (total / up.length) * 2 ? top : null
}
