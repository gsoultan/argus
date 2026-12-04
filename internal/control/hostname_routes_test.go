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

/*
Changing a Linux server's hostname from the console, through a real tunnel
to an agent whose machine is a fake: who may, what the agent is asked, that
the server is renamed in Argus too and goes on being reached through its
agent under the name it was enrolled as, and that every outcome is audited.

	ARGUS_TEST_DATABASE_URL=postgres://argus:argus@localhost:5433/argus?sslmode=disable \
	  go test ./internal/control/ -run Hostname
*/

// fakeMachine is the server under the agent: it answers as the helper does.
type fakeMachine struct {
	mu    sync.Mutex
	name  string
	asked []tunnel.GrantHostname
}

func (f *fakeMachine) change(_ context.Context, q tunnel.GrantHostname) tunnel.HostnameResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, q)
	res := tunnel.HostnameResult{Before: f.name, Tool: "hostnamectl",
		Hosts: []tunnel.HostsLine{{Before: "127.0.1.1 " + f.name, After: "127.0.1.1\t" + q.Name}}}
	if q.Op == tunnel.HostnameSet {
		if q.Expect != f.name {
			res.Error = "the server is called " + f.name + " now"
			return res
		}
		f.name, res.After = q.Name, q.Name
	}
	res.OK = true
	return res
}

func (f *fakeMachine) sets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, q := range f.asked {
		if q.Op == tunnel.HostnameSet {
			n++
		}
	}
	return n
}

func TestHostnameChangedThroughTheAgent(t *testing.T) {
	e := newTunnelEnv(t)
	e.withTerminal(t)
	ctx := context.Background()
	admin, _ := newAccount(t, e.store, "admin")
	op, _ := newAccount(t, e.store, "operator")
	e.api.UserTokens = map[string]string{"admin-token": admin, "op-token": op}

	// Argus holds the full name, the agent was enrolled under the short one,
	// as most installs are.
	short := unique("hn-old")
	cred, _ := enrolled(t, e.store, e.h, short)
	asset, err := e.store.CreateAsset(ctx, AssetInput{Hostname: short + ".corp.example", Address: "192.0.2.40",
		Alias: short, OS: "Ubuntu 24.04", Principals: []string{me(t)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.ArchiveAsset(context.Background(), asset.ID) })
	base := "/api/v1/assets/" + asset.ID + "/hostname"

	post := func(path, token, body string) (int, HostnameAnswer, string) {
		t.Helper()
		w := do(t, e.h, http.MethodPost, path, token, body)
		var ans HostnameAnswer
		_ = json.Unmarshal(w.Body.Bytes(), &ans)
		return w.Code, ans, w.Body.String()
	}

	// No agent yet: an answer that says so.
	if code, ans, _ := post(base+"/plan", "admin-token", `{"name":"web-02"}`); code != http.StatusOK || ans.State != "offline" {
		t.Fatalf("offline: %d %+v", code, ans)
	}

	machine := &fakeMachine{name: short}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	services := agent.DefaultTunnelServices()
	services[agent.HostnameService] = agent.HostnameChange(agent.HostnameConfig{
		Verifier: &tunnel.GrantVerifier{Host: short}, Log: log, Enrolled: short, Change: machine.change})
	actx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go agent.RunTunnel(actx, agent.TunnelConfig{Dial: e.dial(cred, short), Services: services, Log: log})
	e.waitTunnel(t, short, "")

	// Only an admin or owner renames a server.
	if code, _, _ := post(base+"/plan", "op-token", `{"name":"web-02"}`); code != http.StatusForbidden {
		t.Fatalf("an operator planned a rename: %d", code)
	}
	// A name that is not one never reaches the agent.
	for _, bad := range []string{`{"name":"Web 02"}`, `{"name":"x;reboot"}`, `{"name":"localhost"}`} {
		if code, _, _ := post(base+"/plan", "admin-token", bad); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, code)
		}
	}

	newShort := unique("hn-new")
	code, plan, body := post(base+"/plan", "admin-token", `{"name":"`+newShort+`"}`)
	if code != http.StatusOK || plan.State != "ok" || plan.Server.Before != short || plan.AgentName != short {
		t.Fatalf("plan: %d %s", code, body)
	}
	// The Argus name keeps its domain; the alias only repeated the old name.
	if plan.ArgusName != newShort+".corp.example" || plan.AliasCleared != short || plan.ArgusTaken != "" {
		t.Fatalf("plan for Argus: %+v", plan)
	}
	if machine.sets() != 0 {
		t.Fatal("a plan changed the server")
	}

	// A stale plan: the server is refused by the agent and nothing changes.
	code, ans, _ := post(base, "admin-token", `{"name":"`+newShort+`","expect":"someone-else"}`)
	if code != http.StatusOK || ans.State != "failed" || !strings.Contains(ans.Error, "called "+short) {
		t.Fatalf("stale: %d %+v", code, ans)
	}
	if n, _ := e.store.AuditCountFor(ctx, "asset.hostname_change_failed", asset.Hostname); n != 1 {
		t.Errorf("refusal audited %d times", n)
	}

	code, ans, body = post(base, "admin-token", `{"name":"`+newShort+`","expect":"`+short+`"}`)
	if code != http.StatusOK || ans.State != "ok" || ans.Asset == nil {
		t.Fatalf("change: %d %s", code, body)
	}
	if ans.Asset.Hostname != newShort+".corp.example" || ans.Asset.AgentHostname != short || ans.Asset.Alias != "" {
		t.Fatalf("renamed in Argus: %+v", ans.Asset)
	}
	if n, _ := e.store.AuditCountFor(ctx, "asset.hostname_changed", newShort+".corp.example"); n != 1 {
		t.Errorf("change audited %d times", n)
	}

	// Still reached through its agent, under the name it was enrolled as:
	// a grant for the renamed server is signed for that name.
	agentName, err := e.store.AgentHostname(ctx, ans.Asset.Hostname)
	if err != nil || agentName != short {
		t.Fatalf("agent of the renamed server: %q %v", agentName, err)
	}
	if _, _, err := e.api.Tunnels.OpenWith(ctx, agentName, tunnel.Header{Service: "ping"}); err != nil {
		t.Fatalf("the renamed server's agent is not reachable: %v", err)
	}
}

// A name another server in Argus has is refused before the server is
// touched, unless the person keeps the Argus name as it is.
func TestHostnameTakenInArgusChangesNothing(t *testing.T) {
	e := newTunnelEnv(t)
	e.withTerminal(t)
	ctx := context.Background()
	admin, _ := newAccount(t, e.store, "admin")
	e.api.UserTokens = map[string]string{"admin-token": admin}

	host := unique("hn-taken")
	cred, _ := enrolled(t, e.store, e.h, host)
	asset, err := e.store.CreateAsset(ctx, AssetInput{Hostname: host, Address: "192.0.2.41", Principals: []string{me(t)}})
	if err != nil {
		t.Fatal(err)
	}
	other := unique("hn-other")
	otherAsset, err := e.store.CreateAsset(ctx, AssetInput{Hostname: other, Address: "192.0.2.42", Principals: []string{me(t)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.store.ArchiveAsset(context.Background(), asset.ID)
		_ = e.store.ArchiveAsset(context.Background(), otherAsset.ID)
	})

	machine := &fakeMachine{name: host}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	services := agent.DefaultTunnelServices()
	services[agent.HostnameService] = agent.HostnameChange(agent.HostnameConfig{
		Verifier: &tunnel.GrantVerifier{Host: host}, Log: log, Enrolled: host, Change: machine.change})
	actx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go agent.RunTunnel(actx, agent.TunnelConfig{Dial: e.dial(cred, host), Services: services, Log: log})
	e.waitTunnel(t, host, "")

	base := "/api/v1/assets/" + asset.ID + "/hostname"
	w := do(t, e.h, http.MethodPost, base+"/plan", "admin-token", `{"name":"`+other+`"}`)
	var plan HostnameAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &plan)
	if plan.ArgusTaken == "" {
		t.Fatalf("plan did not say the name is taken: %s", w.Body.String())
	}
	w = do(t, e.h, http.MethodPost, base, "admin-token", `{"name":"`+other+`","expect":"`+host+`"}`)
	if w.Code != http.StatusConflict || machine.sets() != 0 {
		t.Fatalf("taken: %d %s, sets %d", w.Code, w.Body.String(), machine.sets())
	}

	// Kept as it is in Argus, the server itself may still be renamed.
	w = do(t, e.h, http.MethodPost, base, "admin-token", `{"name":"`+other+`","expect":"`+host+`","keepArgusName":true}`)
	var ans HostnameAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	if w.Code != http.StatusOK || ans.State != "ok" || ans.ArgusName != host || ans.Asset != nil || machine.sets() != 1 {
		t.Fatalf("kept: %d %s", w.Code, w.Body.String())
	}
}

// Windows servers, devices and argus-control's own server are refused.
func TestHostnameRefusal(t *testing.T) {
	cases := []struct {
		asset Asset
		want  string
	}{
		{Asset{Kind: "android"}, "device"},
		{Asset{Kind: "server", Protocol: "rdp"}, "Linux"},
		{Asset{Kind: "server", Protocol: "ssh", ControlHost: true}, "argus-control"},
		{Asset{Kind: "server", Protocol: "ssh", OS: "Ubuntu"}, ""},
	}
	for _, c := range cases {
		got := hostnameRefusal(c.asset)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q", c.asset, got)
		}
	}
}

func TestArgusNameAfter(t *testing.T) {
	cases := []struct{ argus, before, name, want string }{
		{"web-01", "web-01", "web-02", "web-02"},
		{"web-01.corp.example", "web-01", "web-02", "web-02.corp.example"},
		{"web-01.corp.example", "web-01", "web-02.other.example", "web-02.other.example"},
		{"web-01", "web-01.corp.example", "web-02.corp.example", "web-02"},
		{"payments", "ip-10-0-1-5", "pay-01", "pay-01"},
		{"WEB-01", "web-01", "web-02", "web-02"},
	}
	for _, c := range cases {
		if got := argusNameAfter(c.argus, c.before, c.name); got != c.want {
			t.Errorf("argusNameAfter(%q, %q, %q) = %q, want %q", c.argus, c.before, c.name, got, c.want)
		}
	}
}

func TestAliasAfterRename(t *testing.T) {
	a := Asset{Hostname: "web-01.corp.example", Alias: "WEB-01"}
	if got := aliasAfterRename(a, "web-01"); got != "WEB-01" {
		t.Errorf("an alias repeating the old name: %q", got)
	}
	a.Alias = "Payments primary"
	if got := aliasAfterRename(a, "web-01"); got != "" {
		t.Errorf("a chosen alias was dropped: %q", got)
	}
}
