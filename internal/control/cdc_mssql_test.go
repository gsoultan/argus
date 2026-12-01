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

// msCDCAgent answers change capture steps the way a SQL Server's agent
// would, with a capture job that stops again after every start.
type msCDCAgent struct {
	t     *testing.T
	pub   ed25519.PublicKey
	mu    sync.Mutex
	st    tunnel.MSCDCStatus
	steps []string
	// restarts makes a start-job take: the job runs at the next status.
	restarts bool
}

func (f *msCDCAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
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
		b := *g.Backup
		f.mu.Lock()
		op := b.CDC.Op
		if b.CDC.Job != "" {
			op += " " + b.CDC.Job
		}
		f.steps = append(f.steps, op)
		st := f.st
		st.Jobs = append([]tunnel.MSCDCJob(nil), f.st.Jobs...)
		if b.CDC.Op == tunnel.CDCStartJob {
			st.Started = "cdc.sales_" + b.CDC.Job
		}
		f.mu.Unlock()
		_ = tunnel.WriteFrame(ag, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(tunnel.BackupResult{OK: true, MSCDC: &st}))
	}()
	return ctrl, tunnel.Answer{OK: true}, nil
}

func (f *msCDCAgent) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.steps
	f.steps = nil
	return out
}

func msCDCReading() tunnel.MSCDCStatus {
	return tunnel.MSCDCStatus{Version: "16.0", Platform: "Linux", Enabled: true, AgentState: "Running", LogReuseWait: "REPLICATION",
		Recovery: "FULL", LatencyS: 2, LogUsedPct: 12,
		Jobs: []tunnel.MSCDCJob{
			{Type: "capture", Name: "cdc.sales_capture", Enabled: true, Running: false},
			{Type: "cleanup", Name: "cdc.sales_cleanup", Enabled: true, LastOutcome: "succeeded", RetentionMin: 4320},
		},
		Instances: []tunnel.MSCDCInstance{{Name: "dbo_orders", Source: "[dbo].[orders]", Missing: 1, MissingCol: "discount"}},
		Readers:   []tunnel.MSCDCReader{{App: "Debezium", Host: "kafka-connect-01", Login: "cdc_reader"}},
	}
}

// A capture job that stops is started again by itself, three times in an
// hour at most; the fourth time Argus stops and rings the bell. A job
// someone turned off is never started, and turning "fix what loses
// nothing" off stops the restarts.
func TestCDCMSRestartsAndGivesUp(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &msCDCAgent{t: t, pub: pub, st: msCDCReading()}
	a.openAgent = f.open
	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineMSSQL, Name: "sales", Port: 1433}, admin)
	if err != nil {
		t.Fatal(err)
	}
	db, _ = s.Database(ctx, db.ID)
	seq, _, _ := s.LatestConsoleAlertSeq(ctx)

	now := time.Now().UTC()
	for i := range 3 {
		a.watchCDCMS(ctx, db, now.Add(time.Duration(i)*10*time.Minute))
		if got := f.took(); strings.Join(got, ",") != "status,start-job capture,status" {
			t.Fatalf("round %d: %v", i, got)
		}
	}
	a.watchCDCMS(ctx, db, now.Add(30*time.Minute))
	if got := f.took(); strings.Join(got, ",") != "status" {
		t.Fatalf("a fourth start in the hour: %v", got)
	}
	d, _ := s.cdcMSDatabase(ctx, db.ID)
	if len(d.Restarts) != 4 || !d.Restarts[0].GaveUp || d.Restarts[1].Job != "capture" || !d.Restarts[1].OK {
		t.Fatalf("restarts: %+v", d.Restarts)
	}
	if len(d.Readers) != 1 || !d.Readers[0].Here || d.Reading == nil || d.Reading.Instances[0].MissingCol != "discount" {
		t.Errorf("reading: %+v", d)
	}
	alerts, _ := s.ConsoleAlertsSince(ctx, seq, time.Now().Add(time.Hour), 100)
	var started, gaveUp, stopped int
	for _, al := range alerts {
		switch {
		case strings.HasPrefix(al.Title, "Argus started the capture job"):
			started++
		case strings.Contains(al.Title, "stopped 3 times in an hour") && al.Severity == "critical":
			gaveUp++
		case strings.Contains(al.Title, "is not running"):
			stopped++
		}
	}
	if started != 3 || gaveUp != 1 || stopped != 1 {
		t.Errorf("alerts: %d started, %d gave up, %d not running; %+v", started, gaveUp, stopped, alerts)
	}
	// Still given up later in the same hour: no more tries, no second bell.
	a.watchCDCMS(ctx, db, now.Add(40*time.Minute))
	if got := f.took(); strings.Join(got, ",") != "status" {
		t.Fatalf("tried again within the hour: %v", got)
	}

	// Turned off by someone: left off, and said so.
	f.mu.Lock()
	f.st.Jobs[0].Enabled = false
	f.mu.Unlock()
	a.watchCDCMS(ctx, db, now.Add(3*time.Hour))
	if got := f.took(); strings.Join(got, ",") != "status" {
		t.Errorf("a disabled job was started: %v", got)
	}

	// With "fix what loses nothing" off, a stopped job only rings.
	f.mu.Lock()
	f.st.Jobs[0].Enabled = true
	f.mu.Unlock()
	set := DefaultCDCSettings
	set.Autofix = false
	if err := s.setCDCSettings(ctx, cdcKey{db.AssetID, db.Port}, set, admin); err != nil {
		t.Fatal(err)
	}
	a.watchCDCMS(ctx, db, now.Add(6*time.Hour))
	if got := f.took(); strings.Join(got, ",") != "status" {
		t.Errorf("started with autofix off: %v", got)
	}
}

func TestCDCMSProblems(t *testing.T) {
	db := Database{ID: "d1", Name: "sales", Hostname: "sql-01"}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	st := msCDCReading()
	set := DefaultCDCSettings
	kinds := func(ps []cdcMSProblem) string {
		var k []string
		for _, p := range ps {
			k = append(k, p.Kind)
		}
		return strings.Join(k, ",")
	}
	if got := kinds(cdcMSProblems(db, &st, nil, set, now)); got != "capture" {
		t.Errorf("stopped capture: %s", got)
	}
	// Agent down hides the jobs' own problems: they follow from it.
	down := msCDCReading()
	down.AgentState = "Stopped"
	if got := kinds(cdcMSProblems(db, &down, nil, set, now)); got != "agent" {
		t.Errorf("agent down: %s", got)
	}
	if got := cdcMSFixes(&down); len(got) != 0 {
		t.Errorf("Agent on Linux cannot be started alone, yet: %v", got)
	}
	down.Platform = "Windows"
	if got := cdcMSFixes(&down); strings.Join(got, ",") != "agent" {
		t.Errorf("Windows fixes: %v", got)
	}
	// A reader away for more than half of the 3-day retention rings, with
	// what is left.
	ok := msCDCReading()
	ok.Jobs[0].Running = true
	readers := []CDCMSReader{{App: "Debezium", Host: "kafka-connect-01", LastSeen: now.Add(-40 * time.Hour)}}
	ps := cdcMSProblems(db, &ok, readers, set, now)
	if len(ps) != 1 || !strings.HasPrefix(ps[0].Kind, "away:") || !strings.Contains(ps[0].Title, "Debezium on kafka-connect-01 has not read changes from sales for 40 h") ||
		!strings.Contains(ps[0].Detail, "In about 32 h the cleanup job deletes") {
		t.Errorf("away: %+v", ps)
	}
	readers[0].LastSeen = now.Add(-30 * time.Hour)
	if got := kinds(cdcMSProblems(db, &ok, readers, set, now)); got != "" {
		t.Errorf("under half the window: %s", got)
	}
	// A failed cleanup is started again; a full log waiting on capture rings.
	ok.Jobs[1].LastOutcome = "failed"
	ok.LogUsedPct = 91
	if got := kinds(cdcMSProblems(db, &ok, nil, set, now)); got != "cleanup,log" {
		t.Errorf("cleanup and log: %s", got)
	}
	if got := cdcMSFixes(&ok); strings.Join(got, ",") != "cleanup" {
		t.Errorf("fixes: %v", got)
	}
}

// The panel says who fixes each problem: a stopped job is Argus's while
// "fix what loses nothing" is on and a statement through approval when it
// is off; a reader that stays away gets a longer retention to run.
func TestCDCMSPanelProblems(t *testing.T) {
	db := Database{ID: "d1", Name: "sales", Hostname: "sql-01"}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	st := msCDCReading()
	readers := []CDCMSReader{{App: "Debezium", Host: "k", LastSeen: now.Add(-40 * time.Hour)}}
	set := DefaultCDCSettings
	ps := cdcMSPanelProblems(db, &st, CDCMSDatabase{Readers: readers}, set, now)
	if len(ps) != 2 || ps[0].Fix != "argus" || ps[0].SQL != "" || ps[1].Fix != "approval" ||
		ps[1].SQL != "EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = 8640;" {
		t.Fatalf("%+v", ps)
	}
	// Given up within the hour: the person's, with the statement.
	gave := CDCMSDatabase{Restarts: []CDCMSRestart{{At: now.Add(-5 * time.Minute), Job: "capture", GaveUp: true}}}
	if ps := cdcMSPanelProblems(db, &st, gave, set, now); ps[0].Fix != "approval" || ps[0].SQL == "" {
		t.Errorf("after giving up: %+v", ps)
	}
	set.Autofix = false
	ps = cdcMSPanelProblems(db, &st, CDCMSDatabase{}, set, now)
	if len(ps) != 1 || ps[0].Fix != "approval" || ps[0].SQL != "EXEC sys.sp_cdc_start_job @job_type = N'capture';" {
		t.Fatalf("autofix off: %+v", ps)
	}
	if ps := cdcMSPanelProblems(db, nil, CDCMSDatabase{}, set, now); ps == nil || len(ps) != 0 {
		t.Errorf("no reading must be an empty list, not null: %#v", ps)
	}
}

func TestCDCMSMergeReaders(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	known := []CDCMSReader{
		{App: "Debezium", Host: "a", FirstSeen: now.Add(-48 * time.Hour), LastSeen: now.Add(-time.Hour), Here: true},
		{App: "old", Host: "b", LastSeen: now.Add(-31 * 24 * time.Hour)},
	}
	out := cdcMSMergeReaders(known, []tunnel.MSCDCReader{{App: "Debezium", Host: "a"}, {App: "new", Host: "c"}}, now)
	if len(out) != 2 || !out[0].Here || !out[1].Here {
		t.Fatalf("%+v", out)
	}
	for _, r := range out {
		if r.App == "Debezium" && !r.FirstSeen.Equal(now.Add(-48*time.Hour)) {
			t.Errorf("first seen moved: %+v", r)
		}
	}
	out = cdcMSMergeReaders(out, nil, now.Add(time.Hour))
	if out[0].Here || out[1].Here {
		t.Errorf("gone readers still here: %+v", out)
	}
}
