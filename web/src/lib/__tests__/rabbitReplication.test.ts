import { describe, expect, it } from 'vitest'
import { judge, leadersLopsided, replication, type RepQueue } from '~/lib/rabbitReplication'

const A = 'rabbit@a', B = 'rabbit@b', C = 'rabbit@c'
const nodes = [{ name: A, running: true }, { name: B, running: true }, { name: C, running: true }]
const q = (name: string, extra: Partial<RepQueue>): RepQueue => ({ name, ...extra })

describe('judge', () => {
  it('counts what a quorum queue can still lose', () => {
    const r = judge(q('orders', { type: 'quorum', leader: A, members: [A, B, C], online: [A, B, C] }), 3, new Set())
    expect(r.risk).toBe('ok')
    expect(r.survives).toBe(1)
  })

  // Two of three online is still a majority: the queue works, but one more
  // node down stops it, which is what the person needs to hear.
  it('says a queue running short of a member is one failure from stopping', () => {
    const r = judge(q('orders', { type: 'quorum', leader: A, members: [A, B, C], online: [A, B] }), 3, new Set())
    expect(r.risk).toBe('degraded')
    expect(r.missing).toEqual([C])
    expect(r.why).toContain('One more node down stops it')
  })

  it('says a queue without a majority takes no writes', () => {
    const r = judge(q('orders', { type: 'quorum', leader: A, members: [A, B, C], online: [A] }), 3, new Set())
    expect(r.risk).toBe('lost')
    expect(r.why).toContain('1 of 3')
  })

  // A quorum queue declared before the cluster grew keeps one member: it
  // looks replicated by its type and is not.
  it('flags a quorum queue with fewer copies than the cluster could give it', () => {
    const r = judge(q('old', { type: 'quorum', leader: A, members: [A], online: [A] }), 3, new Set())
    expect(r.risk).toBe('under')
    expect(r.why).toContain('rabbitmq-queues grow')
  })

  it('treats a classic queue as living on one node, and lost with it', () => {
    expect(judge(q('jobs', { type: 'classic', node: A }), 3, new Set()).risk).toBe('single')
    expect(judge(q('jobs', { type: 'classic', node: A }), 3, new Set([A])).risk).toBe('lost')
    expect(judge(q('jobs', { type: 'classic', node: A }), 1, new Set()).risk).toBe('ok')
  })

  // A stopped node may still be listed online for a moment; the node list wins.
  it('does not count a member on a stopped node as online', () => {
    const r = judge(q('s', { type: 'stream', leader: A, members: [A, B, C], online: [A, B, C] }), 3, new Set([B, C]))
    expect(r.risk).toBe('lost')
  })
})

describe('replication', () => {
  it('orders the worst first and counts leaders per node', () => {
    const r = replication(nodes, [
      q('fine', { type: 'quorum', leader: A, members: [A, B, C], online: [A, B, C] }),
      q('jobs', { type: 'classic', node: B }),
      q('short', { type: 'quorum', leader: A, members: [A, B, C], online: [A, B] }),
    ])
    expect(r.rows.map((x) => x.name)).toEqual(['short', 'jobs', 'fine'])
    expect(r.nodes.find((n) => n.name === A)?.leaders).toBe(2)
    expect(r.nodes.find((n) => n.name === B)?.classic).toBe(1)
    expect(r.counts).toMatchObject({ degraded: 1, single: 1, ok: 1 })
  })

  // A reader has no monitoring tag, so RabbitMQ refuses the node list; the
  // cluster is then the nodes the queues name.
  it('works the cluster out from the queues when the node list is refused', () => {
    const r = replication(null, [q('fine', { type: 'quorum', leader: A, members: [A, B, C], online: [A, B, C] })])
    expect(r.known).toBe(false)
    expect(r.nodes.map((n) => n.name)).toEqual([A, B, C])
  })

  it('says when a node cannot reach another', () => {
    expect(replication([{ name: A, running: true, partitions: [B] }, { name: B, running: true }], []).partitioned).toBe(true)
  })
})

describe('leadersLopsided', () => {
  it('names a node leading far more than its share', () => {
    const r = replication(nodes, Array.from({ length: 9 }, (_, i) =>
      q(`q${i}`, { type: 'quorum', leader: i < 8 ? A : B, members: [A, B, C], online: [A, B, C] })))
    expect(leadersLopsided(r.nodes)?.name).toBe(A)
    expect(leadersLopsided(replication(nodes, []).nodes)).toBeNull()
  })
})
