package control

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch on MySQL / MariaDB and MongoDB (plans/cdc-watch/
design.md, picture 04).

Neither server keeps anything for a reader. A binlog reader or a change
stream resumes from a position it saved itself, and the server keeps the
binary logs until they expire and the oplog until it is full; a reader away
longer than that has lost its place and must take a new snapshot. Nothing on
the server remembers the reader, so Argus does: every reader seen in the
last 30 days, with when it was last seen. Its time left is the window less
the time it has been away.

The binary log and the oplog belong to the server, so the watch works per
server (asset and port), like Postgres, and every database of the server
shows the same readers. It reads; it never changes anything by itself. The
bell rings for a reader away for more than the server's away share of the
window, and closes when it is back. The settings checks are shown on the
panel only: they do not change from one reading to the next, so ringing for
them would be noise.
*/

// CDCLogReader is a binlog reader or change stream Argus has seen.
type CDCLogReader struct {
	// App is a change stream's appName; User the account it signed in as;
	// Host its address.
	App  string `json:"app,omitempty"`
	User string `json:"user,omitempty"`
	Host string `json:"host,omitempty"`
	// What is what it reads: a MongoDB namespace, or "GTID" / "file and
	// position" for a binlog reader.
	What      string    `json:"what,omitempty"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
	// Here says it was reading at the last reading.
	Here bool `json:"here"`
	// ArgusHost is the Argus server at Host, filled in for the panel.
	ArgusHost string `json:"argusHost,omitempty"`
}

func (r CDCLogReader) key() string { return r.App + "|" + r.User + "|" + r.Host + "|" + r.What }

// words names the reader.
func (r CDCLogReader) words() string {
	who := r.App
	if who == "" {
		who = r.User
	}
	if who == "" {
		who = "A change stream"
	}
	host := r.ArgusHost
	if host == "" {
		host = r.Host
	}
	if host != "" {
		who += " on " + host
	}
	return who
}

// CDCLogServer is a MySQL or MongoDB server's change capture, as the panel
// reads it: the agent's last reading as it sent it, and the readers Argus
// remembers.
type CDCLogServer struct {
	WatchedAt  *time.Time             `json:"watchedAt,omitempty"`
	WatchError string                 `json:"watchError,omitempty"`
	My         *tunnel.MyCDCStatus    `json:"my,omitempty"`
	Mongo      *tunnel.MongoCDCStatus `json:"mongo,omitempty"`
	Readers    []CDCLogReader         `json:"readers"`
	Alerted    []string               `json:"alerted"`
}

// cdcLogReading decodes a stored reading for engine.
func cdcLogReading(engine string, raw []byte, d *CDCLogServer) {
	if len(raw) <= 2 {
		return
	}
	switch engine {
	case tunnel.EngineMySQL:
		var st tunnel.MyCDCStatus
		if json.Unmarshal(raw, &st) == nil {
			d.My = &st
		}
	case tunnel.EngineMongoDB:
		var st tunnel.MongoCDCStatus
		if json.Unmarshal(raw, &st) == nil {
			d.Mongo = &st
		}
	}
}

// cdcLogKeep is how long a reader that went away is remembered.
const cdcLogKeep = 30 * 24 * time.Hour

// cdcLogSeen is the readers of a reading, as Argus remembers them.
func cdcLogSeen(d CDCLogServer) []CDCLogReader {
	var out []CDCLogReader
	switch {
	case d.My != nil:
		for _, r := range d.My.Readers {
			what := "file and position"
			if r.GTID {
				what = "GTID"
			}
			out = append(out, CDCLogReader{User: r.User, Host: r.Host, What: what})
		}
	case d.Mongo != nil:
		for _, r := range d.Mongo.Readers {
			out = append(out, CDCLogReader{App: r.App, User: r.User, Host: r.Client, What: r.NS})
		}
	}
	return out
}

// cdcLogMerge folds the readers seen now into those remembered.
func cdcLogMerge(known, seen []CDCLogReader, now time.Time) []CDCLogReader {
	by := map[string]int{}
	out := make([]CDCLogReader, 0, len(known)+len(seen))
	for _, r := range known {
		if now.Sub(r.LastSeen) > cdcLogKeep {
			continue
		}
		r.Here, r.ArgusHost = false, ""
		by[r.key()] = len(out)
		out = append(out, r)
	}
	for _, r := range seen {
		if i, ok := by[r.key()]; ok {
			out[i].LastSeen, out[i].Here = now, true
			continue
		}
		r.FirstSeen, r.LastSeen, r.Here = now, now, true
		by[r.key()] = len(out)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	if len(out) > tunnel.MaxCDCReaders {
		out = out[:tunnel.MaxCDCReaders]
	}
	return out
}

// cdcLogWindow is how long the server keeps what a reader has not read
// yet: the binary logs' expiry, or the oplog's span. Zero is for ever (a
// binary log that never expires) or not known.
func cdcLogWindow(d CDCLogServer) time.Duration {
	switch {
	case d.My != nil:
		return time.Duration(d.My.ExpireSeconds) * time.Second
	case d.Mongo != nil:
		return time.Duration(d.Mongo.WindowSeconds) * time.Second
	}
	return 0
}

// cdcLogProblems is what is wrong with a server's change capture. Only the
// "away:" ones ring the bell; see the comment at the top.
func cdcLogProblems(db Database, d CDCLogServer, set CDCSettings, now time.Time) []cdcProblem {
	out := []cdcProblem{}
	switch {
	case d.My != nil:
		out = append(out, cdcMyChecks(db, d.My, len(d.Readers) > 0)...)
	case d.Mongo != nil:
		out = append(out, cdcMongoChecks(db, d.Mongo, set)...)
	default:
		return out
	}
	window := cdcLogWindow(d)
	if window <= 0 {
		return out
	}
	limit := window * time.Duration(set.AwayPct) / 100
	log := "binary logs"
	if d.Mongo != nil {
		log = "oplog"
	}
	for _, r := range d.Readers {
		away := now.Sub(r.LastSeen)
		if r.Here || away < limit {
			continue
		}
		p := newCDCProblem("away:"+r.key(), "warning",
			fmt.Sprintf("%s has not read the %s of %s for %s", r.words(), log, db.Hostname, durationWords(away)), "")
		left := window - away
		if left <= 0 {
			p.Detail = fmt.Sprintf("The server keeps %s, so what it had not read is gone: it must take a new snapshot when it is back. If it is gone for good, nothing needs doing; Argus forgets it after 30 days.",
				cdcLogWindowWords(d, window))
			p.Fix = "you"
		} else {
			p.Detail = fmt.Sprintf("In about %s the server removes %s it has not read yet, and it must then take a new snapshot. The server keeps %s. Bring the reader back, or keep more.",
				durationWords(left), map[bool]string{true: "oplog entries", false: "binary logs"}[d.Mongo != nil], cdcLogWindowWords(d, window))
			p.Fix, p.SQL = cdcLogKeepMore(d, window)
		}
		out = append(out, p)
	}
	return out
}

// cdcLogWindowWords says what the server keeps.
func cdcLogWindowWords(d CDCLogServer, window time.Duration) string {
	if d.Mongo != nil {
		return fmt.Sprintf("about %s of oplog at the rate it is written now", durationWords(window))
	}
	return fmt.Sprintf("binary logs for %s", durationWords(window))
}

// cdcLogKeepMore is the fix that keeps twice as much: on MySQL a setting a
// person runs through the database's approval; on MongoDB a command on the
// admin database, which the editor (one database at a time) does not run,
// so it is a person's to copy.
func cdcLogKeepMore(d CDCLogServer, window time.Duration) (fix, sql string) {
	switch {
	case d.My != nil:
		secs := min(int64(window/time.Second)*2, 4294967295)
		if d.My.MariaDB {
			return "approval", fmt.Sprintf("SET GLOBAL binlog_expire_logs_seconds = %d;", secs)
		}
		return "approval", fmt.Sprintf("SET PERSIST binlog_expire_logs_seconds = %d;", secs)
	case d.Mongo != nil && d.Mongo.OplogMaxBytes > 0:
		mb := d.Mongo.OplogMaxBytes * 2 >> 20
		return "you", fmt.Sprintf("db.adminCommand({ replSetResizeOplog: 1, size: %d })", mb)
	}
	return "you", ""
}

// cdcMyChecks is what a MySQL server's settings mean for its binlog
// readers. A setting a reader depends on is a warning once a reader has
// been seen, and a note before: a server nobody reads needs none of it.
func cdcMyChecks(db Database, st *tunnel.MyCDCStatus, read bool) []cdcProblem {
	sev := map[bool]string{true: "warning", false: "info"}[read]
	persist := "SET PERSIST"
	if st.MariaDB {
		persist = "SET GLOBAL"
	}
	var out []cdcProblem
	if !st.LogBin {
		p := newCDCProblem("log-bin", sev, fmt.Sprintf("Binary logging is off on %s", db.Hostname),
			"Without the binary log no change can be read: no replica and no Debezium or Maxwell. Turn log_bin on in the server's option file and restart it.")
		p.Fix = "you"
		return append(out, p)
	}
	if st.Format != "" && st.Format != "ROW" {
		p := newCDCProblem("format", sev, fmt.Sprintf("The binary log of %s is in %s format", db.Hostname, st.Format),
			"Change capture tools read rows, and refuse or miss changes in statement format. Sessions already open keep the old format until they reconnect.")
		p.Fix, p.SQL = "approval", persist+" binlog_format = 'ROW';"
		out = append(out, p)
	}
	if st.RowImage != "" && st.RowImage != "FULL" {
		p := newCDCProblem("row-image", sev, fmt.Sprintf("The binary log of %s keeps %s row images", db.Hostname, strings.ToLower(st.RowImage)),
			"A reader then sees only the columns that changed, not the whole row before and after, and most change capture tools need the whole row.")
		p.Fix, p.SQL = "approval", persist+" binlog_row_image = 'FULL';"
		out = append(out, p)
	}
	if st.Replica && !st.LogReplicaUpdates {
		p := newCDCProblem("replica-updates", sev, fmt.Sprintf("%s does not log what it replicates", db.Hostname),
			"This server is a replica, and what it applies from its source is not written to its own binary log, so a reader of this server sees none of it. Turn log_replica_updates on in the option file and restart.")
		p.Fix = "you"
		out = append(out, p)
	}
	if !st.MariaDB && st.GTIDMode != "" && st.GTIDMode != "ON" {
		p := newCDCProblem("gtid", "info", fmt.Sprintf("GTIDs are off on %s", db.Hostname),
			"A reader then keeps a file and position, which mean nothing on another server: after a failover it must take a new snapshot. Turning GTIDs on is done in steps, with every replica.")
		p.Fix = "you"
		out = append(out, p)
	}
	if st.ExpireSeconds == 0 {
		p := newCDCProblem("expire", "info", fmt.Sprintf("The binary logs of %s never expire", db.Hostname),
			fmt.Sprintf("The server keeps %d of them, %s, and they grow until the disk is full. Keep a week, or as long as your slowest reader needs.", st.Logs, bytesWords(st.LogsBytes)))
		p.Fix, p.SQL = "approval", persist+" binlog_expire_logs_seconds = 604800;"
		out = append(out, p)
	}
	return out
}

// cdcMongoChecks is what a MongoDB deployment's settings mean for change
// streams.
func cdcMongoChecks(db Database, st *tunnel.MongoCDCStatus, set CDCSettings) []cdcProblem {
	var out []cdcProblem
	if st.ReplicaSet == "" && len(st.Missing) == 0 {
		p := newCDCProblem("standalone", "info", fmt.Sprintf("MongoDB on %s runs on its own, not as a replica set", db.Hostname),
			"A server on its own has no oplog, so it has no change streams: nothing can read its changes. A replica set of one member is enough; it needs a restart with replication.replSetName set.")
		p.Fix = "you"
		return append(out, p)
	}
	if st.PreImages > 0 && (st.PreImageExpire == "" || st.PreImageExpire == "off") && st.PreImageBytes > int64(set.KeepGB)<<30 {
		p := newCDCProblem("pre-images", "warning", fmt.Sprintf("Pre- and post-images take %s on %s", bytesWords(st.PreImageBytes), db.Hostname),
			fmt.Sprintf("%d collections keep the whole document before and after each change, and they are kept as long as the oplog. Expiring them sooner frees the room; a reader away longer than that then gets changes without them.", st.PreImages))
		secs := max(st.WindowSeconds, 3600)
		p.Fix, p.SQL = "you", fmt.Sprintf("db.adminCommand({ setClusterParameter: { changeStreamOptions: { preAndPostImages: { expireAfterSeconds: %d } } } })", secs)
		out = append(out, p)
	}
	return out
}

func cdcLogSubject(k cdcKey, kind string) string {
	return fmt.Sprintf("cdc-log:%s:%d:%s", k.AssetID, k.Port, kind)
}

// cdcLogGroups puts the MySQL and MongoDB databases together by server,
// each server's in name order.
func cdcLogGroups(dbs []Database) map[cdcKey][]Database {
	out := map[cdcKey][]Database{}
	for _, d := range dbs {
		if d.Engine != tunnel.EngineMySQL && d.Engine != tunnel.EngineMongoDB {
			continue
		}
		k := cdcKey{d.AssetID, d.Port}
		out[k] = append(out[k], d)
	}
	for k := range out {
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].Name < out[k][j].Name })
	}
	return out
}

// cdcLogJob reads a MySQL or MongoDB server through db.
func (a *API) cdcLogJob(ctx context.Context, db Database) (CDCLogServer, error) {
	var d CDCLogServer
	octx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	res, err := a.replicaJob(octx, "system", db, tunnel.GrantBackup{Job: tunnel.BackupJobCDC, CDC: &tunnel.GrantCDC{Op: tunnel.CDCStatus}, Reason: "cdc status"}, nil)
	if err != nil {
		return d, err
	}
	if !res.OK {
		return d, fmt.Errorf("%s", res.Error)
	}
	d.My, d.Mongo = res.MyCDC, res.MongoCDC
	if d.My == nil && d.Mongo == nil {
		return d, fmt.Errorf("the agent on %s did not answer the change capture step; it may be older than this console", db.Hostname)
	}
	return d, nil
}

// watchCDCLog reads a MySQL or MongoDB server through the first of its
// databases that answers, and rings or quiets the bell.
func (a *API) watchCDCLog(ctx context.Context, key cdcKey, group []Database, now time.Time) {
	if len(group) == 0 {
		return
	}
	if err := a.store.ensureCDCServer(ctx, key); err != nil {
		a.log.Error("cdc watch: cannot record the server", "asset", key.AssetID, "error", err)
		return
	}
	var (
		reading CDCLogServer
		via     Database
		ok      bool
		lastErr error
	)
	for i, db := range group {
		if i >= cdcGroupMax {
			break
		}
		if !db.TunnelConnected {
			lastErr = fmt.Errorf("the agent on %s is not connected", db.Hostname)
			continue
		}
		d, err := a.cdcLogJob(ctx, db)
		if err != nil {
			lastErr = err
			continue
		}
		reading, via, ok = d, db, true
		break
	}
	if !ok {
		msg := "no database on this server could be read"
		if lastErr != nil {
			msg = lastErr.Error()
		}
		_ = a.store.setCDCError(ctx, key, msg)
		return
	}
	srv, err := a.store.cdcServer(ctx, key)
	if err != nil {
		a.log.Error("cdc watch: cannot read the server", "asset", key.AssetID, "error", err)
		return
	}
	prev, err := a.store.cdcLogServer(ctx, key, via.Engine)
	if err != nil {
		a.log.Error("cdc watch: cannot read the server", "asset", key.AssetID, "error", err)
		return
	}
	reading.Readers = cdcLogMerge(prev.Readers, cdcLogSeen(reading), now)
	a.cdcLogHosts(ctx, reading.Readers)

	link := "/databases/" + via.ID + "?panel=cdc"
	open := map[string]bool{}
	for _, k := range prev.Alerted {
		open[k] = true
	}
	alerted := []string{}
	for _, p := range cdcLogProblems(via, reading, srv.Settings, now) {
		if !strings.HasPrefix(p.Kind, "away:") {
			continue
		}
		alerted = append(alerted, p.Kind)
		if open[p.Kind] {
			delete(open, p.Kind)
			continue
		}
		a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: p.Severity, Audience: AudienceAdmins,
			Title: p.Title, Detail: p.Detail, Link: link, Subject: cdcLogSubject(key, p.Kind)})
		a.auditDB(ctx, "db.cdc_away", "warning", "system", via.Hostname, p.Title+". "+p.Detail)
	}
	for k := range open {
		why := "No longer true at the last reading"
		for _, r := range reading.Readers {
			if "away:"+r.key() == k && r.Here {
				why = "The reader is back"
				a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "info", Audience: AudienceAdmins,
					Title: fmt.Sprintf("%s reads %s again", r.words(), via.Hostname), Link: link})
			}
		}
		a.closeAlerts(ctx, cdcLogSubject(key, k), why)
	}
	reading.Alerted = alerted
	if err := a.store.saveCDCLog(ctx, key, reading, now); err != nil {
		a.log.Error("cdc watch: cannot record", "asset", key.AssetID, "error", err)
	}
}

// cdcLogHosts names the Argus servers the readers are on.
func (a *API) cdcLogHosts(ctx context.Context, rs []CDCLogReader) {
	var addrs []string
	for _, r := range rs {
		if r.Host != "" {
			addrs = append(addrs, r.Host)
		}
	}
	hosts, err := a.store.cdcReaderHosts(ctx, addrs)
	if err != nil {
		return
	}
	for i := range rs {
		rs[i].ArgusHost = hosts[rs[i].Host]
	}
}
