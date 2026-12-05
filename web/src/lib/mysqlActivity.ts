/**
 * What the MySQL and MariaDB Activity & locks panel says about a reading of
 * the agent's mysql.activity: counts, who is at the head of a blocking
 * chain, and how a thread's state reads. Pure, so it is tested without a
 * server.
 */

export interface MySQLThread {
  id: number
  user: string
  host?: string
  db?: string
  command: string
  state?: string
  timeS: number
  info?: string
  trxS?: number
  trxRows?: number
  blockedBy?: number[]
  elsewhere?: boolean
  yours?: boolean
}

export interface MySQLActivity {
  threads: MySQLThread[]
  lockWaitTimeout?: number
  missing?: string[]
}

/** A thread running a statement now. */
export const running = (t: MySQLThread) => t.command === 'Query' || t.command === 'Execute'

/** Idle between statements with a transaction open, holding its locks. */
export const idleInTransaction = (t: MySQLThread) => !running(t) && (t.trxS ?? 0) > 0

/** The threads at the head of a blocking chain: blocking others, waiting on none. */
export function headBlockers(threads: MySQLThread[]): Set<number> {
  const waiting = new Set(threads.filter((t) => t.blockedBy?.length).map((t) => t.id))
  const heads = new Set<number>()
  for (const t of threads) {
    for (const b of t.blockedBy ?? []) if (!waiting.has(b)) heads.add(b)
  }
  return heads
}

export interface ActivitySummary {
  threads: number
  running: number
  idleInTransaction: number
  blocked: number
  /** The longest wait so far among blocked threads, in seconds. */
  longestWaitS: number
}

export function summarize(a: MySQLActivity): ActivitySummary {
  const blocked = a.threads.filter((t) => t.blockedBy?.length)
  return {
    threads: a.threads.length,
    running: a.threads.filter(running).length,
    idleInTransaction: a.threads.filter(idleInTransaction).length,
    blocked: blocked.length,
    longestWaitS: Math.max(0, ...blocked.map((t) => t.timeS)),
  }
}

/** Seconds as the panel shows them: "45 s", "3 min 5 s", "2 h 10 min". */
export function secs(s?: number): string {
  if (!s) return ''
  if (s < 60) return `${s} s`
  const m = Math.floor(s / 60)
  return m < 60 ? `${m} min ${s % 60} s` : `${Math.floor(m / 60)} h ${m % 60} min`
}

/**
 * What ending a thread does, in words, for the confirmation: a connection
 * with a transaction open has it rolled back, which takes about as long as
 * the work it undoes.
 */
export function endWords(t: MySQLThread): string {
  const who = `${t.user}${t.host ? ` from ${t.host.replace(/:\d+$/, '')}` : ''}`
  const tx = t.trxS
    ? ` Its transaction, open for ${secs(t.trxS)}${t.trxRows ? ` with ${t.trxRows.toLocaleString()} rows locked` : ''}, is rolled back, which can take about as long as the work it undoes.`
    : ''
  return `${who}. The connection is closed.${tx}`
}
