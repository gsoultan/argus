package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

/* ── The helper: GRUB's boot disk, before a release upgrade ──────────────── */

// On a server that boots with BIOS GRUB (grub-pc), the new release's grub-pc
// asks which disk to install the boot loader on whenever the disk it has on
// record is missing or gone: a cloud image built on another machine, a disk
// renamed since. Nobody answers that during a non-interactive upgrade, so
// grub-pc is left unconfigured and the server is between releases with a boot
// loader nobody installed. The helper answers it before upgrading, with the
// disk the server boots from, or stops before changing anything.

var (
	// efiFirmwareDir exists on a server booted by UEFI, which grub-pc does
	// not install to.
	efiFirmwareDir = "/sys/firmware/efi"
	// deviceExists says whether a disk on record is still there. A var for
	// tests.
	deviceExists = func(p string) bool { _, err := os.Stat(p); return err == nil }
)

const grubDevicesQuestion = "grub-pc/install_devices"

// grubNeedsNoAnswer names why the question cannot come up, or "" when it
// can, on a system known to have dpkg.
func grubNeedsNoAnswer(ctx context.Context, run cmdRunner) string {
	if _, err := os.Stat(efiFirmwareDir); err == nil {
		return "the server boots with UEFI"
	}
	b, code, err := output(ctx, run, nil, "dpkg-query", "-W", "-f=${Status}", "grub-pc")
	if err != nil || code != 0 || !grubPresent(string(b)) {
		return "grub-pc is not installed"
	}
	return ""
}

// grubPresent reads grub-pc's dpkg status: installed, or left half way
// (half-configured, unpacked, waiting on triggers), which is just when it
// needs its answer to finish.
func grubPresent(status string) bool {
	f := strings.Fields(status)
	if len(f) != 3 {
		return false
	}
	switch f[2] {
	case "installed", "half-configured", "unpacked", "half-installed", "triggers-awaited", "triggers-pending":
		return true
	}
	return false
}

// parseGrubDevices reads grub-pc/install_devices from `debconf-show grub-pc`:
//
//   - grub-pc/install_devices: /dev/disk/by-id/ata-QEMU_HARDDISK_QM00001
func parseGrubDevices(b []byte) []string {
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "* ")
		v, ok := strings.CutPrefix(line, grubDevicesQuestion+":")
		if !ok {
			continue
		}
		var out []string
		for _, d := range strings.Split(v, ",") {
			if d = strings.TrimSpace(d); d != "" {
				out = append(out, d)
			}
		}
		return out
	}
	return nil
}

// bootDisk is the whole disk the server boots from: the one under /boot, or
// under / when /boot is not a mount of its own, followed down through
// partitions, LVM, md RAID, LUKS and the like. "" with a reason when it
// cannot be told, as for a RAID set spread over several disks.
//
// `lsblk -s` (inverse) lists the device and everything it is built on, and
// only that: an LVM volume over two partitions of the same disk, or a disk
// grown with a new partition added to the volume group, ends at that one
// disk. Plain `lsblk DEV` lists what is built on DEV instead, which once
// made /boot on sda2 read as spread over "sda, sda3".
func (a *PackageApplier) bootDisk(ctx context.Context) (string, string) { return bootDisk(ctx, a.Run) }

func bootDisk(ctx context.Context, run cmdRunner) (string, string) {
	var src string
	for _, mnt := range []string{"/boot", "/"} {
		b, code, err := output(ctx, run, nil, "findmnt", "-n", "-o", "SOURCE", mnt)
		if err == nil && code == 0 {
			if src = strings.TrimSpace(string(b)); src != "" {
				break
			}
		}
	}
	if !strings.HasPrefix(src, "/dev/") {
		return "", "findmnt did not name the device / is on"
	}
	b, code, err := output(ctx, run, nil, "lsblk", "-n", "-r", "-s", "-p", "-o", "NAME,TYPE", src)
	if err != nil || code != 0 {
		return "", "lsblk could not say what " + src + " is on"
	}
	disks := wholeDisks(b)
	switch len(disks) {
	case 0:
		return "", "lsblk found no whole disk under " + src
	case 1:
		return disks[0], ""
	}
	return "", src + " spans several disks (" + strings.Join(disks, ", ") + ")"
}

// wholeDisks reads `lsblk -n -r -s -p -o NAME,TYPE DEV`, one device per
// line, DEV first and then what it is built on, and keeps the whole disks:
//
//	/dev/mapper/ubuntu--vg-ubuntu--lv lvm
//	/dev/sda3 part
//	/dev/sda disk
func wholeDisks(b []byte) []string {
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "disk" && strings.HasPrefix(f[0], "/dev/") && !hasString(out, f[0]) {
			out = append(out, f[0])
		}
	}
	return out
}

// answerGrub makes sure grub-pc knows which disk to install to before an
// upgrade: what it has on record is kept when every entry is a whole disk
// still there, trimmed to those when some are gone or are partitions or
// LVM volumes, and set to the boot disk when none is left. An error means nothing was changed and the upgrade must not
// start.
func (a *PackageApplier) answerGrub(ctx context.Context) error {
	if _, err := a.Look("dpkg-query"); err != nil {
		return nil
	}
	return answerGrub(ctx, a.Run, filepath.Join(a.Plan.StateDir, packagesDir), a.lw)
}

// answerGrub is the same for any apt run, on a system known to have dpkg:
// the answer is kept in dir while debconf reads it. grub-pc asks again
// whenever a new grub-pc is configured, not only in a release upgrade, so
// an ordinary update or a repair after one needs the same answer.
func answerGrub(ctx context.Context, run cmdRunner, dir string, w io.Writer) error {
	if w == nil {
		w = io.Discard
	}
	if why := grubNeedsNoAnswer(ctx, run); why != "" {
		return nil
	}
	b, _, err := output(ctx, run, nil, "debconf-show", "grub-pc")
	if err != nil {
		return err
	}
	onRecord := parseGrubDevices(b)
	var have, dropped []string
	for _, d := range onRecord {
		switch {
		case !deviceExists(d):
			dropped = append(dropped, d+" (gone)")
		case !wholeDisk(ctx, run, d):
			// grub-install to a partition needs blocklists, and to an LVM
			// volume or md set it fails outright ("embedding is not
			// possible"), which leaves grub-pc half configured all the same.
			dropped = append(dropped, d+" (not a whole disk)")
		default:
			have = append(have, d)
		}
	}
	if len(have) > 0 && len(dropped) == 0 {
		fmt.Fprintf(w, "argus: GRUB installs to %s\n", strings.Join(have, ", "))
		return nil
	}
	if len(have) > 0 {
		if err := setGrubDevices(ctx, run, dir, have); err != nil {
			return err
		}
		fmt.Fprintf(w, "argus: GRUB installs to %s; dropped %s from its list\n", strings.Join(have, ", "),
			strings.Join(dropped, ", "))
		return nil
	}
	disk, why := bootDisk(ctx, run)
	if disk == "" {
		return fmt.Errorf("GRUB does not know which disk to install the boot loader on, and Argus could not tell "+
			"(%s), so nothing was changed. Run `sudo dpkg-reconfigure grub-pc` on the server (or `sudo "+
			"DEBIAN_FRONTEND=dialog dpkg --configure grub-pc` while it is half configured), tick the disk it boots "+
			"from, and ask again", why)
	}
	if err := setGrubDevices(ctx, run, dir, []string{disk}); err != nil {
		return err
	}
	fmt.Fprintf(w, "argus: GRUB had no whole disk on record that is still there; it installs to %s, the disk the "+
		"server boots from\n", disk)
	return nil
}

// wholeDisk says whether dev is a whole disk, as GRUB's BIOS boot loader
// must be installed to. Only a definite answer otherwise counts: when lsblk
// cannot say, the device is kept.
func wholeDisk(ctx context.Context, run cmdRunner, dev string) bool {
	b, code, err := output(ctx, run, nil, "lsblk", "-n", "-d", "-r", "-o", "TYPE", dev)
	if err != nil || code != 0 {
		return true
	}
	t := strings.TrimSpace(string(b))
	return t == "" || t == "disk"
}

// setGrubDevices answers grub-pc/install_devices with devs, through a file
// kept in dir while debconf reads it.
func setGrubDevices(ctx context.Context, run cmdRunner, dir string, devs []string) error {
	list := strings.Join(devs, ", ")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot write GRUB's answer; nothing was changed: %w", err)
	}
	sel := filepath.Join(dir, "grub-pc.debconf")
	if err := writeFileAtomic(sel, []byte("grub-pc "+grubDevicesQuestion+" multiselect "+list+"\n"), 0o600); err != nil {
		return fmt.Errorf("cannot write GRUB's answer; nothing was changed: %w", err)
	}
	defer os.Remove(sel)
	out, code, err := output(ctx, run, nil, "debconf-set-selections", sel)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("could not tell GRUB to install to %s (debconf-set-selections exit %d), so nothing was "+
			"changed: %s", list, code, tail(out, 300))
	}
	return nil
}

/* ── A name for GRUB's disk that lasts through the upgrade ───────────────── */

// A disk on record can be there when the upgrade starts and gone by the time
// the new grub-pc is configured: /dev/disk/by-id names are made by udev rules
// (systemd's, and sg3-utils-udev's for SCSI), and the upgrade installs the new
// release's rules part way through. The names built from a SCSI disk's
// vendor-specific identifier, scsi-0…, scsi-1… and scsi-S…, are the ones
// most exposed to that: on a Nutanix VM in December 2026, Argus's check
// before the upgrade to 26.04 kept scsi-1NUTANIX_NFS_… as still there, and
// grub-pc's new version found it gone, so dpkg failed on grub-pc and
// do-release-upgrade stopped part way. Before a release upgrade those names
// are swapped for one the disk carries that does not depend on such a rule
// (wwn-…, a bus's serial, scsi-3… from the disk's NAA identifier), or for
// the kernel's own name for it, which cannot change until the reboot, and
// grub-pc is configured well before that.

// byIDDir holds udev's names for disks by identifier. A var for tests.
var byIDDir = "/dev/disk/by-id"

// fragileByID says whether name, a link in byIDDir, is built from a SCSI
// vendor-specific identifier that a new release's udev rules may name
// differently.
func fragileByID(name string) bool {
	return strings.HasPrefix(name, "scsi-") && !strings.HasPrefix(name, "scsi-3")
}

// byIDRank orders the names a disk has, lowest first: the world-wide name,
// then a serial the bus gives, then the rest.
func byIDRank(name string) int {
	switch {
	case strings.HasPrefix(name, "wwn-"):
		return 0
	case strings.HasPrefix(name, "nvme-"), strings.HasPrefix(name, "ata-"), strings.HasPrefix(name, "virtio-"):
		return 1
	case strings.HasPrefix(name, "scsi-3"):
		return 2
	}
	return 3
}

// durableName is a name for dev, a link in byIDDir with a fragile name, that
// will still be there when grub-pc is configured: the best other link to the
// same disk, or its kernel name. dev itself, and false, when it is not a
// fragile link or what it names cannot be read.
func durableName(dev string) (string, bool) {
	if filepath.Dir(dev) != byIDDir || !fragileByID(filepath.Base(dev)) {
		return dev, false
	}
	target, err := filepath.EvalSymlinks(dev)
	if err != nil {
		return dev, false
	}
	entries, _ := os.ReadDir(byIDDir)
	best, bestRank := "", 0
	for _, e := range entries {
		n := e.Name()
		if fragileByID(n) || strings.Contains(n, "-part") {
			continue
		}
		p := filepath.Join(byIDDir, n)
		if t, err := filepath.EvalSymlinks(p); err != nil || t != target {
			continue
		}
		if r := byIDRank(n); best == "" || r < bestRank || (r == bestRank && n < filepath.Base(best)) {
			best, bestRank = p, r
		}
	}
	if best == "" {
		best = target
	}
	return best, true
}

// lastingGrub makes sure every disk grub-pc has on record has a name that
// lasts through a release upgrade, and says what it changed. Run after
// answerGrub, which has left only whole disks that are there. An error means
// nothing was changed.
func (a *PackageApplier) lastingGrub(ctx context.Context) error {
	if _, err := a.Look("dpkg-query"); err != nil {
		return nil
	}
	return lastingGrub(ctx, a.Run, filepath.Join(a.Plan.StateDir, packagesDir), a.lw)
}

func lastingGrub(ctx context.Context, run cmdRunner, dir string, w io.Writer) error {
	if w == nil {
		w = io.Discard
	}
	if why := grubNeedsNoAnswer(ctx, run); why != "" {
		return nil
	}
	b, _, err := output(ctx, run, nil, "debconf-show", "grub-pc")
	if err != nil {
		return err
	}
	var out, swapped []string
	for _, d := range parseGrubDevices(b) {
		n, changed := durableName(d)
		if changed {
			swapped = append(swapped, d+" → "+n)
		}
		if !hasString(out, n) {
			out = append(out, n)
		}
	}
	if len(swapped) == 0 {
		return nil
	}
	if err := setGrubDevices(ctx, run, dir, out); err != nil {
		return err
	}
	fmt.Fprintf(w, "argus: GRUB's disk on record has a name the new release's udev rules may change during the "+
		"upgrade; it now installs to the same disk by a name that lasts (%s)\n", strings.Join(swapped, ", "))
	return nil
}
