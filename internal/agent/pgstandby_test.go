package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// On a real standby and its primary: the delay is set by a reload and read
// back as in force, pause and resume change what replay does, and every one
// of them refuses the primary, where a pause or a delay means nothing and an
// ALTER SYSTEM would be a change nobody asked for. The standby test needs
// ARGUS_TEST_PG_STANDBY_DSN, a superuser on a streaming standby of
// ARGUS_TEST_PG_SUPER_DSN.
func TestPGStandbyDelayAndPause(t *testing.T) {
	primaryDSN, standbyDSN := os.Getenv("ARGUS_TEST_PG_SUPER_DSN"), os.Getenv("ARGUS_TEST_PG_STANDBY_DSN")
	if primaryDSN == "" || standbyDSN == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN and ARGUS_TEST_PG_STANDBY_DSN are not both set")
	}
	ctx := context.Background()
	primary, err := pgConnect(ctx, primaryDSN)
	if err != nil {
		t.Fatal(err)
	}
	// Closed after the cleanups below, which use both.
	t.Cleanup(func() { primary.Close(context.Background()) })
	standby, err := pgConnect(ctx, standbyDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { standby.Close(context.Background()) })
	r := tunnel.PGReplica{Name: "t_standby"}
	on := func(conn any, op string, delay int) (tunnel.PGReplicaReplay, PGAdminResult) {
		t.Helper()
		r.ApplyDelayS = delay
		c := standby
		if conn == "primary" {
			c = primary
		}
		res := RunPGAdmin(ctx, c, PGAdminRequest{Op: op, Database: "postgres", Replica: &r})
		var out tunnel.PGReplicaReplay
		if res.OK {
			if err := json.Unmarshal(res.Data, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out, res
	}
	t.Cleanup(func() {
		on("standby", "replica-resume", 0)
		on("standby", "replica-delay", 0)
	})

	// The primary refuses each change, and says why.
	for _, op := range []string{"replica-delay", "replica-pause", "replica-resume"} {
		if _, res := on("primary", op, 60); res.OK || !strings.Contains(res.Error, "not a standby") {
			t.Fatalf("%s on the primary: %+v", op, res)
		}
	}
	if got, res := on("primary", "replica-replay", 0); !res.OK || got.InRecovery {
		t.Fatalf("replay on the primary: %+v %+v", got, res)
	}

	// A delay is in force when it answers, not merely written.
	got, res := on("standby", "replica-delay", 3600)
	if !res.OK || !got.InRecovery || got.ApplyDelayS != 3600 {
		t.Fatalf("delay: %+v %+v", got, res)
	}
	if _, res := on("standby", "replica-delay", tunnel.MaxApplyDelayS+1); res.OK {
		t.Fatal("a delay over a week was set")
	}

	// Paused, the standby keeps what it shows; a table made on the primary
	// arrives as WAL but is not applied, and is applied once resumed.
	if got, res = on("standby", "replica-delay", 0); !res.OK || got.ApplyDelayS != 0 {
		t.Fatalf("no delay: %+v %+v", got, res)
	}
	if got, res = on("standby", "replica-pause", 0); !res.OK || !got.Paused {
		t.Fatalf("pause: %+v %+v", got, res)
	}
	probe := fmt.Sprintf("argus_standby_probe_%d", time.Now().UnixNano())
	if err := pgRun(ctx, primary, `CREATE TABLE `+probe+` (id int)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pgRun(context.Background(), primary, `DROP TABLE IF EXISTS `+probe) })
	seen := func() bool {
		v, err := row(ctx, standby, `SELECT to_regclass($1) IS NOT NULL`, "public."+probe)
		if err != nil {
			t.Fatal(err)
		}
		return string(v[0]) == "t"
	}
	time.Sleep(time.Second)
	if seen() {
		t.Fatal("a paused standby applied a change")
	}
	if got, res = on("standby", "replica-resume", 0); !res.OK || got.Paused {
		t.Fatalf("resume: %+v %+v", got, res)
	}
	for deadline := time.Now().Add(10 * time.Second); !seen(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the change never reached the standby after resuming")
		}
	}
	if got, res = on("standby", "replica-replay", 0); !res.OK || got.ReplayedAt == "" || got.ReplayedLSN == "" {
		t.Fatalf("replay: %+v %+v", got, res)
	}
}
