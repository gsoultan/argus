package control

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/gsoultan/argus/internal/agent"
	"github.com/gsoultan/argus/internal/tunnel"
)

// The Database proxy tab end to end through a real tunnel: admins only, the
// role's password reaches the agent in its own frame and nowhere else, and
// every change and failure lands in Activity.
func TestDatabaseProxyThroughTheAgent(t *testing.T) {
	e := newTunnelEnv(t)
	e.withTerminal(t)
	ctx := context.Background()
	admin, _ := newAccount(t, e.store, "admin")
	op, _ := newAccount(t, e.store, "operator")
	e.api.UserTokens = map[string]string{"admin-token": admin, "op-token": op}

	host := unique("dbproxy")
	cred, _ := enrolled(t, e.store, e.h, host)
	asset, err := e.store.CreateAsset(ctx, AssetInput{Hostname: host, Address: host, Port: 22, Protocol: "ssh",
		Principals: []string{"ubuntu"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.ArchiveAsset(context.Background(), asset.ID) })
	url := "/api/v1/assets/" + asset.ID + "/dbproxy"
	const secret = "s3cret-Pa55word"
	add := `{"op":"route.add","port":6432,"password":"` + secret + `","route":{"name":" shop ","host":"10.0.0.5","database":"shop","role":"app","replicas":["10.0.0.6:5432"]}}`

	// Offline: said so, and recorded as a failure.
	var ans DBProxyAnswer
	w := do(t, e.h, http.MethodPost, url, "admin-token", add)
	if _ = json.Unmarshal(w.Body.Bytes(), &ans); w.Code != http.StatusOK || ans.State != "offline" {
		t.Fatalf("no agent read as %d %s", w.Code, w.Body)
	}

	type call struct {
		op tunnel.DBProxyOp
		by string
		pw string
	}
	var mu sync.Mutex
	var calls []call
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	services := agent.DefaultTunnelServices()
	services[agent.DBProxyService] = agent.DBProxy(agent.DBProxyConfig{
		Verifier: &tunnel.GrantVerifier{Host: host}, Log: log,
		Do: func(_ context.Context, o tunnel.DBProxyOp, by, pw string) tunnel.DBProxyResult {
			mu.Lock()
			calls = append(calls, call{o, by, pw})
			mu.Unlock()
			res := tunnel.DBProxyResult{OK: true, Supported: true, Proxies: []tunnel.DBProxy{{Port: 6432, MaxClients: 1000, Running: true}}}
			switch o.Op {
			case tunnel.DBProxyRouteAdd:
				res.Applied = "live"
			case tunnel.DBProxyRouteRemove:
				res = tunnel.DBProxyResult{Supported: true, Error: "no database named nope on this proxy"}
			}
			return res
		},
	})
	actx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go agent.RunTunnel(actx, agent.TunnelConfig{Dial: e.dial(cred, host), Services: services, Log: log})
	e.waitTunnel(t, host, "")
	taken := func() []call {
		mu.Lock()
		defer mu.Unlock()
		return append([]call(nil), calls...)
	}

	// Only an admin, and a bad request never reaches the agent.
	for _, tc := range []struct{ method, token, body string }{
		{http.MethodGet, "op-token", ""},
		{http.MethodPost, "op-token", add},
	} {
		if w := do(t, e.h, tc.method, url, tc.token, tc.body); w.Code != http.StatusForbidden {
			t.Fatalf("an operator reached %s: %d %s", tc.method, w.Code, w.Body)
		}
	}
	for name, body := range map[string]string{
		"no password":   strings.Replace(add, `"password":"`+secret+`",`, "", 1),
		"list on POST":  `{"op":"list"}`,
		"unknown op":    `{"op":"explode","port":6432}`,
		"bad host":      strings.Replace(add, "10.0.0.5", "10.0.0.5; rm -rf /", 1),
		"bad replica":   strings.Replace(add, "10.0.0.6:5432", "-oProxyCommand=x", 1),
		"bad sslmode":   strings.Replace(add, `"role":"app"`, `"role":"app","sslmode":"prefer"`, 1),
		"long password": strings.Replace(add, secret, strings.Repeat("x", tunnel.DBProxyMaxPassword+1), 1),
	} {
		if w := do(t, e.h, http.MethodPost, url, "admin-token", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if c := taken(); len(c) != 0 {
		t.Fatalf("the agent was asked for a refused request: %+v", c)
	}

	// The list: live from the agent, no password asked for.
	w = do(t, e.h, http.MethodGet, url, "admin-token", "")
	ans = DBProxyAnswer{}
	if _ = json.Unmarshal(w.Body.Bytes(), &ans); ans.State != "ok" || ans.Result == nil || len(ans.Result.Proxies) != 1 {
		t.Fatalf("list: %s", w.Body)
	}

	// An add: trimmed, defaulted, the password in its own frame only.
	w = do(t, e.h, http.MethodPost, url, "admin-token", add)
	ans = DBProxyAnswer{}
	if _ = json.Unmarshal(w.Body.Bytes(), &ans); ans.State != "ok" || ans.Result == nil || !ans.Result.OK || ans.Result.Applied != "live" {
		t.Fatalf("add: %s", w.Body)
	}
	c := taken()
	last := c[len(c)-1]
	if last.op.Op != tunnel.DBProxyRouteAdd || last.pw != secret || last.by != admin ||
		last.op.Route.Name != "shop" || last.op.Route.ReadName != "shop_ro" || last.op.Route.SSLMode != tunnel.SSLRequire {
		t.Fatalf("the agent was asked %+v by %q", last.op.Route, last.by)
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatal("the answer carries the password")
	}
	if g, _ := json.Marshal(last.op); strings.Contains(string(g), secret) {
		t.Fatal("the grant carries the password")
	}

	// An edit without a password keeps it: none is sent or asked for.
	edit := `{"op":"route.edit","port":6432,"route":{"name":"shop","maxConns":30}}`
	w = do(t, e.h, http.MethodPost, url, "admin-token", edit)
	ans = DBProxyAnswer{}
	if _ = json.Unmarshal(w.Body.Bytes(), &ans); w.Code != http.StatusOK || ans.State != "ok" {
		t.Fatalf("edit: %s", w.Body)
	}
	if c := taken(); c[len(c)-1].pw != "" || c[len(c)-1].op.NewPassword {
		t.Fatalf("an edit without a password sent one: %+v", c[len(c)-1])
	}
	// With one, it is the new password.
	w = do(t, e.h, http.MethodPost, url, "admin-token", strings.Replace(edit, `"port":6432,`, `"port":6432,"password":"n3w-one",`, 1))
	if c := taken(); c[len(c)-1].pw != "n3w-one" || !c[len(c)-1].op.NewPassword {
		t.Fatalf("an edit with a password: %+v (%s)", c[len(c)-1], w.Body)
	}

	// A refusal from the agent is shown and recorded.
	w = do(t, e.h, http.MethodPost, url, "admin-token", `{"op":"route.remove","port":6432,"route":{"name":"nope"}}`)
	ans = DBProxyAnswer{}
	if _ = json.Unmarshal(w.Body.Bytes(), &ans); ans.State != "ok" || ans.Result == nil || ans.Result.OK || !strings.Contains(ans.Result.Error, "nope") {
		t.Fatalf("remove: %s", w.Body)
	}

	events, err := e.store.AuditEvents(ctx, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"dbproxy.database.added.failed": false, "dbproxy.database.added": false,
		"dbproxy.database.changed": false, "dbproxy.database.removed.failed": false}
	for _, ev := range events {
		if ev.Target != host {
			continue
		}
		if strings.Contains(ev.Detail, secret) || strings.Contains(ev.Detail, "n3w-one") {
			t.Fatalf("Activity carries a password: %s", ev.Detail)
		}
		if _, ok := want[ev.Action]; ok {
			want[ev.Action] = true
		}
		if ev.Action == "dbproxy.database.added" && !strings.Contains(ev.Detail, "without dropping a connection") {
			t.Errorf("the add's detail: %s", ev.Detail)
		}
	}
	for action, seen := range want {
		if !seen {
			t.Errorf("Activity is missing %s", action)
		}
	}
}
