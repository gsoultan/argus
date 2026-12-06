import { get, send } from '~/lib/live'

/*
 * What uses each disk's space: the types the control plane sends, its calls,
 * and the arithmetic the view does on them. The report keeps the agent's own
 * snake_case. Live only, like growing disks: an invented server's folders
 * shown as if real would invite deleting them.
 */

/** What a folder or file is for, as far as its path tells. */
export type SpaceKind =
  | 'log' | 'container' | 'database' | 'swap' | 'packages' | 'dump' | 'archive' | 'argus' | 'trash'

export interface SpaceDir {
  path: string
  bytes: number
  /** Files under it, at any depth. */
  files: number
  /** Entries it holds itself. */
  items: number
  kind?: SpaceKind
}

export interface SpaceFile {
  path: string
  bytes: number
  modified: string
  kind?: SpaceKind
}

export interface SpaceFS {
  mount: string
  fs: string
  total: number
  used: number
  avail: number
  /** What the walk found in files, as du counts. */
  counted: number
  files: number
  folders: number
  unreadable?: number
  partial?: boolean
  /** The folders worth a line, the mount first; a parent before its children. */
  dirs: SpaceDir[]
  largest: SpaceFile[]
  /** Filesystems mounted below this one, not walked into. */
  skipped?: string[]
}

export interface SpaceReport {
  scanned_at: string
  took_ms: number
  error?: string
  filesystems: SpaceFS[]
}

export interface SpaceBefore {
  scannedAt: string
  used: number
  dirs: Record<string, number>
}

export interface DiskSpaceView {
  hostname: string
  enrolled: boolean
  reported: boolean
  supported: boolean
  reason?: string
  scanning: boolean
  scanAsked: boolean
  report: SpaceReport | null
  /** Each filesystem, by mount, as a walk about a week before found it. */
  before: Record<string, SpaceBefore>
}

export async function assetDiskSpace(assetId: string): Promise<DiskSpaceView> {
  return get(`/api/v1/assets/${encodeURIComponent(assetId)}/disk-space`)
}

export async function scanDiskSpace(assetId: string): Promise<{ scanId: string }> {
  return send('POST', `/api/v1/assets/${encodeURIComponent(assetId)}/disk-space/scan`, {})
}

/* ── Arithmetic ──────────────────────────────────────────────────────────── */

/** The folder p's parent, or '' for the mount itself. */
export function parentOf(p: string, mount: string): string {
  if (p === mount) return ''
  const i = p.lastIndexOf('/')
  const parent = i <= 0 ? '/' : p.slice(0, i)
  return parent.length < mount.length ? mount : parent
}

/** The listed folders directly under p, largest first. */
export function childrenOf(f: SpaceFS, p: string): SpaceDir[] {
  return f.dirs.filter((d) => d.path !== f.mount && parentOf(d.path, f.mount) === p).sort((a, b) => b.bytes - a.bytes)
}

/** What a folder holds besides its listed folders: its own files and the folders too small for a line. */
export function restOf(dir: SpaceDir, kids: SpaceDir[]): { bytes: number; items: number } {
  return {
    bytes: Math.max(0, dir.bytes - kids.reduce((n, k) => n + k.bytes, 0)),
    items: Math.max(0, dir.items - kids.length),
  }
}

/** The folders from the mount down to p, for the path above the list. */
export function trail(f: SpaceFS, p: string): string[] {
  const out: string[] = []
  for (let cur = p; cur !== ''; cur = parentOf(cur, f.mount)) out.unshift(cur)
  return out
}

/** The last part of a path, or the mount itself. */
export function baseName(p: string, mount: string): string {
  if (p === mount) return mount
  return p.slice(p.lastIndexOf('/') + 1)
}

/** Whole days between two times, at least 1. */
export function daysBetween(from: string, to: string): number {
  return Math.max(1, Math.round((Date.parse(to) - Date.parse(from)) / 86_400_000))
}

/** How a filesystem's use moved since an earlier walk, and when it fills at that pace. */
export function growth(f: SpaceFS, before: SpaceBefore | undefined, scannedAt: string):
  { grew: number; days: number; fullInDays: number | null } | null {
  if (!before) return null
  const days = daysBetween(before.scannedAt, scannedAt)
  const grew = f.used - before.used
  const perDay = grew / days
  const fullInDays = perDay > 0 && f.avail > 0 ? Math.max(1, Math.round(f.avail / perDay)) : null
  return { grew, days, fullInDays }
}

/** How much a folder grew since the earlier walk; null when it was not listed then. */
export function dirGrowth(d: SpaceDir, before: SpaceBefore | undefined): number | null {
  if (!before) return null
  const was = before.dirs[d.path]
  return was === undefined ? null : d.bytes - was
}

/** The filesystem a path is on: the longest mount it is under. */
export function mountOf(p: string, mounts: string[]): string | undefined {
  let best: string | undefined
  for (const m of mounts) {
    const under = m === '/' || p === m || p.startsWith(m + '/')
    if (under && (!best || m.length > best.length)) best = m
  }
  return best
}

/** What to do about a folder or file of a kind, in a few words, and whether it must stay. */
export function kindAdvice(kind: SpaceKind | undefined): { label: string; keep: boolean; tab?: 'logs' } | null {
  switch (kind) {
    case 'log': return { label: 'Log · clean up in Logs', keep: false, tab: 'logs' }
    case 'container': return { label: 'Containers · prune images instead', keep: true }
    case 'database': return { label: 'Database files · kept', keep: true }
    case 'swap': return { label: 'Swap in use · kept', keep: true }
    case 'packages': return { label: 'Package cache', keep: false }
    case 'dump': return { label: 'Crash dump', keep: false }
    case 'archive': return { label: 'Archive or backup', keep: false }
    case 'argus': return { label: 'Argus · kept', keep: true }
    case 'trash': return { label: 'Trash', keep: false }
    default: return null
  }
}

/** Fullest first, the way the Disks tab orders filesystems. */
export function fullestFirst(list: SpaceFS[]): SpaceFS[] {
  const pct = (f: SpaceFS) => (f.used + f.avail > 0 ? f.used / (f.used + f.avail) : 0)
  return [...list].sort((a, b) => pct(b) - pct(a))
}
