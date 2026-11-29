import { createFileRoute } from '@tanstack/react-router'
import { policyQuery } from '~/lib/queries'
import { guard } from '~/lib/guard'
import { SettingsPage } from '~/components/SettingsPage'

export const Route = createFileRoute('/settings')({
  beforeLoad: ({ context }) => guard(context.queryClient, 'fleet'),
  component: () => <SettingsPage scope="org" />,
  // Which section is open, so a reload or a shared link lands on it.
  validateSearch: (s: Record<string, unknown>): { section?: string } => ({
    ...(typeof s.section === 'string' && s.section ? { section: s.section } : {}),
  }),
  loader: ({ context }) => context.queryClient.ensureQueryData(policyQuery()),
})
