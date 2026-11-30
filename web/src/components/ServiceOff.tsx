import { Button } from '@mantine/core'
import { Link } from '@tanstack/react-router'
import { IconPuzzle } from '@tabler/icons-react'
import { EmptyState, PageBody } from '~/components/page'
import type { ServiceName } from '~/lib/live'

const TITLES: Record<ServiceName, string> = {
  databases: 'Databases',
  brokers: 'Brokers',
  cloud: 'Cloud',
  secrets: 'Secrets',
  websites: 'Websites',
  networks: 'Networks & VPN',
}

/**
 * What a page of a service this organization does not have shows instead,
 * so an old bookmark or an alert's link lands somewhere that says why rather
 * than on an error. The control plane answers 404 to the service's routes
 * whatever the console draws.
 */
export function ServiceOff({ service }: { service: ServiceName }) {
  return (
    <PageBody>
      <EmptyState
        icon={IconPuzzle}
        title={`${TITLES[service]} is not switched on for this organization`}
        description="Services are switched on by the people who run this Argus, one organization at a time. Ask your administrator if you need it; nothing has been deleted."
        action={<Button component={Link} to="/" variant="light" size="xs">Back to Home</Button>}
      />
    </PageBody>
  )
}
