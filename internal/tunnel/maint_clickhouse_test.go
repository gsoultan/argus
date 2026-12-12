package tunnel

import (
	"strconv"
	"strings"
	"testing"
)

func TestCHMaintText(t *testing.T) {
	tbl := MaintTarget{Schema: "logs", Table: "events"}
	p := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintCHOptimize, tbl, p("partition", "202401"), "OPTIMIZE TABLE `logs`.`events` PARTITION ID '202401'", ""},
		{MaintCHOptimizeFinal, tbl, nil, "OPTIMIZE TABLE `logs`.`events` FINAL", ""},
		{MaintCHOptimizeFinal, tbl, p("partition", "all"), "OPTIMIZE TABLE `logs`.`events` PARTITION ID 'all' FINAL", ""},
		{MaintCHMaterializeTTL, tbl, nil, "ALTER TABLE `logs`.`events` MATERIALIZE TTL", ""},
		{MaintCHMaterializeTTL, tbl, p("partition", "-1"), "ALTER TABLE `logs`.`events` MATERIALIZE TTL IN PARTITION ID '-1'", ""},
		{MaintCHKillMutation, tbl, p("mutation", "mutation_12.txt"),
			"KILL MUTATION WHERE database = 'logs' AND table = 'events' AND mutation_id = 'mutation_12.txt'", ""},
		{MaintCHDropDetached, tbl, p("parts", "broken-on-start_all_1_1_0, ignored_all_2_2_0,broken-on-start_all_1_1_0"),
			"ALTER TABLE `logs`.`events` DROP DETACHED PART 'broken-on-start_all_1_1_0' SETTINGS allow_drop_detached = 1\n" +
				"ALTER TABLE `logs`.`events` DROP DETACHED PART 'ignored_all_2_2_0' SETTINGS allow_drop_detached = 1", ""},
		// A table name that would end the identifier is escaped, never run.
		{MaintCHOptimizeFinal, MaintTarget{Schema: "logs", Table: "a` ; DROP TABLE x; --"}, nil,
			"OPTIMIZE TABLE `logs`.`a\\` ; DROP TABLE x; --` FINAL", ""},
		// Options that reach a literal are patterns, so nothing ends the
		// quote either.
		{MaintCHOptimize, tbl, p("partition", "x' OR 1"), "", "not a partition ID"},
		{MaintCHKillMutation, tbl, p("mutation", "m'"), "", "not a mutation ID"},
		{MaintCHDropDetached, tbl, p("parts", "../../etc"), "", "not a detached part"},
		{MaintCHDropDetached, tbl, p("parts", " , "), "", "name the detached parts"},
		{MaintCHDropDetached, tbl, p("parts", manyParts(MaintCHDetachedMax+1)), "", "at most 100"},
		{MaintCHOptimize, tbl, nil, "", "needs the partition's ID"},
		{MaintCHKillMutation, tbl, nil, "", "needs the mutation's ID"},
		{MaintCHOptimize, tbl, p("partition", "1", "final", "on"), "", "takes no final option"},
		{MaintCHOptimizeFinal, MaintTarget{Schema: "logs", Table: "events", Index: "i"}, nil, "", "not an index"},
		{MaintCHOptimizeFinal, MaintTarget{Schema: "logs"}, nil, "", "name the table"},
		{MaintCHOptimizeFinal, MaintTarget{Table: "events"}, nil, "", "name the database"},
		{MaintCHOptimizeFinal, MaintTarget{Schema: "system", Table: "query_log"}, nil, "", "not a database"},
		{MaintCHOptimizeFinal, MaintTarget{Schema: "logs", Table: "a\nb"}, nil, "", "not a table name"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %v %v: error %v, want one saying %q", c.kind, c.t, c.opts, err, c.err)
		case c.err == "" && err != nil:
			t.Errorf("%s %v %v: %v", c.kind, c.t, c.opts, err)
		case got != c.want:
			t.Errorf("%s %v %v:\n got %q\nwant %q", c.kind, c.t, c.opts, got, c.want)
		}
	}
	// The detached parts go one statement at a time.
	text, _ := MaintText(MaintCHDropDetached, tbl, p("parts", "a_1,b_2"))
	if n := len(MaintStatements(text)); n != 2 {
		t.Fatalf("%d statements, want 2", n)
	}
}

func TestCHMaintWeightAndGrant(t *testing.T) {
	for kind, want := range map[string]string{
		MaintCHOptimize: MaintHeavy, MaintCHMaterializeTTL: MaintHeavy, MaintCHOptimizeFinal: MaintLocks,
		MaintCHKillMutation: MaintDrops, MaintCHDropDetached: MaintDrops,
	} {
		if got := MaintWeight(kind); got != want {
			t.Errorf("%s: weight %q, want %q", kind, got, want)
		}
		if MaintEngine(kind) != EngineClickHouse {
			t.Errorf("%s: engine %q", kind, MaintEngine(kind))
		}
	}
	g := &GrantMaint{RunID: "0b3f5c1e-0000-4000-8000-000000000001", Kind: MaintCHOptimize,
		Target: MaintTarget{Schema: "logs", Table: "events"}, Options: map[string]string{"partition": "all"}}
	if err := g.Validate(EngineClickHouse); err != nil {
		t.Fatal(err)
	}
	if err := g.Validate(EngineMySQL); err == nil {
		t.Fatal("a ClickHouse kind was granted on MySQL")
	}
	for _, job := range []string{BackupJobMaint, BackupJobMaintSurvey} {
		b := &GrantBackup{Job: job, Engine: EngineClickHouse, Host: "127.0.0.1", Port: 9000, Name: "logs"}
		if job == BackupJobMaint {
			b.Maint = g
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("%s: %v", job, err)
		}
	}
	for _, r := range []string{"broken", "broken-on-start", "ignored", "unexpected"} {
		if !CHDetachedDroppable(r) {
			t.Errorf("%s: not droppable", r)
		}
	}
	// A part a person detached is theirs: nothing offers to drop it.
	for _, r := range []string{"", "attaching"} {
		if CHDetachedDroppable(r) {
			t.Errorf("%q: droppable", r)
		}
	}
}

func manyParts(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = "all_" + strconv.Itoa(i) + "_" + strconv.Itoa(i) + "_0"
	}
	return strings.Join(out, ",")
}
