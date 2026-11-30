package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestWithConninfoKeepsThePassword(t *testing.T) {
	// As pg_basebackup -R writes it.
	in := `user=argus_repl_b password='p\'w d' channel_binding=prefer host=10.0.0.1 port=5432 sslmode=prefer application_name=b`
	got, err := withConninfo(in, map[string]string{"host": "10.0.0.2", "port": "5433"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseConninfo(got)
	if err != nil {
		t.Fatalf("%s: %v", got, err)
	}
	want := map[string]string{"user": "argus_repl_b", "password": "p'w d", "host": "10.0.0.2", "port": "5433", "application_name": "b"}
	have := map[string]string{}
	for _, kv := range c {
		have[kv[0]] = kv[1]
	}
	for k, v := range want {
		if have[k] != v {
			t.Fatalf("%s = %q in %s; want %q", k, have[k], got, v)
		}
	}
	if _, err := withConninfo("", map[string]string{"host": "x"}); err == nil {
		t.Fatal("rewrote a replica with no primary_conninfo")
	}
	if _, err := parseConninfo("host='unclosed"); err == nil {
		t.Fatal("read an unclosed quote")
	}
}

func TestGrantClusterValidate(t *testing.T) {
	now := time.Now()
	cases := []struct {
		g  tunnel.GrantCluster
		ok bool
	}{
		{tunnel.GrantCluster{Op: tunnel.ClusterProbe}, true},
		{tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: 3, LeaseUntil: now.Add(time.Minute)}, true},
		{tunnel.GrantCluster{Op: tunnel.ClusterLease, LeaseUntil: now.Add(time.Minute)}, false},
		// A lease far ahead would keep a cut-off primary writing for that long.
		{tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: 3, LeaseUntil: now.Add(time.Hour)}, false},
		{tunnel.GrantCluster{Op: tunnel.ClusterFence}, false},
		{tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: "10.0.0.2", PrimaryPort: 5432, Slot: "argus_replica_b"}, true},
		{tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: "10.0.0.2 host=evil", PrimaryPort: 5432, Slot: "argus_replica_b"}, false},
		{tunnel.GrantCluster{Op: tunnel.ClusterSlot, Slot: "pg_mine"}, false},
		{tunnel.GrantCluster{Op: "drop-everything"}, false},
	}
	for _, c := range cases {
		if err := c.g.Validate(now); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.g, err)
		}
	}
	if tunnel.FormatLSN(0x16B374D848) != "16/B374D848" {
		t.Fatal(tunnel.FormatLSN(0x16B374D848))
	}
	if n, err := tunnel.ParseLSN("16/B374D848"); err != nil || n != 0x16B374D848 {
		t.Fatal(n, err)
	}
}

// The guard, against a fake server.
func TestClusterGuard(t *testing.T) {
	type server struct {
		running, recovery bool
		streaming         int
	}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	run := func(s *server, c clusterLease, looks int) (stops int, fenced bool) {
		units := &pgUnits{unitOf: func(int) (string, error) { return "postgresql@16-main.service", nil },
			run: func(_ context.Context, verb, _ string) error {
				if verb == "stop" {
					stops++
					s.running = false
				}
				return nil
			}}
		admin := func(context.Context, PGAdminRequest) PGAdminResult {
			if !s.running {
				return PGAdminResult{Error: "no such file or directory"}
			}
			b, _ := json.Marshal(clusterProbeRow{PGClusterProbe: tunnel.PGClusterProbe{Running: true, InRecovery: s.recovery,
				Streaming: s.streaming}, Checkpointer: 42})
			return PGAdminResult{OK: true, Data: b}
		}
		l := newClusterLeases(t.TempDir(), admin, units, slog.New(slog.NewTextHandler(io.Discard, nil)))
		l.now = func() time.Time { return now }
		c.Port = 5432
		if err := l.write(c); err != nil {
			t.Fatal(err)
		}
		misses := 0
		for range looks {
			cur, _ := l.read(5432)
			misses = l.check(cur, misses)
		}
		got, _ := l.read(5432)
		return stops, got.Fenced
	}
	expired := clusterLease{Term: 3, Until: now.Add(-time.Minute)}

	if stops, _ := run(&server{running: true}, clusterLease{Term: 3, Until: now.Add(time.Minute)}, 5); stops != 0 {
		t.Fatal("stopped a primary whose lease runs")
	}
	// The control plane is away, but the replicas stream: no voter lost the
	// primary, so nothing can have been promoted.
	if stops, _ := run(&server{running: true, streaming: 1}, expired, 5); stops != 0 {
		t.Fatal("stopped a primary its replica streams from")
	}
	if stops, _ := run(&server{running: true, recovery: true}, expired, 5); stops != 0 {
		t.Fatal("stopped a replica")
	}
	// One look is a blip; guardMisses in a row is cut off.
	if stops, _ := run(&server{running: true}, expired, guardMisses-1); stops != 0 {
		t.Fatal("fenced before guardMisses looks")
	}
	stops, fenced := run(&server{running: true}, expired, guardMisses)
	if stops != 1 || !fenced {
		t.Fatalf("a primary alone past its lease: %d stops, fenced %v", stops, fenced)
	}
	// Fenced, then started again as a primary: stopped at the first look.
	if stops, _ := run(&server{running: true, streaming: 2}, clusterLease{Term: 3, Until: now.Add(time.Hour), Fenced: true, FencedTerm: 3}, 1); stops != 1 {
		t.Fatal("left a fenced primary running")
	}
}
