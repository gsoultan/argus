package control

import (
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The Due rules, one situation each. What each case guards is in its name:
// most are a rule firing, and as many are a rule staying quiet, because a
// Due list that cries wolf is one nobody reads.
func TestMaintDue(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	base := func() *tunnel.PGMaintSurvey {
		return &tunnel.PGMaintSurvey{VersionNum: 160000, BlockSize: 8192, FreezeMaxAge: 200_000_000,
			DatabaseXIDAge: 10_000_000, AutovacuumOn: true, DataFreeBytes: 100 << 30}
	}
	table := func(name string) tunnel.PGMaintTable {
		return tunnel.PGMaintTable{Schema: "public", Name: name, Live: 1_000_000, Dead: 1000, ModSinceAnalyze: 100,
			TotalBytes: 200 << 20, HeapBytes: 150 << 20, Pages: 19200, Tuples: 1_000_000, RowWidth: 100,
			XIDAge: 5_000_000, LastAutovacuum: ago(time.Hour), LastAutoanalyze: ago(time.Hour)}
	}

	cases := []struct {
		name string
		edit func(s *tunnel.PGMaintSurvey)
		// want is the rule and action kind of each item, in order; "" for
		// an item with no run.
		want []string
		// says is text the first item must carry.
		says string
	}{
		{name: "a healthy database is due nothing", edit: func(s *tunnel.PGMaintSurvey) {
			s.Tables = []tunnel.PGMaintTable{table("orders")}
		}},
		{name: "a standby is due nothing: maintenance runs on the primary", edit: func(s *tunnel.PGMaintSurvey) {
			s.InRecovery = true
			s.AutovacuumOn = false
		}},
		{name: "autovacuum off", edit: func(s *tunnel.PGMaintSurvey) { s.AutovacuumOn = false },
			want: []string{"autovacuum-off "}, says: "Tuning"},
		{name: "dead rows over a fifth of the live ones", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("orders")
			tb.Dead = 300_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"dead-rows pg.vacuum"}, says: "300,000 dead rows"},
		{name: "a small table made mostly of dead rows counts", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("tiny")
			tb.Live, tb.Dead = 100, 12_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"dead-rows pg.vacuum"}},
		{name: "dead rows below the floor stay quiet", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("tiny")
			tb.Live, tb.Dead = 100, 9000
			s.Tables = []tunnel.PGMaintTable{tb}
		}},
		{name: "a long transaction is named beside the dead rows it keeps", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("orders")
			tb.Dead = 500_000
			s.Tables = []tunnel.PGMaintTable{tb}
			s.Holders = []tunnel.PGMaintHolder{{PID: 777, User: "report", State: "idle in transaction", AgeS: 3 * 3600}}
		}, want: []string{"holder ", "dead-rows pg.vacuum"}, says: "3 h 0 min"},
		{name: "a short transaction is not a holder", edit: func(s *tunnel.PGMaintSurvey) {
			s.Holders = []tunnel.PGMaintHolder{{PID: 777, User: "app", State: "active", AgeS: 600}}
		}},
		{name: "a big table with dead rows is also offered sooner autovacuum", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("events")
			tb.Live, tb.Dead = 50_000_000, 20_000_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"dead-rows pg.vacuum"}},
		{name: "never analyzed", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("orders")
			tb.LastAnalyze, tb.LastAutoanalyze = nil, nil
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"stale-stats pg.analyze"}, says: "Never analyzed"},
		{name: "half the rows changed since the last analyze", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("orders")
			tb.ModSinceAnalyze = 600_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"stale-stats pg.analyze"}, says: "600,000 of its 1.0 million rows"},
		{name: "a table past freeze age is due a freeze", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("ledger")
			tb.XIDAge = 250_000_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"wraparound pg.freeze"}, says: "250 million"},
		{name: "past 1.2 billion it is high", edit: func(s *tunnel.PGMaintSurvey) {
			tb := table("ledger")
			tb.XIDAge = 1_300_000_000
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"wraparound pg.freeze"}, says: "1.30 billion"},
		{name: "an invalid index is offered for dropping and rebuilding", edit: func(s *tunnel.PGMaintSurvey) {
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "orders", Name: "orders_email_key", Bytes: 1 << 20, Valid: false, Method: "btree"}}
		}, want: []string{"invalid-index pg.drop_invalid"}, says: "failed"},
		{name: "a cancelled rebuild's copy is offered for dropping only", edit: func(s *tunnel.PGMaintSurvey) {
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "orders", Name: "orders_pkey_ccnew1", Bytes: 1 << 20, Valid: false, Method: "btree"}}
		}, want: []string{"invalid-index pg.drop_invalid"}, says: "REINDEX CONCURRENTLY"},
		{name: "a bloated btree is due a rebuild, as an estimate", edit: func(s *tunnel.PGMaintSurvey) {
			// 1M tuples of an 8-byte key fill about 2,700 pages; it has 20,000.
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "orders", Name: "orders_pkey", Pages: 20000,
				Bytes: 20000 * 8192, Tuples: 1_000_000, Valid: true, Primary: true, Method: "btree", KeyWidth: 8}}
		}, want: []string{"index-bloat pg.reindex"}, says: "estimated"},
		{name: "a tight btree is not", edit: func(s *tunnel.PGMaintSurvey) {
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "orders", Name: "orders_pkey", Pages: 3000,
				Bytes: 3000 * 8192, Tuples: 1_000_000, Valid: true, Method: "btree", KeyWidth: 8}}
		}},
		{name: "a small bloated index is not worth a rebuild", edit: func(s *tunnel.PGMaintSurvey) {
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "orders", Name: "orders_pkey", Pages: 2000,
				Bytes: 2000 * 8192, Tuples: 10_000, Valid: true, Method: "btree", KeyWidth: 8}}
		}},
		{name: "a gin index has no estimate, so no claim", edit: func(s *tunnel.PGMaintSurvey) {
			s.Indexes = []tunnel.PGMaintIndex{{Schema: "public", Table: "docs", Name: "docs_body", Pages: 200000,
				Bytes: 200000 * 8192, Tuples: 10, Valid: true, Method: "gin", KeyWidth: 8}}
		}},
		{name: "a half-empty big table is offered VACUUM FULL", edit: func(s *tunnel.PGMaintSurvey) {
			// 1M rows of 100 bytes fill about 16,000 pages; it has 400,000 (3 GB).
			tb := table("events")
			tb.Pages, tb.HeapBytes, tb.TotalBytes = 400_000, 400_000*8192, 400_000*8192
			s.Tables = []tunnel.PGMaintTable{tb}
		}, want: []string{"table-bloat pg.vacuum_full"}, says: "empty space"},
		{name: "a sequence 85% used is medium and has no run", edit: func(s *tunnel.PGMaintSurvey) {
			s.Sequences = []tunnel.PGMaintSequence{{Schema: "public", Name: "orders_id_seq", Last: 1_825_361_100, Max: 2_147_483_647,
				Column: "public.orders.id", ColumnType: "integer"}}
		}, want: []string{"sequence "}, says: "integer"},
		{name: "high comes before medium before low", edit: func(s *tunnel.PGMaintSurvey) {
			a, b, c := table("a"), table("b"), table("c")
			a.LastAnalyze, a.LastAutoanalyze = nil, nil
			b.Dead = 300_000
			c.XIDAge = 1_500_000_000
			s.Tables = []tunnel.PGMaintTable{a, b, c}
		}, want: []string{"wraparound pg.freeze", "dead-rows pg.vacuum", "stale-stats pg.analyze"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := base()
			c.edit(s)
			due := maintDue(s, now)
			var got []string
			for _, d := range due {
				k := ""
				if d.Action != nil {
					k = d.Action.Kind
					if _, err := tunnel.MaintText(k, d.Action.Target, d.Action.Options); err != nil {
						t.Errorf("%s offers a run that would be refused: %v", d.ID, err)
					}
				}
				for _, al := range d.Also {
					if _, err := tunnel.MaintText(al.Kind, al.Target, al.Options); err != nil {
						t.Errorf("%s offers a run that would be refused: %v", d.ID, err)
					}
				}
				got = append(got, d.Rule+" "+k)
			}
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Fatalf("got %q, want %q", got, c.want)
			}
			if c.says != "" {
				all := due[0].Title + " " + due[0].Why + " " + strings.Join(due[0].Evidence, " ")
				if !strings.Contains(all, c.says) {
					t.Fatalf("%q does not say %q", all, c.says)
				}
			}
		})
	}
}

// The details the console leans on: the alternative run for a big table,
// a rebuilt copy left by REINDEX CONCURRENTLY is not offered a rebuild of
// its own, and severities.
func TestMaintDueDetails(t *testing.T) {
	now := time.Now()
	s := &tunnel.PGMaintSurvey{BlockSize: 8192, FreezeMaxAge: 200_000_000, AutovacuumOn: true,
		Tables: []tunnel.PGMaintTable{{Schema: "public", Name: "events", Live: 50_000_000, Dead: 60_000_000, Pages: 100,
			LastAutovacuum: &now}},
		Indexes: []tunnel.PGMaintIndex{
			{Schema: "public", Table: "orders", Name: "orders_pkey_ccnew", Method: "btree"},
			{Schema: "public", Table: "orders", Name: "orders_email_key", Method: "btree"},
		}}
	due := maintDue(s, now)
	if len(due) != 3 {
		t.Fatalf("due: %+v", due)
	}
	dead := due[0]
	if dead.Rule != "dead-rows" || dead.Severity != "high" || len(dead.Also) != 1 || dead.Also[0].Kind != tunnel.MaintPGAutovacuum ||
		dead.Also[0].Options["autovacuum_vacuum_scale_factor"] != "0.02" || dead.Also[0].Weight != tunnel.MaintLight {
		t.Fatalf("dead rows: %+v", dead)
	}
	if ccnew := due[1]; ccnew.ID != "invalid:public.orders_pkey_ccnew" || len(ccnew.Also) != 0 {
		t.Fatalf("a rebuild's copy: %+v", ccnew)
	}
	if failed := due[2]; len(failed.Also) != 1 || failed.Also[0].Kind != tunnel.MaintPGReindex {
		t.Fatalf("a failed build: %+v", failed)
	}
	// A table whose autovacuum is already tuned is not offered it again.
	s.Tables[0].Options = []string{"autovacuum_vacuum_scale_factor=0.05"}
	if d := maintDue(s, now)[0]; len(d.Also) != 0 {
		t.Fatalf("tuned already: %+v", d.Also)
	}
}
