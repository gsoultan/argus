/*
How long a task has left, worked out the same way for every task the console
shows running: a SQL statement or script, a backup, a restore, an update run,
an agent update, a disk grow, a file transfer.

There are only three honest sources, and the estimate says which one it used:

  1. Progress measured on this run (bytes, rows, packages, statements done out
     of a known total). The rate so far says how long the rest takes.
  2. A direct expectation: what this exact work took before, or its size
     times a rate learned from earlier runs.
  3. Neither: the console says it is estimating (progress is coming but too
     little is in to trust), or that it has no estimate yet (first run).

It never invents a number. When a run goes past what earlier runs took, it
says "longer than usual" rather than counting down below zero.
*/

/** Below this much progress, a rate is noise: a second sample may halve it. */
const MIN_FRACTION = 0.02
/** Nor is any rate worth showing in the first few seconds. */
const MIN_ELAPSED_MS = 3000
/** Progress at which this run's own rate outweighs earlier runs entirely. */
const TRUST_FRACTION = 0.25

export interface EtaInput {
  /** How long it has been running. */
  elapsedMs: number
  /** Measured share of the work done, 0 to 1; null when it is not known. */
  fraction?: number | null
  /** What the whole task is expected to take, from earlier runs or a learned rate. */
  expectedMs?: number | null
  /**
   * What a task with no estimate says: "first run here, so no estimate yet".
   * When progress is expected but too little is in, "estimating…" is said.
   */
  unknown?: string
}

export type Eta =
  | { kind: 'left'; ms: number; basis: string }
  | { kind: 'over'; usualMs: number; basis: string }
  | { kind: 'estimating'; basis: string }
  | { kind: 'unknown'; basis: string }

/** The estimate for one moment of one run. */
export function estimate(i: EtaInput): Eta {
  const f = i.fraction ?? null
  const exp = i.expectedMs != null && i.expectedMs > 0 ? i.expectedMs : null
  if (f !== null && f >= 1) return { kind: 'left', ms: 0, basis: 'All of the work is done; finishing.' }
  const rated = f !== null && f >= MIN_FRACTION && i.elapsedMs >= MIN_ELAPSED_MS
  if (rated) {
    const byRate = (i.elapsedMs * (1 - f)) / f
    // Early on, a rate swings; where earlier runs give a figure, lean on it
    // until this run has done enough of its own.
    if (exp !== null && f < TRUST_FRACTION) {
      const w = f / TRUST_FRACTION
      const byHistory = Math.max(0, exp - i.elapsedMs)
      return { kind: 'left', ms: w * byRate + (1 - w) * byHistory, basis: `From ${pct(f)} done so far and earlier runs.` }
    }
    return { kind: 'left', ms: byRate, basis: `From the rate so far: ${pct(f)} done in ${words(i.elapsedMs)}.` }
  }
  if (exp !== null) {
    const left = exp - i.elapsedMs
    if (left < 0) return { kind: 'over', usualMs: exp, basis: `Earlier runs took about ${words(exp)}; this one is taking longer.` }
    return { kind: 'left', ms: left, basis: `Earlier runs took about ${words(exp)}.` }
  }
  if (f !== null) return { kind: 'estimating', basis: 'Waiting for enough progress to measure a rate.' }
  return { kind: 'unknown', basis: i.unknown ?? 'Nothing like it has run here before, so there is nothing to go by yet.' }
}

/** What the person reads: "about 4 min left", "longer than usual", "estimating…". */
export function etaText(e: Eta): string {
  switch (e.kind) {
    case 'left': return leftWords(e.ms)
    case 'over': return `longer than usual (about ${words(e.usualMs)})`
    case 'estimating': return 'estimating time left…'
    case 'unknown': return 'no estimate yet'
  }
}

/** Time left, rounded so it does not flicker every second. */
export function leftWords(ms: number): string {
  const s = Math.max(0, ms / 1000)
  if (s < 10) return 'a few seconds left'
  if (s < 60) return 'under a minute left'
  const m = Math.ceil(s / 60)
  if (m < 60) return `about ${m} min left`
  const roundTo = m < 180 ? 5 : 15
  const r = Math.ceil(m / roundTo) * roundTo
  const h = Math.floor(r / 60)
  const mm = r % 60
  return `about ${h} h${mm ? ` ${mm} min` : ''} left`
}

/** A length of time in words, coarse: 8 s, 3 min, 1 h 10 min. */
export function words(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return `${s} s`
  const m = Math.round(s / 60)
  if (m < 60) return `${m} min`
  return `${Math.floor(m / 60)} h${m % 60 ? ` ${m % 60} min` : ''}`
}

const pct = (f: number) => `${Math.round(f * 100)} %`

/** The middle of earlier durations, which one slow run does not drag. */
export function typical(ms: readonly number[]): number | null {
  const xs = ms.filter((x) => Number.isFinite(x) && x > 0).sort((a, b) => a - b)
  if (xs.length === 0) return null
  const mid = Math.floor(xs.length / 2)
  return xs.length % 2 ? xs[mid]! : (xs[mid - 1]! + xs[mid]!) / 2
}

/** Durations of finished runs from their start and end times, newest first, at most `n`. */
export function durationsOf<T>(runs: readonly T[], start: (r: T) => string | null | undefined,
  end: (r: T) => string | null | undefined, n = 5): number[] {
  const out: { at: number; ms: number }[] = []
  for (const r of runs) {
    const a = start(r), b = end(r)
    if (!a || !b) continue
    const s = Date.parse(a), e = Date.parse(b)
    if (Number.isFinite(s) && Number.isFinite(e) && e > s) out.push({ at: e, ms: e - s })
  }
  return out.sort((x, y) => y.at - x.at).slice(0, n).map((x) => x.ms)
}

/*
Durations the console learns itself, for work the control plane keeps no
history of: SQL statements run from the editor, and how fast Trash copies
tables. Kept in this browser only, by a hash of what ran (never the text),
the last few per key and a bounded number of keys.
*/

const STORE = 'argus-durations'
const MAX_KEYS = 300
const PER_KEY = 5

type Learned = Record<string, { at: number; v: number[] }>

function load(): Learned {
  try {
    const raw = window.localStorage.getItem(STORE)
    const v = raw ? JSON.parse(raw) as unknown : null
    return v && typeof v === 'object' ? v as Learned : {}
  } catch { return {} }
}

function save(l: Learned) {
  try { window.localStorage.setItem(STORE, JSON.stringify(l)) } catch { /* full or blocked: estimates only get worse */ }
}

/** A short, stable key for text: what ran is never stored, only this. */
export function keyOf(...parts: string[]): string {
  // FNV-1a over the parts, whitespace runs folded so reformatting matches.
  let h = 0x811c9dc5
  const s = parts.map((p) => p.trim().replace(/\s+/g, ' ')).join('\u0000')
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i)
    h = Math.imul(h, 0x01000193)
  }
  return (h >>> 0).toString(36)
}

/** Remembers one measured value (a duration, or a rate) under a key. */
export function remember(key: string, value: number) {
  if (!Number.isFinite(value) || value <= 0) return
  const l = load()
  const prev = l[key]?.v ?? []
  l[key] = { at: Date.now(), v: [value, ...prev].slice(0, PER_KEY) }
  const keys = Object.keys(l)
  if (keys.length > MAX_KEYS) {
    keys.sort((a, b) => l[a]!.at - l[b]!.at).slice(0, keys.length - MAX_KEYS).forEach((k) => { delete l[k] })
  }
  save(l)
}

/** What was remembered under a key, newest first. */
export function recall(key: string): number[] {
  return load()[key]?.v ?? []
}

/**
 * What a run of `size` should take, from earlier runs of the same kind and
 * their sizes: the typical time per unit, times this size. Runs with no size
 * count by their duration alone. Null with nothing to go by.
 */
export function scaledExpect(runs: readonly { ms: number; size?: number }[], size?: number): number | null {
  const rated = runs.filter((r) => r.ms > 0 && r.size && r.size > 0)
  if (size && size > 0 && rated.length > 0) return typical(rated.map((r) => r.ms / r.size!))! * size
  return typical(runs.map((r) => r.ms))
}

interface RunLike {
  id: string
  state: string
  startedAt?: string | null
  finishedAt?: string | null
}

/**
 * What a run should take from the same server's earlier finished runs of
 * its kind (state done), newest five, scaled by `size` where each has one.
 */
export function expectFromRuns<T extends RunLike>(run: T, past: readonly T[], size?: (r: T) => number | undefined): number | null {
  const ms = (r: T) => (r.startedAt && r.finishedAt ? Date.parse(r.finishedAt) - Date.parse(r.startedAt) : NaN)
  const runs = past.filter((p) => p.id !== run.id && p.state === 'done')
    .map((p) => ({ ms: ms(p), size: size?.(p) })).filter((p) => p.ms > 0).slice(0, 5)
  return scaledExpect(runs, size?.(run))
}
