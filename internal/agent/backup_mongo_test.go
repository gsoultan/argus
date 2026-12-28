//go:build !windows

package agent

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MongoDB backups against a real server: ARGUS_TEST_MONGODB_PORT and
ARGUS_TEST_MONGODB_ADMIN as for the mongodb service's tests
(mongodb_test.go), and mongodump and mongorestore on the PATH. MongoDB
had no backups in Argus at all; these prove one is taken, read back,
restored into a new database and test-restored, with its collections,
indexes, views and time series collections.
*/

func TestMongoBackupRestoreVerifyAndTestRestore(t *testing.T) {
	m := startMongo(t)
	for _, tool := range []string{"mongodump", "mongorestore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	ctx := context.Background()
	db := m.c.Database(m.db)
	if _, err := db.Collection("items").InsertMany(ctx, []any{
		bson.D{{Key: "_id", Value: 1}, {Key: "name", Value: "one"}},
		bson.D{{Key: "_id", Value: 2}, {Key: "name", Value: "two"}},
		bson.D{{Key: "_id", Value: 3}, {Key: "name", Value: "three"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("items").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "name", Value: 1}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("empty").InsertOne(ctx, bson.D{{Key: "x", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("empty").DeleteMany(ctx, bson.D{}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateView(ctx, "named", "items", bson.A{bson.D{{Key: "$project", Value: bson.D{{Key: "name", Value: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCollection(ctx, "readings", options.CreateCollection().SetTimeSeriesOptions(
		options.TimeSeries().SetTimeField("t"))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("readings").InsertOne(ctx, bson.D{{Key: "t", Value: time.Now()}, {Key: "v", Value: 1}}); err != nil {
		t.Fatal(err)
	}

	svc, pub, key := newBackupService(t, "postgres://x@/x", t.TempDir())
	there := func(n string) bool {
		names, _ := m.c.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: n}})
		return len(names) > 0
	}
	r := &engineRun{t: t, svc: svc, pub: pub, key: key,
		grant: func(job string) tunnel.Grant {
			g := backupGrant(job, "127.0.0.1", m.port, m.db)
			g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineMongoDB, "", m.admin
			return g
		},
		there: there}
	r.dump()

	// Read back to the end: items, empty and readings hold documents; the
	// view is metadata.
	r.verify("mongodump archive CRC-64", 3)

	// A test restore counts every collection of the copy exactly, reads the
	// live database's estimates, validates the copy and drops it.
	tr := r.testRestore("items", 3, nil)
	if !slices.Equal(tr.Expected, []string{"empty", "items", "readings"}) {
		t.Fatalf("the archive lists %v", tr.Expected)
	}
	if tr.Data.Indexes < 3 {
		t.Fatalf("the copy has %d indexes; items has its _id and name ones", tr.Data.Indexes)
	}
	r.integrity("validate")

	// Checks of one's own are SQL, which MongoDB does not run.
	g := r.keyed(tunnel.BackupJobTest)
	g.Backup.Test = &tunnel.GrantTest{Scratch: "argus_test_0000abcd", Source: "local"}
	g.Backup.Checks = []tunnel.TestCheck{{Name: "x", SQL: "SELECT 1"}}
	if h := runJob(t, svc, pub, key, g, nil); h.answer.OK {
		t.Fatal("a MongoDB test restore took checks of its own")
	}

	// A real restore, into a new database: the documents, the index, the
	// view and the time series collection all come back.
	newName := m.db + "_r"
	t.Cleanup(func() { _ = m.c.Database(newName).Drop(context.Background()) })
	g = r.keyed(tunnel.BackupJobRestore)
	g.Backup.Restore = &tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"}
	if h := runJob(t, svc, pub, key, g, nil); !h.answer.OK || !h.result.OK {
		t.Fatalf("restore: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	nd := m.c.Database(newName)
	if n, _ := nd.Collection("items").CountDocuments(ctx, bson.D{}); n != 3 {
		t.Fatalf("the restored items has %d documents", n)
	}
	if n, _ := nd.Collection("named").CountDocuments(ctx, bson.D{}); n != 3 {
		t.Fatalf("the restored view shows %d documents", n)
	}
	if n, _ := nd.Collection("readings").CountDocuments(ctx, bson.D{}); n != 1 {
		t.Fatalf("the restored time series has %d documents", n)
	}
	specs, _ := nd.Collection("items").Indexes().ListSpecifications(ctx)
	if len(specs) != 2 {
		t.Fatalf("the restored items has %d indexes", len(specs))
	}

	// Never over a database that is there.
	g = r.keyed(tunnel.BackupJobRestore)
	g.Backup.Restore = &tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"}
	if h := runJob(t, svc, pub, key, g, nil); h.result.OK || !strings.Contains(h.result.Error, "already has") {
		t.Fatalf("a restore over %s: %+v", newName, h.result)
	}
	if n, _ := nd.Collection("items").CountDocuments(ctx, bson.D{}); n != 3 {
		t.Fatalf("the refused restore changed %s: %d documents", newName, n)
	}

	// A database that is not there is said to be, not backed up empty.
	g = r.grant(tunnel.BackupJobDump)
	g.Backup.Name = m.db + "_none"
	g.Backup.Destination = tunnel.BackupDestServer
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	if h := runJob(t, svc, pub, key, g, nil); h.result.OK || !strings.Contains(h.result.Error, "no database called") {
		t.Fatalf("a backup of a missing database: %+v", h.result)
	}
}
