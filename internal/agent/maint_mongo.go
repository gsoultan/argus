package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MongoDB maintenance (tunnel/maint_mongo.go): one run, and the survey.

The agent signs in as the administrator in the admin file, on the member the
database's entry names, and reads the replica set from there. A run then
works where it has to: validate, an index rebuild and a plan cache clear on
the primary, a compact on each secondary in turn, or on the old primary
after it steps down. Every member takes the same administrator, as a replica
set shares its users.

Each command carries the run's tag as its comment, which is how $currentOp
finds it to read its progress (an index build's documents scanned) and how a
cancel finds what to killOp.

Between two members a rolling compact waits for the one it finished to be a
secondary again and within moMaintLag of the primary: compacting the next
while the last still catches up would leave the set with fewer members ready
to take over.
*/

const (
	// moMaintLag is how far behind the primary a secondary may be when a
	// rolling compact moves on to the next, or a primary steps down.
	moMaintLag = 60 * time.Second
	// moMaintCatchUp bounds how long a rolling compact waits for a member
	// to be back within moMaintLag.
	moMaintCatchUp = 10 * time.Minute
	// moMaintElection bounds how long a step down waits for a new primary.
	moMaintElection = 90 * time.Second
	// moMaintSurveyColls is the most collections a survey measures before
	// it keeps the largest tunnel.MaintSurveyMax.
	moMaintSurveyColls = 2000
)

// moMember is one data-bearing member of a replica set, as the primary sees
// it.
type moMember struct {
	name    string
	state   int32
	healthy bool
	lag     time.Duration
	self    bool
}

// moMaintHead is what every MongoDB maintenance step reads first.
type moMaintHead struct {
	version    string
	replicaSet string
	// writable says the member the agent reaches is the primary (or a
	// standalone server); primary names the set's primary.
	writable   bool
	primary    string
	members    []moMember
	ttlMonitor bool
}

// secondaries are the healthy data-bearing secondaries, by name.
func (h moMaintHead) secondaries() []moMember {
	var out []moMember
	for _, m := range h.members {
		if m.state == 2 && m.healthy {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b moMember) int { return strings.Compare(a.name, b.name) })
	return out
}

// moMaintAccess is how the agent signs in: where the entry's member is, and
// the administrator from its admin file.
type moMaintAccess struct {
	s    *mongoSession
	cred options.Credential
}

// moMaintOpen signs in as the administrator on the entry's member, after
// the checks every MongoDB connection of the agent makes.
func (j *backupJob) moMaintOpen(ctx context.Context) (*moMaintAccess, *mongo.Client, error) {
	if !tunnel.ValidMongoDB(j.b.Name) {
		return nil, nil, errors.New("the grant names no MongoDB database")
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
		return nil, nil, err
	}
	a, err := readMongoAdmin(s.file)
	if err != nil {
		_ = c.Disconnect(context.WithoutCancel(ctx))
		return nil, nil, err
	}
	return &moMaintAccess{s: s, cred: options.Credential{Username: a.User, Password: a.Password,
		AuthSource: a.AuthSource, AuthMechanism: a.Mechanism}}, c, nil
}

// member signs in on one member by its replica set name (host:port), or on
// the entry's own member for "", with no time limit of the client's own:
// a compact takes as long as it takes, and every call here passes a
// context that bounds it.
func (a *moMaintAccess) member(ctx context.Context, name string) (*mongo.Client, error) {
	host, port := a.s.host, a.s.port
	if name != "" {
		h, p, err := net.SplitHostPort(name)
		if err != nil {
			return nil, fmt.Errorf("the replica set names a member %q Argus cannot reach", name)
		}
		host = h
		port, _ = strconv.Atoi(p)
	}
	cred := a.cred
	c, err := mongoClient(host, port, &cred, 0)
	if err != nil {
		return nil, err
	}
	if err := c.Ping(ctx, nil); err != nil {
		_ = c.Disconnect(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("could not sign in on %s: %s", mongoWhere(host, port), mongoErrText(err, 0))
	}
	return c, nil
}

// moMaintHeadOf reads the server's version, the replica set and the TTL
// monitor's switch.
func moMaintHeadOf(ctx context.Context, c *mongo.Client) (moMaintHead, error) {
	var h moMaintHead
	admin := c.Database("admin")
	var info struct {
		Version string `bson:"version"`
	}
	if err := admin.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		return h, errors.New(mongoErrText(err, 0))
	}
	h.version = info.Version
	var hello struct {
		SetName  string `bson:"setName"`
		Writable bool   `bson:"isWritablePrimary"`
		Primary  string `bson:"primary"`
	}
	if err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return h, errors.New(mongoErrText(err, 0))
	}
	h.replicaSet, h.writable, h.primary = hello.SetName, hello.Writable, hello.Primary
	var ttl struct {
		On *bool `bson:"ttlMonitorEnabled"`
	}
	h.ttlMonitor = true
	if admin.RunCommand(ctx, bson.D{{Key: "getParameter", Value: 1}, {Key: "ttlMonitorEnabled", Value: 1}}).Decode(&ttl) == nil && ttl.On != nil {
		h.ttlMonitor = *ttl.On
	}
	if h.replicaSet == "" {
		return h, nil
	}
	var rs struct {
		Members []struct {
			Name       string    `bson:"name"`
			State      int32     `bson:"state"`
			Health     float64   `bson:"health"`
			OptimeDate time.Time `bson:"optimeDate"`
			Self       bool      `bson:"self"`
		} `bson:"members"`
	}
	if err := admin.RunCommand(ctx, bson.D{{Key: "replSetGetStatus", Value: 1}}).Decode(&rs); err != nil {
		return h, errors.New(mongoErrText(err, 0))
	}
	var primaryAt time.Time
	for _, m := range rs.Members {
		if m.State == 1 {
			primaryAt = m.OptimeDate
		}
	}
	for _, m := range rs.Members {
		if m.State == 7 {
			continue // an arbiter holds no data
		}
		mm := moMember{name: m.Name, state: m.State, healthy: m.Health == 1, self: m.Self}
		if !primaryAt.IsZero() && m.State == 2 {
			mm.lag = max(0, primaryAt.Sub(m.OptimeDate))
		}
		h.members = append(h.members, mm)
	}
	return h, nil
}

// moMaintRefusal says why a run may not start on this deployment.
func moMaintRefusal(g tunnel.GrantMaint, database string, h moMaintHead) string {
	if g.Target.Schema != database {
		return fmt.Sprintf("the run is for %s, but this grant is for the database %s", g.Target.Schema, database)
	}
	if h.replicaSet != "" && h.primary == "" {
		return "the replica set " + h.replicaSet + " has no primary just now; maintenance waits until it has one"
	}
	secs := h.secondaries()
	switch g.Kind {
	case tunnel.MaintMoCompact:
		if h.replicaSet != "" && len(secs) == 0 {
			return "the replica set " + h.replicaSet + " has no healthy secondary to compact, and compacting its primary in place " +
				"would slow every operation on it while it runs (MongoDB asks for force for that); Argus does not. " +
				"Add a member, or compact while it is a standalone server"
		}
	case tunnel.MaintMoCompactPrimary:
		if h.replicaSet == "" {
			return "this is a standalone server: it has no primary to step down, and the ordinary compact covers it"
		}
		caughtUp := false
		for _, m := range secs {
			caughtUp = caughtUp || m.lag <= 10*time.Second
		}
		if !caughtUp {
			return "no secondary is within 10 seconds of the primary, so stepping it down would leave the set without one; " +
				"wait until a secondary catches up"
		}
	}
	return ""
}

// moMaintSize is a collection's size on disk, with its indexes.
type moMaintSize struct {
	data, storage, free, indexes, indexFree, count int64
	capped                                         bool
}

// moMaintMeasure reads a collection's storage, from the member c is on.
func moMaintMeasure(ctx context.Context, c *mongo.Client, db, coll string) (moMaintSize, error) {
	var s moMaintSize
	cur, err := c.Database(db).Collection(coll).Aggregate(ctx, mongo.Pipeline{{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}})
	if err != nil {
		return s, errors.New(mongoErrText(err, 0))
	}
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	if !cur.Next(ctx) {
		if err := cur.Err(); err != nil {
			return s, errors.New(mongoErrText(err, 0))
		}
		return s, fmt.Errorf("%s.%s is not a collection (dropped or renamed since it was picked?)", db, coll)
	}
	st, err := cur.Current.LookupErr("storageStats")
	if err != nil {
		return s, errors.New("MongoDB gave no storage statistics")
	}
	doc := st.Document()
	num := func(k ...string) int64 {
		v, err := doc.LookupErr(k...)
		if err != nil {
			return 0
		}
		return mongoInt(v)
	}
	s.data, s.storage, s.free, s.indexes, s.count = num("size"), num("storageSize"), num("freeStorageSize"), num("totalIndexSize"), num("count")
	if v, err := doc.LookupErr("capped"); err == nil {
		s.capped, _ = v.BooleanOK()
	}
	if det, err := doc.LookupErr("indexDetails"); err == nil {
		if els, err := det.Document().Elements(); err == nil {
			for _, e := range els {
				if v, err := e.Value().Document().LookupErr("block-manager", "file bytes available for reuse"); err == nil {
					s.indexFree += mongoInt(v)
				}
			}
		}
	}
	return s, nil
}

// moMaintCollection checks the target is a collection (not a view or a
// time series bucket) on the primary.
func moMaintCollection(ctx context.Context, c *mongo.Client, t tunnel.MaintTarget) error {
	specs, err := c.Database(t.Schema).ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: t.Table}})
	if err != nil {
		return errors.New(mongoErrText(err, 0))
	}
	if len(specs) == 0 {
		return fmt.Errorf("%s.%s is not a collection in this database (dropped or renamed since it was picked?)", t.Schema, t.Table)
	}
	if specs[0].Type != "collection" {
		return fmt.Errorf("%s.%s is a %s, not a collection", t.Schema, t.Table, specs[0].Type)
	}
	return nil
}

// moMaintRun is one run in progress: who to ask about it and how far it is.
type moMaintRun struct {
	j     *backupJob
	g     tunnel.GrantMaint
	tag   string
	res   *tunnel.MaintResult
	phase string
	// replicaSet is the set the server is in, "" for a standalone server,
	// which refuses validate in the background.
	replicaSet string
}

// send runs cmd on c, tagged with the run's comment, reading its progress
// while it runs. A cancel kills it with killOp, unless holdCancel, and
// cancelled then says so.
func (r *moMaintRun) send(ctx context.Context, c *mongo.Client, db string, cmd bson.D, holdCancel bool) (bson.Raw, bool, error) {
	cmd = append(cmd, bson.E{Key: "comment", Value: r.tag})
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	type answer struct {
		raw bson.Raw
		err error
	}
	done := make(chan answer, 1)
	go func() {
		raw, err := c.Database(db).RunCommand(runCtx, cmd).Raw()
		done <- answer{raw, err}
	}()
	tick := time.NewTicker(maintSample)
	defer tick.Stop()
	cancel := ctx.Done()
	for {
		select {
		case a := <-done:
			return a.raw, false, a.err
		case <-tick.C:
			pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
			if p, err := moMaintProgressOf(pctx, c, r.tag); err == nil {
				if p.Phase == "" {
					p.Phase = r.phase
				} else if r.phase != "" {
					p.Phase = r.phase + ": " + p.Phase
				}
				r.j.maintProgress(p)
			}
			pcancel()
		case <-cancel:
			cancel = nil
			if holdCancel {
				r.j.progress("running", "too late to cancel: the index was dropped, and stopping its build would leave the collection without it", -1)
				continue
			}
			r.j.progress("cancelling", "", -1)
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
			moMaintKill(cctx, c, r.tag)
			ccancel()
			select {
			case a := <-done:
				return a.raw, true, a.err
			case <-time.After(maintCancelWait):
				stop()
				a := <-done
				return a.raw, true, a.err
			}
		}
	}
}

// moMaintOps are the operations on c's member carrying tag as their
// comment: the command, and for an index build the build's own thread.
func moMaintOps(ctx context.Context, c *mongo.Client, tag string) ([]bson.Raw, error) {
	cur, err := c.Database("admin").Aggregate(ctx, mongo.Pipeline{
		{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}, {Key: "idleConnections", Value: false}}}},
		{{Key: "$match", Value: bson.D{{Key: "command.comment", Value: tag}}}},
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	var out []bson.Raw
	for cur.Next(ctx) {
		out = append(out, slices.Clone(cur.Current))
	}
	return out, cur.Err()
}

// moMaintProgressOf reads where the tagged command is: an index build says
// how many documents it has scanned; the rest only how long they have run.
func moMaintProgressOf(ctx context.Context, c *mongo.Client, tag string) (tunnel.MaintProgress, error) {
	var p tunnel.MaintProgress
	ops, err := moMaintOps(ctx, c, tag)
	if err != nil {
		return p, err
	}
	for _, op := range ops {
		if v, err := op.LookupErr("opid"); err == nil && p.PID == 0 {
			p.PID = int(mongoInt(v))
		}
		if v, err := op.LookupErr("progress"); err == nil {
			d := v.Document()
			done, _ := d.LookupErr("done")
			total, _ := d.LookupErr("total")
			if t := mongoInt(total); t > 0 {
				p.Done, p.Total, p.Unit = min(mongoInt(done), t)*1000/t, 1000, "percent"
			}
			if m, ok := op.Lookup("msg").StringValueOK(); ok {
				m, _, _ = strings.Cut(m, ":")
				p.Phase = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(m, "Index Build")))
			}
		}
		if w, ok := op.Lookup("waitingForLock").BooleanOK(); ok && w {
			p.Waiting = "a lock another operation holds on the collection"
		}
	}
	return p, nil
}

// moMaintKill stops every operation carrying tag on c's member.
func moMaintKill(ctx context.Context, c *mongo.Client, tag string) {
	ops, err := moMaintOps(ctx, c, tag)
	if err != nil {
		return
	}
	for _, op := range ops {
		if v, err := op.LookupErr("opid"); err == nil {
			_ = c.Database("admin").RunCommand(ctx, bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: v}}).Err()
		}
	}
}

// moMaintError words what MongoDB said for the console.
func moMaintError(err error) string {
	e := mongoErrText(err, 0)
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		switch ce.Code {
		case 11601: // Interrupted
			return "it was stopped: " + e
		case 26: // NamespaceNotFound
			return "the collection is not there (dropped or renamed since it was picked?): " + e
		case 27: // IndexNotFound
			return "the index is not there (dropped or renamed since it was picked?): " + e
		case 10107, 13435: // NotWritablePrimary, NotPrimaryNoSecondaryOk
			return "the member stopped being the primary while it ran: " + e
		}
	}
	return e
}

// moMaint runs the grant's one statement and reports how it went.
func (j *backupJob) moMaint(ctx context.Context) tunnel.BackupResult {
	g := *j.b.Maint
	stmt, err := tunnel.MaintText(g.Kind, g.Target, g.Options)
	if err != nil {
		return j.fail("start", err)
	}
	res := tunnel.MaintResult{Statement: stmt}
	out := func(r tunnel.BackupResult) tunnel.BackupResult {
		r.Maint = &res
		return r
	}

	// 1. The deployment, and whether the run may start on it.
	j.progress("checking", "", -1)
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	if g.Target.Schema != j.b.Name {
		return out(j.fail("checking", fmt.Errorf("the run is for %s, but this grant is for the database %s", g.Target.Schema, j.b.Name)))
	}
	acc, entry, err := j.moMaintOpen(hctx)
	if err != nil {
		return out(j.fail("checking", err))
	}
	defer func() { _ = entry.Disconnect(context.WithoutCancel(ctx)) }()
	head, err := moMaintHeadOf(hctx, entry)
	if err != nil {
		return out(j.fail("checking", err))
	}
	if why := moMaintRefusal(g, j.b.Name, head); why != "" {
		return out(j.fail("checking", errors.New(why)))
	}
	primary := entry
	if head.replicaSet != "" && !head.writable {
		if primary, err = acc.member(hctx, head.primary); err != nil {
			return out(j.fail("checking", err))
		}
		defer func() { _ = primary.Disconnect(context.WithoutCancel(ctx)) }()
	}
	if err := moMaintCollection(hctx, primary, g.Target); err != nil {
		return out(j.fail("checking", err))
	}

	r := &moMaintRun{j: j, g: g, tag: tunnel.MaintRunTag(g.RunID), res: &res, replicaSet: head.replicaSet}
	var cancelled bool
	switch g.Kind {
	case tunnel.MaintMoValidate:
		cancelled, err = r.validate(ctx, primary)
	case tunnel.MaintMoPlanCacheClear:
		_, cancelled, err = r.send(ctx, primary, g.Target.Schema, bson.D{{Key: "planCacheClear", Value: g.Target.Table}}, false)
		if err != nil {
			err = errors.New(moMaintError(err))
		}
	case tunnel.MaintMoRebuildIndex:
		cancelled, err = r.rebuildIndex(ctx, primary)
	case tunnel.MaintMoCompact:
		if head.replicaSet == "" {
			cancelled, err = r.compact(ctx, entry, "")
		} else {
			cancelled, err = r.rolling(ctx, acc, primary, head)
		}
	case tunnel.MaintMoCompactPrimary:
		cancelled, err = r.compactPrimary(ctx, acc, primary, head)
	}
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: head.version})
	}
	if err != nil {
		return out(j.fail("running", err))
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: head.version})
}

// validate runs validate, in the background on a replica set (a
// standalone server refuses that, so there it holds the collection's writes
// while it reads), and fails the run when it finds the collection or an
// index damaged.
func (r *moMaintRun) validate(ctx context.Context, c *mongo.Client) (bool, error) {
	r.j.progress("running", "", -1)
	r.phase = "validating"
	cmd := bson.D{{Key: "validate", Value: r.g.Target.Table}}
	if r.replicaSet != "" {
		cmd = append(cmd, bson.E{Key: "background", Value: true})
	}
	raw, cancelled, err := r.send(ctx, c, r.g.Target.Schema, cmd, false)
	if cancelled || err != nil {
		if err != nil {
			err = errors.New(moMaintError(err))
		}
		return cancelled, err
	}
	return false, moValidateAnswer(raw)
}

// moValidateAnswer turns validate's answer into how the run went.
func moValidateAnswer(raw bson.Raw) error {
	if valid, ok := raw.Lookup("valid").BooleanOK(); !ok || valid {
		return nil
	}
	var problems []string
	if arr, ok := raw.Lookup("errors").ArrayOK(); ok {
		vals, _ := arr.Values()
		for _, v := range vals {
			if s, ok := v.StringValueOK(); ok {
				problems = append(problems, s)
			}
		}
	}
	for _, k := range []string{"missingIndexEntries", "extraIndexEntries", "corruptRecords"} {
		if arr, ok := raw.Lookup(k).ArrayOK(); ok {
			if vals, _ := arr.Values(); len(vals) > 0 {
				problems = append(problems, fmt.Sprintf("%d %s", len(vals), k))
			}
		}
	}
	if len(problems) > 5 {
		problems = append(problems[:5], fmt.Sprintf("and %d more", len(problems)-5))
	}
	return errors.New("validate found the collection damaged. Restore it from a backup, or resync this member from a healthy one: " +
		strings.Join(problems, "; "))
}

// compact compacts the collection on c's member, named member ("" for a
// standalone server), adding its size before and after to the result.
func (r *moMaintRun) compact(ctx context.Context, c *mongo.Client, member string) (bool, error) {
	t := r.g.Target
	// A checkpoint first: until one, WiredTiger's file sizes leave out
	// what was written since the last, and the size before would be short.
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	_ = c.Database("admin").RunCommand(mctx, bson.D{{Key: "fsync", Value: 1}}).Err()
	before, err := moMaintMeasure(mctx, c, t.Schema, t.Table)
	mcancel()
	if err != nil {
		return false, err
	}
	if before.capped {
		return false, fmt.Errorf("%s is a capped collection, which compact does not shrink", t)
	}
	r.res.BytesBefore += before.storage + before.indexes
	r.j.progress("running", member, -1)
	_, cancelled, err := r.send(ctx, c, t.Schema, bson.D{{Key: "compact", Value: t.Table}}, false)
	if cancelled || err != nil {
		if err != nil {
			err = errors.New(moMaintError(err))
			if member != "" {
				err = fmt.Errorf("on %s: %w", member, err)
			}
		}
		return cancelled, err
	}
	mctx, mcancel = context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer mcancel()
	if after, err := moMaintMeasure(mctx, c, t.Schema, t.Table); err == nil {
		r.res.BytesAfter += after.storage + after.indexes
	} else {
		r.res.BytesAfter += before.storage + before.indexes
	}
	return false, nil
}

// rolling compacts each healthy secondary in turn, waiting for each to be
// back within moMaintLag of the primary before the next.
func (r *moMaintRun) rolling(ctx context.Context, acc *moMaintAccess, primary *mongo.Client, head moMaintHead) (bool, error) {
	secs := head.secondaries()
	for i, m := range secs {
		if ctx.Err() != nil {
			return true, nil
		}
		r.phase = fmt.Sprintf("compacting %s (%d of %d)", m.name, i+1, len(secs))
		if cancelled, err := r.caughtUp(ctx, primary, m.name); cancelled || err != nil {
			return cancelled, err
		}
		oc, err := acc.member(ctx, m.name)
		if err != nil {
			return false, err
		}
		cancelled, err := r.compact(ctx, oc, m.name)
		_ = oc.Disconnect(context.WithoutCancel(ctx))
		if cancelled || err != nil {
			return cancelled, err
		}
	}
	if len(secs) > 0 {
		r.phase = "waiting for " + secs[len(secs)-1].name + " to catch up"
		return r.caughtUp(ctx, primary, secs[len(secs)-1].name)
	}
	return false, nil
}

// caughtUp waits for member to be a healthy secondary within moMaintLag of
// the primary, as the primary sees it.
func (r *moMaintRun) caughtUp(ctx context.Context, primary *mongo.Client, member string) (bool, error) {
	deadline := time.Now().Add(moMaintCatchUp)
	for {
		hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
		h, err := moMaintHeadOf(hctx, primary)
		hcancel()
		if err == nil {
			for _, m := range h.members {
				if m.name == member && m.state == 2 && m.healthy && m.lag <= moMaintLag {
					return false, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("%s was not back within %s of the primary after %s; the rolling compact stopped there", member, moMaintLag, moMaintCatchUp)
		}
		r.j.maintProgress(tunnel.MaintProgress{Phase: r.phase, Waiting: member + " to catch up with the primary"})
		select {
		case <-ctx.Done():
			return true, nil
		case <-time.After(2 * time.Second):
		}
	}
}

// compactPrimary steps the primary down, waits for another member to be
// elected, and compacts the old primary as the secondary it now is.
func (r *moMaintRun) compactPrimary(ctx context.Context, acc *moMaintAccess, primary *mongo.Client, head moMaintHead) (bool, error) {
	old := head.primary
	if ctx.Err() != nil {
		return true, nil
	}
	r.j.progress("running", "stepping down "+old, -1)
	r.j.maintProgress(tunnel.MaintProgress{Phase: "stepping down " + old})
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	err := primary.Database("admin").RunCommand(sctx, bson.D{{Key: "replSetStepDown", Value: tunnel.MaintMoStepDownSecs},
		{Key: "secondaryCatchUpPeriodSecs", Value: 10}}).Err()
	scancel()
	if err != nil {
		return false, fmt.Errorf("%s did not step down: %s", old, mongoErrText(err, 0))
	}
	// The old primary, on a connection of its own: it is a secondary now.
	oc, err := acc.member(ctx, old)
	if err != nil {
		return false, err
	}
	defer func() { _ = oc.Disconnect(context.WithoutCancel(ctx)) }()
	deadline := time.Now().Add(moMaintElection)
	for {
		hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
		h, err := moMaintHeadOf(hctx, oc)
		hcancel()
		if err == nil && !h.writable && h.primary != "" && h.primary != old {
			break
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("%s stepped down, but no other member was elected within %s; nothing was compacted", old, moMaintElection)
		}
		r.j.maintProgress(tunnel.MaintProgress{Phase: "electing a new primary", Waiting: "the election"})
		time.Sleep(time.Second)
	}
	// From here a cancel stops the compact; the step down has happened.
	r.phase = "compacting " + old + ", the old primary"
	return r.compact(ctx, oc, old)
}

// rebuildIndex drops the index and builds it again from its own
// definition, on the primary: the build runs on every member at once.
func (r *moMaintRun) rebuildIndex(ctx context.Context, c *mongo.Client) (bool, error) {
	t := r.g.Target
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	spec, err := moIndexSpec(hctx, c, t)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(spec, func(e bson.E) bool { return e.Key == "unique" && e.Value == true }) {
		return false, fmt.Errorf("%s is a unique index: while it was gone, duplicates could be written, and building it again would then fail. "+
			"Compact the collection instead, which rebuilds its indexes in place", t.Index)
	}
	before, err := moMaintMeasure(hctx, c, t.Schema, t.Table)
	if err != nil {
		return false, err
	}
	r.res.BytesBefore = before.indexes
	if ctx.Err() != nil {
		return true, nil
	}
	r.j.progress("running", "dropping "+t.Index, -1)
	if err := c.Database(t.Schema).RunCommand(hctx, bson.D{{Key: "dropIndexes", Value: t.Table}, {Key: "index", Value: t.Index},
		{Key: "comment", Value: r.tag}}).Err(); err != nil {
		return false, errors.New(moMaintError(err))
	}
	r.phase = "building " + t.Index
	r.j.progress("running", r.phase, -1)
	_, _, err = r.send(ctx, c, t.Schema, bson.D{{Key: "createIndexes", Value: t.Table}, {Key: "indexes", Value: bson.A{spec}}}, true)
	if err != nil {
		js, _ := bson.MarshalExtJSON(spec, false, false)
		return false, fmt.Errorf("%s was dropped and building it again failed, so the collection is without it now: %s. "+
			"Build it again with db.getSiblingDB(%s).runCommand({ createIndexes: %s, indexes: [%s] })",
			t.Index, moMaintError(err), tunnel.MongoJS(t.Schema), tunnel.MongoJS(t.Table), js)
	}
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer mcancel()
	if after, err := moMaintMeasure(mctx, c, t.Schema, t.Table); err == nil {
		r.res.BytesAfter = after.indexes
	}
	return false, nil
}

// moIndexSpec is the index's definition as listIndexes gives it, without
// its version, which createIndexes chooses.
func moIndexSpec(ctx context.Context, c *mongo.Client, t tunnel.MaintTarget) (bson.D, error) {
	cur, err := c.Database(t.Schema).Collection(t.Table).Indexes().List(ctx)
	if err != nil {
		return nil, errors.New(mongoErrText(err, 0))
	}
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	for cur.Next(ctx) {
		if n, _ := cur.Current.Lookup("name").StringValueOK(); n != t.Index {
			continue
		}
		var d bson.D
		if err := bson.Unmarshal(cur.Current, &d); err != nil {
			return nil, err
		}
		return slices.DeleteFunc(d, func(e bson.E) bool { return e.Key == "v" || e.Key == "ns" }), nil
	}
	if err := cur.Err(); err != nil {
		return nil, errors.New(mongoErrText(err, 0))
	}
	return nil, fmt.Errorf("%s has no index %s (dropped or renamed since it was picked?)", t.Schema+"."+t.Table, t.Index)
}

/* ── The survey ─────────────────────────────────────────────────────────── */

// moMaintSurvey reads what a MongoDB database's upkeep depends on: the
// storage statistics of its collections and the expired documents its TTL
// indexes have left, counted through the index.
func (j *backupJob) moMaintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, c, err := j.moMaintOpen(sctx)
	if err != nil {
		return j.fail("reading", err)
	}
	defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
	s, err := moMaintSurveyOf(sctx, c, j.b.Name, time.Now())
	if err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, ServerVersion: s.Version, MoMaintSurvey: &s}
}

func moMaintSurveyOf(ctx context.Context, c *mongo.Client, name string, now time.Time) (tunnel.MoMaintSurvey, error) {
	h, err := moMaintHeadOf(ctx, c)
	if err != nil {
		return tunnel.MoMaintSurvey{}, err
	}
	s := tunnel.MoMaintSurvey{Database: name, Version: h.version, ReplicaSet: h.replicaSet, Primary: h.writable,
		Secondaries: len(h.secondaries()), TTLMonitor: h.ttlMonitor, Collections: []tunnel.MoMaintCollection{}}
	db := c.Database(name)
	var stats struct {
		Storage float64 `bson:"storageSize"`
		Index   float64 `bson:"indexSize"`
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Decode(&stats); err != nil {
		return s, errors.New(mongoErrText(err, 0))
	}
	s.DatabaseBytes = int64(stats.Storage + stats.Index)
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{{Key: "type", Value: "collection"}})
	if err != nil {
		return s, errors.New(mongoErrText(err, 0))
	}
	slices.SortFunc(specs, func(a, b mongo.CollectionSpecification) int { return strings.Compare(a.Name, b.Name) })
	for _, sp := range specs {
		if strings.HasPrefix(sp.Name, "system.") {
			continue
		}
		if len(s.Collections) >= moMaintSurveyColls {
			s.Truncated = true
			break
		}
		sz, err := moMaintMeasure(ctx, c, name, sp.Name)
		if err != nil {
			continue
		}
		mc := tunnel.MoMaintCollection{Name: sp.Name, Count: sz.count, DataBytes: sz.data, StorageBytes: sz.storage, FreeBytes: sz.free,
			IndexBytes: sz.indexes, IndexFreeBytes: sz.indexFree, Capped: sz.capped}
		s.Collections = append(s.Collections, mc)
	}
	slices.SortStableFunc(s.Collections, func(a, b tunnel.MoMaintCollection) int {
		return int(min(max((b.StorageBytes+b.IndexBytes)-(a.StorageBytes+a.IndexBytes), -1), 1))
	})
	if len(s.Collections) > tunnel.MaintSurveyMax {
		s.Collections, s.Truncated = s.Collections[:tunnel.MaintSurveyMax], true
	}
	for i := range s.Collections {
		moMaintIndexes(ctx, db.Collection(s.Collections[i].Name), &s.Collections[i], now)
	}
	return s, nil
}

// moMaintIndexes lists a collection's indexes, and for each TTL index
// counts the documents past their expiry by more than the grace, through
// the index, up to tunnel.MoMaintTTLCount.
func moMaintIndexes(ctx context.Context, coll *mongo.Collection, mc *tunnel.MoMaintCollection, now time.Time) {
	cur, err := coll.Indexes().List(ctx)
	if err != nil {
		return
	}
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	for cur.Next(ctx) {
		ix := cur.Current
		n, _ := ix.Lookup("name").StringValueOK()
		if n == "" || n == "_id_" {
			continue
		}
		mc.Indexes = append(mc.Indexes, n)
		exp, err := ix.LookupErr("expireAfterSeconds")
		if err != nil {
			continue
		}
		keys, err := ix.Lookup("key").Document().Elements()
		if err != nil || len(keys) != 1 {
			continue
		}
		ttl := tunnel.MoMaintTTL{Index: n, Field: keys[0].Key(), ExpireAfter: mongoInt(exp), Expired: -1}
		cutoff := now.Add(-time.Duration(ttl.ExpireAfter+tunnel.MoMaintTTLGraceSecs) * time.Second)
		cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
		if cnt, err := coll.CountDocuments(cctx, bson.D{{Key: ttl.Field, Value: bson.D{{Key: "$lt", Value: cutoff}}}},
			options.Count().SetLimit(tunnel.MoMaintTTLCount).SetHint(n)); err == nil {
			ttl.Expired = cnt
		}
		ccancel()
		mc.TTL = append(mc.TTL, ttl)
	}
}
