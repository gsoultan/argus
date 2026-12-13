package agent

import (
	"bytes"
	"context"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeProc is one process in fakeProcs.
type fakeProc struct {
	cmd   string
	ppid  int
	age   time.Duration
	alive bool
	// ignoreTerm keeps it running through SIGTERM.
	ignoreTerm bool
	signals    []syscall.Signal
}

type fakeProcs struct {
	procs map[int]*fakeProc
	quiet time.Duration
}

func (f *fakeProcs) ops() procOps {
	return procOps{
		cmdline: func(pid int) string {
			if p := f.procs[pid]; p != nil {
				return p.cmd
			}
			return ""
		},
		stat: func(pid int) (int, time.Duration, bool) {
			p := f.procs[pid]
			if p == nil || !p.alive {
				return 0, 0, false
			}
			return p.ppid, p.age, true
		},
		children: func(pid int) []int {
			var out []int
			for c, p := range f.procs {
				if p.ppid == pid && p.alive {
					out = append(out, c)
				}
			}
			return out
		},
		signal: func(pid int, sig syscall.Signal) error {
			p := f.procs[pid]
			if p == nil {
				return syscall.ESRCH
			}
			p.signals = append(p.signals, sig)
			if sig == syscall.SIGKILL || !p.ignoreTerm {
				p.alive = false
			}
			return nil
		},
		quiet: func() time.Duration { return f.quiet },
	}
}

// The server that started this: apt-get update had held the lists lock for
// 31 days, and every update check said "apt is busy ... look again once it
// finishes", which it never would.
const lockedOut = "Reading package lists...\nE: Could not get lock /var/lib/apt/lists/lock. It is held by process 531576 (apt-get)\nE: Unable to lock directory /var/lib/apt/lists/\n"

func TestAptUnstickStopsAHungListRefresh(t *testing.T) {
	f := &fakeProcs{quiet: time.Minute, procs: map[int]*fakeProc{
		900:    {cmd: "/bin/sh /usr/local/bin/check-updates", ppid: 1, alive: true},
		531576: {cmd: "apt-get -qq -y update", ppid: 900, age: 31 * 24 * time.Hour, alive: true},
		531580: {cmd: "/usr/lib/apt/methods/http", ppid: 531576, alive: true},
	}}
	var ran []string
	run := func(_ context.Context, _ io.Writer, _ []string, name string, args ...string) (int, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return 0, nil
	}
	var log bytes.Buffer
	again, err := aptUnstick(t.Context(), run, &log, []byte(lockedOut), f.ops())
	if err != nil || !again {
		t.Fatalf("again=%v err=%v", again, err)
	}
	if f.procs[531576].alive || f.procs[531580].alive {
		t.Error("the hung apt-get or its download method is still running")
	}
	if f.procs[900].signals != nil {
		t.Error("signalled the process that started apt-get")
	}
	// Refreshing the lists changes no package: dpkg has nothing to finish.
	if len(ran) != 0 {
		t.Errorf("ran %q", ran)
	}
	for _, s := range []string{"process 531576 (apt-get -qq -y update)", "running for 31 days",
		"started by /bin/sh /usr/local/bin/check-updates", "the lock file is left alone"} {
		if !strings.Contains(log.String(), s) {
			t.Errorf("log lacks %q:\n%s", s, log.String())
		}
	}
}

func TestAptUnstickLeavesAWorkingAptAlone(t *testing.T) {
	cases := []struct {
		name  string
		cmd   string
		age   time.Duration
		quiet time.Duration
	}{
		{"a refresh still within its hour", "apt-get -q update", 20 * time.Minute, 0},
		{"a long upgrade still logging", "/usr/bin/python3 /usr/bin/unattended-upgrade", 9 * time.Hour, 5 * time.Minute},
		{"an install not yet old enough", "apt-get -y install nginx", 3 * time.Hour, 3 * time.Hour},
		{"a release upgrade, never", "/usr/bin/python3 /tmp/ubuntu-release-upgrader-x/jammy --mode=server", 30 * 24 * time.Hour, 30 * 24 * time.Hour},
		{"something that is not apt", "/usr/bin/some-daemon", 30 * 24 * time.Hour, 30 * 24 * time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeProcs{quiet: c.quiet, procs: map[int]*fakeProc{
				531576: {cmd: c.cmd, ppid: 1, age: c.age, alive: true},
			}}
			out := strings.Replace(lockedOut, "(apt-get)", "(x)", 1)
			again, err := aptUnstick(t.Context(), nil, io.Discard, []byte(out), f.ops())
			if again || err != nil {
				t.Errorf("again=%v err=%v", again, err)
			}
			if f.procs[531576].signals != nil {
				t.Errorf("signalled it: %v", f.procs[531576].signals)
			}
		})
	}
}

// A hung install is stopped only after its logs went quiet, and dpkg then
// finishes what it left half done.
func TestAptUnstickRepairsAfterAHungInstall(t *testing.T) {
	f := &fakeProcs{quiet: 2 * time.Hour, procs: map[int]*fakeProc{
		4242: {cmd: "apt-get -y install nginx", ppid: 1, age: 8 * time.Hour, alive: true, ignoreTerm: true},
	}}
	var ran []string
	run := func(_ context.Context, _ io.Writer, _ []string, name string, args ...string) (int, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return 0, nil
	}
	defer func(w time.Duration) { aptStopWait = w }(aptStopWait)
	aptStopWait = 10 * time.Millisecond
	out := []byte("E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 4242 (apt-get)\n")
	again, err := aptUnstick(t.Context(), run, io.Discard, out, f.ops())
	if err != nil || !again {
		t.Fatalf("again=%v err=%v", again, err)
	}
	if got := f.procs[4242].signals; len(got) != 2 || got[0] != syscall.SIGTERM || got[1] != syscall.SIGKILL {
		t.Errorf("signals %v, want SIGTERM then SIGKILL", got)
	}
	if !strings.Contains(strings.Join(ran, "\n"), "dpkg --force-confdef --force-confold --configure -a") {
		t.Errorf("dpkg did not finish what was left: %q", ran)
	}
}

func TestAptUnstickSaysWhenItCannotStopIt(t *testing.T) {
	f := &fakeProcs{procs: map[int]*fakeProc{
		531576: {cmd: "apt-get -qq -y update", ppid: 1, age: 2 * time.Hour, alive: true},
	}}
	ops := f.ops()
	ops.signal = func(int, syscall.Signal) error { return nil } // stuck in the kernel
	defer func(w time.Duration) { aptStopWait = w }(aptStopWait)
	aptStopWait = 10 * time.Millisecond
	again, err := aptUnstick(t.Context(), nil, io.Discard, []byte(lockedOut), ops)
	if again || err == nil {
		t.Fatalf("again=%v err=%v", again, err)
	}
	for _, s := range []string{"sudo kill -9 531576", "do not delete the lock file"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error lacks %q: %v", s, err)
		}
	}
}

func TestAptUnstickHolderAlreadyGone(t *testing.T) {
	f := &fakeProcs{procs: map[int]*fakeProc{}}
	again, err := aptUnstick(t.Context(), nil, io.Discard, []byte(lockedOut), f.ops())
	if !again || err != nil {
		t.Errorf("again=%v err=%v", again, err)
	}
	if again, _ := aptUnstick(t.Context(), nil, io.Discard, []byte("E: Something else\n"), f.ops()); again {
		t.Error("ran apt again for output that named no lock")
	}
}

func TestAptBusyNamesTheHolder(t *testing.T) {
	f := &fakeProcs{procs: map[int]*fakeProc{
		77:     {cmd: "/usr/bin/python3 /usr/bin/unattended-upgrade", ppid: 1, alive: true},
		531576: {cmd: "apt-get -qq -y update", ppid: 77, age: 25 * time.Minute, alive: true},
	}}
	got := aptBusy([]byte(lockedOut), f.ops())
	for _, s := range []string{"process 531576 (apt-get -qq -y update)", "running for 25 minutes",
		"started by /usr/bin/python3 /usr/bin/unattended-upgrade", "after 1 hour, Argus stops it"} {
		if !strings.Contains(got, s) {
			t.Errorf("lacks %q: %s", s, got)
		}
	}
}

func TestAptRefreshOnly(t *testing.T) {
	for cmd, want := range map[string]bool{
		"apt-get -qq -y update":                        true,
		"/usr/bin/apt update":                          true,
		"apt-get -o DPkg::Lock::Timeout=120 -q update": true,
		"apt-get -y install update":                    false,
		"apt-get -y upgrade":                           false,
		"/usr/bin/some-tool update":                    false,
		"":                                             false,
	} {
		if got := aptRefreshOnly(cmd); got != want {
			t.Errorf("%q: %v", cmd, got)
		}
	}
}

func TestParseStatAge(t *testing.T) {
	// starttime 12345600 ticks = 123456 s after boot; uptime 2800000 s.
	stat := "531576 (apt-get) S 900 531576 531576 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 12345600 1 1"
	ppid, age, ok := parseStatAge(stat, "2800000.12 100.0\n", 100)
	if !ok || ppid != 900 || age.Round(time.Second) != (2800000-123456)*time.Second {
		t.Errorf("ppid=%d age=%v ok=%v", ppid, age, ok)
	}
	if _, _, ok := parseStatAge("garbage", "1 1", 100); ok {
		t.Error("read garbage")
	}
}

func TestAgeWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		31*24*time.Hour + 20*time.Hour: "31 days",
		3 * time.Hour:                  "3 hours",
		time.Hour:                      "1 hour",
		time.Minute:                    "1 minute",
	} {
		if got := ageWords(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// The check keeps aptUnstick's line for its report, so the console says
// what was stopped; apt's own output passing through is not kept.
func TestAptStoppedNote(t *testing.T) {
	f := &fakeProcs{quiet: time.Minute, procs: map[int]*fakeProc{
		531576: {cmd: "apt-get -qq -y update", ppid: 1, age: 31 * 24 * time.Hour, alive: true},
	}}
	var note aptStoppedNote
	io.WriteString(&note, "Hit:1 http://archive.ubuntu.com/ubuntu jammy InRelease\n")
	if _, err := aptUnstick(t.Context(), nil, &note, []byte(lockedOut), f.ops()); err != nil {
		t.Fatal(err)
	}
	io.WriteString(&note, "Reading package lists...\n")
	if !strings.HasPrefix(note.note, "Argus stopped process 531576 (apt-get -qq -y update), running for 31 days") ||
		!strings.Contains(note.note, "The lock file was left alone") {
		t.Errorf("note = %q", note.note)
	}
}
