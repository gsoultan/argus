package tunnel

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

/*
A Postgres server's connections, and keeping some of them for the people
Argus lets in.

Postgres allows max_connections client backends. The last
superuser_reserved_connections of them are kept for superusers, and from
Postgres 16 the reserved_connections before those for roles holding
pg_use_reserved_connections. When the rest are taken, every other role is
refused with SQLSTATE 53300 "remaining connection slots are reserved for
roles with the SUPERUSER attribute". Argus's people sign in as their own
roles, members of argus_people, never superusers, so an application that
leaks connections locks them out of the very server they would fix it on.

Argus does not hand out superuser for this. Instead:

  - connections lists the server's client connections (who, from where,
    doing what for how long; never the statement text), read by the agent's
    pg-admin helper as the server's postgres account, which signs in on a
    superuser slot and so still gets in when the server is full;
  - connections.end ends some of them, each named by pid and start time, so
    a pid Postgres has since given to another connection is left alone;
  - connections.reserve keeps slots for argus_people (Postgres 16 and
    later): ALTER SYSTEM SET reserved_connections and GRANT
    pg_use_reserved_connections TO argus_people. reserved_connections is
    read at start, so it works from the next restart, which Argus does only
    when the person says so.

Before Postgres 16 nothing but superuser can be kept. The fallback, on every
version, is that a DBA session opens on a full server anyway: the agent
finds its own connection refused with 53300 and opens the session without
one, able only to run these three operations through the helper.
*/

// Connection kinds.
const (
	// AdminConns reads the server's connections.
	AdminConns = "connections"
	// AdminConnsEnd ends the connections Conns.Keys names.
	AdminConnsEnd = "connections.end"
	// AdminConnsReserve keeps Conns.Reserve slots for argus_people, or
	// stops keeping any at 0; Restart restarts Postgres so it takes effect.
	AdminConnsReserve = "connections.reserve"
)

// PGConnsKind says kind is one of the connection operations.
func PGConnsKind(kind string) bool {
	return kind == AdminConns || kind == AdminConnsEnd || kind == AdminConnsReserve
}

// PGFullCode is the SQLSTATE Postgres refuses a connection with when only
// reserved slots are left (too_many_connections).
const PGFullCode = "53300"

// PGPeopleRole is the group role every person Argus lets in belongs to.
const PGPeopleRole = "argus_people"

// PGReserveMax bounds the slots connections.reserve keeps. A handful is
// enough to get in and end what holds the rest; more takes them from the
// applications.
const PGReserveMax = 20

// PGReserveVersion is the first Postgres with reserved_connections.
const PGReserveVersion = 160000

// MaxPGBackends bounds the connections one reading lists, and
// MaxPGConnsEnd the ones one connections.end ends.
const (
	MaxPGBackends = 500
	MaxPGConnsEnd = 200
)

// PGConnsSpec is what a connection operation acts on.
type PGConnsSpec struct {
	// Keys are the connections to end, each pid@backend_start in
	// microseconds since the epoch.
	Keys []string `json:"keys,omitempty"`
	// Reserve is the slots to keep for argus_people; 0 stops keeping any.
	Reserve int `json:"reserve"`
}

// pgBackendKey is a connection as connections.end names it.
var pgBackendKey = regexp.MustCompile(`^[1-9][0-9]{0,9}@[0-9]{1,20}$`)

// PGBackendKey names a connection by its pid and when it started.
func PGBackendKey(pid int, startMicros int64) string {
	return strconv.Itoa(pid) + "@" + strconv.FormatInt(startMicros, 10)
}

// PGBackendKeySplit reads a key back; ok is false for anything that is not one.
func PGBackendKeySplit(key string) (pid int, startMicros int64, ok bool) {
	if !pgBackendKey.MatchString(key) {
		return 0, 0, false
	}
	p, s, _ := strings.Cut(key, "@")
	pid, err := strconv.Atoi(p)
	if err != nil || pid <= 0 || pid > 1<<31-1 {
		return 0, 0, false
	}
	startMicros, err = strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return pid, startMicros, true
}

// PGConnCount is how full a server's connections are.
type PGConnCount struct {
	VersionNum int `json:"versionNum"`
	// Max is max_connections; SuperuserReserved superuser_reserved_connections;
	// Reserved reserved_connections (0 before Postgres 16), all as running.
	Max               int `json:"max"`
	SuperuserReserved int `json:"superuserReserved"`
	Reserved          int `json:"reserved"`
	// InUse counts client backends, superusers' too: all of them count
	// against max_connections.
	InUse int `json:"inUse"`
	// ArgusReserved says argus_people holds pg_use_reserved_connections.
	ArgusReserved bool `json:"argusReserved"`
}

// Ordinary is the slots a role with no reserved slots may take.
func (c PGConnCount) Ordinary() int {
	return max(0, c.Max-c.SuperuserReserved-c.Reserved)
}

// NearlyFull says nine in ten ordinary slots are taken: the next few
// connections are an application's last.
func (c PGConnCount) NearlyFull() bool {
	o := c.Ordinary()
	return o > 0 && c.InUse*10 >= o*9
}

// Eased says fewer than eight in ten are: an alert for NearlyFull closes
// here, not at the line it rang at, so a server hovering there rings once.
func (c PGConnCount) Eased() bool {
	return c.InUse*10 < c.Ordinary()*8
}

// ArgusKept says Argus's people have slots kept for them now.
func (c PGConnCount) ArgusKept() bool { return c.ArgusReserved && c.Reserved > 0 }

// PGBackend is one client connection, without what it runs.
type PGBackend struct {
	Key      string `json:"key"`
	PID      int    `json:"pid"`
	Role     string `json:"role"`
	App      string `json:"app,omitempty"`
	Database string `json:"database,omitempty"`
	// Client is the address it came from, "socket" for a Unix socket.
	Client string `json:"client,omitempty"`
	// State is pg_stat_activity's: active, idle, idle in transaction, …
	State  string `json:"state,omitempty"`
	StateS int64  `json:"stateS"`
	AgeS   int64  `json:"ageS"`
	// Superuser connections are listed, counted, and never ended here.
	Superuser bool `json:"superuser,omitempty"`
}

// PGConns answers the connection operations: the server's connections as
// they are after it.
type PGConns struct {
	PGConnCount
	// ReservedNext is reserved_connections as the next start reads it;
	// PendingRestart says that differs from now.
	ReservedNext   int         `json:"reservedNext"`
	PendingRestart bool        `json:"pendingRestart,omitempty"`
	Backends       []PGBackend `json:"backends"`
	// More says there were more than MaxPGBackends.
	More bool `json:"more,omitempty"`
	// SQL is what the operation runs (or, for a preview, would).
	SQL string `json:"sql,omitempty"`
	// Ended counts the connections connections.end ended.
	Ended int `json:"ended,omitempty"`
	// Service is the systemd unit a restart goes through, "" when the agent
	// found none. Restarted and RestartError say how a restart went.
	Service      string `json:"service,omitempty"`
	Restarted    bool   `json:"restarted,omitempty"`
	RestartError string `json:"restartError,omitempty"`
	PID          int    `json:"pid,omitempty"`
}

// PGConnsText is what a connection operation is recorded and approved as.
// It is built from the operation alone, so the control plane and the agent
// arrive at the same text.
func PGConnsText(op *PGAdminOp) (string, error) {
	if op == nil || !PGConnsKind(op.Kind) {
		return "", errors.New("not a connection operation")
	}
	switch op.Kind {
	case AdminConns:
		return "LIST CONNECTIONS", nil
	case AdminConnsEnd:
		if op.Conns == nil || len(op.Conns.Keys) == 0 {
			return "", errors.New("name the connections to end")
		}
		if len(op.Conns.Keys) > MaxPGConnsEnd {
			return "", fmt.Errorf("end at most %d connections at once", MaxPGConnsEnd)
		}
		keys := slices.Clone(op.Conns.Keys)
		slices.Sort(keys)
		keys = slices.Compact(keys)
		for _, k := range keys {
			if _, _, ok := PGBackendKeySplit(k); !ok {
				return "", fmt.Errorf("%q is not a connection", k)
			}
		}
		return "END CONNECTIONS " + strings.Join(keys, ", ") +
			" (pg_terminate_backend as the server's postgres account; one that has since changed, or a superuser's, is left alone)", nil
	}
	if op.Conns == nil {
		return "", errors.New("say how many slots to keep")
	}
	n := op.Conns.Reserve
	if n < 0 || n > PGReserveMax {
		return "", fmt.Errorf("keep 0 to %d slots for Argus", PGReserveMax)
	}
	lines := []string{"ALTER SYSTEM SET reserved_connections = '" + strconv.Itoa(n) + "'",
		"GRANT pg_use_reserved_connections TO " + PGPeopleRole}
	if n == 0 {
		lines = []string{"ALTER SYSTEM RESET reserved_connections",
			"REVOKE pg_use_reserved_connections FROM " + PGPeopleRole}
	}
	lines = append(lines, "SELECT pg_reload_conf()")
	if op.Restart {
		lines = append(lines, "RESTART POSTGRES")
	}
	return strings.Join(lines, ";\n"), nil
}

// PGConnsMutates says the operation changes something.
func PGConnsMutates(op *PGAdminOp) bool {
	return op != nil && (op.Kind == AdminConnsEnd || op.Kind == AdminConnsReserve)
}
