//go:build !windows

package agent

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The watch must see a change stream that waits for the next change (an
// idle cursor in $currentOp) by its app name and what it watches, read the
// oplog's window, and count the collections keeping pre-images. It needs a
// replica set: a standalone server has no change streams.
func TestMongoCDCStatus(t *testing.T) {
	m := startMongo(t)
	ctx := context.Background()
	a, err := readMongoAdmin(m.admin)
	if err != nil {
		t.Fatal(err)
	}
	var rs bson.M
	if err := m.c.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}).Decode(&rs); err != nil {
		t.Skip("MongoDB is not a replica set: ", err)
	}
	db := m.c.Database(m.db)
	if err := db.CreateCollection(ctx, "orders", options.CreateCollection().SetChangeStreamPreAndPostImages(bson.D{{Key: "enabled", Value: true}})); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("orders").InsertOne(ctx, bson.D{{Key: "n", Value: 1}}); err != nil {
		t.Fatal(err)
	}

	// A reader of its own, as Debezium would be.
	rc, err := mongo.Connect(options.Client().ApplyURI(mongoURI("127.0.0.1", m.port)).SetAppName("debezium-orders").
		SetAuth(options.Credential{Username: a.User, Password: a.Password, AuthSource: a.AuthSource}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Disconnect(ctx) }()
	cs, err := rc.Database(m.db).Collection("orders").Watch(ctx, mongo.Pipeline{}, options.ChangeStream().SetMaxAwaitTime(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// It waits for the next change in getMore, as a reader mostly does.
	wctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for cs.TryNext(wctx) || wctx.Err() == nil {
		}
	}()
	defer func() { stop(); <-done; _ = cs.Close(ctx) }()
	time.Sleep(300 * time.Millisecond)

	s := &mongoSession{host: "127.0.0.1", port: m.port, file: m.admin}
	c, err := s.adminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Disconnect(ctx) }()
	st := mongoCDCStatus(ctx, c)
	if len(st.Missing) > 0 {
		t.Fatalf("the administrator could not read: %v", st.Missing)
	}
	if st.ReplicaSet == "" || st.State != "PRIMARY" || st.Members < 1 {
		t.Fatalf("replica set not read: %+v", st)
	}
	if st.OplogMaxBytes <= 0 || st.OplogFirstAt == "" || st.OplogLastAt == "" {
		t.Fatalf("oplog not read: %+v", st)
	}
	if st.PreImages < 1 {
		t.Fatalf("pre-images on %d collections, want 1 or more", st.PreImages)
	}
	var found *tunnel.MongoCDCReader
	for i, r := range st.Readers {
		if r.App == "debezium-orders" {
			found = &st.Readers[i]
		}
	}
	if found == nil {
		t.Fatalf("the change stream was not seen: %+v", st.Readers)
	}
	if found.NS != m.db+".orders" || found.User != a.User || found.Client == "" {
		t.Fatalf("the change stream was not read whole: %+v", *found)
	}
}

func TestMongoStreamNS(t *testing.T) {
	for _, c := range []struct {
		ns    string
		whole bool
		want  string
	}{
		{"shop.orders", false, "shop.orders"},
		{"shop.$cmd.aggregate", false, "shop.*"},
		{"admin.$cmd.aggregate", true, "*"},
		{"shop", false, "shop.*"},
	} {
		if got := mongoStreamNS(c.ns, c.whole); got != c.want {
			t.Errorf("mongoStreamNS(%q, %v) = %q, want %q", c.ns, c.whole, got, c.want)
		}
	}
}
