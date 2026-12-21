// Command argus-control is the Argus control plane.
//
// It is the system of record: assets, sessions, agent liveness and the
// hash-chained audit log. The console reads from it and opens sessions through
// it; agents report into it and hold the tunnels it opens sessions over.
//
// Sessions open through it, so an outage stops new sessions from the console.
// It does not lose evidence: agents record on the host, spool what they could
// not report and reconcile when it returns.
//
//	argus-control --config control.yaml
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	awscloud "github.com/gsoultan/argus/internal/control/cloud/aws"
	azurecloud "github.com/gsoultan/argus/internal/control/cloud/azure"
	gcpcloud "github.com/gsoultan/argus/internal/control/cloud/gcp"
	"github.com/gsoultan/argus/internal/control/confexpand"
	"github.com/gsoultan/argus/internal/control/servertls"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"gopkg.in/yaml.v3"

	"github.com/gsoultan/argus/internal/auth"
	"github.com/gsoultan/argus/internal/control"
	"github.com/gsoultan/argus/internal/logquiet"
	"github.com/gsoultan/argus/internal/notify"
	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tlsconfig"
	"github.com/gsoultan/argus/internal/tunnel"
)

var version = "dev"

type config struct {
	Listen string `yaml:"listen,omitempty"`
	// ConsoleListen optionally moves the human surface to its own address.
	//
	// Empty, which is the default, means one listener serves everything --
	// unchanged from before this existed. Set it and the two surfaces split:
	// `listen` carries only what agents post to, and this carries
	// only what a person signs in to. That lets the console be bound somewhere
	// narrow without taking the fleet's reporting with it, which is the reason
	// `listen` cannot simply be moved to loopback.
	ConsoleListen  string            `yaml:"console_listen,omitempty"`
	DatabaseURL    string            `yaml:"database_url,omitempty"`
	AllowedOrigins []string          `yaml:"allowed_origins,omitempty"`
	UserTokens     map[string]string `yaml:"user_tokens,omitempty"`
	ReporterToken  string            `yaml:"reporter_token,omitempty"`
	// AgentStaleAfter is how long an agent may be silent before the fleet is
	// told. Short on purpose: silence is how a killed agent looks.
	AgentStaleAfter time.Duration `yaml:"agent_stale_after,omitempty"`
	// AgentKeepRecordingsDays is how long each server keeps its own copy of
	// a recording once this control plane has verified and stored it. Zero
	// leaves it to the agent (7 days); -1 keeps it for ever. Never applies
	// to a recording the control plane does not have.
	AgentKeepRecordingsDays int `yaml:"agent_keep_recordings_days,omitempty"`
	// RecordingsArchiveAfterDays is how old a stored recording is before it
	// is recompressed harder and moved under archive/, where it is still
	// replayed from the console. Zero is the default (30); -1 never
	// archives.
	RecordingsArchiveAfterDays int `yaml:"recordings_archive_after_days,omitempty"`
	// RecordingsArchiveStorageClass is the bucket storage class archived
	// recordings are stored in, such as STANDARD_IA or GLACIER_IR. Empty is
	// the bucket's default. Only classes that read back at once are allowed.
	RecordingsArchiveStorageClass string `yaml:"recordings_archive_storage_class,omitempty"`
	// AgentReleasesURL is where agents download a new version from when the
	// console updates them: <url>/v<version>/<package>, with checksums.txt
	// beside it. Empty is the project's GitHub releases; set it to a mirror
	// for servers that cannot reach GitHub.
	AgentReleasesURL string `yaml:"agent_releases_url,omitempty"`
	// AndroidAPK is a built Argus app for Android, signed with this
	// deployment's key, handed to phones from the console's add-a-device
	// page. Empty sends them to the project's release of this version.
	AndroidAPK string `yaml:"android_apk,omitempty"`
	// Cloud says how argus-control reaches cloud accounts under Cloud in
	// the console. There are no keys here: each account is reached by
	// assuming a role in it from this host's own identity.
	Cloud *cloudConfig `yaml:"cloud,omitempty"`
	// AgentReleaseCheck is whether the console asks every few hours for the
	// newest release, to offer agents a version newer than its own. On
	// unless set to false.
	AgentReleaseCheck *bool `yaml:"agent_release_check,omitempty"`
	// ClockReference is a URL the control plane asks, every half hour, for
	// the time (its Date header), to know whether its own clock is right
	// and so judge every server's clock against the right time. Empty is
	// the GitHub API; "off" asks nothing, and servers are then set against
	// this control plane's clock only, which is never acted on alone.
	ClockReference string `yaml:"clock_reference,omitempty"`
	// AgentReleasesAPI is where that list of releases is read, in the shape
	// GitHub's releases API answers. Empty is the project's GitHub releases,
	// and is not asked when agent_releases_url names a mirror: set this as
	// well for the mirror's own list.
	AgentReleasesAPI string          `yaml:"agent_releases_api,omitempty"`
	Storage          *storage.Config `yaml:"storage,omitempty"`
	// RecordingsDir is where recordings agents ship are kept when there is
	// no object storage. Empty means /var/lib/argus-control/recordings when
	// that directory exists, and beside the config file otherwise.
	RecordingsDir string `yaml:"recordings_dir,omitempty"`
	// SigningSecret signs session cookies and terminal tickets.
	SigningSecret string `yaml:"signing_secret,omitempty"`
	ConsoleURL    string `yaml:"console_url,omitempty"`
	// TLS serves the API over HTTPS. Strongly recommended: session cookies,
	// recordings and the audit log all cross this listener.
	TLS *tlsConfig `yaml:"tls,omitempty"`
	// BehindTLSProxy marks that something in front terminates TLS. Cookies must
	// still be Secure in that case, even though this process speaks plain HTTP.
	BehindTLSProxy bool  `yaml:"behind_tls_proxy,omitempty"`
	SecureCookies  *bool `yaml:"secure_cookies,omitempty"`
	// WebSetup offers the console's /setup page while no account exists.
	// Default on; false leaves `argus-control users add` as the only way to
	// make the first one.
	WebSetup *bool `yaml:"web_setup,omitempty"`
	// ControlHost is whether argus-control looks after its own server
	// through the helper its package ships (argus-control-host): cleaning
	// its logs, updating its packages, growing its disks and opening a
	// terminal on it from the console. On unless set to false.
	ControlHost *bool `yaml:"control_host,omitempty"`
	// ControlHostListen is the loopback address the helper reaches
	// argus-control on when argus-control does not serve its own TLS (behind
	// a proxy or a tunnel such as cloudflared, or plain HTTP). Only this
	// server can connect to it. Default 127.0.0.1:8449.
	ControlHostListen string `yaml:"control_host_listen,omitempty"`
	// SetupTokenFile is where the one-time setup token is written. Empty
	// means /var/lib/argus-control/setup-token when that directory exists, which the
	// packaged unit can write, and beside the config file otherwise.
	SetupTokenFile string `yaml:"setup_token_file,omitempty"`
	// RateLimit bounds the authentication surface. Omit for defaults, which
	// are already appropriate — a person never reaches them, a script does.
	RateLimit  *rateLimitConfig `yaml:"rate_limit,omitempty"`
	SessionTTL time.Duration    `yaml:"session_ttl,omitempty"`
	// TerminalReattachWindow is how long a browser terminal's shell keeps
	// running after its connection drops, for the person to come back to.
	// 5m.
	TerminalReattachWindow time.Duration `yaml:"terminal_reattach_window,omitempty"`
	// TerminalKeepRunning is how long, past that, a shell nobody came back
	// to is still kept while a command runs in it (an upgrade, a
	// migration). 4h; a negative duration turns it off.
	TerminalKeepRunning time.Duration `yaml:"terminal_keep_running,omitempty"`
	// RequireMFA is which accounts must set up a second factor before they
	// may do anything else in the console: "all" (the default),
	// "privileged" (owners, admins and approvers), or "off".
	RequireMFA string `yaml:"require_mfa,omitempty"`
	// TemporaryPasswordTTL is how long the temporary password a person is
	// sent when added keeps working if unused. 72h.
	TemporaryPasswordTTL time.Duration `yaml:"temporary_password_ttl,omitempty"`
	// AllowBrowserChange stops refusing a session cookie presented by a
	// different browser than the one that signed in. Default false: such a
	// cookie was copied, and is refused and revoked.
	AllowBrowserChange bool          `yaml:"allow_browser_change,omitempty"`
	TicketTTL          time.Duration `yaml:"ticket_ttl,omitempty"`
	LogLevel           string        `yaml:"log_level,omitempty"`
	// Alerts tells administrators, by email, Telegram or a push notification
	// through Firebase Cloud Messaging, every time somebody opens a session.
	// Omit for none.
	Alerts *alertsConfig `yaml:"alerts,omitempty"`
	// Console serves the web console from this process. Omit to serve the API
	// alone, as every deployment did before the console shipped in a package.
	Console *consoleConfig `yaml:"console,omitempty"`
	// Tunnel is where agents hold their outbound connections. The HTTPS
	// fallback is always served on `listen`; QUIC needs its own UDP address.
	Tunnel *tunnelConfig `yaml:"tunnel,omitempty"`
}

type tunnelConfig struct {
	// QUICListen is a UDP address for agents' QUIC connections, typically the
	// same port as `listen` (":8080"). Empty leaves QUIC off; agents then use
	// the HTTPS fallback, which works but is less smooth on a lossy network.
	// Needs `tls`: QUIC is always encrypted, with this process's certificate.
	QUICListen string `yaml:"quic_listen,omitempty"`
}

type consoleConfig struct {
	// Dir is where the package installs the built console.
	Dir string `yaml:"dir,omitempty"`
	// FleetURL is where servers reach the control plane, when it is not the
	// console's own address -- behind a Cloudflare Tunnel, for one. "Add a
	// server" puts it in the enrollment command.
	FleetURL string `yaml:"fleet_url,omitempty"`
}

type alertsConfig struct {
	Email    *notify.EmailConfig    `yaml:"email,omitempty"`
	Telegram *notify.TelegramConfig `yaml:"telegram,omitempty"`
	FCM      *notify.FCMConfig      `yaml:"fcm,omitempty"`
	// SignIn is who is told when someone signs in to the console; see
	// signin_alerts.go.
	SignIn *signInAlertsConfig `yaml:"sign_in,omitempty"`
	// ServerConnected is when administrators are told, by email and
	// Telegram, that a server connected: "first" (the default), "every" or
	// "off".
	ServerConnected string `yaml:"server_connected,omitempty"`
	// OutsideCheck is a check-in service argus-control calls while it is
	// up, so that something outside Argus notices when it stops. Omit for
	// none; see control_liveness.go.
	OutsideCheck *outsideCheckConfig `yaml:"outside_check,omitempty"`
}

// outsideCheckConfig is alerts.outside_check. URL is usually a ${file:...}
// reference, because the address is the service's secret.
type outsideCheckConfig struct {
	URL string `yaml:"url"`
	// Every is "1m" (the default) or "5m".
	Every string `yaml:"every,omitempty"`
}

// outsideCheck is the setting as the API takes it.
func (c *alertsConfig) outsideCheck() (control.OutsideCheck, error) {
	if c == nil || c.OutsideCheck == nil || strings.TrimSpace(c.OutsideCheck.URL) == "" {
		return control.OutsideCheck{}, nil
	}
	o := c.OutsideCheck
	if err := control.ValidOutsideCheckURL(strings.TrimSpace(o.URL)); err != nil {
		return control.OutsideCheck{}, fmt.Errorf("alerts.outside_check.url: %w", err)
	}
	if !control.ValidOutsideCheckEvery(o.Every) {
		return control.OutsideCheck{}, fmt.Errorf("alerts.outside_check.every is %q; use 1m or 5m", o.Every)
	}
	every := time.Minute
	if o.Every == "5m" {
		every = 5 * time.Minute
	}
	return control.OutsideCheck{URL: strings.TrimSpace(o.URL), Every: every}, nil
}

// alertSenders builds a sender per configured channel.
//
// A channel that is present but incomplete stops start-up rather than being
// skipped: an administrator who configured alerts believes they will hear
// about every session, and a typo that silently turned that off would leave
// them believing it.
func alertSenders(cfg *alertsConfig) ([]notify.Sender, error) {
	if cfg == nil {
		return nil, nil
	}
	var out []notify.Sender
	if cfg.Email != nil {
		e, err := notify.NewEmail(*cfg.Email)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if cfg.Telegram != nil {
		t, err := notify.NewTelegram(*cfg.Telegram, &http.Client{Timeout: 15 * time.Second})
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if cfg.FCM != nil {
		f, err := notify.NewFCM(*cfg.FCM, &http.Client{Timeout: 15 * time.Second})
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

type rateLimitConfig struct {
	// TrustedProxies are networks whose X-Forwarded-For is believed. Leave
	// empty when reached directly: trusting a header the client sets lets an
	// attacker both evade their own limit and throttle somebody else.
	TrustedProxies   []string `yaml:"trusted_proxies,omitempty"`
	LoginPerMinute   int      `yaml:"login_per_minute,omitempty"`
	FailuresPerHour  int      `yaml:"failures_per_hour,omitempty"`
	TicketsPerMinute int      `yaml:"tickets_per_minute,omitempty"`
	// AccountFailuresPerHour bounds wrong passwords for one account from
	// every address together. Browsers that signed in to it before are
	// exempt, so it cannot be used to lock the account holder out. 10.
	AccountFailuresPerHour int `yaml:"account_failures_per_hour,omitempty"`
	// AccountCodeFailuresPerHour bounds wrong second-factor codes for one
	// account. 5.
	AccountCodeFailuresPerHour int `yaml:"account_code_failures_per_hour,omitempty"`
}

type tlsConfig struct {
	CertFile string `yaml:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty"`
	// ClientCAFile enables mutual TLS on the reporter endpoints, so an agent
	// proves which host it is rather than only that it holds a token
	// identical on every host.
	ClientCAFile string `yaml:"client_ca_file,omitempty"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "argus-control: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var configPath, setupListen string
	var showVersion bool
	flag.StringVar(&configPath, "config", "", "path to config file (default "+defaultConfigPath()+")")
	flag.StringVar(&setupListen, "setup-listen", ":8080",
		"where the setup page listens while there is no configuration yet")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("argus-control %s\n", version)
		return nil
	}
	if configPath == "" {
		configPath = defaultConfigPath()
	}

	// These need no configuration: the helper runs as root and reads none
	// of the control plane's, and the release build lists migrations.
	switch flag.Arg(0) {
	case "update-apply":
		return runUpdateApply(flag.Args()[1:])
	case "migrations":
		return runMigrations(flag.Args()[1:])
	}

	if flag.NArg() > 0 {
		backupStateDir = filepath.Join(filepath.Dir(configPath), "backup")
		path, err := commandConfig(configPath)
		if err != nil {
			return err
		}
		return runCommand(path)
	}

	sig, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	boot := slog.New(slog.NewTextHandler(os.Stdout, nil))

	// Round until stopped: set up if there is nothing to run on, run, and run
	// again on the new file whenever the Settings page saves one.
	reloaded := false
	for {
		loc, err := locateConfig(configPath)
		if err != nil {
			return err
		}
		if loc.Path == "" {
			if err := runInstall(sig, loc, setupListen, boot); err != nil {
				if errors.Is(err, errStopped) {
					return nil
				}
				return err
			}
			continue
		}
		err = serve(sig, loc)
		var startErr *startupError
		switch {
		case errors.Is(err, errReload):
			reloaded = true
			continue
		case reloaded && errors.As(err, &startErr) && restorePrevious(loc):
			// The console saved settings the control plane cannot start on.
			// Exiting would leave it down until someone edits the file by
			// hand, which is what the Settings page exists to avoid.
			boot.Error("the saved settings did not start; went back to the previous ones",
				"error", startErr.err, "config", loc.Managed)
			setApplyError(startErr.err.Error())
			reloaded = false
			continue
		default:
			return err
		}
	}
}

// errReload is serve returning so the loop starts it again on a new file.
var errReload = errors.New("reloading settings")

// startupError is a failure before the control plane was serving: the
// configuration, not something that happened while running.
type startupError struct{ err error }

func (e *startupError) Error() string { return e.err.Error() }
func (e *startupError) Unwrap() error { return e.err }

// restorePrevious puts back the file a save from the console replaced.
func restorePrevious(loc configLocation) bool {
	prev := loc.Managed + ".previous"
	if _, err := os.Stat(prev); err != nil {
		return false
	}
	return os.Rename(prev, loc.Managed) == nil
}

// runCommand runs a subcommand against the configuration at path.
func runCommand(configPath string) error {
	// `argus-control audit verify` recomputes the stored chain. Used by the
	// restore drill and by whatever schedules integrity checks.
	if flag.NArg() >= 2 && flag.Arg(0) == "audit" && flag.Arg(1) == "verify" {
		return runAuditVerify(configPath)
	}

	// The fleet recovery key: see recovery.go.
	if flag.Arg(0) == "rekey" {
		return runRekey(configPath, flag.Args()[1:])
	}
	if flag.Arg(0) == "recovery-key" {
		return runRecoveryCommand(configPath, flag.Args()[1:])
	}

	// `argus-control services plan`: what the upgrade will switch on for
	// each organization, read before upgrading; see services.go.
	if flag.NArg() >= 2 && flag.Arg(0) == "services" && flag.Arg(1) == "plan" {
		return runServicesPlan(configPath)
	}

	// `argus-control backup run|verify`: see backup.go.
	if flag.Arg(0) == "backup" {
		return runBackup(configPath, flag.Args()[1:])
	}

	// `argus-control users add <email>` creates a local account. A deployment
	// needs one before anyone can sign in, and seeding a default administrator
	// with a known password would be shipping a backdoor.
	if flag.NArg() >= 2 && flag.Arg(0) == "users" {
		switch flag.Arg(1) {
		case "add":
			return runUsersAdd(configPath, flag.Args()[2:])
		case "list":
			return runUsersList(configPath)
		// Revoking access is the other half of creating it, and until these
		// existed only the first half did: disabled_at was read on every
		// sign-in and written by nothing.
		case "disable":
			return runUsersSetDisabled(configPath, flag.Args()[2:], true)
		case "enable":
			return runUsersSetDisabled(configPath, flag.Args()[2:], false)
		// Getting an administrator back in when the console cannot: see
		// docs/admin-recovery.md.
		case "reset-mfa":
			return runUsersResetMFA(configPath, flag.Args()[2:])
		case "set-password":
			return runUsersSetPassword(configPath, flag.Args()[2:])
		case "set-role":
			return runUsersSetRole(configPath, flag.Args()[2:])
		case "sign-out":
			return runUsersSignOut(configPath, flag.Args()[2:])
		default:
			return fmt.Errorf("unknown users command %q: add, list, disable, enable, "+
				"reset-mfa, set-password, set-role, sign-out", flag.Arg(1))
		}
	}
	return fmt.Errorf("unknown command %q: audit verify, backup run|verify, services plan, rekey, recovery-key replace, "+
		"users add|list|disable|enable|reset-mfa|set-password|set-role|sign-out",
		strings.Join(flag.Args(), " "))
}

// serve runs the control plane on the configuration at loc until a signal,
// or until the Settings page saves a new one (errReload).
func serve(sig context.Context, loc configLocation) (retErr error) {
	// Anything that fails before the listeners are up is the configuration's
	// fault, which the main loop can undo when a save from the console caused it.
	started := false
	defer func() {
		if retErr != nil && !started && !errors.Is(retErr, errReload) {
			retErr = &startupError{err: retErr}
		}
	}()
	cfg, err := loadConfig(loc.Path)
	if err != nil {
		return err
	}

	// A line that repeats is written once every few minutes with a count,
	// not on every retry: see internal/logquiet.
	log := slog.New(logquiet.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: logquiet.ParseLevel(cfg.LogLevel),
	}), 0))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A nil interface when there is no bucket; see storage.Open.
	var storageClient storage.Bucket

	store, err := control.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	// Every query from here on must say which organization it is for. A
	// request that reached the store without one is refused rather than
	// answered from the default organization's tables.
	store.Strict = true
	// What this process does on its own behalf -- the start-up checks below --
	// is the platform's, which is the default organization.
	pctx := control.PlatformContext(ctx)
	log.Info("database ready, migrations applied")
	store.SetMFAKey(control.MFAKeyFromSecret(cfg.SigningSecret))
	go sealAuthenticatorSecrets(pctx, store, log)

	if cfg.Storage != nil {
		sc, err := storage.Open(*cfg.Storage, log)
		if err != nil {
			return fmt.Errorf("object storage: %w", err)
		}
		if sc != nil {
			if err := sc.EnsureBucket(ctx); err != nil {
				return fmt.Errorf("object storage: %w", err)
			}
			log.Info("serving recordings from object storage", "bucket", sc.Name())
			storageClient = sc
		}
	}
	if storageClient == nil {
		// Said once, loudly, at startup. Without object storage every recording
		// and the audit chain exist only in this database, on this host --
		// which means whoever compromises the host can delete the record of
		// having done so. The threat model in the console tells operators to
		// replicate the audit log somewhere the gateway cannot write; this is
		// the binary noticing that they have not.
		log.Warn("no object storage configured: recordings and the audit archive have no copy outside this database",
			"fix", "set storage: in the config to an S3-compatible bucket the control plane can write but not delete from")
	}

	var signer *auth.Signer
	if cfg.SigningSecret != "" {
		signer, err = auth.NewSigner(cfg.SigningSecret)
		if err != nil {
			return err
		}
		defer signer.Close()
		signer.SetRedeemer(store)
	}

	rl := control.ThrottleConfig{}
	if cfg.RateLimit != nil {
		rl = control.ThrottleConfig{
			TrustedProxies:   cfg.RateLimit.TrustedProxies,
			LoginPerMinute:   cfg.RateLimit.LoginPerMinute,
			FailuresPerHour:  cfg.RateLimit.FailuresPerHour,
			TicketsPerMinute: cfg.RateLimit.TicketsPerMinute,

			AccountFailuresPerHour:     cfg.RateLimit.AccountFailuresPerHour,
			AccountCodeFailuresPerHour: cfg.RateLimit.AccountCodeFailuresPerHour,
		}
	}
	throttles, err := control.NewThrottles(rl)
	if err != nil {
		return fmt.Errorf("rate limit configuration: %w", err)
	}
	defer throttles.Close()
	if len(rl.TrustedProxies) == 0 {
		log.Info("rate limiting keyed on the peer address",
			"detail", "forwarding headers are ignored; set rate_limit.trusted_proxies "+
				"if a load balancer terminates connections in front of this")
	}

	senders, err := alertSenders(cfg.Alerts)
	if err != nil {
		return err
	}
	alerts := notify.NewDispatcher(senders, cfg.ConsoleURL, log)
	if alerts != nil {
		names := make([]string, len(senders))
		for i, s := range senders {
			names[i] = s.Name()
		}
		log.Info("session alerts on", "channels", names)
	}

	api := control.NewAPI(store, log)
	reload := make(chan struct{}, 1)
	api.Settings = &settingsBackend{loc: loc, cfg: cfg, reload: reloadAfter(reload)}
	renewManagedCert(ctx, loc, cfg, log)
	replica, _ := os.Hostname()
	api.Tunnels = control.NewTunnelHub(store, log, replica)
	defer api.Tunnels.Close()
	// Sessions through an agent's tunnel are authorised by a grant signed
	// with a key derived from the signing secret, so every replica holds the
	// same one and an existing configuration needs nothing new.
	if cfg.SigningSecret != "" {
		if api.Tunnels.GrantKey, err = tunnel.GrantKeyFromSecret(cfg.SigningSecret); err != nil {
			return err
		}
	}
	api.AgentKeepRecordings = agentKeepRecordings(cfg.AgentKeepRecordingsDays)
	if err := checkArchiveClass(cfg.Storage, cfg.RecordingsArchiveStorageClass); err != nil {
		return err
	}
	api.ArchiveAfter = archiveAfter(cfg.RecordingsArchiveAfterDays)
	api.ArchiveStorageClass = cfg.RecordingsArchiveStorageClass
	api.Alerts = alerts
	signIns, err := signInNotifier(cfg.Alerts, cfg.ConsoleURL, log)
	if err != nil {
		return err
	}
	api.SignInAlerts = signIns
	api.SignInPolicy = signInConfigOf(cfg.Alerts).policy()
	locMode := signInConfigOf(cfg.Alerts).locationMode()
	if !control.ValidLocationMode(string(locMode)) {
		return fmt.Errorf("alerts.sign_in.location is %q; use proxy, lookup or off", locMode)
	}
	// Assigned only when there is one: a nil Locator stays a nil interface.
	if l := control.NewLocator(locMode, throttles.FromTrustedProxy, nil); l != nil {
		api.Locate = l
	}
	serverAlerts := ""
	if cfg.Alerts != nil {
		serverAlerts = cfg.Alerts.ServerConnected
	}
	if !control.ValidServerAlertPolicy(serverAlerts) {
		return fmt.Errorf("alerts.server_connected is %q; use first, every or off", serverAlerts)
	}
	api.ServerAlerts = control.ServerAlertPolicy(serverAlerts)
	outside, err := cfg.Alerts.outsideCheck()
	if err != nil {
		return err
	}
	api.OutsideCheck = outside
	api.Tunnels.OnConnect = api.ServerConnected
	if signIns != nil {
		log.Info("sign-in alerts on", "email", signIns.EmailOn(), "telegram", signIns.TelegramOn(),
			"admins", api.SignInPolicy.Admins, "person", api.SignInPolicy.Person, "every", api.SignInPolicy.Every)
	}
	api.Version, api.AgentReleasesURL = version, cfg.AgentReleasesURL
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.AgentReleasesURL)), "http://") {
		// Agents refuse it (agent.checkReleaseURL): over plain http the
		// package and its checksums could both be replaced in transit.
		log.Warn("agent_releases_url is plain http://; agents will refuse to update from it",
			"agent_releases_url", cfg.AgentReleasesURL,
			"detail", "serve the mirror over https://, or leave agent_releases_url unset for GitHub")
	}
	api.AndroidAPK = cfg.AndroidAPK
	if (cfg.AgentReleaseCheck == nil || *cfg.AgentReleaseCheck) &&
		(cfg.AgentReleasesURL == "" || cfg.AgentReleasesAPI != "") {
		api.Releases = &control.ReleaseWatcher{API: cfg.AgentReleasesAPI, Log: log}
		go api.Releases.Run(ctx)
	}
	if ref := strings.TrimSpace(cfg.ClockReference); ref != "off" {
		api.ClockRef = &control.ClockReference{URL: ref, Log: log}
		go api.ClockRef.Run(ctx)
	}
	api.Backups = &control.ControlBackups{StateDir: filepath.Join(loc.dataDir(), "backup")}
	api.Updates = &control.ControlUpdater{
		Dir: updateDir(loc), ReleasesURL: cfg.AgentReleasesURL, Log: log,
		Unsupported: control.ControlUpdateSupport(updateDir(loc)),
	}
	if cfg.Console != nil {
		api.FleetURL = cfg.Console.FleetURL
	}
	if cfg.Console != nil && cfg.Console.Dir != "" {
		h, err := control.NewConsoleHandler(control.ConsoleConfig{
			Dir: cfg.Console.Dir, Version: version,
			FleetURL: cfg.Console.FleetURL,
		})
		if err != nil {
			return err
		}
		// Assigned only when built: a nil *consoleHandler in the interface
		// field would be a non-nil handler that panics.
		api.Console = h
		log.Info("serving the console", "dir", cfg.Console.Dir)
	}
	api.SetThrottles(throttles)
	api.SetStorage(storageClient)
	if storageClient != nil {
		// Recordings this host kept before the bucket was configured are
		// copied into it, and replay from here until they are.
		if dir, ok := localRecordings(cfg, loc.Path); ok {
			api.CopyRecordingsFromHost(ctx, storageClient, dir, 15*time.Minute)
		}
	}
	if storageClient == nil {
		// No bucket: keep what agents ship on this host, so a session can
		// still be replayed from the console. Without this, an install
		// that never configured object storage -- which the setup page does
		// not ask about -- left every recording on the server it was made on.
		dir, err := storage.NewDir(recordingsDir(cfg.RecordingsDir, loc.Path))
		if err != nil {
			return err
		}
		api.SetRecordingDir(dir)
		log.Info("serving recordings from this host; configure object storage to keep them off it",
			"dir", dir.Root())
	}
	// After the store is set: the archive reads and writes it.
	go api.RunRecordingArchive(ctx, time.Hour)
	go api.RunOrgRecordingCopies(ctx, 15*time.Minute)
	api.SetCloudIdentities("aws", cfg.Cloud.cloudIdentities())
	api.SetCloudIdentities("gcp", cfg.Cloud.gcpCloudIdentities())
	api.SetCloudIdentities("azure", cfg.Cloud.azureCloudIdentities())
	go api.RunCloudSync(ctx, control.CloudSyncInterval)
	go api.RunCloudSchedules(ctx, time.Minute)
	go api.RunScaleGroups(ctx, time.Minute)
	go api.RunCloudCosts(ctx, 30*time.Minute)
	// The bell's daily digest of what is waiting to be updated.
	go api.RunUpdateDigest(ctx, control.UpdateDigestInterval)
	go api.RunResourceWatch(ctx, control.ResourceWatchInterval)
	// Streaming replicas Argus made: lag, and the bell when one falls behind.
	go api.RunReplicaWatch(ctx, control.ReplicaWatchInterval)
	go api.RunCDCWatch(ctx, control.CDCWatchInterval)
	go api.RunMaintSurveys(ctx, control.MaintSurveyInterval)
	go api.RunMaintPlans(ctx, control.MaintPlanInterval)
	go api.RunClusterWatch(ctx, control.ClusterWatchInterval)
	// argus-secret servers: rules out, read logs in; see secrets_servers.go.
	go api.RunSecretsSync(ctx, control.SecretsSyncInterval)
	// This control server saying it is alive, the outage record, and the
	// outside check-in; see control_liveness.go.
	go api.RunLiveness(ctx)
	// Website checks: every minute, confirmed before a site is called down;
	// see websites.go.
	go api.RunWebsiteChecks(ctx)
	// Networks: connected Cloudflare accounts read every 5 minutes, and the
	// bell when a VPN link, cloud VPN or tunnel goes down; see networks.go.
	go api.RunCloudflareSync(ctx, control.CloudflareSyncInterval)
	go api.RunNetworkWatch(ctx, control.NetworkWatchInterval)
	// Cookies must be Secure whenever the browser reaches Argus over HTTPS,
	// which includes the case where a proxy terminates TLS and this process
	// only ever sees plain HTTP.
	secureCookies := cfg.TLS != nil || cfg.BehindTLSProxy
	if cfg.SecureCookies != nil {
		secureCookies = *cfg.SecureCookies
	}
	if !secureCookies {
		log.Warn("session cookies are NOT marked Secure",
			"detail", "they will be sent over plain HTTP and can be captured in "+
				"transit; acceptable for local development only")
	}
	api.SetAuth(signer, cfg.ConsoleURL, secureCookies)
	api.SessionTTL = cfg.SessionTTL
	api.TerminalReattachWindow = cfg.TerminalReattachWindow
	api.TerminalKeepRunning = cfg.TerminalKeepRunning
	api.TicketTTL = cfg.TicketTTL
	if !control.ValidMFAPolicy(cfg.RequireMFA) {
		return fmt.Errorf("require_mfa is %q; use all, privileged or off", cfg.RequireMFA)
	}
	api.RequireMFA = control.MFAPolicy(cfg.RequireMFA)
	api.TemporaryPasswordTTL = cfg.TemporaryPasswordTTL
	api.AllowBrowserChange = cfg.AllowBrowserChange
	if api.AllowBrowserChange {
		log.Warn("allow_browser_change is on",
			"detail", "a session cookie copied into another browser keeps working")
	}
	if api.RequireMFA == control.MFAOff {
		log.Warn("require_mfa is off",
			"detail", "owners and admins can sign in with a password alone; one phished "+
				"password is then every host this control plane brokers")
	}
	api.UserTokens = cfg.UserTokens

	// Static tokens are a bootstrap convenience and nothing more. The moment a
	// deployment has a real way in -- one local account -- honouring them would
	// mean a string in a config file walking past the password and second
	// factor that account was given.
	//
	// Refused, not ignored. A deployment that thinks its dev token still works
	// will use it, and finding out at the wrong moment is the whole problem.
	if len(cfg.UserTokens) > 0 {
		accounts, err := store.AnyAccountExists(pctx)
		if err != nil {
			return fmt.Errorf("cannot tell whether local accounts exist: %w", err)
		}
		if accounts {
			return errors.New("user_tokens is set and local accounts exist.\n" +
				"Remove user_tokens: a bearer token in a config file must not stand in " +
				"for a password and a second factor")
		}
		log.Warn("static console tokens are active",
			"detail", "no local accounts yet, so these are the only way in; create "+
				"an account with `argus-control users add` and remove user_tokens "+
				"before this is used for anything real")
	} else {
		api.StaticTokensDisabled = true
	}
	if signer != nil && (cfg.WebSetup == nil || *cfg.WebSetup) {
		offerSetup(ctx, store, api, setupTokenPath(cfg.SetupTokenFile, loc.Managed), cfg.ConsoleURL, log)
	}
	api.ReporterToken = cfg.ReporterToken
	api.AllowedOrigins = cfg.AllowedOrigins
	api.BehindTLSProxy = cfg.BehindTLSProxy
	{
		// What stays open on this server's own firewall, whatever its lines
		// say: the ports people and agents reach argus-control on.
		quic := ""
		if cfg.Tunnel != nil {
			quic = cfg.Tunnel.QUICListen
		}
		api.FirewallProtect = control.FirewallProtectLines([]string{cfg.Listen, cfg.ConsoleListen}, quic)
	}

	// Sweep for agents that stopped reporting. This is what turns "someone
	// killed the agent" from an invisible event into a visible one.
	//
	// Once per organization: each has its own agents, sessions, tickets and
	// grants, and a sweep that ran once would only ever see the default's.
	sweep := func(ctx context.Context, t *control.Tenant) {
		log := log.With("org", t.Slug)
		n, err := store.MarkStaleAgents(ctx, cfg.AgentStaleAfter)
		if err != nil {
			log.Error("stale agent sweep failed", "error", err)
			return
		}
		// A session whose agent never came back. Closed at its
		// last report rather than at now(), and marked inferred, so
		// the record says what was observed and what was deduced.
		if closed, cerr := store.CloseAbandonedSessions(ctx, control.SessionAbandonedAfter); cerr != nil {
			log.Error("abandoned session sweep failed", "error", cerr)
		} else {
			for _, sess := range closed {
				log.Warn("closed a session nothing reported for a day",
					"session", sess.ID, "user", sess.UserEmail,
					"target", sess.Principal+"@"+sess.AssetHostname,
					"last_reported", sess.LastReportedAt)
				// One event per session, not one per sweep. An auditor
				// asking what became of a particular session has to
				// find the answer under that session.
				if _, aerr := store.AppendAudit(ctx, control.AuditEvent{
					Action:     "session.closed_unreported",
					Severity:   "warn",
					ActorEmail: "system",
					Target:     sess.ID,
					Detail: "Nothing reported " + sess.UserEmail + "'s session as " +
						sess.Principal + "@" + sess.AssetHostname + " for " +
						control.SessionAbandonedAfter.String() + ". Closed at its last " +
						"report, " + sess.LastReportedAt.Format(time.RFC3339) +
						"; the actual end was not observed.",
				}); aerr != nil {
					log.Error("could not record an inferred session close",
						"session", sess.ID, "error", aerr)
				}
			}
		}
		if _, serr := store.SweepTickets(ctx); serr != nil {
			log.Error("ticket sweep failed", "error", serr)
		}
		if _, serr := store.SweepConsoleAlerts(ctx); serr != nil {
			log.Error("console alert sweep failed", "error", serr)
		}
		if _, serr := store.SweepDataChanges(ctx); serr != nil {
			log.Error("data change sweep failed", "error", serr)
		}
		if expired, eerr := store.ExpireGrants(ctx); eerr != nil {
			log.Error("grant expiry sweep failed", "error", eerr)
		} else if expired > 0 {
			log.Info("access grants expired", "count", expired)
		}
		// Scheduled backups, retention, stale jobs and the copies a restore
		// in place kept.
		api.BackupSweep(ctx)
		api.MaintSweep(ctx)
		if n > 0 {
			log.Warn("agents went silent",
				"count", n,
				"threshold", cfg.AgentStaleAfter.String(),
				"detail", "a host whose agent stopped reporting can no longer record a bypass")
		}
	}
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := store.ForEachTenant(ctx, sweep); err != nil {
					log.Error("sweep: cannot list organizations", "error", err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	// One listener unless the console is given its own address.
	type listener struct {
		name string
		srv  *http.Server
	}
	var listeners []listener
	newServer := func(addr string, h http.Handler) *http.Server {
		return &http.Server{Addr: addr, Handler: h,
			// A client gets ten seconds to send its headers, and 64 KiB of
			// them, so a slow or bloated request cannot hold a connection.
			ReadHeaderTimeout: 10 * time.Second,
			MaxHeaderBytes:    64 << 10,
			// An idle keep-alive connection is closed after two minutes,
			// so idle sockets cannot be piled up until descriptors run
			// out. No Read/WriteTimeout: terminals, desktops and agent
			// tunnels are long-lived on purpose and set their own.
			IdleTimeout: 2 * time.Minute,
		}
	}
	if cfg.ConsoleListen == "" {
		listeners = append(listeners, listener{"control", newServer(cfg.Listen, api.Handler())})
	} else {
		listeners = append(listeners,
			listener{"fleet", newServer(cfg.Listen, api.FleetHandler())},
			listener{"console", newServer(cfg.ConsoleListen, api.ConsoleHandler())})
	}
	// The bell's event streams never end on their own, and Shutdown waits
	// for every handler: end them as it starts.
	for _, l := range listeners {
		l.srv.RegisterOnShutdown(api.StopAlertStreams)
		// Browser terminals are told the control plane is restarting, so
		// the reconnect that follows reads as the pause it is.
		l.srv.RegisterOnShutdown(api.WarnTerminalsRestarting)
	}

	if cfg.TLS != nil {
		for _, l := range listeners {
			// A listener that serves no browsers can demand a client
			// certificate at the handshake rather than per route. That is the
			// one security difference the split makes rather than merely
			// moving an address: an unauthorised caller is refused before it
			// reaches a handler at all. The combined and console listeners
			// cannot do this -- a browser has no certificate to offer -- so
			// they verify one when given and the reporter routes check for it
			// themselves, exactly as before.
			requireCert := l.name == "fleet" && cfg.TLS.ClientCAFile != ""
			l.srv.TLSConfig, err = servertls.Server(servertls.ServerOptions{
				CertFile:          cfg.TLS.CertFile,
				KeyFile:           cfg.TLS.KeyFile,
				ClientCAFile:      cfg.TLS.ClientCAFile,
				RequireClientCert: requireCert,
				Log:               log,
			})
			if err != nil {
				return err
			}
		}
		// Unchanged either way: the route-level check is what a leaked reporter
		// token still has to get past, and it does not become optional because
		// a listener happens to be strict.
		api.RequirePeerCert = cfg.TLS.ClientCAFile != ""

		// What an enrolling agent is handed to trust this process. The pin is
		// of the certificate this process serves, so it means nothing when a
		// proxy in front presents another -- there the agent uses the system
		// trust store, or a --control-ca it is given.
		if !cfg.BehindTLSProxy {
			certFile := cfg.TLS.CertFile
			api.Enroll.Pin = func() (string, error) { return tlsconfig.PinFile(certFile) }
		}
		// The internal CA, which in the packaged layout signs this process's
		// certificate as well as the fleet's. Public, so handing it over costs
		// nothing; the agent checks it verifies this server before keeping it.
		if cfg.TLS.ClientCAFile != "" {
			if api.Enroll.CAPEM, err = os.ReadFile(cfg.TLS.ClientCAFile); err != nil {
				return fmt.Errorf("read client_ca_file: %w", err)
			}
		}
	}

	// The server this process runs on, looked after through the helper the
	// package ships. Started before the listeners: it only writes a file the
	// helper waits for, and the helper retries until something answers.
	if cfg.ControlHost == nil || *cfg.ControlHost {
		plan, why := controlHostOptions(cfg, loc, api)
		if why == "" && plan.Listen != "" {
			// The helper's own listener, on loopback, serving what agents
			// reach, with the certificate it pins.
			h := api.Handler()
			if cfg.ConsoleListen != "" {
				h = api.FleetHandler()
			}
			srv := newServer(plan.Listen, h)
			if srv.TLSConfig, err = servertls.Server(servertls.ServerOptions{
				CertFile: plan.CertFile, KeyFile: plan.KeyFile, Log: log,
			}); err != nil {
				why = "the helper's own listener cannot serve TLS: " + err.Error()
			} else {
				srv.RegisterOnShutdown(api.StopAlertStreams)
				srv.RegisterOnShutdown(api.WarnTerminalsRestarting)
				listeners = append(listeners, listener{"control-host", srv})
			}
		}
		if why != "" {
			log.Warn("the console cannot look after this server", "reason", why)
		} else {
			go api.RunControlHost(ctx, plan.opts)
		}
	}

	if cfg.Tunnel != nil && cfg.Tunnel.QUICListen != "" {
		if cfg.TLS == nil {
			return errors.New("tunnel.quic_listen needs `tls`: QUIC carries this " +
				"process's certificate, and there is none configured")
		}
		qtls, err := servertls.Server(servertls.ServerOptions{
			CertFile: cfg.TLS.CertFile, KeyFile: cfg.TLS.KeyFile, Log: log,
		})
		if err != nil {
			return err
		}
		qtls.NextProtos = []string{tunnel.ALPN}
		ln, err := quic.ListenAddr(cfg.Tunnel.QUICListen, qtls, tunnel.ServerQUICConfig())
		if err != nil {
			return fmt.Errorf("tunnel.quic_listen: %w", err)
		}
		defer ln.Close()
		if udp, ok := ln.Addr().(*net.UDPAddr); ok {
			api.Tunnels.QUICPort = udp.Port
		}
		go api.ServeQUIC(ctx, ln)
		log.Info("agent tunnels: QUIC listening", "addr", ln.Addr())
	} else {
		log.Info("agent tunnels: QUIC is off; agents connect over HTTPS",
			"detail", "set tunnel.quic_listen for smoother sessions on lossy networks")
	}

	// Bound here rather than in ListenAndServe, so an address that is taken
	// is a startup failure the main loop can undo, not a crash a moment later.
	bound := make([]net.Listener, 0, len(listeners))
	defer func() {
		if !started {
			for _, ln := range bound {
				_ = ln.Close()
			}
		}
	}()
	kept := listeners[:0]
	for _, l := range listeners {
		ln, err := net.Listen("tcp", l.srv.Addr)
		if err != nil && l.name == "control-host" {
			// Only the helper on this server needs it, so a taken port costs
			// that and not the control plane.
			log.Warn("the console cannot look after this server", "reason",
				fmt.Sprintf("control_host_listen %s: %v", l.srv.Addr, err))
			continue
		}
		if err != nil {
			return fmt.Errorf("listen on %s (%s): %w", l.srv.Addr, l.name, err)
		}
		bound = append(bound, ln)
		kept = append(kept, l)
	}
	listeners = kept

	// Shutdown runs where it can be waited for, not in a goroutine.
	//
	// Shutdown closes the listener first, so ListenAndServe returns
	// ErrServerClosed straight away -- and returning on that exited the process
	// while Shutdown was still draining. A gateway posting a session report, or
	// an agent posting an audit event, had its connection cut mid-request by a
	// shutdown that called itself graceful. Those are spooled and retried, so
	// nothing was lost permanently, but the restart was dropping work it had
	// promised to finish.
	served := make(chan error, len(listeners))
	if cfg.TLS == nil {
		log.Warn("argus-control is serving PLAINTEXT HTTP",
			"detail", "session cookies, recordings and the audit log cross this "+
				"listener in the clear; configure `tls` or terminate TLS in front of it")
	}
	started = true
	// Tells an update helper waiting on this version that it is up, and
	// records how the last update ended.
	api.ControlUpdateStarted(ctx)
	for i, l := range listeners {
		l, ln := l, bound[i]
		if l.srv.TLSConfig != nil {
			log.Info("argus-control listening (TLS)",
				"version", version, "surface", l.name, "addr", l.srv.Addr,
				"mtls", cfg.TLS != nil && cfg.TLS.ClientCAFile != "" && l.name != "control-host")
		} else {
			log.Info("argus-control listening",
				"version", version, "surface", l.name, "addr", l.srv.Addr)
		}
		go func() {
			if l.srv.TLSConfig != nil {
				served <- l.srv.ServeTLS(ln, "", "")
				return
			}
			served <- l.srv.Serve(ln)
		}()
	}

	var stopping error
	select {
	case err := <-served:
		// Failed on its own; no shutdown is in flight.
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-sig.Done():
		log.Info("shutting down, finishing requests in flight")
	case <-reload:
		log.Info("settings changed from the console; restarting on them", "config", loc.Managed)
		stopping = errReload
	}
	shutdownCtx, c := context.WithTimeout(context.Background(), 10*time.Second)
	defer c()
	// Every listener, and all of them before the sweeper stops: a request
	// in flight on one must not be cut off because the other drained first.
	for _, l := range listeners {
		if err := l.srv.Shutdown(shutdownCtx); err != nil {
			log.Error("some requests did not finish before the deadline",
				"surface", l.name, "error", err)
		}
	}
	// The sweeper stops only once nothing is being served, so a request
	// already in a handler is not cut off by its own background context.
	cancel()
	for range listeners {
		<-served
	}
	// After the listeners, so an alert for a report that arrived during
	// the drain is still sent.
	alerts.Close(shutdownCtx)
	signIns.Close(shutdownCtx)
	if stopping == nil {
		log.Info("shutdown complete")
	}
	return stopping
}

// renewManagedCert keeps a certificate the control plane issued itself
// current: at start, and twice a day after, so nobody has to remember it.
func renewManagedCert(ctx context.Context, loc configLocation, cfg config, log *slog.Logger) {
	pki := loc.pki()
	if cfg.TLS == nil || filepath.Clean(cfg.TLS.CertFile) != pki.ServerCert() {
		return
	}
	hosts := urlHosts(cfg.ConsoleURL)
	if cfg.Console != nil {
		hosts = append(hosts, urlHosts(cfg.Console.FleetURL)...)
	}
	renew := func() {
		if done, err := pki.RenewServerIfDue(hosts); err != nil {
			log.Error("could not renew this control plane's certificate", "error", err)
		} else if done {
			log.Info("renewed this control plane's certificate", "file", pki.ServerCert())
		}
	}
	renew()
	go func() {
		t := time.NewTicker(12 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				renew()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func loadConfig(path string) (config, error) {
	cfg := config{
		Listen:          "127.0.0.1:8080",
		DatabaseURL:     "postgres://argus:argus@localhost:5433/argus?sslmode=disable",
		AgentStaleAfter: 2 * time.Minute,
		LogLevel:        "info",
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, errNotSetUp
	}
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	// Resolve ${VAR} and ${file:/path} references before parsing, so the file
	// on disk never has to contain a live credential.
	data, err = confexpand.Expand(data)
	if err != nil {
		return cfg, fmt.Errorf("config %s: %w", path, err)
	}

	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	absolutize(&cfg, filepath.Dir(path))

	if cfg.ReporterToken == "" {
		// Without this any host that can reach the API could write fabricated
		// sessions into the audit record.
		return cfg, fmt.Errorf("config %s: reporter_token is required", path)
	}
	return cfg, nil
}

// absolutize resolves relative paths against the config file's directory so
// the binary can be started from any working directory.
func absolutize(cfg *config, base string) {
	if cfg.TLS != nil {
		for _, f := range []*string{&cfg.TLS.CertFile, &cfg.TLS.KeyFile, &cfg.TLS.ClientCAFile} {
			if *f != "" && !filepath.IsAbs(*f) {
				*f = filepath.Join(base, *f)
			}
		}
	}
	if cfg.Console != nil && cfg.Console.Dir != "" && !filepath.IsAbs(cfg.Console.Dir) {
		cfg.Console.Dir = filepath.Join(base, cfg.Console.Dir)
	}
	if cfg.RecordingsDir != "" && !filepath.IsAbs(cfg.RecordingsDir) {
		cfg.RecordingsDir = filepath.Join(base, cfg.RecordingsDir)
	}
}

// recordingsDir decides where shipped recordings are kept without object
// storage, by the same rule as the setup token: the packaged unit may write
// only under its state directory.
func recordingsDir(configured, configPath string) string {
	if configured != "" {
		return configured
	}
	if info, err := os.Stat(packagedStateDir); err == nil && info.IsDir() {
		return filepath.Join(packagedStateDir, "recordings")
	}
	return filepath.Join(filepath.Dir(configPath), "recordings")
}

// setupTokenPath decides where the one-time setup token goes.
func setupTokenPath(configured, configPath string) string {
	if configured != "" {
		return configured
	}
	// The packaged unit runs with ProtectSystem=strict and may write only
	// here, and /etc/argus is not the place for something the service writes.
	if info, err := os.Stat(packagedStateDir); err == nil && info.IsDir() {
		return filepath.Join(packagedStateDir, "setup-token")
	}
	return filepath.Join(filepath.Dir(configPath), "setup-token")
}

// offerSetup opens the console's /setup page when nobody has an account yet.
//
// The token goes in a file only this process's user can read, never in the
// log: logs are shipped off hosts, and whoever reads the token first owns the
// deployment. A failure here costs the browser path and nothing else -- the
// control plane still starts, and `users add` still works.
func offerSetup(ctx context.Context, store *control.Store, api *control.API,
	path, consoleURL string, log *slog.Logger) {
	complete, err := store.SetupComplete(control.PlatformContext(ctx))
	if err != nil {
		log.Warn("could not tell whether setup is complete; the setup page is off", "error", err)
		return
	}
	if complete {
		// Remove a token a previous run left behind once `users add` made the
		// first account instead.
		_ = os.Remove(path)
		return
	}
	token, err := control.NewSetupToken()
	if err != nil {
		log.Warn("the setup page is off", "error", err)
		return
	}
	if err := writeSetupToken(path, token); err != nil {
		log.Warn("could not write the setup token; the setup page is off",
			"file", path, "error", err,
			"fix", "set setup_token_file to a path this user can write, or run `argus-control users add`")
		return
	}
	api.OfferSetup(token, path)
	where := "/setup on the console"
	if consoleURL != "" {
		where = strings.TrimRight(consoleURL, "/") + "/setup"
	}
	log.Info("no accounts yet: finish setup in the browser",
		"open", where, "token_file", path,
		"detail", "the page asks for the token in that file; it works once, and "+
			"`argus-control users add` works too")
}

// writeSetupToken writes the token readable by this user alone. The old file
// goes first: rewriting an existing file keeps its mode, which may be wider.
func writeSetupToken(path, token string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// agentKeepRecordings turns the configured days into what the API sends
// agents: zero for the agent's own default, negative for ever.
func agentKeepRecordings(days int) time.Duration {
	switch {
	case days < 0:
		return -1
	case days == 0:
		return 0
	default:
		return time.Duration(days) * 24 * time.Hour
	}
}

// archiveAfter turns the configured days into the archive age: the default
// for zero, never for a negative.
func archiveAfter(days int) time.Duration {
	switch {
	case days < 0:
		return 0
	case days == 0:
		return control.DefaultArchiveAfter
	default:
		return time.Duration(days) * 24 * time.Hour
	}
}

// runAuditVerify recomputes the audit chain and reports the result.
//
// Exits non-zero when the chain is broken, so it drops straight into a restore
// drill or a monitoring check without parsing output.
func runAuditVerify(configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	store, err := control.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()

	// The platform's chain. Each organization has a chain of its own, and
	// verifying them all is the backup drill's job; see backup.go.
	v, err := store.VerifyAuditChain(control.PlatformContext(ctx))
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}

	if v.OK {
		fmt.Printf("INTACT   %d events\n", v.Checked)
		fmt.Printf("  head   %s\n", v.Head)
		fmt.Printf("  took   %s\n", v.Took.Round(time.Millisecond))
		return nil
	}

	fmt.Printf("BROKEN   at sequence %d, after %d intact events\n", v.BrokenAt, v.Checked)
	fmt.Printf("  %s\n\n", v.Detail)
	fmt.Println("  Everything from that sequence onward is unverifiable. Preserve the")
	fmt.Println("  current database, restore from a backup whose chain verifies, and")
	fmt.Println("  treat this as an incident.")
	os.Exit(1)
	return nil
}

// cloudConfig is the cloud block of the config.
type cloudConfig struct {
	AWS awsCloudConfig `yaml:"aws"`
	// GCP is Google Cloud's identities. Absent is one, Main, from where
	// argus-control runs: the VM's service account, or the key
	// GOOGLE_APPLICATION_CREDENTIALS names.
	GCP *gcpCloudConfig `yaml:"gcp,omitempty"`
	// Azure is Azure's identities. Absent is one, Main: the managed
	// identity of the Azure VM argus-control runs on.
	Azure *azureCloudConfig `yaml:"azure,omitempty"`
}

// azureCloudConfig is the identities argus-control can start from in
// Azure. A connected subscription gives one of them the Reader role.
type azureCloudConfig struct {
	// Default is the identity a new connection starts with.
	Default string `yaml:"default,omitempty"`
	// Identities is every identity, in the order the console lists them.
	Identities []azureIdentityConfig `yaml:"identities,omitempty"`
	// TenantID, ClientID and CredentialsFile are the one identity, Main,
	// when Identities is empty: an app registration's directory (tenant)
	// id, its application (client) id, and a file only its owner can read
	// that holds its client secret. All empty is the VM's managed identity.
	TenantID        string `yaml:"tenant_id,omitempty"`
	ClientID        string `yaml:"client_id,omitempty"`
	CredentialsFile string `yaml:"credentials_file,omitempty"`
}

// azureIdentityConfig is one Azure identity.
type azureIdentityConfig struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// TenantID, ClientID and CredentialsFile name an app registration;
	// all empty is the managed identity of the VM argus-control runs on.
	TenantID        string `yaml:"tenant_id,omitempty"`
	ClientID        string `yaml:"client_id,omitempty"`
	CredentialsFile string `yaml:"credentials_file,omitempty"`
	// Organizations may use it, by id. Empty is every organization.
	Organizations []string `yaml:"organizations,omitempty"`
}

// azureIdentities is the configured Azure identities and the default.
func (c *cloudConfig) azureIdentities() ([]azureIdentityConfig, string) {
	if c == nil || c.Azure == nil || len(c.Azure.Identities) == 0 {
		m := azureIdentityConfig{ID: mainIdentity, Name: "Main"}
		if c != nil && c.Azure != nil {
			m.TenantID, m.ClientID, m.CredentialsFile = c.Azure.TenantID, c.Azure.ClientID, c.Azure.CredentialsFile
		}
		return []azureIdentityConfig{m}, mainIdentity
	}
	def := c.Azure.Default
	if def == "" {
		def = c.Azure.Identities[0].ID
	}
	return c.Azure.Identities, def
}

// azureCloudIdentities is the Azure identities as the API registers them,
// each with its own provider and token cache.
func (c *cloudConfig) azureCloudIdentities() []control.CloudIdentity {
	list, def := c.azureIdentities()
	out := make([]control.CloudIdentity, 0, len(list))
	for _, i := range list {
		out = append(out, control.CloudIdentity{ID: i.ID, Name: i.Name, Default: i.ID == def, Organizations: i.Organizations,
			Provider: azurecloud.New(azurecloud.Options{TenantID: strings.ToLower(i.TenantID), ClientID: strings.ToLower(i.ClientID),
				CredentialsFile: i.CredentialsFile})})
	}
	return out
}

// gcpCloudConfig is the service accounts argus-control can start from in
// Google Cloud, before it acts as argus-read in a connected project.
type gcpCloudConfig struct {
	// Default is the identity a new connection starts with.
	Default string `yaml:"default,omitempty"`
	// Identities is every identity, in the order the console lists them.
	Identities []gcpIdentityConfig `yaml:"identities,omitempty"`
	// CredentialsFile is the one identity, Main, when Identities is empty:
	// a service account key file only its owner can read.
	CredentialsFile string `yaml:"credentials_file,omitempty"`
}

// gcpIdentityConfig is one Google Cloud identity.
type gcpIdentityConfig struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// CredentialsFile is a service account key file only its owner can
	// read; empty is where argus-control runs.
	CredentialsFile string `yaml:"credentials_file,omitempty"`
	// Organizations may use it, by id. Empty is every organization.
	Organizations []string `yaml:"organizations,omitempty"`
}

// gcpIdentities is the configured Google Cloud identities and the default.
func (c *cloudConfig) gcpIdentities() ([]gcpIdentityConfig, string) {
	if c == nil || c.GCP == nil || len(c.GCP.Identities) == 0 {
		m := gcpIdentityConfig{ID: mainIdentity, Name: "Main"}
		if c != nil && c.GCP != nil {
			m.CredentialsFile = c.GCP.CredentialsFile
		}
		return []gcpIdentityConfig{m}, mainIdentity
	}
	def := c.GCP.Default
	if def == "" {
		def = c.GCP.Identities[0].ID
	}
	return c.GCP.Identities, def
}

// gcpCloudIdentities is the Google Cloud identities as the API registers
// them, each with its own provider and token cache.
func (c *cloudConfig) gcpCloudIdentities() []control.CloudIdentity {
	list, def := c.gcpIdentities()
	out := make([]control.CloudIdentity, 0, len(list))
	for _, i := range list {
		out = append(out, control.CloudIdentity{ID: i.ID, Name: i.Name, Default: i.ID == def,
			Organizations: i.Organizations, Provider: gcpcloud.New(gcpcloud.Options{CredentialsFile: i.CredentialsFile})})
	}
	return out
}

// awsCloudConfig is the identities argus-control can start from in AWS,
// before it steps into the role in a connected account.
type awsCloudConfig struct {
	// Default is the identity a new connection starts with. Changing it
	// never moves an account that is already connected.
	Default string `yaml:"default,omitempty"`
	// Identities is every identity, in the order the console lists them.
	Identities []awsIdentityConfig `yaml:"identities,omitempty"`

	// The fields below are the one identity a config had before there could
	// be several. They are read as the identity "main", and a save from the
	// console writes the list instead.
	AccessKeyID     string `yaml:"access_key_id,omitempty"`
	SecretAccessKey string `yaml:"secret_access_key,omitempty"`
	Profile         string `yaml:"profile,omitempty"`
	CredentialsFile string `yaml:"credentials_file,omitempty"`
	HomeRegion      string `yaml:"home_region,omitempty"`
}

// awsIdentityConfig is one identity. An access key entered under Settings ›
// Cloud identities wins over the rest; with none of them set, the SDK's
// default chain on this host decides.
type awsIdentityConfig struct {
	// ID is how a connected account names it. Stable: renaming changes
	// Name only.
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// AccessKeyID and SecretAccessKey are an IAM user's key, for a control
	// plane that is not on AWS. The secret is a ${file:...} reference to an
	// owner-only file in the secrets directory, never the key itself.
	AccessKeyID     string `yaml:"access_key_id,omitempty"`
	SecretAccessKey string `yaml:"secret_access_key,omitempty"`
	// Profile is a named profile in the shared AWS config, for example
	// one whose credential_process is IAM Roles Anywhere's helper.
	Profile string `yaml:"profile,omitempty"`
	// CredentialsFile is a shared credentials file for a control plane
	// that is not on AWS. Refused unless only its owner can read it.
	CredentialsFile string `yaml:"credentials_file,omitempty"`
	// HomeRegion is where STS is asked; us-east-1 when empty.
	HomeRegion string `yaml:"home_region,omitempty"`
	// Organizations may use it, by id. Empty is every organization.
	Organizations []string `yaml:"organizations,omitempty"`
}

// mainIdentity is the id the single identity from before becomes, and the
// one every account connected before then is moved onto by migration 078.
const mainIdentity = "main"

// awsIdentities is the configured identities and the default. A config
// with no cloud block is one identity, the host's own; one from before
// there could be several is that identity, named Main.
func (c *cloudConfig) awsIdentities() ([]awsIdentityConfig, string) {
	if c == nil || len(c.AWS.Identities) == 0 {
		m := awsIdentityConfig{ID: mainIdentity, Name: "Main"}
		if c != nil {
			a := c.AWS
			m.AccessKeyID, m.SecretAccessKey, m.Profile, m.CredentialsFile, m.HomeRegion =
				a.AccessKeyID, a.SecretAccessKey, a.Profile, a.CredentialsFile, a.HomeRegion
		}
		return []awsIdentityConfig{m}, mainIdentity
	}
	def := c.AWS.Default
	if def == "" {
		def = c.AWS.Identities[0].ID
	}
	return c.AWS.Identities, def
}

func (a awsIdentityConfig) options() awscloud.Options {
	return awscloud.Options{AccessKeyID: a.AccessKeyID, SecretAccessKey: a.SecretAccessKey,
		Profile: a.Profile, CredentialsFile: a.CredentialsFile, HomeRegion: a.HomeRegion}
}

// source is where the identity comes from, as the console names it.
func (a awsIdentityConfig) source() string {
	switch {
	case a.AccessKeyID != "":
		return control.IdentityKey
	case a.Profile != "" || a.CredentialsFile != "":
		return control.IdentityFile
	}
	return control.IdentityDefault
}

// cloudIdentities is the identities as the API registers them, each with
// its own provider, so sessions and their cache never mix two identities.
func (c *cloudConfig) cloudIdentities() []control.CloudIdentity {
	list, def := c.awsIdentities()
	out := make([]control.CloudIdentity, 0, len(list))
	for _, i := range list {
		out = append(out, control.CloudIdentity{ID: i.ID, Name: i.Name, Default: i.ID == def,
			Organizations: i.Organizations, Provider: awscloud.New(i.options())})
	}
	return out
}

// mfaSealDelay is how long this version serves before it seals authenticator
// secrets: well past the 90 seconds an update from the console waits for it
// to come up and the restarts it allows, so a version that is rolled back
// never leaves secrets the old one cannot read. See internal/control/mfa_seal.go.
const mfaSealDelay = 15 * time.Minute

// sealAuthenticatorSecrets starts sealing authenticator secrets once this
// version has been serving for mfaSealDelay. An upgrade needs no step and
// nobody enrols again: unsealed secrets keep verifying until they are sealed
// here. A failure is logged, not fatal; the next start tries again.
func sealAuthenticatorSecrets(ctx context.Context, store *control.Store, log *slog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(mfaSealDelay):
	}
	n, err := store.StartSealingMFA(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("cannot seal stored authenticator secrets; they keep working and the next start tries again", "error", err)
		}
		return
	}
	if n > 0 {
		log.Info("sealed stored authenticator secrets", "count", n)
	}
}
