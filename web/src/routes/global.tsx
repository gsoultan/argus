import { createFileRoute } from '@tanstack/react-router'
import { guardGlobal } from '~/lib/guard'
import { SettingsPage } from '~/components/SettingsPage'

/**
 * Global: Argus itself, for every organization on it. Super admins only.
 * The same layout as Settings, with Argus's own sections instead of an
 * organization's.
 */
export const Route = createFileRoute('/global')({
  beforeLoad: ({ context, preload }) => guardGlobal(context.queryClient, preload),
  component: () => <SettingsPage scope="global" />,
  validateSearch: (s: Record<string, unknown>): { section?: string } => ({
    ...(typeof s.section === 'string' && s.section ? { section: s.section } : {}),
  }),
})
