package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
The maintenance survey (tunnel/maint_survey.go): what a Postgres database's
upkeep depends on, read from the statistics Postgres already keeps, as the
postgres account. Nothing here scans a table or an index. Each list comes
back as JSON built by Postgres itself and is bounded; session query text is
never read, since the control plane keeps the survey.
*/

// maintSurvey runs the survey and adds what only the agent can see: the
// free space on the data directory's disk.
func (j *backupJob) maintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	hctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	socket, port, dbname, remote := j.maintWhere()
	a := j.cfg.Admin(hctx, PGAdminRequest{Op: "maint-survey", Database: dbname, Socket: socket, Port: port,
		AdminUser: j.b.AdminUser})
	if !a.OK {
		return j.fail("reading", errors.New(a.Error))
	}
	var out struct {
		tunnel.PGMaintSurvey
		DataDir string `json:"dataDir"`
	}
	if err := json.Unmarshal(a.Data, &out); err != nil {
		return j.fail("reading", err)
	}
	s := out.PGMaintSurvey
	if out.DataDir != "" && !remote {
		// On another server the data directory is that server's disk.
		if free, disk := diskSpace(out.DataDir); disk > 0 {
			s.DataFreeBytes = free
		}
	}
	return tunnel.BackupResult{OK: true, ServerVersion: strconv.Itoa(s.VersionNum), MaintSurvey: &s}
}

const maintSurveyHeadSQL = `SELECT current_setting('server_version_num')::int, pg_is_in_recovery(), current_setting('block_size')::int,
	age(d.datfrozenxid), current_setting('autovacuum_freeze_max_age')::bigint, current_setting('autovacuum') = 'on',
	current_setting('autovacuum_max_workers')::int,
	(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'autovacuum worker'),
	current_setting('data_directory')
	FROM pg_database d WHERE d.datname = current_database()`

// maintSurveyTablesSQL: the 500 largest tables and the 50 oldest by
// transaction ID age (which may be small), with what the bloat estimate
// needs. A TOAST table's age counts for its table.
const maintSurveyTablesSQL = `WITH t AS (
	SELECT c.oid, n.nspname AS schema, c.relname AS name, s.n_live_tup AS live, s.n_dead_tup AS dead,
		s.n_mod_since_analyze AS "modSinceAnalyze", pg_total_relation_size(c.oid) AS "totalBytes",
		pg_relation_size(c.oid) AS "heapBytes", c.relpages::bigint AS pages, c.reltuples::float8 AS tuples,
		greatest(age(c.relfrozenxid), coalesce(age(tc.relfrozenxid), 0))::bigint AS "xidAge",
		s.last_vacuum AS "lastVacuum", s.last_autovacuum AS "lastAutovacuum", s.last_analyze AS "lastAnalyze",
		s.last_autoanalyze AS "lastAutoanalyze", s.autovacuum_count AS "autovacuumCount", c.reloptions AS options
	FROM pg_class c
	JOIN pg_namespace n ON n.oid = c.relnamespace
	JOIN pg_stat_all_tables s ON s.relid = c.oid
	LEFT JOIN pg_class tc ON tc.oid = c.reltoastrelid
	WHERE c.relkind IN ('r', 'm') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
	  AND n.nspname !~ '^pg_toast' AND n.nspname !~ '^pg_temp'
), pick AS (
	(SELECT * FROM t ORDER BY "totalBytes" DESC LIMIT 500)
	UNION
	(SELECT * FROM t ORDER BY "xidAge" DESC LIMIT 50)
)
SELECT coalesce(json_agg(x ORDER BY x."totalBytes" DESC), '[]'), (SELECT count(*) FROM t) FROM (
	SELECT p.schema, p.name, p.live, p.dead, p."modSinceAnalyze", p."totalBytes", p."heapBytes", p.pages, p.tuples,
		p."xidAge", p."lastVacuum", p."lastAutovacuum", p."lastAnalyze", p."lastAutoanalyze", p."autovacuumCount", p.options,
		coalesce((SELECT sum(st.avg_width) FROM pg_stats st
			WHERE st.schemaname = p.schema AND st.tablename = p.name AND NOT st.inherited), 0)::int AS "rowWidth",
		coalesce((SELECT substring(o FROM 12)::int FROM unnest(p.options) o WHERE o LIKE 'fillfactor=%' LIMIT 1), 100) AS "fillFactor"
	FROM pick p) x`

// maintSurveyIndexesSQL: the 500 largest indexes and every invalid one. The
// key width is known only when every key column has statistics and the
// index has no expression.
const maintSurveyIndexesSQL = `WITH i AS (
	SELECT n.nspname AS schema, t.relname AS "table", c.relname AS name, pg_relation_size(c.oid) AS bytes,
		c.relpages::bigint AS pages, c.reltuples::float8 AS tuples, x.indisvalid AS valid, x.indisprimary AS "primary",
		x.indisunique AS "unique", am.amname AS method, coalesce(si.idx_scan, 0) AS scans,
		CASE WHEN x.indexprs IS NULL AND kw.n = array_length(x.indkey::int2[], 1) THEN kw.w ELSE 0 END::int AS "keyWidth",
		coalesce((SELECT substring(o FROM 12)::int FROM unnest(c.reloptions) o WHERE o LIKE 'fillfactor=%' LIMIT 1),
			CASE WHEN am.amname = 'btree' THEN 90 ELSE 100 END) AS "fillFactor"
	FROM pg_index x
	JOIN pg_class c ON c.oid = x.indexrelid
	JOIN pg_class t ON t.oid = x.indrelid
	JOIN pg_namespace n ON n.oid = c.relnamespace
	JOIN pg_am am ON am.oid = c.relam
	LEFT JOIN pg_stat_all_indexes si ON si.indexrelid = c.oid
	LEFT JOIN LATERAL (
		SELECT count(st.avg_width) AS n, coalesce(sum(st.avg_width), 0) AS w
		FROM unnest(x.indkey::int2[]) k(attnum)
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
		LEFT JOIN pg_stats st ON st.schemaname = n.nspname AND st.tablename = t.relname AND st.attname = a.attname AND NOT st.inherited
	) kw ON true
	WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname !~ '^pg_toast' AND n.nspname !~ '^pg_temp'
), pick AS (
	(SELECT * FROM i ORDER BY bytes DESC LIMIT 500)
	UNION
	(SELECT * FROM i WHERE NOT valid LIMIT 100)
)
SELECT coalesce(json_agg(p ORDER BY p.bytes DESC), '[]'), (SELECT count(*) FROM i) FROM pick p`

// maintSurveySequencesSQL: sequences past half of where they run out, which
// is the smaller of their own maximum and their column's type.
const maintSurveySequencesSQL = `SELECT coalesce(json_agg(x ORDER BY x.last::float8 / x.max DESC), '[]') FROM (
	SELECT s.schemaname AS schema, s.sequencename AS name, s.last_value AS last,
		least(s.max_value, CASE a.atttypid WHEN 'int2'::regtype THEN 32767 WHEN 'int4'::regtype THEN 2147483647 ELSE s.max_value END) AS max,
		CASE WHEN a.atttypid IN ('int2'::regtype, 'int4'::regtype) AND s.data_type = 'bigint'::regtype
			THEN quote_ident(t.relname) || '.' || quote_ident(a.attname) END AS "column",
		CASE WHEN a.atttypid IN ('int2'::regtype, 'int4'::regtype) AND s.data_type = 'bigint'::regtype
			THEN format_type(a.atttypid, NULL) END AS "columnType"
	FROM pg_sequences s
	JOIN pg_namespace sn ON sn.nspname = s.schemaname
	JOIN pg_class sc ON sc.relnamespace = sn.oid AND sc.relname = s.sequencename
	LEFT JOIN pg_depend d ON d.objid = sc.oid AND d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass
		AND d.deptype IN ('a', 'i') AND d.refobjsubid > 0
	LEFT JOIN pg_class t ON t.oid = d.refobjid
	LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
	WHERE s.last_value IS NOT NULL AND s.increment_by > 0
) x WHERE x.last >= x.max / 2 LIMIT 100`

// maintSurveyHoldersSQL: sessions whose transaction has held back the
// oldest snapshot for five minutes or more. No query text: the survey is
// stored, and a statement can carry what nobody should keep.
const maintSurveyHoldersSQL = `SELECT coalesce(json_agg(x), '[]') FROM (
	SELECT pid, coalesce(usename, '') AS "user", coalesce(application_name, '') AS application, coalesce(state, '') AS state,
		extract(epoch FROM now() - xact_start)::bigint AS "ageS"
	FROM pg_stat_activity
	WHERE backend_xmin IS NOT NULL AND xact_start < now() - interval '5 minutes' AND pid <> pg_backend_pid()
	ORDER BY xact_start LIMIT 5) x`

// pgMaintSurvey is the helper's side: every read, as postgres.
func pgMaintSurvey(ctx context.Context, conn *caduceus.Conn) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	fail := func(err error) PGAdminResult { return PGAdminResult{Error: err.Error(), Version: version} }
	h, err := row(ctx, conn, maintSurveyHeadSQL)
	if err != nil {
		return fail(err)
	}
	if h == nil {
		return fail(errors.New("the server did not answer"))
	}
	var s struct {
		tunnel.PGMaintSurvey
		DataDir string `json:"dataDir"`
	}
	atoi := func(b []byte) int { n, _ := strconv.Atoi(string(b)); return n }
	atol := func(b []byte) int64 { n, _ := strconv.ParseInt(string(b), 10, 64); return n }
	s.VersionNum, s.InRecovery, s.BlockSize = atoi(h[0]), string(h[1]) == "t", atoi(h[2])
	s.DatabaseXIDAge, s.FreezeMaxAge, s.AutovacuumOn = atol(h[3]), atol(h[4]), string(h[5]) == "t"
	s.AutovacuumWorkers, s.AutovacuumBusy, s.DataDir = atoi(h[6]), atoi(h[7]), string(h[8])

	list := func(sql string, into any) (int64, error) {
		r, err := row(ctx, conn, sql)
		if err != nil || r == nil {
			return 0, err
		}
		if err := json.Unmarshal(r[0], into); err != nil {
			return 0, err
		}
		if len(r) > 1 {
			return atol(r[1]), nil
		}
		return 0, nil
	}
	nt, err := list(maintSurveyTablesSQL, &s.Tables)
	if err != nil {
		return fail(err)
	}
	ni, err := list(maintSurveyIndexesSQL, &s.Indexes)
	if err != nil {
		return fail(err)
	}
	if _, err := list(maintSurveySequencesSQL, &s.Sequences); err != nil {
		return fail(err)
	}
	if _, err := list(maintSurveyHoldersSQL, &s.Holders); err != nil {
		return fail(err)
	}
	s.Truncated = nt > tunnel.MaintSurveyMax || ni > tunnel.MaintSurveyMax
	b, _ := json.Marshal(s)
	return PGAdminResult{OK: true, Version: version, Data: b}
}
