package agent

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Corruption checks: the engine's own checker over a database, live or a
test restore's copy. A check reads; on Postgres it may add the amcheck
extension it needs (in a schema of its own), and nothing else is written.

	Postgres    pg_amcheck: every heap page, every B-tree index
	MySQL       CHECK TABLE of every base table
	SQL Server  DBCC CHECKDB WITH NO_INFOMSGS, ALL_ERRORMSGS, TABLERESULTS
	ClickHouse  CHECK TABLE of every table whose engine has a checker
	MongoDB     validate of every collection: in the background on a replica
	            set's live database, so writes go on; in full on a test copy
	            and on a standalone server, which cannot do it otherwise

What the checker reports is passed on as it said it, at most
tunnel.MaxIntegrityProblems lines; the control plane judges.
*/

// integrityTableTimeout bounds one table's check on MySQL and ClickHouse.
const integrityTableTimeout = 30 * time.Minute

// integrity runs a corruption check of the grant's database.
func (j *backupJob) integrity(ctx context.Context) tunnel.BackupResult {
	r, err := j.checkIntegrity(ctx, j.b.Name)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.New("cancelled")
		}
		return tunnel.BackupResult{Stage: "checking", Error: err.Error(), Integrity: r}
	}
	return tunnel.BackupResult{OK: true, Integrity: r}
}

// checkIntegrity runs the engine's checker over db.
func (j *backupJob) checkIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	st := time.Now()
	j.progress("checking", db, -1)
	var r *tunnel.IntegrityResult
	var err error
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		r, err = j.myIntegrity(ctx, db)
	case tunnel.EngineMSSQL:
		r, err = j.msIntegrity(ctx, db)
	case tunnel.EngineClickHouse:
		r, err = j.chIntegrity(ctx, db)
	case tunnel.EngineMongoDB:
		r, err = j.moIntegrity(ctx, db)
	default:
		r, err = j.pgIntegrity(ctx, db)
	}
	if r != nil {
		r.MS = time.Since(st).Milliseconds()
		if len(r.Problems) > tunnel.MaxIntegrityProblems {
			r.Problems = r.Problems[:tunnel.MaxIntegrityProblems]
		}
	}
	return r, err
}

/* ── Postgres ───────────────────────────────────────────────────────────── */

var amcheckProgress = regexp.MustCompile(`(\d+)/(\d+) relations`)

// pgIntegrity runs pg_amcheck, through the helper, as the admin account.
func (j *backupJob) pgIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	r := &tunnel.IntegrityResult{Tool: "pg_amcheck", What: "heap pages and B-tree indexes"}
	var out, errb bytes.Buffer
	err := j.cfg.Tool(ctx, PGBackupRequest{Op: "amcheck", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
		Database: db, Low: true}, nil, &out, &errb)
	r.Problems = amcheckProblems(out.String())
	if m := amcheckProgress.FindAllStringSubmatch(errb.String(), -1); len(m) > 0 {
		r.Checked, _ = strconv.Atoi(m[len(m)-1][2])
	}
	// pg_amcheck exits non-zero when it found corruption; that is a result.
	// With nothing on stdout, it is a failure to run.
	if err != nil && len(r.Problems) == 0 {
		why := lastLine(strings.TrimSpace(amcheckErrors(errb.String())))
		if why == "" {
			why = err.Error()
		}
		return r, fmt.Errorf("pg_amcheck did not run: %s", why)
	}
	return r, nil
}

// amcheckProblems reads pg_amcheck's report: a line naming the relation and
// where, then indented lines saying what is wrong.
//
//	heap table "shop.public.orders", block 12, offset 3:
//	    xmin 4294967295 precedes relation freeze threshold 0:731
func amcheckProblems(out string) []string {
	var probs []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if n := len(probs); n > 0 {
				probs[n-1] += " " + strings.TrimSpace(line)
				continue
			}
		}
		probs = append(probs, strings.TrimSpace(line))
	}
	return probs
}

// amcheckErrors is stderr without --progress's lines.
func amcheckErrors(s string) string {
	var keep []string
	for _, l := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if !amcheckProgress.MatchString(l) {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

/* ── MySQL and MariaDB ──────────────────────────────────────────────────── */

func (j *backupJob) myIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	r := &tunnel.IntegrityResult{Tool: "CHECK TABLE", What: "every base table"}
	a, err := j.myConn(ctx)
	if err != nil {
		return r, err
	}
	defer a.close()
	tables, err := myBaseTables(ctx, a, db)
	if err != nil {
		return r, err
	}
	for _, t := range tables {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		j.progress("checking", t, -1)
		probs, skipped, err := myCheckTable(ctx, a, db, t)
		if err != nil {
			r.Skipped = append(r.Skipped, t+": "+err.Error())
			continue
		}
		if skipped != "" {
			r.Skipped = append(r.Skipped, t+": "+skipped)
			continue
		}
		r.Checked++
		r.Problems = append(r.Problems, probs...)
	}
	return r, nil
}

// myBaseTables lists db's base tables.
func myBaseTables(ctx context.Context, a *mysqlAdmin, db string) ([]string, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT TABLE_NAME FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME`, db)
	if err != nil {
		return nil, errors.New(mysqlMessage(err))
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// myCheckTable runs CHECK TABLE and reads its rows: Table, Op, Msg_type,
// Msg_text. An error row, or a last status that is not OK, is a problem.
func myCheckTable(ctx context.Context, a *mysqlAdmin, db, table string) (problems []string, skipped string, err error) {
	cctx, cancel := context.WithTimeout(ctx, integrityTableTimeout)
	defer cancel()
	rows, err := a.db.QueryContext(cctx, "CHECK TABLE "+tunnel.MySQLIdent(db)+"."+tunnel.MySQLIdent(table))
	if err != nil {
		return nil, "", errors.New(mysqlMessage(err))
	}
	defer rows.Close()
	status := ""
	for rows.Next() {
		var tbl, op, typ, text sql.NullString
		if err := rows.Scan(&tbl, &op, &typ, &text); err != nil {
			return nil, "", err
		}
		switch strings.ToLower(typ.String) {
		case "error":
			problems = append(problems, table+": "+text.String)
		case "status":
			status = text.String
		case "note":
			if strings.Contains(strings.ToLower(text.String), "doesn't support check") {
				return nil, "its storage engine has no check", nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", errors.New(mysqlMessage(err))
	}
	if status != "" && !strings.EqualFold(status, "OK") && !strings.EqualFold(status, "Table is already up to date") &&
		!strings.Contains(strings.ToLower(status), "doesn't support check") {
		problems = append(problems, table+": "+status)
	}
	return problems, "", nil
}

/* ── SQL Server ─────────────────────────────────────────────────────────── */

func (j *backupJob) msIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	r := &tunnel.IntegrityResult{Tool: "DBCC CHECKDB", What: "allocation, structure and every page of every table and index"}
	a, err := j.msConn(ctx)
	if err != nil {
		return r, err
	}
	defer a.close()
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tunnel.MSSQLIdent(db)+".sys.objects WHERE type IN ('U', 'V') AND is_ms_shipped = 0").
		Scan(&r.Checked); err != nil {
		return r, errors.New(mssqlMessage(err))
	}
	j.progress("checking", "DBCC CHECKDB", -1)
	rows, err := a.db.QueryContext(ctx, "DBCC CHECKDB ("+tunnel.MSSQLString(db)+") WITH NO_INFOMSGS, ALL_ERRORMSGS, TABLERESULTS")
	if err != nil {
		if msg := mssqlMessage(err); strings.Contains(msg, "CHECKDB found") {
			r.Problems = append(r.Problems, msg)
			return r, nil
		}
		return r, fmt.Errorf("DBCC CHECKDB did not run: %s", mssqlMessage(err))
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return r, err
		}
		var msg, num string
		for i, c := range cols {
			switch c {
			case "MessageText":
				msg = fmt.Sprint(vals[i])
			case "Error":
				num = fmt.Sprint(vals[i])
			}
		}
		if msg != "" {
			r.Problems = append(r.Problems, "Msg "+num+": "+msg)
		}
	}
	// The summary "CHECKDB found 0 allocation errors and 2 consistency
	// errors" arrives as an error after the rows.
	if err := rows.Err(); err != nil {
		msg := mssqlMessage(err)
		if !strings.Contains(msg, "CHECKDB found") && len(r.Problems) == 0 {
			return r, fmt.Errorf("DBCC CHECKDB stopped: %s", msg)
		}
		r.Problems = append(r.Problems, msg)
	}
	return r, nil
}

/* ── ClickHouse ─────────────────────────────────────────────────────────── */

func (j *backupJob) chIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	r := &tunnel.IntegrityResult{Tool: "CHECK TABLE", What: "every part's checksums, for each table whose engine keeps them"}
	a, err := j.chConn(ctx)
	if err != nil {
		return r, err
	}
	defer a.close()
	rows, err := a.strings(ctx, `SELECT name, engine FROM system.tables WHERE database = {db:String}
		AND NOT is_temporary ORDER BY name`, clickhouse.Named("db", db))
	if err != nil {
		return r, errors.New(chMessage(err))
	}
	for _, row := range rows {
		name, engine := row[0], row[1]
		if !chCheckable(engine) {
			// A view or a dictionary holds no data of its own; anything
			// else that does is named, so the report says what it left out.
			if !strings.Contains(engine, "View") && engine != "Dictionary" {
				r.Skipped = append(r.Skipped, name+": "+engine+" tables keep no checksums to check")
			}
			continue
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		j.progress("checking", name, -1)
		cctx, cancel := context.WithTimeout(ctx, integrityTableTimeout)
		res, err := a.strings(cctx, "CHECK TABLE "+tunnel.ClickHouseIdent(db)+"."+tunnel.ClickHouseIdent(name)+
			" SETTINGS check_query_single_value_result = 1")
		cancel()
		if err != nil {
			r.Skipped = append(r.Skipped, name+": "+chMessage(err))
			continue
		}
		r.Checked++
		if len(res) == 0 || len(res[0]) == 0 {
			continue
		}
		if res[0][0] != "1" {
			r.Problems = append(r.Problems, name+": a part's checksums do not match (CHECK TABLE returned "+res[0][0]+")")
		}
	}
	return r, nil
}

// chCheckable says whether CHECK TABLE works on a table of this engine.
func chCheckable(engine string) bool {
	return strings.HasSuffix(engine, "MergeTree") || engine == "Log" || engine == "TinyLog" || engine == "StripeLog"
}

/* ── MongoDB ────────────────────────────────────────────────────────────── */

// moIntegrity runs validate on every collection of db. The live database of
// a replica set is validated in the background, which takes no exclusive
// lock; a standalone server cannot do that, and validates each collection
// in turn. A test copy, which nothing else uses, is validated in full on
// the primary it was restored on.
func (j *backupJob) moIntegrity(ctx context.Context, db string) (*tunnel.IntegrityResult, error) {
	copyOf := tunnel.ValidTestDB.MatchString(db)
	r := &tunnel.IntegrityResult{Tool: "validate", What: "every collection's documents and indexes, in the background"}
	var c *mongo.Client
	background := false
	if copyOf {
		r.What = "every collection's documents and indexes"
		pr, err := j.moPrimary(ctx)
		if err != nil {
			return r, err
		}
		defer pr.close(ctx)
		c = pr.c
	} else {
		_, mc, head, err := j.moConn(ctx)
		if err != nil {
			return r, err
		}
		defer func() { _ = mc.Disconnect(context.WithoutCancel(ctx)) }()
		c = mc
		// Only a replica set member validates in the background; a
		// standalone server holds each collection's writes while it is
		// validated.
		background = head.replicaSet != ""
		if !background {
			r.What = "every collection's documents and indexes, one collection at a time (writes to it wait while it is checked)"
		}
	}
	colls, err := moCollections(ctx, c.Database(db))
	if err != nil {
		return r, err
	}
	for _, name := range colls {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		j.progress("checking", name, -1)
		cmd := bson.D{{Key: "validate", Value: name}}
		if background {
			cmd = append(cmd, bson.E{Key: "background", Value: true})
		}
		cctx, cancel := context.WithTimeout(ctx, integrityTableTimeout)
		raw, err := c.Database(db).RunCommand(cctx, cmd).Raw()
		cancel()
		if err != nil {
			r.Skipped = append(r.Skipped, name+": "+moMaintError(err))
			continue
		}
		r.Checked++
		if err := moValidateAnswer(raw); err != nil {
			r.Problems = append(r.Problems, name+": "+moValidateProblems(raw))
		}
	}
	return r, nil
}

// moValidateProblems is what validate found wrong with one collection.
func moValidateProblems(raw bson.Raw) string {
	var out []string
	if arr, ok := raw.Lookup("errors").ArrayOK(); ok {
		vals, _ := arr.Values()
		for _, v := range vals {
			if s, ok := v.StringValueOK(); ok {
				out = append(out, s)
			}
		}
	}
	for _, k := range []string{"missingIndexEntries", "extraIndexEntries", "corruptRecords"} {
		if arr, ok := raw.Lookup(k).ArrayOK(); ok {
			if vals, _ := arr.Values(); len(vals) > 0 {
				out = append(out, fmt.Sprintf("%d %s", len(vals), k))
			}
		}
	}
	if len(out) == 0 {
		return "validate says it is not valid"
	}
	return strings.Join(out, "; ")
}
