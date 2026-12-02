package tunnel

import (
	"errors"
	"fmt"
	"regexp"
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
)

// PoolingKind says whether kind is one of the pooling operations.
func PoolingKind(kind string) bool {
	return kind == AdminPoolingList || kind == AdminPoolingSetup || kind == AdminPoolingRemove
}

// PGPoolSpec is what pooling.setup and pooling.remove are given.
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
}

// Pooling limits: the pool must stay well under Postgres's own
// max_connections, and a client is a descriptor and about a kilobyte.
const (
	PoolMaxConnsDefault   = 20
	PoolMaxConnsLimit     = 500
	PoolMaxClientsDefault = 1000
	PoolMaxClientsLimit   = 20000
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
	return fmt.Sprintf("-- argus-dbproxy: pool %s as %s on port %d, up to %d server connections and %d application connections",
		database, p.Role, p.Port, p.MaxConns, p.MaxClients)
}

// PGPool is one pool, as pooling.list reports it.
type PGPool struct {
	Port       int    `json:"port"`
	Database   string `json:"database"`
	Role       string `json:"role"`
	MaxConns   int    `json:"maxConns"`
	MaxClients int    `json:"maxClients"`
	CreatedBy  string `json:"createdBy,omitempty"`
	CreatedAt  string `json:"createdAt,omitempty"`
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
