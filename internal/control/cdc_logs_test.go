package control

import (
	"context"
	"crypto/ed25519"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// logCDCAgent answers the change capture reading the way a MySQL or MongoDB
// server's agent would.
type logCDCAgent struct {
	t     *testing.T
	pub   ed25519.PublicKey
	mu    sync.Mutex
	my    tunnel.MyCDCStatus
	reads int
}

func (f *logCDCAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || g.Backup == nil {
		f.t.Errorf("a grant the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	ctrl, ag := net.Pipe()
	go func() {
		defer ag.Close()
		f.mu.Lock()
		f.reads++
		st := f.my
		st.Readers = append([]tunnel.MyCDCReader(nil), f.my.Readers...)
		f.mu.Unlock()
		_ = tunnel.WriteFrame(ag, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(tunnel.BackupResult{OK: true, MyCDC: &st}))
	}()
	return ctrl, tunnel.Answer{OK: true}, nil
}

func (f *logCDCAgent) set(readers ...tunnel.MyCDCReader) {
	f.mu.Lock()
	f.my.Readers = readers
	f.mu.Unlock()
}

// A binlog reader is remembered after it goes. Once it has been away for
// more than half the binary logs' expiry the bell rings, once, with the
// time it has left; when it is back the alert closes and a note says so.
// Two databases on one server are one server: read once a round.
func TestCDCLogRemembersAwayReader(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	debezium := tunnel.MyCDCReader{User: "cdc", Host: "10.0.0.9", GTID: true, Seconds: 30}
	f := &logCDCAgent{t: t, pub: pub, my: tunnel.MyCDCStatus{Version: "8.4.3", LogBin: true, Format: "ROW", RowImage: "FULL",
		GTIDMode: "ON", ExpireSeconds: 3 * 86400, Logs: 4, LogsBytes: 1 << 30}}
	f.set(debezium)
	a.openAgent = f.open
	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shop", "billing"} {
		if _, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineMySQL, Name: name, Port: 3306}, admin); err != nil {
			t.Fatal(err)
		}
	}
	key0 := cdcKey{asset.ID, 3306}
	seq, _, _ := s.LatestConsoleAlertSeq(ctx)
	now := time.Now().UTC()

	a.WatchCDC(ctx, now)
	if f.reads != 1 {
		t.Fatalf("one server read %d times in a round", f.reads)
	}
	d, err := s.cdcLogServer(ctx, key0, tunnel.EngineMySQL)
	if err != nil {
		t.Fatal(err)
	}
	if d.My == nil || len(d.Readers) != 1 || !d.Readers[0].Here || d.Readers[0].What != "GTID" || d.WatchedAt == nil {
		t.Fatalf("first reading: %+v", d)
	}

	f.set()
	a.WatchCDC(ctx, now.Add(time.Hour))
	a.WatchCDC(ctx, now.Add(40*time.Hour))
	a.WatchCDC(ctx, now.Add(41*time.Hour))
	d, _ = s.cdcLogServer(ctx, key0, tunnel.EngineMySQL)
	if len(d.Readers) != 1 || d.Readers[0].Here || len(d.Alerted) != 1 {
		t.Fatalf("away reader not remembered or not rung: %+v", d)
	}
	alerts, _ := s.ConsoleAlertsSince(ctx, seq, time.Now().Add(100*time.Hour), 100)
	var away []ConsoleAlert
	for _, al := range alerts {
		if strings.Contains(al.Title, "has not read the binary logs") {
			away = append(away, al)
		}
	}
	if len(away) != 1 || !strings.Contains(away[0].Title, "cdc on 10.0.0.9") || !strings.Contains(away[0].Detail, "In about 32 h") {
		t.Fatalf("away alerts: %+v", away)
	}

	f.set(debezium)
	a.WatchCDC(ctx, now.Add(42*time.Hour))
	d, _ = s.cdcLogServer(ctx, key0, tunnel.EngineMySQL)
	if len(d.Alerted) != 0 || !d.Readers[0].Here {
		t.Fatalf("back, but: %+v", d)
	}
	alerts, _ = s.ConsoleAlertsSince(ctx, seq, time.Now().Add(100*time.Hour), 100)
	var back, closed bool
	for _, al := range alerts {
		back = back || strings.Contains(al.Title, "reads "+asset.Hostname+" again")
		closed = closed || strings.Contains(al.Title, "has not read the binary logs") && al.Closed != ""
	}
	if !back || !closed {
		t.Errorf("back %v, closed %v: %+v", back, closed, alerts)
	}
}

func TestCDCLogMerge(t *testing.T) {
	now := time.Now().UTC()
	known := []CDCLogReader{
		{User: "cdc", Host: "10.0.0.9", What: "GTID", FirstSeen: now.Add(-48 * time.Hour), LastSeen: now.Add(-time.Hour), Here: true},
		{User: "old", Host: "10.0.0.8", What: "GTID", LastSeen: now.Add(-31 * 24 * time.Hour)},
	}
	got := cdcLogMerge(known, []CDCLogReader{{User: "cdc", Host: "10.0.0.9", What: "GTID"}, {App: "orders-sync", What: "shop.orders"}}, now)
	if len(got) != 2 {
		t.Fatalf("a reader gone 31 days is still kept, or a new one lost: %+v", got)
	}
	for _, r := range got {
		if !r.Here || !r.LastSeen.Equal(now) {
			t.Errorf("%+v", r)
		}
		if r.User == "cdc" && !r.FirstSeen.Equal(known[0].FirstSeen) {
			t.Errorf("first seen forgotten: %+v", r)
		}
	}
	got = cdcLogMerge(got, nil, now.Add(time.Minute))
	if got[0].Here || got[1].Here {
		t.Errorf("a reader not seen is still here: %+v", got)
	}
}

// What each setting means, and who fixes it.
func TestCDCLogProblems(t *testing.T) {
	db := Database{Hostname: "db1", Name: "shop"}
	set := DefaultCDCSettings
	now := time.Now().UTC()
	kinds := func(ps []cdcProblem) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Kind+"/"+p.Severity+"/"+p.Fix)
		}
		return strings.Join(out, ",")
	}

	my := &tunnel.MyCDCStatus{LogBin: true, Format: "MIXED", RowImage: "MINIMAL", GTIDMode: "OFF", Replica: true}
	got := cdcLogProblems(db, CDCLogServer{My: my}, set, now)
	if k := kinds(got); k != "format/info/approval,row-image/info/approval,replica-updates/info/you,gtid/info/you,expire/info/approval" {
		t.Errorf("no reader yet: %s", k)
	}
	if got[0].SQL != "SET PERSIST binlog_format = 'ROW';" {
		t.Errorf("format fix: %q", got[0].SQL)
	}
	// Once a reader depends on it, a setting is a warning.
	r := CDCLogReader{User: "cdc", Host: "10.0.0.9", What: "GTID", LastSeen: now, Here: true}
	got = cdcLogProblems(db, CDCLogServer{My: my, Readers: []CDCLogReader{r}}, set, now)
	if got[0].Severity != "warning" {
		t.Errorf("read, but %s", got[0].Severity)
	}
	if k := kinds(cdcLogProblems(db, CDCLogServer{My: &tunnel.MyCDCStatus{}}, set, now)); k != "log-bin/info/you" {
		t.Errorf("binlog off: %s", k)
	}

	// Away readers: none while within the share, one with time left past
	// it, and one with nothing left past the window.
	my = &tunnel.MyCDCStatus{LogBin: true, Format: "ROW", RowImage: "FULL", GTIDMode: "ON", ExpireSeconds: 86400, MariaDB: true}
	near := r
	near.Here, near.LastSeen = false, now.Add(-13*time.Hour)
	gone := CDCLogReader{User: "maxwell", Host: "10.0.0.7", What: "file and position", LastSeen: now.Add(-30 * time.Hour)}
	fresh := CDCLogReader{User: "x", LastSeen: now.Add(-time.Hour)}
	got = cdcLogProblems(db, CDCLogServer{My: my, Readers: []CDCLogReader{near, gone, fresh}}, set, now)
	if k := kinds(got); k != "away:|cdc|10.0.0.9|GTID/warning/approval,away:|maxwell|10.0.0.7|file and position/warning/you" {
		t.Fatalf("away: %s", k)
	}
	if got[0].SQL != "SET GLOBAL binlog_expire_logs_seconds = 172800;" || !strings.Contains(got[0].Detail, "In about 11 h") {
		t.Errorf("near: %+v", got[0])
	}
	if !strings.Contains(got[1].Detail, "is gone") {
		t.Errorf("gone: %+v", got[1])
	}

	// MongoDB: standalone, and the oplog window with a copyable resize.
	if k := kinds(cdcLogProblems(db, CDCLogServer{Mongo: &tunnel.MongoCDCStatus{}}, set, now)); k != "standalone/info/you" {
		t.Errorf("standalone: %s", k)
	}
	mg := &tunnel.MongoCDCStatus{ReplicaSet: "rs0", WindowSeconds: 7200, OplogMaxBytes: 1 << 30,
		PreImages: 2, PreImageExpire: "off", PreImageBytes: 11 << 30}
	stream := CDCLogReader{App: "debezium-orders", Host: "10.0.0.9", What: "shop.orders", LastSeen: now.Add(-90 * time.Minute)}
	got = cdcLogProblems(db, CDCLogServer{Mongo: mg, Readers: []CDCLogReader{stream}}, set, now)
	if k := kinds(got); k != "pre-images/warning/you,away:debezium-orders||10.0.0.9|shop.orders/warning/you" {
		t.Fatalf("mongo: %s", k)
	}
	if got[1].SQL != "db.adminCommand({ replSetResizeOplog: 1, size: 2048 })" || !strings.Contains(got[1].Title, "oplog") {
		t.Errorf("mongo away: %+v", got[1])
	}
}
