// Command argus-agent runs on a managed host.
//
// It closes the gap the gateway cannot see: a session that never went through
// Argus. Someone holding a standing key who connects straight to sshd on port
// 22 is invisible to the gateway, because nothing crossed it. Only something on
// the host can observe that, which is what this is.
//
// Two modes:
//
//	argus-agent daemon    # runs as root: owns recordings, scans posture, heartbeats
//	argus-agent shim      # runs as the connecting user, invoked by sshd ForceCommand
//
// Plus four helpers:
//
//	argus-agent enroll    # exchange a token from the console for this host's credential
//	argus-agent scan      # one-shot posture report
//	argus-agent install   # print the sshd_config needed to enable recording
//	argus-agent uninstall # take the agent off this host, keeping its recordings
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gsoultan/argus/internal/agent"
	"github.com/gsoultan/argus/internal/agent/execlog"
	"github.com/gsoultan/argus/internal/agent/reporter"
	"github.com/gsoultan/argus/internal/logquiet"
	"github.com/gsoultan/argus/internal/tlsconfig"
	"github.com/gsoultan/argus/internal/tunnel"
)

var version = "dev"

func main() {
	if code, ok := runAsService(); ok {
		os.Exit(code)
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "daemon":
		os.Exit(runDaemon(os.Args[2:]))
	case "shim":
		os.Exit(runShim(os.Args[2:]))
	case "personal-apply":
		// Run by the daemon, outside its sandbox, to make personal accounts.
		os.Exit(agent.RunPersonalApply(os.Stdin, os.Stdout, os.Stderr))
	case "file-op":
		// Run by the files service as the account, one per operation.
		os.Exit(agent.RunFileOp(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "screen-helper":
		// Run by the daemon in the console's session, on Windows, to share
		// the screen: input on stdin, screen updates on stdout.
		os.Exit(agent.RunScreenHelper(os.Args[2:], os.Stdin, os.Stdout))
	case "pg-admin":
		// Run by the postgres service as the postgres account: one request
		// on stdin, one answer on stdout, over the local socket.
		os.Exit(agent.PGAdminMain(context.Background(), os.Stdin, os.Stdout))
	case "pg-pitr":
		// Run by the postgres service as the postgres account: one
		// point-in-time recovery operation, a request on stdin.
		os.Exit(agent.PGPITRMain(context.Background(), os.Stdin, os.Stdout))
	case "dbproxy":
		// Run by an argus-dbproxy systemd unit: one Postgres connection
		// pool, set up from Databases > Pooling (pgpooling_linux.go).
		os.Exit(agent.RunDBProxy(os.Args[2:], os.Stderr))
	case "dbproxy-file":
		// Run by the daemon as root outside its sandbox, which has /etc
		// read only: one change to a pool's files, a request on stdin.
		os.Exit(agent.RunDBProxyFile(os.Stdin, os.Stderr))
	case "pgbouncer-stats":
		// Run by the postgres service as the account PgBouncer runs as, to
		// read its admin console's SHOW commands over its unix socket.
		in, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
		res := agent.PoolerConsoleMain(context.Background(), in)
		_ = json.NewEncoder(os.Stdout).Encode(res)
		if res.Error != "" {
			os.Exit(1)
		}
		os.Exit(0)
	case "update-apply":
		// Run by the daemon in a unit of its own to install an update the
		// console asked for, restart the agent, and go back if it fails.
		fs := flag.NewFlagSet("update-apply", flag.ExitOnError)
		plan := fs.String("plan", "", "the update plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunUpdateApply(*plan, os.Stdout))
	case "packages-check":
		// Run by the daemon outside its sandbox: refresh the package lists
		// and print what can be upgraded.
		os.Exit(agent.RunPackagesCheck(os.Stdout))
	case "packages-apply":
		// Run by the daemon in a unit of its own to install the operating
		// system updates the console asked for.
		fs := flag.NewFlagSet("packages-apply", flag.ExitOnError)
		plan := fs.String("plan", "", "the run plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunPackagesApply(*plan))
	case "logs-scan":
		// Run by the daemon outside its sandbox: what logs use the disk.
		fs := flag.NewFlagSet("logs-scan", flag.ExitOnError)
		req := fs.String("req", "", "the scan request the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunLogsScan(*req, os.Stdout))
	case "space-scan":
		// Run by the daemon outside its sandbox: what uses each disk.
		fs := flag.NewFlagSet("space-scan", flag.ExitOnError)
		req := fs.String("req", "", "the scan request the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunSpaceScan(*req, os.Stdout))
	case "space-delete":
		// Run by the daemon outside its sandbox: delete the files the
		// console asked for, each checked again first.
		fs := flag.NewFlagSet("space-delete", flag.ExitOnError)
		plan := fs.String("plan", "", "the deletion plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunSpaceDelete(*plan, os.Stdout))
	case "logs-clean":
		// Run by the daemon in a unit of its own to clean the logs the
		// console asked for.
		fs := flag.NewFlagSet("logs-clean", flag.ExitOnError)
		plan := fs.String("plan", "", "the cleanup plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunLogsClean(*plan))
	case "wgnet-apply":
		// Run by the daemon in a unit of its own to set up the WireGuard
		// networks the console asked for, on a trial it undoes unless the
		// server still reaches Argus.
		fs := flag.NewFlagSet("wgnet-apply", flag.ExitOnError)
		plan := fs.String("plan", "", "the network plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunWGNetApply(*plan))
	case "disks-scan":
		// Run by the daemon outside its sandbox: each filesystem's stack and
		// whether it can grow. Reads only.
		fs := flag.NewFlagSet("disks-scan", flag.ExitOnError)
		req := fs.String("req", "", "the scan request the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunDisksScan(*req, os.Stdout))
	case "disks-grow":
		// Run by the daemon in a unit of its own to grow the filesystem the
		// console asked for.
		fs := flag.NewFlagSet("disks-grow", flag.ExitOnError)
		plan := fs.String("plan", "", "the grow plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunDisksGrow(*plan))
	case "software-query":
		// Run by the software service outside the agent's sandbox: one
		// question about installed or installable software on stdin, the
		// answer on stdout. Nothing is installed here.
		os.Exit(agent.RunSoftwareQuery(os.Stdin, os.Stdout))
	case "firewall":
		// Run by the daemon outside its sandbox: what the server's firewall
		// allows on one database port, or the change to who may connect.
		// Only rules Argus added are ever removed.
		os.Exit(agent.RunFirewall(os.Stdin, os.Stdout))
	case "hostname":
		// Run by the daemon outside its sandbox: the server's hostname,
		// planned or changed from the console, with /etc/hosts and
		// cloud-init kept in step. See internal/agent/hostname.go.
		os.Exit(agent.RunHostname(os.Stdin, os.Stdout))
	case "clock-sync":
		// Run by the daemon outside its sandbox (ProtectClock): turns
		// network time on and steps the clock from the time servers. See
		// internal/agent/clock.go.
		os.Exit(agent.RunClockSync(os.Stdin, os.Stdout))
	case "firewall-read":
		// Run by the daemon outside its sandbox: the whole firewall, read
		// only, for the server page's Firewall tab.
		os.Exit(agent.RunFirewallRead(os.Stdin, os.Stdout))
	case "firewall-apply":
		// Run by the daemon in a unit of its own to change the firewall as
		// the console asked, on a trial it undoes unless the server still
		// reaches Argus (and, turning a firewall on, unless someone keeps it).
		fs := flag.NewFlagSet("firewall-apply", flag.ExitOnError)
		plan := fs.String("plan", "", "the firewall plan the daemon wrote")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunFirewallApply(*plan))
	case "firewall-putback":
		// By hand on the server, when the console cannot reach it: put back
		// the firewall as it was saved before a change.
		fs := flag.NewFlagSet("firewall-putback", flag.ExitOnError)
		dir := fs.String("state", agent.DefaultStateDir, "the agent's state folder")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunFirewallPutBack(*dir, fs.Arg(0)))
	case "packages-repair":
		// Run by the daemon after an update run was cut short.
		os.Exit(agent.RunPackagesRepair(os.Stdout))
	case "packages-release-finish":
		// Run by the daemon on the boot after a release upgrade: finish what
		// the package manager left and bring back what the agent uses.
		fs := flag.NewFlagSet("packages-release-finish", flag.ExitOnError)
		state := fs.String("state", "/var/lib/argus", "the agent's state directory")
		_ = fs.Parse(os.Args[2:])
		os.Exit(agent.RunPackagesReleaseFinish(*state, os.Stdout))
	case "pg-backup":
		// Run by the backup service as the postgres account: one dump,
		// restore or catalog, with the archive on stdout or stdin.
		os.Exit(agent.PGBackupMain(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "scan":
		os.Exit(runScan(os.Args[2:]))
	case "probe":
		os.Exit(runProbe())
	case "install":
		os.Exit(runInstall(os.Args[2:]))
	case "uninstall":
		os.Exit(runUninstall(os.Args[2:]))
	case "enroll", "enrol":
		os.Exit(runEnroll(os.Args[2:]))
	case "secret":
		os.Exit(runSecret(os.Args[2:]))
	case "enroll-local":
		// Run as root by argus-control-host.service on argus-control's own
		// server, with the token argus-control left for it.
		os.Exit(runEnrollLocal(os.Args[2:]))
	case "service":
		os.Exit(runService(os.Args[2:]))
	case "--version", "version":
		fmt.Printf("argus-agent %s\n", version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `argus-agent — Argus host agent

  argus-agent enroll    exchange a token from the console for this host's credential
  argus-agent daemon    own recordings, scan posture, heartbeat (run as root)
  argus-agent shim      wrap one session (invoked by sshd ForceCommand)
  argus-agent scan      report how reachable this host is without Argus
  argus-agent probe     report whether this kernel can observe command execution
  argus-agent install   print the sshd_config required to enable recording
  argus-agent service   install|uninstall|start|stop the Windows service
  argus-agent uninstall take the agent off this host, keeping its recordings
  argus-agent secret    get|run|file: read from the organization's argus-secret servers

`)
}

func runDaemon(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	socket := fs.String("socket", agent.SocketPath, "unix socket to listen on")
	dir := fs.String("recordings", agent.DefaultRecordingsDir, "where recordings are written")
	scanEvery := fs.Duration("scan-interval", 5*time.Minute, "how often to scan posture")
	beatEvery := fs.Duration("heartbeat-interval", 30*time.Second, "how often to report liveness")
	shimPath := fs.String("shim", agent.DefaultShimPath, "path sshd invokes")
	stateDir := fs.String("state", agent.DefaultStateDir, "where posture and heartbeat are written")
	controlURL := fs.String("control-url", "",
		"argus-control base URL; empty uses the enrollment in --state, or runs standalone")
	controlToken := fs.String("control-token", "", "reporter token (unenrolled agents only)")
	controlCA := fs.String("control-ca", "", "CA that signed the control plane's certificate")
	controlCert := fs.String("control-cert", "", "client certificate presented to the control plane")
	controlKey := fs.String("control-key", "", "key for --control-cert")
	useTunnel := fs.Bool("tunnel", true,
		"hold an outbound connection to the control plane (enrolled agents only)")
	keepShipped := fs.Duration("keep-shipped", agent.DefaultKeepShipped,
		"how long to keep a recording on this host once the control plane has verified and "+
			"stored it (compressed after an hour); 0 keeps it for ever. Never applies to one "+
			"the control plane does not have. Unset, the console's Settings decide")
	logLevel := fs.String("log-level", envOr("ARGUS_LOG_LEVEL", "info"),
		"debug, info, warn or error; ARGUS_LOG_LEVEL in agent.env sets it too")
	fakeAndroid := fs.Bool("fake-android", false,
		"offer a drawn Android device on the tunnel, so the console can be tried without a phone; "+
			"add this host under Servers as an Android device")
	_ = fs.Parse(args)
	// Given on the command line, the host's own choice beats the console's.
	keepPinned := false
	fs.Visit(func(f *flag.Flag) { keepPinned = keepPinned || f.Name == "keep-shipped" })

	// A line that repeats -- the control plane unreachable, a tunnel a proxy
	// keeps dropping -- is written once every few minutes with a count, not
	// on every retry: see internal/logquiet.
	log := slog.New(logquiet.New(slog.NewTextHandler(logOutput,
		&slog.HandlerOptions{Level: logquiet.ParseLevel(*logLevel)}), 0))

	// Before anything is written there: on Windows a new directory is
	// readable by every local user until it is locked down.
	for _, d := range []string{*stateDir, *dir} {
		if err := agent.ProtectStateDir(d); err != nil {
			log.Error("cannot make the agent's directory private", "dir", d, "error", err)
			return 1
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var clientTLS *tls.Config
	var enrolled *agent.Enrollment

	// An enrolled agent reports with its own credential. Flags still win, so
	// a deployment configured the old way keeps working through an upgrade.
	if *controlURL == "" {
		enr, err := agent.LoadEnrollment(*stateDir)
		if err != nil {
			log.Error("enrollment could not be read", "error", err)
			return 1
		}
		if enr != nil {
			enrolled = enr
			*controlURL, *controlToken = enr.ControlURL, enr.Credential
			if clientTLS, err = enr.TLS(); err != nil {
				log.Error("enrollment TLS configuration failed", "error", err)
				return 1
			}
			if enr.Pin != "" {
				log.Warn("trusting the control plane by its key pin",
					"detail", "reports will stop when its key changes; re-enroll with "+
						"--control-ca to trust its CA instead")
			}
			// The credential may speak only for the name it was issued to,
			// so that is the name this agent reports under, whatever the
			// machine is called now (agent/identity.go).
			agent.SetIdentity(enr.Hostname)
			if h, _ := os.Hostname(); !strings.EqualFold(h, enr.Hostname) {
				log.Info("this server has been renamed since its agent was enrolled",
					"enrolled_as", enr.Hostname, "hostname", h,
					"detail", "the agent keeps reporting as "+enr.Hostname+", and Argus shows the server's new name beside it")
			}
		} else if *controlToken == "" {
			log.Warn("not enrolled: running standalone",
				"detail", "sessions are recorded on this host but not reported; "+
					"run argus-agent enroll with a token from the console")
		}
	}
	if *controlCA != "" || *controlCert != "" {
		var terr error
		clientTLS, terr = tlsconfig.Client(tlsconfig.ClientOptions{
			CAFile: *controlCA, CertFile: *controlCert, KeyFile: *controlKey,
		})
		if terr != nil {
			log.Error("TLS configuration failed", "error", terr)
			return 1
		}
	}
	rep := reporter.NewWithTLS(*controlURL, *controlToken,
		*stateDir+"/report-spool.jsonl", clientTLS, log)
	machine := agent.MachineFingerprint()
	rep.Machine = machine
	if strings.HasPrefix(*controlURL, "http://") {
		log.Warn("control plane URL is plaintext http://",
			"detail", "captured session records cross this link in the clear")
	}
	// Local processes that are not root read secrets through the agent.
	go serveSecretsSocket(ctx, enrolled, *stateDir, log)
	if rep.Enabled() {
		rep.Drain(ctx)
		rep.StartDrainLoop(ctx, 30*time.Second)
		log.Info("reporting to control plane", "url", *controlURL)
	}

	// The tunnel: one outbound connection the control plane opens streams
	// on, so this host needs no inbound port. Only for an enrolled agent: the
	// control plane admits a tunnel on a per-host credential and never on the
	// shared reporter token.
	col := agent.NewCollector(*dir, log)

	// Updating from the console. It waits for everything open on the server
	// to end, and while it restarts, new sessions wait rather than fail:
	// see internal/agent/update.go.
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	updater := agent.NewUpdater(*stateDir, version, exe, log)
	// Operating system updates: the helper runs from this binary, outside
	// the agent's sandbox.
	pkgs := agent.NewPackages(*stateDir, exe, log)
	pkgs.Busy = func() bool { return updater.Restarting() }
	// A library file (MSI, EXE) is fetched on the agent's own credential.
	pkgs.Fetch = rep.Download
	// Log cleanup: the same, from the same binary.
	logs := agent.NewLogs(*stateDir, exe, log)
	// Growing disks: the same, from the same binary.
	disks := agent.NewDisks(*stateDir, exe, log)
	// What uses each disk's space: the same, from the same binary.
	space := agent.NewSpace(*stateDir, exe, log)
	// WireGuard networks between servers: the same, from the same binary.
	wgnets := agent.NewWGNets(*stateDir, exe, log)
	// No peer may carry the control plane's address.
	wgnets.Avoid = agent.ControlAddrs(*controlURL)
	// The server's own firewall: the same, from the same binary.
	hostfw := agent.NewHostFirewalls(*stateDir, exe, log)
	clocks := agent.NewClocks(exe, log)
	hostfw.Always = agent.FirewallAlways(agent.ControlAddrs(*controlURL))
	updater.Marker = agent.UpdateMarkerPath(*socket)
	var (
		openStreams atomic.Int64
		holding     atomic.Bool
		listening   atomic.Bool
		tunnelUp    atomic.Bool
	)
	updater.Busy = func() int { return col.ShimCount() + int(openStreams.Load()) }
	updater.Hold = func(on bool) {
		holding.Store(on)
		col.Hold(on)
	}
	ready := func() { agent.WriteReady(*stateDir, version, listening.Load(), tunnelUp.Load()) }
	// The control plane's grant key, pinned on first connection, and the
	// fleet recovery key that alone may move it (agent/recovery.go).
	grantPin := agent.NewGrantPin(*stateDir)
	recovery := &agent.Recovery{StateDir: *stateDir, Pin: grantPin}

	if *useTunnel && strings.HasPrefix(*controlToken, "argus-agent-") {
		updater.NeedTunnel = true
		hostname := agent.Hostname()
		services := agent.DefaultTunnelServices()
		// Browser sessions open here, as the account, recorded by this
		// daemon before anything is shown.
		// A shell whose stream to the control plane drops is kept running,
		// and recorded, for the console to pick back up: argus-control
		// restarting or the tunnel reconnecting no longer ends it.
		termCfg := agent.TerminalConfig{
			Collector: col,
			Verifier:  &tunnel.GrantVerifier{Host: hostname},
			Hostname:  hostname,
			Log:       log,
			Held:      agent.NewHeldTerminals(),
		}
		// Usage every couple of seconds while someone has the server's
		// page open; nothing at all otherwise.
		services[agent.UsageLiveService] = agent.UsageLive(agent.UsageLiveConfig{Log: log})
		services[agent.TerminalService] = agent.Terminal(termCfg)
		services[agent.TerminalResumeService] = agent.TerminalResume(termCfg)
		// A read-only view of any session being recorded here, for the
		// console's Watch live.
		services[agent.WatchService] = agent.Watch(agent.WatchConfig{
			Collector: col,
			Verifier:  &tunnel.GrantVerifier{Host: hostname},
			Log:       log,
		})
		// File transfer, as the account, on a grant of its own.
		services[agent.FilesService] = agent.Files(agent.FilesConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		// Postgres on this server, as the person's own role, every statement
		// recorded before it runs.
		services[agent.PostgresService] = agent.Postgres(agent.PostgresConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		// Redis and RabbitMQ on this server, as the person's own user for the
		// session, every command recorded before it runs.
		// Can this server connect to a database on another: the client's side
		// of "who can connect".
		services[agent.ReachCheckService] = agent.ReachCheck(agent.ReachCheckConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		// Is a website up from here: the second opinion argus-control asks
		// for before it calls a site down.
		services[agent.SiteCheckService] = agent.SiteCheck(agent.SiteCheckConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
			Version:  version,
		})
		// A Monitoring check of something near this server, such as a switch
		// read over SNMP, which argus-control cannot reach itself.
		services[agent.CheckRunService] = agent.CheckRun(agent.CheckRunConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		services[agent.RedisService] = agent.Redis(agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		// MongoDB the same way: a user in the entry's database for the
		// session, every command recorded before it runs.
		services[agent.MongoDBService] = agent.MongoDB(agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		// Kafka the same way: a SCRAM user with ACLs on the entry's topics for
		// the session, every read of messages and change recorded before it runs.
		services[agent.KafkaService] = agent.Kafka(agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		// NATS: a user JWT signed for each session with the account's signing
		// key, carrying the level as permissions; reads of messages and
		// changes recorded before they run.
		services[agent.NATSService] = agent.NATS(agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		services[agent.RabbitMQService] = agent.RabbitMQ(agent.RabbitConfig{StoreConfig: agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		}})
		// MySQL and MariaDB on this server, as the person's own user for the
		// level, every statement recorded before it runs.
		services[agent.MySQLService] = agent.MySQL(agent.MySQLConfig{StoreConfig: agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		}})
		// ClickHouse on this server, as the person's own user for the level,
		// every statement recorded before it runs.
		services[agent.ClickHouseService] = agent.ClickHouse(agent.ClickHouseConfig{StoreConfig: agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		}})
		// SQL Server on this server, as the person's own login for the level
		// and database, every batch recorded before it runs.
		services[agent.MSSQLService] = agent.MSSQL(agent.StoreConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			RecordDir:  *dir,
			Log:        log,
			Executable: exe,
			StateDir:   *stateDir,
		})
		// Backups of those databases, as the postgres account, encrypted
		// here before they touch a disk; see internal/agent/backup.go.
		services[agent.BackupService] = agent.Backup(agent.BackupConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Dir:      filepath.Join(*stateDir, "backups"),
			Log:      log,
		})
		// What databases are on this server, for the console's add form;
		// reads names only, see internal/agent/discover.go.
		services[agent.DiscoverDBService] = agent.DiscoverDatabases(agent.DiscoverDBConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		// Making a new database, vhost or topic, for the console's Create
		// new; never over one that is there. See internal/agent/dbcreate.go.
		createDBs := agent.CreateDatabases(agent.CreateDBConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		services[agent.CreateDBService] = createDBs
		services[agent.CreateDBOwnedService] = createDBs
		// A database proxy of its own on this server, in front of Postgres
		// databases on other servers and their replicas; see
		// internal/agent/dbproxy_hub_linux.go.
		services[agent.DBProxyService] = agent.DBProxy(agent.DBProxyConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			Log:        log,
			Executable: exe,
		})
		// What is installed here, what the repositories offer, and what a
		// change would do; the change itself is a package run on the
		// heartbeat. See internal/agent/software.go.
		services[agent.SoftwareService] = agent.Software(agent.SoftwareConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			Log:        log,
			Executable: exe,
		})
		// Who is signed in here, for the console to show before a session
		// opens; on Windows, signing out a disconnected one when every
		// Remote Desktop session is taken. See internal/agent/logons.go.
		services[agent.LogonsService] = agent.Logons(agent.LogonsConfig{
			Verifier: &tunnel.GrantVerifier{Host: hostname},
			Log:      log,
		})
		// The server's own hostname, changed from its Settings tab. The
		// agent keeps reporting under its enrolled name (agent/identity.go).
		services[agent.HostnameService] = agent.HostnameChange(agent.HostnameConfig{
			Verifier:   &tunnel.GrantVerifier{Host: hostname},
			Log:        log,
			Executable: exe,
			Enrolled:   agent.Identity(),
		})
		// Remote Desktop, to this host's own listener, on Windows: the agent is
		// the RDP client and records the session before it is shown.
		if runtime.GOOS == "windows" {
			services[agent.DesktopService] = agent.Desktop(agent.DesktopConfig{
				Collector: col,
				Verifier:  &tunnel.GrantVerifier{Host: hostname},
				Hostname:  hostname,
				Log:       log,
			})
			// The console itself, for a host without Remote Desktop.
			services[agent.ScreenService] = agent.Screen(agent.DesktopConfig{
				Collector: col,
				Verifier:  &tunnel.GrantVerifier{Host: hostname},
				Hostname:  hostname,
				Log:       log,
			})
		}
		if *fakeAndroid {
			// A drawn phone on the android service, the one the Argus app
			// for Android offers: see internal/agent/android_fake.go.
			log.Warn("offering a fake Android device on the tunnel; nothing on this host is shared")
			services[agent.AndroidService] = agent.Android(agent.AndroidConfig{
				DesktopConfig: agent.DesktopConfig{
					Collector: col,
					Verifier:  &tunnel.GrantVerifier{Host: hostname},
					Hostname:  hostname,
					Log:       log,
				},
				Device: func(agent.AndroidOpen) (agent.AndroidDevice, error) {
					return agent.NewFakeAndroid(0, 0), nil
				},
			})
		}
		go agent.RunTunnel(ctx, agent.TunnelConfig{
			Dial: tunnel.DialOptions{
				ControlURL: *controlURL,
				Credential: *controlToken,
				Machine:    machine,
				Hostname:   hostname,
				Version:    version,
				TLS:        clientTLS,
			},
			Services: services,
			Log:      log,
			GrantPin: grantPin,
			Gate: func(string) string {
				if holding.Load() {
					return "this server's agent is restarting for an update; try again in a few seconds"
				}
				return ""
			},
			Open: &openStreams,
			OnConnected: func() {
				tunnelUp.Store(true)
				ready()
			},
		})
	}

	// The direct SSH setting survives a restart: an agent restarted during a
	// control plane outage keeps refusing or holding direct logins rather than
	// reopening sshd until the next heartbeat gets through. console-only is
	// what an agent older than the setting wrote, and is read when the newer
	// file is absent.
	directSSHFile := *stateDir + "/direct-ssh"
	// direct-ssh.json holds the mode and the named accounts together, written
	// in one rename so a restart never pairs one heartbeat's mode with
	// another's accounts. direct-ssh, the mode alone, is still written for an
	// agent downgraded to before per-account modes.
	directSSHStateFile := *stateDir + "/direct-ssh.json"
	consoleOnlyFile := *stateDir + "/console-only"
	var saved directSSHState
	if b, err := os.ReadFile(directSSHStateFile); err == nil && json.Unmarshal(b, &saved) == nil && saved.Mode != "" {
		col.SetDirectSSH(saved.Mode)
		col.SetDirectSSHAccounts(saved.Accounts)
		log.Info("direct ssh logins: applying the last setting heard",
			"mode", col.DirectSSH(), "accounts", len(saved.Accounts))
	} else if b, err := os.ReadFile(directSSHFile); err == nil {
		col.SetDirectSSH(strings.TrimSpace(string(b)))
		log.Info("direct ssh logins: applying the last setting heard", "mode", col.DirectSSH())
	} else if b, err := os.ReadFile(consoleOnlyFile); err == nil && strings.TrimSpace(string(b)) == "1" {
		col.SetConsoleOnly(true)
		log.Info("console-only: direct logins to this host are refused until the console says otherwise")
	}
	// Who may log in while the control plane cannot be reached survives a
	// restart too, with when it last answered, so an agent restarted during
	// an outage counts the outage from when it began.
	outageFile := *stateDir + "/outage-logins.json"
	var outage outageState
	if b, err := os.ReadFile(outageFile); err == nil && json.Unmarshal(b, &outage) == nil {
		col.SetOutageLogins(outage.AfterMinutes, outage.Groups)
		if !outage.Heard.IsZero() {
			col.RestoreHeard(outage.Heard)
		}
		if outage.AfterMinutes > 0 {
			log.Info("logins while Argus cannot be reached: applying the last setting heard",
				"after_minutes", outage.AfterMinutes, "groups", strings.Join(outage.Groups, ","))
		}
	}
	// Personal accounts survive a restart the same way: the last list heard
	// decides which direct logins are a person's own until the next heartbeat.
	personalFile := *stateDir + "/personal-accounts.json"
	provisioner := &agent.Provisioner{
		Sudoers: personalSudoers,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		Log: log,
	}
	// useradd, sudoers and authorized_keys are all out of reach of the
	// unit's sandbox, so on a systemd host a pass runs as a unit of its own.
	if exe, err := os.Executable(); err == nil {
		provisioner.Outside = agent.SystemdOutside(exe)
	}
	var personalStates []agent.PersonalAccountState
	// The login accounts an admin made here from the console. Kept between
	// heartbeats, so a reply that leaves them out locks nothing.
	var serverLogins struct {
		Keep   []string `json:"keep"`
		Delete []string `json:"delete"`
	}
	if b, err := os.ReadFile(personalFile); err == nil {
		var list []agent.PersonalAccount
		if err := json.Unmarshal(b, &list); err == nil {
			col.SetPersonalAccounts(list)
			log.Info("personal accounts: applying the last list heard", "accounts", len(list))
		}
	}
	col.AskApproval = func(ctx context.Context, m agent.SessionStart) agent.Approval {
		return askDirectApproval(ctx, rep, m, log)
	}
	col.OnAllowed = func(m agent.SessionStart) {
		hostname := agent.Hostname()
		rep.Login(ctx, map[string]any{
			"hostname":    hostname,
			"principal":   m.Principal,
			"client_addr": m.ClientAddr,
			"command":     m.Command,
			"origin":      m.Origin,
			"allowed":     true,
			// Set when the login used a personal account its owner may
			// reach directly, which is what let it in.
			"owner": m.Actor,
			"auth":  m.Auth,
			"at":    time.Now().UTC(),
		})
	}
	col.OnRefused = func(m agent.SessionStart) {
		hostname := agent.Hostname()
		rep.Login(ctx, map[string]any{
			"hostname":    hostname,
			"principal":   m.Principal,
			"client_addr": m.ClientAddr,
			"command":     m.Command,
			"origin":      m.Origin,
			"scope":       "console_only",
			"refused":     true,
			"auth":        m.Auth,
			"at":          time.Now().UTC(),
		})
	}
	var uploads *agent.Uploads
	if rep.Enabled() {
		uploads = agent.NewUploads(*stateDir, rep, log)
		uploads.Keep = *keepShipped
		uploads.Recordings = *dir
		uploads.Recording = col.IsRecording
		go agent.Supervise(ctx, log, "recording uploads", func(ctx context.Context) {
			uploads.Run(ctx, time.Minute)
		})
	}
	// Removing this server in the console asks, on a heartbeat, for the agent
	// to take itself off; see selfUninstall.
	removed := &selfUninstall{stateDir: *stateDir, rep: rep, uploads: uploads, log: log, accounts: provisioner}
	col.OnSession = func(rec agent.SessionRecord) {
		// Always keep the local copy. The control plane is where a session
		// becomes visible, not where it becomes real.
		appendJSONL(*stateDir+"/sessions.jsonl", rec, log)

		rep.Session(ctx, agent.SessionReport(rec))
		// The recording itself, so it can be replayed from the console. Queued
		// on disk first: the host's copy is the evidence until the control
		// plane has verified and stored its own.
		uploads.Queue(rec)
	}
	// A session through the tunnel shows in the console while it runs, and is
	// spoken for every minute, so a long one is not taken for one whose host
	// went quiet.
	col.OnActive = func(rec agent.SessionRecord) { rep.Session(ctx, agent.SessionReport(rec)) }

	// Kernel execution tracing, when the host can support it. A failure here is
	// a supported configuration, not a fatal one: the agent still records
	// terminal output, and the reason is carried on every session so an auditor
	// can see why a recording is PTY-only instead of guessing.
	execCtx := execlog.Start(ctx, func(c context.Context) (execlog.Probe, error) {
		return execlog.Open(c, log)
	})
	if execCtx.Tracer == nil {
		log.Warn("kernel execution tracing is off; recordings will be terminal output only",
			"reason", execCtx.Reason,
			"detail", "a user can obscure what they ran — base64, a sourced script, "+
				"a shell spawned from an editor — and none of it is distinguishable "+
				"in terminal output alone")
	} else {
		defer execCtx.Tracer.Close()
	}
	col.Exec = execCtx

	// Posture scanning and heartbeat run alongside the collector. The heartbeat
	// is what makes killing the agent detectable: a user with root can stop it,
	// but they cannot make the silence look like health.
	stop := make(chan struct{})
	// One scan shared by the posture loop and the heartbeat. The loop scans
	// in full; the heartbeat reuses that answer while nothing the scan read
	// has changed, which it checks file by file on every beat.
	posture := agent.NewPostureCache(agent.DefaultScanConfig(*shimPath), *scanEvery)
	go loop(log, "active sessions report", time.Minute, stop, func() {
		for _, rec := range col.ActiveTunnelRecords() {
			rep.Session(ctx, agent.SessionReport(rec))
		}
	})
	go loop(log, "posture scan", *scanEvery, stop, func() {
		p, err := posture.Rescan()
		if err != nil {
			log.Error("posture scan failed", "error", err)
			return
		}
		writeJSON(*stateDir+"/posture.json", p, log)

		rating := p.Rating()
		attrs := []any{
			"rating", rating,
			"unmanaged_keys", len(p.UnmanagedKeys),
			"shim_installed", p.ShimInstalled,
		}
		if rating == "open" {
			log.Warn("host is UNMONITORED — a direct session here would leave no trace", attrs...)
		} else if len(p.Drift) > 0 {
			log.Warn("sshd configuration drift", append(attrs, "drift", strings.Join(p.Drift, "; "))...)
		} else {
			log.Info("posture", attrs...)
		}
	})

	// One heartbeat at a time: an update reports a change at once, between
	// the regular ones, and two in flight would apply replies out of order.
	var beating sync.Mutex
	// Which replies are acted on: signed ones only, once this agent has had
	// one from its control plane. See internal/agent/orders.go.
	orderGate := &agent.OrderGate{StateDir: *stateDir}
	gateUnsaved := ""
	// Usage rides about one heartbeat a minute: often enough for the
	// server page to be current, and half the writes of every beat.
	var (
		usage     agent.UsageSampler
		poolers   agent.PoolerSampler
		usageSent time.Time
	)
	heartbeat := func() {
		beating.Lock()
		defer beating.Unlock()
		hostname := agent.Hostname()
		beat := map[string]any{
			"at":              time.Now().UTC(),
			"version":         version,
			"active_sessions": col.ActiveCount(),
		}
		writeJSON(*stateDir+"/heartbeat.json", beat, log)

		// The heartbeat carries posture so the console can show coverage
		// without a second call, and so silence removes both at once.
		var postureReport any
		if p, err := posture.Scan(); err == nil {
			postureReport = map[string]any{
				"rating":         p.Rating(),
				"unmanaged_keys": p.UnmanagedKeys,
				"shim_installed": p.ShimInstalled,
				"drift":          p.Drift,
				"login_accounts": p.LoginAccounts,
				"sshd_auth":      p.SSHDAuth,
			}
		}
		var usageReport any
		if time.Since(usageSent) >= 55*time.Second {
			if u, ok := usage.Sample(); ok {
				// The connection poolers here, read on the same minute so
				// their history lines up with the server's.
				u.Poolers = poolers.Sample()
				usageReport, usageSent = u, time.Now()
			}
		}
		pkgBeat := pkgs.Beat()
		logBeat := logs.Beat()
		diskBeat := disks.Beat()
		spaceBeat := space.Beat()
		wgBeat := wgnets.Beat()
		fwBeat := hostfw.Beat()
		clockBeat := clocks.Beat()
		reply, ok := rep.HeartbeatWithReply(ctx, map[string]any{
			"hostname":        hostname,
			"version":         version,
			"active_sessions": col.ActiveCount(),
			"posture":         postureReport,
			"exec_tracing":    execCtx.Tracer != nil,
			"exec_reason":     execCtx.Reason,
			"console_only":    col.ConsoleOnly(),
			"direct_ssh":      col.DirectSSH(),
			// The fleet recovery key this server holds, by fingerprint; ""
			// before it has one.
			"recovery_key": recovery.Fingerprint(),
			// nil until the first list has been applied, so the console
			// can tell "none" from "not yet".
			"personal_accounts": personalStates,
			"update":            updater.Status(),
			"usage":             usageReport,
			"packages":          pkgBeat,
			"logs":              logBeat,
			"disks":             diskBeat,
			"space":             spaceBeat,
			"wgnet":             wgBeat,
			"firewall":          fwBeat,
			// The server's clock and how it is kept, set against the
			// control plane's own on arrival.
			"clock": clockBeat,
			// Every session recorded here now, so the console ends one
			// this agent reported and no longer has.
			"recording": col.Recording(),
		})
		// Orders signed with the fleet recovery key are checked against that
		// key alone, before the gate: a rekey is what makes a reply signed
		// with the new grant key one the gate accepts. A replacement first,
		// since a rekey may be signed with the key it brings.
		if ok {
			for _, tok := range []string{reply.RecoveryReplace, reply.Rekey} {
				if tok == "" {
					continue
				}
				if what, rerr := recovery.Apply(tok); rerr != nil {
					log.Error("recovery: an order was not acted on", "error", rerr)
				} else if what != "" {
					log.Warn("recovery: " + what)
				}
			}
		}
		// A reply the gate refuses is treated as one that never arrived:
		// nothing in it starts, stops or changes anything here.
		if ok {
			orderGate.Host = hostname
			if take, gerr := orderGate.Accept(reply.Signature, reply.Body); !take {
				log.Error("heartbeat: the control plane's reply was not acted on", "error", gerr)
				ok = false
				// Said on the next heartbeat, so the console can tell why
				// what it asked for has not started.
				logs.OrdersRefused(gerr.Error())
			} else {
				logs.OrdersRefused("")
			}
			if u := orderGate.Unsaved(); u != gateUnsaved {
				if u != "" {
					log.Warn("heartbeat: cannot record the signed reply on disk; it is acted on and kept in memory",
						"error", u)
				}
				gateUnsaved = u
			}
		}
		// The recovery key is learned only from a reply the gate accepted,
		// and only once.
		if ok && reply.RecoveryKey != "" {
			if learned, lerr := recovery.Learn(reply.RecoveryKey); lerr != nil {
				log.Error("recovery", "error", lerr)
			} else if learned {
				log.Info("recovery: pinned the fleet recovery key", "fingerprint", recovery.Fingerprint())
			}
		}
		// How long the control plane has gone unheard decides who may log in
		// meanwhile (agent/outage_logins.go). Only a reply acted on counts.
		if ok {
			now := time.Now()
			col.SetHeard(now)
			changed := false
			if o := reply.OutageLogins; o != nil &&
				(o.AfterMinutes != outage.AfterMinutes || !slices.Equal(o.Groups, outage.Groups)) {
				log.Warn("logins while Argus cannot be reached changed by the console",
					"after_minutes", o.AfterMinutes, "groups", strings.Join(o.Groups, ","))
				col.SetOutageLogins(o.AfterMinutes, o.Groups)
				outage.AfterMinutes, outage.Groups, changed = o.AfterMinutes, slices.Clone(o.Groups), true
			}
			// Written when the setting changes and about once a minute
			// otherwise: enough for a restart to know roughly when the
			// outage began.
			if changed || now.Sub(outage.Heard) >= time.Minute {
				outage.Heard = now
				if err := saveOutageState(outageFile, outage); err != nil {
					log.Error("outage logins: cannot persist the setting", "error", err)
				}
			}
		} else if rep.Enabled() {
			col.SetUnreachable()
		}
		// Like an update: only a delivered reply starts or stops anything.
		if ok {
			pkgs.Delivered(pkgBeat)
			var orders *agent.PackageOrders
			if len(reply.Packages) > 0 && string(reply.Packages) != "null" {
				orders = &agent.PackageOrders{}
				if err := json.Unmarshal(reply.Packages, orders); err != nil {
					log.Error("packages: cannot read the console's orders", "error", err)
					orders = nil
				}
			}
			pkgs.Handle(ctx, orders)
			logs.Delivered(logBeat)
			var logOrders *agent.LogOrders
			if len(reply.Logs) > 0 && string(reply.Logs) != "null" {
				logOrders = &agent.LogOrders{}
				if err := json.Unmarshal(reply.Logs, logOrders); err != nil {
					log.Error("logs: cannot read the console's orders", "error", err)
					logOrders = nil
				}
			}
			logs.Handle(ctx, logOrders)
			disks.Delivered(diskBeat)
			var diskOrders *agent.DiskOrders
			if len(reply.Disks) > 0 && string(reply.Disks) != "null" {
				diskOrders = &agent.DiskOrders{}
				if err := json.Unmarshal(reply.Disks, diskOrders); err != nil {
					log.Error("disks: cannot read the console's orders", "error", err)
					diskOrders = nil
				}
			}
			disks.Handle(ctx, diskOrders)
			space.Delivered(spaceBeat)
			var spaceOrders *agent.SpaceOrders
			if len(reply.Space) > 0 && string(reply.Space) != "null" {
				spaceOrders = &agent.SpaceOrders{}
				if err := json.Unmarshal(reply.Space, spaceOrders); err != nil {
					log.Error("space: cannot read the console's orders", "error", err)
					spaceOrders = nil
				}
			}
			space.Handle(ctx, spaceOrders)
			wgnets.Delivered(wgBeat)
			var wgOrders *agent.WGNetOrders
			if len(reply.Wgnet) > 0 && string(reply.Wgnet) != "null" {
				wgOrders = &agent.WGNetOrders{}
				if err := json.Unmarshal(reply.Wgnet, wgOrders); err != nil {
					log.Error("wireguard: cannot read the console's orders", "error", err)
					wgOrders = nil
				}
			}
			wgnets.Handle(ctx, wgOrders)
			hostfw.Delivered(fwBeat)
			var fwOrders *tunnel.FirewallOrders
			if len(reply.Firewall) > 0 && string(reply.Firewall) != "null" {
				fwOrders = &tunnel.FirewallOrders{}
				if err := json.Unmarshal(reply.Firewall, fwOrders); err != nil {
					log.Error("firewall: cannot read the console's orders", "error", err)
					fwOrders = nil
				}
			}
			hostfw.Handle(ctx, fwOrders)
			clocks.Delivered(clockBeat)
			var clockOrders *tunnel.ClockOrders
			if len(reply.Clock) > 0 && string(reply.Clock) != "null" {
				clockOrders = &tunnel.ClockOrders{}
				if err := json.Unmarshal(reply.Clock, clockOrders); err != nil {
					log.Error("clock: cannot read the console's orders", "error", err)
					clockOrders = nil
				}
			}
			clocks.Handle(ctx, clockOrders)
		}
		// An update is acted on only when the reply arrived: silence from
		// the control plane neither starts one nor takes one back.
		if ok {
			rep.SetShipZstd(reply.AcceptsZstd())
			rep.SetShipPacked(reply.AcceptsPacked())
		}
		if ok && !keepPinned && reply.KeepRecordingsHours != nil && *reply.KeepRecordingsHours >= 0 {
			uploads.SetKeep(time.Duration(*reply.KeepRecordingsHours) * time.Hour)
		}
		if ok {
			var req *agent.UpdateRequest
			if len(reply.Update) > 0 && string(reply.Update) != "null" {
				req = &agent.UpdateRequest{}
				if err := json.Unmarshal(reply.Update, req); err != nil {
					log.Error("update: cannot read the request", "error", err)
					req = nil
				}
			}
			if req != nil || updater.Status().State != "" {
				updater.Handle(ctx, req)
			}
		}
		// Only a delivered reply changes anything. An unreachable control
		// plane leaves the last setting in place, not a default chosen by an
		// outage.
		// Once the console's uninstall has begun it is locking these
		// accounts; a reply that still lists them must not open them again.
		if ok && !removed.started() && len(reply.PersonalAccounts) > 0 && string(reply.PersonalAccounts) != "null" {
			var list []agent.PersonalAccount
			if err := json.Unmarshal(reply.PersonalAccounts, &list); err != nil {
				log.Error("personal accounts: cannot read the list", "error", err)
			} else {
				col.SetPersonalAccounts(list)
				if b, err := json.Marshal(list); err == nil {
					if err := os.WriteFile(personalFile, b, 0o600); err != nil {
						log.Error("personal accounts: cannot persist the list", "error", err)
					}
				}
				if len(reply.ServerLogins) > 0 && string(reply.ServerLogins) != "null" {
					if err := json.Unmarshal(reply.ServerLogins, &serverLogins); err != nil {
						log.Error("server logins: cannot read the list", "error", err)
					}
				}
				// Shared logins are made and locked like personal accounts,
				// but are nobody's own: they go to the provisioner and not
				// to the collector, so no direct login is a person's because
				// it used one.
				want := slices.Clone(list)
				for _, name := range serverLogins.Keep {
					want = append(want, agent.PersonalAccount{Name: name, Owner: agent.SharedLoginOwner})
				}
				personalStates = provisioner.ReconcileDeleting(ctx, want, serverLogins.Delete)
			}
		}
		if ok && reply.Uninstall {
			removed.start(ctx)
		}
		if ok {
			// Absent from an older control plane, or one that could not read
			// its policy: keep what was last heard.
			if reply.DirectSSH != nil {
				// A control plane with per-account modes says what every
				// other account gets in direct_ssh_default; direct_ssh is
				// then the strictest mode, for agents that cannot tell
				// accounts apart. An older one sends direct_ssh alone.
				mode, accounts := *reply.DirectSSH, map[string]string{}
				if reply.DirectSSHDefault != nil {
					mode, accounts = *reply.DirectSSHDefault, reply.DirectSSHAccounts
				}
				if mode != col.DirectSSH() {
					log.Warn("direct ssh logins changed by the console", "mode", mode)
				}
				if !maps.Equal(accounts, col.DirectSSHAccounts()) {
					log.Warn("direct ssh logins for named accounts changed by the console",
						"accounts", len(accounts))
				}
				col.SetDirectSSHAccounts(accounts)
				col.SetDirectSSH(mode)
				if err := saveDirectSSHState(directSSHStateFile, directSSHState{
					Mode: col.DirectSSH(), Accounts: col.DirectSSHAccounts(),
				}); err != nil {
					log.Error("direct ssh: cannot persist the setting", "error", err)
				}
				if err := os.WriteFile(directSSHFile, []byte(col.DirectSSH()+"\n"), 0o600); err != nil {
					log.Error("direct ssh: cannot persist the setting", "error", err)
				}
			} else if reply.ConsoleOnly != nil {
				on := *reply.ConsoleOnly
				if on != col.ConsoleOnly() {
					log.Warn("console-only changed by the console", "console_only", on,
						"detail", "direct ssh, scp and sftp logins are refused while this is on")
				}
				col.SetConsoleOnly(on)
				v := "0"
				if on {
					v = "1"
				}
				if err := os.WriteFile(consoleOnlyFile, []byte(v+"\n"), 0o600); err != nil {
					log.Error("console-only: cannot persist the setting", "error", err)
				}
				// Read first on a restart, so they must not hold an older answer.
				col.SetDirectSSHAccounts(nil)
				_ = saveDirectSSHState(directSSHStateFile, directSSHState{Mode: col.DirectSSH()})
				_ = os.WriteFile(directSSHFile, []byte(col.DirectSSH()+"\n"), 0o600)
			}
		}
	}
	updater.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	pkgs.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	go loop(log, "heartbeat", *beatEvery, stop, heartbeat)
	go agent.Supervise(ctx, log, "agent updates", updater.Watch)
	// A finished package run can change the OS itself (a point release
	// updating os-release, or a release upgrade), so it asks for a facts pass
	// rather than leaving the console on the old version for ten minutes.
	// The same pass reads what runs here again, so an app a removal took
	// leaves Apps now rather than at the next ten-minute look.
	//
	// Every run that changes files changes free space, and Disks and Logs
	// each show it from a scan made every six hours: after any of them, both
	// look again, so a cleanup's freed space or a removal's shows on every
	// tab, not only on Metrics.
	factsNow := make(chan struct{}, 1)
	pkgs.RunEnded = func() {
		select {
		case factsNow <- struct{}{}:
		default:
		}
		disks.ScanSoon("packages")
		logs.ScanSoon("packages")
	}
	logs.RunEnded = func() {
		disks.ScanSoon("logs")
		space.ScanSoon("logs")
	}
	disks.RunEnded = func() {
		logs.ScanSoon("disks")
		space.ScanSoon("disks")
	}
	go agent.Supervise(ctx, log, "package updates", pkgs.Watch)
	logs.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	go agent.Supervise(ctx, log, "log cleanup", logs.Watch)
	// Space kept back for a full disk, given up when it fills, so logins,
	// orders and a cleanup still have room (reserve.go).
	go agent.Supervise(ctx, log, "space kept for a full disk", agent.NewReserve(*stateDir, log).Watch)
	disks.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	go agent.Supervise(ctx, log, "disks", disks.Watch)
	space.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	space.RunEnded = func() {
		logs.ScanSoon("space")
		disks.ScanSoon("space")
	}
	go agent.Supervise(ctx, log, "disk space", space.Watch)
	wgnets.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	go agent.Supervise(ctx, log, "wireguard networks", wgnets.Watch)
	hostfw.Changed = func() {
		if rep.Enabled() {
			heartbeat()
		}
	}
	hostfw.ReadNow = func() {
		select {
		case factsNow <- struct{}{}:
		default:
		}
	}
	go agent.Supervise(ctx, log, "firewall changes", hostfw.Watch)

	// Host facts on their own, slower loop. The inventory is hand-written, so
	// "Argus covers all privileged access" is only checkable if hosts say what
	// they are — the machine nobody remembered to add is the one that matters.
	//
	// Checked every ten minutes, because what runs on a host (a database
	// someone just installed) changes more often than its OS, but sent only
	// when something changed or an hour has passed, so an idle host does not
	// rewrite its row every ten minutes to say nothing happened.
	var (
		lastFacts []byte
		lastSent  time.Time
		// The VPN loop reads cloudflared's port from the last application
		// scan, and the facts pass sends the VPN loop's last scan.
		vpnMu        sync.Mutex
		vpnListeners []agent.Listener
		vpnLast      agent.VPNScan
		vpnState     string
	)
	// VPN links on their own, one-minute loop: a link going down should reach
	// the console in about a minute, so a change of up or down asks for a
	// facts pass at once. Byte counters and handshake times alone do not.
	go loop(log, "vpn links", time.Minute, stop, func() {
		vpnMu.Lock()
		ls := vpnListeners
		vpnMu.Unlock()
		scan := agent.DiscoverVPN(ctx, ls)
		state := scan.State(time.Now())
		vpnMu.Lock()
		changed := state != vpnState
		vpnLast, vpnState = scan, state
		vpnMu.Unlock()
		if changed {
			select {
			case factsNow <- struct{}{}:
			default:
			}
		}
	})
	readFirewall := agent.HostFirewallReader(exe, *stateDir)
	go loopOrNow(log, "host facts", 10*time.Minute, stop, factsNow, func() {
		f := agent.Discover(agent.DefaultDiscoverConfig())
		apps := agent.DiscoverApps(ctx)
		sys := agent.DiscoverSystem()
		// The whole firewall, read only, for the Firewall tab.
		fw := readFirewall(ctx)
		writeJSON(*stateDir+"/facts.json", f, log)
		writeJSON(*stateDir+"/applications.json", apps, log)
		vpnMu.Lock()
		first := vpnListeners == nil
		vpnListeners = apps.Listeners
		vpn, vpnNow := vpnLast, vpnState
		vpnMu.Unlock()
		if first {
			// The first pass runs before the VPN loop has a port to ask
			// cloudflared on.
			vpn = agent.DiscoverVPN(ctx, apps.Listeners)
			vpnNow = vpn.State(time.Now())
		}

		report := map[string]any{
			"hostname":     f.Hostname,
			"fqdn":         f.FQDN,
			"machine_id":   f.MachineID,
			"os":           f.OS,
			"addresses":    f.Addresses,
			"ssh_ports":    f.SSHPorts,
			"accounts":     f.Accounts,
			"applications": apps,
			"system":       sys,
			"vpn":          vpn,
			"firewall":     fw,
		}
		// Compared without the scan time, which differs every run, and with
		// the VPN's up-or-down state rather than its counters.
		probe := apps
		probe.CheckedAt = time.Time{}
		fwProbe := fw
		fwProbe.ReadAt = time.Time{}
		fingerprint, _ := json.Marshal([]any{f, probe, sys, vpnNow, fwProbe})
		if bytes.Equal(fingerprint, lastFacts) && time.Since(lastSent) < time.Hour {
			return
		}
		lastFacts, lastSent = fingerprint, time.Now()

		if len(f.SSHPorts) > 1 {
			// A port the inventory does not know about is a documented,
			// unmonitored way in.
			log.Info("sshd listens on more than one port",
				"ports", f.SSHPorts,
				"detail", "confirm every port is covered by the inventory")
		}
		rep.Facts(ctx, report)
	})

	stopReq := stopRequests()

	log.Info("argus-agent starting", "version", version, "socket", *socket)
	listenErr := make(chan error, 1)
	go func() { listenErr <- col.Listen(*socket) }()
	// Say when logins are being taken, for an update helper waiting to see
	// this version come up.
	go func() {
		for i := 0; i < 200 && ctx.Err() == nil; i++ {
			if c, err := net.DialTimeout("unix", *socket, time.Second); err == nil {
				_ = c.Close()
				listening.Store(true)
				ready()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	select {
	case err := <-listenErr:
		// Failed on its own; no shutdown is in flight.
		if err != nil {
			log.Error("collector failed", "error", err)
			return 1
		}
		return 0
	case <-stopReq:
		// Handled here rather than in a goroutine. Close shuts the socket
		// first, so Listen returns immediately -- and returning on that exited
		// the agent through the middle of its own drain, losing the seal on
		// every recording still open. On a fleet an upgrade did that to every
		// host with someone logged in.
		log.Info("shutting down, sealing in-flight recordings")
		close(stop)
		cancel()
		if updater.Restarting() {
			// An update: the sessions it ends are the ones the operator chose
			// to end, and SSH logins resume recording on the next agent, so
			// a drain would only keep the logins waiting meanwhile.
			_ = col.CloseWithin(updateDrain)
		} else if systemStopping() {
			// The server itself is going down, for a reboot or power-off:
			// every session ends with it whatever the agent waits for, and
			// the full drain only held the reboot up -- by half a minute on
			// any server where someone was signed in, a release upgrade's
			// reboot included. Seal promptly instead.
			log.Info("the server is shutting down; ending sessions now", "drain", shutdownDrain)
			_ = col.CloseWithin(shutdownDrain)
		} else {
			_ = col.Close()
		}
		<-listenErr
		log.Info("shutdown complete")
		return 0
	}
}

// shutdownDrain is how long an agent stopped because the server is shutting
// down waits for sessions before it disconnects them and seals their
// recordings: long enough for the person at a terminal to read why.
const shutdownDrain = 5 * time.Second

// updateDrain is how long an agent restarting for an update waits for
// sessions before it disconnects them and seals their recordings.
const updateDrain = 2 * time.Second

// askDirectApproval asks the control plane whether a direct login may go
// ahead, and waits for an admin's answer while it is held.
//
// Fails closed: a control plane that cannot be reached, an answer that cannot
// be read, or a deadline passing all refuse the login.
func askDirectApproval(ctx context.Context, rep *reporter.Client, m agent.SessionStart,
	log *slog.Logger) agent.Approval {
	type answer struct {
		ID, State, Reason, Mode string
		DecidedBy               string `json:"decidedBy"`
		Note                    string
	}
	hostname := agent.Hostname()
	var a answer
	if err := rep.Ask(ctx, "/api/v1/report/direct-login", map[string]any{
		"hostname":    hostname,
		"principal":   m.Principal,
		"client_addr": m.ClientAddr,
		"command":     m.Command,
		"auth":        m.Auth,
	}, &a); err != nil {
		log.Warn("direct login: cannot ask the control plane; refusing", "error", err)
		return agent.Approval{Reason: "Argus could not be reached to approve this login"}
	}
	for a.State == "pending" && a.ID != "" {
		var next answer
		err := rep.Ask(ctx, "/api/v1/report/direct-login/"+url.PathEscape(a.ID)+"/wait",
			map[string]any{}, &next)
		if ctx.Err() != nil {
			return agent.Approval{ID: a.ID, Reason: "nobody approved this login in time"}
		}
		if err != nil {
			// A dropped long poll is not an answer; ask again until the
			// deadline does decide.
			log.Warn("direct login: waiting for a decision failed; retrying", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			continue
		}
		next.ID = a.ID
		a = next
	}
	switch a.State {
	case "approved":
		if a.Mode == agent.DirectSSHAllow {
			return agent.Approval{Approved: true, Allowed: true}
		}
		return agent.Approval{Approved: true, ID: a.ID}
	case "expired":
		return agent.Approval{ID: a.ID, Reason: "nobody approved this login in time"}
	case "denied":
		reason := a.Reason
		if reason == "" {
			reason = "an admin denied this login"
			if a.DecidedBy != "" {
				reason = a.DecidedBy + " denied this login"
			}
			if a.Note != "" {
				reason += ": " + a.Note
			}
		}
		return agent.Approval{ID: a.ID, Reason: reason}
	}
	return agent.Approval{ID: a.ID, Reason: "Argus did not approve this login"}
}

func runShim(args []string) int {
	fs := flag.NewFlagSet("shim", flag.ExitOnError)
	socket := fs.String("socket", agent.SocketPath, "collector socket")
	// Accepted and ignored. An sshd_config written before the gateway was
	// retired still passes it, and a ForceCommand that fails on an unknown flag
	// refuses every login on the host.
	_ = fs.String("gateway-keys", "", "ignored: no longer used")
	_ = fs.String("gateways", "", "ignored: no longer used")
	_ = fs.Bool("skip-brokered", false, "ignored: no longer used")
	failOpen := fs.Bool("fail-open", false, "allow unrecorded sessions when the collector is down")
	breakGlass := fs.String("break-glass", strings.Join(agent.DefaultBreakGlassGroups, ","),
		`groups that may log in unrecorded while the agent is down (root always may); "none" turns it off`)
	shell := fs.String("shell", "", "override the login shell")
	_ = fs.Parse(args)

	var groups []string
	for _, g := range strings.Split(*breakGlass, ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	return agent.RunShim(agent.ShimConfig{
		SocketPath:       *socket,
		FailOpen:         *failOpen,
		BreakGlassGroups: groups,
		Shell:            *shell,
	})
}

func runScan(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	shimPath := fs.String("shim", agent.DefaultShimPath, "path sshd should invoke")
	asJSON := fs.Bool("json", false, "emit JSON")
	_ = fs.Parse(args)

	p, err := agent.Scan(agent.DefaultScanConfig(*shimPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "argus-agent: %v\n", err)
		return 2
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(p)
		return 0
	}

	rating := p.Rating()
	fmt.Printf("host       %s\n", p.Hostname)
	fmt.Printf("posture    %s\n", rating)
	fmt.Printf("recorder   %s\n", yesNo(p.ShimInstalled, "installed", "NOT INSTALLED"))
	fmt.Printf("cert auth  %s\n", yesNo(p.TrustedCAConfigured, "configured", "not configured"))
	fmt.Printf("passwords  %s\n", yesNo(!p.PasswordAuthEnabled, "disabled", "ENABLED"))

	var canLogin []agent.LoginAccount
	for _, a := range p.LoginAccounts {
		if a.CanLogin {
			canLogin = append(canLogin, a)
		}
	}
	fmt.Printf("\n%d account(s) can log in over SSH:\n", len(canLogin))
	for _, a := range canLogin {
		fmt.Printf("  %-16s password %-8s keys %d\n", a.User, a.Password, a.Keys)
	}

	if len(p.UnmanagedKeys) > 0 {
		fmt.Printf("\n%d key(s) Argus did not issue — each can reach this host directly:\n",
			len(p.UnmanagedKeys))
		for _, k := range p.UnmanagedKeys {
			fmt.Printf("  %-10s %s  %s\n", k.User, k.Fingerprint, k.Comment)
			fmt.Printf("  %-10s %s:%d\n", "", k.File, k.Line)
		}
	}
	if len(p.Drift) > 0 {
		fmt.Printf("\nconfiguration drift:\n")
		for _, d := range p.Drift {
			fmt.Printf("  - %s\n", d)
		}
	}

	if rating == "open" {
		fmt.Print("\nThis host is UNMONITORED. A direct connection to port 22 would\n" +
			"leave no trace.")
		if shimSupported {
			fmt.Print(" Run `argus-agent install` to see what to change.\n")
		} else {
			fmt.Print(" Recording direct logins is not available on this platform\n" +
				"yet: stop sshd; sessions opened from the Argus console do not use it.\n")
		}
		return 1
	}
	return 0
}

func runInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	shimPath := fs.String("shim", agent.DefaultShimPath, "path sshd will invoke")
	_ = fs.Parse(args)

	if !shimSupported {
		fmt.Fprintln(os.Stderr, "argus-agent install: direct SSH logins cannot be recorded "+
			"on this platform yet. Sessions opened from the Argus console are recorded; "+
			"to leave no unrecorded way in, stop sshd.")
		return 1
	}
	fmt.Printf(`# Argus host recording — append to /etc/ssh/sshd_config, then:
#   %s
#
# ForceCommand makes sshd run the recorder for EVERY session, including one
# opened with a standing key that never touched Argus. That is the point:
# without it, a bypass is invisible. Sessions opened from the Argus console do
# not use sshd at all; they reach the agent over its tunnel.

ForceCommand %s shim

# Tells the recorder how each direct login signed in -- a password, or which
# key -- so the console can show it on the approval and in Activity.
ExposeAuthInfo yes

# If the agent is ever stopped, root and members of sudo, wheel or admin can
# still log in (unrecorded, with a warning and a line in the auth log) so they
# can start it again. Change who with --break-glass=group1,group2, or turn it
# off with --break-glass=none, on the ForceCommand line.

# Recommended alongside it. These remove the ability to bypass rather than
# merely recording it, which is the stronger control:
#
#   PasswordAuthentication no      # a bypass that needs no key at all
#   PermitRootLogin no             # root is unattributable to a person
#   TrustedUserCAKeys /etc/ssh/argus_ca.pub   # lets standing keys be removed

# Verify with:
#   argus-agent scan

# Databases. If this server runs Postgres and you add its databases in the
# console, the agent signs people in with a Postgres role of their own, made
# as the postgres account over the local socket (peer authentication, no
# password stored anywhere). Those roles sign in with a one-time password that
# lasts for their session, so pg_hba.conf needs this line ABOVE any "local all
# all peer" line, then: pg_ctl reload (or systemctl reload postgresql)
#
#   local   all   +argus_people   scram-sha-256
`, reloadSSHDHint, *shimPath)
	return 0
}

// loop runs fn now and then every interval until stop closes. A panic in one
// pass is logged and the next pass still runs: a heartbeat that stopped for
// good over one bad scan would make a healthy host look killed.
func loop(log *slog.Logger, what string, every time.Duration, stop <-chan struct{}, fn func()) {
	pass := func() { _ = agent.Protect(log, what, fn) }
	pass() // run once immediately so state exists before the first tick
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			pass()
		case <-stop:
			return
		}
	}
}

// loopOrNow is loop that also runs a pass whenever now is signalled.
func loopOrNow(log *slog.Logger, what string, every time.Duration, stop <-chan struct{}, now <-chan struct{}, fn func()) {
	pass := func() { _ = agent.Protect(log, what, fn) }
	pass()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			pass()
		case <-now:
			pass()
		case <-stop:
			return
		}
	}
}

func writeJSON(path string, v any, log *slog.Logger) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(dirOf(path), 0o700); err != nil {
		log.Error("create state dir", "error", err)
		return
	}
	// Write-then-rename so a reader never sees a half-written file.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Error("write state", "path", path, "error", err)
		return
	}
	_ = os.Rename(tmp, path)
}

// maxJSONL is where a local log such as sessions.jsonl starts a new file.
// The previous one is kept as <path>.1, so the log takes at most twice this
// on disk however long the agent runs; the control plane holds the record.
const maxJSONL = 16 << 20

// logOutput is where the daemon logs: stdout for journald and launchd, a
// size-bounded file under the Windows service manager.
var logOutput io.Writer = os.Stdout

func appendJSONL(path string, v any, log *slog.Logger) {
	if err := os.MkdirAll(dirOf(path), 0o700); err != nil {
		return
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() >= maxJSONL {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Error("open spool", "error", err)
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(v)
}

func dirOf(path string) string {
	if i := strings.LastIndex(path, "/"); i > 0 {
		return path[:i]
	}
	return "."
}

func yesNo(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// runProbe answers "can this host produce kernel evidence?" without starting
// the agent.
//
// Worth a command of its own because the answer decides what a recording from
// this host is worth in an audit, and an operator needs it before a session
// happens rather than after. It also exits non-zero when the answer is no, so a
// fleet check is one loop rather than log-scraping.
func runProbe() int {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	p, err := execlog.Open(context.Background(), log)
	if err != nil {
		fmt.Printf("kernel execution tracing: UNAVAILABLE\n")
		fmt.Printf("  fidelity  %s\n", execlog.FidelityPTY)
		fmt.Printf("  reason    %s\n", err)
		fmt.Println()
		fmt.Println("  Sessions on this host are recorded as terminal output only.")
		fmt.Println("  A user can obscure what they ran — base64, a sourced script, a")
		fmt.Println("  shell spawned from an editor — and none of it is distinguishable")
		fmt.Println("  from terminal output alone.")
		return 1
	}
	defer p.Close()

	fmt.Printf("kernel execution tracing: AVAILABLE\n")
	fmt.Printf("  fidelity  %s\n", execlog.FidelityEBPF)
	fmt.Println("  Commands are observed at execve, so a recording shows what ran")
	fmt.Println("  rather than what the terminal displayed.")
	return 0
}

func runEnroll(args []string) int {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	controlURL := fs.String("control-url", "", "argus-control base URL, as this host reaches it (https://)")
	token := fs.String("token", "", "single-use enrollment token from the console")
	pin := fs.String("pin", "", "sha256 pin of the control plane's key, shown beside the token")
	ca := fs.String("control-ca", "", "CA that signed the control plane's certificate; overrides --pin")
	hostname := fs.String("hostname", "", "name to enroll as; defaults to this host's name")
	stateDir := fs.String("state", agent.DefaultStateDir, "where the enrollment is kept")
	force := fs.Bool("force", false, "replace an existing enrollment (revoke the old one first)")
	_ = fs.Parse(args)

	if !isPrivileged() {
		fmt.Fprintln(os.Stderr, "argus-agent enroll: run as "+privilegedName+
			" -- the credential must not be readable by the users it records")
		return 1
	}
	// A token on the command line lands in shell history; reading it from the
	// environment is offered for anyone who would rather it did not.
	if *token == "" {
		*token = os.Getenv("ARGUS_ENROLL_TOKEN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	enr, err := agent.Enroll(ctx, agent.EnrollOptions{
		ControlURL: *controlURL, Token: *token, Pin: *pin, CAFile: *ca,
		Hostname: *hostname, StateDir: *stateDir, Force: *force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "argus-agent enroll: %v\n", err)
		return 1
	}
	fmt.Printf("enrolled as %s with %s\n", enr.Hostname, enr.ControlURL)
	if enr.Replaced {
		fmt.Println("took over from argus-control-host, the helper argus-control runs on its own " +
			"server; its credential is revoked")
		standDownControlHost()
	}
	switch {
	case enr.CAFile != "":
		fmt.Printf("trusting the control plane through %s\n", enr.CAFile)
	case enr.Pin != "":
		fmt.Println("WARNING: trusting the control plane by its key alone. Reports will stop\n" +
			"when its key changes. Re-enroll with --control-ca to trust its CA instead.")
	}
	fmt.Println("start it with: " + startHint)
	return 0
}

// directSSHState is what the agent keeps of the direct SSH setting across a
// restart: the mode for every account, and the accounts the console names.
type directSSHState struct {
	Mode     string            `json:"mode"`
	Accounts map[string]string `json:"accounts,omitempty"`
}

// saveDirectSSHState writes the setting by rename, so a crash mid-write
// leaves the previous one rather than half of this one.
func saveDirectSSHState(path string, st directSSHState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// outageState is what the agent keeps across a restart of who may log in
// while the control plane cannot be reached, and when it last answered.
type outageState struct {
	AfterMinutes int       `json:"after_minutes"`
	Groups       []string  `json:"groups,omitempty"`
	Heard        time.Time `json:"heard"`
}

// saveOutageState writes it by rename, like saveDirectSSHState.
func saveOutageState(path string, st outageState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// envOr is the environment variable's value, or def when it is unset or empty.
func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
