//go:build !windows

package agent

import (
	"context"
	"crypto/ed25519"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
ClickHouse maintenance against a real server: ARGUS_TEST_CLICKHOUSE_PORT as
for the clickhouse service's tests (clickhouse_test.go). The replicated
table needs Keeper and the {shard} and {replica} macros; without them that
part is skipped.
*/

func TestClickHouseMaintenance(t *testing.T) {
	port := chTest(t)
	root := chRoot(t, port)
	ctx := context.Background()
	const name = "argus_t_chmaint"
	db := tunnel.ClickHouseIdent(name)
	drop := func() { _, _ = root.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" SYNC") }
	drop()
	t.Cleanup(drop)
	one := func(q string) string {
		t.Helper()
		var s string
		if err := root.QueryRow(ctx, q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	parts := func(table, partition string) int {
		n, _ := strconv.Atoi(one("SELECT toString(count()) FROM system.parts WHERE active AND database = '" + name +
			"' AND table = '" + table + "'" + map[bool]string{true: " AND partition_id = '" + partition + "'"}[partition != ""]))
		return n
	}

	// events: partition 1 in twelve parts, 2 in three, 3 in one, with the
	// merges that would combine them stopped while the survey looks.
	chExec(t, root, "CREATE DATABASE "+db,
		"CREATE TABLE "+db+".events (id UInt64, p UInt8, d Date, s String) ENGINE = MergeTree PARTITION BY p ORDER BY id",
		"SYSTEM STOP MERGES "+db+".events")
	for i := range 16 {
		p := 1
		switch {
		case i >= 15:
			p = 3
		case i >= 12:
			p = 2
		}
		chExec(t, root, "INSERT INTO "+db+".events SELECT number + "+strconv.Itoa(i*1000)+", "+strconv.Itoa(p)+
			", if(number % 2 = 0, today() - 400, today()), repeat('x', 100) FROM numbers(1000)")
	}
	// One part detached by hand; a Log table; a mutation that fails on
	// every part it tries.
	chExec(t, root, "ALTER TABLE "+db+".events DETACH PART '3_16_16_0'",
		"CREATE TABLE "+db+".notes (s String) ENGINE = Log",
		"CREATE TABLE "+db+".broken (id UInt64, s String) ENGINE = MergeTree ORDER BY id",
		"INSERT INTO "+db+".broken SELECT number, 'a' FROM numbers(10)",
		"ALTER TABLE "+db+".broken UPDATE s = toString(throwIf(id >= 0, 'argus test failure')) WHERE 1")
	deadline := time.Now().Add(60 * time.Second)
	for one("SELECT toString(countIf(latest_fail_reason != '')) FROM system.mutations WHERE database = '"+name+"' AND table = 'broken'") == "0" {
		if time.Now().After(deadline) {
			t.Fatal("the mutation never failed")
		}
		time.Sleep(200 * time.Millisecond)
	}

	key, _ := tunnel.GrantKeyFromSecret(testSecret)
	pub := key.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir(),
		ClickHouseAdminFile: filepath.Join(t.TempDir(), "none.conf")})
	grant := func(job string) tunnel.Grant {
		g := backupGrant(job, "127.0.0.1", port, name)
		g.Backup.Engine, g.Backup.AdminUser = tunnel.EngineClickHouse, ""
		return g
	}
	target := func(table string) tunnel.MaintTarget { return tunnel.MaintTarget{Schema: name, Table: table} }
	run := func(kind string, tg tunnel.MaintTarget, opts map[string]string, during func(*backupHarness)) *backupHarness {
		t.Helper()
		g := grant(tunnel.BackupJobMaint)
		g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Target: tg, Options: opts, MinFreeBytes: 1}
		h := runJob(t, svc, pub, key, g, during)
		if !h.answer.OK {
			t.Fatalf("%s refused: %s", kind, h.answer.Error)
		}
		if h.result.Maint == nil {
			t.Fatalf("%s: no maintenance result: %+v", kind, h.result)
		}
		return h
	}
	ok := func(h *backupHarness, kind string) {
		t.Helper()
		if !h.result.OK {
			t.Fatalf("%s failed at %s: %s", kind, h.result.Stage, h.result.Error)
		}
	}
	refused := func(h *backupHarness, kind, says string) {
		t.Helper()
		if h.result.OK || !strings.Contains(h.result.Error, says) {
			t.Fatalf("%s: want a refusal saying %q, got %+v", kind, says, h.result)
		}
	}

	// The survey: the settings the parts are measured against, the tables
	// and their fullest partitions, the failing mutation, the detached
	// part and the server's log tables.
	h := runJob(t, svc, pub, key, grant(tunnel.BackupJobMaintSurvey), nil)
	if !h.result.OK || h.result.ChMaintSurvey == nil {
		t.Fatalf("survey: %s %+v", h.answer.Error, h.result)
	}
	s := h.result.ChMaintSurvey
	if s.Database != name || s.PartsToThrow <= 0 || s.PartsToDelay <= 0 || s.Version == "" {
		t.Fatalf("survey head: %+v", s)
	}
	var ev *tunnel.ChMaintTable
	for i := range s.Tables {
		if s.Tables[i].Name == "events" {
			ev = &s.Tables[i]
		}
		if s.Tables[i].Name == "notes" {
			t.Fatal("a Log table was surveyed as MergeTree")
		}
	}
	if ev == nil || ev.Parts != 15 || ev.Partitions != 2 || ev.Rows != 15000 || ev.Bytes <= 0 || ev.TTL || ev.Replicated {
		t.Fatalf("survey tables: %+v", s.Tables)
	}
	if len(s.Partitions) == 0 || s.Partitions[0].Table != "events" || s.Partitions[0].ID != "1" || s.Partitions[0].Parts != 12 {
		t.Fatalf("survey partitions: %+v", s.Partitions)
	}
	var mut *tunnel.ChMaintMutation
	for i := range s.Mutations {
		if s.Mutations[i].Table == "broken" {
			mut = &s.Mutations[i]
		}
	}
	if mut == nil || mut.ID == "" || !strings.Contains(mut.FailReason, "argus test failure") || mut.FailedAt == nil ||
		mut.PartsToDo != 1 || !strings.Contains(mut.Command, "UPDATE") || time.Since(mut.Created) > time.Hour {
		t.Fatalf("survey mutations: %+v", s.Mutations)
	}
	if len(s.Detached) != 1 || s.Detached[0].Name != "3_16_16_0" || s.Detached[0].Reason != "" || s.Detached[0].Table != "events" ||
		s.Detached[0].Partition != "3" || s.Detached[0].Bytes <= 0 {
		t.Fatalf("survey detached: %+v", s.Detached)
	}
	var qlog bool
	for _, l := range s.SystemLogs {
		qlog = qlog || l.Name == "query_log"
	}
	if !qlog {
		t.Fatalf("survey system logs: %+v", s.SystemLogs)
	}

	// The failing mutation is killed, once.
	ok(run(tunnel.MaintCHKillMutation, target("broken"), map[string]string{"mutation": mut.ID}, nil), "kill mutation")
	if n := one("SELECT toString(count()) FROM system.mutations WHERE database = '" + name + "' AND table = 'broken' AND NOT is_done"); n != "0" {
		t.Fatalf("%s mutations left", n)
	}
	refused(run(tunnel.MaintCHKillMutation, target("broken"), map[string]string{"mutation": mut.ID}, nil), "kill again", "not running")

	// The detached part is dropped from the disk, and measured.
	h = run(tunnel.MaintCHDropDetached, target("events"), map[string]string{"parts": "3_16_16_0"}, nil)
	ok(h, "drop detached")
	if h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter != 0 {
		t.Fatalf("drop detached measured %d → %d", h.result.Maint.BytesBefore, h.result.Maint.BytesAfter)
	}
	refused(run(tunnel.MaintCHDropDetached, target("events"), map[string]string{"parts": "3_16_16_0"}, nil), "drop again", "attached or dropped")

	// Merging: a partition of one part has nothing to merge; one of
	// twelve merges, with the table's merges started again.
	chExec(t, root, "INSERT INTO "+db+".events SELECT number + 90000, 3, today(), 'y' FROM numbers(10)")
	refused(run(tunnel.MaintCHOptimize, target("events"), map[string]string{"partition": "3"}, nil), "optimize one part", "one part already")
	refused(run(tunnel.MaintCHOptimize, target("events"), map[string]string{"partition": "9"}, nil), "optimize no partition", "has no parts")
	chExec(t, root, "SYSTEM START MERGES "+db+".events")
	h = run(tunnel.MaintCHOptimize, target("events"), map[string]string{"partition": "1"}, nil)
	if h.result.OK {
		if after := parts("events", "1"); after >= 12 {
			t.Fatalf("partition 1 still has %d parts", after)
		}
	} else if !strings.Contains(h.result.Error, "Cannot select parts") && !strings.Contains(h.result.Error, "merge") {
		// The background merges may have got there first; ClickHouse then
		// says why it merged nothing, which is what the run must say.
		t.Fatalf("optimize partition: %+v", h.result)
	}
	h = run(tunnel.MaintCHOptimizeFinal, target("events"), nil, nil)
	ok(h, "optimize final")
	if n := parts("events", ""); n != 3 || h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 {
		t.Fatalf("after FINAL: %d parts, %d → %d bytes", n, h.result.Maint.BytesBefore, h.result.Maint.BytesAfter)
	}

	// MATERIALIZE TTL deletes the rows a new TTL covers in parts written
	// before it, and follows its mutation to the end.
	refused(run(tunnel.MaintCHMaterializeTTL, target("events"), nil, nil), "ttl without one", "no TTL")
	chExec(t, root, "ALTER TABLE "+db+".events MODIFY TTL d + INTERVAL 30 DAY SETTINGS materialize_ttl_after_modify = 0")
	before := one("SELECT toString(count()) FROM " + db + ".events")
	ok(run(tunnel.MaintCHMaterializeTTL, target("events"), nil, nil), "materialize ttl")
	if after := one("SELECT toString(count()) FROM " + db + ".events"); after == before || after != "7510" {
		t.Fatalf("materialize TTL: %s rows → %s", before, after)
	}

	// Refusals: not MergeTree, another database, a table that has gone.
	refused(run(tunnel.MaintCHOptimizeFinal, target("notes"), nil, nil), "optimize Log", "only MergeTree")
	refused(run(tunnel.MaintCHOptimizeFinal, tunnel.MaintTarget{Schema: "default", Table: "x"}, nil, nil), "other database", "this grant is for")
	refused(run(tunnel.MaintCHOptimizeFinal, target("gone"), nil, nil), "missing", "no table")

	// A cancelled OPTIMIZE FINAL: KILL QUERY alone leaves the merge
	// running, so the run stops the table's merges, which aborts it, and
	// starts them again. The parts stay as they were.
	chExec(t, root, "CREATE TABLE "+db+".big (id UInt64, s String, t String) ENGINE = MergeTree ORDER BY s",
		"SYSTEM STOP MERGES "+db+".big",
		"INSERT INTO "+db+".big SELECT number, toString(rand64()), repeat('x', 50) FROM numbers(30000000) "+
			"SETTINGS max_insert_block_size = 3000000, min_insert_block_size_rows = 3000000",
		"SYSTEM START MERGES "+db+".big")
	bigParts := parts("big", "")
	if bigParts < 2 {
		t.Fatalf("big has %d parts", bigParts)
	}
	h = run(tunnel.MaintCHOptimizeFinal, target("big"), nil, func(h *backupHarness) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var n uint64
			if root.QueryRow(ctx, "SELECT count() FROM system.merges WHERE database = '"+name+"' AND table = 'big'").Scan(&n) == nil && n > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled {
		t.Fatalf("cancel: %+v", h.result)
	}
	// Its background merges carry on from here, so the parts are not
	// all one, which FINAL would have made them.
	if n := parts("big", ""); n < 2 {
		t.Fatalf("big went from %d parts to %d after a cancelled merge", bigParts, n)
	}
	if n := one("SELECT toString(count()) FROM system.processes WHERE query_id = '" + tunnel.MaintRunTag(maintTestRun) + "'"); n != "0" {
		t.Fatal("the OPTIMIZE is still running after the cancel")
	}
	// The merges were started again: an OPTIMIZE now merges.
	chExec(t, root, "OPTIMIZE TABLE "+db+".big FINAL")
	if n := parts("big", ""); n != 1 {
		t.Fatalf("big has %d parts: its merges were left stopped", n)
	}

	// A replicated table, where Keeper is there.
	if _, err := root.Exec(ctx, "CREATE TABLE "+db+".revents (id UInt64) ENGINE = ReplicatedMergeTree('/clickhouse/tables/{shard}/"+
		name+"/revents', '{replica}') ORDER BY id"); err != nil {
		t.Logf("no replicated table here: %v", err)
		return
	}
	for i := range 3 {
		chExec(t, root, "INSERT INTO "+db+".revents SELECT number + "+strconv.Itoa(i*100)+" FROM numbers(100)")
	}
	ok(run(tunnel.MaintCHOptimizeFinal, target("revents"), nil, nil), "optimize replicated")
	if n := parts("revents", ""); n != 1 {
		t.Fatalf("revents has %d parts after FINAL", n)
	}
}

func TestCHMaintRefusal(t *testing.T) {
	g := tunnel.GrantMaint{Kind: tunnel.MaintCHOptimizeFinal, Target: tunnel.MaintTarget{Schema: "logs", Table: "events"}}
	mt := chMaintTarget{exists: true, engine: "ReplicatedMergeTree", replicated: true}
	if why := chMaintRefusal(g, chMaintTarget{}); !strings.Contains(why, "no table") {
		t.Fatalf("missing: %q", why)
	}
	ro := mt
	ro.readOnly = true
	if why := chMaintRefusal(g, ro); !strings.Contains(why, "read-only") {
		t.Fatalf("read-only replica: %q", why)
	}
	big := mt
	big.bytes, big.free = 50<<30, 40<<30
	if why := chMaintRefusal(g, big); !strings.Contains(why, "free") {
		t.Fatalf("bigger than the free space: %q", why)
	}
	// Killing and dropping write nothing, so the disk does not matter.
	g.Kind, g.Options = tunnel.MaintCHKillMutation, map[string]string{"mutation": "0000000001"}
	big.mutation = true
	if why := chMaintRefusal(g, big); why != "" {
		t.Fatalf("kill on a full disk: %q", why)
	}
	g.Kind, g.Options = tunnel.MaintCHDropDetached, map[string]string{"parts": "all_1_1_0"}
	big.detached = map[string]string{"all_1_1_0": "attaching"}
	if why := chMaintRefusal(g, big); !strings.Contains(why, "being attached") {
		t.Fatalf("a part being attached: %q", why)
	}
}
