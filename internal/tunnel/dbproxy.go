package tunnel

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

/*
A database proxy on a server of its own: argus-dbproxy (nextar's pgproxy)
run by the agent of a server that need not hold any database, in front of
Postgres databases on other servers. Applications connect to
proxy-server:port and name a database; each name is a route to one
upstream server, through a pool of its own, so one busy database cannot
take another's connections.

This is the server-level sibling of DBA > Pooling (pgpool.go), which pools
one database on that database's own server. A route signs in upstream as
one role, the same one the applications use, so Postgres's grants and audit
still see the application; the proxy checks applications against that
role's password with a SCRAM verifier of its own. A role's password crosses
the tunnel once per change, in a frame of its own (FrameDBProxyPassword),
never in the grant, and is recorded nowhere by Argus.

Operations go to the proxy server's agent on the dbproxy service, admins
only, each in Activity with what it did.
*/

// DBProxyService is the tunnel service a database proxy is managed on.
const DBProxyService = "dbproxy"

// Database proxy operations, DBProxyOp.Op.
const (
	// DBProxyList lists the proxies on the server, live.
	DBProxyList = "list"
	// DBProxyCreate starts a proxy on Port, with no routes yet.
	DBProxyCreate = "create"
	// DBProxyDelete stops the proxy on Port and removes what it installed.
	DBProxyDelete = "delete"
	// DBProxyRouteAdd adds Route to the proxy on Port; needs the password.
	DBProxyRouteAdd = "route.add"
	// DBProxyRouteEdit changes the route Route.Name names; a zero field
	// keeps what it has, and a password is optional.
	DBProxyRouteEdit = "route.edit"
	// DBProxyRouteRemove removes the route Route.Name names.
	DBProxyRouteRemove = "route.remove"
	// DBProxyLookupSet gives the proxy Lookup: the role it signs in as to
	// check whoever connects against Postgres, as PgBouncer's auth_user
	// does. Needs that role's password. An any-user route needs one.
	DBProxyLookupSet = "lookup.set"
	// DBProxyLookupClear takes the lookup away; refused while an any-user
	// route still needs it.
	DBProxyLookupClear = "lookup.clear"

	// Replacing a PgBouncer on this server, one step at a time
	// (PgBouncerRehearse to PgBouncerRetire); every answer's PgBouncers says
	// what is there and what replacing it would carry over. Bouncer names its config file,
	// which the agent accepts only as one it found itself.

	// PgBouncerRehearse starts a pool on Port (a spare one, 16432 unless
	// given) with every database Bouncer serves on this server, taking any
	// user through Lookup, whose password follows. Without Lookup the agent
	// makes its own (DBProxyOwnLookupRole). PgBouncer keeps serving.
	PgBouncerRehearse = "pgbouncer.rehearse"
	// PgBouncerReplace is a rehearsal and a cutover in one step: the pool
	// starts on Port, is proved, then moves onto PgBouncer's port.
	PgBouncerReplace = "pgbouncer.replace"
	// PgBouncerCutover moves the rehearsed pool on Port onto Bouncer's own
	// port and socket: PgBouncer finishes its transactions and stops, the
	// pool starts there and is proved, and PgBouncer comes back if not.
	// For the watch that follows, the agent puts PgBouncer back by itself
	// if the pool stops answering.
	PgBouncerCutover = "pgbouncer.cutover"
	// PgBouncerRollback stops the pool on Bouncer's port and starts
	// PgBouncer again.
	PgBouncerRollback = "pgbouncer.rollback"
	// PgBouncerRetire disables PgBouncer's service, so a reboot does not
	// start it; nothing is uninstalled or deleted.
	PgBouncerRetire = "pgbouncer.retire"

	// DBProxyAdopt adds the database of the per-database pool on From
	// (DBA > Pooling) to the pool on Port, with that pool's role and
	// password, which never leave the server; AnyUser takes any user
	// instead. The old pool keeps running until it is removed, so
	// applications move to the new port when their owners are ready.
	DBProxyAdopt = "pool.adopt"
	// DBProxySettings changes the pool's application connection limit. The
	// listener holds it, so the pool restarts and its clients reconnect.
	DBProxySettings = "settings"
)

// DBProxyRehearsePort is where a rehearsal runs unless told otherwise.
const DBProxyRehearsePort = 16432

// PgBouncerWatchMinutes is how long after a cutover the agent puts PgBouncer
// back by itself if the pool stops answering.
const PgBouncerWatchMinutes = 15

// FrameDBProxyPassword carries a role's password, control plane to agent,
// after the grant: never in the grant, which is logged and relayed.
const FrameDBProxyPassword byte = 'p'

// FrameDBProxyResult carries the one DBProxyResult.
const FrameDBProxyResult byte = 'z'

// Database proxy limits.
const (
	// DBProxyMaxRoutes bounds the routes on one proxy: each is a pool, and
	// the stats line and the reload carry them all.
	DBProxyMaxRoutes = 64
	// DBProxyMaxCACert bounds a pasted CA certificate.
	DBProxyMaxCACert = 32 << 10
	// DBProxyPortDefault is where a proxy listens unless told otherwise:
	// PgBouncer's port, which applications and firewalls already expect.
	DBProxyPortDefault = 6432
	// DBProxyMaxPassword bounds a role's password on the wire.
	DBProxyMaxPassword = 1024
	// DBProxyMaxReplicas bounds the servers behind one database besides
	// the first: each is dialled in turn when the primary is looked for.
	DBProxyMaxReplicas = 15
)

// Upstream TLS modes a route may use, with libpq's meanings. "prefer" is
// left out on purpose: across a network a proxy that silently falls back to
// plain text is not one an admin chose.
const (
	SSLDisable    = "disable"
	SSLRequire    = "require"
	SSLVerifyCA   = "verify-ca"
	SSLVerifyFull = "verify-full"
)

// DBProxyOp is one request to the dbproxy service. It is in the grant, so
// it carries no secret.
type DBProxyOp struct {
	Op string `json:"op"`
	// Port is the proxy's: where applications connect.
	Port int `json:"port,omitempty"`
	// MaxClients bounds application connections; create only.
	MaxClients int `json:"maxClients,omitempty"`
	// ClientTLS offers TLS to applications with a certificate the agent
	// makes for the proxy; create only, since the listener is fixed at start.
	ClientTLS bool `json:"clientTls,omitempty"`
	// Replication is how many replication connections (a CDC consumer's
	// replication=database stream, or a physical standby) the proxy passes
	// through, each on a server connection of its own outside the pools.
	// Zero refuses them; create only, as the listener fixes it.
	Replication int `json:"replication,omitempty"`
	// Socket also listens on a unix socket in Postgres's own socket
	// directory, .s.PGSQL.<Port>, where libpq looks when an application
	// gives a directory as its host, as PgBouncer's unix_socket_dir does;
	// create only.
	Socket bool `json:"socket,omitempty"`
	// Route is the route to add, change or remove.
	Route *DBProxyRoute `json:"route,omitempty"`
	// Lookup is the lookup to set, or a rehearsal's.
	Lookup *DBProxyLookup `json:"lookup,omitempty"`
	// Bouncer is the PgBouncer config file a pgbouncer.* step is about.
	Bouncer string `json:"bouncer,omitempty"`
	// From is the per-database pool's port an adopt takes the database of;
	// AnyUser has the adopted database take any user.
	From    int  `json:"from,omitempty"`
	AnyUser bool `json:"anyUser,omitempty"`
	// NewPassword says a route edit brings the role's new password in a
	// FrameDBProxyPassword. An add always brings one.
	NewPassword bool `json:"newPassword,omitempty"`
}

// DBProxyLookup is how a proxy checks applications that sign in as
// themselves (DBProxyRoute.AnyUser): it signs in to this server's own
// Postgres as Role and asks argus_auth.pgbouncer_lookup (PoolerAuthSetupSQL)
// for the connecting role's SCRAM verifier. The function answers only for
// the roles Argus made for people and the application roles it was told
// of, so the lookup role learns nobody else's secret; Role must be a member
// of PoolerAuthRole.
type DBProxyLookup struct {
	Role string `json:"role"`
	// Port is the local Postgres's; 5432 unless given.
	Port int `json:"port,omitempty"`
	// Database is the one the lookup function is installed in; postgres
	// unless given. Any one serves: the verifiers are the server's.
	Database string `json:"database,omitempty"`
}

// DBProxyRoute is one database behind a proxy.
type DBProxyRoute struct {
	// Name is the database name applications ask the proxy for. It need not
	// be the upstream's: two servers may each have a database called "app".
	Name string `json:"name"`
	// Host and Port are the upstream Postgres server, as the proxy server
	// reaches it: the primary, or any one of the servers when there are
	// replicas, since the proxy asks each which it is.
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// Replicas are the database's other servers, as host:port: its read
	// replicas and the servers it may fail over to. Name always reaches
	// whichever server is the primary now; ReadName spreads connections
	// over the replicas. On an edit the list replaces the route's only when
	// ReplicasSet says so, so an edit can also empty it.
	Replicas    []string `json:"replicas,omitempty"`
	ReplicasSet bool     `json:"replicasSet,omitempty"`
	// ReadName is the database name applications ask for to read from the
	// replicas; Name with "_ro" after it unless given. Only a route with
	// replicas has one.
	ReadName string `json:"readName,omitempty"`
	// ReadMaxConns is how many real connections the read name may open,
	// spread over the replicas; MaxConns unless given.
	ReadMaxConns int `json:"readMaxConns,omitempty"`
	// Database is the database on that server.
	Database string `json:"database,omitempty"`
	// Role is who applications connect as and the proxy signs in as.
	Role string `json:"role,omitempty"`
	// AnyUser has the route serve every role instead of Role: each
	// application signs in as itself, checked against Postgres through the
	// proxy's lookup, and the proxy signs in upstream as that same role,
	// so its grants and audit are the application's own. No password is
	// given or kept. Only for a Postgres on the proxy's own server, whose
	// verifiers the lookup reads; add only, as it fixes the route's kind.
	AnyUser bool `json:"anyUser,omitempty"`
	// SSLMode is how the proxy encrypts to the upstream: require (the
	// default), verify-ca, verify-full or disable.
	SSLMode string `json:"sslmode,omitempty"`
	// CACert is a PEM certificate to verify the upstream with, for a server
	// whose certificate is not from a public authority. Empty keeps the
	// one the route has on an edit; the system's roots when there is none.
	CACert string `json:"caCert,omitempty"`
	// MaxConns is how many real connections the route may open upstream.
	MaxConns int `json:"maxConns,omitempty"`
	// Pinning is the route's session pinning; nil is the default for an add
	// and keeps what the route has for an edit.
	Pinning *PGPinning `json:"pinning,omitempty"`
}

// DBProxyResult is the dbproxy service's one answer: the proxies on the
// server after the operation, and how the operation went.
type DBProxyResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Supported is false where this server cannot run a proxy; Why says
	// why in words and Reason as one of the Pooling* codes.
	Supported bool      `json:"supported"`
	Why       string    `json:"why,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Proxies   []DBProxy `json:"proxies"`
	// Applied says how a change reached the running proxy: "live" when it
	// took it without dropping a client, "restart" when it was restarted.
	Applied string `json:"applied,omitempty"`
	// PgBouncers are the PgBouncers on this server, for every list.
	PgBouncers []PgBouncerFound `json:"pgbouncers,omitempty"`
	// PortHolder is what listens on the port a pool was refused, when the
	// agent could tell.
	PortHolder *PortHolder `json:"portHolder,omitempty"`
}

// PortHolder is the process listening on a port.
type PortHolder struct {
	Port    int    `json:"port"`
	Process string `json:"process"`
	Unit    string `json:"unit,omitempty"`
	Pid     int    `json:"pid,omitempty"`
}

// PgBouncerFound is a PgBouncer on this server and what replacing it with
// a pool would carry over. It holds no password.
type PgBouncerFound struct {
	Config   string `json:"config"`
	Port     int    `json:"port"`
	Socket   string `json:"socket,omitempty"`
	PoolMode string `json:"poolMode,omitempty"`
	AuthType string `json:"authType,omitempty"`
	AuthUser string `json:"authUser,omitempty"`
	// Unit is its systemd service; Running whether it runs now, Enabled
	// whether it starts at boot.
	Unit    string `json:"unit,omitempty"`
	Running bool   `json:"running"`
	Enabled bool   `json:"enabled"`
	// Databases are its [databases], each with what the pool would do.
	Databases []PgBouncerDatabase `json:"databases"`
	// Notes are what an admin should know before replacing it.
	Notes []string `json:"notes,omitempty"`
	// Replaced is the port of an Argus pool on its port, after a cutover:
	// PgBouncer is stopped, and Rollback puts it back. WatchUntil is when
	// the agent stops watching that pool, if it still is.
	Replaced   int    `json:"replaced,omitempty"`
	WatchUntil string `json:"watchUntil,omitempty"`
	// Progress is the rehearsal, replacement or cutover running now, or
	// the last one for a while after it ended, step by step.
	Progress *PgBouncerProgress `json:"progress,omitempty"`
}

// PgBouncerProgress is a replacement as it runs.
type PgBouncerProgress struct {
	Op    string          `json:"op"`
	Steps []PgBouncerStep `json:"steps"`
	// Started and Finished are RFC 3339; Finished is empty while it runs.
	// Error is why it failed.
	Started  string `json:"started"`
	Finished string `json:"finished,omitempty"`
	Error    string `json:"error,omitempty"`
}

// PgBouncerStep is one step of a replacement.
type PgBouncerStep struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// State is waiting, running, done, skipped or failed.
	State string `json:"state"`
	// Detail is what the step is doing now, or what it found.
	Detail  string `json:"detail,omitempty"`
	Started string `json:"started,omitempty"`
}

// CarryEachDatabase is a PgBouncer "*" line a pool carries as every
// database its Postgres has, each by name.
const CarryEachDatabase = "each-database"

// PgBouncerDatabase is one [databases] line and how a pool carries it.
type PgBouncerDatabase struct {
	PoolerTarget
	// Carry is "any-user" (this server's Postgres, every role),
	// CarryEachDatabase for a "*" to this server's Postgres, or "skip" with
	// Why: a database on another server, or a "*" to one.
	Carry string `json:"carry"`
	Why   string `json:"why,omitempty"`
}

// DBProxyOwnLookupRole is the role the agent makes, with a password of its
// own, when a PgBouncer is replaced without a lookup role named.
const DBProxyOwnLookupRole = "argus_pool_lookup"

// lookupRole is the role a rehearsal or replacement checks applications as.
func (o DBProxyOp) lookupRole() string {
	if o.Lookup != nil {
		return o.Lookup.Role
	}
	return DBProxyOwnLookupRole
}

// DBProxy is one proxy on the server, as list reports it.
type DBProxy struct {
	Port       int  `json:"port"`
	MaxClients int  `json:"maxClients"`
	ClientTLS  bool `json:"clientTls,omitempty"`
	// Socket is the unix socket it also listens on, if any.
	Socket string `json:"socket,omitempty"`
	// Lookup is how it checks any-user routes' applications, if set.
	Lookup *DBProxyLookup `json:"lookup,omitempty"`
	// Replication is how many replication connections it passes through.
	Replication int    `json:"replication,omitempty"`
	CreatedBy   string `json:"createdBy,omitempty"`
	CreatedAt   string `json:"createdAt,omitempty"`
	// Running is whether the service answers; Error says why not.
	Running   bool             `json:"running"`
	Error     string           `json:"error,omitempty"`
	Clients   int              `json:"clients"`
	StartedAt string           `json:"startedAt,omitempty"`
	Routes    []DBProxyRouteAt `json:"routes"`
}

// DBProxyRouteAt is a route as configured and, when the proxy runs, live.
type DBProxyRouteAt struct {
	Name     string    `json:"name"`
	Host     string    `json:"host"`
	Port     int       `json:"port"`
	Database string    `json:"database"`
	Role     string    `json:"role"`
	AnyUser  bool      `json:"anyUser,omitempty"`
	SSLMode  string    `json:"sslmode"`
	HasCA    bool      `json:"hasCa,omitempty"`
	MaxConns int       `json:"maxConns"`
	Pinning  PGPinning `json:"pinning"`
	// Replicas, ReadName and ReadMaxConns as configured; Read is the read
	// name's live counts, and Servers what the proxy last learnt about each
	// server, when the proxy runs.
	Replicas     []string          `json:"replicas,omitempty"`
	ReadName     string            `json:"readName,omitempty"`
	ReadMaxConns int               `json:"readMaxConns,omitempty"`
	Read         *DBProxyPoolStat  `json:"read,omitempty"`
	Servers      []DBProxyServerAt `json:"servers,omitempty"`
	// Users is how many roles an any-user route has a pool for now.
	Users int `json:"users,omitempty"`
	// Live counts of the database's own name, every user's added
	// together; zero when the proxy is not running.
	DBProxyPoolStat
}

// DBProxyPoolStat is one pool's live counts.
type DBProxyPoolStat struct {
	Total       int   `json:"total"`
	Idle        int   `json:"idle"`
	InUse       int   `json:"inUse"`
	Waiting     int   `json:"waiting"`
	Acquires    int64 `json:"acquires"`
	WaitedMS    int64 `json:"waitedMs"`
	Timeouts    int64 `json:"timeouts"`
	Pinned      int   `json:"pinned"`
	MaxPinned   int   `json:"maxPinned"`
	PinsRefused int64 `json:"pinsRefused"`
	// Transactions and Queries are what this database's pool has relayed
	// since it was made; 0 from an agent older than them.
	Transactions int64 `json:"transactions,omitempty"`
	Queries      int64 `json:"queries,omitempty"`
}

// DBProxyServerAt is one server behind a database, as the proxy last found
// it: "primary" or "standby", or "" before any connection reached it; Down
// when its last dial failed, a few seconds ago at most.
type DBProxyServerAt struct {
	Address string `json:"address"`
	Role    string `json:"role,omitempty"`
	Down    bool   `json:"down,omitempty"`
}

var (
	// dbproxyName is what applications type as the database: a plain name,
	// so it is safe in a file name and needs no quoting anywhere.
	dbproxyName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)
	// dbproxyDatabase is the upstream's database name. It goes into a URL
	// path, escaped, never into SQL.
	dbproxyDatabase = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_$.-]{0,62}$`)
	dbproxyHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,62})(\.[A-Za-z0-9]([A-Za-z0-9-]{0,62}))*\.?$`)
)

func (o DBProxyOp) validateBouncer() error {
	if !strings.HasPrefix(o.Bouncer, "/") || strings.Contains(o.Bouncer, "..") || len(o.Bouncer) > 4096 {
		return errors.New("say which PgBouncer, by its config file")
	}
	return nil
}

// NeedsPassword says the agent waits for a FrameDBProxyPassword: an add
// does unless the route is any-user; an edit when it says NewPassword; a
// lookup always.
func (o DBProxyOp) NeedsPassword() bool {
	switch o.Op {
	case DBProxyRouteAdd:
		return o.Route == nil || !o.Route.AnyUser
	case DBProxyRouteEdit:
		return o.NewPassword
	case DBProxyLookupSet:
		return true
	case PgBouncerRehearse, PgBouncerReplace:
		return o.Lookup != nil
	}
	return false
}

// Validate checks an operation before anything runs and fills defaults.
func (o *DBProxyOp) Validate() error {
	switch o.Op {
	case DBProxyList:
		return nil
	case DBProxyCreate:
		if o.Port == 0 {
			o.Port = DBProxyPortDefault
		}
		if o.MaxClients == 0 {
			o.MaxClients = PoolMaxClientsDefault
		}
		if o.MaxClients < 1 || o.MaxClients > PoolMaxClientsLimit {
			return fmt.Errorf("application connections must be between 1 and %d", PoolMaxClientsLimit)
		}
		if err := validatePoolReplication(&o.Replication); err != nil {
			return err
		}
		return validateDBProxyPort(o.Port)
	case DBProxyDelete, DBProxyLookupClear:
		return validateDBProxyPort(o.Port)
	case PgBouncerRehearse, PgBouncerReplace, PgBouncerCutover:
		if o.Port == 0 {
			o.Port = DBProxyRehearsePort
		}
		if err := o.validateBouncer(); err != nil {
			return err
		}
		if o.Op != PgBouncerCutover {
			if o.MaxClients == 0 {
				o.MaxClients = PoolMaxClientsDefault
			}
			if o.MaxClients < 1 || o.MaxClients > PoolMaxClientsLimit {
				return fmt.Errorf("application connections must be between 1 and %d", PoolMaxClientsLimit)
			}
			if o.Lookup != nil {
				if err := o.Lookup.validate(); err != nil {
					return err
				}
			}
		}
		return validateDBProxyPort(o.Port)
	case PgBouncerRollback, PgBouncerRetire:
		return o.validateBouncer()
	case DBProxyAdopt:
		if err := validateDBProxyPort(o.From); err != nil {
			return err
		}
		if o.From == o.Port {
			return errors.New("a pool cannot take its own port's database")
		}
		return validateDBProxyPort(o.Port)
	case DBProxySettings:
		if o.MaxClients < 1 || o.MaxClients > PoolMaxClientsLimit {
			return fmt.Errorf("application connections must be between 1 and %d", PoolMaxClientsLimit)
		}
		return validateDBProxyPort(o.Port)
	case DBProxyLookupSet:
		if err := validateDBProxyPort(o.Port); err != nil {
			return err
		}
		if o.Lookup == nil {
			return errors.New("say which role the proxy looks applications up as")
		}
		return o.Lookup.validate()
	case DBProxyRouteAdd, DBProxyRouteEdit, DBProxyRouteRemove:
		if err := validateDBProxyPort(o.Port); err != nil {
			return err
		}
		if o.Route == nil {
			return errors.New("say which route")
		}
		if !dbproxyName.MatchString(o.Route.Name) {
			return errors.New("the name applications connect to must start with a letter or _ and hold only letters, digits, _ and -, up to 63")
		}
		switch o.Op {
		case DBProxyRouteAdd:
			return o.Route.validateAdd()
		case DBProxyRouteEdit:
			if !o.NewPassword && o.Route.unchanged() {
				return errors.New("nothing to change: give a new server, database, TLS mode, CA certificate, server connections, session pinning or password")
			}
			return o.Route.validateEdit()
		}
		return nil
	}
	return fmt.Errorf("unknown database proxy operation %q", o.Op)
}

func (l *DBProxyLookup) validate() error {
	if l.Port == 0 {
		l.Port = 5432
	}
	if l.Database == "" {
		l.Database = "postgres"
	}
	if !poolRole.MatchString(l.Role) {
		return errors.New("the lookup role must be a plain Postgres role name")
	}
	if l.Port < 1 || l.Port > 65535 {
		return fmt.Errorf("Postgres's port must be between 1 and 65535, not %d", l.Port)
	}
	if !dbproxyDatabase.MatchString(l.Database) {
		return errors.New("the database name must be letters, digits, _, $, . and -, up to 63")
	}
	return nil
}

// LoopbackHost says host is this server itself, the only place an
// any-user route may send to.
func LoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateDBProxyPort(port int) error {
	if port < 1024 || port > 65535 {
		return fmt.Errorf("the proxy's port must be between 1024 and 65535, not %d", port)
	}
	return nil
}

func (r *DBProxyRoute) validateAdd() error {
	if r.SSLMode == "" {
		r.SSLMode = SSLRequire
		// Over loopback TLS protects nothing, and a local Postgres often
		// has none to offer.
		if LoopbackHost(r.Host) {
			r.SSLMode = SSLDisable
		}
	}
	if r.Port == 0 {
		r.Port = 5432
	}
	if r.MaxConns == 0 {
		r.MaxConns = PoolMaxConnsDefault
	}
	if r.Host == "" {
		return errors.New("say which server the database is on")
	}
	if r.Database == "" {
		return errors.New("say which database on that server")
	}
	switch {
	case r.AnyUser && r.Role != "":
		return errors.New("an any-user route signs in as each application's own role; give no role")
	case r.AnyUser && !LoopbackHost(r.Host):
		return errors.New("only a database on this server can take any user: the proxy checks them against this server's Postgres")
	case !r.AnyUser && !poolRole.MatchString(r.Role):
		return errors.New("the role must be a plain Postgres role name")
	}
	if err := r.validateSet(); err != nil {
		return err
	}
	r.ReplicasSet = false
	r.fillRead()
	return nil
}

// fillRead gives a route with replicas its read name and size.
func (r *DBProxyRoute) fillRead() {
	if len(r.Replicas) == 0 {
		r.ReadName, r.ReadMaxConns = "", 0
		return
	}
	if r.ReadName == "" {
		r.ReadName = DBProxyReadName(r.Name)
	}
	if r.ReadMaxConns == 0 {
		r.ReadMaxConns = r.MaxConns
	}
}

// DBProxyReadName is the read name a route called name gets by default.
func DBProxyReadName(name string) string {
	if len(name) > 60 {
		name = name[:60]
	}
	return name + "_ro"
}

// unchanged says an edit sets nothing.
func (r DBProxyRoute) unchanged() bool {
	return r.Host == "" && r.Port == 0 && r.Database == "" && r.SSLMode == "" && r.CACert == "" && r.MaxConns == 0 && r.Pinning == nil &&
		!r.ReplicasSet && r.ReadName == "" && r.ReadMaxConns == 0
}

func (r *DBProxyRoute) validateEdit() error {
	if r.Role != "" || r.AnyUser {
		return errors.New("a route's role cannot change; remove the route and add it again as the other role")
	}
	return r.validateSet()
}

// validateSet checks whatever fields are set.
func (r *DBProxyRoute) validateSet() error {
	if r.Host != "" && !ValidDBProxyHost(r.Host) {
		return fmt.Errorf("%q is not a host name or an IP address", r.Host)
	}
	if err := validateReplicas(r.Replicas); err != nil {
		return err
	}
	if r.ReadName != "" && (!dbproxyName.MatchString(r.ReadName) || r.ReadName == r.Name) {
		return errors.New("the read name must be a plain name, different from the database's own")
	}
	if r.ReadMaxConns < 0 || r.ReadMaxConns > PoolMaxConnsLimit {
		return fmt.Errorf("read connections must be between 1 and %d", PoolMaxConnsLimit)
	}
	if r.Port < 0 || r.Port > 65535 {
		return fmt.Errorf("the database's port must be between 1 and 65535, not %d", r.Port)
	}
	if r.Database != "" && !dbproxyDatabase.MatchString(r.Database) {
		return errors.New("the database name must be letters, digits, _, $, . and -, up to 63")
	}
	switch r.SSLMode {
	case "", SSLDisable, SSLRequire, SSLVerifyCA, SSLVerifyFull:
	default:
		return fmt.Errorf("the TLS mode must be disable, require, verify-ca or verify-full, not %q", r.SSLMode)
	}
	if r.CACert != "" {
		if r.SSLMode == SSLDisable {
			return errors.New("a CA certificate does nothing without TLS; choose require, verify-ca or verify-full")
		}
		if err := ValidCACert(r.CACert); err != nil {
			return err
		}
	}
	if r.MaxConns < 0 || r.MaxConns > PoolMaxConnsLimit {
		return fmt.Errorf("server connections must be between 1 and %d", PoolMaxConnsLimit)
	}
	if r.Pinning != nil {
		return r.Pinning.Validate(r.MaxConns)
	}
	return nil
}

// validateReplicas checks a route's other servers: host:port each, at most
// DBProxyMaxReplicas, none twice.
func validateReplicas(replicas []string) error {
	if len(replicas) > DBProxyMaxReplicas {
		return fmt.Errorf("at most %d replicas for one database", DBProxyMaxReplicas)
	}
	seen := make(map[string]bool, len(replicas))
	for _, address := range replicas {
		if _, _, err := SplitDBProxyAddress(address); err != nil {
			return err
		}
		if seen[address] {
			return fmt.Errorf("%s is listed twice", address)
		}
		seen[address] = true
	}
	return nil
}

// SplitDBProxyAddress reads a replica's host:port.
func SplitDBProxyAddress(address string) (string, int, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", 0, fmt.Errorf("%q is not host:port", address)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", 0, fmt.Errorf("%q has no valid port", address)
	}
	if !ValidDBProxyHost(host) {
		return "", 0, fmt.Errorf("%q is not a host name or an IP address", host)
	}
	return host, n, nil
}

// ValidDBProxyHost says host is an IP address or a DNS name: nothing that
// could be read as a socket path, a URL or a list of hosts.
func ValidDBProxyHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	return dbproxyHostname.MatchString(host)
}

// ValidCACert checks a pasted CA certificate: PEM, certificates only.
func ValidCACert(text string) error {
	if len(text) > DBProxyMaxCACert {
		return fmt.Errorf("the CA certificate is over %d KB", DBProxyMaxCACert>>10)
	}
	rest, n := []byte(text), 0
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return fmt.Errorf("the CA field holds a %s; paste certificates only, never a key", strings.ToLower(b.Type))
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return fmt.Errorf("the CA certificate cannot be read: %w", err)
		}
		n++
	}
	if n == 0 || strings.TrimSpace(string(rest)) != "" {
		return errors.New("the CA field must hold PEM certificates (-----BEGIN CERTIFICATE-----)")
	}
	return nil
}

// Text is what Activity says an operation did: never a password, never a
// certificate's body.
func (o DBProxyOp) Text() string {
	switch o.Op {
	case DBProxyCreate:
		s := fmt.Sprintf("start a database proxy on port %d for up to %d application connections", o.Port, o.MaxClients)
		if o.ClientTLS {
			s += ", with TLS for applications"
		}
		if o.Replication > 0 {
			s += fmt.Sprintf(", and %d replication connections", o.Replication)
		}
		if o.Socket {
			s += ", also on Postgres's unix socket directory"
		}
		return s
	case DBProxyDelete:
		return fmt.Sprintf("stop and remove the database proxy on port %d", o.Port)
	case DBProxyRouteRemove:
		return fmt.Sprintf("remove %s from the database proxy on port %d", o.routeName(), o.Port)
	case DBProxyRouteAdd:
		r := o.Route
		as, per := r.Role, ""
		if r.AnyUser {
			as, per = "whichever role signs in", " for each role"
		}
		return fmt.Sprintf("send %s on the database proxy on port %d to %s on %s as %s (TLS %s), up to %d server connections%s",
			r.Name, o.Port, r.Database, net.JoinHostPort(r.Host, fmt.Sprint(r.Port)), as, r.SSLMode, r.MaxConns, per) + r.extraText()
	case DBProxyLookupSet:
		l := o.Lookup
		return fmt.Sprintf("have the database proxy on port %d check applications against Postgres on port %d, signing in to %s as %s",
			o.Port, l.Port, l.Database, l.Role)
	case DBProxyLookupClear:
		return fmt.Sprintf("stop the database proxy on port %d checking applications against Postgres", o.Port)
	case PgBouncerRehearse:
		return fmt.Sprintf("rehearse replacing the PgBouncer of %s with a pool on port %d, checking applications as %s", o.Bouncer, o.Port, o.lookupRole())
	case PgBouncerReplace:
		return fmt.Sprintf("replace the PgBouncer of %s with a pool on its own port, checking applications as %s", o.Bouncer, o.lookupRole())
	case PgBouncerCutover:
		return fmt.Sprintf("replace the PgBouncer of %s with the pool rehearsed on port %d, on PgBouncer's own port", o.Bouncer, o.Port)
	case PgBouncerRollback:
		return fmt.Sprintf("put the PgBouncer of %s back in place of Argus's pool", o.Bouncer)
	case DBProxyAdopt:
		as := "its role"
		if o.AnyUser {
			as = "any user"
		}
		return fmt.Sprintf("add the database pooled on port %d to the pool on port %d, as %s", o.From, o.Port, as)
	case DBProxySettings:
		return fmt.Sprintf("allow up to %d application connections on the pool on port %d, restarting it", o.MaxClients, o.Port)
	case PgBouncerRetire:
		return fmt.Sprintf("disable the PgBouncer service of %s so it does not start at boot; nothing is uninstalled", o.Bouncer)
	case DBProxyRouteEdit:
		text := o.Route.editText()
		if o.NewPassword {
			text = strings.TrimPrefix(text+", the role's new password", ", ")
		}
		return fmt.Sprintf("change %s on the database proxy on port %d: %s", o.routeName(), o.Port, text)
	}
	return o.Op
}

func (o DBProxyOp) routeName() string {
	if o.Route == nil {
		return "a route"
	}
	return o.Route.Name
}

func (r DBProxyRoute) extraText() string {
	s := ""
	if len(r.Replicas) > 0 {
		s += fmt.Sprintf("; replicas %s, read through %s with up to %d connections", strings.Join(r.Replicas, ", "), r.ReadName, r.ReadMaxConns)
	}
	if r.CACert != "" {
		s += ", verified with the CA certificate given"
	}
	if r.Pinning != nil {
		s += ", " + r.Pinning.String()
	}
	return s
}

func (r DBProxyRoute) editText() string {
	var parts []string
	if r.Host != "" || r.Port != 0 {
		parts = append(parts, "a new server")
		if r.Host != "" {
			parts[len(parts)-1] += " " + r.Host
		}
		if r.Port != 0 {
			parts[len(parts)-1] += fmt.Sprintf(" port %d", r.Port)
		}
	}
	if r.Database != "" {
		parts = append(parts, "database "+r.Database)
	}
	if r.ReplicasSet {
		if len(r.Replicas) == 0 {
			parts = append(parts, "no replicas")
		} else {
			parts = append(parts, "replicas "+strings.Join(r.Replicas, ", "))
		}
	}
	if r.ReadName != "" {
		parts = append(parts, "read name "+r.ReadName)
	}
	if r.ReadMaxConns > 0 {
		parts = append(parts, fmt.Sprintf("up to %d read connections", r.ReadMaxConns))
	}
	if r.SSLMode != "" {
		parts = append(parts, "TLS "+r.SSLMode)
	}
	if r.CACert != "" {
		parts = append(parts, "a new CA certificate")
	}
	if r.MaxConns > 0 {
		parts = append(parts, fmt.Sprintf("up to %d server connections", r.MaxConns))
	}
	if r.Pinning != nil {
		parts = append(parts, r.Pinning.String())
	}
	return strings.Join(parts, ", ")
}
