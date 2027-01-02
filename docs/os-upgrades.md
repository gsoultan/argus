# Upgrading a server's operating system to a new release

Argus moves a managed Linux server to the next major release of its
operating system from the server's **Updates** tab: Ubuntu 22.04 to 24.04,
Debian 12 to 13, Red Hat Enterprise Linux, AlmaLinux, Rocky Linux or Oracle
Linux 8 to 9. This page says what that does, what it needs, and how to
upgrade the one server Argus will not upgrade for you: the one running
`argus-control`.

## What the console offers, and when

The agent works out the server's release and the next one each time it looks
for updates (every six hours, or on **Check now**):

| Distribution | Next release from | The upgrade is done by |
|---|---|---|
| Ubuntu | `do-release-upgrade -c`, so it follows `/etc/update-manager/release-upgrades` (LTS to LTS by default) | `do-release-upgrade`, non-interactive |
| Debian | Argus's own table of stable releases: 10 → 11 → 12 → 13 | apt, as the Debian release notes describe |
| RHEL, AlmaLinux, Rocky, Oracle Linux 7–9 | the next major version | `leapp` (ELevate on the rebuilds) |

SUSE, Fedora, Windows feature updates and macOS are not upgraded from the
console. A server whose distribution is supported but whose tool is missing
says what to install: `ubuntu-release-upgrader-core` on Ubuntu,
`leapp-upgrade` (RHEL) or the ELevate packages (AlmaLinux, Rocky, Oracle
Linux).

The button stays off until the server is ready, and the card says why not:

- updates are waiting for the current release (install them first, with
  **Install it now** on the card; Ubuntu's upgrader refuses otherwise);
- an installed update waits for a reboot (reboot from the same tab);
- `/` or `/var` has less than 3 GB free;
- `argus-control` is installed on the server (see below).

The agent must be new enough to do release upgrades; an older one is asked to
update first. Only admins and owners can ask, the server name has to be typed
to confirm, the rule's **needs a second admin** applies, and every request and
outcome is in the audit log. A release upgrade is asked for one server at a
time, never for a batch.

## Upgrading on their own

Each update rule in **Settings › Updates** (one per server tag, plus the one
for every other server) has two halves, and each organization has its own
rules:

- **Minor updates**: the packages of the release the server runs. Off,
  notify only, security updates or all updates, in the rule's maintenance
  window, rebooting if an update needs it and the rule allows it.
- **Major upgrades**: the next release, as above. **By hand** (the default,
  and what every rule was before) leaves it to the button on the server's
  **Updates** tab. **Automatically** has Argus ask for the same run itself.

An automatic major upgrade is held back more than an ordinary update:

- It has a **release window** of its own, at least two hours long, so it can
  go on a quieter night than the weekly security updates. A run starts inside
  the window and goes on past its end; it is never stopped half way.
- The release must have been **offered on that server for a number of days**
  first (30 by default, 0 to 365). Ubuntu already offers a new LTS to LTS
  servers only from its first point release; this is the organization's own
  wait on top, and the time to give a server a tag whose rule upgrades by
  hand. A server that starts offering a different release starts the wait
  again.
- The server must be **ready**, by every check the button makes: nothing
  waiting for a reboot, nothing dpkg left half configured, enough disk, an
  agent new enough, not the `argus-control` server. Updates still waiting
  for the current release are installed by the run itself first. When the
  rule's minor and major windows meet, the minor run goes first.
- **One server at a time across the organization.** The next starts, in its
  own window, only once the one before has ended.
- **A failure pauses the rest.** An automatic major upgrade that fails or is
  interrupted stops every other automatic one, in every rule, until an admin
  presses **Resume automatic major upgrades** in Settings › Updates. The
  server's Updates tab says what went wrong. Upgrading by hand is not paused.

**Which clock.** Window times run on each server's own clock by default, so a
window at 02:00 is 02:00 wherever that server is. **Windows run on** at the
top of Settings › Updates picks one time zone for the whole organization
instead (UTC, Asia/Jakarta, any IANA zone), and then every minor and major
window, on every server, opens at that zone's time, daylight saving
included. Every window time on the page, and on each server's Updates tab,
names the clock it is on.

The rule is the approval, as it is for automatic update runs: an admin chose
it, and the change is in the audit log. So is each automatic start (with how
long the release had been offered), each end, the pause and the resume. The
server's **Updates** tab says when its rule will upgrade it, or what stands in
the way.

Argus does not take a snapshot of the server for you. Where that matters,
keep those servers on a rule that upgrades by hand, or take snapshots on a
schedule that runs before the release window.

## What a run does

The run is the same helper as any update: a transient systemd unit outside
the agent, so it goes on if the agent restarts or loses the control plane.

1. **Check.** It refreshes the package lists and works the release out again.
   If the server now offers a different release from the one approved, or is
   no longer ready, it stops without changing anything.
   On a server that boots with BIOS GRUB (`grub-pc`), it also makes sure
   GRUB knows which disk to install the boot loader on. If the disk on record
   is gone, as on a cloud image built elsewhere, nobody would answer the new
   release's question about it, and `grub-pc` would be left unconfigured part
   way through. The helper sets the disk `/boot` (or `/`) is on. If it cannot
   tell, for example with RAID across disks, it stops and asks for
   `sudo dpkg-reconfigure grub-pc` first.
   A disk on record by a name built from a SCSI vendor identifier
   (`/dev/disk/by-id/scsi-0…`, `scsi-1…`, `scsi-S…`, as on Nutanix and some
   VMware disks) can be there when the check runs and gone by the time the new
   `grub-pc` is configured, because the upgrade installs the new release's
   udev rules part way through. Before the upgrade the helper swaps such a
   name for another of the same disk (`wwn-…`, `ata-…`, `nvme-…`,
   `virtio-…`, `scsi-3…`), or for the kernel's name (`/dev/sda`), which
   cannot change before the reboot.
   Every ordinary update and every repair after an interrupted run does the
   same before apt runs, because `grub-pc` asks again whenever a new version
   of it is configured. Without that, the next update after a release upgrade
   stops with "… does not exist, so cannot grub-install to it!" and leaves
   `grub-pc` unconfigured. There, a disk Argus cannot tell does not stop the
   update; it is said in the run's log.
2. **Bring the current release up to date.** Ubuntu and Debian only.
   `do-release-upgrade` refuses to start while the release it leaves has
   updates waiting ("Please install all available updates for your release
   before upgrading."), and it counts more than the console's list does:
   phased updates, and packages apt keeps back without a full upgrade. So the
   helper first runs `apt-get full-upgrade` with
   `APT::Get::Always-Include-Phased-Updates=true`, keeping changed
   configuration files. It simulates it first, and if apt would remove any
   package it stops without changing anything: that is for a person to
   decide. Held packages stay held. Anything still waiting afterwards is
   named in the run's log, with why: held, from a third-party source such as
   apt.postgresql.org, or kept back.
3. **Snapshot.** It records which programs the agent uses on the server are
   present, and the package each came from: `sshd` and its `sftp-server`,
   and the PostgreSQL, MySQL/MariaDB and MongoDB clients.
4. **Upgrade.**
   - Ubuntu: `do-release-upgrade -f DistUpgradeViewNonInteractive`, with
     `RemoveObsoletes=no` in `/etc/update-manager/release-upgrades.d/argus.cfg`
     for the run, so nothing the server had is removed because the new release
     no longer ships it. Third-party apt sources are turned off by the upgrader,
     except apt.postgresql.org: when the server has it on, `argus.cfg` also
     names it under `[ThirdPartyMirrors]` and adds `pgdg` to `[Sources]
     Pockets`, so the upgrader moves `noble-pgdg` to `resolute-pgdg` itself
     and turns it off only if apt.postgresql.org does not serve that suite.
     Database vendors' sources whose suite is the release's codename alone
     (repo.mysql.com, MariaDB's, packages.redis.io, repo.percona.com,
     TimescaleDB's packagecloud) are named under `[ThirdPartyMirrors]` too, so
     they move to the new codename when the vendor serves it. MongoDB's suite
     (`noble/mongodb-org/8.0`) cannot be moved that way, so it is turned off.
     The check says ahead what happens to each one, and whether the vendor
     serves the new release; none of it stops the upgrade, and what is
     installed from a source that is turned off keeps running.
   - Debian: the Debian entries in `/etc/apt/sources.list`,
     `sources.list.d/*.list` and `*.sources` are pointed at the new codename
     (a copy of each file is kept under the agent's state directory); other
     entries naming the old codename are turned off and listed. If the new
     lists cannot be downloaded, the old sources are put back and nothing is
     upgraded. Then `apt-get upgrade --without-new-pkgs` and
     `apt-get full-upgrade`. No autoremove.
   - leapp: `leapp preupgrade`; any inhibitor stops the run, quoted with
     leapp's hint, and nothing is changed. Then `leapp upgrade`.

   Changed configuration files are kept (`--force-confold`, and
   `UCF_FORCE_CONFFOLD=1` for files ucf manages such as `sshd_config`), so the
   SSH settings that send logins through Argus survive.
5. **Reboot.** Always. With leapp the upgrade itself happens in this reboot.
6. **Confirm.** The agent that starts on the new boot reads `/etc/os-release`.
   The run is done only if the server is on the release that was approved;
   otherwise it fails and names the log to read
   (`/var/log/dist-upgrade/main.log`, `/var/log/apt/term.log` or
   `/var/log/leapp/leapp-upgrade.log`). It then finishes anything the package
   manager left, installs again any program from step 3 that the upgrade took
   away (from the same package, or the new release's equivalent such as
   `postgresql-client`), removes Argus's upgrade setting, and looks for the new
   release's updates. The run's message says what was put back, what is still
   missing, and which third-party sources to turn back on.

While it runs, the run's card on the **Updates** tab shows the step it is
on, the newest line the upgrader wrote, and its output as it comes. The agent
follows the upgrader's own logs for this (`/var/log/dist-upgrade/main.log` and
`apt-term.log`, or leapp's logs), since `do-release-upgrade` and leapp print
little themselves. Expect long stretches on one package; nothing is stuck
while the newest line still changes.

When `do-release-upgrade` stops, the run's message quotes the upgrader's own
ERROR lines from `/var/log/dist-upgrade/main.log`, not its download messages.
If the upgrader put the server back the way it was ("Restoring original
system state", or it could not work out the upgrade at all, with the release
unchanged), the run says nothing was changed and leaves the server alone.

If `do-release-upgrade` still says the release is not up to date, the run
says nothing was changed by the upgrade and names each package still
waiting and why, with what to run: `sudo apt-mark unhold <package>` for a
held one, `sudo apt install --only-upgrade <package>` for one from a
third-party source (or remove it, or turn that source off until the upgrade
is done), and then `sudo apt -o APT::Get::Always-Include-Phased-Updates=true
full-upgrade` until `apt list --upgradable` lists nothing. If Argus installed
updates for the current release before that, the run says so: the server
changed, and is still on its release.

A common reason on database servers: packages from a third-party source, such
as PostgreSQL extensions from apt.postgresql.org, have no version for the new
release while the upgrader runs with that source turned off. The upgrader
then wants to remove one of them, refuses because its deny list protects
`postgresql-*` packages, and stops. The run names the package and the others
no source offers. Remove the ones you do not use, or make sure the source has
packages for the new release, then try again.

Because Argus keeps apt.postgresql.org on for the run, the check before it
asks apt.postgresql.org whether it serves the new release and which of the
PostgreSQL packages installed from it it has there. The ones it lacks are a
blocker on the card, and go into the list below, where those nothing uses
(an extension for a PostgreSQL version with no cluster, or one no database
has) can be removed. The run also handles a `libpq5` that no source offers
and that ranks above every sourced one (Percona's `2:15.8-1.jammy`, say):
newer psql fails against it with `undefined symbol: PQsendPipelineSync`, and
the run puts the sourced one back first (`apt-get install --allow-downgrades`),
after a simulation that must remove nothing. Argus's own packages
(`argus-agent`, `argus-control`) come from no apt source on purpose and are not
listed.

To catch this before an upgrade starts, the **New release available** card
lists the installed packages that no apt source offers. The agent works out
which of them nothing uses: no database on the server has their extension,
no `shared_preload_libraries` (or session or local preload) setting loads
their library, and no package that stays needs them. It does not offer a
package that installs programs or services it cannot judge, or any extension
of a PostgreSQL cluster it could not ask. **Remove the N unused packages…**
simulates the removal on the server and shows every package before you
confirm. It keeps configuration, and removes no data. The rest are listed
with the reason each one stays.

Ubuntu's upgrader also stops, before changing anything, on a server with
RabbitMQ that is not ready for the new release: from 22.04 always, and to
26.04 unless RabbitMQ is 3.13 with its feature flags enabled (26.04's 4.0
cannot read older data; see [Ubuntu's guide](https://discourse.ubuntu.com/t/77271)).
The agent checks this before the run and lists it as a blocker with the
steps.

From 22.04 the refusal does not depend on RabbitMQ's version or where it
came from ([LP #2074309](https://bugs.launchpad.net/bugs/2074309)): any
installed `rabbitmq-server` stops the upgrade. To keep RabbitMQ, enable its
feature flags, back it up, and remove the package (remove, not purge: its
data in `/var/lib/rabbitmq` and its configuration stay) for the upgrade,
then install it again on 24.04. Jammy's own 3.9 is first stepped through
Canonical's 3.10 and 3.11 PPAs, as the guide describes, and comes back as
24.04's 3.12. A newer RabbitMQ, such as a 3.12 from RabbitMQ's own apt
repository, skips those PPAs: its Erlang is removed with it, and both come
back from that repository once its sources are pointed at noble, in the same
series or the next one. The blocker names the source apt has it from. On 24.04, **Prepare RabbitMQ…** takes them for you after the server's
name is typed: it refuses a node in a cluster (do those one node at a time,
by hand), keeps the broker's definitions in `/var/lib/argus/packages/`,
installs RabbitMQ 3.13 from `ppa:canonical-server/rabbitmq-3.13-noble` (the
broker restarts), runs `rabbitmqctl enable_feature_flag all`, and checks the
upgrader would now let the server by. Feature flags cannot be turned off
again, so take a snapshot first. If nothing uses RabbitMQ, removing it
(`sudo apt remove rabbitmq-server`) clears the blocker too.

While the upgrader runs, it holds apt's lock. A check for updates then says
an operating system upgrade is running, rather than failing. If the agent's
helper stops while the upgrader itself goes on, the run stays open until the
upgrader ends. Ubuntu writes the new release into `/etc/os-release` early,
so do not judge by that file alone.

Any other apt holding the lock is waited for up to two minutes, and the check
then names it: its command line, how long it has run and what started it.
A holder that has hung is stopped instead, so one stuck run cannot block every
check after it. An `apt-get update` (which only refreshes the package lists)
counts as hung after an hour; anything else (an install, unattended-upgrades)
after six hours, and only when neither apt nor dpkg has logged anything for an
hour. The agent sends it SIGTERM, then SIGKILL, with the download methods it
started; after a stopped install it runs `dpkg --configure -a` and
`apt-get -f install`, then looks again. Lock files are never deleted. The
Updates tab says what was stopped, and the audit log records it as
`packages.apt_stopped`. The operating system upgrader is never stopped.

When the server's country mirror (`id.archive.ubuntu.com`,
`ftp.de.debian.org`) stops answering and nothing else of the system's
archive fails, apt is retried first; if it still fails, the check asks the
main archive (`archive.ubuntu.com`, `deb.debian.org`) whether it answers. If
it does, the Updates tab offers **Use archive.ubuntu.com…**: an
`apt_sources_fix` run points every entry naming the mirror at the main
archive, keeps the files as they were in `/var/backups/argus-apt-sources`,
runs apt update, and puts the files back if apt still cannot read it.
Nothing changes until someone presses it.

A mirror can also answer apt update and then refuse a package the upgrade
needs (`403 Forbidden` for one `.deb`, seen on `id.archive.ubuntu.com`):
do-release-upgrade then gives up before changing anything and blames the
Internet connection. When every file that could not be fetched came from the
country mirror and the main archive has the same file, the run says so
instead ("the mirror answered 403 Forbidden for libgpgmepp7_….deb; nothing
was changed"), Argus keeps the refusal for seven days, and the release card
offers the same **Use archive.ubuntu.com…** switch, which needs approval like
any other run. Before the next release upgrade changes anything, the mirror
is asked for that file again; if it still refuses, the run stops there
rather than installing the current release's updates first.

If the upgrade tool fails part way, the server is **not** rebooted. The
helper runs `dpkg --configure -a` and `apt-get -f install` to finish what can
be finished (giving `grub-pc` the boot disk first), then reads the server
again, and the run's message says what that achieved rather than what the
tool said when it stopped. If every package is configured, `/etc/os-release`
names the new release, apt's sources name its archive, and a simulated
`apt-get full-upgrade` has nothing left, the release is finished: the run
says so, waits 30 seconds, and reboots into it as after a clean upgrade.
Otherwise the run fails and says what is left. The message says "do not
reboot" only while dpkg still has something half installed or half
configured, which is when a reboot can leave a server that does not start.
When the repair left nothing half done but the release is incomplete, it
says a reboot is safe and to run `sudo apt full-upgrade` to finish first.

The run's message names the package dpkg failed on (read from
`/var/log/dist-upgrade/apt-term.log`, or apt's output on Debian) and what is
still half configured after the repair.

While `dpkg --audit` lists anything, every check reports it (`unfinished`),
and Argus will not reboot the server, whoever asks: the **Updates** tab shows
"Do not reboot this server yet" with the steps in place of the reboot button,
the control plane refuses a reboot run, and the agent refuses one too (and
skips the reboot after an update run). A release upgrade is blocked until the
packages are finished. A kernel left without its initramfs, or a boot loader
nobody installed, can leave a server that does not start again.

If the server was rebooted anyway and does not come back, open the cloud
provider's serial or web console. If it reaches a shell, run the steps above.
If it stops at GRUB or shows nothing, boot the provider's rescue system,
mount the server's disk, bind-mount `/dev`, `/proc` and `/sys`, `chroot` into
it and run the same steps there (with `grub-install` on the boot disk if
grub-pc is what failed).

If apt later refuses sources because their mirror "no longer has a Release
file", the **Updates** tab says which case it is. Either the sources still name
the old release after an upgrade (point them at the new codename), or the
mirror stopped serving the server's own release (switch to `archive.ubuntu.com`
or `deb.debian.org`).

A run cut off part way (power, a person stopping the unit) is marked
interrupted, says the server may be between releases, and the package
manager is repaired as for any interrupted update. That holds even when the
server already reports the new release: `/etc/os-release` changes early in an
upgrade, so after a reboot Argus calls the upgrade done only if the upgrader
itself had finished. The next check lists what is still waiting for the new
release; install those updates before anything else.

On a server whose `/tmp` is mounted `noexec`, as the CIS benchmarks ask,
`do-release-upgrade` cannot run its upgrader from there; Argus runs it from a
directory under `/var/lib/argus` instead. A run that goes quiet for
eight hours is marked interrupted by the control plane; a late report from
the agent still lands as the real outcome.

### Why the agent survives it

`argus-agent` is one static binary from a package no distribution ships.
`do-release-upgrade` never removes such a package and leapp leaves it in
place, and its unit asks only for systemd. Its own configuration and state
(`/etc/argus`, `/var/lib/argus`) are not package-managed files the upgrade
touches. The PostgreSQL server packages are on Ubuntu's never-remove list, so
a cluster on the server keeps running on its old major version; moving the
cluster to the new version (`pg_upgradecluster`) is a separate, deliberate step.

Take a backup or snapshot of the server first. A release upgrade cannot be
stopped or undone from the console.

## PostgreSQL after updates and release upgrades

On Debian and Ubuntu servers with PostgreSQL's own packages
(postgresql-common, usually from apt.postgresql.org), the **Updates** tab has a
**PostgreSQL** card when there is something to say:

- **A newer psql than the server.** The `postgresql-client` package follows the
  newest major version, so after an update `psql` may print
  `psql (19.0, server 17.12)`. That is harmless: a newer client talks to an
  older server. The card says so and names the server's own psql
  (`/usr/lib/postgresql/17/bin/psql`).
- **A newer major version available.** When one cluster runs and apt offers a
  newer `postgresql-N`, the card offers **Upgrade to PostgreSQL N**. After you
  type the server's name, a run takes postgresql-common's documented steps:
  `pg_dumpall` to `/var/backups/postgresql`, install the new server and the new
  version of each extension package, drop the empty cluster the package made
  (only if it is empty), `pg_upgradecluster -v N -m dump|upgrade` (pg_upgrade's
  copy for clusters over 5 GB), check the new cluster answers on the old port,
  and `vacuumdb --all --analyze-in-stages`. The old cluster is kept, stopped, on
  another port. The card says what stands in the way first: an extension a
  database uses with no build for N, too little disk, replication, a non-empty
  cluster of N with the same name, or argus-control on the server.

  Extensions are judged by what the databases use, not by what is installed.
  The check asks every database for its extensions and the cluster for its
  preloaded libraries, and finds the package each came from
  (`postgresql-17-tds-fdw`, `timescaledb-2-postgresql-17`); the run installs
  the same package for N. If apt has no build for N of one a database uses,
  the card names the database. If an older version than the newest has
  everything, the offer is that version, and the card says why. An extension
  package no database uses does not stop the offer: it stays with the old
  version, and the card lists all of them on one line with **Remove these N…**,
  which is the Software tab's removal (simulated first, server name typed). One
  that installs a program Argus cannot see the use of (`pg_autoctl` from
  `postgresql-17-auto-failover`) does stop it, until it is removed. If Argus
  cannot ask the cluster what it uses, that is one blocker giving the reason
  and every package without a build for N, since none can be shown unused.
  The collation-mismatch warning a release upgrade leaves on every connection
  is not mistaken for an answer. One installed by hand needs building for N first. Once the new
  packages are in, the run checks every extension and library is there for N
  before it touches the cluster; otherwise it stops, with the old cluster
  running as before.

  `pg_upgradecluster` (postgresql-common 269 and later) has a package check
  of its own: every installed package matching `postgresql*-17*` (not
  `-dbgsym`, `-doc` or `postgresql-contrib-17`) must be there for N too, or it
  stops with "postgresql-server-dev-17 is installed, but
  postgresql-server-dev-19 is missing". Argus applies the same rule. The run
  installs the N build of every such package apt has: the headers
  (`postgresql-server-dev-N`), the procedural languages
  (`postgresql-plperl-N`), and the rest. One apt has no build for N either
  comes from something a database uses, which stops the offer and names the
  database, or not: the headers, an unused language or extension package.
  Those stay installed for the old version, the card says so, and the run
  passes `--force-packages`, only once the narrower check above has found
  every extension and library the databases use there for N, and only for
  the packages the card named. Anything else still missing stops the run
  before the cluster is touched. If `pg_upgradecluster` still stops at its
  package check, which changes nothing, the run installs the packages it
  names that apt has and tries once more.
- **Indexes to rebuild after a release upgrade.** A new release brings a new
  glibc (Ubuntu 24.04 to 26.04: 2.39 to 2.43), which can sort text
  differently, so indexes on text may be out of order and PostgreSQL warns of
  a "collation version mismatch" on every connection. The card lists the
  databases (PostgreSQL 15 and later record the version) and offers
  **Rebuild indexes**: `reindexdb --all --concurrently`, which keeps tables
  usable, and only once that worked `ALTER DATABASE … REFRESH COLLATION
  VERSION` for each, which ends the warning. The release check says ahead
  that this will be needed.
- **The old cluster left behind.** Once your applications work on the new
  version, **Remove PostgreSQL 17 main** runs `pg_dropcluster` and removes that
  version's server packages, unless apt would remove anything else with them.
  Until then, going back is stopping the new cluster, swapping the two `port`
  settings, and starting the old one.
- **apt's sources after a release upgrade.** Files apt ignores in
  `sources.list.d` (`pgdg.list.migrate`, `*.distUpgrade`) are moved aside, but
  only where the real `.sources` or `.list` they copy is there; and an
  apt.postgresql.org entry left `Enabled: no` or on the old suite
  (`noble-pgdg` on resolute) is pointed at `<codename>-pgdg`. If
  apt.postgresql.org does not serve that suite yet, the file is put back.
  Copies of everything changed are kept in `/var/backups/argus-apt-sources`.

Each is a run of its own, asked for from the card and audited like any update
run; a rule that asks for a second admin applies to them too.

## The argus-control server, by hand

Argus will not upgrade the operating system of a server with `argus-control`
installed: the console would go down part way through and nobody could
follow the run. Upgrade it in a maintenance window:

1. **Back up, and prove it.** `sudo systemctl start argus-backup.service`, then
   `argus-control backup verify` against a scratch database (see
   [Backups](install.md#4-backups)). Copy the backup off the host. Snapshot the
   machine if you can.
2. **Note the PostgreSQL version** the database runs on
   (`sudo -u postgres psql -c 'select version()'`) if it is on this host, and
   the client version (`pg_dump --version`).
3. **Stop the control plane** so nothing writes during the upgrade:
   `sudo systemctl stop argus-control argus-backup.timer`. No session opens
   while it is stopped; agents report again once it is back.
4. **Upgrade** the way the distribution documents it, from a console that
   does not depend on Argus (the cloud provider's serial console, or a direct
   SSH login you have tested): `sudo do-release-upgrade` on Ubuntu, the Debian
   release notes' procedure, or `leapp preupgrade` / `leapp upgrade` on RHEL
   and its rebuilds. Keep the existing version of changed configuration files
   when asked.
5. **Reboot**, then check: `systemctl status argus-control` is active,
   `curl -sk https://localhost:8080/console-config.js` answers, and the console
   signs in and lists the fleet with agents reporting.
6. **PostgreSQL.** If the database is on this host, its old cluster keeps
   running on its old version. Upgrade it when convenient with
   `pg_upgradecluster` (Debian, Ubuntu) or `pg_upgrade`, after another backup.
   Backups need a `pg_dump` of the database's major version or newer: install
   the new client (`postgresql-client`) and run `argus-backup.service` once to
   confirm.
7. **Start the timer again**: `sudo systemctl start argus-backup.timer`.

If the control plane's server also runs an agent, the agent is covered by the
same steps: check `systemctl status argus-agent` after the reboot.
