# What uses disk space

The Disks tab's second view, "What uses space": each filesystem's largest
folders, a level at a time, what grew since about a week ago, its largest
files with what to do about each, and space deleted-but-open files hold.
Agent: `internal/agent/space*.go`. Control plane: `internal/control/disk_space.go`
(types, store, history) and `disk_space_routes.go` (heartbeat part, routes,
audit). Migration 132. Console: `web/src/components/server/DiskSpace.tsx`,
switched to from `DisksTab.tsx`; arithmetic in `web/src/lib/spaceApi.ts`
(unit-tested), queries in `spaceQueries.ts`; `e2e/disk-space.spec.ts`. Live
only: nothing here has a fixture. Linux only for now.

## The walk

- `argus-agent space-scan` as root through `systemd-run --pipe --wait`, at
  idle I/O and CPU priority (the sandbox hides /home and other users' files).
  Once a day while the control plane sends `space.scan`, and at once for a
  `scan_id` (Scan now / Scan again, audited as `disks.space_scan_requested`).
  After a log cleanup or a disk grow ends, `ScanSoon` walks again.
- Counts like `du -x`: allocated blocks (sparse files by what they hold), a
  hard-linked file once (inode set capped at 1M), no symlinks followed, never
  into another device or any mount point from /proc/self/mountinfo (bind
  mounts included). Reads names, sizes, dates; never opens a file.
- Bounded for the heartbeat (1 MB body shared with everything else): a
  folder is listed when it holds at least 1/500 of the filesystem (and 1 MiB),
  at most 25 under one parent, 600 per filesystem, 1500 in all; 50 largest
  files per filesystem; 8 filesystems. The console tells the rest of a folder
  as one remainder line (bytes and items minus the listed children).
- `kind` comes from the path only (`spaceKind`): log, container, database,
  swap (from /proc/swaps), packages, dump, archive, argus, trash. The console
  turns it into advice; database, swap, containers and Argus are "kept".

## History and growth

- `disk_space` (one row per agent hostname, lowercased): report, state,
  scan_id. `disk_space_history`: one row per (hostname, mount, UTC day) with
  used and each listed folder's bytes, 35 days kept, partial walks skipped.
- The view's `before[mount]` is the latest history row at least 7 days
  before the report, or else the oldest at least a day before. Measured from
  the report's own date, not now. A folder missing from `before` shows "new"
  (new to the list, not necessarily new on disk).

## Deleted but open

Not walked again: the view reads the Logs tab's last scan (`report.open`,
which sees every process's fds) and shows the ones on this filesystem, with
"Free it in Logs". Deleting more files never frees that space.

## Deleting files

- Console: tick largest files of a deletable kind (none, dump, archive,
  packages, trash; `deletable()` in spaceApi.ts), "Delete selected…", a review
  with the server's short name typed (`confirmName`). `DiskSpaceDelete.tsx`.
- Control (`disk_space_run.go`, migration 133 `disk_space_runs`): planned
  only from the report's own `largest` for that mount (`planSpaceDelete`),
  at most 50, sent with the size and mtime the walk saw. Waits for a second
  admin where the server's **log cleanup** rule has `needsApproval` (both
  remove files for good). One pending per server; sent once (`sent_at`),
  cannot be taken back after; audited `disks.space_delete_*`, the end once,
  naming every file removed and left. Quiet for an hour after sending:
  interrupted.
- Agent (`space_delete.go`, `space_linux.go`): `argus-agent space-delete`
  as root via systemd-run. Leaves a file alone, saying why, when it changed
  (blocks*512 or mtime), is not a regular file, is reached through a
  symlinked folder, has other hard links, is open in a process (/proc/*/fd),
  or is a log, database, swap, container, Argus or system file. A run cut
  short by an agent restart is reported interrupted. Walks again after.
- stat fields are narrower on 32-bit Linux: convert `Blocks`, `Mtim`, `Ino`.
