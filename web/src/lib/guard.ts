import type { QueryClient } from '@tanstack/react-query'
import { redirect } from '@tanstack/react-router'
import { meQuery } from '~/lib/queries'
import { isConfigured, switchOrganization } from '~/lib/live'
import { canSee, type Audience } from '~/lib/roles'

/**
 * Sends a role that is not this page's audience to Servers, which every role
 * may open.
 *
 * The menu hides these pages, but a bookmark or a typed address would still
 * land on them, and "only my servers" has to hold for those too. This is about
 * what is shown, not what is allowed: the control plane already narrows every
 * list, and refuses every write, for these roles on its own.
 *
 * A failed identity lookup lets the page render: the sign-in gate and the
 * page's own error state are better placed to say what went wrong than a
 * redirect would be.
 */
/** Websites: the fleet roles, and anyone who was given a check. */
export async function guardChecks(queryClient: QueryClient): Promise<void> {
  const me = await queryClient.ensureQueryData(meQuery()).catch(() => undefined)
  if (me && !canSee(me.role, 'fleet') && !me.seesChecks) throw redirect({ to: '/assets', replace: true })
}

export async function guard(queryClient: QueryClient, audience: Audience): Promise<void> {
  const me = await queryClient.ensureQueryData(meQuery()).catch(() => undefined)
  if (me && !canSee(me.role, audience)) throw redirect({ to: '/assets', replace: true })
}

/**
 * Global: its users only, and only signed in there. One of them arriving
 * from an organization (the sidebar's Global entry, a bookmark) is switched
 * to Global first, and the page loads again there; anyone else lands on
 * Home, and the control plane answers 404 to their requests there anyway.
 *
 * A preload does nothing. The router preloads a link's route when the pointer
 * merely rests on it, and switching there moved the whole session to Global:
 * a super admin in an organization who brushed past the sidebar's Global
 * entry on the way to About or Fold menu was thrown out of the organization
 * without clicking anything. The switch waits for the navigation itself,
 * whose beforeLoad runs again.
 */
export async function guardGlobal(queryClient: QueryClient, preload = false): Promise<void> {
  if (preload) return
  const me = await queryClient.ensureQueryData(meQuery()).catch(() => undefined)
  if (!me || me.org?.global === true) return
  if (!isConfigured()) {
    // The demo fixture has no Global to switch to.
    if (me.superAdmin !== true) throw redirect({ to: '/', replace: true })
    return
  }
  const global = me.orgs?.find((o) => o.global)
  if (me.superAdmin !== true || !global) throw redirect({ to: '/', replace: true })
  try {
    await switchOrganization(global.slug)
  } catch {
    throw redirect({ to: '/', replace: true })
  }
  window.location.replace(window.location.pathname + window.location.search)
  // The reload takes over; nothing from the organization is drawn meanwhile.
  await new Promise(() => {})
}
