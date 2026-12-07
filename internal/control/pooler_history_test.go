package control

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"
)

/*
A pooler's charts: each service in a usage report folds into its own
5-minute bucket by server and port with the heartbeat that carries it, a
stopped service counts as a report with nothing measured, figures that
cannot be true are dropped rather than charted, and only the fleet roles
read it, as the server's own metrics.
*/

func TestPoolerHistoryFoldsEachServiceByPort(t *testing.T) {
	a, s, h, _ := enrollAPI(t)
	operator, _ := newAccount(t, s, "operator")
	a.UserTokens["operator-token"] = operator
	ctx := context.Background()
	asset, cred := enrolledAsset(t, s, h)

	now := time.Now().UTC()
	b0 := now.Truncate(historyBucket).Add(-time.Hour)
	beat := func(at time.Time, poolers string) {
		t.Helper()
		body := fmt.Sprintf(`{"hostname":%q,"version":"0.9.9","usage":{"at":%q,"mem_total":1000,"mem_available":500,`+
			`"swap_total":0,"swap_free":0,"disks":[],"poolers":%s}}`, asset.Hostname, at.Format(time.RFC3339), poolers)
		if w := do(t, h, http.MethodPost, "/api/v1/report/heartbeat", cred, body); w.Code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", w.Code, w.Body)
		}
	}
	pool := func(cpu, tps, qps, wait float64, clients, fds int) string {
		return fmt.Sprintf(`{"port":6432,"kind":"pool","database":"shop","running":true,"clients":%d,"servers":12,`+
			`"in_use":5,"waiting":0,"max_conns":20,"cpu":%g,"memory":31457280,"fds":%d,"fd_limit":776,`+
			`"tps":%g,"qps":%g,"wait_ms":%g}`, clients, cpu, fds, tps, qps, wait)
	}
	proxy := `{"port":6500,"kind":"proxy","running":true,"clients":3,"servers":2,"max_conns":19,"tps":5,"qps":9}`
	beat(b0.Add(30*time.Second), `[`+pool(2, 100, 300, 0.5, 40, 60)+`,`+proxy+`]`)
	beat(b0.Add(90*time.Second), `[`+pool(4, 300, 500, 1.5, 90, 110)+`,`+proxy+`]`)
	// Stopped a while later: reported, nothing measured.
	beat(b0.Add(20*time.Minute), `[{"port":6432,"kind":"pool","database":"shop","running":false,"max_conns":20}]`)
	// An agent sending what cannot be true: the figures go, the report stays.
	beat(b0.Add(40*time.Minute), `[{"port":6432,"kind":"pool","running":true,"clients":-5,"cpu":900,"tps":-1,"qps":4,"fds":-3}]`)

	get := func(port, rng, token string) (PoolerMetrics, int) {
		t.Helper()
		w := do(t, h, http.MethodGet, "/api/v1/assets/"+asset.ID+"/poolers/"+port+"?range="+rng, token, "")
		var m PoolerMetrics
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m, w.Code
	}
	m, code := get("6432", "6h", "admin-token")
	if code != http.StatusOK || !m.Reported || m.StepSeconds != 300 || len(m.Points) != 3 {
		t.Fatalf("6h = %d %+v, want three points", code, m)
	}
	p := m.Points[0]
	eq := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || math.Abs(*got-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if !p.At.Equal(b0) || p.Samples != 2 || p.Running != 2 {
		t.Errorf("first bucket %+v", p)
	}
	eq("cpu", p.CPU, 3)
	eq("cpu peak", p.CPUMax, 4)
	eq("tps", p.TPS, 200)
	eq("tps peak", p.TPSMax, 300)
	eq("qps", p.QPS, 400)
	eq("wait", p.WaitMS, 1)
	eq("clients peak", p.Clients, 90)
	eq("descriptors peak", p.FDs, 110)
	eq("descriptor limit", p.FDLimit, 776)
	eq("memory", p.Memory, 31457280)
	eq("server connections", p.MaxConns, 20)
	if stopped := m.Points[1]; stopped.Samples != 1 || stopped.Running != 0 || stopped.TPS != nil || stopped.Clients != nil {
		t.Errorf("a stopped report charted %+v", stopped)
	}
	if bad := m.Points[2]; bad.CPU != nil || bad.TPS != nil || bad.FDs != nil || bad.Clients == nil || *bad.Clients != 0 {
		t.Errorf("figures that cannot be true were charted: %+v", bad)
	}
	if m.Latest == nil || m.Latest.Port != 6432 || m.LatestAt == nil {
		t.Errorf("latest = %+v at %v, want the last report's 6432", m.Latest, m.LatestAt)
	}

	// The proxy on the same server is a series of its own.
	if m, _ := get("6500", "6h", "admin-token"); len(m.Points) != 1 || m.Points[0].TPS == nil || *m.Points[0].TPS != 5 || m.Latest != nil {
		t.Errorf("the proxy = %+v, want one point of its own and no latest (the last report did not name it)", m)
	}
	if _, code := get("6432", "90d", "admin-token"); code != http.StatusBadRequest {
		t.Errorf("a range past what is kept: %d", code)
	}
	if _, code := get("nope", "6h", "admin-token"); code != http.StatusBadRequest {
		t.Errorf("a port that is not one: %d", code)
	}
	if _, code := get("6432", "6h", "operator-token"); code != http.StatusForbidden {
		t.Errorf("an operator read a pooler's metrics: %d", code)
	}

	old := now.Add(-historyRetention - time.Hour).Truncate(historyBucket)
	if _, err := s.pool.Exec(ctx, `INSERT INTO pooler_history (hostname, port, bucket, kind, samples) VALUES ($1, 6432, $2, 'pool', 1)`,
		asset.Hostname, old); err != nil {
		t.Fatal(err)
	}
	if err := s.prunePoolerHistory(ctx, now); err != nil {
		t.Fatal(err)
	}
	var left, gone int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE bucket > $2), count(*) FILTER (WHERE bucket <= $2)
		FROM pooler_history WHERE hostname = $1`, asset.Hostname, old).Scan(&left, &gone)
	if left != 4 || gone != 0 {
		t.Errorf("after prune: %d kept, %d old left", left, gone)
	}
}

func TestBoundedPoolersKeepsOnePerPort(t *testing.T) {
	in := []HostPooler{{Port: 6432, Kind: "pool"}, {Port: 6432, Kind: "pool"}, {Port: 0, Kind: "pool"},
		{Port: 6433, Kind: "bouncer"}, {Port: 6500, Kind: "proxy", Database: "x"}}
	out := boundedPoolers(in)
	if len(out) != 2 || out[0].Port != 6432 || out[1].Port != 6500 || out[1].Database != "" {
		t.Errorf("bounded = %+v", out)
	}
	many := make([]HostPooler, 50)
	for i := range many {
		many[i] = HostPooler{Port: 7000 + i, Kind: "pool"}
	}
	if n := len(boundedPoolers(many)); n != maxHostPoolers {
		t.Errorf("kept %d of 50, want %d", n, maxHostPoolers)
	}
}
