//go:build linux

package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// Session pinning is a setting the running pool takes on a reload, like the
// server connection count: nobody is disconnected to change it.
func TestDBProxyEditChangesPinningLive(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20, Reloads: 1})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "reload" {
			stats.set(func(s *dbproxyStats) { s.Reloads = 2 })
		}
		return inner(ctx, args...)
	}
	*calls = nil

	want := tunnel.PGPinning{MaxPinned: 4, Always: []tunnel.PGSessionRule{{ApplicationName: "flyway*"}}}
	tag, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Pinning: &want})
	if err != nil || tag != "POOL RELOAD" {
		t.Fatalf("edit = %q, %v", tag, err)
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload; reload argus-dbproxy-6433.service" {
		t.Errorf("systemctl: %s", got)
	}
	c, _ := readDBProxyConfig(h.path(6433, ".json"))
	if !c.pinning().Equal(want) || c.MaxConns != 20 {
		t.Errorf("config after the edit: %+v, pinning %+v", c, c.pinning())
	}
	if got := dbproxyPinning(c.pinning()); got.MaxPinned != 4 || len(got.Always) != 1 || got.Always[0].ApplicationName != "flyway*" {
		t.Errorf("what the proxy is given: %+v", got)
	}

	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Pinning: &want}); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Errorf("the same pinning again: %v", err)
	}
}

// A cap is checked against the pool it is for: as many pinned connections as
// the pool has would leave none to share. Nothing is written or run.
func TestDBProxyEditRefusesACapThePoolCannotHold(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	*calls = nil
	_, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Pinning: &tunnel.PGPinning{MaxPinned: 20}})
	if err == nil || !strings.Contains(err.Error(), "fewer than the 20 server connections") {
		t.Fatalf("err = %v", err)
	}
	// Shrinking the pool under an existing cap is refused the same way.
	ok := tunnel.PGPinning{MaxPinned: 8}
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "reload" {
			stats.set(func(s *dbproxyStats) { s.Reloads++ })
		}
		return inner(ctx, args...)
	}
	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Pinning: &ok}); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, MaxConns: 6}); err == nil {
		t.Fatal("shrank the pool under its pinned cap")
	}
	if len(*calls) != 0 {
		t.Errorf("a refused edit ran systemctl: %v", *calls)
	}
}

// pooling.list carries what the running pool reports about pinning, and the
// pinning configured, which a pool set up before pinning has as the default.
func TestDBProxyListReportsPinning(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	pinned := []tunnel.PGPinnedClient{{User: "shop_app", ApplicationName: "flyway", Address: "10.0.0.7:51234",
		Since: "2026-12-03T01:00:00Z", Reasons: []string{"advisory lock"}, BackendPID: 4242}}
	serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20, PinningKnown: true, Pinned: 1, MaxPinned: 5,
		PinsRefused: 3, PinnedClients: pinned})

	got := h.list(context.Background(), "shop")
	if len(got) != 1 {
		t.Fatalf("list: %+v", got)
	}
	p := got[0]
	if !p.PinningKnown || p.Pinned != 1 || p.MaxPinned != 5 || p.PinsRefused != 3 || !p.Pinning.Equal(tunnel.PGPinning{}) {
		t.Errorf("pool: %+v", p)
	}
	if len(p.PinnedClients) != 1 || p.PinnedClients[0].BackendPID != 4242 || !slices.Equal(p.PinnedClients[0].Reasons, []string{"advisory lock"}) {
		t.Errorf("pinned clients: %+v", p.PinnedClients)
	}
}

func TestPGPinningValidationAndText(t *testing.T) {
	setup := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingSetup, Pool: &tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "pw",
		MaxConns: 20, Pinning: &tunnel.PGPinning{MaxPinned: 3, Always: []tunnel.PGSessionRule{{User: "migrate"}, {ApplicationName: "liquibase*"}}}}}
	if err := tunnel.ValidatePGPool(&setup); err != nil {
		t.Fatal(err)
	}
	want := "-- argus-dbproxy: pool shop as shop_app on port 6433, up to 20 server connections and 1000 application connections, " +
		"session pinning on, up to 3 pinned connections, always for role migrate; application_name liquibase*"
	if got := tunnel.PGPoolText(setup, "shop"); got != want {
		t.Errorf("setup text:\n%s\nwant\n%s", got, want)
	}
	edit := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingEdit, Pool: &tunnel.PGPoolSpec{Port: 6433, Pinning: &tunnel.PGPinning{Off: true}}}
	if err := tunnel.ValidatePGPool(&edit); err != nil {
		t.Fatal(err)
	}
	if got := tunnel.PGPoolText(edit, "shop"); got != "-- argus-dbproxy: change the pool on port 6433 to session pinning off" {
		t.Errorf("edit text: %s", got)
	}
	for _, bad := range []tunnel.PGPinning{
		{MaxPinned: -1},
		{MaxPinned: 20},
		{Always: []tunnel.PGSessionRule{{}}},
		{Always: []tunnel.PGSessionRule{{User: "bad role"}}},
		{Always: []tunnel.PGSessionRule{{ApplicationName: "fly*way"}}},
		{Always: []tunnel.PGSessionRule{{ApplicationName: "a\nb"}}},
		{Always: make([]tunnel.PGSessionRule, tunnel.PoolMaxSessionRules+1)},
	} {
		op := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingSetup, Pool: &tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "pw", MaxConns: 20, Pinning: &bad}}
		if tunnel.ValidatePGPool(&op) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
