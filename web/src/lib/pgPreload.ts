/*
Extensions that only work once Postgres has loaded their library at start
(pg_stat_statements, pg_cron, timescaledb…). The agent says which ones need
it and where each stands: `listed` in shared_preload_libraries, so the next
start loads it, and `loaded`, so it works now. extension.setup adds it to the
setting, restarts Postgres when asked, and installs it; see
internal/tunnel/pgpreload.go. Pure, so the words are tested.
*/

export interface PreloadFacts {
  name: string
  installedVersion?: string
  preload?: string
  loaded?: boolean
  listed?: boolean
}

/** Where an extension that needs preloading stands, or null when it works or needs none. */
export type PreloadState = 'restart' | 'setup' | null

export function preloadState(e: PreloadFacts): PreloadState {
  if (!e.preload || e.loaded) return null
  if (e.listed) return 'restart'
  return e.installedVersion ? 'setup' : null
}

export const PRELOAD_STATE: Record<Exclude<PreloadState, null>, { label: string; color: string; why: (name: string) => string }> = {
  restart: {
    label: 'waiting for a restart', color: 'amber',
    why: (n) => `${n} is in shared_preload_libraries but Postgres has not restarted since, so it is not loaded and collects nothing yet.`,
  },
  setup: {
    label: 'not loaded', color: 'rose',
    why: (n) => `${n} is installed, but it is not in shared_preload_libraries, so Postgres never loads it and every read of it fails.`,
  },
}

export interface PreloadNow {
  library: string
  running: string[]
  configured: string[]
  loaded: boolean
  listed: boolean
  changed?: boolean
  clients: number
}

export interface ExtensionSetupResult {
  sql: string
  preload: PreloadNow
  service?: string
  restarted?: boolean
  restartError?: string
  installed?: boolean
  installError?: string
}

/** What else the server preloads, which the setup keeps. */
export function keeps(p: PreloadNow): string {
  const others = p.configured.filter((x) => x !== p.library)
  return others.length ? `Keeps what is there: ${others.join(', ')}.` : 'Nothing else is preloaded now.'
}

/** One line on how a setup ended, and whether it worked. */
export function setupDoneWords(name: string, r: ExtensionSetupResult): { ok: boolean; text: string } {
  if (r.preload.loaded && r.installed) {
    return {
      ok: true,
      text: r.restarted
        ? `${name} works now. Postgres restarted to load it, which ended every open connection, this session’s too: reopen the database to keep working here.`
        : `${name} works now.`,
    }
  }
  if (r.restartError) {
    return { ok: false, text: `${name} is in shared_preload_libraries, but Postgres was not restarted: ${r.restartError}. It loads at the next restart.${r.installed ? '' : ' Set it up again after that to install it.'}` }
  }
  if (!r.preload.loaded) {
    return {
      ok: true,
      text: r.installed
        ? `${name} is installed and in shared_preload_libraries. It starts working at the next restart of Postgres; this list says so until then.`
        : `${name} is in shared_preload_libraries. It refuses to install until Postgres has restarted and loaded it: set it up again after the restart.`,
    }
  }
  return { ok: false, text: `${name} is loaded, but installing it failed: ${r.installError ?? 'unknown error'}.` }
}
