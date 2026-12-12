package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
ClickHouse maintenance (tunnel/maint_clickhouse.go): one run, and the survey.

The agent signs in as the administrator twice, as the clickhouse service
does: one connection sends the statement, tagged with the run's query_id;
the other reads how far it is and, to cancel, stops it.

OPTIMIZE merges in the query's own thread, and KILL QUERY does not stop the
merge: the query waits for it to end. A cancel stops the table's merges
for a moment (SYSTEM STOP MERGES, which aborts the merges running on it,
and with them the OPTIMIZE), then starts them again. The parts stay as they
were; a merge only replaces them once it has written the new one.

MATERIALIZE TTL is a mutation: the ALTER returns once it is queued, and the
run follows it in system.mutations until every part is done. A cancel kills
the mutation; a mutation that fails is killed too, since ClickHouse would
otherwise retry it for ever, and the run says why it failed.
*/

// chMaintPoll is how often a run looks at its merge or mutation.
const chMaintPoll = time.Second

// chMaintTarget is a table, and the part of it a run works on.
type chMaintTarget struct {
	exists     bool
	engine     string
	replicated bool
	readOnly   bool
	ttl        bool
	// parts and bytes are the active parts of the table, or of the
	// partition the run names.
	parts int64
	bytes int64
	// free is the least free space on the disks the table is on.
	free int64
	// mutation is the run's mutation, for ch.kill_mutation: whether it
	// is there and not done.
	mutation bool
	// detached are the detached parts the run names that the table has,
	// with their reasons, and detachedBytes their size.
	detached      map[string]string
	detachedBytes int64
}

// mergeTree says the table is one ClickHouse merges parts of.
func (t chMaintTarget) mergeTree() bool { return strings.Contains(t.engine, "MergeTree") }

func chInt(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

// chMaint runs the grant's statement and reports how it went.
func (j *backupJob) chMaint(ctx context.Context) tunnel.BackupResult {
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

	// 1. What it is now, and whether it may run here.
	j.progress("checking", "", -1)
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	if g.Target.Schema != j.b.Name {
		return out(j.fail("checking", fmt.Errorf("the run is for %s, but this grant is for the database %s", g.Target.Schema, j.b.Name)))
	}
	mon, err := j.chConn(hctx)
	if err != nil {
		return out(j.fail("checking", err))
	}
	defer mon.close()
	before, err := chMaintMeasure(hctx, mon, g)
	if err != nil {
		return out(j.fail("checking", err))
	}
	if why := chMaintRefusal(g, before); why != "" {
		return out(j.fail("checking", errors.New(why)))
	}
	res.BytesBefore = before.bytes
	if g.Kind == tunnel.MaintCHDropDetached {
		res.BytesBefore = before.detachedBytes
	}

	// 2. The statement, on its own connection, followed from the first.
	j.progress("running", "", -1)
	run, err := j.chConn(hctx)
	if err != nil {
		return out(j.fail("running", err))
	}
	defer run.close()
	r := chMaintRun{j: j, g: g, mon: mon, run: run, tag: tunnel.MaintRunTag(g.RunID), total: before.parts}
	var ranErr error
	cancelled := false
	if g.Kind == tunnel.MaintCHMaterializeTTL {
		cancelled, ranErr = r.mutation(ctx, stmt)
	} else {
		cancelled, ranErr = r.statements(ctx, tunnel.MaintStatements(stmt))
	}
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: mon.version})
	}
	if ranErr != nil {
		return out(j.fail("running", ranErr))
	}

	// 3. What it is after.
	j.progress("measuring", "", -1)
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer mcancel()
	if after, err := chMaintMeasure(mctx, mon, g); err == nil {
		switch g.Kind {
		case tunnel.MaintCHDropDetached:
			res.BytesAfter = after.detachedBytes
		case tunnel.MaintCHKillMutation:
		default:
			res.BytesAfter = after.bytes
		}
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: mon.version})
}

// chMaintMeasure reads the target as it is now.
func chMaintMeasure(ctx context.Context, a *chAdmin, g tunnel.GrantMaint) (chMaintTarget, error) {
	var t chMaintTarget
	db, tbl := clickhouse.Named("db", g.Target.Schema), clickhouse.Named("t", g.Target.Table)
	rows, err := a.strings(ctx, `SELECT engine, toString(position(engine_full, ' TTL ') > 0)
		FROM system.tables WHERE database = {db:String} AND name = {t:String}`, db, tbl)
	if err != nil {
		return t, errors.New(chMessage(err))
	}
	if len(rows) == 0 {
		return t, nil
	}
	t.exists, t.engine, t.ttl = true, rows[0][0], rows[0][1] == "1"
	t.replicated = strings.HasPrefix(t.engine, "Replicated")
	if t.replicated {
		if rows, err := a.strings(ctx, `SELECT toString(is_readonly) FROM system.replicas
			WHERE database = {db:String} AND table = {t:String}`, db, tbl); err == nil && len(rows) == 1 {
			t.readOnly = rows[0][0] == "1"
		}
	}
	part := clickhouse.Named("p", g.Options["partition"])
	rows, err = a.strings(ctx, `SELECT toString(count()), toString(sum(bytes_on_disk)) FROM system.parts
		WHERE active AND database = {db:String} AND table = {t:String} AND ({p:String} = '' OR partition_id = {p:String})`, db, tbl, part)
	if err != nil {
		return t, errors.New(chMessage(err))
	}
	t.parts, t.bytes = chInt(rows[0][0]), chInt(rows[0][1])
	rows, err = a.strings(ctx, `SELECT toString(min(free_space)) FROM system.disks
		WHERE name IN (SELECT disk_name FROM system.parts WHERE active AND database = {db:String} AND table = {t:String})
		   OR (name = 'default' AND NOT EXISTS (SELECT 1 FROM system.parts WHERE active AND database = {db:String} AND table = {t:String}))`, db, tbl)
	if err == nil && len(rows) == 1 {
		t.free = chInt(rows[0][0])
	}
	switch g.Kind {
	case tunnel.MaintCHKillMutation:
		rows, err := a.strings(ctx, `SELECT toString(count()) FROM system.mutations
			WHERE database = {db:String} AND table = {t:String} AND mutation_id = {m:String} AND NOT is_done`,
			db, tbl, clickhouse.Named("m", g.Options["mutation"]))
		if err != nil {
			return t, errors.New(chMessage(err))
		}
		t.mutation = chInt(rows[0][0]) > 0
	case tunnel.MaintCHDropDetached:
		names, _ := tunnel.CHDetachedParts(g.Options["parts"])
		rows, err := a.strings(ctx, `SELECT name, ifNull(reason, ''), toString(bytes_on_disk) FROM system.detached_parts
			WHERE database = {db:String} AND table = {t:String} AND has({names:Array(String)}, name)`,
			db, tbl, clickhouse.Named("names", names))
		if err != nil {
			return t, errors.New(chMessage(err))
		}
		t.detached = map[string]string{}
		for _, r := range rows {
			t.detached[r[0]] = r[1]
			t.detachedBytes += chInt(r[2])
		}
	}
	return t, nil
}

// chMaintRefusal says why the run must not start, or "".
func chMaintRefusal(g tunnel.GrantMaint, t chMaintTarget) string {
	name := g.Target.Schema + "." + g.Target.Table
	if !t.exists {
		return "there is no table " + name
	}
	switch g.Kind {
	case tunnel.MaintCHOptimize, tunnel.MaintCHOptimizeFinal, tunnel.MaintCHMaterializeTTL:
		if !t.mergeTree() {
			return name + " is a " + t.engine + " table; only MergeTree tables have parts to merge"
		}
		if t.readOnly {
			return "this replica of " + name + " is read-only, which it is while it cannot reach Keeper; it merges and mutates nothing until it can"
		}
	}
	p := g.Options["partition"]
	switch g.Kind {
	case tunnel.MaintCHOptimize:
		switch {
		case t.parts == 0:
			return "partition " + p + " of " + name + " has no parts"
		case t.parts == 1:
			return "partition " + p + " of " + name + " is one part already, so there is nothing to merge; OPTIMIZE FINAL rewrites it if that is what is wanted"
		}
	case tunnel.MaintCHOptimizeFinal:
		if p != "" && t.parts == 0 {
			return "partition " + p + " of " + name + " has no parts"
		}
	case tunnel.MaintCHMaterializeTTL:
		if !t.ttl {
			return name + " has no TTL to apply"
		}
	case tunnel.MaintCHKillMutation:
		if !t.mutation {
			return "mutation " + g.Options["mutation"] + " on " + name + " is not running: it finished, or was killed"
		}
		return ""
	case tunnel.MaintCHDropDetached:
		names, _ := tunnel.CHDetachedParts(g.Options["parts"])
		var gone, busy []string
		for _, n := range names {
			reason, ok := t.detached[n]
			switch {
			case !ok:
				gone = append(gone, n)
			case reason == "attaching":
				busy = append(busy, n)
			}
		}
		if len(gone) > 0 {
			return name + " has no detached part " + strings.Join(gone, ", ") + ": it was attached or dropped since the survey"
		}
		if len(busy) > 0 {
			return strings.Join(busy, ", ") + " is being attached now"
		}
		return ""
	}
	// A merge or a mutation writes the new parts beside the old ones
	// before it lets them go.
	if t.free > 0 && t.free < t.bytes+g.MinFreeBytes {
		return fmt.Sprintf("this writes a new copy of about %s, and the disk has %s free", humanBytes(t.bytes), humanBytes(t.free))
	}
	return ""
}

// chMaintRun is one run's statement and the connection that follows it.
type chMaintRun struct {
	j     *backupJob
	g     tunnel.GrantMaint
	mon   *chAdmin
	run   *chAdmin
	tag   string
	total int64
	done  atomic.Int64
}

// table is the target, quoted.
func (r *chMaintRun) table() string {
	return tunnel.ClickHouseIdent(r.g.Target.Schema) + "." + tunnel.ClickHouseIdent(r.g.Target.Table)
}

// optimizes says the run merges.
func (r *chMaintRun) optimizes() bool {
	return r.g.Kind == tunnel.MaintCHOptimize || r.g.Kind == tunnel.MaintCHOptimizeFinal
}

// statements sends each statement in turn, reading progress beside them,
// and stops them on a cancel.
func (r *chMaintRun) statements(ctx context.Context, stmts []string) (cancelled bool, err error) {
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRun()
	qctx := clickhouse.WithQueryID(runCtx, r.tag)
	if r.optimizes() {
		// Say why nothing was merged, rather than nothing.
		qctx = clickhouse.WithSettings(qctx, map[string]string{"optimize_throw_if_noop": "1"})
	}
	done := make(chan error, 1)
	go func() {
		for _, s := range stmts {
			if runCtx.Err() != nil {
				done <- runCtx.Err()
				return
			}
			if err := r.run.exec(qctx, s); err != nil {
				done <- errors.New(chMessage(err))
				return
			}
			r.done.Add(1)
		}
		done <- nil
	}()
	tick := time.NewTicker(chMaintPoll)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return false, err
		case <-tick.C:
			r.sample(ctx, len(stmts))
		case <-ctx.Done():
			r.j.progress("cancelling", "", -1)
			r.stop(ctx)
			select {
			case <-done:
			case <-time.After(maintCancelWait):
				stopRun()
				<-done
			}
			return true, nil
		}
	}
}

// stop ends the running statement. An OPTIMIZE goes on merging after KILL
// QUERY, so the table's merges are stopped and started again, which aborts
// the merge and the OPTIMIZE waiting for it.
func (r *chMaintRun) stop(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer cancel()
	_ = r.mon.exec(cctx, "KILL QUERY WHERE query_id = {q:String} ASYNC", clickhouse.Named("q", r.tag))
	if !r.optimizes() {
		return
	}
	if err := r.mon.exec(cctx, "SYSTEM STOP MERGES "+r.table()); err != nil {
		return
	}
	// Merges must not stay stopped whatever happens next: a table that
	// does not merge runs into "Too many parts".
	defer func() {
		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
		defer scancel()
		for range 3 {
			if r.mon.exec(sctx, "SYSTEM START MERGES "+r.table()) == nil {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	// Long enough for the merge to see it is cancelled.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := r.mon.strings(cctx, `SELECT toString(count()) FROM system.processes WHERE query_id = {q:String}`,
			clickhouse.Named("q", r.tag))
		if err != nil || len(rows) == 0 || chInt(rows[0][0]) == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// sample reads where the run is.
func (r *chMaintRun) sample(ctx context.Context, n int) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer cancel()
	if !r.optimizes() {
		if n > 1 {
			r.j.maintProgress(tunnel.MaintProgress{Phase: "dropping detached parts", Done: r.done.Load(), Total: int64(n), Unit: "parts"})
		}
		return
	}
	rows, err := r.mon.strings(pctx, `SELECT toString(count()), toString(sum(num_parts)), toString(toInt64(avg(progress) * 1000))
		FROM system.merges WHERE database = {db:String} AND table = {t:String} AND ({p:String} = '' OR partition_id = {p:String})`,
		clickhouse.Named("db", r.g.Target.Schema), clickhouse.Named("t", r.g.Target.Table), clickhouse.Named("p", r.g.Options["partition"]))
	if err != nil || len(rows) == 0 {
		return
	}
	merges, parts, per := chInt(rows[0][0]), chInt(rows[0][1]), chInt(rows[0][2])
	if merges == 0 {
		r.j.maintProgress(tunnel.MaintProgress{Phase: "choosing the parts to merge",
			Waiting: "merges already running on the same parts, or room in the background pool"})
		return
	}
	phase := fmt.Sprintf("merging %d parts", parts)
	if merges > 1 {
		phase = fmt.Sprintf("%d merges of %d parts in all", merges, parts)
	}
	r.j.maintProgress(tunnel.MaintProgress{Phase: phase, Done: per, Total: 1000, Unit: "percent"})
}

// mutation queues MATERIALIZE TTL and follows its mutation to the end.
func (r *chMaintRun) mutation(ctx context.Context, stmt string) (cancelled bool, err error) {
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	rows, err := r.mon.strings(hctx, "SELECT toString(toUnixTimestamp(now()))")
	if err != nil {
		return false, errors.New(chMessage(err))
	}
	since := chInt(rows[0][0])
	qctx := clickhouse.WithSettings(clickhouse.WithQueryID(hctx, r.tag), map[string]string{"mutations_sync": "0"})
	if err := r.run.exec(qctx, stmt); err != nil {
		return false, errors.New(chMessage(err))
	}
	db, tbl := clickhouse.Named("db", r.g.Target.Schema), clickhouse.Named("t", r.g.Target.Table)
	rows, err = r.mon.strings(hctx, `SELECT mutation_id FROM system.mutations
		WHERE database = {db:String} AND table = {t:String} AND command LIKE '%MATERIALIZE TTL%'
		  AND toUnixTimestamp(create_time) >= {since:Int64}
		ORDER BY create_time DESC LIMIT 1`, db, tbl, clickhouse.Named("since", since))
	if err != nil {
		return false, errors.New(chMessage(err))
	}
	if len(rows) == 0 {
		// Nothing to do on any part is done at once, and some versions
		// list nothing then.
		return false, nil
	}
	id := rows[0][0]
	m := clickhouse.Named("m", id)
	kill := func() {
		kctx, kcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
		defer kcancel()
		_ = r.mon.exec(kctx, "KILL MUTATION WHERE database = {db:String} AND table = {t:String} AND mutation_id = {m:String}", db, tbl, m)
	}
	tick := time.NewTicker(chMaintPoll)
	defer tick.Stop()
	total := int64(0)
	for {
		select {
		case <-ctx.Done():
			r.j.progress("cancelling", "", -1)
			kill()
			return true, nil
		case <-tick.C:
		}
		pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
		rows, err := r.mon.strings(pctx, `SELECT toString(is_done), toString(parts_to_do), latest_fail_reason
			FROM system.mutations WHERE database = {db:String} AND table = {t:String} AND mutation_id = {m:String}`, db, tbl, m)
		pcancel()
		switch {
		case err != nil:
			continue
		case len(rows) == 0:
			return false, fmt.Errorf("mutation %s is no longer listed: someone killed it", id)
		case rows[0][0] == "1":
			return false, nil
		case rows[0][2] != "":
			kill()
			why := rows[0][2]
			if i := strings.Index(why, ", Stack trace"); i > 0 {
				why = why[:i]
			}
			return false, fmt.Errorf("mutation %s failed: %s. Argus killed it, so that ClickHouse does not retry it for ever", id, strings.TrimSpace(why))
		}
		todo := chInt(rows[0][1])
		total = max(total, todo)
		r.j.maintProgress(tunnel.MaintProgress{Phase: "applying the TTL, mutation " + id, Done: total - todo, Total: total, Unit: "parts"})
	}
}

/* ── The survey ─────────────────────────────────────────────────────────── */

const (
	// chMaintSurveyTables is the most tables a survey lists, largest
	// first; chMaintSurveyPartitions the most partitions, fullest first.
	chMaintSurveyTables     = 500
	chMaintSurveyPartitions = 50
	// chMaintTextMax cuts a mutation's command and failure.
	chMaintTextMax = 500
)

// chMaintSurvey reads what a ClickHouse database's upkeep depends on, from
// the system tables: no table of the database is read.
func (j *backupJob) chMaintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	a, err := j.chConn(sctx)
	if err != nil {
		return j.fail("reading", err)
	}
	defer a.close()
	s, err := chMaintSurveyOf(sctx, a, j.b.Name)
	if err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, ServerVersion: s.Version, ChMaintSurvey: &s}
}

func chCut(s string) string {
	if i := strings.Index(s, ", Stack trace"); i > 0 {
		s = s[:i]
	}
	if len(s) > chMaintTextMax {
		s = strings.ToValidUTF8(s[:chMaintTextMax], "") + "…"
	}
	return strings.TrimSpace(s)
}

func chMaintSurveyOf(ctx context.Context, a *chAdmin, dbName string) (tunnel.ChMaintSurvey, error) {
	s := tunnel.ChMaintSurvey{Database: dbName, Version: a.version, Tables: []tunnel.ChMaintTable{},
		Partitions: []tunnel.ChMaintPartition{}, Mutations: []tunnel.ChMaintMutation{}, Detached: []tunnel.ChMaintDetached{},
		SystemLogs: []tunnel.ChMaintSystemLog{}}
	db := clickhouse.Named("db", dbName)
	q := func(sql string, args ...any) ([][]string, error) {
		rows, err := a.strings(ctx, sql, args...)
		if err != nil {
			return nil, errors.New(chMessage(err))
		}
		return rows, nil
	}
	rows, err := q(`SELECT name, value FROM system.merge_tree_settings WHERE name IN ('parts_to_delay_insert', 'parts_to_throw_insert')`)
	if err != nil {
		return s, err
	}
	for _, r := range rows {
		if r[0] == "parts_to_delay_insert" {
			s.PartsToDelay = chInt(r[1])
		} else {
			s.PartsToThrow = chInt(r[1])
		}
	}

	rows, err = q(`SELECT t.name, t.engine, toString(ifNull(t.total_rows, 0)), toString(ifNull(t.total_bytes, 0)),
	  toString(ifNull(pa.parts, 0)), toString(ifNull(pa.partitions, 0)), toString(position(t.engine_full, ' TTL ') > 0)
	FROM system.tables t
	LEFT JOIN (SELECT table, count() AS parts, uniqExact(partition_id) AS partitions
	  FROM system.parts WHERE active AND database = {db:String} GROUP BY table) pa ON pa.table = t.name
	WHERE t.database = {db:String} AND t.engine LIKE '%MergeTree%'
	ORDER BY ifNull(t.total_bytes, 0) DESC LIMIT {n:UInt32}`, db, clickhouse.Named("n", chMaintSurveyTables+1))
	if err != nil {
		return s, err
	}
	if len(rows) > chMaintSurveyTables {
		rows, s.Truncated = rows[:chMaintSurveyTables], true
	}
	for _, r := range rows {
		s.Tables = append(s.Tables, tunnel.ChMaintTable{Name: r[0], Engine: r[1], Replicated: strings.HasPrefix(r[1], "Replicated"),
			Rows: chInt(r[2]), Bytes: chInt(r[3]), Parts: chInt(r[4]), Partitions: chInt(r[5]), TTL: r[6] == "1"})
	}

	rows, err = q(`SELECT table, partition_id, toString(count()), toString(sum(rows)), toString(sum(bytes_on_disk))
	FROM system.parts WHERE active AND database = {db:String}
	GROUP BY table, partition_id ORDER BY count() DESC, table, partition_id LIMIT {n:UInt32}`, db, clickhouse.Named("n", chMaintSurveyPartitions))
	if err != nil {
		return s, err
	}
	for _, r := range rows {
		s.Partitions = append(s.Partitions, tunnel.ChMaintPartition{Table: r[0], ID: r[1], Parts: chInt(r[2]), Rows: chInt(r[3]), Bytes: chInt(r[4])})
	}

	rows, err = q(`SELECT table, mutation_id, command, toString(toUnixTimestamp(create_time)), toString(parts_to_do),
	  latest_fail_reason, toString(toUnixTimestamp(latest_fail_time))
	FROM system.mutations WHERE database = {db:String} AND NOT is_done
	ORDER BY create_time LIMIT {n:UInt32}`, db, clickhouse.Named("n", tunnel.MaintSurveyMax+1))
	if err != nil {
		return s, err
	}
	if len(rows) > tunnel.MaintSurveyMax {
		rows, s.Truncated = rows[:tunnel.MaintSurveyMax], true
	}
	for _, r := range rows {
		m := tunnel.ChMaintMutation{Table: r[0], ID: r[1], Command: chCut(r[2]), Created: time.Unix(chInt(r[3]), 0).UTC(),
			PartsToDo: chInt(r[4]), FailReason: chCut(r[5])}
		if t := chInt(r[6]); t > 0 && m.FailReason != "" {
			at := time.Unix(t, 0).UTC()
			m.FailedAt = &at
		}
		s.Mutations = append(s.Mutations, m)
	}

	// bytes_on_disk came in 22.x's later releases.
	detached := `SELECT table, name, ifNull(partition_id, ''), ifNull(reason, ''), toString(bytes_on_disk)
	FROM system.detached_parts WHERE database = {db:String} ORDER BY table, name LIMIT {n:UInt32}`
	n := clickhouse.Named("n", tunnel.MaintSurveyMax+1)
	rows, err = q(detached, db, n)
	if err != nil {
		rows, err = q(strings.Replace(detached, "toString(bytes_on_disk)", "'0'", 1), db, n)
	}
	if err != nil {
		return s, err
	}
	if len(rows) > tunnel.MaintSurveyMax {
		rows, s.Truncated = rows[:tunnel.MaintSurveyMax], true
	}
	for _, r := range rows {
		s.Detached = append(s.Detached, tunnel.ChMaintDetached{Table: r[0], Name: r[1], Partition: r[2], Reason: r[3], Bytes: chInt(r[4])})
	}

	rows, err = q(`SELECT name, toString(ifNull(total_bytes, 0)), toString(position(engine_full, ' TTL ') > 0)
	FROM system.tables WHERE database = 'system' AND engine LIKE '%MergeTree%' AND match(name, '_log(_[0-9]+)?$')
	ORDER BY name`)
	if err != nil {
		return s, err
	}
	for _, r := range rows {
		s.SystemLogs = append(s.SystemLogs, tunnel.ChMaintSystemLog{Name: r[0], Bytes: chInt(r[1]), TTL: r[2] == "1"})
	}
	slices.SortStableFunc(s.SystemLogs, func(a, b tunnel.ChMaintSystemLog) int { return int(b.Bytes>>20) - int(a.Bytes>>20) })
	return s, nil
}
