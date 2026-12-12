package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

/*
A stuck apt. apt refuses to run while another apt holds its lock, which is
right while that other run is working, and wrong forever once it has hung:
an `apt-get update` waiting on a mirror that never answers holds
/var/lib/apt/lists/lock until someone kills it, and every update check after
it fails with "Could not get lock ... held by process N". One server's
holder had been running for 31 days.

So when apt says its lock is held, Argus looks at the holder. A run that
only refreshes the package lists (apt-get update) and has run past
aptRefreshStaleAfter is hung: stopping it loses nothing, since the lists are
downloaded again. Anything else (an install, unattended-upgrades) is only
stopped past aptChangeStaleAfter and when neither apt nor dpkg has written to
its log for aptQuietFor, so a long upgrade that is still moving is never cut
off; dpkg then finishes what the stopped run left half done (repair). An
operating system upgrade is never stopped. The lock files themselves are
never deleted: the lock is free once its holder is gone, and deleting one
under a live apt is how a dpkg database gets corrupted.

A holder that is not stale is named in the check's error with how long it
has run and what started it, so the console says who to wait for.
*/

var (
	// aptRefreshStaleAfter is how long a run that only refreshes the lists
	// may hold apt's lock before it counts as hung. Argus's own check gives
	// up after packageCheckTimeout.
	aptRefreshStaleAfter = time.Hour
	// aptChangeStaleAfter and aptQuietFor are the same for a run that
	// installs or removes: it must be this old and its logs this quiet.
	aptChangeStaleAfter = 6 * time.Hour
	aptQuietFor         = time.Hour
	// aptStopWait is how long a stopped holder gets to exit, after SIGTERM
	// and again after SIGKILL.
	aptStopWait = 10 * time.Second
)

// aptLogs are where apt and dpkg write while a run makes progress.
var aptLogs = []string{"/var/log/dpkg.log", "/var/log/apt/term.log",
	"/var/log/unattended-upgrades/unattended-upgrades-dpkg.log"}

// aptHolder is the process apt named as holding its lock.
type aptHolder struct {
	pid    int
	name   string // as apt named it: the process's short name
	lock   string
	cmd    string
	parent string // the command line of the process that started it
	age    time.Duration
	gone   bool // it had exited by the time it was looked at
}

// procOps reads and signals processes; liveProcs is the real one.
type procOps struct {
	cmdline  func(pid int) string
	stat     func(pid int) (ppid int, age time.Duration, ok bool)
	children func(pid int) []int
	signal   func(pid int, sig syscall.Signal) error
	// quiet is how long since apt or dpkg last wrote to a log.
	quiet func() time.Duration
}

var liveProcs = procOps{
	cmdline: func(pid int) string { return procCmdline(strconv.Itoa(pid)) },
	stat:    procStat,
	children: func(pid int) []int {
		var out []int
		names, _ := os.ReadDir("/proc")
		for _, n := range names {
			c, err := strconv.Atoi(n.Name())
			if err != nil {
				continue
			}
			if ppid, _, ok := procStat(c); ok && ppid == pid {
				out = append(out, c)
			}
		}
		return out
	},
	signal: func(pid int, sig syscall.Signal) error {
		p, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return p.Signal(sig)
	},
	quiet: func() time.Duration { return logsQuiet(aptLogs, time.Now()) },
}

// procStat reads a process's parent and how long it has run from
// /proc/<pid>/stat and /proc/uptime. The name is in brackets and may hold
// spaces, so fields are counted from the last closing bracket.
func procStat(pid int) (int, time.Duration, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	up, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, 0, false
	}
	return parseStatAge(string(b), string(up), 100)
}

// parseStatAge reads ppid and starttime from a stat line and turns
// starttime into an age with the system's uptime. hz is the clock tick,
// 100 on every Linux Argus runs on.
func parseStatAge(stat, uptime string, hz float64) (int, time.Duration, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(stat[i+1:])
	// state 0, ppid 1, ..., starttime 19.
	if len(f) < 20 {
		return 0, 0, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	start, err2 := strconv.ParseFloat(f[19], 64)
	u := strings.Fields(uptime)
	if err1 != nil || err2 != nil || len(u) == 0 {
		return 0, 0, false
	}
	up, err := strconv.ParseFloat(u[0], 64)
	if err != nil {
		return 0, 0, false
	}
	age := up - start/hz
	if age < 0 {
		age = 0
	}
	return ppid, time.Duration(age * float64(time.Second)), true
}

// logsQuiet is how long since any of paths changed; a very long time when
// none exists.
func logsQuiet(paths []string, now time.Time) time.Duration {
	quiet := time.Duration(1<<63 - 1)
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			quiet = min(quiet, now.Sub(st.ModTime()))
		}
	}
	return quiet
}

// readAptHolder reads who apt said holds its lock, false when apt's output
// does not say a lock was held.
func readAptHolder(out []byte, p procOps) (aptHolder, bool) {
	m := reAptLock.FindSubmatch(out)
	if m == nil {
		return aptHolder{}, false
	}
	pid, err := strconv.Atoi(string(m[2]))
	if err != nil {
		return aptHolder{}, false
	}
	h := aptHolder{pid: pid, lock: string(m[1]), name: string(m[3])}
	ppid, age, ok := p.stat(pid)
	if !ok {
		h.gone = true
		return h, true
	}
	h.age, h.cmd = age, p.cmdline(pid)
	if ppid > 1 {
		h.parent = p.cmdline(ppid)
	}
	return h, true
}

// aptReleaseUpgrade says whether a holder is an operating system upgrade,
// which is never stopped.
func aptReleaseUpgrade(name, cmd string) bool {
	for _, s := range []string{"ubuntu-release-upgrader", "do-release-upgrade", "DistUpgrade", "dist-upgrade"} {
		if strings.Contains(cmd, s) || strings.Contains(name, s) {
			return true
		}
	}
	return false
}

// aptFrontends are the programs whose hung run Argus will stop.
var aptFrontends = map[string]bool{"apt-get": true, "apt": true, "aptitude": true, "dpkg": true,
	"unattended-upgr": true, "unattended-upgrade": true, "unattended-upgrades": true}

// aptRefreshOnly says whether cmd is apt-get (or apt) update, which only
// downloads the package lists.
func aptRefreshOnly(cmd string) bool {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return false
	}
	if prog := f[0][strings.LastIndexByte(f[0], '/')+1:]; prog != "apt-get" && prog != "apt" {
		return false
	}
	for i := 1; i < len(f); i++ {
		switch a := f[i]; {
		case a == "-o" || a == "-c" || a == "-t" || a == "-a":
			i++ // the option's value
		case strings.HasPrefix(a, "-"):
		default:
			return a == "update"
		}
	}
	return false
}

// stale says why a holder counts as hung, false while it may still be
// working.
func (h aptHolder) stale(quiet time.Duration) (string, bool) {
	if aptReleaseUpgrade(h.name, h.cmd) {
		return "", false
	}
	prog := h.name
	if f := strings.Fields(h.cmd); len(f) > 0 {
		prog = f[0][strings.LastIndexByte(f[0], '/')+1:]
		if strings.HasPrefix(prog, "python") && len(f) > 1 {
			prog = f[1][strings.LastIndexByte(f[1], '/')+1:]
		}
	}
	if !aptFrontends[prog] && !aptFrontends[h.name] {
		return "", false
	}
	if aptRefreshOnly(h.cmd) {
		if h.age >= aptRefreshStaleAfter {
			return fmt.Sprintf("it only refreshes the package lists, which takes minutes, and has run for %s",
				ageWords(h.age)), true
		}
		return "", false
	}
	if h.age >= aptChangeStaleAfter && quiet >= aptQuietFor {
		return fmt.Sprintf("it has run for %s and neither apt nor dpkg has logged anything for %s",
			ageWords(h.age), ageWords(quiet)), true
	}
	return "", false
}

// describe names a holder for a person: its pid and command, how long it
// has run and what started it.
func (h aptHolder) describe() string {
	cmd := h.cmd
	if cmd == "" {
		cmd = h.name
	}
	s := fmt.Sprintf("process %d (%s)", h.pid, cmd)
	if h.age > 0 {
		s += ", running for " + ageWords(h.age)
	}
	if h.parent != "" {
		s += ", started by " + h.parent
	}
	return s
}

// ageWords is a duration as a person says it.
func ageWords(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.Itoa(n) + " " + unit + "s"
	}
	switch {
	case d >= 48*time.Hour:
		return plural(int(d/(24*time.Hour)), "day")
	case d >= time.Hour:
		return plural(int(d/time.Hour), "hour")
	case d >= time.Minute:
		return plural(int(d/time.Minute), "minute")
	default:
		return plural(int(d/time.Second), "second")
	}
}

// stopApt stops a holder and everything it started (apt's download
// methods): SIGTERM, then SIGKILL for whatever is still there.
func stopApt(ctx context.Context, h aptHolder, p procOps) error {
	pids := []int{h.pid}
	for i := 0; i < len(pids) && len(pids) < 64; i++ {
		pids = append(pids, p.children(pids[i])...)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, pid := range pids {
			_ = p.signal(pid, sig)
		}
		for deadline := time.Now().Add(aptStopWait); ; {
			if _, _, alive := p.stat(h.pid); !alive {
				return nil
			}
			if time.Now().After(deadline) || !sleepCtx(ctx, 200*time.Millisecond) {
				break
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("it was still running %s after SIGKILL", ageWords(2*aptStopWait))
}

// aptUnstick looks at what holds apt's lock when apt's output says one
// did, and stops it when it is hung, finishing with dpkg what a stopped
// install left half done. true means the lock is free now and apt is worth
// running again. An error says the holder was hung and could not be
// stopped, or dpkg could not be put right after it.
func aptUnstick(ctx context.Context, run cmdRunner, log io.Writer, out []byte, p procOps) (bool, error) {
	h, ok := readAptHolder(out, p)
	if !ok {
		return false, nil
	}
	if log == nil {
		log = io.Discard
	}
	if h.gone {
		fmt.Fprintf(log, "argus: process %d (%s) that held apt's lock has finished; running apt again\n", h.pid, h.name)
		return true, nil
	}
	why, stale := h.stale(p.quiet())
	if !stale {
		return false, nil
	}
	fmt.Fprintf(log, "argus: %s holds apt's lock %s and is hung: %s. Stopping it; the lock file is left alone\n",
		h.describe(), h.lock, why)
	if err := stopApt(ctx, h, p); err != nil {
		return false, fmt.Errorf("apt is stuck: %s has held its lock %s, and Argus could not stop it: %v. "+
			"Stop it with `sudo kill -9 %d`, then run `sudo dpkg --configure -a`; do not delete the lock file",
			h.describe(), h.lock, err, h.pid)
	}
	done := fmt.Sprintf("Argus stopped %s, which had held apt's lock %s: %s. The lock file was left alone",
		h.describe(), h.lock, why)
	if !aptRefreshOnly(h.cmd) {
		fmt.Fprintln(log, "argus: finishing what the stopped run left half done (dpkg --configure -a)")
		if err := (aptManager{}).repair(ctx, run, log); err != nil {
			return false, fmt.Errorf("Argus stopped a hung apt (%s), but dpkg could not finish what it left "+
				"half done: %v. Run `sudo dpkg --configure -a` and `sudo apt-get -f install` until both "+
				"finish without errors", h.describe(), err)
		}
		done += ", and dpkg finished what it left half done"
	}
	fmt.Fprintln(log, aptStoppedPrefix+done)
	return true, nil
}

// aptStoppedPrefix starts the log line aptUnstick writes once it stopped a
// hung apt. The check keeps the rest of that line for its report, so the
// console says what Argus did to the server (aptStoppedNote).
const aptStoppedPrefix = "argus: stopped a hung apt: "

// aptStoppedNote is a log writer that keeps aptUnstick's line saying what
// it stopped, and nothing else: apt's own output goes through it too.
type aptStoppedNote struct {
	line []byte
	note string
}

func (w *aptStoppedNote) Write(p []byte) (int, error) {
	for _, c := range p {
		if c != '\n' {
			if len(w.line) < 4096 {
				w.line = append(w.line, c)
			}
			continue
		}
		if s, ok := strings.CutPrefix(string(w.line), aptStoppedPrefix); ok {
			w.note = s
		}
		w.line = w.line[:0]
	}
	return len(p), nil
}

// aptBusy is aptLockHeld with the holder described: how long it has run and
// what started it, and when Argus would stop it.
func aptBusy(out []byte, p procOps) string {
	why := aptLockHeld(out, procCmdline)
	h, ok := readAptHolder(out, p)
	if why == "" || !ok || h.gone || aptReleaseUpgrade(h.name, h.cmd) {
		return why
	}
	after := aptChangeStaleAfter
	if aptRefreshOnly(h.cmd) {
		after = aptRefreshStaleAfter
	}
	return fmt.Sprintf("apt is busy: %s holds its lock %s, so updates could not be looked for. Look again once "+
		"it finishes; if it is still there after %s, Argus stops it as hung", h.describe(), h.lock, ageWords(after))
}
