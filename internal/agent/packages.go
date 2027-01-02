package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Operating system updates, from the console.

The agent says which package updates are waiting on its server, which of
them fix a security issue, and whether the server wants a reboot; the console
asks it to install them, by hand or on a schedule an admin set.

Two halves, like the agent's own updates (update.go):

  - The daemon decides. It checks for updates every six hours while the
    console asks it to look, and when the console asks for a run it writes
    a plan and starts the helper. It reports both on the heartbeat.

  - The helper does the work: `argus-agent packages-check` and
    `argus-agent packages-apply`, as root, in a transient systemd unit of
    their own (packages_linux.go). Outside the agent's sandbox, which cannot
    write /var or /usr; and outside its cgroup, so a run goes on when the
    agent restarts, is updated, or loses its connection to the control plane.

What happens when something goes wrong half way:

  - The control plane is unreachable: nothing. The helper does not talk to
    it. The run's state is in packages-run.json in the state directory, and
    the agent reports it on the first heartbeat that gets through.
  - The agent restarts or is updated: the helper's unit is not the agent's,
    so it keeps going; the new agent reads the state file and goes on
    reporting it.
  - The server goes down (power, a person rebooting it): the helper dies
    with it. The agent finds a run that says "running" whose unit is gone,
    calls it interrupted, finishes whatever the package manager left half
    done (dpkg --configure -a), and looks again for what is still waiting.
  - The helper asked for the reboot itself: the state says "rebooting"
    before it does, and the agent that comes back after it calls the run
    done.
  - Another apt or dnf holds the lock: the helper waits two minutes for it
    and fails without changing anything.

A run is identified by the console's id, and the agent acts on one id once:
a heartbeat reply repeating a request the agent already finished, or is
working on, changes nothing.
*/

// PackageUpdate is one package that can be upgraded.
type PackageUpdate struct {
	Name      string `json:"name"`
	Installed string `json:"installed,omitempty"`
	Available string `json:"available"`
	// Security is whether the new version fixes a security issue, as the
	// distribution says.
	Security bool `json:"security,omitempty"`
	// Origin is where the new version comes from: the archive, or the
	// security advisory that names it.
	Origin string `json:"origin,omitempty"`
	// New is a package the upgrade installs that is not installed now,
	// usually a new kernel another package depends on.
	New bool `json:"new,omitempty"`
	// Reboot is a kernel: it runs only after a reboot.
	Reboot bool `json:"reboot,omitempty"`

	arch string // zypper only, to look up the installed version
}

// PackageReport is what the agent found waiting.
type PackageReport struct {
	CheckedAt time.Time `json:"checked_at"`
	// Manager is apt, dnf, yum or zypper; "" when the server has none Argus
	// knows.
	Manager string `json:"manager,omitempty"`
	// Supported is whether this server can be updated from the console;
	// Reason says why not.
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	// Error is why the last check failed. Updates then hold what the check
	// before it found, and CheckedAt when that was.
	Error   string          `json:"error,omitempty"`
	Updates []PackageUpdate `json:"updates"`
	// SecurityPatches is zypper's count of security patches, which it
	// names by patch rather than by package.
	SecurityPatches int `json:"security_patches,omitempty"`
	// RebootRequired is the server asking for a reboot now, for what is
	// already installed.
	RebootRequired bool `json:"reboot_required,omitempty"`
	// Unfinished is what dpkg left half installed or half configured
	// (`dpkg --audit`), as an upgrade that failed part way leaves it. A
	// server with any must not be rebooted until they are finished: a kernel
	// or boot loader left half configured may not boot.
	Unfinished []string `json:"unfinished,omitempty"`
	// AptStopped says which hung apt this check stopped to free apt's lock
	// (packages_apt_stale.go), "" when it stopped none.
	AptStopped string `json:"apt_stopped,omitempty"`
	// Release is the operating system's own release and the next one it
	// can be upgraded to, when the agent can tell (packages_release.go).
	Release *ReleaseInfo `json:"release,omitempty"`
	// Postgres is what the check found about PostgreSQL's major versions
	// (packages_postgres.go); apt servers with postgresql-common only.
	Postgres *PostgresUpkeep `json:"postgres,omitempty"`
	// AptSources is what an apt_sources_fix run can put right in apt's
	// sources (packages_aptsources.go).
	AptSources *AptSourcesFix `json:"apt_sources,omitempty"`
	// UTCOffsetMinutes is the server's clock against UTC, so a maintenance
	// window is the server's own 02:00.
	UTCOffsetMinutes int `json:"utc_offset_minutes"`
}

// maxReportedUpdates bounds a report. A server years behind can have
// thousands; past this the report says how many were left out.
const maxReportedUpdates = 3000

// PackageOrders is what the control plane says about packages on a
// heartbeat reply.
type PackageOrders struct {
	// Check is whether to look for updates every six hours. Off when the
	// console's policy for this server is off, and absent from a control
	// plane older than package updates, which leaves the agent not looking.
	Check bool `json:"check"`
	// CheckID asks for a check now; the agent reports it back once done.
	CheckID string `json:"check_id,omitempty"`
	// Run is an install the console asked for and the agent has not
	// finished.
	Run *PackageRunRequest `json:"run,omitempty"`
}

// Package run modes.
const (
	PackagesAll      = "all"
	PackagesSecurity = "security"
	PackagesSelected = "selected"
	// PackagesInstall and PackagesRemove install or remove what the console
	// previewed (software_apply.go).
	PackagesInstall = "install"
	PackagesRemove  = "remove"
	// PackagesScript runs a reviewed install script (software_script.go).
	PackagesScript = "script"
	// PackagesFileInstall installs an MSI or EXE from the library (Windows).
	PackagesFileInstall = "file_install"
	// PackagesReboot installs nothing and reboots: for a server that says
	// it needs a reboot once the updates are in.
	PackagesReboot = "reboot"
	// PackagesRelease upgrades the operating system to its next major
	// release (packages_release.go): Expect names the release a person
	// said yes to, and the run stops if the server now offers another.
	PackagesRelease = "release_upgrade"
	// PackagesPrepareRabbitMQ readies RabbitMQ for the next Ubuntu release,
	// as Ubuntu's upgrader requires (packages_rabbitmq.go).
	PackagesPrepareRabbitMQ = "prepare_rabbitmq"
	// PackagesPostgresUpgrade moves a PostgreSQL cluster to a newer major
	// version, keeping the old one stopped beside it; Expect is
	// "17/main:19" (packages_postgres_apply.go).
	PackagesPostgresUpgrade = "postgres_upgrade"
	// PackagesPostgresDropOld drops the stopped cluster an upgrade left and
	// removes its version's server packages; Expect is "17/main".
	PackagesPostgresDropOld = "postgres_drop_old"
	// PackagesAptSourcesFix moves aside files apt ignores and points
	// apt.postgresql.org at this release; Expect is the fingerprint the
	// console showed (packages_aptsources.go).
	PackagesAptSourcesFix = "apt_sources_fix"
	// PackagesPostgresReindex rebuilds a cluster's indexes after the
	// system's collation version changed, then records the new version;
	// Expect is "17/main" (packages_postgres_collation.go).
	PackagesPostgresReindex = "postgres_reindex"
)

// PackageRunRequest is an install the console asked for.
type PackageRunRequest struct {
	ID string `json:"id"`
	// Mode is all, security or selected.
	Mode string `json:"mode"`
	// Packages are the names to upgrade, for selected.
	Packages []string `json:"packages,omitempty"`
	// Holds are globs never upgraded, whatever the mode.
	Holds []string `json:"holds,omitempty"`
	// Reboot is "if_needed" to reboot when the server asks for one after
	// the install, else "never".
	Reboot string `json:"reboot,omitempty"`
	// Items, Purge, StartServices and Expect are for install and remove:
	// what to install or remove, whether to delete configuration too,
	// whether to start the services new packages bring, and the hash of the
	// preview a person said yes to. The run stops when the server's own
	// simulation no longer matches it.
	Items         []tunnel.SoftwareItem `json:"items,omitempty"`
	Purge         bool                  `json:"purge,omitempty"`
	StartServices bool                  `json:"start_services,omitempty"`
	Expect        string                `json:"expect,omitempty"`
	// DeleteData is a removal deleting the data folders of the database
	// and broker servers it removes, as its preview listed them.
	DeleteData bool `json:"delete_data,omitempty"`
	// Script is a reviewed script to run, for mode script.
	Script *ScriptOrder `json:"script,omitempty"`
	// App is an app to change on an Android device, for the app_* modes
	// (android_install.go).
	App *AppOrder `json:"app,omitempty"`
	// File is the library file of a file_install run.
	File *FileOrder `json:"file,omitempty"`
}

// Package run states.
const (
	RunStarting    = "starting"
	RunRunning     = "running"
	RunRebooting   = "rebooting"
	RunDone        = "done"
	RunFailed      = "failed"
	RunInterrupted = "interrupted"
)

// PackageChange is one package a run upgraded.
type PackageChange struct {
	Name string `json:"name"`
	From string `json:"from,omitempty"`
	To   string `json:"to"`
}

// PackageRunStatus is what the agent says about a run, on every heartbeat
// until the console has it.
type PackageRunStatus struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// Step is what the helper is doing: refresh, install, services, reboot.
	Step    string `json:"step,omitempty"`
	Message string `json:"message,omitempty"`
	// Planned is how many packages the run means to upgrade.
	Planned   int             `json:"planned,omitempty"`
	Upgraded  []PackageChange `json:"upgraded,omitempty"`
	Restarted []string        `json:"restarted,omitempty"`
	// Started are the services an install started, for install runs.
	Started []string `json:"started,omitempty"`
	// Script is what changed while a script ran, for mode script.
	Script *tunnel.ScriptReport `json:"script,omitempty"`
	// RebootRequired is the server still wanting a reboot when the run
	// ended without one.
	RebootRequired bool `json:"reboot_required,omitempty"`
	Rebooted       bool `json:"rebooted,omitempty"`
	// Release is the upgrade a release_upgrade run is making: from which
	// release to which. The agent that comes back after the reboot checks
	// the server is on To before it calls the run done.
	Release *ReleaseChange `json:"release,omitempty"`
	// Outcome is how a run that ended badly is to be read: whether the
	// server changed, why it stopped, what to do. Absent on runs that went
	// well and from older agents.
	Outcome *RunOutcome `json:"outcome,omitempty"`
	// Steps are when the run reached each step.
	Steps []RunStep `json:"steps,omitempty"`
	// Log is the end of what the package manager printed.
	Log        string    `json:"log,omitempty"`
	Unit       string    `json:"unit,omitempty"`
	BootID     string    `json:"boot_id,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	At         time.Time `json:"at"`
}

// Finished reports whether the run has reached an end.
func (s PackageRunStatus) Finished() bool {
	switch s.State {
	case RunDone, RunFailed, RunInterrupted:
		return true
	}
	return false
}

// PackagePlan is what the helper is handed.
type PackagePlan struct {
	PackageRunRequest
	StateDir string `json:"state_dir"`
	Unit     string `json:"unit"`
}

const (
	packagesDir        = "packages"
	packagesReportFile = "packages.json"
	packagesRunFile    = "packages-run.json"
	// packageCheckEvery is how often the agent looks for updates.
	packageCheckEvery = 6 * time.Hour
	// packageCheckRetry is how soon a failed check is tried again.
	packageCheckRetry = 30 * time.Minute
	// maxRunLog bounds the output kept with a run.
	maxRunLog = 48 << 10
	// packageCheckTimeout and packageRunTimeout bound the helper.
	packageCheckTimeout = 15 * time.Minute
	packageRunTimeout   = 2 * time.Hour
)

var reRunID = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// packagePlatform is the part of packages that depends on the host.
type packagePlatform interface {
	// supported says why this server cannot be updated from the console,
	// or "" when it can.
	supported() string
	// check runs the helper's check and returns its report.
	check(ctx context.Context) (PackageReport, error)
	// launch starts the helper for a run, in a unit named unit, and
	// returns without waiting for it.
	launch(ctx context.Context, planPath, unit string) error
	// active reports whether the helper's unit is still running.
	active(unit string) bool
	// repair finishes what an interrupted run left half done.
	repair(ctx context.Context) error
	// bootID names this boot.
	bootID() string
}

// Packages is the daemon's half of package updates.
type Packages struct {
	StateDir string
	Log      *slog.Logger
	// Changed is called when there is something new to report, so it
	// reaches the console without waiting for the next heartbeat.
	Changed func()
	// RunEnded is called once when a run finishes, so what the run changed
	// about the host, such as its OS after a release upgrade, is looked at
	// again without waiting for the next facts pass.
	RunEnded func()
	// Fetch downloads a library file for a file_install run, on the
	// agent's credential.
	Fetch AppFetch
	// Busy is whether the agent itself is updating: no run starts then.
	Busy func() bool

	platform packagePlatform
	now      func() time.Time

	mu         sync.Mutex
	enabled    bool
	report     *PackageReport
	sent       time.Time // CheckedAt of the report last delivered
	checking   bool
	lastTry    time.Time
	checkID    string // asked by the console, not yet answered
	checkDone  string // answered, to report
	answered   string // the last check id answered, never run again
	run        PackageRunStatus
	runLoaded  bool
	repairing  bool
	lastChange time.Time
}

// NewPackages builds the daemon's half for this host. executable is the
// agent binary the helper runs from.
func NewPackages(stateDir, executable string, log *slog.Logger) *Packages {
	if log == nil {
		log = slog.Default()
	}
	return &Packages{StateDir: stateDir, Log: log,
		platform: hostPackagePlatform(executable, stateDir), now: time.Now}
}

// fetchThenLaunch downloads a library file and starts the run with it.
func (p *Packages) fetchThenLaunch(ctx context.Context, req PackageRunRequest, plan PackagePlan, planPath, dir string) {
	fctx, cancel := context.WithTimeout(ctx, packageRunTimeout)
	path, err := fetchLibraryFile(fctx, p.Fetch, dir, req.ID, req.File)
	cancel()
	ended := false
	defer func() {
		if ended {
			p.changed()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run.ID != req.ID || p.run.Finished() {
		if path != "" {
			_ = os.Remove(path)
		}
		return
	}
	st := p.run
	fail := func(msg string) {
		st.State, st.Message, st.FinishedAt, st.Unit = RunFailed, msg, p.now().UTC(), ""
		st.At = st.FinishedAt
		p.setRunLocked(st)
		ended = true
	}
	if err != nil {
		_ = os.Remove(planPath)
		fail(err.Error())
		return
	}
	f := *req.File
	f.LocalPath = path
	plan.File = &f
	if err := writeFileAtomic(planPath, mustJSON(plan), 0o600); err != nil {
		_ = os.Remove(path)
		fail("cannot prepare the run: " + err.Error())
		return
	}
	st.Step, st.Message, st.Unit, st.At = "starting", "starting", plan.Unit, p.now().UTC()
	p.setRunLocked(st)
	if err := p.platform.launch(ctx, planPath, plan.Unit); err != nil {
		_ = os.Remove(path)
		fail("cannot start the install: " + err.Error())
		return
	}
	p.Log.Info("packages: run started", "id", req.ID, "mode", req.Mode, "unit", plan.Unit)
}

// PackageBeat is what rides the heartbeat.
type PackageBeat struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	// Report is sent when it is newer than the last one delivered.
	Report *PackageReport `json:"report,omitempty"`
	// CheckID is a check the console asked for that has finished.
	CheckID string `json:"check_id,omitempty"`
	// Checking is a check under way.
	Checking bool              `json:"checking,omitempty"`
	Run      *PackageRunStatus `json:"run,omitempty"`
	// Installs are the software run modes a server that cannot be updated
	// from the console can still do (a Windows server: remove, script,
	// file_install). Empty where updates are supported, which can do all of
	// them, or none.
	Installs []string `json:"installs,omitempty"`
	// Reboot says this agent does a reboot-only run, so the console offers
	// one. An older agent leaves it out and is never sent one.
	Reboot bool `json:"reboot,omitempty"`
	// ReleaseUpgrade says this agent upgrades the operating system to its
	// next release, so the console offers it. An older agent leaves it out
	// and is never sent one.
	ReleaseUpgrade bool `json:"release_upgrade,omitempty"`
}

// installer is a platform that installs software though it does not update
// the operating system.
type installer interface {
	installs() []string
}

// modeSupported says why this host cannot do a run of mode, "" when it can.
func (p *Packages) modeSupported(mode string) string {
	reason := p.platform.supported()
	if reason == "" {
		return ""
	}
	if in, ok := p.platform.(installer); ok {
		for _, m := range in.installs() {
			if m == mode {
				return ""
			}
		}
	}
	return reason
}

// Beat is what to put on the next heartbeat.
func (p *Packages) Beat() PackageBeat {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadLocked()
	b := PackageBeat{Checking: p.checking, CheckID: p.checkDone}
	if reason := p.platform.supported(); reason != "" {
		b.Reason = reason
	} else {
		b.Supported = true
	}
	if in, ok := p.platform.(installer); ok && !b.Supported {
		b.Installs = in.installs()
	}
	b.Reboot = b.Supported
	b.ReleaseUpgrade = b.Supported
	if p.report != nil && p.report.CheckedAt.After(p.sent) {
		r := *p.report
		b.Report = &r
	}
	if p.run.ID != "" {
		r := p.run
		b.Run = &r
	}
	return b
}

// Delivered says a heartbeat carrying b reached the control plane.
func (p *Packages) Delivered(b PackageBeat) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b.Report != nil && b.Report.CheckedAt.After(p.sent) {
		p.sent = b.Report.CheckedAt
	}
	if b.CheckID != "" && b.CheckID == p.checkDone {
		p.checkDone = ""
	}
}

// Handle acts on what the control plane said on a heartbeat reply. o is
// nil from a control plane older than package updates.
func (p *Packages) Handle(ctx context.Context, o *PackageOrders) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadLocked()
	if o == nil {
		p.enabled = false
		return
	}
	p.enabled = o.Check
	if o.CheckID != "" && o.CheckID != p.checkID && o.CheckID != p.checkDone && o.CheckID != p.answered {
		p.checkID = o.CheckID
	}
	if o.Run != nil {
		p.startLocked(ctx, *o.Run)
	}
}

// startLocked starts a run the console asked for, once.
func (p *Packages) startLocked(ctx context.Context, req PackageRunRequest) {
	if req.ID == p.run.ID {
		return // working on it, or finished and waiting to be heard
	}
	now := p.now().UTC()
	st := PackageRunStatus{ID: req.ID, StartedAt: now, At: now}
	fail := func(msg string) {
		st.State, st.Message, st.FinishedAt = RunFailed, msg, now
		p.setRunLocked(st)
	}
	if !reRunID.MatchString(req.ID) {
		p.Log.Error("packages: refusing a run with a malformed id")
		return
	}
	if p.run.ID != "" && !p.run.Finished() {
		// One run at a time. The console sends the next only once this
		// one is reported; this is a second line of defence. The new one
		// is left unanswered rather than failed, which would forget the
		// run still going: it is started on a later heartbeat, once this
		// one has ended.
		p.Log.Warn("packages: a run was asked for while another is going; it waits",
			"going", p.run.ID, "asked", req.ID)
		return
	}
	if reason := p.modeSupported(req.Mode); reason != "" {
		fail(reason)
		return
	}
	switch req.Mode {
	case PackagesAll, PackagesSecurity, PackagesReboot, PackagesPrepareRabbitMQ:
	case PackagesPostgresUpgrade, PackagesPostgresDropOld, PackagesAptSourcesFix, PackagesPostgresReindex:
		if !validPostgresExpect(req.Mode, req.Expect) {
			fail("the run does not say what it was approved for")
			return
		}
	case PackagesRelease:
		if !reOSVersion.MatchString(req.Expect) {
			fail("the run does not say which release it was approved for")
			return
		}
	case PackagesSelected:
		if len(req.Packages) == 0 {
			fail("no packages were named")
			return
		}
		for _, n := range req.Packages {
			if !rePackageName.MatchString(n) {
				fail(fmt.Sprintf("%q is not a package name", n))
				return
			}
		}
	case PackagesInstall, PackagesRemove:
		if err := tunnel.ValidateDeleteData(req.Mode, req.DeleteData); err != nil {
			fail(err.Error())
			return
		}
		if err := tunnel.ValidateSoftwareChange(req.Mode, req.Items, req.Purge); err != nil {
			fail(err.Error())
			return
		}
		if !reHash.MatchString(req.Expect) {
			fail("the run does not say which preview it was approved from")
			return
		}
	case PackagesScript:
		if err := req.Script.validate(); err != nil {
			fail(err.Error())
			return
		}
	case PackagesFileInstall:
		if err := req.File.validate(); err != nil {
			fail(err.Error())
			return
		}
		req.File.LocalPath = ""
	default:
		fail(fmt.Sprintf("%q is not a way to update", req.Mode))
		return
	}
	for _, h := range req.Holds {
		if !reHoldGlob.MatchString(h) {
			fail(fmt.Sprintf("%q is not a package name or pattern", h))
			return
		}
	}
	if p.Busy != nil && p.Busy() {
		fail("the agent is updating itself; ask again once it is back")
		return
	}
	dir := filepath.Join(p.StateDir, packagesDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail("cannot prepare the run: " + err.Error())
		return
	}
	short := strings.ReplaceAll(req.ID, "-", "")
	if len(short) > 12 {
		short = short[:12]
	}
	unit := "argus-packages-" + short
	plan := PackagePlan{PackageRunRequest: req, StateDir: p.StateDir, Unit: unit}
	planPath := filepath.Join(dir, "plan-"+req.ID+".json")
	if err := writeFileAtomic(planPath, mustJSON(plan), 0o600); err != nil {
		fail("cannot prepare the run: " + err.Error())
		return
	}
	st.State, st.Step, st.Message, st.Unit, st.BootID = RunStarting, "starting", "starting", unit, p.platform.bootID()
	if req.Mode == PackagesFileInstall {
		// The helper never talks to the control plane: the daemon fetches
		// the file first, then starts it.
		// No unit yet, so nothing calls the run interrupted while it downloads.
		st.Step, st.Message, st.Unit = "download", fmt.Sprintf("downloading %s (%d MB)", req.File.Name, (req.File.Size+1<<20-1)>>20), ""
		p.setRunLocked(st)
		go p.fetchThenLaunch(ctx, req, plan, planPath, dir)
		return
	}
	p.setRunLocked(st)
	if err := p.platform.launch(ctx, planPath, unit); err != nil {
		st.Unit = ""
		fail("cannot start the update: " + err.Error())
		return
	}
	p.Log.Info("packages: run started", "id", req.ID, "mode", req.Mode, "unit", unit)
}

// rePackageName is a package name as apt, dnf and zypper spell them, with
// an optional architecture.
var rePackageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:~-]{0,199}$`)

// reHash is a preview's hash: SHA-256 in hex.
var reHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// reHoldGlob is a package name with * and ? allowed.
var reHoldGlob = regexp.MustCompile(`^[A-Za-z0-9*?][A-Za-z0-9+._:~*?-]{0,199}$`)

func (p *Packages) setRunLocked(st PackageRunStatus) {
	p.run = st
	if err := writeFileAtomic(filepath.Join(p.StateDir, packagesRunFile), mustJSON(st), 0o600); err != nil {
		p.Log.Error("packages: cannot keep the run's state", "error", err)
	}
	p.lastChange = p.now()
}

// loadLocked reads what an earlier agent left: the last report and the
// last run, so neither is lost to a restart.
func (p *Packages) loadLocked() {
	if p.runLoaded {
		return
	}
	p.runLoaded = true
	if b, err := os.ReadFile(filepath.Join(p.StateDir, packagesRunFile)); err == nil {
		var st PackageRunStatus
		if json.Unmarshal(b, &st) == nil {
			// A download the agent was doing when it stopped: nothing started.
			if st.State == RunStarting && st.Step == "download" && st.Unit == "" {
				now := p.now().UTC()
				st.State, st.Message, st.FinishedAt, st.At = RunInterrupted,
					"the agent restarted while it downloaded the file; nothing was installed", now, now
			}
			p.run = st
		}
	}
	if b, err := os.ReadFile(filepath.Join(p.StateDir, packagesReportFile)); err == nil {
		var r PackageReport
		if json.Unmarshal(b, &r) == nil {
			p.report = &r
		}
	}
}

// Watch follows a run the helper is doing and checks for updates when it
// is time. It returns when ctx ends.
func (p *Packages) Watch(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		p.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tick is one look: at the run, then at whether to check.
func (p *Packages) tick(ctx context.Context) {
	if p.followRun(ctx) {
		p.changed()
		p.mu.Lock()
		ended := p.run.Finished()
		p.mu.Unlock()
		if ended && p.RunEnded != nil {
			p.RunEnded()
		}
	}
	p.maybeCheck(ctx)
}

func (p *Packages) changed() {
	if p.Changed != nil {
		p.Changed()
	}
}

// followRun reads the run's state from the helper's file, and settles a
// run whose helper is gone. It reports whether anything changed.
func (p *Packages) followRun(ctx context.Context) bool {
	p.mu.Lock()
	p.loadLocked()
	cur := p.run
	p.mu.Unlock()
	if cur.ID == "" || cur.Finished() {
		return false
	}
	b, err := os.ReadFile(filepath.Join(p.StateDir, packagesRunFile))
	if err != nil {
		return false
	}
	var disk PackageRunStatus
	if json.Unmarshal(b, &disk) != nil || disk.ID != cur.ID {
		return false
	}
	if !disk.Finished() && disk.Unit != "" && !p.platform.active(disk.Unit) &&
		p.now().Sub(disk.StartedAt) > 10*time.Second {
		if pid := releaseUpgraderAlive(); disk.Release != nil && pid != "" {
			// The helper is gone but the upgrader it started is not: the
			// upgrade is still going, and ends when it does.
			disk.Message = "the upgrade to " + disk.Release.ToName + " is still going (process " + pid +
				"), without the agent's helper; do not reboot. Its progress is in " + disk.Release.logFile()
			if p.run.Message != disk.Message {
				disk.At = p.now().UTC()
			} else {
				disk.At = p.run.At
			}
		} else {
			disk = p.settle(ctx, disk)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if disk.At.Equal(p.run.At) && disk.State == p.run.State && len(disk.Log) == len(p.run.Log) {
		return false
	}
	// Report progress at most every three seconds; an end at once.
	if !disk.Finished() && p.now().Sub(p.lastChange) < 3*time.Second {
		p.run = disk
		return false
	}
	p.run = disk
	p.lastChange = p.now()
	if disk.Finished() || disk.State == RunRebooting {
		// The helper listed what is still waiting once it was done.
		if b, err := os.ReadFile(filepath.Join(p.StateDir, packagesReportFile)); err == nil {
			var r PackageReport
			if json.Unmarshal(b, &r) == nil && (p.report == nil || r.CheckedAt.After(p.report.CheckedAt)) {
				p.report = &r
			}
		}
	}
	return true
}

// settle ends a run whose helper is no longer running without having said
// how it ended.
func (p *Packages) settle(ctx context.Context, st PackageRunStatus) PackageRunStatus {
	now := p.now().UTC()
	st.At, st.FinishedAt = now, now
	rebooted := st.BootID != "" && st.BootID != p.platform.bootID()
	switch {
	case st.State == RunRebooting && rebooted && st.Release != nil:
		p.settleRelease(ctx, &st)
		p.askCheckAfter(st.ID)
	case st.State == RunRebooting && st.Release != nil:
		st.State, st.Step, st.RebootRequired = RunDone, "", true
		st.Message = st.Release.notRebooted()
	case st.State == RunRebooting && rebooted:
		st.State, st.Rebooted, st.RebootRequired, st.Step = RunDone, true, false, ""
		st.Message = "installed, and the server rebooted"
		if len(st.Upgraded) == 0 {
			st.Message = "the server rebooted"
		}
		// What waits for a reboot is gone now: look again, so the console
		// stops saying one is needed.
		p.askCheckAfter(st.ID)
	case st.State == RunRebooting:
		st.State, st.Step = RunDone, ""
		st.RebootRequired = true
		st.Message = "installed; the reboot did not happen, so the server still needs one"
		if len(st.Upgraded) == 0 {
			st.Message = "the reboot did not happen, so the server still needs one"
		}
	case st.Release != nil && versionIs(osRelease()["VERSION_ID"], st.Release.To) &&
		(!rebooted || releaseToolDone(p.StateDir, st.ID)):
		// The helper went before it said how the upgrade ended, but the
		// server is on the new release: the upgrade got there. Across a
		// reboot that needs the tool's own word as well: a server that lost
		// power part way through already has the new os-release, and is
		// part way between releases (releaseToolDoneFile). Without a
		// reboot the repair below finishes whatever is left, and the
		// unfinished-package guard holds the reboot until it has.
		if rebooted {
			p.settleRelease(ctx, &st)
		} else {
			p.settleReleaseUnrebooted(ctx, &st)
		}
		p.askCheckAfter(st.ID)
	default:
		st.State, st.Step = RunInterrupted, ""
		why := "the update stopped before it finished"
		if rebooted {
			why = "the server restarted while it was updating"
		}
		if st.Release != nil {
			why = "the upgrade to " + st.Release.ToName + " stopped before it finished, so the server may be part way " +
				"between releases; look at " + st.Release.logFile() + " before anything else"
			if rebooted {
				why = "the server restarted during the upgrade to " + st.Release.ToName + ", so it may be part way " +
					"between releases; look at " + st.Release.logFile() + " before anything else"
			}
		}
		if err := p.platform.repair(ctx); err != nil {
			st.Message = why + "; finishing what the package manager left half done failed: " + err.Error() +
				". Run `dpkg --configure -a` (or your distribution's equivalent) on the server"
		} else {
			st.Message = why + ". What the package manager left half done was finished; " +
				"the packages still waiting are listed again"
		}
		p.askCheckAfter(st.ID)
	}
	if err := writeFileAtomic(filepath.Join(p.StateDir, packagesRunFile), mustJSON(st), 0o600); err != nil {
		p.Log.Error("packages: cannot keep the run's state", "error", err)
	}
	p.Log.Warn("packages: run settled without its helper", "id", st.ID, "state", st.State, "message", st.Message)
	return st
}

// askCheckAfter looks for updates again once a run has ended, unless the
// console already asked for a look.
func (p *Packages) askCheckAfter(id string) {
	p.mu.Lock()
	if p.checkID == "" {
		p.checkID = "after-" + id
	}
	p.mu.Unlock()
}

// maybeCheck looks for updates when the console asked for it now, or when
// it is time and the console wants the agent looking.
func (p *Packages) maybeCheck(ctx context.Context) {
	p.mu.Lock()
	running := p.run.ID != "" && !p.run.Finished()
	due := p.enabled && (p.report == nil || p.now().Sub(p.report.CheckedAt) >= packageCheckEvery)
	if p.report != nil && p.report.Error != "" && p.enabled {
		due = p.now().Sub(p.lastTry) >= packageCheckRetry
	} else if due && p.now().Sub(p.lastTry) < packageCheckRetry {
		due = false
	}
	asked := p.checkID
	if p.checking || running || (!due && asked == "") || p.platform.supported() != "" {
		if asked != "" && p.platform.supported() != "" {
			// Nothing to look with: answer so the console stops asking.
			p.checkDone, p.checkID, p.answered = asked, "", asked
		}
		p.mu.Unlock()
		return
	}
	p.checking, p.lastTry = true, p.now()
	p.mu.Unlock()
	p.changed()

	cctx, cancel := context.WithTimeout(ctx, packageCheckTimeout)
	r, err := p.platform.check(cctx)
	cancel()
	if err == nil && r.Error != "" {
		// The check failed but says what can be put right (a country
		// mirror gone): keep that, with what the last good check found.
		prev := PackageReport{Supported: true, Manager: r.Manager, UTCOffsetMinutes: r.UTCOffsetMinutes,
			Updates: []PackageUpdate{}}
		p.mu.Lock()
		if p.report != nil {
			prev = *p.report
		}
		p.mu.Unlock()
		prev.Error, prev.CheckedAt, prev.AptSources, prev.AptStopped = r.Error, r.CheckedAt, r.AptSources, r.AptStopped
		r = prev
		p.Log.Warn("packages: check failed", "error", r.Error)
	}

	p.mu.Lock()
	p.checking = false
	if err != nil {
		// Keep what the last good check found, and say this one failed.
		prev := PackageReport{Supported: true}
		if p.report != nil {
			prev = *p.report
		}
		prev.Error = err.Error()
		prev.CheckedAt = p.now().UTC()
		r = prev
		p.Log.Warn("packages: check failed", "error", err)
	}
	if r.Manager == "apt" {
		// A file the country mirror refused during an upgrade: apt-get
		// update reads the mirror fine, so only what the run kept says so
		// (packages_mirror_refused.go).
		r.AptSources = withRefusedMirror(p.StateDir, p.now(), r.AptSources)
	}
	p.report = &r
	if err := writeFileAtomic(filepath.Join(p.StateDir, packagesReportFile), mustJSON(r), 0o600); err != nil {
		p.Log.Error("packages: cannot keep the report", "error", err)
	}
	if asked != "" && p.checkID == asked {
		p.checkDone, p.checkID, p.answered = asked, "", asked
	}
	p.mu.Unlock()
	p.changed()
}

// errNoManager is a server with no package manager Argus knows.
var errNoManager = errors.New("this server has no package manager Argus knows (apt, dnf, yum or zypper)")
