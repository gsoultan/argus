package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A node is added for what it is for. A standby asked to apply changes an
// hour late has the delay set on its own server and read back, may be paused
// and resumed, and is never put in the cluster. A failover node makes the
// cluster when there is none and joins it when there is. A standby switched
// to failover loses its delay first; a failover node switched to standby
// leaves the cluster, except the last replica, which would leave a cluster
// of one.
func TestReplicaPurposeStandbyDelayAndFailover(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &clusterAgents{t: t, pub: pub, servers: map[string]*labServer{}}
	a.openAgent = f.open
	approver, _ := newAccount(t, s, "approver")
	a.UserTokens["approver-token"] = approver

	pa, _ := enrolledAsset(t, s, h)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.4.10' WHERE id::text = $1`, pa.ID)
	f.servers[pa.Hostname] = &labServer{running: true, lsn: 5000}
	hosts := []string{pa.Hostname}
	nodes := make([]Asset, 4)
	for i := range nodes {
		nodes[i], _ = enrolledAsset(t, s, h)
		_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = $2 WHERE id::text = $1`, nodes[i].ID, "10.0.4."+string(rune('1'+i))+"1")
		f.servers[nodes[i].Hostname] = &labServer{running: true}
		hosts = append(hosts, nodes[i].Hostname)
	}
	for _, host := range hosts {
		if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, host); err != nil {
			t.Fatal(err)
		}
	}
	primary, err := s.CreateDatabase(ctx, Database{AssetID: pa.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/databases/" + primary.ID + "/replicas"
	ask := func(node Asset, name, extra string, want int) DatabaseReplica {
		t.Helper()
		w := do(t, h, http.MethodPost, path, "admin-token", `{"assetId":"`+node.ID+`","name":"`+name+`","reason":"in case"`+extra+`}`)
		if w.Code != want {
			t.Fatalf("ask %s: %d %s, want %d", name, w.Code, w.Body, want)
		}
		var r DatabaseReplica
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}
	made := func(rep DatabaseReplica) DatabaseReplica {
		t.Helper()
		if w := do(t, h, http.MethodPost, "/api/v1/requests/"+*rep.RequestID+"/decision", "approver-token", `{"decision":"approved"}`); w.Code != http.StatusOK {
			t.Fatalf("decide: %d %s", w.Code, w.Body)
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			r, err := s.Replica(ctx, rep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if r.State == "failed" {
				t.Fatalf("not made: %+v", r)
			}
			// done is set before the node's purpose is settled (a cluster
			// counts only nodes that are done), so wait for the run's last
			// word: the db.replica_done audit, written after it. Reading at
			// done alone raced the cluster step on a slow CI runner.
			var finished bool
			_ = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events WHERE action = 'db.replica_done' AND target = $1)`,
				r.Hostname).Scan(&finished)
			if r.State == "done" && finished {
				if r, err = s.Replica(ctx, rep.ID); err != nil {
					t.Fatal(err)
				}
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("still %s", r.State)
			}
		}
	}
	call := func(method, p, body string, want int) StandbyReplay {
		t.Helper()
		w := do(t, h, method, path+"/"+p, "admin-token", body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, p, w.Code, w.Body, want)
		}
		var out StandbyReplay
		if strings.Contains(w.Body.String(), `"replay"`) {
			_ = json.Unmarshal(w.Body.Bytes(), &out)
		} else {
			_ = json.Unmarshal(w.Body.Bytes(), &out.Replica)
		}
		return out
	}
	members := func() []string {
		t.Helper()
		c, err := s.ClusterOf(ctx, primary.ID)
		if err != nil {
			return nil
		}
		var out []string
		for _, m := range c.Members {
			if m.Role != "primary" {
				out = append(out, m.Name)
			}
		}
		return out
	}

	// Refused before anything is asked.
	ask(nodes[0], "s1", `,"purpose":"failover","applyDelayS":3600`, http.StatusBadRequest)
	ask(nodes[0], "s1", `,"purpose":"spare"`, http.StatusBadRequest)
	ask(nodes[0], "s1", `,"applyDelayS":604801`, http.StatusBadRequest)

	// A standby an hour late: the delay is set on the standby, read back,
	// and the node stays out of any cluster.
	s1 := made(ask(nodes[0], "s1", `,"purpose":"standby","applyDelayS":3600`, http.StatusAccepted))
	if s1.Purpose != PurposeStandby || s1.ApplyDelayS != 3600 || !strings.Contains(s1.Detail, "applies changes 1 h late") {
		t.Fatalf("standby: %+v", s1)
	}
	if got := f.server(nodes[0].Hostname); got.delayS != 3600 {
		t.Fatalf("the standby's own delay: %d", got.delayS)
	}
	if members() != nil {
		t.Fatalf("a standby made a cluster: %v", members())
	}
	var req AccessRequest
	_ = s.pool.QueryRow(ctx, `SELECT justification FROM access_requests WHERE id = $1::uuid`, *s1.RequestID).Scan(&req.Justification)
	if !strings.Contains(req.Justification, "a standby applying changes 1 h late") {
		t.Fatalf("the approver is not told: %q", req.Justification)
	}

	// Paused and resumed from Argus, each recorded.
	got := call(http.MethodPost, s1.ID+"/pause", "", http.StatusOK)
	if !got.Replay.Paused || got.Replica.PausedAt == nil || got.Replica.PausedBy == "" {
		t.Fatalf("paused: %+v", got)
	}
	if got = call(http.MethodGet, s1.ID+"/replay", "", http.StatusOK); !got.Replay.Paused || got.Replay.ApplyDelayS != 3600 {
		t.Fatalf("replay: %+v", got)
	}
	if got = call(http.MethodPost, s1.ID+"/resume", "", http.StatusOK); got.Replay.Paused || got.Replica.PausedAt != nil {
		t.Fatalf("resumed: %+v", got)
	}
	var paused, resumed int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action = 'db.replica_paused'), count(*) FILTER (WHERE action = 'db.replica_resumed')
		FROM audit_events WHERE target = $1`, nodes[0].Hostname).Scan(&paused, &resumed)
	if paused != 1 || resumed != 1 {
		t.Fatalf("audit: %d paused, %d resumed", paused, resumed)
	}
	// A pause made outside Argus is found when read.
	f.server(nodes[0].Hostname).paused = true
	if got = call(http.MethodGet, s1.ID+"/replay", "", http.StatusOK); got.Replica.PausedAt == nil || got.Replica.PausedBy != "outside Argus" {
		t.Fatalf("a pause from outside: %+v", got.Replica)
	}
	f.server(nodes[0].Hostname).paused = false
	call(http.MethodGet, s1.ID+"/replay", "", http.StatusOK)

	// The first failover node makes the cluster; the second joins it.
	f1 := made(ask(nodes[1], "f1", `,"purpose":"failover"`, http.StatusAccepted))
	if !strings.Contains(f1.Detail, "made a cluster") || strings.Join(members(), ",") != "f1" {
		t.Fatalf("first failover node: %+v %v", f1, members())
	}
	f2 := made(ask(nodes[2], "f2", `,"purpose":"failover"`, http.StatusAccepted))
	if !strings.Contains(f2.Detail, "joined the cluster") || strings.Join(members(), ",") != "f1,f2" {
		t.Fatalf("second failover node: %+v %v", f2, members())
	}
	// A failover node is never paused.
	call(http.MethodPost, f2.ID+"/pause", "", http.StatusConflict)

	// The delayed standby switched to failover: delay off first, then in.
	f.server(nodes[0].Hostname).paused = true
	_ = s.setReplicaPaused(ctx, s1.ID, new(time.Time), admin)
	got = call(http.MethodPut, s1.ID, `{"purpose":"failover"}`, http.StatusOK)
	if got.Replica.Purpose != PurposeFailover || got.Replica.ApplyDelayS != 0 || got.Replica.PausedAt != nil ||
		f.server(nodes[0].Hostname).delayS != 0 || f.server(nodes[0].Hostname).paused || strings.Join(members(), ",") != "f1,f2,s1" {
		t.Fatalf("standby to failover: %+v %v", got.Replica, members())
	}
	// A delay on a failover node is refused.
	call(http.MethodPut, f1.ID, `{"applyDelayS":600}`, http.StatusBadRequest)

	// Back to standby: each leaves the cluster, until the last replica.
	call(http.MethodPut, f2.ID, `{"purpose":"standby","applyDelayS":1800}`, http.StatusOK)
	call(http.MethodPut, s1.ID, `{"purpose":"standby"}`, http.StatusOK)
	if strings.Join(members(), ",") != "f1" || f.server(nodes[2].Hostname).delayS != 1800 {
		t.Fatalf("left: %v, delay %d", members(), f.server(nodes[2].Hostname).delayS)
	}
	w := do(t, h, http.MethodPut, path+"/"+f1.ID, "admin-token", `{"purpose":"standby"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "only replica") {
		t.Fatalf("the last replica left: %d %s", w.Code, w.Body)
	}
	var added, removed int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action = 'db.cluster_member_added'), count(*) FILTER (WHERE action = 'db.cluster_member_removed')
		FROM audit_events WHERE target = $1`, pa.Hostname).Scan(&added, &removed)
	if added != 2 || removed != 2 {
		t.Fatalf("audit: %d added, %d removed", added, removed)
	}
}

// A delayed standby is behind only past its delay, a paused one only when it
// stops streaming.
func TestReplicaBehindCountsTheDelay(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		rep  DatabaseReplica
		lag  float64
		want bool
	}{
		{DatabaseReplica{}, 30, false},
		{DatabaseReplica{}, 61, true},
		{DatabaseReplica{}, -1, true},
		{DatabaseReplica{ApplyDelayS: 3600}, 3640, false},
		{DatabaseReplica{ApplyDelayS: 3600}, 3700, true},
		{DatabaseReplica{PausedAt: &now}, 86400, false},
		{DatabaseReplica{PausedAt: &now}, -1, true},
	} {
		if got := replicaBehind(c.rep, c.lag); got != c.want {
			t.Errorf("%+v at %v: %v", c.rep, c.lag, got)
		}
	}
}
