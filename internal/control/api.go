package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gsoultan/argus/internal/control/servertls"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/auth"
	"github.com/gsoultan/argus/internal/notify"
	"github.com/gsoultan/argus/internal/recorder"
	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

// API serves the console and receives reports from gateways and agents.
//
// Two distinct audiences with different trust: browsers hold a user session,
// while gateways and agents hold a machine token. They are separated at the
// route level rather than by a role check inside a handler, because a browser
// must never be able to forge a session report.
type API struct {
	store *Store
	log   *slog.Logger

	// serviceSwitches caches which services each organization has on, for
	// serviceGate; see services_routes.go.
	serviceSwitches serviceCache

	// UserTokens maps a console token to a user email. A development stand-in
	// for a real sign-in, and never a substitute for one.
	UserTokens map[string]string
	// StaticTokensDisabled turns UserTokens off. Set when the deployment has a
	// real way to sign in, so a leftover dev token in a config file cannot walk
	// past a password and a second factor.
	StaticTokensDisabled bool
	// ReporterToken authenticates gateways. Agents enrolled since per-host
	// credentials existed report with their own; see enrollment.go.
	ReporterToken string
	// AllowedOrigins for browser CORS.
	AllowedOrigins []string
	// BehindTLSProxy says browsers reach this process over HTTPS that
	// something in front terminates, so it sends what an HTTPS response
	// should even though the connection it sees is plain.
	BehindTLSProxy bool

	// FirewallProtect is what stays open on the control plane's own server
	// whatever its firewall's lines say (firewall_beat.go).
	FirewallProtect []tunnel.FirewallLine

	// startedAt backs the uptime this process reports about itself.
	startedAt time.Time

	// throttles bounds the authentication surface. Nil disables throttling.
	throttles *Throttles

	// RequirePeerCert makes the reporter routes demand a verified client
	// certificate in addition to the token.
	//
	// Only the reporter routes: the same listener serves browsers, which have
	// no client certificate. Splitting it this way means a leaked reporter
	// token is not enough on its own — an attacker also needs a key signed by
	// the internal CA.
	RequirePeerCert bool

	// storage is the object store, when one is configured. Only it can hand
	// out a direct download link.
	storage storage.Bucket
	// recordings is where shipped recordings are kept and read back from:
	// storage when it is configured, a directory on this host otherwise.
	recordings storage.Store
	// hostCopy is the copy of recordings kept on this host into storage,
	// when a bucket was configured after some were made.
	hostCopy recordingsCopy
	// orgStorage is each organization's own recording storage, and
	// orgCopies the copies out of where its recordings were kept before.
	orgStorage orgStores
	orgCopies  orgCopy
	// storeRecording replaces recordings.Upload for a shipped recording. Nil
	// uses recordings; set by tests that have no object store.
	storeRecording recordingUploader
	// removeObject replaces the storage delete when a recording is removed.
	// Nil uses recordings; set by tests that have no object store.
	removeObject recordingRemover

	// jobs is the backups and restores running through this replica.
	jobs backupJobs
	// openAgent replaces the tunnel hub for a database replica's jobs; set
	// by tests that play the agents. See db_replica.go.
	openAgent openAgentFunc

	// cloud is the cloud providers and the syncs in flight; see cloud_routes.go.
	cloud cloudState

	signer        *auth.Signer
	consoleURL    string
	secureCookies bool
	// signers holds the per-organization signers derived from signer; see
	// tenant_routes.go.
	signers tenantSigners

	// SessionTTL and TicketTTL default sensibly; see sessionTTL/ticketTTL.
	SessionTTL time.Duration
	TicketTTL  time.Duration
	// TerminalReattachWindow is how long a browser terminal's shell keeps
	// running after its connection drops, for the same person to come back
	// to. Zero means five minutes; see terminal.go.
	TerminalReattachWindow time.Duration
	// TerminalKeepRunning is how long, past that window, a shell nobody came
	// back to is still kept while a command runs in its foreground, on an
	// agent that can hold shells. Zero means four hours; negative never.
	TerminalKeepRunning time.Duration

	// AgentKeepRecordings is how long an agent keeps its copy of a recording
	// once it has been stored here, sent on every heartbeat reply. Zero sends
	// nothing and the agent keeps its own default; negative is for ever.
	AgentKeepRecordings time.Duration
	// ArchiveAfter is how old a stored recording is before it is moved to
	// the archive; zero or less never archives. ArchiveStorageClass is the
	// bucket storage class archived recordings go to, empty for the
	// bucket's default. See recording_archive.go.
	ArchiveAfter        time.Duration
	ArchiveStorageClass string

	// Alerts tells administrators when a session starts. Nil sends nothing.
	Alerts *notify.Dispatcher
	// SignInAlerts tells administrators and the person when someone signs
	// in to the console, through the channels that are set up; nil when none
	// is. SignInPolicy is who is told, and when. See signin_alerts.go.
	SignInAlerts  *notify.SignInNotifier
	SignInPolicy  SignInAlertPolicy
	signInLimiter signInAlertLimiter

	// Enroll is what an agent is handed to trust this control plane when it
	// enrolls. Zero means it relies on the system trust store.
	Enroll EnrollTrust
	// FleetURL is where servers reach this control plane, when it is not the
	// address the console is opened at. The install command uses it.
	FleetURL string
	// PinProbe reports the pin of the key presented at a host:port. Nil dials
	// it; tests replace it. See enroll_address.go.
	PinProbe func(ctx context.Context, hostport string) (PinProbeResult, error)
	// agentCreds caches per-host agent credential lookups.
	agentCreds agentCredCache

	// secretsSyncs holds one *sync.Mutex per secrets server, so the minute's
	// sync and one a change asked for never push rules at once; secretsBusy
	// counts syncs started in the background (secrets_routes.go).
	secretsSyncs sync.Map
	secretsBusy  sync.WaitGroup
	// secretsTunnels holds the *yamux.Session of each tunnel secrets server
	// connected to this replica, by organization/id.
	secretsTunnels sync.Map

	// Tunnels holds the agents' outbound connections on this replica. Nil
	// when the process was built without them, as tests do; the upgrade
	// route then says so rather than failing.
	Tunnels *TunnelHub

	// Console serves the built web console on the console surface. Nil serves
	// the API alone, as before it existed. See console.go.
	Console http.Handler

	// Version is this control plane's own, stamped from the release tag:
	// the version an agent is offered when it is updated from the console.
	Version string
	// AgentReleasesURL is where agents download packages to update from;
	// empty is DefaultAgentReleasesURL. A mirror, for servers that cannot
	// reach GitHub.
	AgentReleasesURL string
	// AndroidAPK is a built Argus app for Android to hand to phones at
	// /api/v1/install/argus-android.apk; empty sends them to the release
	// of this version under AgentReleasesURL. See android_apk.go.
	AndroidAPK string
	// Releases finds the newest agent release, so the console can offer a
	// version newer than its own. Nil offers only Version.
	Releases *ReleaseWatcher
	// ClockRef sets this control plane's own clock against a reference on
	// the internet, so a server's clock is judged against the right time
	// whichever clock is wrong (clocks.go). nil sets servers against this
	// control plane's clock only, and never acts on that alone.
	ClockRef *ClockReference
	// Updates is this control plane updating itself from the console; nil
	// says it is not set up. See control_update.go.
	Updates *ControlUpdater
	// Backups is the control plane's own backups in the console; nil says
	// they are not set up. See control_backups.go.
	Backups *ControlBackups

	// Settings reads and writes the configuration file for the console's
	// Settings page. Nil leaves the page read-only; see settings_routes.go.
	Settings SettingsBackend

	// live is every session this replica relays; see live_sessions.go.
	live liveRegistry
	// alertHub is the console alert streams open on this replica; see
	// console_alerts.go.
	alertHub alertHub
	// homeHub builds Home's live dashboard once per organization; see
	// home_hub.go. homeStreams are the alert streams that can carry it, by
	// the id each was given, so a console can switch it on and off.
	homeHub     homeHub
	homeStreams sync.Map // string -> *homeControl
	// upgrading holds the ids of the clusters whose rolling upgrade this
	// process is running (db_cluster_upgrade.go), so the watch can tell one
	// a restart left behind.
	upgrading sync.Map
	// usageLive shares one live usage stream per server among its viewers;
	// see usage_live.go.
	usageLive usageLiveHub
	// assetsUsage shares the Assets cards' usage for a few seconds per
	// organization and scope; see assets_usage_cache.go.
	assetsUsage assetsUsageCache

	// setup is the first-run page's one-time token; see setup.go.
	setup setupGate
	// proxyNotice logs an ignored proxy once; see noticeUntrustedProxy.
	proxyNotice sync.Once

	// RequireMFA says which roles must enrol a second factor; see
	// session_gate.go. Empty means MFAAll.
	RequireMFA MFAPolicy

	// AllowBrowserChange turns off the check that refuses a cookie presented
	// by a different browser than the one it was issued to; see
	// session_gate.go. Off (checked) unless the operator says otherwise.
	AllowBrowserChange bool
	// browserMismatch remembers which hijacked cookies were already reported.
	browserMismatch reportedOnce

	// TemporaryPasswordTTL is how long a temporary password works before it
	// is used; zero is DefaultTemporaryPasswordTTL. See temporary_passwords.go.
	TemporaryPasswordTTL time.Duration

	// ServerAlerts is when administrators are told a server connected; see
	// server_alerts.go.
	ServerAlerts       ServerAlertPolicy
	serverAlertLimiter reportedOnce

	// Locate names a place for a client address in sign-in alerts. Nil
	// names none; see location.go.
	Locate Locator

	// errs and uploads are what the Status page reports about requests and
	// recordings on this process; see server_errors.go and control_status.go.
	errs    errorLog
	uploads uploadLog
	status  statusCache
	cpu     cpuSampler

	// OutsideCheck is where this control server checks in while it is up,
	// so a service outside Argus notices when it stops; see
	// control_liveness.go. Empty is off.
	OutsideCheck OutsideCheck
	// InstanceName names this control server among its replicas; empty
	// is the hostname.
	InstanceName  string
	outside       outsideState
	outsideClient *http.Client

	// WebsiteCanaries are what tells a website's failure from this control
	// server's own network failing; empty is DefaultWebsiteCanaries. See
	// websites.go.
	WebsiteCanaries WebsiteCanaries
	websites        websiteRunner
	// websiteProbe and websiteAsk stand in for the network in tests.
	websiteProbe func(ctx context.Context, g tunnel.GrantSite) tunnel.SiteResult
	websiteAsk   func(ctx context.Context, host string, g tunnel.GrantSite) serverOpinion
	deviceAsk    func(ctx context.Context, host string, g tunnel.GrantCheck) deviceOpinion

	// Telegram for the organizations' own bots (telegram_bots.go):
	// telegramSlots bounds the messages in flight; telegramClient and
	// telegramAPI stand in for the network in tests.
	telegramSlots  chan struct{}
	telegramClient *http.Client
	telegramAPI    string

	// cloudflareHTTP and cloudflareBase stand in for Cloudflare's API in
	// tests (cloudflare_accounts.go).
	cloudflareHTTP *http.Client
	cloudflareBase string
}

// SetThrottles enables per-client rate limiting.
func (a *API) SetThrottles(t *Throttles) { a.throttles = t }

// NewAPI builds the HTTP surface.
func NewAPI(store *Store, log *slog.Logger) *API {
	if log == nil {
		log = slog.Default()
	}
	a := &API{store: store, log: log, UserTokens: map[string]string{},
		startedAt: time.Now(), telegramSlots: make(chan struct{}, 16)}
	a.alertHub.store, a.alertHub.logErr = store, log.Error
	// Only a real store: a nil *Store in an interface is not a nil interface.
	if store != nil {
		a.homeHub.src, a.homeHub.logErr = store, log.Error
		store.changed = a.homeHub.nudge
	}
	return a
}

// Handler returns the router.
// Handler serves both surfaces on one listener, which is the default.
//
// See ConsoleHandler and FleetHandler for the split: the routes are identical
// either way, and which listener carries them changes nothing about what any
// of them check.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	a.registerCommon(mux)
	a.registerConsole(mux)
	a.registerFleet(mux)
	// scope first: the gate checks the cookie against the organization's
	// own table, so it needs to know which one.
	return a.recoverPanics(compress(a.securityHeaders(a.cors(a.scope(a.sessionGate(a.serviceGate(mux)))))))
}

// ConsoleHandler serves the surface a person reaches: sign-in, the console's
// reads, tickets, access requests.
//
// Separable from the fleet surface so an operator can bind it somewhere
// narrower -- a VPN address, an internal interface -- while gateways and agents
// go on reporting to an address they can actually reach. Nothing here is a
// substitute for the authentication on these routes; it only decides who can
// knock.
func (a *API) ConsoleHandler() http.Handler {
	mux := http.NewServeMux()
	a.registerCommon(mux)
	a.registerConsole(mux)
	// scope first: the gate checks the cookie against the organization's
	// own table, so it needs to know which one.
	return a.recoverPanics(compress(a.securityHeaders(a.cors(a.scope(a.sessionGate(a.serviceGate(mux)))))))
}

// FleetHandler serves the surface gateways and agents reach.
//
// Every route on it is behind the reporter token and, when a client CA is
// configured, a verified client certificate as well. This is the half that has
// to stay reachable: a control plane the fleet cannot post to keeps no
// recordings, no chain heads and no audit events, and the console goes on
// showing a fleet it has stopped hearing from.
func (a *API) FleetHandler() http.Handler {
	mux := http.NewServeMux()
	a.registerCommon(mux)
	a.registerFleet(mux)
	return a.recoverPanics(compress(a.securityHeaders(a.cors(a.scope(mux)))))
}

// registerCommon adds what both surfaces need: liveness, and the process's own
// stats, which refuse anything that is not loopback regardless of listener.
func (a *API) registerCommon(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// The process, not the fleet. Loopback only; see process_stats.go.
	mux.HandleFunc("GET /stats", a.handleProcessStats)
}

// registerConsole adds the routes a person reaches.
func (a *API) registerConsole(mux *http.ServeMux) {
	// Authentication endpoints are throttled per client.
	mux.HandleFunc("POST /auth/logout", a.handleLogout)
	// Local accounts: the surface a password-guessing attempt actually reaches,
	// and the only one left.
	mux.HandleFunc("POST /auth/password", a.limitLogin(a.handlePasswordLogin))
	mux.HandleFunc("POST /auth/mfa", a.limitLogin(a.handleMFAVerify))
	mux.HandleFunc("POST /auth/mfa/enrol", a.limitLogin(a.handleMFABegin))
	mux.HandleFunc("POST /auth/mfa/confirm", a.limitLogin(a.handleMFAConfirm))
	mux.HandleFunc("POST /auth/password/change", a.limitLogin(a.handleChangePassword))
	mux.HandleFunc("POST /auth/sessions/revoke", a.handleRevokeSessions)
	mux.HandleFunc("GET /auth/me", a.handleMe)
	mux.HandleFunc("POST /auth/switch", a.handleSwitchOrg)
	mux.HandleFunc("PUT /auth/sign-in-organization", a.handleSignInDefault)
	// First run: the first account, once, with a token read from the host.
	mux.HandleFunc("GET /auth/setup", a.handleSetupStatus)
	mux.HandleFunc("POST /auth/setup", a.limitLogin(a.handleSetup))
	mux.HandleFunc("POST /api/v1/terminal/ticket", a.limitTickets(a.handleTicket))
	// The "this wasn't me" link in a sign-in email; see signin_alerts.go.
	mux.HandleFunc("GET /auth/sign-in-report", a.handleSignInReport)
	mux.HandleFunc("POST /auth/sign-in-report", a.limitLogin(a.handleSignInReport))
	// The browser terminal through an agent's tunnel; see terminal.go.
	mux.HandleFunc("GET /api/v1/terminal", a.handleTerminal)
	mux.HandleFunc("GET /api/v1/files", a.handleFiles)
	mux.HandleFunc("GET /api/v1/desktop", a.handleDesktop)
	// Databases in the browser; see postgres.go and database_routes.go.
	mux.HandleFunc("GET /api/v1/postgres", a.handlePostgres)
	mux.HandleFunc("GET /api/v1/databases", a.getDatabases)
	mux.HandleFunc("POST /api/v1/databases", a.dbAdmin(a.postDatabase))
	mux.HandleFunc("GET /api/v1/assets/{id}/databases/discover", a.dbAdmin(a.getDiscoverDatabases))
	mux.HandleFunc("POST /api/v1/assets/{id}/reach-check", a.dbAdmin(a.postReachCheck))
	// Website checks: is a site up, confirmed before it is called down.
	mux.HandleFunc("GET /api/v1/websites", a.getWebsites)
	mux.HandleFunc("POST /api/v1/websites", a.postWebsite)
	mux.HandleFunc("POST /api/v1/websites/test", a.postWebsiteTest)
	mux.HandleFunc("GET /api/v1/websites/{id}", a.getWebsite)
	mux.HandleFunc("PUT /api/v1/websites/{id}", a.putWebsite)
	mux.HandleFunc("DELETE /api/v1/websites/{id}", a.deleteWebsite)
	mux.HandleFunc("POST /api/v1/websites/{id}/check", a.postWebsiteCheckNow)
	mux.HandleFunc("POST /api/v1/websites/{id}/test-alert", a.postWebsiteTestAlert)
	mux.HandleFunc("POST /api/v1/websites/{id}/pause", a.postWebsitePause)
	mux.HandleFunc("GET /api/v1/network-devices", a.getNetworkDevices)
	mux.HandleFunc("POST /api/v1/network-devices", a.postNetworkDevice)
	mux.HandleFunc("POST /api/v1/network-devices/test", a.postNetworkDeviceTest)
	mux.HandleFunc("POST /api/v1/network-devices/discover", a.postNetworkDeviceDiscover)
	mux.HandleFunc("GET /api/v1/network-devices/{id}", a.getNetworkDevice)
	mux.HandleFunc("PUT /api/v1/network-devices/{id}", a.putNetworkDevice)
	mux.HandleFunc("DELETE /api/v1/network-devices/{id}", a.deleteNetworkDevice)
	mux.HandleFunc("POST /api/v1/network-devices/{id}/check", a.postNetworkDeviceCheckNow)
	mux.HandleFunc("POST /api/v1/network-devices/{id}/pause", a.postNetworkDevicePause)
	mux.HandleFunc("GET /api/v1/check-groups", a.getCheckGroups)
	mux.HandleFunc("POST /api/v1/check-groups", a.postCheckGroup)
	mux.HandleFunc("PUT /api/v1/check-groups/{id}", a.putCheckGroup)
	mux.HandleFunc("DELETE /api/v1/check-groups/{id}", a.deleteCheckGroup)
	mux.HandleFunc("GET /api/v1/check-groups/{id}/viewers", a.getViewers("group"))
	mux.HandleFunc("PUT /api/v1/check-groups/{id}/viewers", a.putViewers("group"))
	mux.HandleFunc("PUT /api/v1/checks/{id}/group", a.putCheckGroupOf)
	mux.HandleFunc("GET /api/v1/checks/{id}/viewers", a.getViewers("check"))
	mux.HandleFunc("PUT /api/v1/checks/{id}/viewers", a.putViewers("check"))
	mux.HandleFunc("GET /api/v1/recording-storage", a.getOrgStorage)
	mux.HandleFunc("PUT /api/v1/recording-storage", a.putOrgStorage)
	mux.HandleFunc("POST /api/v1/recording-storage/test", a.postOrgStorageTest)
	// An organization's backup destinations; see backup_targets.go.
	mux.HandleFunc("GET /api/v1/backup-targets", a.getBackupTargets)
	mux.HandleFunc("POST /api/v1/backup-targets", a.postBackupTarget)
	mux.HandleFunc("POST /api/v1/backup-targets/test", a.postBackupTargetTest)
	mux.HandleFunc("PUT /api/v1/backup-targets/{id}", a.putBackupTarget)
	mux.HandleFunc("DELETE /api/v1/backup-targets/{id}", a.deleteBackupTarget)
	mux.HandleFunc("GET /api/v1/telegram", a.getTelegram)
	mux.HandleFunc("POST /api/v1/telegram/bots", a.postTelegramBot)
	mux.HandleFunc("PUT /api/v1/telegram/bots/{id}", a.putTelegramBot)
	mux.HandleFunc("DELETE /api/v1/telegram/bots/{id}", a.deleteTelegramBot)
	mux.HandleFunc("POST /api/v1/telegram/bots/{id}/test", a.postTelegramBotTest)
	mux.HandleFunc("POST /api/v1/telegram/check", a.postTelegramCheck)
	mux.HandleFunc("POST /api/v1/telegram/chats", a.postTelegramChats)
	mux.HandleFunc("POST /api/v1/settings/telegram-chats", a.postPlatformTelegramChats)
	mux.HandleFunc("POST /api/v1/settings/test-telegram", a.postPlatformTelegramTest)
	mux.HandleFunc("PUT /api/v1/telegram/routes/{kind}", a.putTelegramRoute)
	mux.HandleFunc("POST /api/v1/telegram/routes/{kind}/test", a.postTelegramRouteTest)
	a.secretsRoutes(mux)
	mux.HandleFunc("GET /api/v1/assets/{id}/databases/create-options", a.dbAdmin(a.getCreateOptions))
	mux.HandleFunc("POST /api/v1/assets/{id}/databases/create", a.dbAdmin(a.postCreateDatabase))
	mux.HandleFunc("GET /api/v1/assets/{id}/dbproxy", a.dbAdmin(a.getDBProxy))
	mux.HandleFunc("POST /api/v1/assets/{id}/dbproxy", a.dbAdmin(a.postDBProxy))
	mux.HandleFunc("POST /api/v1/databases/{id}/owner", a.dbAdmin(a.postDatabaseOwner))
	mux.HandleFunc("POST /api/v1/databases/{id}/owner/password", a.dbAdmin(a.postOwnerPassword))
	mux.HandleFunc("GET /api/v1/databases/{id}", a.getDatabase)
	mux.HandleFunc("PATCH /api/v1/databases/{id}", a.dbAdmin(a.patchDatabase))
	mux.HandleFunc("DELETE /api/v1/databases/{id}", a.dbAdmin(a.deleteDatabase))
	mux.HandleFunc("GET /api/v1/databases/{id}/pooler-setup", a.dbAdmin(a.getDBPoolerSetup))
	mux.HandleFunc("POST /api/v1/databases/{id}/ticket", a.limitTickets(a.handleDatabaseTicket))
	mux.HandleFunc("GET /api/v1/databases/{id}/assignments", a.getDBAssignments)
	mux.HandleFunc("PUT /api/v1/databases/{id}/assignments", a.dbAdmin(a.putDBAssignment))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/assignments/{assignment}", a.dbAdmin(a.deleteDBAssignment))
	mux.HandleFunc("POST /api/v1/database-access/plan", a.dbAdmin(a.postDBAccessPlan))
	mux.HandleFunc("POST /api/v1/database-access", a.dbAdmin(a.postDBAccess))
	mux.HandleFunc("POST /api/v1/database-access/remove", a.dbAdmin(a.postDBAccessRemove))
	mux.HandleFunc("GET /api/v1/assets/{id}/database-access", a.getAssetDBAccess)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/database-rules/{rule}", a.dbAdmin(a.deleteDBRule))
	mux.HandleFunc("POST /api/v1/databases/{id}/requests", a.postDatabaseRequest)
	// Backups and restores; see backup_routes.go.
	mux.HandleFunc("GET /api/v1/databases/{id}/backups", a.withDatabase(tunnel.LevelRead, a.getBackups))
	mux.HandleFunc("GET /api/v1/databases/{id}/backups/catalog", a.withDatabase(tunnel.LevelRead, a.getBackupCatalog))
	mux.HandleFunc("GET /api/v1/databases/{id}/backups/objects", a.withPostgres("picking what to back up", tunnel.LevelOwner, a.getBackupObjects))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups", a.withDatabase(tunnel.LevelOwner, a.postBackup))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/{backup}/cancel", a.withDatabase(tunnel.LevelOwner, a.postBackupCancel))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/backups/{backup}", a.withDatabase(tunnel.LevelDBA, a.deleteBackupRoute))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/{backup}/pin", a.withDatabase(tunnel.LevelDBA, a.postBackupPin))
	mux.HandleFunc("GET /api/v1/databases/{id}/backups/{backup}/download", a.withDatabase(tunnel.LevelDBA, a.getBackupDownload))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/{backup}/restore", a.withDatabase(tunnel.LevelOwner, a.postRestore))
	// Onto another server, and pg_dump files uploaded; see backup_elsewhere.go.
	mux.HandleFunc("GET /api/v1/databases/{id}/restore-targets", a.withPostgres("restoring onto another server", tunnel.LevelOwner, a.getRestoreTargets))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/upload", a.withPostgres("uploading a backup", tunnel.LevelDBA, a.postBackupUpload))
	mux.HandleFunc("POST /api/v1/databases/{id}/restores/{restore}/undo", a.withDatabase(tunnel.LevelDBA, a.postRestoreUndo))
	mux.HandleFunc("POST /api/v1/databases/{id}/restores/{restore}/cancel", a.withDatabase(tunnel.LevelOwner, a.postRestoreCancel))
	// Streaming replicas of a managed Postgres; see db_replica.go.
	mux.HandleFunc("GET /api/v1/databases/{id}/replicas", a.withPostgres("replicas", tunnel.LevelRead, a.getReplicas))
	mux.HandleFunc("POST /api/v1/databases/{id}/replicas", a.withPostgres("replicas", tunnel.LevelDBA, a.postReplica))
	// What each is for, and a standby's delay and pause; see db_replica_purpose.go.
	mux.HandleFunc("PUT /api/v1/databases/{id}/replicas/{replica}", a.withPostgres("replicas", tunnel.LevelDBA, a.putReplica))
	mux.HandleFunc("GET /api/v1/databases/{id}/replicas/{replica}/replay", a.withPostgres("replicas", tunnel.LevelDBA, a.getReplicaReplay))
	mux.HandleFunc("POST /api/v1/databases/{id}/replicas/{replica}/pause", a.withPostgres("replicas", tunnel.LevelDBA, a.postReplicaPause))
	mux.HandleFunc("POST /api/v1/databases/{id}/replicas/{replica}/resume", a.withPostgres("replicas", tunnel.LevelDBA, a.postReplicaResume))
	// The change capture watch: slots, their readers, the bell; see cdc_watch.go.
	mux.HandleFunc("GET /api/v1/databases/{id}/cdc", a.withEngines("change capture", tunnel.LevelRead, cdcEngines, a.getCDC))
	mux.HandleFunc("POST /api/v1/databases/{id}/cdc/refresh", a.withEngines("change capture", tunnel.LevelDBA, cdcEngines, a.postCDCRefresh))
	mux.HandleFunc("PUT /api/v1/databases/{id}/cdc/settings", a.withEngines("change capture", tunnel.LevelDBA, cdcEngines, a.putCDCSettings))
	mux.HandleFunc("POST /api/v1/databases/{id}/cdc/slots/{slot}/quiet", a.withPostgres("change capture", tunnel.LevelDBA, a.postCDCQuiet))
	mux.HandleFunc("GET /api/v1/databases/{id}/cluster", a.withEngines("cluster", tunnel.LevelRead, clusterEngines, a.getCluster))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postCluster))
	mux.HandleFunc("PUT /api/v1/databases/{id}/cluster", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.putCluster))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/cluster", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.deleteCluster))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster/switchover", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postClusterSwitchover))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster/failover", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postClusterFailover))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster/rejoin", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postClusterRejoin))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster/start", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postClusterStart))
	mux.HandleFunc("GET /api/v1/databases/{id}/cluster/upgrade", a.withEngines("cluster", tunnel.LevelRead, clusterEngines, a.getClusterUpgrade))
	mux.HandleFunc("POST /api/v1/databases/{id}/cluster/upgrade", a.withEngines("cluster", tunnel.LevelDBA, clusterEngines, a.postClusterUpgrade))
	// Maintenance across every database the person may read; see maint_fleet.go.
	mux.HandleFunc("GET /api/v1/maintenance", a.getMaintFleet)
	// Its read endpoint, kept to the replicas that are not behind; see
	// db_read_endpoint.go.
	mux.HandleFunc("GET /api/v1/databases/{id}/maintenance", a.withEngines("maintenance", tunnel.LevelRead, maintEngines, a.getMaintenance))
	mux.HandleFunc("POST /api/v1/databases/{id}/maintenance/runs", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.postMaintRun))
	mux.HandleFunc("POST /api/v1/databases/{id}/maintenance/survey", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.postMaintSurvey))
	mux.HandleFunc("POST /api/v1/databases/{id}/maintenance/plans", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.postMaintPlan))
	mux.HandleFunc("PUT /api/v1/databases/{id}/maintenance/plans/{plan}", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.putMaintPlan))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/maintenance/plans/{plan}", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.deleteMaintPlan))
	mux.HandleFunc("GET /api/v1/databases/{id}/maintenance/runs/{run}", a.withEngines("maintenance", tunnel.LevelRead, maintEngines, a.getMaintRun))
	mux.HandleFunc("POST /api/v1/databases/{id}/maintenance/runs/{run}/cancel", a.withEngines("maintenance", tunnel.LevelDBA, maintEngines, a.postMaintCancel))
	mux.HandleFunc("GET /api/v1/databases/{id}/read-endpoint", a.withPostgres("read endpoints", tunnel.LevelRead, a.getReadEndpoint))
	mux.HandleFunc("PUT /api/v1/databases/{id}/read-endpoint", a.withPostgres("read endpoints", tunnel.LevelDBA, a.putReadEndpoint))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/read-endpoint", a.withPostgres("read endpoints", tunnel.LevelDBA, a.deleteReadEndpoint))
	// Saved queries; see saved_queries.go.
	mux.HandleFunc("POST /api/v1/databases/{id}/statements", a.withEngines("statement approvals", tunnel.LevelWrite, approvalEngines, a.postStatementAsk))
	mux.HandleFunc("GET /api/v1/databases/{id}/broker-users", a.withEngines("broker users", tunnel.LevelOwner, brokerUserEngines, a.getBrokerUserEvents))
	mux.HandleFunc("GET /api/v1/databases/{id}/approval", a.withEngines("approvals", tunnel.LevelRead, approvalEngines, a.getChangeApproval))
	mux.HandleFunc("GET /api/v1/databases/{id}/statements/{request}", a.withEngines("statement approvals", tunnel.LevelRead, approvalEngines, a.getStatementAsk))
	mux.HandleFunc("GET /api/v1/databases/{id}/changes", a.withPostgres("data changes", tunnel.LevelRead, a.getDataChanges))
	mux.HandleFunc("GET /api/v1/databases/{id}/saved-queries", a.withEngines("saved queries", tunnel.LevelRead, savedEngines, a.getSavedQueries))
	mux.HandleFunc("POST /api/v1/databases/{id}/saved-queries", a.withEngines("saved queries", tunnel.LevelRead, savedEngines, a.postSavedQuery))
	mux.HandleFunc("PUT /api/v1/databases/{id}/saved-queries/{q}", a.withEngines("saved queries", tunnel.LevelRead, savedEngines, a.putSavedQuery))
	mux.HandleFunc("DELETE /api/v1/databases/{id}/saved-queries/{q}", a.withEngines("saved queries", tunnel.LevelRead, savedEngines, a.deleteSavedQuery))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/{backup}/test", a.withDatabase(tunnel.LevelDBA, a.postBackupTest))
	mux.HandleFunc("POST /api/v1/databases/{id}/backups/{backup}/verify", a.withDatabase(tunnel.LevelOwner, a.postBackupVerify))
	mux.HandleFunc("GET /api/v1/databases/{id}/backup-tests/{test}", a.withDatabase(tunnel.LevelRead, a.getBackupTest))
	mux.HandleFunc("POST /api/v1/databases/{id}/backup-tests/{test}/cancel", a.withDatabase(tunnel.LevelDBA, a.postBackupTestCancel))
	mux.HandleFunc("POST /api/v1/databases/{id}/integrity-checks", a.withDatabase(tunnel.LevelDBA, a.postIntegrityCheck))
	mux.HandleFunc("GET /api/v1/databases/{id}/integrity-checks/{check}", a.withDatabase(tunnel.LevelRead, a.getIntegrityCheck))
	mux.HandleFunc("POST /api/v1/databases/{id}/integrity-checks/{check}/cancel", a.withDatabase(tunnel.LevelDBA, a.postIntegrityCancel))
	mux.HandleFunc("POST /api/v1/databases/{id}/backup-checks", a.dbAdmin(a.postBackupChecks))
	mux.HandleFunc("GET /api/v1/databases/{id}/backup-schedule", a.withDatabase(tunnel.LevelRead, a.getBackupSchedule))
	mux.HandleFunc("PUT /api/v1/databases/{id}/backup-schedule", a.dbAdmin(a.putBackupSchedule))
	mux.HandleFunc("POST /api/v1/sessions/{id}/shadow/ticket", a.limitTickets(a.handleShadowTicket))
	mux.HandleFunc("POST /api/v1/sessions/{id}/terminate/ticket", a.limitTickets(a.handleTerminateTicket))
	mux.HandleFunc("GET /api/v1/sessions/{id}/watch", a.handleWatch)
	mux.HandleFunc("POST /api/v1/sessions/{id}/terminate", a.handleTerminate)
	mux.HandleFunc("GET /api/v1/requests", a.getRequests)
	mux.HandleFunc("GET /api/v1/approvals/self", a.getSelfApproval)
	mux.HandleFunc("POST /api/v1/requests", a.postRequest)
	mux.HandleFunc("GET /api/v1/requests/accounts", a.getRequestAccounts)
	mux.HandleFunc("POST /api/v1/requests/{id}/decision", a.postDecision)
	mux.HandleFunc("POST /api/v1/requests/{id}/cancel", a.postCancel)
	mux.HandleFunc("GET /api/v1/requests/{id}", a.getOneRequest)
	mux.HandleFunc("GET /api/v1/direct-logins", a.user(a.getDirectLogins))
	mux.HandleFunc("POST /api/v1/direct-logins/{id}/decision", a.postDirectLoginDecision)
	mux.HandleFunc("POST /api/v1/direct-logins/{id}/withdraw", a.user(a.postDirectLoginWithdraw))
	mux.HandleFunc("POST /api/v1/direct-logins/{id}/admit", a.user(a.postDirectLoginAdmit))
	mux.HandleFunc("POST /api/v1/direct-logins/{id}/remind", a.user(a.postDirectLoginRemind))
	mux.HandleFunc("GET /api/v1/grant", a.user(a.getGrant))

	// Console read surface. Paths match what web/src/lib/api.ts already calls.
	mux.HandleFunc("GET /api/v1/stats", a.getStats)

	// The inventory. Reading it is filtered by role rather than gated on one:
	// an ordinary account sees the assets assigned to it. Every write is
	// admin-or-owner and lands in the audit chain. See asset_routes.go.
	mux.HandleFunc("GET /api/v1/assets", a.getAssets)
	mux.HandleFunc("POST /api/v1/assets", a.postAssetCreate)
	mux.HandleFunc("PATCH /api/v1/assets/{id}", a.patchAsset)
	mux.HandleFunc("DELETE /api/v1/assets/{id}", a.deleteAsset)
	mux.HandleFunc("PUT /api/v1/assets/{id}/direct-ssh", a.putAssetDirectSSH)
	mux.HandleFunc("GET /api/v1/assets/{id}/outage-logins", a.getAssetOutageLogins)
	mux.HandleFunc("PUT /api/v1/assets/{id}/outage-logins", a.putAssetOutageLogins)
	mux.HandleFunc("GET /api/v1/platform/recovery-key", a.getRecoveryKey)
	mux.HandleFunc("POST /api/v1/platform/recovery-key", a.postRecoveryKey)
	mux.HandleFunc("GET /api/v1/policy/outage-logins", a.getOutageLogins)
	mux.HandleFunc("PUT /api/v1/policy/outage-logins", a.putOutageLogins)
	a.registerPackageRoutes(mux)
	a.registerSoftwareRoutes(mux)
	a.registerLogonsRoutes(mux)
	a.registerHostnameRoutes(mux)
	a.registerClockRoutes(mux)
	a.registerConnectRuleRoutes(mux)
	a.registerUpdatesWaitingRoutes(mux)
	a.registerResourcesRoutes(mux)
	a.registerScriptRoutes(mux)
	a.registerSoftwareFileRoutes(mux)
	a.registerLogCleanupRoutes(mux)
	a.registerDiskGrowRoutes(mux)
	a.registerDiskSpaceRoutes(mux)
	a.registerCloudRoutes(mux)
	a.registerCloudChangeRoutes(mux)
	a.registerScaleGroupRoutes(mux)
	a.registerCloudScheduleRoutes(mux)
	a.registerCloudAccessRoutes(mux)
	a.registerApprovalPolicyRoutes(mux)
	a.registerCloudCostRoutes(mux)
	a.registerCloudReservationRoutes(mux)
	a.registerCloudBuyRoutes(mux)
	mux.HandleFunc("GET /api/v1/assets/{id}/agent/update", a.getAssetAgentUpdate)
	mux.HandleFunc("POST /api/v1/assets/{id}/agent/update", a.postAssetAgentUpdate)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/agent/update", a.deleteAssetAgentUpdate)
	mux.HandleFunc("POST /api/v1/assets/{id}/agent/restart", a.postAssetAgentRestart)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/agent/restart", a.deleteAssetAgentUpdate)
	mux.HandleFunc("GET /api/v1/agents/updates", a.getAgentFleet)
	mux.HandleFunc("POST /api/v1/agents/updates", a.postAgentFleetUpdate)
	mux.HandleFunc("PUT /api/v1/agents/updates/automatic", a.putAgentAutoUpdate)
	mux.HandleFunc("PUT /api/v1/assets/{id}/direct-ssh/accounts/{account}", a.putAssetDirectSSHAccount)
	mux.HandleFunc("GET /api/v1/users", a.getUsers)
	mux.HandleFunc("POST /api/v1/users", a.postAccount)
	mux.HandleFunc("POST /api/v1/users/shared", a.postSharedAccount)
	mux.HandleFunc("GET /api/v1/users/from-organizations", a.getFromOrganizations)
	mux.HandleFunc("GET /api/v1/users/{email}/organizations", a.getPersonOrganizations)
	mux.HandleFunc("POST /api/v1/users/{email}/organizations", a.postPersonOrganization)
	mux.HandleFunc("DELETE /api/v1/users/{email}/organizations/{org}", a.deletePersonOrganization)
	mux.HandleFunc("POST /api/v1/users/{email}/disable", a.postAccountDisabled(true))
	mux.HandleFunc("POST /api/v1/users/{email}/enable", a.postAccountDisabled(false))
	mux.HandleFunc("PUT /api/v1/users/{email}/role", a.putAccountRole)
	mux.HandleFunc("POST /api/v1/users/{email}/reset-mfa", a.postResetMFA)
	mux.HandleFunc("POST /api/v1/users/{email}/sign-out", a.postSignOutAccount)
	mux.HandleFunc("POST /api/v1/users/{email}/temporary-password", a.postTemporaryPassword)
	mux.HandleFunc("PUT /api/v1/users/{email}/login-name", a.putLoginName)
	mux.HandleFunc("GET /api/v1/users/{email}/servers", a.getPersonServers)
	mux.HandleFunc("GET /api/v1/users/{email}/access", a.getPersonAccess)
	mux.HandleFunc("GET /api/v1/me/server-account", a.getMyServerAccount)
	mux.HandleFunc("GET /api/v1/me/servers", a.user(a.getMyServers))
	mux.HandleFunc("PUT /api/v1/me/ssh-key", a.putMySSHKey)
	mux.HandleFunc("GET /api/v1/me/preferences", a.getUIPreferences)
	mux.HandleFunc("PUT /api/v1/me/preferences", a.putUIPreference)
	mux.HandleFunc("GET /api/v1/settings", a.getSettings)
	mux.HandleFunc("PUT /api/v1/settings", a.putSettings)
	mux.HandleFunc("POST /api/v1/settings/test-database", a.postTestDatabase)
	mux.HandleFunc("POST /api/v1/settings/test-storage", a.postTestStorage)
	mux.HandleFunc("POST /api/v1/settings/test-email", a.postTestEmail)
	mux.HandleFunc("POST /api/v1/settings/test-cloud/{provider}", a.postTestCloud)
	mux.HandleFunc("GET /api/v1/settings/cloud-identities/{provider}", a.getCloudIdentityStatus)
	mux.HandleFunc("GET /api/v1/assets/{id}/assignments", a.getAssignments)
	mux.HandleFunc("GET /api/v1/assets/{id}/login-accounts", a.getLoginAccounts)
	mux.HandleFunc("GET /api/v1/assets/{id}/server-logins", a.getServerLogins)
	mux.HandleFunc("POST /api/v1/assets/{id}/server-logins", a.postServerLogin)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/server-logins/{name}", a.deleteServerLogin)
	mux.HandleFunc("GET /api/v1/assets/{id}/applications", a.getApplications)
	mux.HandleFunc("GET /api/v1/assets/{id}/firewall", a.getAssetFirewall)
	mux.HandleFunc("GET /api/v1/firewalls", a.getFirewalls)
	a.registerFirewallRoutes(mux)
	mux.HandleFunc("GET /api/v1/networks", a.getNetworks)
	mux.HandleFunc("GET /api/v1/networks/cloudflare", a.getCloudflareAccounts)
	mux.HandleFunc("POST /api/v1/networks/cloudflare", a.postCloudflareAccount)
	mux.HandleFunc("PUT /api/v1/networks/cloudflare/{id}", a.putCloudflareAccount)
	mux.HandleFunc("DELETE /api/v1/networks/cloudflare/{id}", a.deleteCloudflareAccount)
	mux.HandleFunc("POST /api/v1/networks/cloudflare/{id}/sync", a.postCloudflareSync)
	mux.HandleFunc("GET /api/v1/networks/wireguard", a.getWGNetworks)
	mux.HandleFunc("POST /api/v1/networks/wireguard", a.postWGNetwork)
	mux.HandleFunc("PUT /api/v1/networks/wireguard/{id}", a.putWGNetwork)
	mux.HandleFunc("DELETE /api/v1/networks/wireguard/{id}", a.deleteWGNetwork)
	mux.HandleFunc("POST /api/v1/networks/wireguard/{id}/approve", a.postWGDecision(true))
	mux.HandleFunc("POST /api/v1/networks/wireguard/{id}/decline", a.postWGDecision(false))
	mux.HandleFunc("GET /api/v1/networks/ipsec", a.getIPsecLinks)
	mux.HandleFunc("POST /api/v1/networks/ipsec", a.postIPsecLink)
	mux.HandleFunc("PUT /api/v1/networks/ipsec/{id}", a.putIPsecLink)
	mux.HandleFunc("DELETE /api/v1/networks/ipsec/{id}", a.deleteIPsecLink)
	mux.HandleFunc("POST /api/v1/networks/ipsec/{id}/approve", a.postIPsecDecision(true))
	mux.HandleFunc("POST /api/v1/networks/ipsec/{id}/decline", a.postIPsecDecision(false))
	mux.HandleFunc("POST /api/v1/networks/ipsec/{id}/key", a.postIPsecKey)
	mux.HandleFunc("GET /api/v1/networks/staff", a.getStaffVPNs)
	mux.HandleFunc("POST /api/v1/networks/staff/{id}/devices", a.postStaffDevice)
	mux.HandleFunc("POST /api/v1/networks/staff/devices/{id}/renew", a.postStaffRenew)
	mux.HandleFunc("DELETE /api/v1/networks/staff/devices/{id}", a.deleteStaffDevice)
	mux.HandleFunc("PUT /api/v1/networks/staff/{id}/policy", a.putStaffPolicy)
	mux.HandleFunc("PUT /api/v1/networks/staff/{id}/grants/{team}", a.putStaffGrant)
	mux.HandleFunc("PUT /api/v1/networks/staff/{id}/modes", a.putStaffMode)
	mux.HandleFunc("GET /api/v1/assets/{id}/android-apps", a.getAndroidApps)
	mux.HandleFunc("GET /api/v1/assets/{id}/system", a.getSystem)
	mux.HandleFunc("GET /api/v1/assets/{id}/usage/live", a.getUsageLive)
	mux.HandleFunc("PUT /api/v1/assets/{id}/assignments", a.putAssignment)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/assignments/{email}", a.deleteAssignment)
	mux.HandleFunc("GET /api/v1/assets/{id}/team-assignments", a.getTeamAssignments)
	mux.HandleFunc("PUT /api/v1/assets/{id}/team-assignments", a.putTeamAssignment)
	mux.HandleFunc("DELETE /api/v1/assets/{id}/team-assignments/{team}", a.deleteTeamAssignment)
	mux.HandleFunc("GET /api/v1/teams", a.getTeams)
	mux.HandleFunc("POST /api/v1/teams", a.postTeam)
	mux.HandleFunc("PATCH /api/v1/teams/{id}", a.patchTeam)
	mux.HandleFunc("DELETE /api/v1/teams/{id}", a.deleteTeam)
	mux.HandleFunc("PUT /api/v1/teams/{id}/members", a.putTeamMember)
	mux.HandleFunc("DELETE /api/v1/teams/{id}/members/{email}", a.deleteTeamMember)
	mux.HandleFunc("GET /api/v1/sessions", a.getSessions)
	mux.HandleFunc("GET /api/v1/sessions/{id}", a.getSession)
	mux.HandleFunc("GET /api/v1/audit", a.user(a.getAudit))
	mux.HandleFunc("GET /api/v1/coverage", a.user(a.getCoverage))
	mux.HandleFunc("GET /api/v1/discovered", a.user(a.getDiscovered))
	mux.HandleFunc("POST /api/v1/discovered/{hostname}/enrol", a.postEnrol)
	mux.HandleFunc("POST /api/v1/discovered/{hostname}/ignore", a.postIgnoreHost)
	mux.HandleFunc("GET /api/v1/sessions/{id}/recording", a.user(a.getRecording))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/recording", a.deleteRecording)
	mux.HandleFunc("GET /api/v1/sessions/{id}/rdp-replay", a.user(a.getRDPReplay))
	mux.HandleFunc("GET /api/v1/sessions/{id}/recording/link", a.user(a.presignRecording))
	mux.HandleFunc("GET /api/v1/policy", a.user(a.getPolicy))
	// The bell in the console header; see console_alert_routes.go.
	mux.HandleFunc("GET /api/v1/alerts", a.getConsoleAlerts)
	mux.HandleFunc("GET /api/v1/alerts/stream", a.getConsoleAlertStream)
	mux.HandleFunc("POST /api/v1/alerts/stream/{id}/home", a.postStreamHome)
	mux.HandleFunc("GET /api/v1/home", a.getHome)
	mux.HandleFunc("POST /api/v1/alerts/read", a.postConsoleAlertsRead)
	mux.HandleFunc("GET /api/v1/alerts/preferences", a.getAlertPrefs)
	mux.HandleFunc("PUT /api/v1/alerts/preferences", a.putAlertPrefs)
	mux.HandleFunc("POST /api/v1/policy", a.postPolicy)

	// The console itself, for every GET no route above claims.
	if a.Console != nil {
		mux.Handle("GET /", a.Console)
	}

	// Agent enrollment. Minting a token and revoking an agent are admin
	// decisions and land in the audit chain; see enrollment_routes.go.
	mux.HandleFunc("POST /api/v1/agents/enroll-tokens", a.postEnrollToken)
	mux.HandleFunc("GET /api/v1/agents", a.getAgentCredentials)
	mux.HandleFunc("POST /api/v1/agents/{id}/revoke", a.postRevokeAgent)

	// Organizations. Platform owners only; see tenant_routes.go.
	mux.HandleFunc("GET /api/v1/platform/status", a.getControlStatus)
	mux.HandleFunc("GET /api/v1/platform/update", a.getControlUpdate)
	mux.HandleFunc("POST /api/v1/platform/update", a.postControlUpdate)
	mux.HandleFunc("POST /api/v1/platform/update/check", a.postControlUpdateCheck)
	mux.HandleFunc("DELETE /api/v1/platform/update", a.deleteControlUpdate)
	mux.HandleFunc("GET /api/v1/control-update", a.getControlUpdateBanner)
	mux.HandleFunc("GET /api/v1/platform/backups", a.getControlBackups)
	mux.HandleFunc("PUT /api/v1/platform/backups/settings", a.putControlBackupSettings)
	mux.HandleFunc("POST /api/v1/platform/backups/run", a.postControlBackupRun)
	// If Argus goes down; see control_readiness.go and control_liveness.go.
	mux.HandleFunc("GET /api/v1/platform/readiness", a.getReadiness)
	mux.HandleFunc("POST /api/v1/platform/readiness/{item}/confirm", a.postReadinessConfirm)
	mux.HandleFunc("POST /api/v1/platform/outside-check/test", a.postOutsideCheckTest)
	mux.HandleFunc("GET /api/v1/platform/organizations", a.getTenants)
	mux.HandleFunc("POST /api/v1/platform/organizations", a.postTenant)
	mux.HandleFunc("POST /api/v1/platform/organizations/{id}/name", a.postTenantName)
	mux.HandleFunc("POST /api/v1/platform/organizations/{id}/disable", a.postTenantDisabled(true))
	mux.HandleFunc("POST /api/v1/platform/organizations/{id}/enable", a.postTenantDisabled(false))
	// Services per organization; see services.go.
	mux.HandleFunc("GET /api/v1/platform/organizations/{id}/services", a.getTenantServices)
	mux.HandleFunc("POST /api/v1/platform/organizations/{id}/services/{service}", a.postTenantService)
	mux.HandleFunc("GET /api/v1/services", a.getServices)
	// Global's users, and joining or leaving an organization from Global.
	mux.HandleFunc("GET /api/v1/platform/users", a.getGlobalUsers)
	mux.HandleFunc("POST /api/v1/platform/users", a.postGlobalUser)
	mux.HandleFunc("DELETE /api/v1/platform/users/{email}", a.deleteGlobalUser)
	mux.HandleFunc("POST /api/v1/platform/organizations/{id}/members", a.postGlobalJoin)
	mux.HandleFunc("DELETE /api/v1/platform/organizations/{id}/members/{email}", a.deleteGlobalJoin)
}

// registerFleet adds the routes an agent reaches.
func (a *API) registerFleet(mux *http.ServeMux) {
	// Reporter surface. Machine credentials only.
	//
	// Every route here is an agent's. It takes the per-host agent credential,
	// bound to the host it reports for.
	mux.HandleFunc("POST /api/v1/report/session", a.agentReporter(a.postSession))
	// An agent shipping a sealed recording; see recording_upload.go.
	mux.HandleFunc("PUT /api/v1/report/recording/{id}", a.agentReporter(a.putRecording))
	mux.HandleFunc("POST /api/v1/report/heartbeat", a.agentReporter(a.postHeartbeat))
	mux.HandleFunc("POST /api/v1/report/login", a.agentReporter(a.postLogin))
	mux.HandleFunc("POST /api/v1/report/direct-login", a.agentReporter(a.postDirectLogin))
	mux.HandleFunc("POST /api/v1/report/direct-login/{id}/wait", a.agentReporter(a.postDirectLoginWait))
	mux.HandleFunc("GET "+tunnel.UpgradePath, a.handleTunnelUpgrade)
	mux.HandleFunc("POST /api/v1/report/facts", a.agentReporter(a.postFacts))
	// Where the organization's argus-secret servers are; see secrets_apps.go.
	mux.HandleFunc("GET /api/v1/report/secrets-servers", a.agentReporter(a.getAgentSecretsServers))
	// An agent being uninstalled revokes its own credential; see
	// enrollment_routes.go.
	mux.HandleFunc("POST /api/v1/report/deregister", a.agentReporter(a.postDeregister))

	// The exchange that gives an agent its credential. Throttled like a
	// sign-in: the token is the only thing it checks.
	mux.HandleFunc("POST /api/v1/agents/enroll", a.limitLogin(a.postEnroll))
	mux.HandleFunc("GET /api/v1/install/agent.sh", a.getInstallScript)
	// The app a phone installs before it scans the console's code.
	mux.HandleFunc("GET /api/v1/install/"+androidAPKName, a.getAndroidAPK)
}

// securityHeaders sets the response headers a browser needs to protect the
// console, on every response including errors.
func (a *API) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil || a.BehindTLSProxy {
			// Only over TLS: sending HSTS on a plaintext response is
			// meaningless, and setting it during a local HTTP session would
			// pin the browser to HTTPS for a host that cannot serve it.
			// Behind a proxy that terminates TLS -- a Cloudflare Tunnel, a
			// load balancer -- this process sees plain HTTP while the browser
			// is on HTTPS, which is exactly where the header belongs.
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// The API serves JSON, never markup, so nothing needs to execute.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

/* ── Auth ────────────────────────────────────────────────────────────────── */

// ctxKey namespaces values Argus puts on a request context.
type ctxKey string

// peerKey carries the client-certificate identity of a reporter call.
const peerKey ctxKey = "argus.peer"

func bearer(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return r.URL.Query().Get("token")
}

// user gates a console route.
func (a *API) user(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := a.authenticate(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r, sess.Email)
	}
}

// reporter gates an ingest route.
//
// Deliberately a different credential from the console's: a stolen browser
// token must not let anyone write fabricated sessions into the audit record.
func (a *API) reporter(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.ReporterToken == "" || subtle.ConstantTimeCompare(
			[]byte(bearer(r)), []byte(a.ReporterToken)) != 1 {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if a.RequirePeerCert {
			peer := servertls.PeerIdentity(r.TLS)
			if peer == "" {
				a.log.Warn("reporter call without a client certificate",
					"remote", a.clientAddr(r), "path", r.URL.Path)
				writeErr(w, http.StatusUnauthorized,
					"a client certificate is required for reporter endpoints")
				return
			}
			// Attribute the call to a host rather than to "whoever holds the
			// token", which is what makes a reported session traceable.
			r = r.WithContext(context.WithValue(r.Context(), peerKey, peer))
		}
		next(w, r)
	}
}

// PeerName returns the client-certificate identity of a reporter call, if any.
func PeerName(r *http.Request) string {
	if v, ok := r.Context().Value(peerKey).(string); ok {
		return v
	}
	return ""
}

func (a *API) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		for _, allowed := range a.AllowedOrigins {
			if allowed == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, "+OrgHeader)
				w.Header().Set("Access-Control-Allow-Methods",
					"GET, POST, PATCH, PUT, DELETE, OPTIONS")
				// Without this the browser silently hides the header and the
				// console cannot tell an intact recording from a tampered one —
				// the verdict is sent, read as null, and shown as nothing.
				w.Header().Set("Access-Control-Expose-Headers", "X-Argus-Chain-Verified")
				// The console runs on a different origin in development, and a
				// session cookie will not be sent without this.
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

/* ── Console handlers ────────────────────────────────────────────────────── */

// getStats serves the Overview's counters, about whatever the caller can see.
//
// Scoped rather than gated: an operator gets the same page about their own
// hosts and sessions. Every figure on it is then true of something they can act
// on, and it agrees with the asset list and the session list below it -- which
// are filtered by the same rule.
func (a *API) getStats(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var (
		st  FleetStats
		err error
	)
	if seesWholeFleet(sess.Role) {
		st, err = a.store.Stats(r.Context())
	} else {
		st, err = a.store.StatsFor(r.Context(), sess.Email)
	}
	if err != nil {
		a.fail(w, "stats", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (a *API) getSessions(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	filter := SessionFilter{
		State:  r.URL.Query().Get("state"),
		Origin: r.URL.Query().Get("origin"),
		Limit:  limit,
	}
	// Who else is on which host and when is the same reconnaissance the asset
	// list is filtered to prevent, and it is not less sensitive for being in a
	// different table.
	if !seesWholeFleet(sess.Role) {
		filter.UserEmail = sess.Email
	}

	sessions, err := a.store.Sessions(r.Context(), filter)
	if err != nil {
		a.fail(w, "sessions", err)
		return
	}
	// An approver also sees everyone's sessions that are running now, which
	// are the ones they may watch, and nobody else's past ones.
	if sess.Role == "approver" && (filter.State == "" || filter.State == "active") {
		live := filter
		live.State, live.UserEmail = "active", ""
		running, err := a.store.Sessions(r.Context(), live)
		if err != nil {
			a.fail(w, "sessions", err)
			return
		}
		sessions = mergeSessions(sessions, running, filter.Limit)
	}
	writeJSON(w, http.StatusOK, sessions)
}

// mergeSessions joins two newest-first lists without repeating a session,
// newest first, at most limit long when limit is set.
func mergeSessions(a, b []Session, limit int) []Session {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]Session, 0, len(a)+len(b))
	for _, list := range [][]Session{a, b} {
		for _, s := range list {
			if !seen[s.ID] {
				seen[s.ID] = true
				out = append(out, s)
			}
		}
	}
	slices.SortStableFunc(out, func(x, y Session) int { return y.StartedAt.Compare(x.StartedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (a *API) getSession(w http.ResponseWriter, r *http.Request) {
	auth, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	sess, err := a.store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, "session", err)
		return
	}
	// Not found, rather than forbidden, for someone else's session. A 403 would
	// confirm the id names a real session and who it belongs to, which is most
	// of what the recording would have told them.
	if sess == nil || (!watchesLive(auth.Role, sess) && !strings.EqualFold(sess.UserEmail, auth.Email)) {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (a *API) getAudit(w http.ResponseWriter, r *http.Request, _ string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	// Paging backwards through the log, so the console can fetch all of it
	// rather than verifying a window and calling the verdict the log's.
	before, _ := strconv.Atoi(r.URL.Query().Get("before"))
	events, err := a.store.AuditEvents(r.Context(), limit, before)
	if err != nil {
		a.fail(w, "audit", err)
		return
	}
	// How much of the log this is. A caller that verifies what it received and
	// reports "intact" is describing a window, and without this it has no way
	// to know that -- the response is just a shorter array.
	//
	// A header rather than an envelope: the body is a bare array everywhere
	// this is consumed, and X-Argus-Chain-Verified already establishes the
	// pattern for saying something *about* a response here.
	//
	// Counted on the first page only. The console reads it from the first
	// response and from no other, so a later page's count changes nothing it
	// shows -- and counting a log of a million entries is 45 ms, paid again on
	// each of the ten pages the console fetches.
	if before > 0 {
		writeJSON(w, http.StatusOK, events)
		return
	}
	if total, cerr := a.store.CountAuditEvents(r.Context()); cerr == nil {
		w.Header().Set("X-Argus-Audit-Total", strconv.Itoa(total))
	} else {
		a.log.Warn("could not count audit events", "error", cerr,
			"detail", "the console cannot tell whether it received the whole log")
	}
	writeJSON(w, http.StatusOK, events)
}

/* ── Reporter handlers ───────────────────────────────────────────────────── */

func (a *API) postSession(w http.ResponseWriter, r *http.Request) {
	var report struct {
		Session
		// DirectLoginID is the approval a direct login was let in on, and
		// DirectApproval is "approved" for one, "allowed" for a login let
		// in because the server is set to allow and record, or "outage" for
		// one let in while the server could not reach Argus. Checked against
		// what the control plane holds before either is believed.
		DirectLoginID  string `json:"directLoginId"`
		DirectApproval string `json:"directApproval"`
		// Auth is how a direct login signed in: a password, or which key.
		Auth *LoginAuth `json:"auth"`
	}
	if err := decodeReport(r, &report, a.log, "report/session"); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	in := report.Session
	if in.ID == "" || in.AssetHostname == "" {
		writeErr(w, http.StatusBadRequest, "id and assetHostname are required")
		return
	}
	// The column is a 32-bit integer. Out of range, the insert failed with
	// a 500 the agent retried for ever, and the session never appeared.
	if in.ExitCode != nil && (*in.ExitCode < math.MinInt32 || *in.ExitCode > math.MaxInt32) {
		writeErr(w, http.StatusBadRequest, "exitCode must fit in 32 bits; "+
			"report a Windows status such as 0xC0000142 as the signed value it is")
		return
	}
	if !a.mayReportFor(w, r, in.AssetHostname) {
		return
	}
	if host := agentHost(r); host != "" {
		// Said by the control plane, not the reporter: which credential
		// vouched for this row is the part of the record a reporter must not
		// be able to choose.
		in.ReportedBy = "agent:" + host
	}
	if in.StartedAt.IsZero() {
		in.StartedAt = time.Now().UTC()
	}
	// A direct login names a person only through their personal account, and
	// only while it is theirs on this server. Anything else an agent claims
	// for one is not believed: it is attributed to the account, as always.
	if in.Origin == "direct" {
		in.UserEmail = a.directSessionOwner(r.Context(), in)
	}
	created, err := a.store.RecordSession(r.Context(), in)
	if err != nil {
		a.fail(w, "report session", err)
		return
	}
	// Only on the report that created the row: the gateway and the agent both
	// report every session, and keep reporting it while it runs. Queued, not
	// sent, so a slow mail server cannot hold up the reporter.
	// Alert channels are the platform's configuration, so only the default
	// organization's sessions are announced on them: another organization's
	// activity must not be mailed to the platform's recipients.
	// The bell is the organization's own, so every organization's sessions
	// are announced there.
	if created {
		a.alertSessionStarted(r.Context(), notify.SessionStarted{
			ID: in.ID, UserEmail: in.UserEmail, Host: in.AssetHostname, Principal: in.Principal,
			Protocol: in.Protocol, Origin: in.Origin, ClientIP: in.ClientIP, StartedAt: in.StartedAt,
		})
	}
	if created && tenantIDOf(r.Context()) == DefaultTenantID {
		a.Alerts.SessionStarted(notify.SessionStarted{
			ID:        in.ID,
			UserEmail: in.UserEmail,
			Host:      in.AssetHostname,
			Principal: in.Principal,
			Protocol:  in.Protocol,
			Origin:    in.Origin,
			ClientIP:  in.ClientIP,
			StartedAt: in.StartedAt,
		})
	}

	// A recording that cannot support the fidelity it claims.
	//
	// eBPF fidelity means kernel-observed execve events were captured. A
	// finished session that produced real output and reported not one command
	// is a contradiction: either the probe stopped part-way and the agent kept
	// claiming the higher tier, or the report was altered in flight. Neither is
	// something to discover months later when an auditor asks what ran.
	//
	// The reported value is stored as sent rather than quietly downgraded --
	// rewriting what an agent said would itself put a fiction in the record.
	// What goes in the chain is that the claim and the evidence disagree.
	if fidelityUnsupported(in) {
		a.log.Warn("session claims kernel evidence it did not report",
			"session", in.ID, "host", in.AssetHostname, "bytes", in.RecordingBytes)
		if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
			Action:     "session.fidelity_unsupported",
			Severity:   "warning",
			ActorEmail: in.UserEmail,
			Target:     in.AssetHostname,
			Detail: fmt.Sprintf(
				"Session %s reported eBPF fidelity but recorded %d bytes of output "+
					"with no kernel-observed commands. Its command timeline is not "+
					"kernel evidence; treat it as PTY capture until the agent on this "+
					"host is shown to be working.", in.ID, in.RecordingBytes),
		}); err != nil {
			a.log.Error("audit append failed", "error", err)
		}
	}

	// A bypass is the event the whole agent exists to catch, so it goes into
	// the audit chain rather than only the session table — the audit log is
	// what an auditor reads, and it is the tamper-evident one.
	//
	// Once, on the report that first shows the session: an agent reports a
	// direct login while it runs, every minute, and then once more when it
	// ends. An agent that reports only the end creates the row with that.
	if in.Origin == "direct" && created {
		e := AuditEvent{
			Action:     "session.direct_detected",
			Severity:   "critical",
			ActorEmail: in.UserEmail,
			Target:     in.AssetHostname,
			Detail: "Session reached the host without passing through Argus. " +
				"It was recorded, but no approval, time window or principal check was applied.",
		}
		if ok, detail := a.directSessionAdmitted(r.Context(), in, report.DirectLoginID,
			report.DirectApproval); ok {
			e.Action, e.Severity, e.Detail = "session.direct_recorded", "notice", detail
			if report.DirectApproval == "outage" {
				e.Action, e.Severity = "session.outage_login", "warning"
				a.alertOutageSession(r.Context(), in)
			}
		}
		e.Detail += report.Auth.bounded().describe()
		if _, err := a.store.AppendAudit(r.Context(), e); err != nil {
			a.log.Error("audit append failed", "error", err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

func (a *API) postHeartbeat(w http.ResponseWriter, r *http.Request) {
	received := time.Now()
	var in struct {
		Hostname       string `json:"hostname"`
		Version        string `json:"version"`
		ActiveSessions int    `json:"active_sessions"`
		Posture        any    `json:"posture"`
		// What the agent has always sent and this struct did not accept, so
		// every heartbeat carrying it was rejected whole. ExecTracing is
		// whether the kernel probe is loaded; ExecReason says why not.
		ExecTracing bool   `json:"exec_tracing"`
		ExecReason  string `json:"exec_reason"`
		// ConsoleOnly is whether the agent is refusing direct logins now.
		// Absent from an agent older than console-only.
		ConsoleOnly *bool `json:"console_only"`
		// DirectSSH is the direct SSH mode the agent is applying now.
		// Absent from an agent older than the setting.
		DirectSSH *string `json:"direct_ssh"`
		// PersonalAccounts is what the agent did with the personal accounts
		// it was last given. Absent from an agent older than them.
		PersonalAccounts *[]PersonalAccountState `json:"personal_accounts"`
		// Update is what the agent says about updating itself. Absent from
		// an agent too old to update from the console.
		Update *AgentUpdateStatus `json:"update"`
		// Usage is how busy the host is, on about one beat a minute.
		// Absent from an agent older than system details.
		Usage *HostUsage `json:"usage"`
		// Packages is what the agent found to upgrade and how a run it was
		// sent is going. Absent from an agent older than package updates.
		Packages *PackageBeat `json:"packages"`
		Logs     *LogBeat     `json:"logs"`
		// Disks is each filesystem's stack and how a grow it was sent is
		// going. Absent from an agent older than disk growing.
		Disks *DiskBeat `json:"disks"`
		// Space is what uses each disk, from a walk once a day. Absent from
		// an agent older than it.
		Space *SpaceBeat `json:"space"`
		// Wgnet is this server's keys for its WireGuard networks and how
		// its last change went. Absent from an agent older than them.
		Wgnet *WGNetBeat `json:"wgnet"`
		// Firewall is whether the agent can change the server's firewall
		// and how its last change went. Absent from an agent older than
		// firewall changes.
		Firewall *tunnel.FirewallBeat `json:"firewall"`
		// RecoveryKey is the fingerprint of the fleet recovery key the
		// agent holds, "" for none. Absent from an agent older than it.
		RecoveryKey *string `json:"recovery_key"`
		// Recording is every session the agent is recording now, so one
		// it reported and no longer has is ended at once. Absent from an
		// agent older than it.
		Recording *AgentRecording `json:"recording"`
		// Clock is the server's clock and how it is kept. Absent from an
		// agent older than clock beats.
		Clock *tunnel.ClockBeat `json:"clock"`
	}
	if err := decodeReport(r, &in, a.log, "report/heartbeat"); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Hostname == "" {
		writeErr(w, http.StatusBadRequest, "hostname is required")
		return
	}
	if !a.mayReportFor(w, r, in.Hostname) {
		return
	}
	if in.DirectSSH != nil && !validDirectSSH(*in.DirectSSH) {
		in.DirectSSH = nil
	}
	err := a.store.Heartbeat(r.Context(), in.Hostname, in.Version,
		in.ActiveSessions, in.Posture, in.ExecTracing, in.ExecReason, in.ConsoleOnly,
		in.DirectSSH, in.Usage)
	// Only for an agent's own credential: the sessions ended are the ones
	// that credential reported.
	if host := agentHost(r); err == nil && in.Recording != nil && host != "" {
		a.endAgentLost(r.Context(), host, *in.Recording)
	}
	// The direct SSH mode rides the reply. console_only is what an agent
	// older than the setting understands, and it is on unless the mode is
	// "allow": such an agent cannot hold a login for approval, so under
	// "approve" it refuses, the closed side of what was asked. An agent that
	// knows direct_ssh reads that instead.
	//
	// A setting that cannot be read is left out, so the agent keeps what it
	// last heard rather than a value chosen by an outage; console_only stays
	// on regardless.
	//
	// Accounts the server names ride it too. direct_ssh is the strictest mode
	// any account gets, which is what an agent too old to read the accounts
	// applies to everyone: a named account is never more open there than it
	// was asked to be. An agent that reads them takes direct_ssh_default for
	// every account it is not given.
	reply := map[string]any{"status": "ok", "console_only": true,
		// This control plane verifies and stores a recording shipped as
		// zstd, packed or not; an agent sends one plain to a control plane
		// that does not say so.
		"recording_encodings": []string{"zstd", recorder.EncodingPacked}}
	switch k := a.keepRecordingsFor(r.Context()); {
	case k < 0:
		reply["keep_recordings_hours"] = 0
	case k > 0:
		reply["keep_recordings_hours"] = int(k / time.Hour)
	}
	if d, merr := a.store.DirectSSHSettingFor(r.Context(), in.Hostname); merr == nil {
		strictest := d.Strictest()
		reply["direct_ssh"] = strictest
		reply["console_only"] = strictest != DirectSSHAllow
		reply["direct_ssh_default"] = d.Mode
		accounts := d.Accounts
		if accounts == nil {
			accounts = map[string]string{}
		}
		reply["direct_ssh_accounts"] = accounts
	} else {
		a.log.Error("heartbeat: cannot read the direct ssh setting", "error", merr)
	}
	// The fleet recovery key, and anything signed with it.
	a.recoveryReply(r.Context(), reply)
	if in.RecoveryKey != nil && len(*in.RecoveryKey) <= 64 && !errors.Is(err, ErrAgentUnmatched) {
		if rerr := a.store.NoteAgentRecoveryKey(r.Context(), in.Hostname, *in.RecoveryKey); rerr != nil {
			a.log.Error("heartbeat: cannot record the recovery key held", "error", rerr)
		}
	}
	// Who may log in while this server cannot reach Argus. Left out on a
	// failed read, so the agent keeps what it last heard.
	if o, off, oerr := a.store.OutageLoginsFor(r.Context(), in.Hostname); oerr == nil {
		reply["outage_logins"] = o.agentOrder(off)
	} else {
		a.log.Error("heartbeat: cannot read logins while Argus is unreachable", "error", oerr)
	}
	// The personal accounts this server should hold, for a heartbeat from a
	// server the inventory knows. Left out on an unknown host or a failed
	// read, so the agent keeps what it has rather than locking everyone out
	// because of an outage; an empty list is a real answer and locks them.
	if !errors.Is(err, ErrAgentUnmatched) {
		if list, perr := a.store.PersonalAccountsFor(r.Context(), in.Hostname); perr == nil {
			reply["personal_accounts"] = list
			// Login accounts an admin made here from the console. Sent only
			// beside the personal list it is checked against, so a failed
			// read of either leaves the agent with what it has.
			if logins, lerr := a.store.ServerLoginsFor(r.Context(), in.Hostname, list); lerr == nil {
				reply["server_logins"] = logins
			} else {
				a.log.Error("heartbeat: cannot read server logins", "error", lerr)
			}
		} else {
			a.log.Error("heartbeat: cannot read personal accounts", "error", perr)
		}
		if in.PersonalAccounts != nil {
			states := capStates(*in.PersonalAccounts)
			if perr := a.store.RecordPersonalAccountStates(r.Context(), in.Hostname, states); perr != nil {
				a.log.Error("heartbeat: cannot keep personal account states", "error", perr)
			}
			a.recordServerLoginsDeleted(r, in.Hostname, states)
		}
	}
	// The server was removed from Argus: the agent takes itself off it, sshd
	// hook and all, and revokes its own credential when it is done.
	if asked, uerr := a.store.agentUninstallRequested(r.Context(), in.Hostname); uerr == nil && asked {
		reply["uninstall"] = true
	} else if uerr != nil {
		a.log.Error("heartbeat: cannot read whether the agent should uninstall", "error", uerr)
	}
	// An update the console asked for, until the agent reports how it went.
	if err == nil || errors.Is(err, ErrAgentUnmatched) {
		if u := a.heartbeatUpdate(r.Context(), in.Hostname, in.Version, in.Update); u != nil {
			reply["update"] = u
		}
	}
	// Operating system updates, for a server the inventory knows.
	if err == nil {
		if o := a.heartbeatPackages(r.Context(), in.Hostname, in.Packages); o != nil {
			reply["packages"] = o
		}
		// Log cleanup, likewise.
		if o := a.heartbeatLogs(r.Context(), in.Hostname, in.Logs); o != nil {
			reply["logs"] = o
		}
		// Growing disks, likewise.
		if o := a.heartbeatDisks(r.Context(), in.Hostname, in.Disks); o != nil {
			reply["disks"] = o
		}
		// What uses each disk, likewise.
		if o := a.heartbeatSpace(r.Context(), in.Hostname, in.Space); o != nil {
			reply["space"] = o
		}
		// WireGuard networks, likewise.
		if o := a.heartbeatWGNet(r.Context(), in.Hostname, in.Wgnet); o != nil {
			reply["wgnet"] = o
		}
		// The server's own firewall, likewise.
		if o := a.heartbeatFirewall(r.Context(), in.Hostname, in.Firewall); o != nil {
			reply["firewall"] = o
		}
		// The server's clock, likewise.
		if o := a.heartbeatClock(r.Context(), in.Hostname, in.Clock,
			r.Header.Get(tunnel.AgentTimeHeader), received); o != nil {
			reply["clock"] = o
		}
	}
	if errors.Is(err, ErrAgentUnmatched) {
		a.log.Warn("agent reports from a host the inventory does not know",
			"hostname", in.Hostname,
			"detail", "coverage is not being tracked for this host; add it to the "+
				"inventory or set its agent_hostname")
		reply["warning"] = "no matching asset; coverage not tracked"
		a.writeHeartbeatReply(w, r, in.Hostname, reply)
		return
	}
	if err != nil {
		a.fail(w, "heartbeat", err)
		return
	}
	a.writeHeartbeatReply(w, r, in.Hostname, reply)
}

// writeHeartbeatReply writes a heartbeat's reply with the control plane's
// signature over its exact bytes in tunnel.OrdersHeader, so an agent can act
// on the orders in it knowing they are this control plane's for this host and
// not something a party on the link wrote (see tunnel/orders.go). The body is
// what it always was; an agent older than signing never reads the header.
//
// With no grant key (no signing_secret) the reply goes unsigned, as before:
// an agent that has had signed replies then acts on none, and says why.
func (a *API) writeHeartbeatReply(w http.ResponseWriter, r *http.Request, host string, reply map[string]any) {
	body, err := json.Marshal(reply)
	if err != nil {
		a.fail(w, "heartbeat reply", err)
		return
	}
	body = append(body, '\n')
	if a.Tunnels != nil {
		if key := a.Tunnels.grantKeyFor(r.Context()); key != nil {
			sig, serr := tunnel.SignOrders(key, host, body, time.Now())
			if serr != nil {
				a.fail(w, "sign heartbeat reply", serr)
				return
			}
			w.Header().Set(tunnel.OrdersHeader, sig)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

/* ── Helpers ─────────────────────────────────────────────────────────────── */

// minOutputForCommandEvidence is how much output a session must have produced
// before reporting no commands is treated as a contradiction.
//
// A login that fails, or a session closed before the shell drew a prompt,
// legitimately runs nothing. A few kilobytes of output did not happen without
// something executing.
const minOutputForCommandEvidence = 4096

// fidelityUnsupported reports a finished session whose evidence cannot support
// the fidelity it claims.
func fidelityUnsupported(s Session) bool {
	if s.Fidelity != "ebpf" {
		return false
	}
	// Only once it is over. A session still in flight has legitimately observed
	// nothing yet, and flagging every start would train people to ignore this.
	if s.State == "active" || s.EndedAt == nil {
		return false
	}
	if s.RecordingBytes < minOutputForCommandEvidence {
		return false
	}
	return s.CommandCount == nil || *s.CommandCount == 0
}

// decode reads a request body from the console, strictly.
//
// Unknown fields are refused here because the console ships with this build:
// there is no version skew between them, so an unrecognised field is a typo or
// a stale client and should fail where someone will see it.
//
// Reporters are a different matter entirely -- see decodeReport.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// recoverPanics answers a handler's panic with a 500 and logs it with its
// stack, instead of letting net/http drop the connection: a proxy in front
// reports a dropped connection as 502 Bad Gateway, which tells the operator
// the control plane is unreachable when it answered every other request.
// http.ErrAbortHandler is net/http's own way to abort and is passed on.
func (a *API) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			a.log.Error("handler panicked", "method", r.Method, "path", r.URL.Path,
				"panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			a.errs.record(time.Now(), r.Method+" "+r.URL.Path, fmt.Sprint("panic: ", v))
			// If the handler had started its answer this lands after it,
			// which is still better than a connection cut mid-way.
			writeErr(w, http.StatusInternalServerError, "internal error")
		}()
		next.ServeHTTP(w, r)
	})
}

// fail logs the real error and returns a generic one.
//
// Database errors carry schema details and sometimes row contents; those belong
// in the operator's log, not in a response to a browser.
func (a *API) fail(w http.ResponseWriter, op string, err error) {
	a.log.Error("request failed", "op", op, "error", err)
	a.errs.record(time.Now(), op, err.Error())
	writeErr(w, http.StatusInternalServerError, "internal error")
}
