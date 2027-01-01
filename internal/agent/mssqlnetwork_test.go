//go:build !windows

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestMSSQLConfIPaddress(t *testing.T) {
	conf := "[sqlagent]\nenabled = true\n\n[network]\nforceencryption = 1\nipaddress = 10.0.0.5\n\n[memory]\nmemorylimitmb = 4096\n"
	if got := msConfIP(conf); got != "10.0.0.5" || !msConfFlag(conf, "forceencryption") {
		t.Fatalf("read %q", got)
	}
	// Only the one line changes; the other sections stay as they were.
	want := "[sqlagent]\nenabled = true\n\n[network]\nforceencryption = 1\nipaddress = 127.0.0.1\n\n[memory]\nmemorylimitmb = 4096\n"
	if got := msSetConfIP(conf, "127.0.0.1"); got != want {
		t.Fatalf("set\n%s\nwant\n%s", got, want)
	}
	if got := msSetConfIP(conf, ""); strings.Contains(got, "ipaddress") || !strings.Contains(got, "forceencryption = 1\n\n[memory]") {
		t.Fatalf("unset\n%s", got)
	}
	if got := msSetConfIP("[sqlagent]\nenabled = true\n", "127.0.0.1"); got != "[sqlagent]\nenabled = true\n[network]\nipaddress = 127.0.0.1\n" {
		t.Fatalf("no network section\n%s", got)
	}
	if got := msSetConfIP("", "127.0.0.1"); got != "[network]\nipaddress = 127.0.0.1\n" {
		t.Fatalf("no file\n%q", got)
	}
	if msSetConfIP("", "") != "" || msBindKey("0.0.0.0") != msBindKey("*") || msBindKey("::") != "*" {
		t.Fatal("every address is one")
	}
	local := tunnel.PGAdminOp{Reach: tunnel.ReachLocal, Restart: true}
	if got := tunnel.NetworkText(tunnel.EngineMSSQL, local); got != "SET network.ipaddress = 127.0.0.1 (from the next start)\nFIREWALL REMOVE ARGUS RULES\nRESTART SQL SERVER" {
		t.Fatalf("local text\n%s", got)
	}
	sel := tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}}
	if got := tunnel.NetworkText(tunnel.EngineMSSQL, sel); got != "UNSET network.ipaddress (every address, from the next start)\nFIREWALL ALLOW 10.0.0.61\nFIREWALL DENY OTHERS" {
		t.Fatalf("selected text\n%s", got)
	}
}

func TestMSSQLNetworkRefusals(t *testing.T) {
	ok := MSSQLNetwork{FirewallActive: true, Port: 1433}
	win := MSSQLNetwork{FirewallActive: true, Port: 1433, Bind: "*", FirewallOnly: msWindowsAddresses}
	winLocal := MSSQLNetwork{FirewallActive: true, Port: 1433, Bind: "127.0.0.1", FirewallOnly: msWindowsAddresses}
	for _, c := range []struct {
		n      MSSQLNetwork
		op     tunnel.PGAdminOp
		dbHost string
		want   string
	}{
		// A list of addresses stops SQL Server starting at all.
		{ok, tunnel.PGAdminOp{Reach: tunnel.ReachNetwork, Sources: []string{"10.0.0.0/24"}}, "127.0.0.1", "one address or on every one"},
		{ok, tunnel.PGAdminOp{Reach: tunnel.ReachLocal}, "localhost", "register it as 127.0.0.1"},
		{MSSQLNetwork{Port: 1433, NoPassRemote: []string{"app"}, FirewallActive: true}, tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}}, "127.0.0.1", "app can sign in with no password"},
		{MSSQLNetwork{Port: 1433}, tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}}, "127.0.0.1", "no firewall is on"},
		{ok, tunnel.PGAdminOp{Kind: tunnel.AdminNetworkSet, Reach: tunnel.ReachAny, Confirm: "db-01"}, "127.0.0.1", "approves it"},
		{MSSQLNetwork{Unchangeable: "SQL Server on Windows keeps"}, tunnel.PGAdminOp{Reach: tunnel.ReachLocal}, "127.0.0.1", "on Windows"},
		{ok, tunnel.PGAdminOp{Reach: tunnel.ReachLocal}, "127.0.0.1", ""},
		// On Windows the addresses stay as they are: the firewall alone may
		// change, so a choice that needs other addresses is refused, and one
		// the addresses already fit goes ahead. It used to refuse everything.
		{win, tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}}, "127.0.0.1", ""},
		{win, tunnel.PGAdminOp{Reach: tunnel.ReachLocal}, "127.0.0.1", "needs it to listen on 127.0.0.1; SQL Server on Windows"},
		{winLocal, tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}}, "127.0.0.1", "listen on every address"},
		{winLocal, tunnel.PGAdminOp{Reach: tunnel.ReachLocal}, "127.0.0.1", ""},
	} {
		if got := msNetworkRefusal(c.n, c.op, "db-01", c.dbHost, ""); c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s from %s: %q, want %q", c.op.Reach, c.dbHost, got, c.want)
		}
	}
}

// Against a real SQL Server (see mssql_test.go): the view comes from the
// listeners and mssql.conf, selected machines narrow the firewall before
// mssql.conf loses ipaddress, the loopback writes it back after, and both
// are recorded.
func TestMSSQLNetworkOnARealServer(t *testing.T) {
	m := newMSService(t)
	oldAddrs, oldSvc, oldConf := hostAddresses, serviceOf, mssqlConfPath
	hostAddresses = func() []RedisAddress {
		return []RedisAddress{{IP: "10.0.0.183", Iface: "eth0", Prefix: "10.0.0.0/24", Private: true}}
	}
	serviceOf = func(int, ...string) string { return "mssql-server.service" }
	mssqlConfPath = filepath.Join(t.TempDir(), "mssql.conf")
	t.Cleanup(func() { hostAddresses, serviceOf, mssqlConfPath = oldAddrs, oldSvc, oldConf })
	if err := os.WriteFile(mssqlConfPath, []byte("[sqlagent]\nenabled = true\n\n[network]\nipaddress = 127.0.0.1\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	var log []string
	fw := &fakeRedisFirewall{active: true}
	m.svc = MSSQL(StoreConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, RecordDir: m.dir,
		Firewall: func(ctx context.Context, r tunnel.FirewallRequest) tunnel.FirewallResult {
			if !r.Check {
				log = append(log, "firewall "+r.Reach)
			}
			return fw.do(ctx, r)
		},
		Restart: func(_ context.Context, unit string) error { log = append(log, "restart "+unit); return nil },
	})
	root := msRoot(t, os.Getenv("ARGUS_TEST_MSSQL_SA_PASSWORD"), m.port)
	msDB(t, root, "argus_t_net")
	h := m.mustOpen(t, "argus_t_net", tunnel.LevelDBA)

	a := h.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminNetwork})
	if a.Type != "admin" {
		t.Fatalf("read: %+v", a)
	}
	var n MSSQLNetwork
	_ = json.Unmarshal(a.Admin, &n)
	// The test server listens on every address; mssql.conf here says the
	// loopback, which is what it would listen on from its next start.
	if n.Port != m.port || n.Bind != "*" || n.Next != "127.0.0.1" || !n.PendingRestart || n.ListOK || n.Version == "" ||
		!slices.Contains(n.RemoteUsers, "sa") || n.Clients == 0 {
		t.Fatalf("view %+v", n)
	}

	a = h.admin(2, tunnel.PGAdminOp{Kind: tunnel.AdminNetworkSet, Reach: tunnel.ReachSelected,
		Addresses: []string{"10.0.0.183"}, Sources: []string{"10.0.0.61"}, Restart: true})
	if a.Type != "admin" {
		t.Fatalf("set: %+v", a)
	}
	var res MSSQLNetworkResult
	_ = json.Unmarshal(a.Admin, &res)
	if !slices.Equal(log, []string{"firewall selected", "restart mssql-server.service"}) || !res.Restarted {
		t.Fatalf("ran %v, result %+v", log, res)
	}
	b, _ := os.ReadFile(mssqlConfPath)
	if strings.Contains(string(b), "ipaddress") || !strings.Contains(string(b), "[sqlagent]\nenabled = true") {
		t.Fatalf("mssql.conf %q", b)
	}
	if fi, _ := os.Stat(mssqlConfPath); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if res.Network.Next != "*" || res.Network.PendingRestart || res.Network.Reach != tunnel.ReachSelected {
		t.Fatalf("after %+v", res.Network)
	}

	log = nil
	if a := h.admin(3, tunnel.PGAdminOp{Kind: tunnel.AdminNetworkSet, Reach: tunnel.ReachLocal, Restart: true}); a.Type != "admin" {
		t.Fatalf("local: %+v", a)
	}
	if !slices.Equal(log, []string{"restart mssql-server.service", "firewall local"}) {
		t.Fatalf("closing ran %v", log)
	}
	if b, _ := os.ReadFile(mssqlConfPath); msConfIP(string(b)) != "127.0.0.1" {
		t.Fatalf("mssql.conf %q", b)
	}
	if !mysqlRecorded(t, m.dir, "UNSET network.ipaddress") || !mysqlRecorded(t, m.dir, "SET network.ipaddress = 127.0.0.1") {
		t.Fatal("the changes are not in the recording")
	}
}

// On Windows an approval is given for the firewall alone: the text must not
// promise a change to network.ipaddress that Argus will not make.
func TestMSSQLNetworkTextFirewallOnly(t *testing.T) {
	op := tunnel.PGAdminOp{Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61"}, Restart: true}
	got := msNetworkText(MSSQLNetwork{FirewallOnly: msWindowsAddresses}, op)
	if got != tunnel.FirewallText(op.Reach, op.Sources) {
		t.Errorf("Windows: %q", got)
	}
	if got := msNetworkText(MSSQLNetwork{}, op); !strings.Contains(got, "network.ipaddress") {
		t.Errorf("Linux: %q", got)
	}
}
