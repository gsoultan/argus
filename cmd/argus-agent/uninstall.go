package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xterm "golang.org/x/term"

	"github.com/gsoultan/argus/internal/agent"
	"github.com/gsoultan/argus/internal/agent/reporter"
)

/*
Taking the agent off a server.

	stop the service ─▶ ship what is still queued ─▶ take out the sshd hook
	      ─▶ lock the accounts it made ─▶ undo the policy it set
	      ─▶ revoke this host's credential ─▶ delete it ─▶ unregister the service

The order is the point. The service stops first so it seals every open
recording and nothing new is queued behind the flush. Anything that has not
reached the control plane stops the uninstall and the agent is started again,
because after the credential is revoked nothing here can ship it. The sshd hook
goes before anything that cannot be undone: a ForceCommand left pointing at a
binary that is about to be removed refuses every SSH login, and the machine's
own console becomes the only way back in.

The accounts the agent made (personal accounts, and login accounts an admin
made from the console) are locked, not deleted, and the sudo it gave them is
taken back. Left open, each kept a key that let someone in with nobody
recording, and a NOPASSWD rule nothing would rewrite again. Their homes stay.
--keep-accounts leaves them as they are, for a host that is moving to being
managed some other way.

Recordings, the local session log and the report spool stay where they are.
Removing the software must never destroy the evidence it produced -- that is
what someone covering their tracks would reach for -- so deleting them is left
to a person, deliberately, with the path printed.
*/

// secretStateFiles are what an uninstall deletes from the state directory;
// see agent.SecretStateFiles.
var secretStateFiles = agent.SecretStateFiles

// personalSudoers is the drop-in that gives sudo to the accounts the agent
// made.
const personalSudoers = "/etc/sudoers.d/argus-personal"

// hostProvisioner is the account keeper for a pass run here, as root and
// outside any sandbox: the uninstall command, or the package's removal.
func hostProvisioner(log *slog.Logger) *agent.Provisioner {
	return &agent.Provisioner{
		Sudoers: personalSudoers,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		Log: log,
	}
}

// lockAccounts locks every account p made and takes back their sudo. notes
// are what was done, left what a person still has to do.
func lockAccounts(ctx context.Context, p *agent.Provisioner) (notes, left []string) {
	for _, st := range p.LockAll(ctx) {
		switch st.State {
		case "locked":
			notes = append(notes, "locked "+st.Name+" (its home is kept; usermod --unlock "+
				"--expiredate '' "+st.Name+" opens it again)")
		case "failed":
			left = append(left, "Lock "+st.Name+", an account Argus made: "+st.Detail+".")
		}
	}
	if !fileGone(p.Sudoers) {
		left = append(left, "Delete "+p.Sudoers+": it gives sudo to accounts Argus made.")
	} else if len(notes) > 0 {
		notes = append(notes, "took back the sudo Argus gave them")
	}
	return notes, left
}

func fileGone(path string) bool {
	if path == "" {
		return true
	}
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// managedSet is the accounts the agent made, as a set, for leaving them out
// of the ways in that survive an uninstall that is about to lock them.
func managedSet(p *agent.Provisioner) map[string]bool {
	names, err := p.Managed()
	if err != nil {
		return nil
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

func runUninstall(args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	stateDir := fs.String("state", agent.DefaultStateDir, "the agent's state directory")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	force := fs.Bool("force", false,
		"uninstall even when recordings or reports have not reached the control plane "+
			"(they stay on this host), or when nobody could log in over SSH afterwards")
	keepAccounts := fs.Bool("keep-accounts", false,
		"leave the accounts Argus made on this host, and their sudo, as they are")
	fromPackage := fs.Bool("from-package", false,
		"run by the package's removal, which takes the program away itself")
	_ = fs.Parse(args)

	if !isPrivileged() {
		fmt.Fprintln(os.Stderr, "argus-agent uninstall: run as "+privilegedName)
		return 1
	}
	enr, err := agent.LoadEnrollment(*stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "argus-agent uninstall: the enrollment could not be read: %v\n", err)
		return 1
	}
	hostname, _ := os.Hostname()
	if enr != nil {
		hostname = enr.Hostname
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	accounts := hostProvisioner(log)
	// The accounts about to be locked are no way in afterwards.
	var locking map[string]bool
	if !*keepAccounts {
		locking = managedSet(accounts)
	}
	// Before anything changes: once the agent is gone, plain SSH is how people
	// get in, and a host where nobody can is one only its console reaches.
	ways, known := remainingSSHWaysIn(locking)
	if known && len(ways) == 0 && !*force {
		fmt.Fprintln(os.Stderr, "argus-agent uninstall: once the agent is gone nobody could "+
			"log in to this host over SSH: no account has a key in authorized_keys and "+
			"password logins are off. Add a key for an account (or turn on "+
			"PasswordAuthentication), then run this again, or pass --force to uninstall "+
			"anyway. Nothing was changed.")
		return 1
	}
	if !*yes && !confirm(hostname, enr, ways, len(locking)) {
		fmt.Fprintln(os.Stderr, "argus-agent uninstall: nothing was changed")
		return 1
	}

	step("stopping the agent, so it seals its open recordings")
	if err := stopAgent(); err != nil {
		fmt.Fprintf(os.Stderr, "argus-agent uninstall: the agent did not stop: %v\n", err)
		return 1
	}
	// From here on, a refusal puts the host back as it was.
	abort := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "argus-agent uninstall: "+format+"\n", a...)
		if err := startAgent(); err != nil {
			fmt.Fprintf(os.Stderr, "the agent could not be started again either: %v\n"+
				"start it with: %s\n", err, startHint)
		} else {
			fmt.Fprintln(os.Stderr, "the agent has been started again; nothing was removed")
		}
		return 1
	}

	var rep *reporter.Client
	if enr != nil {
		tlsCfg, err := enr.TLS()
		if err != nil {
			return abort("the enrollment's TLS configuration failed: %v", err)
		}
		rep = reporter.NewWithTLS(enr.ControlURL, enr.Credential,
			filepath.Join(*stateDir, "report-spool.jsonl"), tlsCfg, log)
		// A clone uninstalling itself must not revoke the original's
		// credential, so it says which machine is asking.
		rep.Machine = agent.MachineFingerprint()
		step("shipping what has not reached the control plane yet")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		rep.Drain(ctx)
		recordings := agent.NewUploads(*stateDir, rep, log).Pass(ctx)
		cancel()
		if reports := rep.Spooled(); (reports > 0 || recordings > 0) && !*force {
			return abort("%d recording(s) and %d report(s) have not reached the control "+
				"plane at %s, and once this host's credential is revoked nothing can send "+
				"them. Fix the connection and run this again, or pass --force to leave them "+
				"on this host only.", recordings, reports, enr.ControlURL)
		} else if reports > 0 || recordings > 0 {
			warn("%d recording(s) and %d report(s) never reached the control plane; "+
				"they stay in %s", recordings, reports, *stateDir)
		}
	}

	step("taking the agent out of sshd's configuration")
	hooks, left, err := removeSSHDHook()
	if err != nil {
		return abort("%v", err)
	}
	for _, h := range hooks {
		fmt.Println("  " + h)
	}

	// The agent kept these accounts; with it gone nothing would. Locked
	// rather than deleted, so this can still be walked back by hand.
	if !*keepAccounts && len(locking) > 0 {
		step("locking the accounts Argus made on this host")
		notes, more := lockAccounts(context.Background(), accounts)
		for _, n := range notes {
			fmt.Println("  " + n)
		}
		left = append(left, more...)
	} else if *keepAccounts && len(managedSet(accounts)) > 0 {
		left = append(left, "The accounts Argus made are still open (--keep-accounts), "+
			"and nothing manages their keys or sudo now.")
	}
	step("putting back the settings the agent changed")
	notes, more := undoHostChanges()
	for _, n := range notes {
		fmt.Println("  " + n)
	}
	left = append(left, more...)

	// Nothing below can be undone, and nothing below stops the uninstall.
	if rep != nil {
		step("revoking this host's credential")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := rep.Deregister(ctx, map[string]string{"hostname": hostname, "ran_by": ranBy()})
		cancel()
		if err != nil {
			warn("the control plane could not be told (%v)", err)
			left = append(left, "Revoke "+hostname+" in the console, under Servers > Add a "+
				"server > Enrolled agents: the control plane still lists it as enrolled.")
		}
	}

	step("deleting the credential and the agent's working state")
	for _, name := range secretStateFiles {
		p := filepath.Join(*stateDir, name)
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			warn("%s could not be deleted: %v", p, err)
			left = append(left, "Delete "+p+".")
		}
	}

	step("unregistering the service")
	more, err = removeAgentService(*fromPackage)
	if err != nil {
		warn("%v", err)
	}
	left = append(left, more...)

	fmt.Printf("\nargus-agent is uninstalled from %s.\n", hostname)
	if len(ways) > 0 {
		fmt.Println("Plain SSH works for: " + strings.Join(ways, ", ") + ".")
	}
	fmt.Printf("\nKept, deliberately: recordings and the session log in %s.\n"+
		"Removing the software must never destroy the evidence it produced. Delete\n"+
		"them yourself once you are sure they are no longer needed.\n", *stateDir)
	if len(left) > 0 {
		fmt.Println("\nStill to do:")
		for _, l := range left {
			fmt.Println("  - " + l)
		}
	}
	return 0
}

// confirm asks the person at the terminal. Without one, --yes is required:
// a script that meant to uninstall says so.
func confirm(hostname string, enr *agent.Enrollment, ways []string, accounts int) bool {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintln(os.Stderr, "argus-agent uninstall: no terminal to confirm on; pass --yes")
		return false
	}
	fmt.Printf("This takes argus-agent off %s:\n", hostname)
	fmt.Println("  - sessions can no longer be opened to it from the console")
	if shimSupported {
		fmt.Println("  - direct SSH logins are no longer refused or recorded")
	}
	if enr != nil {
		fmt.Printf("  - its credential with %s is revoked\n", enr.ControlURL)
	}
	if accounts > 0 {
		fmt.Printf("  - the %d account(s) Argus made here are locked, and their sudo taken back "+
			"(homes are kept)\n", accounts)
	}
	if len(ways) > 0 {
		fmt.Println("Plain SSH will work for: " + strings.Join(ways, ", "))
	}
	fmt.Println("Recordings stay on this host.")
	fmt.Print("Uninstall? [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// ranBy is who asked, as far as this host can tell: the account sudo was run
// from, or the one running this. The control plane records it as the host's
// claim.
func ranBy() string {
	if u := os.Getenv("SUDO_USER"); u != "" {
		return u
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

func step(msg string) { fmt.Println("- " + msg) }

func warn(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "  warning: "+format+"\n", a...)
}

// selfUninstall is the agent taking itself off this host because its server
// was removed from Argus in the console. The same steps as `argus-agent
// uninstall`, in the same order, from inside the running daemon: out of sshd
// first, so plain SSH works whatever happens next, then the accounts it made,
// then what is still queued, then the credential, then the service.
//
// A step that fails leaves the rest for the next heartbeat that asks again,
// at most every ten minutes, rather than revoking a credential the agent may
// still need to finish.
type selfUninstall struct {
	stateDir string
	rep      *reporter.Client
	uploads  *agent.Uploads
	log      *slog.Logger
	// accounts is the daemon's own account keeper, which reaches outside its
	// sandbox to lock them. Nil where there is none.
	accounts *agent.Provisioner
	// The host-wide steps, replaced in tests: nil is the real one.
	sshdHook func() (notes, left []string, err error)
	waysIn   func(exclude map[string]bool) ([]string, bool)
	stopSelf func() error
	lockAll  func(ctx context.Context) (managed map[string]bool, notes, left []string)
	undo     func() (notes, left []string)

	mu      sync.Mutex
	running bool
	lastTry time.Time
	done    bool
	// begun is set once the uninstall has started: from then on the
	// heartbeat no longer makes or reopens accounts it is locking.
	begun atomic.Bool
}

// started reports whether the console's uninstall has begun on this host.
func (u *selfUninstall) started() bool { return u != nil && u.begun.Load() }

func (u *selfUninstall) start(ctx context.Context) {
	u.mu.Lock()
	if u.running || u.done || time.Since(u.lastTry) < 10*time.Minute {
		u.mu.Unlock()
		return
	}
	u.running, u.lastTry = true, time.Now()
	u.begun.Store(true)
	u.mu.Unlock()
	go func() {
		ok := u.run(ctx)
		u.mu.Lock()
		u.running, u.done = false, ok
		u.mu.Unlock()
	}()
}

func (u *selfUninstall) run(ctx context.Context) bool {
	log := u.log
	log.Warn("this server was removed from Argus; uninstalling the agent")

	hook, waysIn, stopSelf, lockAll, undo := removeSSHDHook, remainingSSHWaysIn, stopSelfForGood, u.lockHostAccounts, undoHostChanges
	if u.sshdHook != nil {
		hook, waysIn, stopSelf = u.sshdHook, u.waysIn, u.stopSelf
	}
	if u.lockAll != nil {
		lockAll = u.lockAll
	}
	if u.undo != nil {
		undo = u.undo
	}
	var managed map[string]bool
	if u.accounts != nil {
		managed = managedSet(u.accounts)
	}
	ways, known := waysIn(managed)
	notes, left, err := hook()
	if err != nil {
		log.Error("uninstall: sshd's configuration could not be changed; will try again", "error", err)
		return false
	}
	_, more, extra := lockAll(ctx)
	notes, left = append(notes, more...), append(left, extra...)
	more, extra = undo()
	notes, left = append(notes, more...), append(left, extra...)
	for _, n := range notes {
		log.Info("uninstall: " + n)
	}
	for _, l := range left {
		log.Error("uninstall: " + l)
	}

	if u.rep.Enabled() {
		u.rep.Drain(ctx)
		recordings := u.uploads.Pass(ctx)
		if reports := u.rep.Spooled(); reports > 0 || recordings > 0 {
			log.Warn("uninstall: some evidence never reached the control plane; it stays on this host",
				"recordings", recordings, "reports", reports, "dir", u.stateDir)
		}
		hostname, _ := os.Hostname()
		if enr, _ := agent.LoadEnrollment(u.stateDir); enr != nil {
			hostname = enr.Hostname
		}
		body := map[string]any{"hostname": hostname, "ran_by": "the Argus console (server removed)"}
		if known {
			if ways == nil {
				ways = []string{}
			}
			body["ssh_ways"] = ways
		}
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := u.rep.Deregister(dctx, body)
		cancel()
		if err != nil {
			log.Error("uninstall: the control plane could not be told; will try again", "error", err)
			return false
		}
	}

	for _, name := range secretStateFiles {
		p := filepath.Join(u.stateDir, name)
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Error("uninstall: could not delete "+p, "error", err)
		}
	}
	log.Warn("uninstalled: plain SSH works, the accounts Argus made are locked, the credential "+
		"is revoked, and the service is switched off; recordings stay on this host. The package "+
		"can be removed at any time.", "recordings", u.stateDir)
	if err := stopSelf(); err != nil {
		log.Error("uninstall: the service could not switch itself off", "error", err)
	}
	return true
}

// lockHostAccounts is the daemon's account keeper locking what it made.
func (u *selfUninstall) lockHostAccounts(ctx context.Context) (map[string]bool, []string, []string) {
	if u.accounts == nil {
		return nil, nil, nil
	}
	managed := managedSet(u.accounts)
	if len(managed) == 0 {
		return nil, nil, nil
	}
	notes, left := lockAccounts(ctx, u.accounts)
	return managed, notes, left
}
