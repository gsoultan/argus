//go:build !windows

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MongoDB maintenance against a real server: ARGUS_TEST_MONGODB_PORT and
ARGUS_TEST_MONGODB_ADMIN as for the mongodb service's tests
(mongodb_test.go). On a standalone server it checks validate, compact, the
rebuild and the survey; the rolling compact and the step down need a
replica set with two secondaries, and skip without one.
*/

func TestMongoMaintenance(t *testing.T) {
	m := startMongo(t)
	ctx := context.Background()
	db := m.c.Database(m.db)
	admin := m.c.Database("admin")

	// The test writes through its member, so it waits for that to be the
	// primary again after an earlier run stepped it down.
	writable := false
	for range 120 {
		var hello struct {
			Writable bool `bson:"isWritablePrimary"`
		}
		if admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello) == nil && hello.Writable {
			writable = true
			break
		}
		time.Sleep(time.Second)
	}
	if !writable {
		t.Skip("the test's member is not the primary")
	}

	// The TTL monitor off, so the expired documents stay for the survey to
	// count; on again at the end.
	_ = admin.RunCommand(ctx, bson.D{{Key: "setParameter", Value: 1}, {Key: "ttlMonitorEnabled", Value: false}}).Err()
	t.Cleanup(func() {
		_ = m.c.Database("admin").RunCommand(context.Background(), bson.D{{Key: "setParameter", Value: 1}, {Key: "ttlMonitorEnabled", Value: true}}).Err()
	})

	// A collection big enough to hold free space once most of it is
	// deleted, with a TTL index whose documents expired an hour ago.
	// Every member has every write before the next step, so the sizes a
	// rolling compact measures on the secondaries are of the same data.
	members := 1
	var rs struct {
		Members []bson.Raw `bson:"members"`
	}
	if admin.RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}).Decode(&rs) == nil {
		members = len(rs.Members)
	}
	orders := db.Collection("orders", options.Collection().SetWriteConcern(&writeconcern.WriteConcern{W: members}))
	past := time.Now().Add(-time.Hour)
	for b := range 8 {
		docs := make([]any, 0, 25000)
		for i := range 25000 {
			docs = append(docs, bson.D{{Key: "n", Value: b*25000 + i}, {Key: "status", Value: []string{"new", "paid", "sent"}[i%3]},
				{Key: "note", Value: strings.Repeat("n", 300)}, {Key: "exp", Value: past}})
		}
		if _, err := orders.InsertMany(ctx, docs); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := orders.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "status", Value: 1}, {Key: "n", Value: 1}}, Options: options.Index().SetName("status_n")},
		{Keys: bson.D{{Key: "exp", Value: 1}}, Options: options.Index().SetName("exp_ttl").SetExpireAfterSeconds(0)},
		{Keys: bson.D{{Key: "n", Value: 1}}, Options: options.Index().SetName("n_unique").SetUnique(true)},
	}); err != nil {
		t.Fatal(err)
	}
	// Three of every four deleted, between two checkpoints, so the space
	// they took shows as free.
	_ = admin.RunCommand(ctx, bson.D{{Key: "fsync", Value: 1}}).Err()
	if _, err := orders.DeleteMany(ctx, bson.D{{Key: "$expr", Value: bson.D{{Key: "$ne", Value: bson.A{bson.D{{Key: "$mod", Value: bson.A{"$n", 4}}}, 0}}}}}); err != nil {
		t.Fatal(err)
	}
	// A checkpoint, so the deleted space shows as free.
	_ = admin.RunCommand(ctx, bson.D{{Key: "fsync", Value: 1}}).Err()

	dir := t.TempDir()
	svc, pub, key := newBackupService(t, "postgres://x@/x", dir)
	grant := func(job string) tunnel.Grant {
		g := backupGrant(job, "127.0.0.1", m.port, m.db)
		g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineMongoDB, "", m.admin
		return g
	}
	target := tunnel.MaintTarget{Schema: m.db, Table: "orders"}
	run := func(kind string, target tunnel.MaintTarget, during func(*backupHarness)) *backupHarness {
		t.Helper()
		g := grant(tunnel.BackupJobMaint)
		g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Target: target}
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

	// The survey sees the collection, its free space, its indexes and the
	// expired documents the TTL monitor left.
	h := runJob(t, svc, pub, key, grant(tunnel.BackupJobMaintSurvey), nil)
	if !h.result.OK || h.result.MoMaintSurvey == nil {
		t.Fatalf("survey: %s %s", h.answer.Error, h.result.Error)
	}
	s := h.result.MoMaintSurvey
	if s.Database != m.db || s.TTLMonitor || s.DatabaseBytes <= 0 || s.Version == "" {
		t.Fatalf("survey head: %+v", s)
	}
	var o *tunnel.MoMaintCollection
	for i := range s.Collections {
		if s.Collections[i].Name == "orders" {
			o = &s.Collections[i]
		}
	}
	if o == nil || o.Count != 50000 || o.StorageBytes <= 0 || o.IndexBytes <= 0 || len(o.Indexes) != 3 || len(o.TTL) != 1 {
		t.Fatalf("survey collection: %+v", o)
	}
	if ttl := o.TTL[0]; ttl.Index != "exp_ttl" || ttl.Field != "exp" || ttl.Expired != tunnel.MoMaintTTLCount {
		t.Fatalf("survey TTL: %+v", ttl)
	}
	if o.FreeBytes <= 0 {
		t.Fatalf("no free space measured after the delete: %+v", o)
	}

	// Validate, and clearing the plan cache.
	ok(run(tunnel.MaintMoValidate, target, nil), "validate")
	ok(run(tunnel.MaintMoPlanCacheClear, target, nil), "plan cache clear")

	// An index is rebuilt from its own definition; a cancel after the drop
	// does not stop the build, which would leave the collection without
	// it. A unique index is refused.
	h = run(tunnel.MaintMoRebuildIndex, tunnel.MaintTarget{Schema: m.db, Table: "orders", Index: "status_n"}, func(h *backupHarness) {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if !hasIndex(t, orders, "status_n") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	ok(h, "rebuild")
	if h.result.Maint.Cancelled || !hasIndex(t, orders, "status_n") || h.result.Maint.BytesAfter <= 0 {
		t.Fatalf("rebuild: %+v %+v", h.result, h.result.Maint)
	}
	refused(run(tunnel.MaintMoRebuildIndex, tunnel.MaintTarget{Schema: m.db, Table: "orders", Index: "n_unique"}, nil), "rebuild unique", "unique")
	if !hasIndex(t, orders, "n_unique") {
		t.Fatal("the refused rebuild dropped the unique index")
	}
	refused(run(tunnel.MaintMoRebuildIndex, tunnel.MaintTarget{Schema: m.db, Table: "orders", Index: "gone"}, nil), "rebuild missing", "no index")

	// Another database's collection, and one that has gone, are refused.
	refused(run(tunnel.MaintMoValidate, tunnel.MaintTarget{Schema: "elsewhere", Table: "orders"}, nil), "other database", "this grant is for")
	refused(run(tunnel.MaintMoValidate, tunnel.MaintTarget{Schema: m.db, Table: "gone"}, nil), "missing", "not a collection")

	if members == 1 {
		// A standalone server is compacted in place; there is no primary to
		// step down.
		h = run(tunnel.MaintMoCompact, target, nil)
		ok(h, "compact")
		refused(run(tunnel.MaintMoCompactPrimary, target, nil), "compact primary", "standalone")
		return
	}
	if members < 3 {
		t.Skip("the rolling compact needs a replica set with two secondaries")
	}

	// The rolling compact works through every secondary and leaves the
	// primary as it was.
	primaryBefore := helloPrimary(t, m.c)
	h = run(tunnel.MaintMoCompact, target, nil)
	ok(h, "compact")
	if h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 || h.result.Maint.BytesAfter > h.result.Maint.BytesBefore {
		t.Fatalf("compact measured %d → %d", h.result.Maint.BytesBefore, h.result.Maint.BytesAfter)
	}
	if p := helloPrimary(t, m.c); p != primaryBefore {
		t.Fatalf("the rolling compact moved the primary from %s to %s", primaryBefore, p)
	}

	// The primary's turn: it steps down, another member is elected, and it
	// is compacted as a secondary.
	h = run(tunnel.MaintMoCompactPrimary, target, nil)
	ok(h, "compact primary")
	if p := helloPrimary(t, m.c); p == primaryBefore || p == "" {
		t.Fatalf("the primary did not step down: still %s", p)
	}
	// Runs still find the primary through a member that is not it.
	ok(run(tunnel.MaintMoValidate, target, nil), "validate on the new primary")
}

func hasIndex(t *testing.T, c *mongo.Collection, name string) bool {
	t.Helper()
	specs, err := c.Indexes().ListSpecifications(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}

func helloPrimary(t *testing.T, c *mongo.Client) string {
	t.Helper()
	var hello struct {
		Primary string `bson:"primary"`
	}
	for range 30 {
		if c.Database("admin").RunCommand(context.Background(), bson.D{{Key: "hello", Value: 1}}).Decode(&hello) == nil && hello.Primary != "" {
			return hello.Primary
		}
		time.Sleep(time.Second)
	}
	return hello.Primary
}

func TestMoValidateAnswer(t *testing.T) {
	good, _ := bson.Marshal(bson.D{{Key: "valid", Value: true}, {Key: "warnings", Value: bson.A{"not checkpointed"}}})
	if err := moValidateAnswer(good); err != nil {
		t.Fatal(err)
	}
	bad, _ := bson.Marshal(bson.D{{Key: "valid", Value: false}, {Key: "errors", Value: bson.A{"index n_1 has 3 missing entries"}},
		{Key: "missingIndexEntries", Value: bson.A{bson.D{}, bson.D{}, bson.D{}}}})
	if err := moValidateAnswer(bad); err == nil || !strings.Contains(err.Error(), "damaged") || !strings.Contains(err.Error(), "3 missingIndexEntries") {
		t.Fatalf("a damaged collection: %v", err)
	}
	g := tunnel.GrantMaint{Kind: tunnel.MaintMoCompact, Target: tunnel.MaintTarget{Schema: "shop", Table: "orders"}}
	one := moMaintHead{replicaSet: "rs0", primary: "a:1", members: []moMember{{name: "a:1", state: 1, healthy: true}}}
	if why := moMaintRefusal(g, "shop", one); !strings.Contains(why, "no healthy secondary") {
		t.Fatalf("a one-member set: %q", why)
	}
	g.Kind = tunnel.MaintMoCompactPrimary
	if why := moMaintRefusal(g, "shop", moMaintHead{}); !strings.Contains(why, "standalone") {
		t.Fatalf("step down on a standalone server: %q", why)
	}
	behind := one
	behind.members = append(behind.members, moMember{name: "b:1", state: 2, healthy: true, lag: time.Minute})
	if why := moMaintRefusal(g, "shop", behind); !strings.Contains(why, "within 10 seconds") {
		t.Fatalf("step down with only a lagging secondary: %q", why)
	}
	if why := moMaintRefusal(g, "shop", moMaintHead{replicaSet: "rs0"}); !strings.Contains(why, "no primary") {
		t.Fatalf("no primary: %q", why)
	}
}
