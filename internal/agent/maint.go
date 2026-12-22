package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
One maintenance run on a Postgres database (tunnel/maint.go): the job side,
which the agent runs, and the helper side, which `argus-agent pg-admin` runs
as the postgres account.

The statement runs in one helper, tagged with the run's application_name,
and blocks until Postgres is done with it. Beside it, every few seconds,
another helper reads Postgres's progress view for the connection with that
tag. A cancel asks Postgres to cancel that connection's statement
(pg_cancel_backend) before anything else: killing the helper alone would
leave the statement running, since a backend only notices its client has
gone when it next writes to it, which VACUUM and REINDEX do not do until
they finish.

A concurrent rebuild that is cancelled or fails leaves an invalid copy of
the index behind (named ..._ccnew, or ..._ccold when it failed after the
swap). Every write keeps it up to date and nothing reads it, so the job
drops the copies it made, and only those: an invalid index that was there
before the run is listed before it starts and left alone.
*/

const (
	// maintSample is how often the progress view is read.
	maintSample = 5 * time.Second
	// maintCancelWait is how long a cancelled statement has to stop before
	// the helper running it is killed.
	maintCancelWait = 60 * time.Second
	// maintHelperWait bounds every helper call but the statement itself.
	maintHelperWait = 30 * time.Second
	// maintCleanupWait bounds dropping a cancelled rebuild's copy, which
	// like the rebuild waits for older transactions to finish.
	maintCleanupWait = 5 * time.Minute
)

// maintSize is the helper's answer to maint-size.
type maintSize struct {
	Bytes      int64  `json:"bytes"`
	VersionNum int    `json:"versionNum"`
	InRecovery bool   `json:"inRecovery"`
	DataDir    string `json:"dataDir"`
	// Invalid are the invalid indexes of the target table now, as
	// schema.name; a rebuild's clean-up leaves these alone.
	Invalid []string `json:"invalid,omitempty"`
	// Options are the target table's storage settings now (reloptions, as
	// key=value), read for pg.autovacuum so its run can be undone.
	Options []string `json:"options,omitempty"`
	// Owner is, for pg.as_owner, the role the statement will run as.
	Owner string `json:"owner,omitempty"`
	// HandedFrom is, for a hand-over, who owns the object now.
	HandedFrom string `json:"handedFrom,omitempty"`
}

// maintIsHandOver says a pg.as_owner run gives its object to another role.
func maintIsHandOver(g tunnel.GrantMaint) bool {
	s, err := tunnel.ParseOwnerStatement(g.Options[tunnel.MaintOwnerSQL])
	return err == nil && s.HandOver()
}

// maint runs the grant's one statement and reports how it went.
func (j *backupJob) maint(ctx context.Context) tunnel.BackupResult {
	g := *j.b.Maint
	stmt, err := tunnel.MaintText(g.Kind, g.Target, g.Options)
	if err != nil {
		return j.fail("start", err)
	}
	res := tunnel.MaintResult{Statement: stmt}
	out := func(r tunnel.BackupResult) tunnel.BackupResult {
		r.Maint = &res
		return r
	}
	// A database reached through a proxy is maintained on Postgres itself:
	// the entry names it, or this server's PgBouncer sends it there.
	socket, port, dbname, remote := j.maintWhere()
	req := func(op string) PGAdminRequest {
		return PGAdminRequest{Op: op, Database: dbname, Socket: socket, Port: port,
			AdminUser: j.b.AdminUser, Maint: &g}
	}
	helper := func(op string, keep []string, into any) error {
		wait := maintHelperWait
		if op == "maint-cleanup" {
			wait = maintCleanupWait
		}
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
		defer cancel()
		r := req(op)
		r.MaintKeep = keep
		a := j.cfg.Admin(hctx, r)
		if !a.OK {
			return errors.New(a.Error)
		}
		if into != nil && len(a.Data) > 0 {
			return json.Unmarshal(a.Data, into)
		}
		return nil
	}

	// 1. What it is now, and whether there is room for it.
	j.progress("checking", "", -1)
	var before maintSize
	if err := helper("maint-size", nil, &before); err != nil {
		return out(j.fail("checking", err))
	}
	res.BytesBefore = before.Bytes
	if remote {
		// Its data directory is on the other server's disk, which this
		// one cannot measure; Postgres says so itself if it runs out.
		before.DataDir = ""
	}
	if g.Kind == tunnel.MaintPGAutovacuum {
		res.Before = maintBefore(before.Options, g.Options)
	}
	if before.InRecovery {
		return out(j.fail("checking", errors.New("this server is a standby; maintenance runs on the primary, and reaches the standbys through it")))
	}
	if g.Kind == tunnel.MaintPGReindex || g.Kind == tunnel.MaintPGVacuumFull {
		if g.Kind == tunnel.MaintPGReindex && before.VersionNum < 120000 {
			return out(j.fail("checking", fmt.Errorf("rebuilding without blocking writes needs Postgres 12 or later; this server runs %s",
				pgVersionWords(before.VersionNum))))
		}
		what := "rebuilding"
		if g.Kind == tunnel.MaintPGVacuumFull {
			what = "VACUUM FULL"
		}
		if why := maintRoomFor(before, g.MinFreeBytes, what); why != "" {
			return out(j.fail("checking", errors.New(why)))
		}
	}
	if g.Kind == tunnel.MaintPGCreateIndex {
		// How big the index will be is not known before it is built; it
		// must at least not eat into the disk's reserve.
		if why := maintRoomFor(maintSize{DataDir: before.DataDir}, g.MinFreeBytes, "building the index"); why != "" {
			return out(j.fail("checking", errors.New(why)))
		}
	}

	// 2. The statement, with the progress view read beside it.
	j.progress("running", "", -1)
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRun()
	done := make(chan PGAdminResult, 1)
	go func() { done <- j.cfg.Admin(runCtx, req("maint-run")) }()
	res.RanAs, res.HandedFrom = before.Owner, before.HandedFrom

	tick := time.NewTicker(maintSample)
	defer tick.Stop()
	var ran PGAdminResult
	cancelled := false
wait:
	for {
		select {
		case ran = <-done:
			break wait
		case <-tick.C:
			var p tunnel.MaintProgress
			if helper("maint-progress", nil, &p) == nil {
				j.maintProgress(p)
			}
		case <-ctx.Done():
			cancelled = true
			j.progress("cancelling", "", -1)
			_ = helper("maint-cancel", nil, nil)
			select {
			case ran = <-done:
			case <-time.After(maintCancelWait):
				stopRun()
				ran = <-done
			}
			break wait
		}
	}

	// 3. A rebuild, build or drop that did not finish leaves an invalid
	// index behind.
	if maintLeavesInvalid(g.Kind) && (!ran.OK || cancelled) {
		var dropped []string
		j.progress("cleaning up", "", -1)
		if err := helper("maint-cleanup", before.Invalid, &dropped); err == nil {
			res.CleanedUp = dropped
		} else {
			res.CleanupError = err.Error()
			j.log.Warn("could not drop what a cancelled rebuild left", "run", g.RunID, "error", err)
		}
	}
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: strconv.Itoa(before.VersionNum)})
	}
	if g.Kind == tunnel.MaintPGAsOwner && len(ran.Data) > 0 {
		if maintIsHandOver(g) {
			var h handOver
			if json.Unmarshal(ran.Data, &h) == nil {
				res.RanAs, res.HandedFrom = h.RanAs, h.HandedFrom
			}
		} else {
			_ = json.Unmarshal(ran.Data, &res.RanAs)
		}
	}
	if !ran.OK {
		return out(j.fail("running", errors.New(maintError(g.Kind, ran.Error))))
	}

	// 4. What it is after.
	j.progress("measuring", "", -1)
	var after maintSize
	if helper("maint-size", nil, &after) == nil {
		res.BytesAfter = after.Bytes
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: strconv.Itoa(before.VersionNum)})
}

// maintWhere is the Postgres a run goes to. Never the proxy: a statement
// that must run outside a transaction, or as another role, or as the admin
// account, cannot run through a pool, so a run always goes to Postgres
// itself. An entry names it, but one that kept this server's default socket
// while no Postgres runs here goes where this server's PgBouncer sends the
// database, as a session does (pgremote.go sentOn). remote says it is on
// another server.
func (j *backupJob) maintWhere() (socket string, port int, dbname string, remote bool) {
	db := tunnel.GrantDB{Name: j.b.Name, Host: j.b.Host, Port: j.b.Port}
	if t, ok := (pgLocator{root: j.cfg.PGRoot}).sentOn(db); ok {
		j.log.Info("maintenance: no Postgres on this server, running on the one its PgBouncer sends to",
			"database", db.Name, "postgres", net2(t.Host, t.Port))
		return t.Host, t.Port, t.DBName, true
	}
	return socketDir(db), db.Port, db.Name, !tunnel.LocalPGHost(db.Host)
}

// maintProgress keeps the latest sample for the next progress frame.
func (j *backupJob) maintProgress(p tunnel.MaintProgress) {
	j.pmu.Lock()
	j.maintP = &p
	j.pmu.Unlock()
}

// maintRoom says why a rebuild may not start: it writes a second copy of
// the index before it drops the first, so it needs that much free on the
// data directory's disk on top of the reserve. Empty is room enough, or a
// disk that could not be measured (Postgres then says so itself).
func maintRoom(s maintSize, floor int64) string {
	return maintRoomFor(s, floor, "rebuilding")
}

// maintRoomFor is maintRoom for what does the writing: a rebuild, or a
// VACUUM FULL, which writes the whole table again beside the old one.
func maintRoomFor(s maintSize, floor int64, what string) string {
	if s.DataDir == "" {
		return ""
	}
	free, disk := diskSpace(s.DataDir)
	if disk <= 0 {
		return ""
	}
	if floor <= 0 {
		floor = tunnel.DiskReserve(disk)
	}
	if need := s.Bytes + floor; free < need {
		return fmt.Sprintf("%s needs %s free for the new copy and %s to spare, %s in all; the disk under %s has %s",
			what, humanBytes(s.Bytes), humanBytes(floor), humanBytes(need), s.DataDir, humanBytes(free))
	}
	return ""
}

// maintLeavesInvalid says a kind that stops part way can leave an invalid
// index, which the job drops afterwards.
func maintLeavesInvalid(kind string) bool {
	return kind == tunnel.MaintPGReindex || kind == tunnel.MaintPGCreateIndex || kind == tunnel.MaintPGDropIndex
}

// maintError words what Postgres said for the console.
func maintError(kind, e string) string {
	switch {
	case strings.Contains(e, "lock timeout"), strings.Contains(e, "canceling statement due to lock timeout"):
		return "it waited longer than its lock limit for a lock another session holds, and gave up rather than make every query queue behind it: " + e
	case kind == tunnel.MaintPGCreateIndex && strings.Contains(e, "could not create unique index"):
		return "the table already has rows with the same key, so it cannot have a unique index on it; what the build left was dropped: " + e
	case strings.Contains(e, "could not create unique index"):
		return "the rebuilt index found duplicate rows, so the table already breaks its unique rule; the old index is still in place: " + e
	}
	return e
}

func pgVersionWords(num int) string {
	if num <= 0 {
		return "an unknown version"
	}
	if num >= 100000 {
		return strconv.Itoa(num / 10000)
	}
	return fmt.Sprintf("%d.%d", num/10000, num/100%100)
}

/* ── The helper's side, as postgres ─────────────────────────────────────── */

// pgMaintOp is one step of a run, in the job's database.
func pgMaintOp(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	fail := func(err error) PGAdminResult { return PGAdminResult{Error: err.Error(), Version: version} }
	if req.Maint == nil {
		return fail(errors.New("the request names no maintenance run"))
	}
	g := *req.Maint
	if err := g.Validate(tunnel.EnginePostgres); err != nil {
		return fail(err)
	}
	var (
		data any
		err  error
	)
	switch req.Op {
	case "maint-size":
		data, err = maintSizeOf(ctx, conn, g)
	case "maint-run":
		if g.Kind == tunnel.MaintPGAsOwner && maintIsHandOver(g) {
			stmt, _ := tunnel.MaintText(g.Kind, g.Target, g.Options)
			var h handOver
			h, err = maintHandOver(ctx, conn, g, stmt)
			if h.RanAs != "" {
				b, _ := json.Marshal(h)
				return PGAdminResult{OK: err == nil, Error: errText(err), Version: version, Data: b}
			}
			break
		}
		if g.Kind == tunnel.MaintPGAsOwner {
			stmt, _ := tunnel.MaintText(g.Kind, g.Target, g.Options)
			var owner string
			owner, err = maintRunAsOwner(ctx, conn, g, stmt)
			if owner != "" {
				// Who it ran as goes back even when it failed: the record
				// says whose refusal it was.
				b, _ := json.Marshal(owner)
				return PGAdminResult{OK: err == nil, Error: errText(err), Version: version, Data: b}
			}
			break
		}
		err = maintRun(ctx, conn, g)
	case "maint-progress":
		data, err = maintProgressOf(ctx, conn, g)
	case "maint-cancel":
		_, err = row(ctx, conn, `SELECT count(pg_cancel_backend(pid)) FROM pg_stat_activity
			WHERE application_name = $1 AND pid <> pg_backend_pid()`, tunnel.MaintRunTag(g.RunID))
	case "maint-cleanup":
		data, err = maintCleanup(ctx, conn, g, req.MaintKeep)
	default:
		err = errors.New("unknown operation " + req.Op)
	}
	if err != nil {
		return fail(err)
	}
	var b []byte
	if data != nil {
		b, _ = json.Marshal(data)
	}
	return PGAdminResult{OK: true, Version: version, Data: b}
}

// maintRun sends the statement on a connection tagged with the run, so the
// progress reader and a cancel can find it. Each statement goes alone:
// VACUUM and REINDEX CONCURRENTLY refuse to run inside a transaction, which
// several statements in one simple query would be.
func maintRun(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint) error {
	stmt, err := tunnel.MaintText(g.Kind, g.Target, g.Options)
	if err != nil {
		return err
	}
	lock := 0
	if tunnel.MaintBlocksWhileWaiting(g.Kind) {
		lock = g.LockTimeoutMS
		if lock == 0 {
			lock = tunnel.MaintLockTimeoutMS
		}
	}
	if g.Kind == tunnel.MaintPGDropInvalid {
		if err := maintStillInvalid(ctx, conn, g.Target); err != nil {
			return err
		}
	}
	if g.Kind == tunnel.MaintPGCreateIndex {
		if err := maintCanCreate(ctx, conn, g.Target); err != nil {
			return err
		}
	}
	if g.Kind == tunnel.MaintPGDropIndex {
		if err := maintCanDrop(ctx, conn, g.Target); err != nil {
			return err
		}
	}
	steps := []string{
		"SET application_name = " + tunnel.PGLiteral(tunnel.MaintRunTag(g.RunID)),
		"SET lock_timeout = " + strconv.Itoa(lock),
		"SET statement_timeout = 0",
	}
	for _, s := range append(steps, tunnel.MaintStatements(stmt)...) {
		if _, err := pgExec(ctx, conn, s); err != nil {
			return err
		}
	}
	return nil
}

// maintStillInvalid refuses to drop an index that is valid now: the survey
// that offered it may be hours old, and a valid index is one that queries
// may be using.
func maintStillInvalid(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) error {
	r, err := row(ctx, conn, `SELECT x.indisvalid FROM pg_index x JOIN pg_class c ON c.oid = x.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, t.Schema, t.Index)
	switch {
	case err != nil:
		return err
	case r == nil:
		return fmt.Errorf("%s is not in this database any more", t)
	case string(r[0]) == "t":
		return fmt.Errorf("%s is valid now, so Argus will not drop it; it only drops indexes Postgres marks invalid", t)
	}
	return nil
}

// maintCanCreate refuses a build Postgres would refuse, or one that would
// fail late, before it starts, in words that say what to do.
func maintCanCreate(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) error {
	r, err := row(ctx, conn, `SELECT c.relkind::text,
		(SELECT i.relkind::text || coalesce((SELECT CASE WHEN x.indisvalid THEN 'v' ELSE 'x' END FROM pg_index x WHERE x.indexrelid = i.oid), '')
		   FROM pg_class i WHERE i.relnamespace = c.relnamespace AND i.relname = $3)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`,
		t.Schema, t.Table, t.Index)
	switch {
	case err != nil:
		return err
	case r == nil:
		return fmt.Errorf("%s.%s is not in this database (dropped or renamed since it was picked?)", t.Schema, t.Table)
	}
	switch kind, taken := string(r[0]), string(r[1]); {
	case kind == "p":
		return fmt.Errorf("%s.%s is partitioned, and Postgres cannot build an index on a partitioned table without blocking writes; create it on each partition", t.Schema, t.Table)
	case kind != "r" && kind != "m":
		return fmt.Errorf("%s.%s is not a table, so it cannot be indexed", t.Schema, t.Table)
	case r[1] == nil:
	case taken == "ix":
		return fmt.Errorf("an invalid index named %s is already there, left by a build that did not finish; drop it first (Drop invalid index), then create this one", t.Index)
	default:
		return fmt.Errorf("%s already exists in %s; choose another name", t.Index, t.Schema)
	}
	return nil
}

// maintCanDrop refuses to drop an index that a constraint stands on, or
// one Postgres cannot drop concurrently.
func maintCanDrop(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) error {
	r, err := row(ctx, conn, `SELECT c.relkind::text,
		(SELECT string_agg(k.conname, ', ' ORDER BY k.conname) FROM pg_constraint k WHERE k.conindid = c.oid)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, t.Schema, t.Index)
	switch {
	case err != nil:
		return err
	case r == nil:
		return fmt.Errorf("%s is not in this database any more", t)
	case string(r[0]) == "I":
		return fmt.Errorf("%s is a partitioned table's index, which Postgres cannot drop without blocking writes", t)
	case string(r[0]) != "i":
		return fmt.Errorf("%s is not an index", t)
	case r[1] != nil:
		return fmt.Errorf("%s backs the constraint %s; Argus will not drop it from under the constraint. Drop the constraint instead, if you mean to", t, string(r[1]))
	}
	return nil
}

// maintSizeOf measures the target: an index's size, the indexes of a table
// being rebuilt, a table with its indexes and TOAST, or the database.
func maintSizeOf(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint) (maintSize, error) {
	var s maintSize
	v, err := row(ctx, conn, `SELECT current_setting('server_version_num')::int, pg_is_in_recovery(), current_setting('data_directory')`)
	if err != nil {
		return s, err
	}
	if v == nil {
		return s, errors.New("the server did not answer")
	}
	s.VersionNum, _ = strconv.Atoi(string(v[0]))
	s.InRecovery, s.DataDir = string(v[1]) == "t", string(v[2])

	t := g.Target
	if g.Kind == tunnel.MaintPGAsOwner {
		// Nothing to measure; who it will run as, and whether Argus will
		// act as them, is checked before anything runs.
		if maintIsHandOver(g) {
			var h handOver
			h, err = handOverCheck(ctx, conn, g)
			s.Owner, s.HandedFrom = h.RanAs, h.HandedFrom
			return s, err
		}
		s.Owner, err = maintOwner(ctx, conn, t)
		return s, err
	}
	var size [][]byte
	switch {
	case g.Kind == tunnel.MaintPGCreateIndex:
		// The table must be there; the index is not yet, and measures 0
		// until it is.
		size, err = row(ctx, conn, `SELECT coalesce((SELECT pg_relation_size(i.oid) FROM pg_class i
			WHERE i.relnamespace = c.relnamespace AND i.relname = $3 AND i.relkind IN ('i', 'I')), 0)
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'm', 'p')`, t.Schema, t.Table, t.Index)
	case t.Index != "":
		size, err = row(ctx, conn, `SELECT pg_relation_size(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('i', 'I')`, t.Schema, t.Index)
	case t.Table != "" && g.Kind == tunnel.MaintPGReindex:
		size, err = row(ctx, conn, `SELECT pg_indexes_size(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'm', 'p')`, t.Schema, t.Table)
	case t.Table != "":
		size, err = row(ctx, conn, `SELECT pg_total_relation_size(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'm', 'p')`, t.Schema, t.Table)
	default:
		size, err = row(ctx, conn, `SELECT pg_database_size(current_database())`)
	}
	if err != nil {
		return s, err
	}
	if size == nil {
		return s, fmt.Errorf("%s is not in this database (dropped or renamed since it was picked?)", t)
	}
	s.Bytes, _ = strconv.ParseInt(string(size[0]), 10, 64)
	switch g.Kind {
	case tunnel.MaintPGReindex, tunnel.MaintPGCreateIndex, tunnel.MaintPGDropIndex:
		s.Invalid, err = maintInvalid(ctx, conn, t)
	case tunnel.MaintPGAutovacuum:
		s.Options, err = maintOptions(ctx, conn, t)
	}
	return s, err
}

// maintOptions reads a table's storage settings.
func maintOptions(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) ([]string, error) {
	res := pgRead(ctx, conn, `SELECT unnest(c.reloptions) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, [][]byte{[]byte(t.Schema), []byte(t.Table)})
	if res.Err != nil {
		return nil, res.Err
	}
	var out []string
	for _, r := range res.Rows {
		out = append(out, string(r[0]))
	}
	return out, nil
}

// maintBefore is what each option a run sets was before it: the value, or
// "" for one the table did not set. Setting these back undoes the run.
func maintBefore(now []string, opts map[string]string) map[string]string {
	out := make(map[string]string, len(opts))
	for k := range opts {
		out[k] = ""
		for _, o := range now {
			if v, ok := strings.CutPrefix(o, k+"="); ok {
				out[k] = v
			}
		}
	}
	return out
}

// maintInvalidSQL lists the invalid indexes of the table a rebuild works
// on: the table named, or the one the index named is on.
const maintInvalidSQL = `SELECT quote_ident(n.nspname) || '.' || quote_ident(i.relname)
	FROM pg_index x
	JOIN pg_class i ON i.oid = x.indexrelid
	JOIN pg_namespace n ON n.oid = i.relnamespace
	WHERE NOT x.indisvalid
	  AND x.indrelid = coalesce(
	    (SELECT x2.indrelid FROM pg_index x2 JOIN pg_class c2 ON c2.oid = x2.indexrelid
	       JOIN pg_namespace n2 ON n2.oid = c2.relnamespace WHERE n2.nspname = $1 AND c2.relname = $3),
	    (SELECT c3.oid FROM pg_class c3 JOIN pg_namespace n3 ON n3.oid = c3.relnamespace
	       WHERE n3.nspname = $1 AND c3.relname = $2 AND c3.relkind IN ('r', 'm', 'p')))
	ORDER BY 1`

func maintInvalid(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) ([]string, error) {
	res := pgRead(ctx, conn, maintInvalidSQL, [][]byte{[]byte(t.Schema), []byte(t.Table), []byte(t.Index)})
	if res.Err != nil {
		return nil, res.Err
	}
	var out []string
	for _, r := range res.Rows {
		out = append(out, string(r[0]))
	}
	return out, nil
}

// maintCleanup drops the invalid copies a concurrent rebuild of the target
// left: invalid, named as REINDEX CONCURRENTLY names its copies, and not
// among those that were invalid before the run (keep).
//
// For a build or a drop of an index it is that index, under its own name:
// a concurrent build that fails leaves it invalid, and so can a concurrent
// drop that is stopped after it marked it so. Either way the invalid index
// serves no query and costs every write, so it goes; the drop was what was
// approved, and the build is withdrawn.
func maintCleanup(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint, keep []string) ([]string, error) {
	now, err := maintInvalid(ctx, conn, g.Target)
	if err != nil {
		return nil, err
	}
	target := ""
	if g.Kind == tunnel.MaintPGCreateIndex || g.Kind == tunnel.MaintPGDropIndex {
		r, err := row(ctx, conn, `SELECT quote_ident($1) || '.' || quote_ident($2)`, g.Target.Schema, g.Target.Index)
		if err != nil || r == nil {
			return nil, fmt.Errorf("could not name the index to clean up: %v", err)
		}
		target = string(r[0])
	}
	dropped := []string{}
	for _, name := range now {
		ours := isConcurrentCopy(name)
		if target != "" {
			ours = name == target
		}
		if slices.Contains(keep, name) || !ours {
			continue
		}
		// Like the rebuild, a concurrent drop waits for older transactions
		// and blocks nobody while it does; the helper's deadline bounds it.
		if _, err := pgExec(ctx, conn, "SET lock_timeout = 0"); err != nil {
			return dropped, err
		}
		// name is quote_ident's own output, read back from the catalog.
		if _, err := pgExec(ctx, conn, "DROP INDEX CONCURRENTLY IF EXISTS "+name); err != nil {
			return dropped, err
		}
		dropped = append(dropped, name)
	}
	return dropped, nil
}

// isConcurrentCopy is a name REINDEX CONCURRENTLY gives its copies:
// <index>_ccnew or _ccold, with a number when that name was taken.
func isConcurrentCopy(qualified string) bool {
	n := strings.Trim(qualified[strings.LastIndexByte(qualified, '.')+1:], `"`)
	n = strings.TrimRight(n, "0123456789")
	return strings.HasSuffix(n, "_ccnew") || strings.HasSuffix(n, "_ccold")
}

// maintProgressOf reads where the run's statement is, from whichever of
// Postgres's progress views has it. A view this version lacks reads as
// nothing.
func maintProgressOf(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint) (tunnel.MaintProgress, error) {
	var p tunnel.MaintProgress
	v, err := row(ctx, conn, `SELECT current_setting('server_version_num')::int`)
	if err != nil || v == nil {
		return p, err
	}
	num, _ := strconv.Atoi(string(v[0]))
	r, err := row(ctx, conn, maintProgressSQL(num), tunnel.MaintRunTag(g.RunID))
	if err != nil || r == nil {
		return p, err
	}
	return readMaintProgress(r), nil
}

// maintProgressSQL joins the run's connection to the vacuum (9.6+),
// create-index and cluster (12+; VACUUM FULL reports in the cluster view)
// and analyze (13+) progress views.
func maintProgressSQL(num int) string {
	ci := `NULL::text AS c_phase, 0::bigint AS c_bt, 0::bigint AS c_bd, 0::bigint AS c_tt, 0::bigint AS c_td, 0::bigint AS c_lt, 0::bigint AS c_ld`
	ciJoin := ""
	if num >= 120000 {
		ci = `c.phase, c.blocks_total, c.blocks_done, c.tuples_total, c.tuples_done, c.lockers_total, c.lockers_done`
		ciJoin = ` LEFT JOIN pg_stat_progress_create_index c ON c.pid = a.pid`
	}
	an := `NULL::text AS a_phase, 0::bigint AS a_bt, 0::bigint AS a_bs, ''::text AS a_rel`
	anJoin := ""
	if num >= 130000 {
		an = `an.phase, an.sample_blks_total, an.sample_blks_scanned, coalesce(an.relid::regclass::text, '')`
		anJoin = ` LEFT JOIN pg_stat_progress_analyze an ON an.pid = a.pid`
	}
	cl := `NULL::text AS l_phase, 0::bigint AS l_bt, 0::bigint AS l_bs`
	clJoin := ""
	if num >= 120000 {
		cl = `cl.phase, cl.heap_blks_total, cl.heap_blks_scanned`
		clJoin = ` LEFT JOIN pg_stat_progress_cluster cl ON cl.pid = a.pid`
	}
	return `SELECT a.pid, coalesce(a.wait_event_type, ''), coalesce(a.wait_event, ''),
		v.phase, v.heap_blks_total, v.heap_blks_scanned, v.heap_blks_vacuumed, coalesce(v.relid::regclass::text, ''),
		` + ci + `, ` + an + `, ` + cl + `
		FROM pg_stat_activity a
		LEFT JOIN pg_stat_progress_vacuum v ON v.pid = a.pid` + ciJoin + anJoin + clJoin + `
		WHERE a.application_name = $1 AND a.state = 'active' AND a.pid <> pg_backend_pid()
		LIMIT 1`
}

// readMaintProgress turns the joined row into the progress the console
// shows: the create-index view when it has the statement, then vacuum, then
// analyze.
func readMaintProgress(r [][]byte) tunnel.MaintProgress {
	s := func(i int) string { return string(r[i]) }
	n := func(i int) int64 { x, _ := strconv.ParseInt(string(r[i]), 10, 64); return x }
	pid, _ := strconv.Atoi(s(0))
	p := tunnel.MaintProgress{PID: pid}
	if s(1) == "Lock" {
		p.Waiting = "a lock (" + s(2) + ")"
	}
	switch {
	case r[8] != nil && s(8) != "": // create index
		p.Phase = s(8)
		switch {
		case n(9) > 0:
			p.Done, p.Total, p.Unit = n(10), n(9), "blocks"
		case n(11) > 0:
			p.Done, p.Total, p.Unit = n(12), n(11), "tuples"
		}
		if strings.HasPrefix(p.Phase, "waiting for") && n(13) > 0 {
			p.Waiting = fmt.Sprintf("%d of %d older transactions still to finish", n(13)-n(14), n(13))
		}
	case len(r) > 21 && r[19] != nil && s(19) != "": // VACUUM FULL
		p.Phase = "rewriting: " + s(19)
		if n(20) > 0 {
			p.Done, p.Total, p.Unit = n(21), n(20), "blocks"
		}
	case r[3] != nil && s(3) != "": // vacuum
		p.Phase, p.Table = s(3), s(7)
		switch p.Phase {
		case "scanning heap":
			p.Done, p.Total, p.Unit = n(5), n(4), "blocks"
		case "vacuuming heap":
			p.Done, p.Total, p.Unit = n(6), n(4), "blocks"
		}
	case r[15] != nil && s(15) != "": // analyze
		p.Phase, p.Table = "analyzing: "+s(15), s(18)
		if n(16) > 0 {
			p.Done, p.Total, p.Unit = n(17), n(16), "blocks"
		}
	default:
		p.Phase = "running"
	}
	return p
}
