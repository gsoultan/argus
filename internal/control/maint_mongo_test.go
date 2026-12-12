package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestMoMaintDue(t *testing.T) {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	coll := func(name string, mut func(*tunnel.MoMaintCollection)) tunnel.MoMaintCollection {
		x := tunnel.MoMaintCollection{Name: name, Count: 1_000_000, DataBytes: 4 << 30, StorageBytes: 2 << 30, IndexBytes: 1 << 30}
		if mut != nil {
			mut(&x)
		}
		return x
	}
	// Validated a week ago, unless a case says otherwise.
	fresh := func(names ...string) map[string]moValidated {
		v := map[string]moValidated{}
		for _, n := range names {
			v[n] = moValidated{At: now.Add(-7 * 24 * time.Hour), OK: true}
		}
		return v
	}
	cases := []struct {
		name      string
		edit      func(s *tunnel.MoMaintSurvey)
		validated map[string]moValidated
		rules     []string
		check     func(t *testing.T, d []MaintDue)
	}{
		{name: "a healthy database validated this month is due nothing", edit: func(s *tunnel.MoMaintSurvey) {
			s.Collections = []tunnel.MoMaintCollection{coll("orders", nil)}
		}, validated: fresh("orders")},
		{name: "much free space on a replica set: compact the secondaries, and the primary is a choice of its own", edit: func(s *tunnel.MoMaintSurvey) {
			s.Collections = []tunnel.MoMaintCollection{coll("orders", func(x *tunnel.MoMaintCollection) { x.FreeBytes, x.IndexFreeBytes = 1<<30, 512<<20 })}
		}, validated: fresh("orders"), rules: []string{"free-space"}, check: func(t *testing.T, d []MaintDue) {
			a := d[0].Action
			if a.Kind != tunnel.MaintMoCompact || a.Weight != tunnel.MaintHeavy || a.Target.Schema != "shop" || a.Target.Table != "orders" ||
				d[0].Severity != "medium" || d[0].Title != "shop.orders is 50% free space" {
				t.Errorf("%+v %+v", d[0], a)
			}
			if len(d[0].Also) != 1 || d[0].Also[0].Kind != tunnel.MaintMoCompactPrimary || d[0].Also[0].Weight != tunnel.MaintLocks {
				t.Errorf("also %+v", d[0].Also)
			}
		}},
		{name: "a standalone server is compacted in place", edit: func(s *tunnel.MoMaintSurvey) {
			s.ReplicaSet, s.Secondaries = "", 0
			s.Collections = []tunnel.MoMaintCollection{coll("orders", func(x *tunnel.MoMaintCollection) { x.FreeBytes = 1 << 30 })}
		}, validated: fresh("orders"), rules: []string{"free-space"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMoCompact || len(d[0].Also) != 0 || d[0].Severity != "low" {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "a set with no secondary is told why nothing is offered", edit: func(s *tunnel.MoMaintSurvey) {
			s.Secondaries = 0
			s.Collections = []tunnel.MoMaintCollection{coll("orders", func(x *tunnel.MoMaintCollection) { x.FreeBytes = 1 << 30 })}
		}, validated: fresh("orders"), rules: []string{"free-space"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action != nil || !strings.Contains(strings.Join(d[0].Evidence, " "), "no healthy secondary") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "a capped collection, or a little free space, is ordinary", edit: func(s *tunnel.MoMaintSurvey) {
			s.Collections = []tunnel.MoMaintCollection{coll("log", func(x *tunnel.MoMaintCollection) { x.FreeBytes, x.Capped = 2<<30, true }),
				coll("small", func(x *tunnel.MoMaintCollection) { x.FreeBytes = 100 << 20 })}
		}, validated: fresh("log", "small")},
		{name: "the TTL monitor off is high, whatever the counts", edit: func(s *tunnel.MoMaintSurvey) {
			s.TTLMonitor = false
			s.Collections = []tunnel.MoMaintCollection{coll("sessions", func(x *tunnel.MoMaintCollection) {
				x.TTL = []tunnel.MoMaintTTL{{Index: "exp_1", Field: "exp", Expired: 5}}
			})}
		}, validated: fresh("sessions"), rules: []string{"ttl-off"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "high" || d[0].Action != nil || !strings.Contains(strings.Join(d[0].Evidence, " "), "shop.sessions (exp_1)") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "expired documents piling up behind a TTL index", edit: func(s *tunnel.MoMaintSurvey) {
			s.Collections = []tunnel.MoMaintCollection{coll("sessions", func(x *tunnel.MoMaintCollection) {
				x.TTL = []tunnel.MoMaintTTL{{Index: "exp_1", Field: "exp", Expired: tunnel.MoMaintTTLCount},
					{Index: "seen_1", Field: "seen", ExpireAfter: 3600, Expired: 12}, {Index: "x_1", Field: "x", Expired: -1}}
			})}
		}, validated: fresh("sessions"), rules: []string{"ttl-behind"}, check: func(t *testing.T, d []MaintDue) {
			ev := strings.Join(d[0].Evidence, " ")
			if !strings.Contains(ev, "at least 10") || !strings.Contains(ev, "at the time in exp") || d[0].ID != "ttl:shop.sessions:exp_1" {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "collections not validated this month, the largest first and a few at a time", edit: func(s *tunnel.MoMaintSurvey) {
			for i := range 30 {
				s.Collections = append(s.Collections, coll("c"+strconv.Itoa(i), nil))
			}
		}, validated: map[string]moValidated{"c0": {At: now.Add(-40 * 24 * time.Hour), OK: true}, "c1": {At: now, OK: true},
			"c2": {At: now, Error: "could not reach MongoDB"}},
			rules: []string{"validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate",
				"validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate", "validate",
				"validate", "validate", "validate", "validate", "validate"},
			check: func(t *testing.T, d []MaintDue) {
				if d[0].ID != "validate:shop.c0" || !strings.Contains(d[0].Evidence[0], "40 days") || d[1].ID != "validate:shop.c2" ||
					!strings.Contains(d[1].Evidence[0], "did not finish") || d[0].Action.Kind != tunnel.MaintMoValidate {
					t.Errorf("%+v / %+v", d[0], d[1])
				}
			}},
		{name: "damage found by the last validate is high, and not due as an ordinary validate", edit: func(s *tunnel.MoMaintSurvey) {
			s.Collections = []tunnel.MoMaintCollection{coll("orders", nil)}
		}, validated: map[string]moValidated{"orders": {At: now, Damaged: true, Error: "validate found the collection damaged: 3 missingIndexEntries"}},
			rules: []string{"validate-failed"}, check: func(t *testing.T, d []MaintDue) {
				if d[0].Severity != "high" || d[0].Evidence[0] != "validate found the collection damaged: 3 missingIndexEntries" {
					t.Errorf("%+v", d[0])
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &tunnel.MoMaintSurvey{Database: "shop", Version: "7.0.14", ReplicaSet: "rs0", Primary: true, Secondaries: 2, TTLMonitor: true}
			c.edit(s)
			d := moMaintDue(s, c.validated, now)
			var rules []string
			for _, x := range d {
				rules = append(rules, x.Rule)
				for _, a := range append([]MaintAction{}, x.Also...) {
					if _, err := tunnel.MaintText(a.Kind, a.Target, a.Options); err != nil {
						t.Errorf("%s offers a run that does not build: %v", x.Rule, err)
					}
				}
				if x.Action != nil {
					if _, err := tunnel.MaintText(x.Action.Kind, x.Action.Target, x.Action.Options); err != nil {
						t.Errorf("%s offers a run that does not build: %v", x.Rule, err)
					}
				}
			}
			if strings.Join(rules, ",") != strings.Join(c.rules, ",") {
				t.Fatalf("rules %v, want %v", rules, c.rules)
			}
			if c.check != nil {
				c.check(t, d)
			}
		})
	}
	if !moMaintDamaged("validate found the collection damaged. Restore it") || moMaintDamaged("could not reach MongoDB") {
		t.Fatal("moMaintDamaged")
	}
}

func TestMaintenanceMongoDB(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open

	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineMongoDB, Host: "127.0.0.1", Port: 27017,
		Name: "shop", Label: "staging"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance"
	call := func(method, path, body string, want int) []byte {
		t.Helper()
		w := do(t, h, method, base+path, "admin-token", body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		return w.Body.Bytes()
	}
	view := func() maintView {
		t.Helper()
		var v maintView
		_ = json.Unmarshal(call(http.MethodGet, "", ``, http.StatusOK), &v)
		return v
	}
	idle := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if busy, _ := s.MaintRunActive(ctx, db.ID); !busy {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("a run stayed active")
			}
		}
	}
	dueIDs := func(v maintView) string {
		var ids []string
		for _, d := range v.Due {
			ids = append(ids, d.ID)
		}
		return strings.Join(ids, ",")
	}

	v := view()
	kinds := map[string]bool{}
	for _, k := range v.Kinds {
		kinds[k.Kind] = true
		if tunnel.MaintEngine(k.Kind) != tunnel.EngineMongoDB {
			t.Errorf("a %s database offers %s", db.Engine, k.Kind)
		}
	}
	if len(kinds) != 5 || !kinds[tunnel.MaintMoCompactPrimary] || strings.Join(v.PlanRules, ",") != "validate,free-space" {
		t.Fatalf("kinds %+v, plan rules %v", v.Kinds, v.PlanRules)
	}

	// The survey, as the agent sends it, read back as MongoDB's Due and its
	// server facts.
	f.moSurvey = &tunnel.MoMaintSurvey{Database: "shop", Version: "7.0.14", ReplicaSet: "rs0", Primary: true, Secondaries: 2, TTLMonitor: true,
		Collections: []tunnel.MoMaintCollection{{Name: "orders", Count: 1000, StorageBytes: 2 << 30, FreeBytes: 1 << 30, IndexBytes: 1 << 20}}}
	if ok, err := s.ClaimMaintSurvey(ctx, db.ID, 0, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	a.SurveyMaint(ctx, db)
	v = view()
	if dueIDs(v) != "free:shop.orders,validate:shop.orders" || v.Due[0].Action.Kind != tunnel.MaintMoCompact {
		t.Fatalf("due: %+v", v.Due)
	}
	if v.Server == nil || v.Server.ReplicaSet != "rs0" || v.Server.Secondaries != 2 || v.Server.Edition != "7.0.14" {
		t.Fatalf("server: %+v", v.Server)
	}

	// A validate run is what makes the collection validated; a validate
	// that finds damage makes it high, and points away from an ordinary
	// validate.
	call(http.MethodPost, "/runs", `{"kind":"mo.validate","target":{"schema":"shop","table":"orders"}}`, http.StatusAccepted)
	idle()
	if v = view(); dueIDs(v) != "free:shop.orders" {
		t.Fatalf("due after a validate: %s", dueIDs(v))
	}
	f.mu.Lock()
	f.fail = "validate found the collection damaged. Restore it from a backup, or resync this member from a healthy one: 3 missingIndexEntries"
	f.mu.Unlock()
	call(http.MethodPost, "/runs", `{"kind":"mo.validate","target":{"schema":"shop","table":"orders"}}`, http.StatusAccepted)
	idle()
	if v = view(); dueIDs(v) != "damaged:shop.orders,free:shop.orders" || v.Due[0].Severity != "high" {
		t.Fatalf("due after damage: %+v", v.Due)
	}
	f.mu.Lock()
	f.fail = ""
	f.mu.Unlock()

	// A plan in its window compacts the secondaries; plans take MongoDB's
	// rules only.
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 60 + 1440) % 1440
	spec := func(rule string) string {
		return `{"name":"Nightly","enabled":true,"windowDays":[0,1,2,3,4,5,6],"windowStart":` + strconv.Itoa(from) +
			`,"windowLen":180,"work":[{"rule":"` + rule + `"}]}`
	}
	call(http.MethodPost, "/plans", spec("data-free"), http.StatusBadRequest)
	call(http.MethodPost, "/plans", spec("free-space"), http.StatusCreated)
	a.TickMaintPlans(ctx, time.Now().UTC())
	want, _ := tunnel.MaintText(tunnel.MaintMoCompact, tunnel.MaintTarget{Schema: "shop", Table: "orders"}, nil)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if seen := f.seen(); seen[len(seen)-1] == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the plan ran %v", f.seen())
		}
	}
	idle()

	// Stepping the primary down, and rebuilding an index, wait for
	// approval even on staging.
	for _, body := range []string{`{"kind":"mo.compact_primary","target":{"schema":"shop","table":"orders"}}`,
		`{"kind":"mo.rebuild_index","target":{"schema":"shop","table":"orders","index":"status_1"}}`} {
		var r MaintRun
		_ = json.Unmarshal(call(http.MethodPost, "/runs", body, http.StatusAccepted), &r)
		if r.State != "waiting" {
			t.Fatalf("%s: %+v", body, r)
		}
	}
}
