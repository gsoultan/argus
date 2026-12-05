import { describe, expect, it } from 'vitest'
import { applySql, OPTIONS_SQL, osReserveMB, recommend, undoSql, UNLIMITED_MB, type MSSQLServer } from '~/lib/mssqlTuning'

const GB = 1024 ** 3

// What a fresh SQL Server 2022 Developer edition reports.
function fresh(over: Record<string, number> = {}, edition = 3): MSSQLServer {
  return {
    version: '16.0.4135.4',
    edition,
    options: {
      'max server memory (MB)': UNLIMITED_MB, 'max degree of parallelism': 0, 'cost threshold for parallelism': 5,
      'optimize for ad hoc workloads': 0, 'backup compression default': 0, 'show advanced options': 0, ...over,
    },
  }
}

const host = { memoryBytes: 16 * GB, cpus: 8 }
const by = (s: MSSQLServer, h = host, w: 'web' | 'mixed' | 'reporting' = 'mixed') =>
  Object.fromEntries(recommend(h, s, w).map((a) => [a.name, a]))

describe('recommend', () => {
  it('caps memory, leaving the system its share', () => {
    expect(osReserveMB(16 * GB)).toBe(4096)
    expect(osReserveMB(64 * GB)).toBe(10 * 1024)
    expect(osReserveMB(4 * GB)).toBe(1024)
    const a = by(fresh())
    expect(a['max server memory (MB)']?.recommended).toBe(12 * 1024)
    expect(a['max server memory (MB)']?.current).toBe('no limit')
    expect(a['max server memory (MB)']?.words).toBe('12 GB')
  })

  it('limits parallelism to what the processors give', () => {
    expect(by(fresh())['max degree of parallelism']?.recommended).toBe(8)
    expect(by(fresh(), { ...host, cpus: 4 })['max degree of parallelism']?.recommended).toBe(4)
    expect(by(fresh(), { ...host, cpus: 1 })['max degree of parallelism']).toBeUndefined()
    expect(by(fresh())['cost threshold for parallelism']?.recommended).toBe(50)
    expect(by(fresh(), host, 'reporting')['cost threshold for parallelism']?.recommended).toBe(30)
  })

  it('compresses backups except on Express, and leaves alone what is close', () => {
    expect(by(fresh())['backup compression default']?.recommended).toBe(1)
    expect(by(fresh({}, 4))['backup compression default']).toBeUndefined()
    const tuned = fresh({ 'max server memory (MB)': 11 * 1024, 'max degree of parallelism': 8, 'cost threshold for parallelism': 50,
      'optimize for ad hoc workloads': 1, 'backup compression default': 1 })
    expect(recommend(host, tuned)).toEqual([])
  })
})

describe('the statements', () => {
  it('shows advanced options only while it sets them, and undoes to what was read', () => {
    const s = fresh()
    const advice = recommend(host, s)
    const apply = applySql(advice, s)
    expect(apply.split('\n')[0]).toBe("EXEC sp_configure N'show advanced options', 1;")
    expect(apply).toContain("EXEC sp_configure N'max server memory (MB)', 12288;")
    expect(apply.trimEnd().endsWith("EXEC sp_configure N'show advanced options', 0;\nRECONFIGURE;")).toBe(true)
    const undo = undoSql(advice, s)
    expect(undo).toContain(`EXEC sp_configure N'max server memory (MB)', ${UNLIMITED_MB};`)
    expect(undo).toContain("EXEC sp_configure N'cost threshold for parallelism', 5;")
  })

  it('leaves advanced options on when they already were', () => {
    const s = fresh({ 'show advanced options': 1 })
    const apply = applySql(recommend(host, s), s)
    expect(apply).not.toContain("'show advanced options'")
    expect(OPTIONS_SQL).toMatch(/^SELECT name, CONVERT\(bigint, value_in_use\) FROM sys.configurations WHERE name IN \(N'max server memory \(MB\)'/)
  })
})
