// Package control implements the Argus control plane: the system of record for
// assets, sessions, agents and the audit log.
//
// The gateway and the agent are deliberately able to run without it — a
// control-plane outage must never stop a session being recorded, only stop it
// being reported promptly. Both spool locally and reconcile later.
package control

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gsoultan/argus/internal/control/rgen/session"
	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/storm/v2"
	"github.com/gsoultan/storm/v2/runtime/caduceusdrv"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// GenesisHash roots the audit chain. Fixed so a verifier needs nothing but the
// log itself.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// Store is the control plane's persistence layer.
//
// One Store serves every organization. pool is the connection the install
// has always had: the default organization's tables and the organization
// registry. Every other organization gets a pool of its own, opened on first
// use; see tenant.go.
type Store struct {
	pool *caduceus.Pool

	// def is the default organization's connection and audit queue.
	def *tenantDB
	// tenants holds every other organization's, by id.
	tmu     sync.Mutex
	tenants map[string]*tenantDB
	// dead answers a query that named no organization; see tdb.
	dead *tenantDB

	// Strict refuses a query whose context names no organization, instead
	// of running it against the default one. On in production, off for
	// the tests written before organizations existed.
	Strict bool

	// mfaKey opens and seals authenticator secrets, and mfaSealing says
	// whether new ones are sealed yet; see mfa_seal.go. mfaKey is set once,
	// before serving; nil keeps them unsealed.
	mfaKey     []byte
	mfaSealing atomic.Bool

	// changed, when set, is told the organization whenever a session is
	// reported or an audit entry written, so Home's live dashboard can
	// rebuild without waiting for its tick. Set once, before serving.
	changed func(tenantID string)

	// defName caches the default organization's display name, which every
	// request in it is labelled with; see DefaultTenant.
	defName struct {
		mu   sync.Mutex
		name string
		at   time.Time
	}
}

// notifyChanged tells changed, if anyone listens.
func (s *Store) notifyChanged(ctx context.Context) {
	if s != nil && s.changed != nil {
		s.changed(tenantIDOf(ctx))
	}
}

// Open connects and applies migrations.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := caduceus.ParsePoolConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	// Every column in the format pgx used to ask for it in, binary for the
	// built-in types: what storm's generated scanners decode, and what the
	// hand-written scans here were written against.
	cfg.Options = caduceusdrv.Options()
	noJIT(cfg)
	pool, err := caduceus.NewPoolConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("ping: %w", err)
	}
	s := newStore(pool)
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// OpenWithoutMigrating connects and changes nothing: for commands that must
// read a database before it is upgraded (`argus-control services plan`).
func OpenWithoutMigrating(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := caduceus.ParsePoolConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	cfg.Options = caduceusdrv.Options()
	noJIT(cfg)
	pool, err := caduceus.NewPoolConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return newStore(pool), nil
}

// noJIT turns Postgres's JIT compiler off for this pool's connections, unless
// the database URL sets jit itself.
//
// JIT compiles a query to machine code when the planner thinks it expensive,
// and the queries that join every server to its agent are estimated far above
// the threshold while running in tens of milliseconds. Measured with 7,000
// servers: GET /api/v1/assets 107 ms with JIT, 78 ms without; the home page
// 50 ms against 37; resources-low 43 against 25. The compiling is the
// difference, paid on every request, and nothing here runs long enough to win
// it back.
//
// A SET after connecting rather than a startup parameter, because a
// connection pooler such as PgBouncer refuses a startup parameter it does not
// know, and that would be an outage where this is only a cost. A server that
// does not know jit refuses the SET, and the connection is used as it is.
func noJIT(cfg *caduceus.PoolConfig) {
	if _, set := cfg.ConnConfig.RuntimeParams["jit"]; set {
		return
	}
	cfg.AfterConnect = func(ctx context.Context, c *caduceus.Conn) error {
		_, _ = c.Exec(ctx, "SET jit = off")
		return nil
	}
}

func newStore(pool *caduceus.Pool) *Store {
	return &Store{pool: pool, def: &tenantDB{id: DefaultTenantID, pool: pool},
		tenants: map[string]*tenantDB{}}
}

// Close releases every pool.
func (s *Store) Close() {
	s.closeTenants()
	s.pool.Close()
}

// migrationsTableDDL is the ledger of applied migrations, kept in each
// organization's schema.
const migrationsTableDDL = `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			name       TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`

func ensureMigrationsTable(ctx context.Context, pool *caduceus.Pool) error {
	if _, err := pool.Exec(ctx, migrationsTableDDL); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}
	return nil
}

// migrate applies every embedded migration in filename order, to the default
// organization and then to every other one.
//
// Each runs inside a transaction and is recorded, so a partially applied
// migration can never leave the schema in a state the next start would compound.
func (s *Store) migrate(ctx context.Context) error {
	if err := ensureMigrationsTable(ctx, s.pool); err != nil {
		return err
	}
	names, err := migrationNames()
	if err != nil {
		return err
	}
	if err := s.applyMigrations(ctx, names); err != nil {
		return err
	}
	if err := s.migratePlatform(ctx); err != nil {
		return err
	}
	if err := s.migrateTenants(ctx); err != nil {
		return err
	}
	if err := s.backfillMemberships(ctx); err != nil {
		return err
	}
	if err := s.ensureGlobal(ctx); err != nil {
		return err
	}
	// After Global exists, so the upgrade knows which organization holds no
	// services.
	return s.backfillServices(ctx)
}

// migrationNames lists every embedded migration in the order it must run.
//
// Ordering is by full filename, not by the numeric prefix, which is why two
// files may share a prefix without ambiguity -- 003_recording_path sorts before
// 003_shared_state and both are tracked separately. The prefix is a label for
// humans; the filename is the identity.
func migrationNames() ([]string, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// applyMigrations runs the named migrations that have not already been applied.
//
// Split out from migrate so the upgrade path can be tested the way it is
// actually taken: some migrations applied, real data written, then the rest.
// Running the whole set against an empty database -- which is all CI did --
// exercises the one case no customer is ever in.
func (s *Store) applyMigrations(ctx context.Context, names []string) error {
	return applyMigrationsOn(ctx, s.pool, names)
}

// applyMigrationsOn is applyMigrations against one organization's pool.
func applyMigrationsOn(ctx context.Context, pool *caduceus.Pool, names []string) error {
	for _, name := range names {
		var applied bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&applied)
		if err != nil {
			return err
		}
		if applied {
			continue
		}

		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

/* ── Sessions ────────────────────────────────────────────────────────────── */

// Session mirrors the console's Session type.
type Session struct {
	ID             string     `json:"id"`
	UserEmail      string     `json:"userEmail"`
	AssetID        *string    `json:"assetId"`
	AssetHostname  string     `json:"assetHostname"`
	Principal      string     `json:"principal"`
	Protocol       string     `json:"protocol"`
	Origin         string     `json:"origin"`
	OriginReason   *string    `json:"originReason,omitempty"`
	State          string     `json:"state"`
	StartedAt      time.Time  `json:"startedAt"`
	EndedAt        *time.Time `json:"endedAt"`
	ClientIP       string     `json:"clientIp"`
	Fidelity       string     `json:"fidelity"`
	RecordingBytes int64      `json:"recordingBytes"`
	CommandCount   *int       `json:"commandCount"`
	ExitCode       *int       `json:"exitCode,omitempty"`
	ChainHead      *string    `json:"chainHead"`
	RiskFlags      []string   `json:"riskFlags"`
	ReportedBy     string     `json:"reportedBy,omitempty"`

	// TerminatedBy and TerminationReason record an ended session that someone
	// or something stopped, rather than one that finished. The gateway sent
	// both long before there was anywhere to keep them, and decode() rejects
	// unknown fields, so every terminated session's report was refused whole.
	TerminatedBy      *string `json:"terminatedBy,omitempty"`
	TerminationReason *string `json:"terminationReason,omitempty"`
	// RecordingKey is the object-storage key. Empty means the artefact never
	// left the host that produced it.
	RecordingKey *string `json:"recordingKey,omitempty"`
	// RecordingPath is what a reporter sends; it becomes RecordingKey.
	RecordingPath string `json:"recordingPath,omitempty"`
	// Kind is "terminal", "desktop", "files" or "database": what the
	// recording is, and so what the session page shows.
	Kind string `json:"kind,omitempty"`
	// DatabaseID is set on a database session.
	DatabaseID *string `json:"databaseId,omitempty"`

	// RecordingRemovedAt, RecordingRemovedBy and RecordingRemovedReason say
	// that an admin removed this session's stored recording to free space.
	// The session itself stays. Read-only: no report sets them, only
	// DELETE /api/v1/sessions/{id}/recording.
	RecordingRemovedAt     *time.Time `json:"recordingRemovedAt,omitempty"`
	RecordingRemovedBy     *string    `json:"recordingRemovedBy,omitempty"`
	RecordingRemovedReason *string    `json:"recordingRemovedReason,omitempty"`

	// LastReportedAt is when a reporter last said this session existed, and
	// Silent is whether that was long enough ago to stop believing it.
	//
	// Read-only: a reporter cannot set either. The upsert stamps the timestamp
	// from the database clock on every report, and Silent is derived here.
	LastReportedAt time.Time `json:"lastReportedAt"`
	Silent         bool      `json:"silent"`

	// EndInferred marks an end the control plane deduced rather than observed.
	// See CloseAbandonedSessions. Read-only: a reporter cannot set it.
	EndInferred bool `json:"endInferred"`
}

// SessionAbandonedAfter is how long an active session may go unreported before
// the control plane closes it on the gateway's behalf.
//
// A day, against SessionSilenceThreshold's three minutes. The gap is the point:
// three minutes of silence means "we do not know", and the console says so. A
// full day means the gateway is not coming back, and leaving the row `active`
// forever -- fifteen in dev, the oldest for nineteen days -- makes the unknown
// count grow without bound and never resolves anything.
//
// Long enough that no ordinary interruption reaches it. A gateway restart, a
// network partition, an operator's lunch: all of them re-report within a minute
// of coming back, and a re-report clears the silence outright.
const SessionAbandonedAfter = 24 * time.Hour

// CloseAbandonedSessions ends sessions whose gateway never came back.
//
// The end time written is each session's `last_reported_at`, never `now()`.
// That is the last moment the session was observed alive; it ended at some
// unknown point at or after it. Writing the observation rather than the guess is
// the difference between a log saying "alive at least until here" and one that
// invents a minute nobody watched.
//
// `end_inferred` keeps the two apart, and every surface that shows an end has to
// be able to say which kind it is. A closed session with an end time otherwise
// reads as a clean logout.
//
// Returns the sessions it closed so the caller can record each one. A privileged
// session ending is an audit event whether a person or a sweeper decided it.
func (s *Store) CloseAbandonedSessions(ctx context.Context, after time.Duration) ([]Session, error) {
	rows, err := s.db(ctx).Query(ctx, `
		UPDATE sessions
		   SET state        = 'closed',
		       ended_at     = last_reported_at,
		       end_inferred = true
		 WHERE state = 'active'
		   AND last_reported_at < now() - $1::interval
		RETURNING id::text, user_email, asset_hostname, principal, started_at,
		          last_reported_at`,
		fmt.Sprintf("%d seconds", int(after.Seconds())))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Session{}
	for rows.Next() {
		var v Session
		if err := rows.Scan(&v.ID, &v.UserEmail, &v.AssetHostname, &v.Principal,
			&v.StartedAt, &v.LastReportedAt); err != nil {
			return nil, err
		}
		v.State = "closed"
		v.EndInferred = true
		end := v.LastReportedAt
		v.EndedAt = &end
		out = append(out, v)
	}
	return out, rows.Err()
}

// SessionSilenceThreshold is how long an active session may go unreported
// before this stops presenting it as running.
//
// Three times the gateway's LivenessInterval. One missed report is a slow
// network; three is a gateway that is not coming back. Fifteen sessions in the
// dev control plane were `active` for up to nineteen days because a gateway
// killed rather than drained never reports the end, and nothing could reap
// them: a gateway carries no identity to attribute orphans to, and with no
// maximum session duration, age alone cannot separate a dead session from a
// long-running one. So nothing is reaped -- the reader is simply told when the
// session was last heard from, the way `stale` already works for agents.
const SessionSilenceThreshold = 3 * time.Minute

// silent reports whether a session has stopped being spoken for.
//
// Only an active session can be silent; one that reported an end is finished,
// however long ago that was.
//
// The timestamp comes from the database clock and this comparison uses the
// control plane's, but the threshold is minutes and the two are ordinary
// NTP-synced infrastructure, so the skew is not a quantity this can resolve.
func silent(state string, lastReportedAt time.Time) bool {
	return state == "active" &&
		!lastReportedAt.IsZero() &&
		time.Since(lastReportedAt) > SessionSilenceThreshold
}

// UpsertSession records or updates a session.
//
// Upsert rather than insert because the same session can legitimately be
// reported twice: the gateway reports it when it opens, and the host agent
// reports it independently. Reconciling on the session id keeps one row.
func (s *Store) UpsertSession(ctx context.Context, in Session) error {
	_, err := s.RecordSession(ctx, in)
	return err
}

// RecordSession is UpsertSession, and also says whether this report created
// the row.
//
// The gateway and the host agent each report the same session, and both keep
// reporting it while it runs. Only the first report is news; anything that
// reacts to a session starting -- an alert to an administrator -- must react
// once, not once per report.
func (s *Store) RecordSession(ctx context.Context, in Session) (created bool, err error) {
	// Resolve the asset by hostname so a reporter never needs to know its id.
	// An agent reports under the name it was enrolled with, which is the
	// server's agent_hostname once the server is renamed in Argus; without
	// it, every session after a rename landed on no server at all. A live
	// server wins over a removed one that once had the same name.
	var assetID *string
	var id string
	err = s.db(ctx).QueryRow(ctx, `
		SELECT id::text FROM assets
		 WHERE hostname = $1 OR agent_hostname = $1
		 ORDER BY archived_at IS NULL DESC, hostname = $1 DESC
		 LIMIT 1`, in.AssetHostname).Scan(&id)
	if err == nil {
		assetID = &id
	} else if err != caduceus.ErrNoRows {
		return false, fmt.Errorf("resolve asset: %w", err)
	}

	if in.RiskFlags == nil {
		in.RiskFlags = []string{}
	}

	// A terminal state with no end time is a row that contradicts itself, and
	// the console reads the null as "still running" -- 26 sessions in dev said
	// "terminated" and "never ended" at once, and the Overview showed them
	// running for hundreds of hours. It also exempted them from
	// fidelityUnsupported, which skips a session with no EndedAt because one
	// still in flight has legitimately observed nothing yet.
	//
	// The gateway no longer sends one (see Session.report), but this side owns
	// the invariant: an older gateway reporting into a newer control plane is
	// exactly when it would be broken, and recording when we learned the
	// session was over beats recording that it never was. Applied here rather
	// than in the ON CONFLICT clause so it covers the first report too, which
	// is an INSERT and would otherwise store the null.
	if in.State != "" && in.State != "active" && in.EndedAt == nil {
		now := time.Now().UTC()
		in.EndedAt = &now
	}

	err = s.db(ctx).QueryRow(ctx, `
		INSERT INTO sessions (
			id, user_email, asset_id, asset_hostname, principal, protocol,
			origin, origin_reason, state, started_at, ended_at, client_ip,
			fidelity, recording_bytes, command_count, exit_code, chain_head,
			risk_flags, reported_by, recording_key, terminated_by,
			termination_reason, kind, database_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,
		          COALESCE(NULLIF($23, ''), 'terminal'), $24::uuid)
		ON CONFLICT (id) DO UPDATE SET
			-- An ended session does not start again. The agent says a tunnel
			-- session is active every minute and that it ended once, through a
			-- spool that may deliver them out of order; the end must win.
			state           = CASE WHEN EXCLUDED.state = 'active' AND sessions.state <> 'active'
			                       THEN sessions.state ELSE EXCLUDED.state END,
			ended_at        = COALESCE(EXCLUDED.ended_at, sessions.ended_at),
			recording_bytes = GREATEST(EXCLUDED.recording_bytes, sessions.recording_bytes),
			command_count   = COALESCE(EXCLUDED.command_count, sessions.command_count),
			exit_code       = COALESCE(EXCLUDED.exit_code, sessions.exit_code),
			chain_head      = COALESCE(EXCLUDED.chain_head, sessions.chain_head),
			risk_flags      = CASE WHEN EXCLUDED.state = 'active' AND sessions.state <> 'active'
			                       THEN sessions.risk_flags ELSE EXCLUDED.risk_flags END,
			-- A recording an admin removed stays removed: a late or repeated
			-- report naming its old key must not point the session back at it.
			recording_key   = CASE WHEN sessions.recording_removed_at IS NOT NULL THEN NULL
			                       ELSE COALESCE(EXCLUDED.recording_key, sessions.recording_key) END,
			-- COALESCE, not EXCLUDED: a later report that omits the reason must
			-- not erase why a session was stopped.
			terminated_by      = COALESCE(EXCLUDED.terminated_by, sessions.terminated_by),
			termination_reason = COALESCE(EXCLUDED.termination_reason, sessions.termination_reason),
			database_id        = COALESCE(EXCLUDED.database_id, sessions.database_id),
			-- Every report is a sign of life, whatever else it carries. A
			-- session nothing has said anything about for hours is not running
			-- and has not ended; it is unknown, and this is what lets the
			-- console say so instead of showing it live for nineteen days.
			last_reported_at   = now()
		-- xmax is zero only on a row this statement inserted; an ON CONFLICT
		-- update sets it. One round trip, and no race between "does it exist"
		-- and "insert it" when the gateway and the agent report at once.
		RETURNING (xmax = 0)`,
		in.ID, in.UserEmail, assetID, in.AssetHostname, in.Principal, in.Protocol,
		in.Origin, in.OriginReason, in.State, in.StartedAt, in.EndedAt, in.ClientIP,
		in.Fidelity, in.RecordingBytes, in.CommandCount, in.ExitCode, in.ChainHead,
		in.RiskFlags, in.ReportedBy, nullIfEmpty(in.RecordingPath),
		in.TerminatedBy, in.TerminationReason, in.Kind, in.DatabaseID).Scan(&created)
	if err != nil {
		return false, fmt.Errorf("upsert session: %w", err)
	}
	// A session starting or ending changes Live now; a report that it is
	// still running does not.
	if created || in.State != "active" {
		s.notifyChanged(ctx)
	}
	return created, nil
}

// SessionFilter narrows a session query.
type SessionFilter struct {
	State  string
	Origin string
	Limit  int
	// UserEmail restricts the list to one person's sessions.
	//
	// Set for any role that does not see the whole fleet. An operator who could
	// list every session could read who else is on which host and when, which
	// is the same reconnaissance the asset list is filtered to prevent — and it
	// would leave the Overview counting sessions the page below could explain
	// and the operator could not.
	UserEmail string
}

// Sessions lists sessions, newest first.
func (s *Store) Sessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}

	// WhereIf is the same optional filter the hand-written query expressed as
	// `($1 = '' OR state = $1)`, with one difference that matters: storm
	// compiles a separate statement per combination of filters instead of one
	// statement that has to serve all four. PostgreSQL usually hides the
	// difference by replanning a prepared statement against the actual values,
	// and when it stops doing that — the generic plan a long-lived pool can
	// land on — the two are not close. Measured on this table, 1,865 rows,
	// filtering for the one active session:
	//
	//   custom plan     both forms   0.020 ms   (Index Cond: state = 'active')
	//   generic plan    hand-written 6.457 ms   (($1='' OR state=$1) AND ...)
	//   generic plan    this         0.801 ms   (state = $1)
	//
	// Both scan the same rows under a generic plan; the eightfold difference
	// is the per-row cost of a four-term boolean over a single equality.
	rows, err := session.New().
		WhereIf(f.State != "", session.State.Eq(f.State)).
		WhereIf(f.Origin != "", session.Origin.Eq(f.Origin)).
		WhereIf(f.UserEmail != "", session.UserEmail.Eq(f.UserEmail)).
		Order(session.StartedAt.Desc()).
		Limit(int64(limit)).
		All(ctx, stormExec{s.db(ctx)}, nil)
	if err != nil {
		return nil, err
	}

	out := make([]Session, 0, len(rows))
	for i := range rows {
		out = append(out, sessionFromRow(&rows[i]))
	}
	return out, nil
}

// sessionFromRow projects the generated row onto the wire type the console
// consumes.
//
// The conversion is the honest cost of a projection: the API says `id` is a
// string and `commandCount` is a *int, the database says uuid and int4, and
// somebody has to say so. Doing it here means the generated code stays a
// faithful description of the schema and the JSON contract stays a decision
// about the API, rather than the two being welded together in a Scan call
// whose argument order nothing checks.
func sessionFromRow(r *session.Row) Session {
	v := Session{
		ID:             storm.UUID(r.ID).String(),
		UserEmail:      r.UserEmail,
		AssetHostname:  r.AssetHostname,
		Principal:      r.Principal,
		Protocol:       r.Protocol,
		Origin:         r.Origin,
		State:          r.State,
		StartedAt:      r.StartedAt,
		ClientIP:       r.ClientIP,
		Fidelity:       r.Fidelity,
		RecordingBytes: r.RecordingBytes,
		RiskFlags:      r.RiskFlags,
		ReportedBy:     r.ReportedBy,
	}
	if r.AssetID.Valid {
		id := storm.UUID(r.AssetID.V).String()
		v.AssetID = &id
	}
	if r.OriginReason.Valid {
		v.OriginReason = &r.OriginReason.V
	}
	if r.EndedAt.Valid {
		v.EndedAt = &r.EndedAt.V
	}
	if r.CommandCount.Valid {
		n := int(r.CommandCount.V)
		v.CommandCount = &n
	}
	if r.ExitCode.Valid {
		n := int(r.ExitCode.V)
		v.ExitCode = &n
	}
	if r.ChainHead.Valid {
		v.ChainHead = &r.ChainHead.V
	}
	if r.RecordingKey.Valid {
		v.RecordingKey = &r.RecordingKey.V
	}
	// Who ended the session and why. Added to the schema while this branch was
	// open, so the storm query dropped them from the list while Session() went
	// on returning them -- the list would have said a session was terminated
	// and refused to say by whom.
	if r.TerminatedBy.Valid {
		v.TerminatedBy = &r.TerminatedBy.V
	}
	if r.TerminationReason.Valid {
		v.TerminationReason = &r.TerminationReason.V
	}
	// A removed recording, so the list says so rather than calling it
	// "not on the control plane yet", which would send someone waiting for
	// an upload that is never coming.
	if r.RecordingRemovedAt.Valid {
		v.RecordingRemovedAt = &r.RecordingRemovedAt.V
	}
	if r.RecordingRemovedBy.Valid {
		v.RecordingRemovedBy = &r.RecordingRemovedBy.V
	}
	if r.RecordingRemovedReason.Valid {
		v.RecordingRemovedReason = &r.RecordingRemovedReason.V
	}
	v.LastReportedAt = r.LastReportedAt
	v.Silent = silent(v.State, v.LastReportedAt)
	v.EndInferred = r.EndInferred
	return v
}

// Session fetches one by id.
func (s *Store) Session(ctx context.Context, id string) (*Session, error) {
	var v Session
	err := s.db(ctx).QueryRow(ctx, `
		SELECT id::text, user_email, asset_id::text, asset_hostname, principal,
		       protocol, origin, origin_reason, state, started_at, ended_at,
		       client_ip, fidelity, recording_bytes, command_count, exit_code,
		       chain_head, risk_flags, reported_by, recording_key,
		       terminated_by, termination_reason, last_reported_at, end_inferred,
		       kind, database_id::text,
		       recording_removed_at, recording_removed_by, recording_removed_reason
		FROM sessions WHERE id = $1`, id).Scan(
		&v.ID, &v.UserEmail, &v.AssetID, &v.AssetHostname, &v.Principal,
		&v.Protocol, &v.Origin, &v.OriginReason, &v.State, &v.StartedAt,
		&v.EndedAt, &v.ClientIP, &v.Fidelity, &v.RecordingBytes,
		&v.CommandCount, &v.ExitCode, &v.ChainHead, &v.RiskFlags, &v.ReportedBy,
		&v.RecordingKey, &v.TerminatedBy, &v.TerminationReason, &v.LastReportedAt,
		&v.EndInferred, &v.Kind, &v.DatabaseID,
		&v.RecordingRemovedAt, &v.RecordingRemovedBy, &v.RecordingRemovedReason)
	if err == caduceus.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.Silent = silent(v.State, v.LastReportedAt)
	return &v, nil
}

/* ── Assets ──────────────────────────────────────────────────────────────── */

// Asset mirrors the console's Asset type.
type Asset struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	// Alias is the name an administrator gave it for people to read, shown
	// in place of the hostname; empty shows the hostname. A label only:
	// sessions, grants and the audit chain go by the hostname.
	Alias   string `json:"alias"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	// Protocol is "ssh" or "rdp". The column has existed since 005; the console
	// read surface never returned it, so every host arrived at the browser
	// looking like SSH — including the Windows ones, on the page whose only job
	// is to open the right kind of session.
	Protocol  string   `json:"protocol"`
	OS        string   `json:"os"`
	Tags      []string `json:"tags"`
	GroupName string   `json:"groupName"`
	// Source is "console" or "gateway": who owns this row. A gateway publishing
	// its file inventory must not overwrite what an administrator typed here.
	Source string `json:"source"`
	// CredentialRef names the credential inside the gateway's vault directory.
	// A name, never a path — see 015_asset_assignments.sql.
	CredentialRef string `json:"credentialRef"`
	// Domain is the Windows domain for an RDP asset. Empty means the account is
	// local to the host.
	Domain string `json:"domain"`
	// DesktopMode is how the console opens a Windows server's desktop: "rdp"
	// through its own Remote Desktop, "screen" by sharing the console.
	DesktopMode string `json:"desktopMode"`
	// Kind is "server", "workstation" for a laptop or PC someone sits at, or
	// "android" for a phone or tablet reached through
	// the Argus app on it. ControlMode is how a session on a device is
	// agreed to ("attended" asks whoever holds it, "unattended" asks
	// nobody), and ControlNeedsApproval whether the "control" principal
	// needs an approved access request first. See 051_android_devices.sql.
	Kind                 string `json:"kind"`
	ControlMode          string `json:"controlMode"`
	ControlNeedsApproval bool   `json:"controlNeedsApproval"`
	// ConnectAsk is nil to follow the type's rule in Settings › Asset types,
	// or this asset's own: never, ask or tell. See connect_rules.go.
	ConnectAsk           *string    `json:"connectAsk"`
	CredentialMode       string     `json:"credentialMode"`
	CredentialRotatedAt  *time.Time `json:"credentialRotatedAt"`
	RotationIntervalDays *int       `json:"rotationIntervalDays"`
	HostKeyState         string     `json:"hostKeyState"`
	HostKeyFingerprint   *string    `json:"hostKeyFingerprint"`
	HostKeyPinnedAt      *time.Time `json:"hostKeyPinnedAt"`
	Health               string     `json:"health"`
	LastCheckedAt        time.Time  `json:"lastCheckedAt"`
	Principals           []string   `json:"principals"`
	AgentState           string     `json:"agentState"`
	AgentLastSeenAt      *time.Time `json:"agentLastSeenAt"`
	BypassPosture        string     `json:"bypassPosture"`
	UnmanagedKeyCount    int        `json:"unmanagedKeyCount"`
	// AgentConsoleOnly is whether the agent said, at its last heartbeat, that
	// it refuses logins that did not come through Argus. Nil is unconfirmed.
	AgentConsoleOnly *bool `json:"agentConsoleOnly"`
	// DirectSSH is this server's own choice for direct SSH logins; nil
	// follows the deployment's. AgentDirectSSH is what its agent said, at
	// its last heartbeat, it is applying; nil is unconfirmed.
	DirectSSH      *string `json:"directSsh"`
	AgentDirectSSH *string `json:"agentDirectSsh"`
	// DirectSSHAccounts is the login accounts this server names, each with
	// its own direct SSH mode; an account not named follows DirectSSH.
	DirectSSHAccounts map[string]string `json:"directSshAccounts"`
	// AgentPersonalAccounts is what the agent last said about the personal
	// accounts it keeps: ready, locked, taken by an account Argus did not
	// make, or failed. Nil from an agent older than them; left out for
	// anyone who does not see the whole fleet, since it names other people.
	AgentPersonalAccounts []PersonalAccountState `json:"agentPersonalAccounts,omitempty"`
	// AgentHostname is the name this server's agent goes by when it is not
	// the hostname: the short name a discovered server's agent reports, or
	// the name it had when an administrator renamed it. The agent's
	// credential, its grants and its tunnel all stay under that name, so a
	// rename keeps the same machine. Empty when the agent uses the hostname.
	AgentHostname string `json:"agentHostname,omitempty"`
	// ControlHost marks the server argus-control itself runs on, managed
	// through the helper the argus-control package ships (control_host.go)
	// rather than an agent someone installed. It updates with argus-control
	// and is not removed from the inventory; plain SSH to it is never gated.
	ControlHost bool `json:"controlHost"`
	// TunnelConnected is whether this host's agent holds a live tunnel, by
	// the database's clock, so the console can open sessions through it.
	TunnelConnected bool `json:"tunnelConnected"`
	// Addresses is what the server's agent last said its interfaces hold,
	// each with its interface and whether it is public. Only for those who
	// see the whole fleet, by the same rule as the System card; nil for
	// everyone else and for a server whose agent has reported none.
	Addresses []AssetAddress `json:"addresses,omitempty"`
}

// Assets lists the inventory an administrator sees: every live asset.
func (s *Store) Assets(ctx context.Context) ([]Asset, error) {
	rows, err := s.db(ctx).Query(ctx, assetSelect+`
		WHERE a.archived_at IS NULL ORDER BY a.hostname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Asset{}
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

/* ── Agents ──────────────────────────────────────────────────────────────── */

// Heartbeat records agent liveness and posture.
//
// It also updates the asset's coverage fields, because "is this host being
// watched" is a property of the host that the console needs to show, not
// something an operator should have to join two views to work out.
//
// appliedConsoleOnly is whether the agent says it is refusing direct logins,
// nil from an agent too old to say.
func (s *Store) Heartbeat(ctx context.Context, hostname, version string,
	activeSessions int, posture any, execTracing bool, execReason string,
	appliedConsoleOnly *bool, appliedDirectSSH *string, usage *HostUsage) error {

	var postureJSON []byte
	if posture != nil {
		b, err := json.Marshal(posture)
		if err != nil {
			return err
		}
		postureJSON = b
	}

	// Usage rides about one beat a minute; on the others it is nil and the
	// row keeps what it holds. Its time is the agent's sample time, never
	// later than now: a heartbeat replayed from the spool after an outage
	// must not present an hour-old sample as current.
	var usageJSON []byte
	var usageAt *time.Time
	u := usage.bounded()
	if u != nil {
		b, err := json.Marshal(u)
		if err != nil {
			return err
		}
		usageJSON = b
		at := u.At
		if at.IsZero() || at.After(time.Now()) {
			at = time.Now()
		}
		usageAt = &at
	}

	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rating, unmanaged := postureSummary(posture)

	// The asset first, so the agent's row is written once, with whether it
	// matched, rather than inserted and then updated again: each UPDATE is a
	// new row version and its WAL, 33 times a second for a thousand agents.
	//
	// Match on the inventory hostname, the explicit agent_hostname mapping, or
	// the short name, of a live server only. A server removed from Argus keeps
	// its row; matching it made an agent installed there again count as
	// matched, so it never waited to be added while Assets hid the row: a
	// running agent nobody could see. An agent rarely knows the fully qualified name the
	// inventory uses. Each of the three has an index (migration 036), so this
	// is three index probes and not a scan of the inventory per heartbeat.
	tag, err := tx.Exec(ctx, `
		UPDATE assets SET
			agent_state           = 'healthy',
			agent_last_seen_at    = now(),
			bypass_posture        = COALESCE(NULLIF($2,''), bypass_posture),
			unmanaged_key_count   = COALESCE($3, unmanaged_key_count),
			agent_console_only    = $4,
			agent_direct_ssh      = $5,
			updated_at            = now()
		WHERE archived_at IS NULL
		  AND (hostname = $1
		   OR agent_hostname = $1
		   OR split_part(hostname, '.', 1) = $1)`, hostname, rating, unmanaged, appliedConsoleOnly,
		appliedDirectSSH)
	if err != nil {
		return err
	}
	matched := tag.RowsAffected() > 0
	// The agent of a server just removed checks in until it has taken the
	// order to uninstall. It is leaving, not waiting to be added.
	leaving := false
	if !matched {
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM agent_credentials
			                WHERE lower(hostname) = lower($1) AND revoked_at IS NULL
			                  AND uninstall_requested_at IS NOT NULL)`, hostname).Scan(&leaving); err != nil {
			return err
		}
	}

	// Posture is a few KB of JSON that is the same on nearly every beat.
	// Keeping the stored value when it is equal keeps its TOAST pointer, so
	// the unchanged document is not written again.
	if _, err := tx.Exec(ctx, `
		INSERT INTO agents (hostname, version, last_seen_at, active_sessions, posture,
		                    exec_tracing, exec_reason, updated_at, matched_asset, usage, usage_at)
		VALUES ($1,$2,now(),$3,$4,$5,$6,now(),$7,$8::jsonb,$9)
		ON CONFLICT (hostname) DO UPDATE SET
			version         = EXCLUDED.version,
			last_seen_at    = now(),
			active_sessions = EXCLUDED.active_sessions,
			posture         = CASE
			                    WHEN EXCLUDED.posture IS NULL
			                      OR agents.posture = EXCLUDED.posture THEN agents.posture
			                    ELSE EXCLUDED.posture
			                  END,
			exec_tracing    = EXCLUDED.exec_tracing,
			exec_reason     = EXCLUDED.exec_reason,
			updated_at      = now(),
			matched_asset   = EXCLUDED.matched_asset,
			-- Added once, and then its server was removed: it waits to be
			-- added again rather than being enrolled to nothing, which no
			-- list shows. Ignored stays ignored; that was a decision.
			enrollment_state = CASE
			                     WHEN NOT EXCLUDED.matched_asset
			                      AND agents.enrollment_state = 'enrolled' THEN 'unreviewed'
			                     ELSE agents.enrollment_state
			                   END,
			usage           = CASE
			                    WHEN EXCLUDED.usage IS NULL
			                      OR (agents.usage_at IS NOT NULL AND EXCLUDED.usage_at <= agents.usage_at)
			                    THEN agents.usage ELSE EXCLUDED.usage
			                  END,
			usage_at        = CASE
			                    WHEN EXCLUDED.usage IS NULL
			                      OR (agents.usage_at IS NOT NULL AND EXCLUDED.usage_at <= agents.usage_at)
			                    THEN agents.usage_at ELSE EXCLUDED.usage_at
			                  END`,
		hostname, version, activeSessions, postureJSON, execTracing, execReason, matched || leaving,
		usageJSON, usageAt); err != nil {
		return err
	}
	// The same sample, folded into its five minutes of history (usage_history.go).
	if u != nil {
		if err := recordUsageHistory(ctx, tx, hostname, *usageAt, u); err != nil {
			return err
		}
		if err := recordPoolerHistory(ctx, tx, hostname, *usageAt, u.Poolers); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if !matched {
		// Not an error, but never silent: either the inventory is missing a
		// host, or the mapping is wrong and this host's coverage is not being
		// tracked at all.
		return ErrAgentUnmatched
	}
	return nil
}

// ErrAgentUnmatched means a heartbeat arrived from a host the inventory does not
// know. The heartbeat is still recorded; the asset's coverage is not updated.
var ErrAgentUnmatched = errors.New("agent hostname does not match any asset")

// MarkStaleAgents flags agents that have stopped reporting.
//
// This is the control that makes killing an agent detectable. Root on the host
// can stop the process; it cannot stop the absence being noticed here.
func (s *Store) MarkStaleAgents(ctx context.Context, after time.Duration) (int64, error) {
	tag, err := s.db(ctx).Exec(ctx, `
		UPDATE assets SET agent_state = 'stale'
		WHERE agent_state = 'healthy'
		  AND agent_last_seen_at < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(after.Seconds())))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func postureSummary(posture any) (rating string, unmanaged *int) {
	m, ok := posture.(map[string]any)
	if !ok {
		return "", nil
	}
	if v, ok := m["rating"].(string); ok {
		rating = v
	}
	if keys, ok := m["unmanaged_keys"].([]any); ok {
		n := len(keys)
		unmanaged = &n
	}
	return rating, unmanaged
}

/* ── Audit ───────────────────────────────────────────────────────────────── */

// AuditEvent is one link in the chain.
type AuditEvent struct {
	Seq        int64     `json:"seq"`
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Action     string    `json:"action"`
	Severity   string    `json:"severity"`
	ActorEmail string    `json:"actorEmail"`
	Target     string    `json:"target"`
	Detail     string    `json:"detail"`
	PrevHash   string    `json:"prevHash"`
	Hash       string    `json:"hash"`
}

// AppendAudit adds an event, chaining it to the current head.
//
// Serialised through a transaction that holds an advisory lock: two concurrent
// writers computing from the same head would produce two events claiming the
// same predecessor, and the chain would no longer verify.
//
// Appends that arrive while one is being written are committed together, in
// the order they arrived, in the next transaction: one lock, one read of the
// head and one commit for all of them. Each caller still returns only once its
// own event is committed, with its own seq and hash. Done one transaction
// each, a burst of 500 sessions opening waited on 500 commits in a row, and
// the median one was told it was ready 760 ms late (see capacity_test.go).
//
// One queue and one chain per organization: the batch is written on the
// organization's own connection, so two organizations' events never share a
// transaction, a head or a lock.
func (s *Store) AppendAudit(ctx context.Context, e AuditEvent) (AuditEvent, error) {
	out, err := s.appendAudit(ctx, e)
	if err == nil {
		s.notifyChanged(ctx)
	}
	return out, err
}

func (s *Store) appendAudit(ctx context.Context, e AuditEvent) (AuditEvent, error) {
	d := s.tdb(ctx)
	r := &auditAppend{in: e, done: make(chan struct{})}
	d.auditMu.Lock()
	d.auditQueue = append(d.auditQueue, r)
	if d.auditWriting {
		d.auditMu.Unlock()
		<-r.done
		return r.out, r.err
	}
	d.auditWriting = true
	d.auditMu.Unlock()

	// One caller giving up must not fail the others whose events it is
	// carrying, so the write has a deadline of its own instead.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteWait)
	defer cancel()
	for d.writeAuditQueue(wctx) {
		select {
		case <-r.done:
			// This caller's event is in. Whatever queued since is written
			// in the background rather than holding this request up.
			d.auditMu.Lock()
			if len(d.auditQueue) == 0 {
				d.auditWriting = false
				d.auditMu.Unlock()
			} else {
				d.auditMu.Unlock()
				go d.drainAudit()
			}
			return r.out, r.err
		default:
		}
	}
	return r.out, r.err
}

// auditWriteWait bounds one batch's transaction.
const auditWriteWait = 30 * time.Second

// maxAuditBatch bounds how many events one transaction carries.
const maxAuditBatch = 256

type auditAppend struct {
	in, out AuditEvent
	err     error
	done    chan struct{}
}

// drainAudit writes whatever is queued until nothing is.
func (d *tenantDB) drainAudit() {
	ctx, cancel := context.WithTimeout(context.Background(), auditWriteWait)
	defer cancel()
	for d.writeAuditQueue(ctx) {
	}
}

// writeAuditQueue writes the next batch and reports whether there was one.
// When the queue is empty it gives up the writer's role, under the same lock
// that an arriving append checks it with, so an event is never left queued
// with nobody writing.
func (d *tenantDB) writeAuditQueue(ctx context.Context) bool {
	d.auditMu.Lock()
	n := min(len(d.auditQueue), maxAuditBatch)
	if n == 0 {
		d.auditWriting = false
		d.auditMu.Unlock()
		return false
	}
	batch := d.auditQueue[:n:n]
	d.auditQueue = d.auditQueue[n:]
	d.auditMu.Unlock()

	if err := d.appendAuditBatch(ctx, batch); err != nil && len(batch) > 1 {
		// One bad event must not cost the rest theirs: write them one at
		// a time, so each caller gets its own outcome.
		for _, r := range batch {
			r.err = d.appendAuditBatch(ctx, []*auditAppend{r})
		}
	} else {
		for _, r := range batch {
			r.err = err
		}
	}
	for _, r := range batch {
		if r.err != nil {
			// A rolled-back event has no seq or hash; hand back what was asked.
			r.out = r.in
		}
		close(r.done)
	}
	return true
}

// appendAuditBatch chains batch onto the head in one transaction.
func (d *tenantDB) appendAuditBatch(ctx context.Context, batch []*auditAppend) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Advisory lock rather than a table lock: cheap, and scoped to audit
	// appends so it never blocks a session write.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus_audit:' || current_schema()))`); err != nil {
		return err
	}

	prev := GenesisHash
	err = tx.QueryRow(ctx, `SELECT hash FROM audit_events ORDER BY seq DESC LIMIT 1`).Scan(&prev)
	if err != nil && err != caduceus.ErrNoRows {
		return err
	}

	for _, r := range batch {
		e := r.in
		// Truncated to what the column can hold, before anything is hashed.
		//
		// TIMESTAMPTZ stores microseconds; Go's time.Time carries nanoseconds, and
		// chainHash formats with RFC3339Nano. So a hash computed over the in-memory
		// value could never be recomputed from the stored row -- verification read
		// back a timestamp Postgres had already rounded and declared the record
		// modified. It survived review because Go's clock on macOS is microsecond
		// granular, so the nanosecond digits were usually zero; on Linux they are
		// not, and the chain failed to verify for very nearly every event written.
		//
		// Truncating here rather than in chainHash keeps the rule in one place: the
		// value that is hashed is the value that is stored.
		if e.At.IsZero() {
			e.At = time.Now()
		}
		e.At = e.At.UTC().Truncate(time.Microsecond)
		if e.Severity == "" {
			e.Severity = "info"
		}
		e.PrevHash = prev
		e.Hash = chainHash(prev, e)

		err = tx.QueryRow(ctx, `
			INSERT INTO audit_events (at, action, severity, actor_email, target, detail, prev_hash, hash)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			RETURNING seq, id::text`,
			e.At, e.Action, e.Severity, e.ActorEmail, e.Target, e.Detail, e.PrevHash, e.Hash).
			Scan(&e.Seq, &e.ID)
		if err != nil {
			return err
		}
		r.out = e
		prev = e.Hash
	}
	return tx.Commit(ctx)
}

// chainHash must match the console's worker byte for byte, or a log that
// verifies on the server fails in the browser.
func chainHash(prev string, e AuditEvent) string {
	payload, _ := json.Marshal([]any{
		e.Action, e.ActorEmail, e.At.UTC().Format(time.RFC3339Nano),
		e.Detail, e.Severity, e.Target,
	})
	sum := sha256.New()
	sum.Write([]byte(prev))
	sum.Write(payload)
	return hex.EncodeToString(sum.Sum(nil))
}

// AuditEvents lists the log, newest first.
// CountAuditEvents is how many entries the log holds, which is not the same as
// how many AuditEvents returns.
//
// The console fetches the most recent 500, verifies them, and used to report
// "chain intact" and offer an "evidence pack" described as the whole chain --
// with 4,046 of the dev log's 4,546 entries absent and nothing saying so. A
// hash chain checked from an arbitrary starting point proves the fragment is
// internally consistent and nothing whatever about what came before it.
func (s *Store) CountAuditEvents(ctx context.Context) (int, error) {
	var n int
	err := s.db(ctx).QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&n)
	return n, err
}

// AuditEvents returns the newest entries first.
//
// `before` pages backwards: pass the lowest seq you already hold and the next
// call continues from there. Zero or less starts at the newest.
//
// Paging on seq rather than an offset because the log only ever grows at the
// head -- an OFFSET would shift under a reader while new events arrived, which
// on a hash chain means silently skipping a link.
func (s *Store) AuditEvents(ctx context.Context, limit, before int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	// A sentinel above every real seq, so one statement serves both cases.
	if before <= 0 {
		before = math.MaxInt32
	}
	rows, err := s.db(ctx).Query(ctx, `
		SELECT seq, id::text, at, action, severity, actor_email, target, detail, prev_hash, hash
		FROM audit_events WHERE seq < $2 ORDER BY seq DESC LIMIT $1`, limit, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AuditEvent{}
	for rows.Next() {
		var e AuditEvent
		if err := rows.Scan(&e.Seq, &e.ID, &e.At, &e.Action, &e.Severity,
			&e.ActorEmail, &e.Target, &e.Detail, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		// UTC, because chainHash hashes the UTC rendering and this value is
		// about to be marshalled to JSON for a console that recomputes the
		// same digest. The driver may return another time zone, so without
		// this the browser would be handed "…+07:00" and asked to reproduce a
		// hash taken over "…Z".
		e.At = e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

/* ── Stats ───────────────────────────────────────────────────────────────── */

// FleetStats mirrors the console's dashboard tiles.
type FleetStats struct {
	AssetsTotal       int `json:"assetsTotal"`
	AssetsUnreachable int `json:"assetsUnreachable"`
	HostKeysUnpinned  int `json:"hostKeysUnpinned"`
	// SessionsActive counts only sessions a reporter still speaks for, and
	// SessionsSilent the rest -- active on paper, unheard from for longer than
	// SessionSilenceThreshold. Counting both as live is what let the console
	// claim fifteen sessions were in progress, the oldest for nineteen days.
	SessionsActive           int `json:"sessionsActive"`
	SessionsSilent           int `json:"sessionsSilent"`
	SessionsToday            int `json:"sessionsToday"`
	RequestsPending          int `json:"requestsPending"`
	CredentialsOverdue       int `json:"credentialsOverdue"`
	StandingCredentialAssets int `json:"standingCredentialAssets"`
	SessionsDirectToday      int `json:"sessionsDirectToday"`
	AssetsUnmonitored        int `json:"assetsUnmonitored"`
	AgentsStale              int `json:"agentsStale"`
}

// StatsFor computes the same counters as Stats, about one person's hosts.
//
// The Overview described the fleet to everyone: an operator assigned two hosts
// was shown thirteen, with a headline about hosts they cannot reach and had no
// way to act on. Scoped, every figure on the page is still true and is now
// about them -- and it agrees with the asset list and the session list, which
// are filtered the same way.
//
// Sessions and requests are their own; assets are the ones assigned to them.
// Deliberately not "assets they have ever connected to": the question the page
// answers is what they can reach now.
func (s *Store) StatsFor(ctx context.Context, email string) (FleetStats, error) {
	var st FleetStats
	err := s.db(ctx).QueryRow(ctx, `
		WITH mine AS (
		  SELECT a.* FROM assets a
		   WHERE a.archived_at IS NULL
		     AND a.id IN (SELECT asset_id FROM (`+strings.ReplaceAll(heldAssignmentsSQL, "$1", "$2")+`) g)
		)
		SELECT
		  (SELECT count(*) FROM mine),
		  (SELECT count(*) FROM mine WHERE health = 'unreachable'),
		  (SELECT count(*) FROM mine WHERE host_key_state <> 'pinned'),
		  (SELECT count(*) FROM sessions
		     WHERE lower(user_email) = lower($2)
		       AND state = 'active' AND last_reported_at >  now() - $1::interval),
		  (SELECT count(*) FROM sessions
		     WHERE lower(user_email) = lower($2)
		       AND state = 'active' AND last_reported_at <= now() - $1::interval),
		  (SELECT count(*) FROM sessions
		     WHERE lower(user_email) = lower($2)
		       AND started_at > now() - interval '24 hours'),
		  (SELECT count(*) FROM access_requests
		     WHERE lower(requester_email) = lower($2) AND state = 'pending'),
		  (SELECT count(*) FROM mine
		     WHERE credential_rotated_at IS NOT NULL
		       AND rotation_interval_days IS NOT NULL
		       AND credential_rotated_at < now() - (rotation_interval_days || ' days')::interval),
		  (SELECT count(*) FROM mine WHERE credential_mode <> 'ca-certificate'),
		  (SELECT count(*) FROM sessions
		     WHERE lower(user_email) = lower($2)
		       AND origin = 'direct' AND started_at > now() - interval '24 hours'),
		  (SELECT count(*) FROM mine WHERE bypass_posture = 'open'),
		  (SELECT count(*) FROM mine WHERE agent_state = 'stale')`,
		fmt.Sprintf("%d seconds", int(SessionSilenceThreshold.Seconds())), email).
		Scan(&st.AssetsTotal, &st.AssetsUnreachable, &st.HostKeysUnpinned,
			&st.SessionsActive, &st.SessionsSilent, &st.SessionsToday, &st.RequestsPending,
			&st.CredentialsOverdue, &st.StandingCredentialAssets,
			&st.SessionsDirectToday, &st.AssetsUnmonitored, &st.AgentsStale)
	return st, err
}

// Stats computes the dashboard counters in one round trip.
func (s *Store) Stats(ctx context.Context) (FleetStats, error) {
	var st FleetStats
	err := s.db(ctx).QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM assets WHERE archived_at IS NULL),
		  (SELECT count(*) FROM assets WHERE archived_at IS NULL AND health = 'unreachable'),
		  (SELECT count(*) FROM assets WHERE archived_at IS NULL AND host_key_state <> 'pinned'),
		  (SELECT count(*) FROM sessions
		     WHERE state = 'active' AND last_reported_at >  now() - $1::interval),
		  (SELECT count(*) FROM sessions
		     WHERE state = 'active' AND last_reported_at <= now() - $1::interval),
		  (SELECT count(*) FROM sessions WHERE started_at > now() - interval '24 hours'),
		  (SELECT count(*) FROM access_requests WHERE state = 'pending'),
		  (SELECT count(*) FROM assets
		     WHERE archived_at IS NULL
		       AND credential_rotated_at IS NOT NULL
		       AND rotation_interval_days IS NOT NULL
		       AND credential_rotated_at < now() - (rotation_interval_days || ' days')::interval),
		  (SELECT count(*) FROM assets
		     WHERE archived_at IS NULL AND credential_mode <> 'ca-certificate'),
		  (SELECT count(*) FROM sessions
		     WHERE origin = 'direct' AND started_at > now() - interval '24 hours'),
		  (SELECT count(*) FROM assets WHERE archived_at IS NULL AND bypass_posture = 'open'),
		  (SELECT count(*) FROM assets WHERE archived_at IS NULL AND agent_state = 'stale')`,
		fmt.Sprintf("%d seconds", int(SessionSilenceThreshold.Seconds()))).
		Scan(&st.AssetsTotal, &st.AssetsUnreachable, &st.HostKeysUnpinned,
			&st.SessionsActive, &st.SessionsSilent, &st.SessionsToday, &st.RequestsPending,
			&st.CredentialsOverdue, &st.StandingCredentialAssets,
			&st.SessionsDirectToday, &st.AssetsUnmonitored, &st.AgentsStale)
	return st, err
}

// ExecTracingFor reports whether the agent on host has its kernel probe loaded,
// and why not when it does not.
//
// Matched by agent hostname or by the asset's agent_hostname override, because
// the name an agent calls itself is not always the name the inventory uses.
func (s *Store) ExecTracingFor(ctx context.Context, host string) (bool, string, error) {
	var tracing bool
	var reason string
	err := s.db(ctx).QueryRow(ctx, `
		SELECT a.exec_tracing, a.exec_reason
		  FROM agents a
		 WHERE a.hostname = $1
		    OR a.hostname = (SELECT agent_hostname FROM assets WHERE hostname = $1)
		 ORDER BY a.last_seen_at DESC
		 LIMIT 1`, host).Scan(&tracing, &reason)
	if err == caduceus.ErrNoRows {
		return false, "no agent has reported from this host", nil
	}
	if err != nil {
		return false, "", err
	}
	return tracing, reason, nil
}
