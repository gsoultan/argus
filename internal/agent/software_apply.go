package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Installing and removing software: the run.

A run is a package run (packages_apply.go) with mode install or remove, so it
travels the same way an update does: on the heartbeat, in a unit of its own,
its state in a file the agent follows, settled by the agent when its helper
vanishes. What differs is the work:

 1. Simulate again, exactly as the preview did, and compare the hash with
    the one the console sent. A person said yes to that list of changes;
    if the server would now do something else (a newer version arrived, a
    dependency went, someone installed something by hand), stop before
    anything changes.
 2. Run the package manager on the simulation's own targets: the packages
    asked for, and for a removal the ones only they needed.
 3. For an install, start the services the new packages ship, or keep
    them stopped, as asked, the same way on every distribution: Debian
    starts services as it installs them, so "keep stopped" sets a
    policy-rc.d for the run; RHEL and SUSE never start them, so "start"
    enables them.
 4. Say exactly what changed, from the package database before and after.
 5. For a removal, stop what still runs a program the removal deleted. A
    package's own scripts stop the services it ships, but not one someone
    made for it by hand (`cloudflared service install` writes its own unit),
    so that service kept running the deleted program and What runs here,
    rightly, still listed it. The preview said it would stop; now it does.
*/

// policyRCD is Debian's hook for "may a package start its service now".
// Tests move it.
var policyRCD = "/usr/sbin/policy-rc.d"

func (a *PackageApplier) applySoftware(ctx context.Context) PackageRunStatus {
	m := asSW(detectManager(a.Look))
	if m == nil {
		return a.fail(errNoManager.Error())
	}
	action := a.Plan.Mode
	if action == PackagesInstall {
		a.update(func(s *PackageRunStatus) {
			s.Step, s.Message = "refresh", "refreshing the package lists"
		})
		refreshIfOld(ctx, a.Run, m)
	}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "simulate", "checking the server still answers what was approved"
	})
	if pm, ok := m.(pkgManager); ok {
		a.answerGrubForApt(ctx, pm)
	}
	pv, targets, err := previewChange(ctx, a.Run, m, action, a.Plan.Items, a.Plan.Purge, a.Plan.DeleteData)
	if err != nil {
		return a.fail(err.Error())
	}
	if pv.Hash != a.Plan.Expect {
		return a.fail("the server has changed since this was previewed: installing or removing it now " +
			"would not do what was approved. Nothing was changed; preview it again.")
	}
	if pv.Blocked != "" {
		return a.fail(pv.Blocked)
	}

	before := map[string]string{}
	for _, c := range pv.Changes {
		before[c.Name] = c.From
	}
	verb := "installing"
	if action == PackagesRemove {
		verb = "removing"
	}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Planned = action, len(pv.Changes)
		s.Message = fmt.Sprintf("%s %s", verb, strings.Join(itemNames(a.Plan.Items), ", "))
	})

	// What the removal deletes, read before it does: afterwards the package
	// database no longer knows.
	var files map[string]bool
	if action == PackagesRemove {
		files = ownedFiles(ctx, a.Run, m, targets)
		a.stopFirst(ctx, m, targets)
	}

	var env []string
	restore := func() {}
	if action == PackagesInstall && !a.Plan.StartServices {
		if _, ok := m.(aptManager); ok {
			restore = a.holdServices()
		}
	}
	err = m.apply(ctx, a.Run, a.lw, action, targets, pv.Purge, env)
	restore()
	a.lw.Flush()
	changed := a.softwareChanges(ctx, m, pv.Changes, before)
	a.update(func(s *PackageRunStatus) { s.Upgraded = changed })
	// Even when the package manager failed part way (a maintainer script
	// that errs while purging), the programs it did delete are gone.
	var stopped []string
	if action == PackagesRemove {
		stopped = a.stopLeftovers(ctx, files)
	}
	if err != nil {
		a.writeReport(ctx, m)
		msg := err.Error()
		if len(stopped) > 0 {
			msg += "; stopped " + strings.Join(stopped, ", ") + ", which still ran a removed program"
		}
		return a.fail(msg)
	}

	var started []string
	if action == PackagesInstall {
		var added []string
		for _, c := range changed {
			if c.From == "" {
				added = append(added, c.Name)
			}
		}
		units := m.unitsOf(ctx, a.Run, added)
		if a.Plan.StartServices && len(units) > 0 {
			a.update(func(s *PackageRunStatus) {
				s.Step, s.Message = "services", "starting "+strings.Join(units, ", ")
			})
			for _, u := range units {
				if protectedService(u) {
					continue
				}
				code, err := a.Run(ctx, a.lw, nil, "systemctl", "enable", "--now", u)
				if err != nil || code != 0 {
					fmt.Fprintf(a.lw, "argus: could not start %s\n", u)
					continue
				}
				started = append(started, u)
			}
		} else if len(units) > 0 {
			fmt.Fprintf(a.lw, "argus: left stopped, as asked: %s\n", strings.Join(units, ", "))
			if _, ok := m.(aptManager); ok {
				// Debian enabled them as it installed them; asked to keep
				// them stopped, keep them from starting at boot too.
				for _, u := range units {
					_, _ = a.Run(ctx, a.lw, nil, "systemctl", "disable", "--now", u)
				}
			}
		}
	}
	var deleted, keptData []string
	if action == PackagesRemove && pv.DeleteData && len(pv.DataDirs) > 0 {
		a.update(func(s *PackageRunStatus) {
			s.Step, s.Message = "data", "deleting the data it kept"
		})
		deleted, keptData = deleteDataDirs(ctx, a.Run, m, pv.DataDirs, a.lw)
		a.lw.Flush()
	}
	a.writeReport(ctx, m)
	msg := fmt.Sprintf("%s %d package%s", map[string]string{PackagesInstall: "installed or changed",
		PackagesRemove: "removed"}[action], len(changed), plural(len(changed)))
	if len(started) > 0 {
		msg += ", started " + strings.Join(started, ", ")
	}
	if len(stopped) > 0 {
		msg += ", stopped " + strings.Join(stopped, ", ")
	}
	if len(deleted) > 0 {
		msg += ", deleted its data in " + strings.Join(deleted, ", ")
	}
	if len(keptData) > 0 {
		msg += "; kept " + strings.Join(keptData, ", ") + " (see the log)"
	}
	if action == PackagesRemove && !pv.DeleteData && len(pv.DataDirs) > 0 {
		dirs := make([]string, 0, len(pv.DataDirs))
		for _, d := range pv.DataDirs {
			dirs = append(dirs, d.Path)
		}
		msg += "; its data stays in " + strings.Join(dirs, ", ")
	}
	return a.finish(RunDone, msg, func(s *PackageRunStatus) { s.Started = started })
}

// softwareStopWait bounds stopping one service before a removal.
const softwareStopWait = 2 * time.Minute

// stopFirst stops the services the packages ship before they are removed,
// so a database shuts down cleanly on its own terms rather than inside a
// maintainer script, and a service that will not stop says so in the log
// before anything is taken away. The package's own scripts stop it again;
// a stop that fails here is said, not fatal.
func (a *PackageApplier) stopFirst(ctx context.Context, m swManager, targets []string) {
	units := m.unitsOf(ctx, a.Run, targets)
	if len(units) == 0 {
		return
	}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "services", "stopping "+strings.Join(units, ", ")
	})
	for _, u := range units {
		if protectedService(u) {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, softwareStopWait)
		code, err := a.Run(sctx, a.lw, nil, "systemctl", "stop", u)
		cancel()
		if err != nil || code != 0 {
			fmt.Fprintf(a.lw, "argus: could not stop %s before removing it; the package's own scripts try again\n", u)
			continue
		}
		fmt.Fprintf(a.lw, "argus: stopped %s before removing it\n", u)
	}
}

// holdServices keeps Debian from starting services while packages are
// installed, by a policy-rc.d that says no, and returns how to undo it. A
// policy-rc.d someone already has is theirs: it is left alone and decides.
func (a *PackageApplier) holdServices() func() {
	if _, err := os.Lstat(policyRCD); err == nil {
		fmt.Fprintf(a.lw, "argus: %s already exists; it decides whether services start\n", policyRCD)
		return func() {}
	}
	if err := os.WriteFile(policyRCD, []byte("#!/bin/sh\n# Argus: keep services stopped while installing.\nexit 101\n"), 0o755); err != nil {
		fmt.Fprintf(a.lw, "argus: cannot keep services stopped: %v\n", err)
		return func() {}
	}
	return func() { _ = os.Remove(policyRCD) }
}

// softwareChanges is what the package database says changed, for the
// packages the simulation named.
func (a *PackageApplier) softwareChanges(ctx context.Context, m swManager, planned []tunnel.SoftwareChange,
	before map[string]string) []PackageChange {
	after := map[string]string{}
	if pkgs, err := m.installedList(ctx, a.Run); err == nil {
		for _, p := range pkgs {
			after[p.Name] = p.Version
			after[p.Name+":"+p.Arch] = p.Version
		}
	}
	var out []PackageChange
	for _, c := range planned {
		now := after[c.Name]
		if now == before[c.Name] {
			continue
		}
		out = append(out, PackageChange{Name: c.Name, From: before[c.Name], To: now})
	}
	return out
}

// leftoverProc is a process still running a program a removal deleted.
type leftoverProc struct {
	PID  int
	Path string
	// Unit is the systemd service it runs under, "" for none.
	Unit string
}

// runningFrom lists the processes whose program is one of files and is no
// longer on disk. Linux reads /proc (software_linux.go); elsewhere nothing.
var runningFrom = func(files map[string]bool) []leftoverProc { return nil }

// ownedFiles is every file the packages own, as the package database
// lists them, keyed by path. Best-effort: a package it cannot list adds
// nothing, and then nothing of it is stopped.
func ownedFiles(ctx context.Context, run cmdRunner, m swManager, names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	var b []byte
	switch m.(type) {
	case aptManager:
		b, _, _ = output(ctx, run, nil, "dpkg", append([]string{"-L", "--"}, names...)...)
	case dnfManager, zypperManager:
		b, _, _ = output(ctx, run, nil, "rpm", append([]string{"-ql", "--"}, names...)...)
	default:
		return nil
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if p := strings.TrimSpace(line); strings.HasPrefix(p, "/") {
			out[p] = true
		}
	}
	return out
}

// stopLeftovers stops the services still running a program the removal
// deleted, and says in the log what else still runs one. It returns the
// services it stopped.
func (a *PackageApplier) stopLeftovers(ctx context.Context, files map[string]bool) []string {
	if len(files) == 0 {
		return nil
	}
	var stopped []string
	seen := map[string]bool{}
	for _, p := range runningFrom(files) {
		if p.Unit == "" {
			fmt.Fprintf(a.lw, "argus: %s (pid %d) still runs the removed %s; it stops when it exits or the server restarts\n",
				filepath.Base(p.Path), p.PID, p.Path)
			continue
		}
		if seen[p.Unit] {
			continue
		}
		seen[p.Unit] = true
		if protectedService(p.Unit) {
			fmt.Fprintf(a.lw, "argus: %s still runs the removed %s; it is left running, as Argus never stops it\n", p.Unit, p.Path)
			continue
		}
		code, err := a.Run(ctx, a.lw, nil, "systemctl", "disable", "--now", p.Unit)
		if err != nil || code != 0 {
			fmt.Fprintf(a.lw, "argus: %s still runs the removed %s and could not be stopped\n", p.Unit, p.Path)
			continue
		}
		fmt.Fprintf(a.lw, "argus: stopped %s, which still ran the removed %s\n", p.Unit, p.Path)
		stopped = append(stopped, p.Unit)
	}
	return stopped
}

func itemNames(items []tunnel.SoftwareItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Name)
	}
	return out
}
