import { describe, expect, it } from 'vitest'
import {
  childrenOf, deletable, dirGrowth, growth, kindAdvice, mountOf, parentOf, restOf, trail, type SpaceFS,
} from '~/lib/spaceApi'

const GB = 1 << 30

function fs(mount: string, dirs: [string, number, number][]): SpaceFS {
  return {
    mount, fs: 'ext4', total: 40 * GB, used: 35 * GB, avail: 5 * GB, counted: 35 * GB, files: 0, folders: 0,
    dirs: dirs.map(([path, bytes, items]) => ({ path, bytes, items, files: 0 })), largest: [],
  }
}

describe('folders', () => {
  const root = fs('/', [['/', 35 * GB, 20], ['/var', 21 * GB, 8], ['/home', 7 * GB, 2], ['/var/lib', 14 * GB, 4],
    ['/var/lib/docker', 10 * GB, 3]])

  it('finds a folder’s parent, stopping at the mount', () => {
    expect(parentOf('/', '/')).toBe('')
    expect(parentOf('/var', '/')).toBe('/')
    expect(parentOf('/var/lib', '/')).toBe('/var')
    expect(parentOf('/data', '/data')).toBe('')
    expect(parentOf('/data/pg', '/data')).toBe('/data')
  })

  it('lists the folders directly under one, largest first', () => {
    expect(childrenOf(root, '/').map((d) => d.path)).toEqual(['/var', '/home'])
    expect(childrenOf(root, '/var/lib').map((d) => d.path)).toEqual(['/var/lib/docker'])
  })

  // What a folder holds besides the listed ones is shown as one line, so
  // the lines add up to the folder.
  it('tells the rest of a folder as a remainder', () => {
    const v = root.dirs[1]
    expect(restOf(v!, childrenOf(root, '/var'))).toEqual({ bytes: 7 * GB, items: 7 })
  })

  it('walks back to the mount for the path above the list', () => {
    expect(trail(root, '/var/lib/docker')).toEqual(['/', '/var', '/var/lib', '/var/lib/docker'])
    const data = fs('/data', [['/data', GB, 1], ['/data/pg', GB, 1]])
    expect(trail(data, '/data/pg')).toEqual(['/data', '/data/pg'])
  })
})

describe('growth', () => {
  const f = fs('/', [['/var', 21 * GB, 1], ['/new', GB, 1]])

  it('says how fast a disk fills, from a walk a week before', () => {
    const g = growth(f, { scannedAt: '2026-11-29T10:00:00Z', used: 31.8 * GB, dirs: {} }, '2026-12-06T10:00:00Z')
    expect(g?.days).toBe(7)
    expect(g?.grew).toBeCloseTo(3.2 * GB, -3)
    // 5 GB free at 3.2 GB a week.
    expect(g?.fullInDays).toBe(11)
  })

  it('does not count down when the disk is not filling', () => {
    const g = growth(f, { scannedAt: '2026-11-29T10:00:00Z', used: 36 * GB, dirs: {} }, '2026-12-06T10:00:00Z')
    expect(g?.fullInDays).toBeNull()
  })

  it('has nothing to say without an earlier walk', () => {
    expect(growth(f, undefined, '2026-12-06T10:00:00Z')).toBeNull()
  })

  // A folder too small to list a week ago is new to the list, not new on
  // the disk: it is told apart from one that grew by its whole size.
  it('tells a folder not listed before apart from one that grew', () => {
    const b = { scannedAt: '2026-11-29T10:00:00Z', used: 30 * GB, dirs: { '/var': 19 * GB } }
    expect(dirGrowth(f.dirs[0]!, b)).toBe(2 * GB)
    expect(dirGrowth(f.dirs[1]!, b)).toBeNull()
  })
})

describe('where a file is', () => {
  it('finds the filesystem a deleted file was on', () => {
    const mounts = ['/', '/data', '/data/pg']
    expect(mountOf('/var/log/nginx/access.log.1', mounts)).toBe('/')
    expect(mountOf('/data/x', mounts)).toBe('/data')
    expect(mountOf('/data/pg/base/1', mounts)).toBe('/data/pg')
    expect(mountOf('/database', mounts)).toBe('/')
  })
})

describe('advice', () => {
  it('keeps what a service needs', () => {
    expect(kindAdvice('database')?.keep).toBe(true)
    expect(kindAdvice('swap')?.keep).toBe(true)
    expect(kindAdvice('log')?.tab).toBe('logs')
    expect(kindAdvice(undefined)).toBeNull()
  })
})

describe('what can be deleted from here', () => {
  // The same list the control plane plans from and the agent checks:
  // anything a service needs is left to its own tab or tool.
  it('offers only what is deleted by hand', () => {
    expect(deletable(undefined)).toBe(true)
    expect(deletable('archive')).toBe(true)
    expect(deletable('dump')).toBe(true)
    for (const k of ['log', 'database', 'swap', 'container', 'argus'] as const) expect(deletable(k)).toBe(false)
  })
})
