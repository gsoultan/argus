package tunnel

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

/*
A Postgres cluster: a primary and the streaming replicas Argus made of it,
which fail over to one another. The control plane decides (with nextar's
pkg/ha, as the witness among the voters); each member's agent runs the
cluster job (BackupJobCluster) that carries out one step on its own server:

	probe    what this server's Postgres is: primary or replica, how far its
	         WAL has got, whether it streams, and the agent's lease and fence
	lease    the primary's right to take writes until a moment, renewed while
	         a majority of voters see it. The agent keeps it in a root-only
	         file; when it runs out and no replica streams from this server,
	         the agent stops Postgres itself (self-fencing), so a primary cut
	         off from everyone cannot go on writing beside a promoted one
	fence    stop Postgres now, before a replica is promoted
	promote  pg_promote() on a replica
	follow   point a running replica at a new primary (host and port only;
	         its password never leaves this server)
	slot     make a follower's physical slot on a new primary
	start    start Postgres again after a self-fence, when no one was promoted
	         in the meantime (same term)
	release  forget the lease: the cluster is gone, nothing to self-fence

Every step is idempotent: a second fence of a stopped server, or a second
promote of a primary, says it is done.
*/

// BackupJobCluster runs one cluster step on a member's server.
const BackupJobCluster = "cluster"

const (
	ClusterProbe   = "probe"
	ClusterLease   = "lease"
	ClusterFence   = "fence"
	ClusterPromote = "promote"
	ClusterFollow  = "follow"
	ClusterSlot    = "slot"
	ClusterStart   = "start"
	ClusterRelease = "release"
	// MySQL and MariaDB (agent/mycluster.go). account makes a member's
	// replication password, kept on its server, and answers its verifier;
	// grant makes the account on the primary from that verifier; rejoin
	// makes a fenced former primary a replica of the new one, refusing when
	// it holds transactions the new primary never got.
	ClusterAccount = "account"
	ClusterGrant   = "grant"
	ClusterRejoin  = "rejoin"
)

// ClusterLeaseMax is the furthest ahead a lease may run.
const ClusterLeaseMax = 10 * time.Minute

// GrantCluster is what a cluster job acts on.
type GrantCluster struct {
	Op string `json:"op"`
	// Term is the cluster's term: the lease's, the fence's, the promotion's.
	Term uint64 `json:"term,omitempty"`
	// LeaseUntil is when the lease runs out, for lease.
	LeaseUntil time.Time `json:"leaseUntil,omitzero"`
	// The primary to stream from, for follow.
	PrimaryHost string `json:"primaryHost,omitempty"`
	PrimaryPort int    `json:"primaryPort,omitempty"`
	// Slot is the follower's slot: made on a new primary by slot, and the
	// one a follower streams from after follow.
	Slot string `json:"slot,omitempty"`
	// Account and Verifier are a MySQL member's replication account, for
	// account and grant.
	Account  string `json:"account,omitempty"`
	Verifier string `json:"verifier,omitempty"`
	// PrimaryExecuted is the new primary's GTID set or position, for a
	// rejoin to find what only the former primary holds.
	PrimaryExecuted string `json:"primaryExecuted,omitempty"`
}

var gtidText = regexp.MustCompile(`^[0-9A-Za-z:,\-_ \n]*$`)

var clusterSlot = regexp.MustCompile(`^argus_replica_[a-z][a-z0-9_]{0,39}$`)

// ValidClusterSlot says whether s is a replica slot Argus makes.
func ValidClusterSlot(s string) bool { return clusterSlot.MatchString(s) }

// Validate says what is wrong with g, for Postgres, or nil. now bounds a lease.
func (g *GrantCluster) Validate(now time.Time) error { return g.validate(EnginePostgres, now) }

// validate is Validate for an engine: MySQL and SQL Server keep no
// replication slots, so a follow names none.
func (g *GrantCluster) validate(engine string, now time.Time) error {
	slotless := engine == EngineMySQL || engine == EngineMSSQL
	if g == nil {
		return errors.New("the grant does not say which cluster step")
	}
	switch g.Op {
	case ClusterProbe, ClusterRelease:
	case ClusterLease:
		if g.Term == 0 {
			return errors.New("a lease names its term")
		}
		if g.LeaseUntil.After(now.Add(ClusterLeaseMax)) {
			return fmt.Errorf("a lease runs at most %s ahead", ClusterLeaseMax)
		}
	case ClusterFence, ClusterPromote, ClusterStart:
		if g.Term == 0 {
			return fmt.Errorf("a %s names its term", g.Op)
		}
	case ClusterAccount:
		if engine != EngineMySQL || !ValidMyClusterAccount(g.Account) {
			return fmt.Errorf("not a replication account Argus makes: %q", g.Account)
		}
	case ClusterGrant:
		if engine != EngineMySQL || !ValidMyClusterAccount(g.Account) || !ValidMyVerifier(g.Verifier) {
			return errors.New("a grant names an account Argus makes and its verifier")
		}
	case ClusterRejoin:
		switch engine {
		case EngineMySQL:
			if !ValidMyClusterAccount(g.Account) || len(g.PrimaryExecuted) > 1<<16 || !gtidText.MatchString(g.PrimaryExecuted) {
				return errors.New("a rejoin names its account and the new primary's transactions")
			}
		case EngineMSSQL:
			if _, err := ParseMSLSN(g.PrimaryExecuted); err != nil {
				return errors.New("a rejoin names where the new primary's log began")
			}
		default:
			return fmt.Errorf("a %s server rejoins through the replica steps", engine)
		}
		fallthrough
	case ClusterFollow:
		if _, err := netip.ParseAddr(g.PrimaryHost); err != nil && !hostName.MatchString(g.PrimaryHost) {
			return fmt.Errorf("not a host to follow: %q", g.PrimaryHost)
		}
		if g.PrimaryPort <= 0 || g.PrimaryPort > 65535 {
			return errors.New("the grant does not say the new primary's port")
		}
		if !(slotless && g.Slot == "") && !ValidClusterSlot(g.Slot) {
			return fmt.Errorf("not a replica slot Argus made: %q", g.Slot)
		}
	case ClusterSlot:
		if !ValidClusterSlot(g.Slot) {
			return fmt.Errorf("not a replica slot Argus made: %q", g.Slot)
		}
	default:
		return fmt.Errorf("unknown cluster step %q", g.Op)
	}
	return nil
}

// PGClusterProbe is what a probe reads, and what every other step answers
// with once it has run.
type PGClusterProbe struct {
	// Running is whether Postgres answered; Error why not.
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
	// InRecovery is a replica (or a primary not yet promoted).
	InRecovery bool `json:"inRecovery"`
	VersionNum int  `json:"versionNum,omitempty"`
	Timeline   int  `json:"timeline,omitempty"`
	// LSN is how far this server's WAL has got: written, on a primary;
	// received or replayed, whichever is further, on a replica.
	LSN        uint64 `json:"lsn"`
	ReplayLSN  uint64 `json:"replayLsn,omitempty"`
	ReceiveLSN uint64 `json:"receiveLsn,omitempty"`
	// Receiving is a replica whose WAL receiver streams; SenderHost and
	// SenderPort are where from.
	Receiving  bool   `json:"receiving"`
	SenderHost string `json:"senderHost,omitempty"`
	SenderPort int    `json:"senderPort,omitempty"`
	// Streaming is how many replicas stream from this server.
	Streaming int `json:"streaming"`
	// Slots are the replica slots on this server.
	Slots   []string `json:"slots,omitempty"`
	DataDir string   `json:"dataDir,omitempty"`
	Unit    string   `json:"unit,omitempty"`
	// The agent's own view: its lease, and whether it fenced this server.
	LeaseTerm   uint64    `json:"leaseTerm,omitempty"`
	LeaseUntil  time.Time `json:"leaseUntil,omitzero"`
	Fenced      bool      `json:"fenced,omitempty"`
	FencedTerm  uint64    `json:"fencedTerm,omitempty"`
	FencedAt    time.Time `json:"fencedAt,omitzero"`
	FenceReason string    `json:"fenceReason,omitempty"`
	// Done says what a step did, in words.
	Done string `json:"done,omitempty"`

	// MySQL, MariaDB and SQL Server (see mycluster.go and mscluster.go in
	// the agent). Engine is "mysql", "mariadb" or "mssql"; empty is
	// Postgres. LSN, ReplayLSN and ReceiveLSN are then how many
	// transactions the server holds (a GTID count) or, on SQL Server, its
	// availability group's hardened log position.
	Engine string `json:"engine,omitempty"`
	// GTID says the server keeps global transaction ids and, on a replica,
	// replicates by them: what lets a replica follow a new primary.
	GTID bool `json:"gtid,omitempty"`
	// ReadOnly says the server refuses ordinary writes.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Executed is the server's own GTID set or position, for a rejoin to
	// find transactions the new primary lacks.
	Executed string `json:"executed,omitempty"`
	// Verifier is what account answers: the password's verifier, never the
	// password, which stays on the member's server.
	Verifier string `json:"verifier,omitempty"`
	// Group and ClusterType are the SQL Server availability group the
	// database is in, and who fails it over: NONE is Argus, WSFC and
	// EXTERNAL a cluster manager of their own.
	Group       string `json:"group,omitempty"`
	ClusterType string `json:"clusterType,omitempty"`
}

// ParseLSN reads a WAL position as Postgres prints it: 16/B374D848.
func ParseLSN(s string) (uint64, error) {
	hi, lo, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok {
		return 0, fmt.Errorf("not a WAL position: %q", s)
	}
	h, err := strconv.ParseUint(hi, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("not a WAL position: %q", s)
	}
	l, err := strconv.ParseUint(lo, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("not a WAL position: %q", s)
	}
	return h<<32 | l, nil
}

// FormatLSN prints a WAL position as Postgres does.
func FormatLSN(n uint64) string { return fmt.Sprintf("%X/%X", n>>32, uint32(n)) }
