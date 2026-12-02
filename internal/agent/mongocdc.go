package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch's half on MongoDB (tunnel/cdclog.go).

status reads the change streams open now ($currentOp, idle cursors
included, since a stream waiting for the next change is an idle cursor),
the oplog's size and the time it spans, the replica set, and the pre- and
post-images on every database. It runs as MongoDB's administrator from
the admin file, as giving people users does; $currentOp and the oplog need
clusterMonitor, and a part the account may not read is named in Missing
while the rest still answers. It changes nothing.
*/

// mongoCDC reads the deployment's change capture.
func (j *backupJob) mongoCDC(ctx context.Context) tunnel.BackupResult {
	if j.b.Job != tunnel.BackupJobCDC || j.b.CDC.Op != tunnel.CDCStatus {
		return j.fail("start", fmt.Errorf("MongoDB has no %s job", j.b.Job))
	}
	s := &mongoSession{host: j.b.Host, port: j.b.Port, file: j.b.ConfigPath}
	if s.file == "" {
		s.file = tunnel.MongoAdminFile
	}
	if s.port == 0 {
		s.port = 27017
	}
	c, err := s.adminClient(ctx)
	if err != nil {
		return j.fail("status", err)
	}
	defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
	st := mongoCDCStatus(ctx, c)
	st.Version = s.version
	return tunnel.BackupResult{OK: true, ServerVersion: s.version, MongoCDC: &st}
}

// mongoNoReplication is the code MongoDB answers replSetGetStatus with on a
// standalone server.
const mongoNoReplication = 76

var mongoMemberState = map[int32]string{0: "STARTUP", 1: "PRIMARY", 2: "SECONDARY", 3: "RECOVERING", 5: "STARTUP2",
	6: "UNKNOWN", 7: "ARBITER", 8: "DOWN", 9: "ROLLBACK", 10: "REMOVED"}

func mongoCDCStatus(ctx context.Context, c *mongo.Client) tunnel.MongoCDCStatus {
	st := tunnel.MongoCDCStatus{Readers: []tunnel.MongoCDCReader{}}
	miss := func(what string, err error) { st.Missing = append(st.Missing, what+": "+mongoErrText(err, 0)) }
	admin := c.Database("admin")

	var rs struct {
		Set     string `bson:"set"`
		MyState int32  `bson:"myState"`
		Members []bson.Raw
	}
	err := admin.RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}).Decode(&rs)
	var ce mongo.CommandError
	switch {
	case errors.As(err, &ce) && ce.Code == mongoNoReplication:
		// A standalone server has no oplog and so no change streams; that is
		// the whole answer.
		return st
	case err != nil:
		miss("the replica set", err)
	default:
		st.ReplicaSet, st.State, st.Members = rs.Set, mongoMemberState[rs.MyState], len(rs.Members)
	}

	mongoOplog(ctx, c, &st, miss)
	mongoStreams(ctx, admin, &st, miss)
	mongoPreImages(ctx, c, &st, miss)
	return st
}

// mongoOplog reads the oplog's size and the time from its first entry to
// its last.
func mongoOplog(ctx context.Context, c *mongo.Client, st *tunnel.MongoCDCStatus, miss func(string, error)) {
	oplog := c.Database("local").Collection("oplog.rs")
	if size, max, err := mongoCollSize(ctx, oplog); err != nil {
		miss("the oplog's size", err)
	} else {
		st.OplogBytes, st.OplogMaxBytes = size, max
	}
	edge := func(dir int) (time.Time, error) {
		var doc struct {
			TS bson.Timestamp `bson:"ts"`
		}
		err := oplog.FindOne(ctx, bson.D{}, options.FindOne().SetSort(bson.D{{Key: "$natural", Value: dir}}).
			SetProjection(bson.D{{Key: "ts", Value: 1}})).Decode(&doc)
		return time.Unix(int64(doc.TS.T), 0).UTC(), err
	}
	first, err := edge(1)
	if err != nil {
		miss("the oplog", err)
		return
	}
	last, err := edge(-1)
	if err != nil {
		miss("the oplog", err)
		return
	}
	st.OplogFirstAt, st.OplogLastAt = first.Format(time.RFC3339), last.Format(time.RFC3339)
	st.WindowSeconds = int64(last.Sub(first) / time.Second)
}

// mongoCollSize is a collection's size and, for a capped one, its limit.
func mongoCollSize(ctx context.Context, coll *mongo.Collection) (size, max int64, err error) {
	cur, err := coll.Aggregate(ctx, mongo.Pipeline{{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}})
	if err != nil {
		return 0, 0, err
	}
	defer cur.Close(ctx)
	if !cur.Next(ctx) {
		return 0, 0, cur.Err()
	}
	s, ok := cur.Current.Lookup("storageStats").DocumentOK()
	if !ok {
		return 0, 0, nil
	}
	return mongoInt(s.Lookup("size")), mongoInt(s.Lookup("maxSize")), nil
}

// mongoStreamsMatch picks the change streams out of $currentOp: a stream
// still opening is an aggregate whose pipeline starts with $changeStream,
// one waiting for the next change is a cursor opened by such an aggregate.
var mongoStreamsMatch = bson.D{{Key: "$or", Value: bson.A{
	bson.D{{Key: "cursor.originatingCommand.pipeline.0.$changeStream", Value: bson.D{{Key: "$exists", Value: true}}}},
	bson.D{{Key: "command.pipeline.0.$changeStream", Value: bson.D{{Key: "$exists", Value: true}}}},
}}}

// mongoStreamSamples is how many times $currentOp is read, mongoStreamGap
// apart. A stream is an op with its client and app name only while it waits
// in getMore; between two getMores it is an idle cursor, which names
// neither. Reading a few times catches most streams named.
const (
	mongoStreamSamples = 4
	mongoStreamGap     = 300 * time.Millisecond
)

func mongoStreams(ctx context.Context, admin *mongo.Database, st *tunnel.MongoCDCStatus, miss func(string, error)) {
	type seen struct {
		r     tunnel.MongoCDCReader
		order int
	}
	by := map[int64]*seen{}
	var unnumbered []tunnel.MongoCDCReader
	for i := range mongoStreamSamples {
		if i > 0 && !sleepCtx(ctx, mongoStreamGap) {
			break
		}
		cur, err := admin.Aggregate(ctx, mongo.Pipeline{
			{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}, {Key: "idleCursors", Value: true}}}},
			{{Key: "$match", Value: mongoStreamsMatch}},
			{{Key: "$limit", Value: tunnel.MaxCDCReaders}},
		})
		if err != nil {
			if i == 0 {
				miss("the change streams", err)
				return
			}
			break
		}
		for cur.Next(ctx) {
			r := mongoStreamReader(cur.Current)
			id := mongoInt(cur.Current.Lookup("cursor", "cursorId"))
			if id == 0 {
				// A stream still opening has no cursor yet; it is counted
				// once, from the first reading.
				if i == 0 {
					unnumbered = append(unnumbered, r)
				}
				continue
			}
			was, ok := by[id]
			switch {
			case !ok:
				by[id] = &seen{r: r, order: len(by)}
			case was.r.App == "" && was.r.Client == "":
				r.LastAt = max(r.LastAt, was.r.LastAt)
				was.r = r
			}
		}
		cur.Close(ctx)
	}
	out := make([]tunnel.MongoCDCReader, len(by))
	for _, s := range by {
		out[s.order] = s.r
	}
	st.Readers = append(append(st.Readers, out...), unnumbered...)
	if len(st.Readers) > tunnel.MaxCDCReaders {
		st.Readers = st.Readers[:tunnel.MaxCDCReaders]
	}
}

// mongoStreamReader is one change stream of $currentOp.
func mongoStreamReader(op bson.Raw) tunnel.MongoCDCReader {
	str := func(keys ...string) string {
		s, _ := op.Lookup(keys...).StringValueOK()
		return s
	}
	r := tunnel.MongoCDCReader{App: str("appName"), Client: myClientHost(str("client"))}
	if users, ok := op.Lookup("effectiveUsers").ArrayOK(); ok {
		if vals, err := users.Values(); err == nil && len(vals) > 0 {
			if u, ok := vals[0].DocumentOK(); ok {
				r.User, _ = u.Lookup("user").StringValueOK()
			}
		}
	}
	if t, ok := op.Lookup("cursor", "lastAccessDate").DateTimeOK(); ok {
		r.LastAt = time.UnixMilli(t).UTC().Format(time.RFC3339)
	}
	pipe := op.Lookup("cursor", "originatingCommand", "pipeline")
	if _, ok := pipe.ArrayOK(); !ok {
		pipe = op.Lookup("command", "pipeline")
	}
	whole := false
	if arr, ok := pipe.ArrayOK(); ok {
		if vals, err := arr.Values(); err == nil && len(vals) > 0 {
			if d, ok := vals[0].DocumentOK(); ok {
				whole, _ = d.Lookup("$changeStream", "allChangesForCluster").BooleanOK()
			}
		}
	}
	r.NS = mongoStreamNS(str("ns"), whole)
	return r
}

// mongoStreamNS is what a stream watches: a collection, a database's every
// collection, or the whole deployment.
func mongoStreamNS(ns string, whole bool) string {
	if whole {
		return "*"
	}
	db, coll, _ := strings.Cut(ns, ".")
	if coll == "" || strings.HasPrefix(coll, "$cmd") {
		return db + ".*"
	}
	return ns
}

// mongoPreImageDBs bounds the databases looked through for collections that
// keep pre- and post-images.
const mongoPreImageDBs = 100

// mongoPreImages reads how the deployment keeps pre- and post-images: they
// are one collection for every database, so every database is looked at.
func mongoPreImages(ctx context.Context, c *mongo.Client, st *tunnel.MongoCDCStatus, miss func(string, error)) {
	dbs, err := c.ListDatabaseNames(ctx, bson.D{})
	if err != nil {
		miss("the pre- and post-images", err)
		return
	}
	for i, name := range dbs {
		if i >= mongoPreImageDBs || tunnel.IsMongoSystemDB(name) {
			continue
		}
		// Not ListCollectionNames: with nameOnly the filter may test only
		// the name and type, and this one tests the options.
		specs, err := c.Database(name).ListCollectionSpecifications(ctx, bson.D{{Key: "options.changeStreamPreAndPostImages.enabled", Value: true}})
		if err != nil {
			miss("the pre- and post-images of "+name, err)
			continue
		}
		st.PreImages += len(specs)
	}
	if st.PreImages == 0 {
		return
	}
	var out bson.Raw
	if err := c.Database("admin").RunCommand(ctx, bson.D{{Key: "getClusterParameter", Value: "changeStreamOptions"}}).Decode(&out); err == nil {
		if arr, ok := out.Lookup("clusterParameters").ArrayOK(); ok {
			if vals, err := arr.Values(); err == nil && len(vals) > 0 {
				if d, ok := vals[0].DocumentOK(); ok {
					v := d.Lookup("preAndPostImages", "expireAfterSeconds")
					if s, ok := v.StringValueOK(); ok {
						st.PreImageExpire = s
					} else if n := mongoInt(v); n > 0 {
						st.PreImageExpire = fmt.Sprint(n)
					}
				}
			}
		}
	}
	if size, _, err := mongoCollSize(ctx, c.Database("config").Collection("system.preimages")); err == nil {
		st.PreImageBytes = size
	}
}

// sleepCtx waits d, or until ctx ends; it says whether d passed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
