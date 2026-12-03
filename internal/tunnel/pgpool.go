package tunnel

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

/*
Connection pooling for a Postgres database: argus-dbproxy, the pooler of
github.com/gsoultan/nextar/pkg/pgproxy, run by the agent as a systemd
service of its own on the database's server (`argus-agent dbproxy`).

One pool is one database, one role and one port. The proxy logs in to
Postgres as that same role, so Postgres's permissions, row security and
audit still see the application, not a shared pooler account. Applications
connect to the pool's port with the role's usual password, which the proxy
checks against a SCRAM verifier of its own.

Setting one up and removing one are DBA admin operations, recorded before
they run like any other change; listing is a read. The role's password
crosses the session once, in Pool.Password, is redacted from every record,
and on the server lives only in a root-only file systemd hands the service.
*/

const (
	// AdminPoolingList lists this database's pools on its server, live.
	AdminPoolingList = "pooling.list"
	// AdminPoolingSetup sets one up: Pool says which role and port.
	AdminPoolingSetup = "pooling.setup"
	// AdminPoolingRemove stops one and removes what setup installed.
	AdminPoolingRemove = "pooling.remove"
	// AdminPoolingEdit changes a pool in place: its server connections,
	// application connections or the role's password.
	AdminPoolingEdit = "pooling.edit"
)

// PoolingKind says whether kind is one of the pooling operations.
func PoolingKind(kind string) bool {
	return kind == AdminPoolingList || kind == AdminPoolingSetup || kind == AdminPoolingRemove || kind == AdminPoolingEdit
}

// PGPoolSpec is what pooling.setup, pooling.edit and pooling.remove are
// given. For an edit, Role is not used, and a zero or empty field keeps what
// the pool has.
type PGPoolSpec struct {
	// Port the pool listens on, on every interface of the server.
	Port int `json:"port"`
	// Role the applications connect as, and the proxy logs in as.
	Role string `json:"role,omitempty"`
	// Password is the role's, to log in upstream and to check clients
	// against. Setup only; never recorded, echoed or stored by Argus.
	Password string `json:"password,omitempty"`
	// MaxConns is how many real Postgres connections the pool may open;
	// MaxClients how many application connections it accepts.
	MaxConns   int `json:"maxConns,omitempty"`
	MaxClients int `json:"maxClients,omitempty"`
	// Replication is how many replication connections (a CDC consumer's
	// replication=database stream) the pool passes through, each on a
	// Postgres connection of its own outside the pool. Zero refuses them,
	// the default: every client reaches Postgres as the one role, so this
	// lets anyone who can sign in to the pool read the WAL that role may.
	// A pointer so an edit can set zero; absent is no change.
	Replication *int `json:"replication,omitempty"`
	// Pinning is the pool's session pinning; nil is the default for a setup
	// and keeps what the pool has for an edit.
	Pinning *PGPinning `json:"pinning,omitempty"`
}

// Pooling limits: the pool must stay well under Postgres's own
// max_connections, and a client is a descriptor and about a kilobyte.
const (
	PoolMaxConnsDefault   = 20
	PoolMaxConnsLimit     = 500
	PoolMaxClientsDefault = 1000
	PoolMaxClientsLimit   = 20000
	// Each replication connection holds a walsender, of which Postgres
	// has max_wal_senders, ten by default.
	PoolReplicationLimit = 64
)

var poolRole = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$-]{0,62}$`)

// ValidatePGPool checks a setup or remove before anything runs, and fills
// the defaults.
func ValidatePGPool(op *PGAdminOp) error {
	p := op.Pool
	if p == nil {
		return errors.New("say which pool: a port, and for setup a role")
	}
	if p.Port < 1024 || p.Port > 65535 {
		return fmt.Errorf("the pool's port must be between 1024 and 65535, not %d", p.Port)
	}
	if op.Kind == AdminPoolingRemove {
		return nil
	}
	if op.Kind == AdminPoolingEdit {
		return validatePoolEdit(p)
	}
	if !poolRole.MatchString(p.Role) {
		return errors.New("the role must be a plain Postgres role name")
	}
	if p.Password == "" {
		return errors.New("the role's password is needed: the pool logs in to Postgres as that role")
	}
	if p.MaxConns == 0 {
		p.MaxConns = PoolMaxConnsDefault
	}
	if p.MaxClients == 0 {
		p.MaxClients = PoolMaxClientsDefault
	}
	if p.MaxConns < 1 || p.MaxConns > PoolMaxConnsLimit {
		return fmt.Errorf("server connections must be between 1 and %d", PoolMaxConnsLimit)
	}
	if p.MaxClients < 1 || p.MaxClients > PoolMaxClientsLimit {
		return fmt.Errorf("application connections must be between 1 and %d", PoolMaxClientsLimit)
	}
	if p.Replication == nil {
		p.Replication = new(int)
	}
	if err := validatePoolReplication(p.Replication); err != nil {
		return err
	}
	if p.Pinning != nil {
		return p.Pinning.Validate(p.MaxConns)
	}
	return nil
}

func validatePoolReplication(n *int) error {
	if n != nil && (*n < 0 || *n > PoolReplicationLimit) {
		return fmt.Errorf("replication connections must be between 0 and %d", PoolReplicationLimit)
	}
	return nil
}

func validatePoolEdit(p *PGPoolSpec) error {
	if p.MaxConns == 0 && p.MaxClients == 0 && p.Password == "" && p.Replication == nil && p.Pinning == nil {
		return errors.New("nothing to change: give server connections, application connections, replication connections, session pinning or a new password")
	}
	if err := validatePoolReplication(p.Replication); err != nil {
		return err
	}
	if p.MaxConns < 0 || p.MaxConns > PoolMaxConnsLimit {
		return fmt.Errorf("server connections must be between 1 and %d", PoolMaxConnsLimit)
	}
	if p.MaxClients < 0 || p.MaxClients > PoolMaxClientsLimit {
		return fmt.Errorf("application connections must be between 1 and %d", PoolMaxClientsLimit)
	}
	if p.Pinning != nil {
		// The size it is checked against is the pool's, which the agent
		// knows; here only what the setting alone allows.
		return p.Pinning.Validate(p.MaxConns)
	}
	return nil
}

// PGPoolText is what a pooling change records: what it does, never the
// password.
func PGPoolText(op PGAdminOp, database string) string {
	p := op.Pool
	if p == nil {
		return op.Kind
	}
	if op.Kind == AdminPoolingRemove {
		return fmt.Sprintf("-- argus-dbproxy: stop and remove the pool on port %d", p.Port)
	}
	if op.Kind == AdminPoolingEdit {
		return poolEditText(*p)
	}
	text := fmt.Sprintf("-- argus-dbproxy: pool %s as %s on port %d, up to %d server connections and %d application connections",
		database, p.Role, p.Port, p.MaxConns, p.MaxClients)
	if p.Replication != nil && *p.Replication > 0 {
		text += fmt.Sprintf(", and %d replication connections", *p.Replication)
	}
	if p.Pinning != nil {
		text += ", " + p.Pinning.String()
	}
	return text
}

func replicationText(n int) string {
	if n == 0 {
		return "no replication connections"
	}
	return fmt.Sprintf("up to %d replication connections", n)
}

func poolEditText(p PGPoolSpec) string {
	var parts []string
	if p.MaxConns > 0 {
		parts = append(parts, fmt.Sprintf("up to %d server connections", p.MaxConns))
	}
	if p.MaxClients > 0 {
		parts = append(parts, fmt.Sprintf("up to %d application connections", p.MaxClients))
	}
	if p.Replication != nil {
		parts = append(parts, replicationText(*p.Replication))
	}
	if p.Pinning != nil {
		parts = append(parts, p.Pinning.String())
	}
	if p.Password != "" {
		parts = append(parts, "the role's new password")
	}
	return fmt.Sprintf("-- argus-dbproxy: change the pool on port %d to %s", p.Port, strings.Join(parts, ", "))
}

// PGPool is one pool, as pooling.list reports it.
type PGPool struct {
	Port       int    `json:"port"`
	Database   string `json:"database"`
	Role       string `json:"role"`
	MaxConns   int    `json:"maxConns"`
	MaxClients int    `json:"maxClients"`
	// Replication is how many replication connections the pool passes
	// through; zero refuses them.
	Replication int    `json:"replication"`
	CreatedBy   string `json:"createdBy,omitempty"`
	CreatedAt   string `json:"createdAt,omitempty"`
	// Running is whether the service answers; Error says why not.
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
	// Live counts, when Running.
	Clients int `json:"clients"`
	Waiting int `json:"waiting"`
	Total   int `json:"total"`
	Idle    int `json:"idle"`
	InUse   int `json:"inUse"`
	// Acquires and the time spent waiting for a connection since it started.
	Acquires  int64  `json:"acquires"`
	WaitedMS  int64  `json:"waitedMs"`
	Timeouts  int64  `json:"timeouts"`
	StartedAt string `json:"startedAt,omitempty"`
	// Reloadable is whether the running pool takes a new server connection
	// count without a restart. A pool started by an older agent does not,
	// and an edit restarts it instead.
	Reloadable bool `json:"reloadable,omitempty"`
	// Pinning is the pool's session pinning as configured. PinningKnown says
	// the running pool reports pinning at all; one from an older agent
	// neither pins nor reports it. Pinned is the connections pinned clients
	// hold now, MaxPinned the cap in force, PinsRefused the statements
	// refused at it since the pool started, and PinnedClients who and why.
	Pinning       PGPinning        `json:"pinning"`
	PinningKnown  bool             `json:"pinningKnown,omitempty"`
	Pinned        int              `json:"pinned"`
	MaxPinned     int              `json:"maxPinned"`
	PinsRefused   int64            `json:"pinsRefused"`
	PinnedClients []PGPinnedClient `json:"pinnedClients,omitempty"`
}

// PGPoolSizing is what the console suggests a pool's sizes from: the
// server's cores and what Postgres has room for. Every count is read when
// the list is; an older agent, or a read that failed, sends none.
type PGPoolSizing struct {
	// CPUs is the database server's logical cores.
	CPUs int `json:"cpus"`
	// MaxConnections is Postgres's max_connections, and Reserved what of it
	// only superusers (superuser_reserved_connections) or roles with
	// pg_use_reserved_connections (reserved_connections, Postgres 16 and
	// later) may use.
	MaxConnections int `json:"maxConnections"`
	Reserved       int `json:"reserved"`
	// InUse is client connections to the whole server now; OnDatabase those
	// to this database.
	InUse      int `json:"inUse"`
	OnDatabase int `json:"onDatabase"`
}

// PGPooling answers pooling.list, and a setup or remove with the list after.
type PGPooling struct {
	// Supported is false where the agent cannot run a pool (not Linux with
	// systemd, not root, or Postgres not on this server); Why says which, in
	// words, and Reason as one of the Pooling* codes, so the console can name
	// the fix without reading the words. An older agent sends Why alone.
	Supported bool     `json:"supported"`
	Why       string   `json:"why,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Pools     []PGPool `json:"pools"`
	// Sizing is what the suggested sizes are worked out from, when it could
	// be read.
	Sizing *PGPoolSizing `json:"sizing,omitempty"`
}

// Why a server cannot run argus-dbproxy, as PGPooling.Reason carries it.
const (
	// PoolingNotLinux: the server is not Linux. Nothing on it can change that.
	PoolingNotLinux = "not_linux"
	// PoolingNoSystemd: Linux without systemd, which runs each pool.
	PoolingNoSystemd = "no_systemd"
	// PoolingNotRoot: the agent runs as another user, so it cannot install a service.
	PoolingNotRoot = "not_root"
	// PoolingNoProgram: the agent could not find its own program to run.
	PoolingNoProgram = "no_program"
	// PoolingElsewhere: this database's Postgres is on another server.
	PoolingElsewhere = "elsewhere"
)
