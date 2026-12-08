package control

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/agent"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A server added under its full name, ip-10-0-2-211.<region>.compute.internal,
whose agent enrolled as ip-10-0-2-211, the short name EC2 gives it.

Its agent was connected, and listing the databases on it worked, but Create
new asked for the tunnel under the full name and found none: "the agent on
ip-10-0-2-211.ap-southeast-3.compute.internal is not connected; creating
needs it". The database proxy did the same. Both now ask the agent under
the name it goes by, as every session does, and name the server by its alias.

	ARGUS_TEST_DATABASE_URL=postgres://argus:argus@localhost:5433/argus?sslmode=disable \
	  go test ./internal/control/ -run CreateReachesAnAgent
*/
func TestCreateReachesAnAgentKnownByItsShortName(t *testing.T) {
	e := newTunnelEnv(t)
	e.withTerminal(t)
	ctx := context.Background()
	admin, _ := newAccount(t, e.store, "admin")
	e.api.UserTokens = map[string]string{"admin-token": admin}

	short := unique("ip-10-0-2")
	full := short + ".ap-southeast-3.compute.internal"
	cred, _ := enrolled(t, e.store, e.h, short)
	asset, err := e.store.CreateAsset(ctx, AssetInput{Hostname: full, Alias: "Hermod",
		Address: "10.0.2.211", Port: 22, Protocol: "ssh", Principals: []string{"ubuntu"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.ArchiveAsset(context.Background(), asset.ID) })
	optsURL := "/api/v1/assets/" + asset.ID + "/databases/create-options?engine=postgres&port=5432"

	// Before the agent connects, the message names the server as people know it.
	var opts CreateOptionsAnswer
	w := do(t, e.h, http.MethodGet, optsURL, "admin-token", "")
	if _ = json.Unmarshal(w.Body.Bytes(), &opts); opts.State != "offline" ||
		!strings.Contains(opts.Error, "Hermod ("+full+")") {
		t.Fatalf("offline: %s", w.Body)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	services := agent.DefaultTunnelServices()
	services[agent.CreateDBService] = agent.CreateDatabases(agent.CreateDBConfig{
		// The agent checks grants against the name it enrolled under.
		Verifier: &tunnel.GrantVerifier{Host: short}, Log: log,
		Admin: func(_ context.Context, req agent.PGAdminRequest) agent.PGAdminResult {
			if req.Op == "create-options" {
				return agent.PGAdminResult{OK: true, Options: &tunnel.CreateOptions{Taken: []string{"hermod_db"}}}
			}
			return agent.PGAdminResult{Error: "unexpected " + req.Op}
		},
	})
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	go agent.RunTunnel(actx, agent.TunnelConfig{Dial: e.dial(cred, short), Services: services, Log: log})
	e.waitTunnel(t, short, "")

	opts = CreateOptionsAnswer{}
	w = do(t, e.h, http.MethodGet, optsURL, "admin-token", "")
	if _ = json.Unmarshal(w.Body.Bytes(), &opts); opts.State != "ok" || opts.Options == nil ||
		len(opts.Options.Taken) != 1 || opts.Options.Taken[0] != "hermod_db" {
		t.Fatalf("a connected agent known by its short name was not reached: %s", w.Body)
	}
}
