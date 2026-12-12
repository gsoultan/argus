package tunnel

import (
	"strings"
	"testing"
)

func TestMyMaintText(t *testing.T) {
	tbl := MaintTarget{Schema: "shop", Table: "orders"}
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintMyAnalyze, tbl, nil, "ANALYZE TABLE `shop`.`orders`", ""},
		// Local keeps a replica's statistics its own.
		{MaintMyAnalyze, tbl, map[string]string{"local": "on"}, "ANALYZE NO_WRITE_TO_BINLOG TABLE `shop`.`orders`", ""},
		{MaintMyAnalyze, tbl, map[string]string{"persistent": "on"}, "ANALYZE TABLE `shop`.`orders` PERSISTENT FOR ALL", ""},
		{MaintMyAnalyze, tbl, map[string]string{"local": "yes"}, "", `"on" or left out`},
		{MaintMyHistogram, tbl, map[string]string{"columns": "status, created_at"},
			"ANALYZE TABLE `shop`.`orders` UPDATE HISTOGRAM ON `status`, `created_at` WITH 100 BUCKETS", ""},
		{MaintMyHistogram, tbl, map[string]string{"columns": "status", "buckets": "32", "local": "on"},
			"ANALYZE NO_WRITE_TO_BINLOG TABLE `shop`.`orders` UPDATE HISTOGRAM ON `status` WITH 32 BUCKETS", ""},
		{MaintMyHistogram, tbl, nil, "", "name the columns"},
		{MaintMyHistogram, tbl, map[string]string{"columns": "a,a"}, "", "named twice"},
		{MaintMyHistogram, tbl, map[string]string{"columns": "a", "buckets": "2000"}, "", "1 to 1024"},
		{MaintMyOptimize, tbl, nil, "OPTIMIZE TABLE `shop`.`orders`", ""},
		{MaintMyOptimize, tbl, map[string]string{"local": "on"}, "OPTIMIZE NO_WRITE_TO_BINLOG TABLE `shop`.`orders`", ""},
		{MaintMyRebuildOffline, tbl, nil, "ALTER TABLE `shop`.`orders` FORCE, ALGORITHM = COPY", ""},
		// An ALTER is always replicated: there is no local rebuild.
		{MaintMyRebuildOffline, tbl, map[string]string{"local": "on"}, "", "takes no local option"},
		{MaintMyCheck, tbl, nil, "CHECK TABLE `shop`.`orders`", ""},
		{MaintMyCheck, tbl, map[string]string{"mode": "extended"}, "CHECK TABLE `shop`.`orders` EXTENDED", ""},
		{MaintMyCheck, tbl, map[string]string{"mode": "fast; DROP TABLE x"}, "", "quick"},
		{MaintMyAnalyze, MaintTarget{Schema: "shop"}, nil, "", "name the table"},
		{MaintMyAnalyze, MaintTarget{Table: "orders"}, nil, "", "name the database"},
		{MaintMyAnalyze, MaintTarget{Schema: "shop", Table: "orders", Index: "PRIMARY"}, nil, "", "not an index"},
		// A name that would end the statement is quoted, never run.
		{MaintMyOptimize, MaintTarget{Schema: "shop", Table: "x`; DROP TABLE y; --"}, nil, "OPTIMIZE TABLE `shop`.`x``; DROP TABLE y; --`", ""},
		{MaintMyAnalyze, MaintTarget{Schema: "shop", Table: "t\n"}, nil, "", "not a table"},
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
}

func TestMyMaintWeightAndGrant(t *testing.T) {
	for kind, want := range map[string]string{
		MaintMyAnalyze: MaintLight, MaintMyHistogram: MaintLight, MaintMyOptimize: MaintHeavy,
		MaintMyRebuildOffline: MaintLocks, MaintMyCheck: MaintLocks,
	} {
		if got := MaintWeight(kind); got != want {
			t.Errorf("%s: weight %q, want %q", kind, got, want)
		}
		if MaintEngine(kind) != EngineMySQL {
			t.Errorf("%s: engine %q", kind, MaintEngine(kind))
		}
	}
	g := &GrantMaint{RunID: "0b3f5c1e-0000-4000-8000-000000000001", Kind: MaintMyOptimize, Target: MaintTarget{Schema: "shop", Table: "orders"}}
	if err := g.Validate(EngineMySQL); err != nil {
		t.Fatal(err)
	}
	if err := g.Validate(EngineMSSQL); err == nil {
		t.Fatal("a MySQL kind was granted on SQL Server")
	}
	b := &GrantBackup{Job: BackupJobMaintSurvey, Engine: EngineMySQL, Host: "127.0.0.1", Port: 3306, Name: "shop"}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if (MyMaintTable{Engine: "InnoDB", Fulltext: true}).OnlineOptimize() || !(MyMaintTable{Engine: "InnoDB"}).OnlineOptimize() ||
		(MyMaintTable{Engine: "MyISAM"}).OnlineOptimize() {
		t.Fatal("OnlineOptimize")
	}
}
