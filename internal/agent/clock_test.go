package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// fakeClockSys answers commands from a table keyed by the command line, and
// records what ran.
func fakeClockSys(goos string, tools []string, answers map[string]string, fails map[string]bool) (clockSys, *[]string) {
	var ran []string
	var mu sync.Mutex
	have := map[string]bool{}
	for _, t := range tools {
		have[t] = true
	}
	return clockSys{
		goos: goos,
		look: func(name string) bool { return have[name] },
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			line := strings.TrimSpace(name + " " + strings.Join(args, " "))
			mu.Lock()
			ran = append(ran, line)
			mu.Unlock()
			if fails[line] {
				return []byte(answers[line]), errors.New("exit status 1")
			}
			return []byte(answers[line]), nil
		},
	}, &ran
}

func TestClockReadLinux(t *testing.T) {
	cases := []struct {
		name    string
		tools   []string
		answers map[string]string
		ntp     *bool
		synced  *bool
		service string
		source  string
		canSync bool
		reason  string
	}{
		{
			name:  "timesyncd in sync",
			tools: []string{"timedatectl", "systemctl"},
			answers: map[string]string{
				"systemctl is-active systemd-timesyncd.service":        "active\n",
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=yes\nNTPSynchronized=yes\nCanNTP=yes\n",
			},
			ntp: yes(true), synced: yes(true), service: "systemd-timesyncd", canSync: true,
		},
		{
			// What the control plane host looked like: network time off,
			// so nothing pulled a clock running hours fast back.
			name:  "network time off",
			tools: []string{"timedatectl", "systemctl"},
			answers: map[string]string{
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=no\nNTPSynchronized=no\nCanNTP=yes\n",
			},
			ntp: yes(false), synced: yes(false), canSync: true,
		},
		{
			name:  "chrony keeps time",
			tools: []string{"timedatectl", "systemctl", "chronyc"},
			answers: map[string]string{
				"systemctl is-active chronyd.service":                  "active\n",
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=yes\nNTPSynchronized=yes\nCanNTP=yes\n",
				"chronyc -n tracking":                                  "Reference ID    : A9FEA97B (169.254.169.123)\nLeap status     : Normal\n",
			},
			ntp: yes(true), synced: yes(true), service: "chronyd", source: "169.254.169.123", canSync: true,
		},
		{
			// chrony keeps time but its configuration has no rtcsync, so
			// the kernel's flag timedatectl reports stays "not
			// synchronised". Read that way, every such server showed Not
			// synced, and Put it right could never change it.
			name:  "chrony in sync, kernel flag never cleared",
			tools: []string{"timedatectl", "systemctl", "chronyc"},
			answers: map[string]string{
				"systemctl is-active chronyd.service":                  "active\n",
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=yes\nNTPSynchronized=no\nCanNTP=yes\n",
				"chronyc -n tracking":                                  "Reference ID    : 5BBD5E04 (91.189.94.4)\nLeap status     : Normal\n",
			},
			ntp: yes(true), synced: yes(true), service: "chronyd", source: "91.189.94.4", canSync: true,
		},
		{
			name:  "chrony with no server it can use",
			tools: []string{"timedatectl", "systemctl", "chronyc"},
			answers: map[string]string{
				"systemctl is-active chronyd.service":                  "active\n",
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=yes\nNTPSynchronized=no\nCanNTP=yes\n",
				"chronyc -n tracking":                                  "Reference ID    : 00000000 ()\nLeap status     : Not synchronised\n",
			},
			ntp: yes(true), synced: yes(false), service: "chronyd", source: "", canSync: true,
			reason: "allow UDP port 123 out",
		},
		{
			// timesyncd on, but its server never answers: a firewall
			// dropping NTP is the usual cause, and the reading says so.
			name:  "timesyncd with no answer",
			tools: []string{"timedatectl", "systemctl"},
			answers: map[string]string{
				"systemctl is-active systemd-timesyncd.service":                          "active\n",
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP":                   "NTP=yes\nNTPSynchronized=no\nCanNTP=yes\n",
				"timedatectl show-timesync -p ServerName -p ServerAddress -p NTPMessage": "ServerName=ntp.ubuntu.com\nServerAddress=185.125.190.58\nNTPMessage={}\n",
			},
			ntp: yes(true), synced: yes(false), service: "systemd-timesyncd", canSync: true,
			reason: "no answer from the time server ntp.ubuntu.com; allow UDP port 123 out to it",
		},
		{
			name:  "no time service at all",
			tools: []string{"timedatectl"},
			answers: map[string]string{
				"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=no\nNTPSynchronized=no\nCanNTP=no\n",
			},
			ntp: yes(false), synced: yes(false), reason: "no network time service is installed",
		},
		{
			name:   "nothing to ask",
			reason: "neither timedatectl nor chronyc",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sys, _ := fakeClockSys("linux", c.tools, c.answers, nil)
			st := sys.readClock(t.Context())
			if !sameBool(st.NTP, c.ntp) || !sameBool(st.Synced, c.synced) {
				t.Errorf("ntp %v synced %v, want %v %v", show(st.NTP), show(st.Synced), show(c.ntp), show(c.synced))
			}
			if st.Service != c.service || st.Source != c.source || st.CanSync != c.canSync {
				t.Errorf("service %q source %q canSync %v, want %q %q %v", st.Service, st.Source, st.CanSync,
					c.service, c.source, c.canSync)
			}
			if !strings.Contains(st.Reason, c.reason) || (c.reason == "" && st.Reason != "") {
				t.Errorf("reason %q, want %q", st.Reason, c.reason)
			}
		})
	}
}

func TestClockReadWindows(t *testing.T) {
	sys, _ := fakeClockSys("windows", nil, map[string]string{
		"w32tm /query /status": "Leap Indicator: 3(not synchronized)\nSource: Local CMOS Clock\n",
	}, nil)
	st := sys.readClock(t.Context())
	if *st.NTP || *st.Synced || !st.CanSync {
		t.Errorf("free-running clock read as ntp %v synced %v canSync %v", *st.NTP, *st.Synced, st.CanSync)
	}
	sys, _ = fakeClockSys("windows", nil, map[string]string{
		"w32tm /query /status": "Leap Indicator: 0(no warning)\nSource: time.windows.com,0x9\n",
	}, nil)
	if st := sys.readClock(t.Context()); !*st.NTP || !*st.Synced || st.Source != "time.windows.com,0x9" {
		t.Errorf("synchronised clock read as %+v", st)
	}
}

// A sync turns network time on and steps the clock from the configured time
// servers; it never sets a time of its own.
func TestClockSyncLinux(t *testing.T) {
	sys, ran := fakeClockSys("linux", []string{"timedatectl", "systemctl", "chronyc"}, map[string]string{
		"systemctl is-active chronyd.service": "active\n",
	}, nil)
	res := sys.syncClock(t.Context())
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	want := []string{"timedatectl set-ntp true", "chronyc -a burst 4/4", "sleep 10", "chronyc -a makestep"}
	if got := strings.Join(res.Commands, "; "); got != strings.Join(want, "; ") {
		t.Errorf("commands %q, want %q", got, want)
	}
	for _, line := range *ran {
		if strings.Contains(line, "set-time") || strings.HasPrefix(line, "date ") {
			t.Errorf("ran %q: a sync never sets a time itself", line)
		}
	}

	sys, _ = fakeClockSys("linux", []string{"timedatectl", "systemctl"}, nil,
		map[string]bool{"systemctl restart systemd-timesyncd": true})
	if res := sys.syncClock(t.Context()); !strings.Contains(res.Error, "systemctl restart systemd-timesyncd failed") {
		t.Errorf("a failed restart reported as %+v", res)
	}

	sys, _ = fakeClockSys("linux", nil, nil, nil)
	if res := sys.syncClock(t.Context()); !strings.Contains(res.Error, "install chrony") {
		t.Errorf("no time service reported as %+v", res)
	}
}

// A sync whose time service never reaches a server failed, and says why.
// It used to report done as soon as its commands returned, so the console
// said "Put right 1m ago" over a clock still not synchronised.
func TestClockSyncLinuxWaitsForTheClockToSynchronise(t *testing.T) {
	unsynced := map[string]string{
		"systemctl is-active systemd-timesyncd.service":                          "active\n",
		"timedatectl show -p NTP -p NTPSynchronized -p CanNTP":                   "NTP=yes\nNTPSynchronized=no\nCanNTP=yes\n",
		"timedatectl show-timesync -p ServerName -p ServerAddress -p NTPMessage": "ServerName=ntp.ubuntu.com\nNTPMessage={}\n",
	}
	sys, _ := fakeClockSys("linux", []string{"timedatectl", "systemctl"}, unsynced, nil)
	waited := 0
	sys.pause = func(context.Context, time.Duration) { waited++ }
	res := sys.syncClock(t.Context())
	if !strings.Contains(res.Error, "has not synchronised") || !strings.Contains(res.Error, "ntp.ubuntu.com") {
		t.Errorf("a sync that never synchronised reported as %+v", res)
	}
	if waited == 0 {
		t.Error("gave up without waiting for the time service")
	}

	synced := map[string]string{
		"systemctl is-active systemd-timesyncd.service":        "active\n",
		"timedatectl show -p NTP -p NTPSynchronized -p CanNTP": "NTP=yes\nNTPSynchronized=yes\nCanNTP=yes\n",
	}
	sys, _ = fakeClockSys("linux", []string{"timedatectl", "systemctl"}, synced, nil)
	if res := sys.syncClock(t.Context()); res.Error != "" || !strings.Contains(res.Message, "synchronised") {
		t.Errorf("a sync that synchronised reported as %+v", res)
	}
}

// After a sync the clock is read again within seconds, not at the next
// five-minute read, so the console sees it settle.
func TestClocksReadSoonAfterASync(t *testing.T) {
	sys, _ := fakeClockSys("windows", nil, map[string]string{
		"w32tm /query /status": "Leap Indicator: 0(no warning)\nSource: time.windows.com,0x9\n",
	}, nil)
	var statusReads atomic.Int32
	inner := sys.run
	sys.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "w32tm" && len(args) > 0 && args[0] == "/query" {
			statusReads.Add(1)
		}
		return inner(ctx, name, args...)
	}
	now := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	c := &Clocks{Log: NewClocks("", nil).Log, sys: sys, now: clock, ran: map[string]bool{}}
	c.Handle(t.Context(), &tunnel.ClockOrders{Sync: "0b8f3c1e-1d2a-4f5b-9c6d-7e8f9a0b1c2d"})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b := c.Beat(); b.Run != nil && b.Run.Finished() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sync did not finish")
		}
	}
	reads := func() int32 { return statusReads.Load() }
	before := reads()
	mu.Lock()
	now = now.Add(clockFastRead + time.Second)
	mu.Unlock()
	c.Beat()
	for deadline := time.Now().Add(5 * time.Second); reads() == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no read %v after a sync", clockFastRead)
		}
	}
}

// The daemon runs each sync once, reports it on beats until one carrying
// its end got through, and never runs a second while one is going.
func TestClocksRunEachSyncOnce(t *testing.T) {
	sys, ran := fakeClockSys("windows", nil, map[string]string{
		"w32tm /query /status": "Leap Indicator: 0(no warning)\nSource: time.windows.com,0x9\n",
	}, nil)
	c := &Clocks{Log: nil, sys: sys, now: time.Now, ran: map[string]bool{}}
	c.Log = NewClocks("", nil).Log
	id := "0b8f3c1e-1d2a-4f5b-9c6d-7e8f9a0b1c2d"
	c.Handle(t.Context(), &tunnel.ClockOrders{Sync: id})
	c.Handle(t.Context(), &tunnel.ClockOrders{Sync: id})
	var b tunnel.ClockBeat
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b = c.Beat()
		if b.Run != nil && b.Run.Finished() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sync did not finish: %+v", b.Run)
		}
	}
	if b.Run.ID != id || b.Run.State != tunnel.ClockRunDone {
		t.Fatalf("run %+v", b.Run)
	}
	c.Delivered(b)
	if b := c.Beat(); b.Run != nil {
		t.Errorf("a run delivered still rides: %+v", b.Run)
	}
	c.Handle(t.Context(), &tunnel.ClockOrders{Sync: id})
	syncs := 0
	for _, line := range *ran {
		if line == "w32tm /resync /force" {
			syncs++
		}
	}
	if syncs != 1 {
		t.Errorf("resynced %d times for one sync asked three times", syncs)
	}
	c.Handle(t.Context(), &tunnel.ClockOrders{Sync: "../../etc/passwd"})
	if c.ran["../../etc/passwd"] {
		t.Error("ran a sync whose id is not one")
	}
}

func sameBool(a, b *bool) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func show(b *bool) string {
	if b == nil {
		return "nil"
	}
	if *b {
		return "true"
	}
	return "false"
}
