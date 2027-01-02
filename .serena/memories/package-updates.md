# Operating system package updates

The agent finds apt, dnf, yum or zypper updates on its server and installs
them when the console asks or when a tag's rule and maintenance window say so.
Agent: `internal/agent/packages*.go`. Control plane:
`internal/control/package_updates.go` (store) and `package_routes.go`
(heartbeat part, routes, audit, alerts). Migration 050. Console: the server's
Updates tab (`web/src/components/server/UpdatesTab.tsx`), the fleet card on
Servers (`PackageFleet.tsx`), Settings › Updates (`PackageUpdateSettings.tsx`),
queries in `web/src/lib/packageQueries.ts`. Live only: nothing here has a
fixture.

## How a run travels

- Everything rides the heartbeat. The agent sends `packages` (support, the
  latest report when newer than the last one delivered, the run it is
  following); the reply carries `packages` (check on/off, a check id the
  console asked for, the oldest queued/running/rebooting run). No background
  loop on the control plane.
- A run stays on every reply until the agent reports how it ended, so a lost
  reply only delays it. `sent_at` is set the first time it rides a reply; from
  then it cannot be taken back (a package manager must not be stopped half
  way).
- The install runs in a transient systemd unit (`argus-packages-<id>`) outside
  the agent's sandbox and cgroup, so it survives an agent restart. State is in
  files under the agent's state dir; the agent follows them every 2 s.
- A helper that vanished is settled by the agent: a run that asked for a
  reboot and finds a new boot id is done (rebooted); anything else is
  interrupted, the package manager is repaired (`dpkg --configure -a`,
  `apt-get -f install`, reinstall what `dpkg --audit` lists) and a fresh check
  is queued.
- The control plane calls a running/rebooting run with no update for three
  hours interrupted (`step = 'stale'`), freeing the server. A late report from
  the agent still lands on such a run and is audited as the real outcome.

- A reboot by itself is a run with mode `reboot`: nothing is installed, the
  helper reboots, and the agent that comes back settles it on the new boot id
  and looks for updates again (so "reboot needed" clears). Only offered when
  the agent's beat says `reboot: true`; the "needs a reboot" alert has subject
  `package-reboot:<agent>` and is closed by a run that rebooted.

- A release upgrade is a run with mode `release_upgrade`
  (`internal/agent/packages_release*.go`, migration 076, docs/os-upgrades.md).
  The check reports `release` (current, next, tool, reason, blockers); the
  run's `expect` is the version approved, and the helper stops if the server
  offers another. Ubuntu: do-release-upgrade with `RemoveObsoletes=no` in
  release-upgrades.d/argus.cfg for the run. Debian: rewrite Debian entries to
  the new codename, turn off third-party ones naming the old, put sources back
  if the new lists fail, then upgrade --without-new-pkgs and full-upgrade.
  RHEL family: leapp preupgrade (inhibitors stop it), leapp upgrade. Always
  reboots; the agent on the new boot reads /etc/os-release and calls it done
  only on the approved version, then `packages-release-finish` repairs the
  package manager and reinstalls the agent's tools (sshd, sftp-server, DB
  clients) that the upgrade removed. Refused where argus-control is installed;
  one server at a time; stale after 8 h, not 3.

## Rules

- One rule per tag, first match by position wins, plus exactly one rule with
  tag '' for every other server (seeded as notify). Modes off, notify,
  security, all. Windows are days + start minute + length, by the server's own
  clock (`utc_offset_minutes` from its report).
- Automatic runs: at most one per server per window (unique index on
  hostname + window_start), only with something to install, never retried in
  the same window, never caught up after a missed one. Rules are their own
  approval; `needs_approval` applies to runs asked by hand only, and the
  asker cannot approve their own.
- Holds (`gateway_policy.package_holds`) keep packages out of all and
  security runs; a package named by hand is installed anyway.
- Several servers: one batch, one at a time in the order picked; a failed or
  interrupted run cancels the ones after it (`advanceBatch`).

- Automatic release upgrades (migration 129, `package_release_auto.go`): a
  rule's `release` is manual or auto, with its own window (>= 2 h) and
  `release_delay_days` counted from `agents.release_offered_at`, which
  `noteReleaseOffered` sets when a report first offers that Next (a failed
  check changes nothing). `releaseDue` is the whole decision and is shared
  with the Updates tab's `autoRelease`. Started after the ordinary run on the
  same heartbeat, so updates go first; the one-per-window index now includes
  `mode = 'release_upgrade'` so the two do not take each other's turn.
  `startAutoRelease` takes a per-schema advisory lock and refuses while any
  release_upgrade is pending in the organization or a failed/interrupted
  automatic one is newer than `gateway_policy.release_auto_resumed_at`
  (POST settings/package-updates/release-resume). No snapshot is taken.

## Things that bit

- `apt-get update` exits 0 when every mirror fails; `aptFetchFailed` reads the
  output instead.
- `dpkg --configure -a` does not fix a half-installed package; the repair
  reinstalls what `dpkg --audit` lists.
- A failed upgrade left a server half configured and the Updates tab still
  offered "Reboot now"; rebooting it broke the server. Now every apt check
  reports `unfinished` (`dpkg --audit`), and while it is non-empty the tab
  shows "Do not reboot this server yet", the control plane refuses reboot
  runs (`unfinishedRefusal`), the agent refuses them and skips a run's
  reboot (`rebootRefusal`, packages_unfinished.go), a release upgrade is
  blocked, and a release upgrade that exits 0 with packages unfinished is
  repaired and not rebooted. Failure messages name the package dpkg failed
  on (`dpkgFailed`, from apt-term.log).
- Console alert severity is `warning`, not `warn` (the audit log uses `warn`).
- `dedupe` sorts; a batch's order must not go through it.
- storm cannot map `SMALLINT[]`; window days are `INTEGER[]`.

Tested live on Ubuntu 24.04 (apt) and Oracle Linux 9 (dnf) in containers;
zypper only through unit tests.

## How a run ended (2026-11)

- The agent sends `outcome` {changed yes/no/unknown, why, next[]} on a run
  that ended badly, and `steps` [{step, at}] on every run; stored together in
  `package_runs.detail` (migration 080), served as `outcome` and `steps`.
  Older agents send neither; the console then reads `message` and says
  "Not sure" unless the run's own record settles it.
- "Part way between releases" is said only when dpkg's log
  (`/var/log/dpkg.log`) shows an install/upgrade/remove/purge/configure at or
  after the run started (`dpkgChangedSince`). No change: no repair, and on
  Debian the apt sources go back to the old release. Unreadable log: unknown,
  worded "may be part way".
- Console: `components/server/RunPanel.tsx` holds the result card (newest
  ended run at the top of the Updates tab; a failure for a day, a success for
  an hour, until dismissed in that browser), `LastHeard` (from the view's
  `heardAt`, the agent's last_seen_at; amber after 60 s, explained while
  rebooting) and per-step times.

## PostgreSQL and apt sources (2026-11)

- The check adds `postgres` (agent `packages_postgres.go`) and `apt_sources`
  (`packages_aptsources.go`) to the report, apt servers only. Runs:
  `postgres_upgrade` (expect "17/main:19"), `postgres_drop_old` (expect
  "17/main"), `apt_sources_fix` (expect = fingerprint of what was shown);
  migration 116, helper in `packages_postgres_apply.go`. Control refuses a run
  the latest report does not offer as asked (`postgresReady`); one server at a
  time; `postgres_upgrade` goes stale after 8 h like a release upgrade.
- Offered only for exactly one running cluster older than the newest
  `postgresql-N` apt can install. The run re-reads everything and changes
  nothing if it differs. Backup first; old cluster kept stopped; dropping it is
  a separate, confirmed run.
- A newer `postgresql-client-N` than every cluster is said to be harmless,
  with no button: the postgresql-client metapackage depends on it.
- Leftovers are moved only when `<base>.sources|.list` exists beside them; a
  card appears only when apt actually prints a notice for one.
- Logical slots that pg_upgrade would refuse (no reader, or lost) are
  `waiting_slots`, not blocker strings, so the card can put each beside its
  Change capture reading and link to `/databases/$id?panel=cdc&slot=`. They
  block all the same: the agent's `Blocked()` and control's `blocked()` add
  them back. An older agent still sends them as blocker strings.
- Control's `PgUpgrade` must carry every field the card reads: it re-marshals
  the report, and `notes` was silently dropped until it was added there.
- Console: `components/server/PostgresCard.tsx` on the Updates tab.
- Window clock: `gateway_policy.package_time_zone` ('' = each server's own
  clock from the agent's `utc_offset_minutes`). Every window decision goes
  through `PackagePolicy.clockOffset`/`onClock` (`package_clock.go`), never
  `report.UTCOffsetMinutes` directly; the view sends `timeZone` and
  `clockOffsetMinutes` so the console shows times on the same clock.
  `time/tzdata` is embedded so zones resolve on hosts without zoneinfo.

## Third-party sources apt cannot check (2026-12)

- `E: The repository '<uri> <suite> InRelease' is not signed` for a third
  party (Docker's NO_PUBKEY on 2026-12-07) used to fail the whole check. Now
  `onlyThirdPartyRefused` takes it as a warning like a refused source, and
  the report carries `apt_sources.unsigned` (`packages_unsigned.go`): the
  key ids apt named (gpgv's NO_PUBKEY/EXPKEYSIG and sqv's "Missing key"),
  the problem, the file, its signed-by. The OS archive unsigned still fails.
- `vendorKeyURL` is the whole list of vendors whose key Argus fetches
  (Docker, Redis, PGDG, Microsoft, NodeSource, Grafana, HashiCorp, nginx),
  always over HTTPS. Unknown vendors are offered "off" only, never guessed.
- The apt_sources_fix run refuses a key file that does not hold every key
  apt named (fingerprints parsed by hand, v4 and v6; a secret key packet is
  refused), writes it to `/etc/apt/keyrings/<existing>.asc` or
  `argus-<host>.asc`, repoints signed-by, runs apt update, and puts key and
  entry back if apt still refuses. The run's audit entry names host, key URL
  and key file (`aptSourcesWhat`).

## Tried for real: 22.04 → 24.04 in a systemd container (2026-12-08)

Ubuntu 22.04 with systemd as PID 1 in a privileged container, the agent under
its packaged unit, a run started through `Packages.Handle`, the reboot played
by restarting the container with a fresh boot id bind-mounted over
`/proc/sys/kernel/random/boot_id`. Clean run: about 2.5 minutes, settled done
on the new boot. Agent SIGKILLed nine times mid-upgrade: the helper went on,
settled done. Not enough room in /var/cache/apt/archives: refused before any
change, said so.

- **/tmp mounted noexec** (CIS) made do-release-upgrade print "Can not run the
  upgrade" and exit 0; the run ended on "finished, but the server says 22.04;
  look at main.log", a log that refusal never writes. The upgrader now runs
  with TMPDIR under the state dir when /tmp is noexec (`upgraderTmp`), and the
  refusal is quoted (`distUpgradeRefused`).
- **Power cut mid-upgrade read as success.** base-files is unpacked early, so
  os-release named 24.04 on a half-upgraded server (packages `ri`, sshd
  failing), and settle took that for done. Across a reboot, a new os-release
  now counts only with `release-tool-done` naming the run, which the helper
  writes (durably) once the tool finished and the version checked. Without
  it: interrupted, part way, repaired; the next check lists what is left
  (112 updates) and blocks another release upgrade until they are in.
- The upgrader's "NvidiaDetection returned a error" (no lspci) is noise.

## A mirror that refuses a file (2027-01-02)

- apt update read id.archive.ubuntu.com, then do-release-upgrade got 403 for
  one .deb and aborted, saying "check your Internet connection". The switch
  in `packages_mirror.go` was offered only when apt update failed.
- `packages_mirror_refused.go`: when every failed fetch of an upgrade step
  (do-release-upgrade's main.log, Debian's apt-get, the catch-up
  full-upgrade) is from one country mirror and a HEAD on the main archive
  for the same path answers 200, the refusal is kept in
  `<state>/mirror-refused.json` and, if dpkg changed nothing, the run says
  so. `withRefusedMirror` adds it to every report's `apt_sources.mirror`
  (`file`, `refused_at` set) for 7 days or until apt no longer names the
  mirror; merged in `Packages.maybeCheck`, the helper's `writeReport` and
  `applyAptSourcesFix`, so the fingerprint agrees. A successful
  `switchMirror` forgets it. The next release run asks the mirror for the
  file again before any change and stops if it still refuses.
- Console: the release card shows the refused-file alert with the
  apt_sources_fix button; the Waiting to install card leaves it to it.
