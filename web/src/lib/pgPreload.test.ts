import { describe, expect, it } from 'vitest'
import { keeps, preloadState, setupDoneWords, type ExtensionSetupResult } from '~/lib/pgPreload'

const pre = (o: Partial<ExtensionSetupResult['preload']> = {}) => ({
  library: 'pg_stat_statements', running: [], configured: [], loaded: false, listed: false, clients: 3, ...o,
})

describe('pg_stat_statements and other preloaded extensions', () => {
  // The bug: CREATE EXTENSION alone left it "installed" in the list while
  // every read of it failed. Installed is not the same as working.
  it('says an installed extension Postgres has not loaded does not work yet', () => {
    expect(preloadState({ name: 'pg_stat_statements', installedVersion: '1.10', preload: 'pg_stat_statements' })).toBe('setup')
    expect(preloadState({ name: 'pg_stat_statements', installedVersion: '1.10', preload: 'pg_stat_statements', listed: true })).toBe('restart')
    expect(preloadState({ name: 'pg_stat_statements', installedVersion: '1.10', preload: 'pg_stat_statements', listed: true, loaded: true })).toBeNull()
    expect(preloadState({ name: 'hstore', installedVersion: '1.8' })).toBeNull()
  })
  it('names what else is preloaded, which the setup keeps', () => {
    expect(keeps(pre({ configured: ['auto_explain', 'pg_stat_statements'] }))).toBe('Keeps what is there: auto_explain.')
    expect(keeps(pre())).toBe('Nothing else is preloaded now.')
  })
  it('says how each setup ended', () => {
    expect(setupDoneWords('pg_stat_statements', { sql: '', preload: pre({ loaded: true, listed: true }), installed: true, restarted: true }))
      .toMatchObject({ ok: true, text: expect.stringContaining('reopen the database') })
    expect(setupDoneWords('pg_stat_statements', { sql: '', preload: pre({ listed: true }), installed: true }))
      .toMatchObject({ ok: true, text: expect.stringContaining('next restart') })
    expect(setupDoneWords('timescaledb', { sql: '', preload: pre({ listed: true }), installError: 'must be preloaded' }))
      .toMatchObject({ ok: true, text: expect.stringContaining('set it up again after the restart') })
    expect(setupDoneWords('pg_stat_statements', { sql: '', preload: pre({ listed: true }), installed: true, restartError: 'systemctl failed' }))
      .toMatchObject({ ok: false, text: expect.stringContaining('was not restarted: systemctl failed') })
  })
})
