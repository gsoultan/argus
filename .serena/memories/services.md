# Services: what an organization has beyond Assets

`internal/control/services.go`, `services_routes.go`; console `web/src/components/nav.ts`
(`service` on each entry), `OrgServices.tsx` (Global › Organizations), `ServiceOff.tsx`.

## The model

- **Assets is always on**: servers, terminals, desktops, file transfer, approvals,
  teams, people, recordings, the audit log, network devices, the agent firewall.
- **Services** are switched on per organization by a platform administrator:
  `databases`, `brokers`, `cloud`, `secrets`, `websites`, `networks`.
  Databases is sold whole (pooling, tuning, PITR, HA, backups are not separate switches).
- `argus_platform.tenant_services`: one row per service that is on. Off = no row.
- **A new organization starts with Assets alone** (`markServicesDone` in
  `createTenantTx`). **The default organization has every service**: a
  single-organization install has nobody above it to ask.

## The upgrade

`backfillServices` runs at every start, after `ensureGlobal`. For each
organization without a row in `argus_platform.services_upgrade` it switches on
every service the organization has ever used (`serviceProbes`: live rows, plus
`ever` rows such as revoked app tokens and closed requests), writes the marker
in the same transaction, and records `service.enabled` by `upgrade` in the
organization's chain. Never runs again for that organization, so a service
switched off later stays off. If the check fails, every service is switched on
and `failed` is set; Platform › Organizations shows a badge.
`argus-control services plan` prints the plan without migrating (`OpenWithoutMigrating`).

## The gate

`serviceGate` sits after `sessionGate` on the console surface only (agents report
whatever is on their servers). A route of a service that is off answers **404**
with `errServiceOff`. `/api/v1/databases` holds databases and brokers alike: with
both on nothing is looked up; with one on, an `{id}` route looks up the engine,
the list is filtered (`filterByService`, access map too) and create checks the
engine. Switches are cached per organization for `serviceCacheTTL` (10 s); a
switch on this server forgets the entry at once. Unreadable switches count as
all on: the gate is what was bought, not who may do what.

## Switching off

Refused with 409 while `ServiceUsage` has live items (`ErrServiceInUse`, which
names them). Nothing is ever deleted by a switch. Both directions are recorded
in the organization's chain and Global's.

## Adding a service-backed feature

Give its nav entry a `service`, put its routes under a prefix `serviceForPath`
knows (or extend it), and add a probe to `serviceProbes` for anything that
should block switching the service off.
