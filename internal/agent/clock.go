package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The server's clock, on every heartbeat, and putting it right when the
console asks (tunnel/clock.go).

Reading: what the operating system says about keeping time, read about
every five minutes and never on the heartbeat's own path.

	Linux    timedatectl show (systemd), else chronyc tracking
	Windows  w32tm /query /status
	macOS    systemsetup -getusingnetworktime

Putting it right turns network time on and steps the clock from the time
servers the server is already configured with; it never sets a time Argus
chose.

	Linux    timedatectl set-ntp true, then chronyc makestep where chrony
	         keeps time, or a restart of systemd-timesyncd
	Windows  the Windows Time service set to start and started, then
	         w32tm /resync /force
	macOS    systemsetup -setusingnetworktime on, then sntp -sS

On Linux the daemon's sandbox keeps it from the clock (ProtectClock), so the
sync runs as `argus-agent clock-sync` in a unit of its own, as a hostname
change does.
*/

// clockReadEvery is how often the clock's state is read again.
const clockReadEvery = 5 * time.Minute

// clockSyncWait bounds one sync.
const clockSyncWait = 2 * time.Minute

// clockState is what was read about the clock, without the time itself.
type clockState struct {
	NTP     *bool
	Synced  *bool
	Service string
	Source  string
	Reason  string
	CanSync bool
}

// clockSys is how the clock is read and put right; replaced in tests.
type clockSys struct {
	goos string
	run  func(ctx context.Context, name string, args ...string) ([]byte, error)
	look func(name string) bool
}

func hostClockSys() clockSys {
	return clockSys{
		goos: runtime.GOOS,
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		look: func(name string) bool { _, err := exec.LookPath(name); return err == nil },
	}
}

// Clocks is the daemon's half: the beat, and the syncs the console sends.
type Clocks struct {
	Log *slog.Logger
	// exe is this program, for the sync's own unit on Linux.
	exe string
	sys clockSys
	now func() time.Time

	mu      sync.Mutex
	state   clockState
	readAt  time.Time
	reading bool
	run     tunnel.ClockRun
	sent    string // a finished run a beat carried through
	ran     map[string]bool
}

// NewClocks builds the daemon's half for this host.
func NewClocks(executable string, log *slog.Logger) *Clocks {
	if log == nil {
		log = slog.Default()
	}
	return &Clocks{Log: log, exe: executable, sys: hostClockSys(), now: time.Now, ran: map[string]bool{}}
}

// Beat is what to put on the next heartbeat. It never waits on a command:
// the state read last rides, and a fresh read starts behind it when due.
func (c *Clocks) Beat() tunnel.ClockBeat {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.reading && (c.readAt.IsZero() || c.now().Sub(c.readAt) >= clockReadEvery) {
		c.reading = true
		go c.read()
	}
	s := c.state
	b := tunnel.ClockBeat{Now: c.now().UTC(), NTP: s.NTP, Synced: s.Synced, Service: s.Service,
		Source: s.Source, Reason: s.Reason, CanSync: s.CanSync}
	if c.readAt.IsZero() {
		b.Reason = "not read yet"
	}
	if c.run.ID != "" && !(c.run.Finished() && c.sent == c.run.ID) {
		r := c.run
		b.Run = &r
	}
	return b
}

func (c *Clocks) read() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := c.sys.readClock(ctx)
	c.mu.Lock()
	c.state, c.readAt, c.reading = s, c.now(), false
	c.mu.Unlock()
}

// Delivered says a heartbeat carrying b reached the control plane.
func (c *Clocks) Delivered(b tunnel.ClockBeat) {
	if b.Run == nil || !b.Run.Finished() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = b.Run.ID
}

// Handle acts on the console's orders; nil, from a control plane older than
// clock syncs, does nothing.
func (c *Clocks) Handle(ctx context.Context, o *tunnel.ClockOrders) {
	if o == nil || o.Sync == "" || !tunnel.ValidClockRunID(o.Sync) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ran[o.Sync] || (c.run.ID != "" && !c.run.Finished()) {
		return
	}
	c.ran[o.Sync] = true
	c.run = tunnel.ClockRun{ID: o.Sync, State: tunnel.ClockRunRunning, Message: "starting", At: c.now().UTC()}
	go c.sync(context.WithoutCancel(ctx), o.Sync)
}

func (c *Clocks) sync(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, clockSyncWait)
	defer cancel()
	var res clockSyncResult
	if c.sys.goos == "linux" && c.exe != "" && hostSystemd() && os.Geteuid() == 0 {
		res = c.syncOutside(ctx)
	} else {
		res = c.sys.syncClock(ctx)
	}
	run := tunnel.ClockRun{ID: id, State: tunnel.ClockRunDone, Message: res.Message, Commands: res.Commands,
		At: c.now().UTC()}
	if res.Error != "" {
		run.State, run.Message = tunnel.ClockRunFailed, res.Error
		c.Log.Warn("clock: could not put the clock right", "error", res.Error)
	} else {
		c.Log.Info("clock: network time on and the clock stepped", "commands", strings.Join(res.Commands, "; "))
	}
	s := c.sys.readClock(ctx)
	c.mu.Lock()
	c.run, c.state, c.readAt = run, s, c.now()
	c.mu.Unlock()
}

// syncOutside runs the sync as `argus-agent clock-sync` in a transient
// unit, outside the daemon's sandbox.
func (c *Clocks) syncOutside(ctx context.Context) clockSyncResult {
	cmd := exec.CommandContext(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
		"--service-type=exec", "--description=Argus clock sync", c.exe, "clock-sync")
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader("{}"), &stdout, &stderr
	if err := cmd.Run(); err != nil && stdout.Len() == 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return clockSyncResult{Error: "the clock could not be put right: " + tail([]byte(msg), 400)}
	}
	var res clockSyncResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return clockSyncResult{Error: "the helper's answer could not be read"}
	}
	return res
}

// clockSyncResult is what one sync did.
type clockSyncResult struct {
	Message  string   `json:"message,omitempty"`
	Error    string   `json:"error,omitempty"`
	Commands []string `json:"commands,omitempty"`
}

// RunClockSync is `argus-agent clock-sync`: turns network time on and steps
// the clock, then writes what it did on out. It runs as root, outside the
// daemon's sandbox.
func RunClockSync(in io.Reader, out io.Writer) int {
	_, _ = io.Copy(io.Discard, io.LimitReader(in, 1<<12))
	ctx, cancel := context.WithTimeout(context.Background(), clockSyncWait)
	defer cancel()
	res := hostClockSys().syncClock(ctx)
	_ = json.NewEncoder(out).Encode(res)
	if res.Error != "" {
		return 1
	}
	return 0
}

/* ── Reading ──────────────────────────────────────────────────────────────── */

func (s clockSys) readClock(ctx context.Context) clockState {
	switch s.goos {
	case "linux":
		return s.readLinux(ctx)
	case "windows":
		return s.readWindows(ctx)
	case "darwin":
		return s.readDarwin(ctx)
	}
	return clockState{Reason: "the clock is read on Linux, Windows and macOS servers only"}
}

func yes(b bool) *bool { return &b }

func (s clockSys) readLinux(ctx context.Context) clockState {
	st := clockState{Service: s.linuxService(ctx)}
	if s.look("timedatectl") {
		out, err := s.run(ctx, "timedatectl", "show", "-p", "NTP", "-p", "NTPSynchronized", "-p", "CanNTP")
		if err == nil {
			kv := keyValues(out, "=")
			if v, ok := kv["NTP"]; ok {
				st.NTP = yes(v == "yes")
			}
			if v, ok := kv["NTPSynchronized"]; ok {
				st.Synced = yes(v == "yes")
			}
			st.CanSync = kv["CanNTP"] != "no" || s.look("chronyc")
			if kv["CanNTP"] == "no" && !s.look("chronyc") {
				st.Reason = "no network time service is installed; install chrony or systemd-timesyncd"
			}
			return s.chronySource(ctx, st)
		}
	}
	if s.look("chronyc") {
		st.CanSync = true
		out, err := s.run(ctx, "chronyc", "-n", "tracking")
		if err != nil {
			st.Reason = "chronyc could not reach chronyd: " + tail(out, 200)
			return st
		}
		kv := keyValues(out, ":")
		st.Synced = yes(kv["Leap status"] == "Normal")
		st.NTP = yes(true)
		if ref := kv["Reference ID"]; ref != "" {
			st.Source = chronyRef(ref)
		}
		return st
	}
	st.Reason = "neither timedatectl nor chronyc is here to say whether the clock is kept"
	return st
}

// chronySource adds where chrony takes its time from, when chrony keeps it.
func (s clockSys) chronySource(ctx context.Context, st clockState) clockState {
	if !strings.HasPrefix(st.Service, "chrony") || !s.look("chronyc") {
		return st
	}
	if out, err := s.run(ctx, "chronyc", "-n", "tracking"); err == nil {
		if ref := keyValues(out, ":")["Reference ID"]; ref != "" {
			st.Source = chronyRef(ref)
		}
	}
	return st
}

// chronyRef is the server in "C0A80001 (192.168.0.1)".
func chronyRef(ref string) string {
	if i := strings.IndexByte(ref, '('); i >= 0 {
		return strings.TrimSuffix(strings.TrimSpace(ref[i+1:]), ")")
	}
	return ref
}

// linuxService is the time service that is running, or "".
func (s clockSys) linuxService(ctx context.Context) string {
	if !s.look("systemctl") {
		return ""
	}
	for _, unit := range []string{"chronyd", "chrony", "systemd-timesyncd", "ntpd", "ntp", "ntpsec"} {
		out, _ := s.run(ctx, "systemctl", "is-active", unit+".service")
		if strings.TrimSpace(string(out)) == "active" {
			return unit
		}
	}
	return ""
}

func (s clockSys) readWindows(ctx context.Context) clockState {
	st := clockState{Service: "w32time", CanSync: true}
	out, err := s.run(ctx, "w32tm", "/query", "/status")
	if err != nil {
		st.NTP = yes(false)
		st.Synced = yes(false)
		st.Reason = "the Windows Time service is not running"
		return st
	}
	kv := keyValues(out, ":")
	src := kv["Source"]
	st.Source = src
	local := src == "" || strings.Contains(src, "Local CMOS Clock") || strings.Contains(src, "Free-running")
	st.NTP = yes(!local)
	st.Synced = yes(!local && !strings.HasPrefix(kv["Leap Indicator"], "3"))
	return st
}

func (s clockSys) readDarwin(ctx context.Context) clockState {
	st := clockState{Service: "timed", CanSync: true}
	out, err := s.run(ctx, "systemsetup", "-getusingnetworktime")
	if err != nil {
		st.Reason = "systemsetup could not say whether network time is on: " + tail(out, 200)
		return st
	}
	on := strings.Contains(strings.ToLower(string(out)), ": on")
	st.NTP = yes(on)
	if out, err := s.run(ctx, "systemsetup", "-getnetworktimeserver"); err == nil {
		if _, v, ok := strings.Cut(strings.TrimSpace(string(out)), ":"); ok {
			st.Source = strings.TrimSpace(v)
		}
	}
	return st
}

// keyValues reads "Key<sep> value" lines.
func keyValues(out []byte, sep string) map[string]string {
	kv := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), sep)
		if !ok {
			continue
		}
		kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return kv
}

/* ── Putting it right ─────────────────────────────────────────────────────── */

func (s clockSys) syncClock(ctx context.Context) clockSyncResult {
	switch s.goos {
	case "linux":
		return s.syncLinux(ctx)
	case "windows":
		return s.syncWindows(ctx)
	case "darwin":
		return s.syncDarwin(ctx)
	}
	return clockSyncResult{Error: "the clock is put right from the console on Linux, Windows and macOS servers only"}
}

// steps runs commands in order and records them; must is false for a step
// whose failure is not the end (a service already started, say).
type clockStep struct {
	name string
	args []string
	must bool
}

func (s clockSys) steps(ctx context.Context, steps []clockStep) clockSyncResult {
	var res clockSyncResult
	for _, st := range steps {
		res.Commands = append(res.Commands, strings.TrimSpace(st.name+" "+strings.Join(st.args, " ")))
		out, err := s.run(ctx, st.name, st.args...)
		if err != nil && st.must {
			msg := tail(out, 300)
			if msg == "" {
				msg = err.Error()
			}
			res.Error = res.Commands[len(res.Commands)-1] + " failed: " + msg
			return res
		}
	}
	return res
}

func (s clockSys) syncLinux(ctx context.Context) clockSyncResult {
	chrony := s.look("chronyc")
	timedatectl := s.look("timedatectl")
	if !chrony && !timedatectl {
		return clockSyncResult{Error: "no network time service is installed; install chrony and try again"}
	}
	var steps []clockStep
	if timedatectl {
		steps = append(steps, clockStep{"timedatectl", []string{"set-ntp", "true"}, !chrony})
	}
	svc := s.linuxService(ctx)
	switch {
	case chrony:
		if svc == "" && s.look("systemctl") {
			unit := "chronyd"
			if out, _ := s.run(ctx, "systemctl", "cat", "chrony.service"); len(out) > 0 && !bytes.Contains(out, []byte("No files found")) {
				unit = "chrony"
			}
			steps = append(steps, clockStep{"systemctl", []string{"enable", "--now", unit}, true})
		}
		// Burst gets fresh answers from the servers; makestep then steps
		// the clock to them however far off it is.
		steps = append(steps,
			clockStep{"chronyc", []string{"-a", "burst", "4/4"}, false},
			clockStep{"sleep", []string{"10"}, false},
			clockStep{"chronyc", []string{"-a", "makestep"}, true})
	case s.look("systemctl"):
		steps = append(steps, clockStep{"systemctl", []string{"restart", "systemd-timesyncd"}, true})
	}
	res := s.steps(ctx, steps)
	if res.Error == "" {
		res.Message = "network time is on and the clock was stepped to the time servers"
	}
	return res
}

func (s clockSys) syncWindows(ctx context.Context) clockSyncResult {
	res := s.steps(ctx, []clockStep{
		{"sc.exe", []string{"config", "w32time", "start=", "auto"}, true},
		{"net", []string{"start", "w32time"}, false},
		{"w32tm", []string{"/resync", "/force"}, false},
	})
	if res.Error != "" {
		return res
	}
	// A server not in a domain and with no time server set answers the
	// resync with "no time data was available": give it Windows' own.
	if out, err := s.run(ctx, "w32tm", "/query", "/status"); err != nil ||
		strings.Contains(string(out), "Local CMOS Clock") || strings.Contains(string(out), "Free-running") {
		more := s.steps(ctx, []clockStep{
			{"w32tm", []string{"/config", "/manualpeerlist:time.windows.com,0x9", "/syncfromflags:manual", "/update"}, true},
			{"w32tm", []string{"/resync", "/force"}, true},
		})
		res.Commands = append(res.Commands, more.Commands...)
		res.Error = more.Error
		if res.Error != "" {
			return res
		}
	}
	res.Message = "the Windows Time service is running and the clock was resynchronised"
	return res
}

func (s clockSys) syncDarwin(ctx context.Context) clockSyncResult {
	server := "time.apple.com"
	if out, err := s.run(ctx, "systemsetup", "-getnetworktimeserver"); err == nil {
		if _, v, ok := strings.Cut(strings.TrimSpace(string(out)), ":"); ok && strings.TrimSpace(v) != "" {
			server = strings.TrimSpace(v)
		}
	}
	res := s.steps(ctx, []clockStep{
		{"systemsetup", []string{"-setusingnetworktime", "on"}, true},
		{"sntp", []string{"-sS", server}, true},
	})
	if res.Error == "" {
		res.Message = "network time is on and the clock was stepped from " + server
	}
	return res
}
