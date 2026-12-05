//go:build !windows

package agent

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MySQL and MariaDB had no Roles & access: a DBA could see neither who held
// which of the database's privileges nor make an account, a role or a grant
// from the console. The agent does it as the administrator, for accounts and
// roles that are this database's alone, with the password kept out of the
// recording.
func TestMySQLAccess(t *testing.T) {
	m := newMyService(t)
	root := myRoot(t, m.sock)
	myDB(t, root, "argus_t_acc")
	myDB(t, root, "argus_t_acc_other")
	drop := func() {
		for _, q := range []string{"DROP USER IF EXISTS 't_ana'@'localhost'", "DROP USER IF EXISTS 't_wide'@'localhost'",
			"DROP ROLE IF EXISTS 't_reader'", "DROP ROLE IF EXISTS 't_reader'@'%'"} {
			_, _ = root.Exec(q)
		}
	}
	drop()
	t.Cleanup(drop)

	h := m.mustOpen(t, "argus_t_acc", tunnel.LevelDBA)
	id := uint32(0)
	do := func(op tunnel.PGAdminOp) tunnel.PGAnswer { id++; return h.admin(id, op) }
	must := func(op tunnel.PGAdminOp) {
		t.Helper()
		if a := do(op); a.Type != "admin" {
			t.Fatalf("%s: %+v", op.Kind, a)
		}
	}
	read := func() tunnel.MySQLAccountsReading {
		t.Helper()
		a := do(tunnel.PGAdminOp{Kind: tunnel.AdminMyAccounts})
		if a.Type != "admin" {
			t.Fatalf("accounts: %+v", a)
		}
		var r tunnel.MySQLAccountsReading
		if err := json.Unmarshal(a.Admin, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	find := func(r tunnel.MySQLAccountsReading, user string) *tunnel.MySQLAccountInfo {
		for i := range r.Accounts {
			if r.Accounts[i].User == user {
				return &r.Accounts[i]
			}
		}
		return nil
	}

	r := read()
	if !r.Roles {
		t.Skipf("%s has no roles", r.Version)
	}
	if !slices.ContainsFunc(r.Accounts, func(a tunnel.MySQLAccountInfo) bool { return a.Argus && slices.Contains(a.Database, "SELECT") }) {
		t.Fatalf("the session's own user, which holds the database, is not listed: %+v", r.Accounts)
	}
	roleHost := ""
	if r.Flavor == tunnel.MyFlavorMySQL {
		roleHost = "%"
	}
	reader := tunnel.MySQLAccountRef{User: "t_reader", Host: roleHost}
	ana := tunnel.MySQLAccountRef{User: "t_ana", Host: "localhost"}

	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyRoleCreate, MyAccount: &tunnel.MySQLAccountSpec{User: reader.User, Host: reader.Host}})
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyGrant, MyGrant: &tunnel.MySQLGrantSpec{Grantee: reader, On: tunnel.MyOnDatabase,
		Privileges: []string{"SELECT", "SHOW VIEW"}}})
	pw := "Ana's-pass-1"
	prev := do(tunnel.PGAdminOp{Kind: tunnel.AdminMyUserCreate, Preview: true, MyAccount: &tunnel.MySQLAccountSpec{User: ana.User, Host: ana.Host, Password: pw}})
	if prev.Type != "admin" || strings.Contains(string(prev.Admin), "pass-1") || !strings.Contains(string(prev.Admin), "[redacted]") {
		t.Fatalf("preview: %+v", prev)
	}
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyUserCreate, MyAccount: &tunnel.MySQLAccountSpec{User: ana.User, Host: ana.Host, Password: pw}})
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyMember, MyMember: &tunnel.MySQLMemberSpec{Role: reader, Account: ana, Default: true, Flavor: r.Flavor}})

	r = read()
	a := find(r, "t_ana")
	if a == nil || len(a.MemberOf) != 1 || !a.MemberOf[0].Default {
		t.Fatalf("t_ana, through its role: %+v", a)
	}
	if role := find(r, "t_reader"); role == nil || !role.Role || !slices.Contains(role.Database, "SELECT") || len(role.Members) != 1 {
		t.Fatalf("the role: %+v", role)
	}

	// Ana signs in, and reads through her default role. MySQL 8 does not
	// let her choose a database whose name holds a _ through a role (its bug
	// 110582), which the reading says; she names the table instead.
	if r.RoleUseBug != (r.Flavor == tunnel.MyFlavorMySQL) {
		t.Fatalf("the role USE bug on %s: %v", r.Flavor, r.RoleUseBug)
	}
	signIn := func() error {
		db := mysqlWay{socket: m.sock}.open(ana.User, pw, "")
		defer db.Close()
		var n int
		return db.QueryRow("SELECT COUNT(*) FROM argus_t_acc.items").Scan(&n)
	}
	if err := signIn(); err != nil {
		t.Fatalf("t_ana reads through t_reader: %v", err)
	}

	// A table grant, then taking it.
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyGrant, MyGrant: &tunnel.MySQLGrantSpec{Grantee: ana, On: tunnel.MyOnTable,
		Tables: []string{"items"}, Privileges: []string{"UPDATE"}}})
	if a := find(read(), "t_ana"); a == nil || len(a.Tables) != 1 || a.Tables[0].Table != "items" {
		t.Fatalf("the table grant: %+v", a)
	}
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyRevoke, MyGrant: &tunnel.MySQLGrantSpec{Grantee: ana, On: tunnel.MyOnTable,
		Tables: []string{"items"}, Privileges: []string{"UPDATE"}}})

	// Locked, she cannot sign in.
	yes := true
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyUserAlter, MyAccount: &tunnel.MySQLAccountSpec{User: ana.User, Host: ana.Host, Locked: &yes}})
	if err := signIn(); err == nil {
		t.Fatal("a locked account signed in")
	}

	// An account that also holds another database is out of reach.
	myExec(t, root, "CREATE USER 't_wide'@'localhost' IDENTIFIED BY 'x'",
		"GRANT SELECT ON argus_t_acc.* TO 't_wide'@'localhost'", "GRANT SELECT ON argus_t_acc_other.* TO 't_wide'@'localhost'")
	if a := do(tunnel.PGAdminOp{Kind: tunnel.AdminMyUserDrop, MyAccount: &tunnel.MySQLAccountSpec{User: "t_wide", Host: "localhost"}}); a.Type != "error" ||
		!strings.Contains(a.Error, "argus_t_acc_other") {
		t.Fatalf("dropping an account that holds another database: %+v", a)
	}
	// A default role in the other flavour's way is refused.
	other := tunnel.MyFlavorMariaDB
	if r.Flavor == other {
		other = tunnel.MyFlavorMySQL
	}
	if a := do(tunnel.PGAdminOp{Kind: tunnel.AdminMyMember, MyMember: &tunnel.MySQLMemberSpec{Role: reader, Account: ana, Default: true, Flavor: other}}); a.Type != "error" {
		t.Fatalf("a default role the other flavour's way: %+v", a)
	}

	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyUserDrop, MyAccount: &tunnel.MySQLAccountSpec{User: ana.User, Host: ana.Host}})
	must(tunnel.PGAdminOp{Kind: tunnel.AdminMyRoleDrop, MyAccount: &tunnel.MySQLAccountSpec{User: reader.User, Host: reader.Host}})
	if r := read(); find(r, "t_ana") != nil || find(r, "t_reader") != nil {
		t.Fatal("dropped, still listed")
	}

	// Below DBA, nothing is read.
	low := m.mustOpen(t, "argus_t_acc", tunnel.LevelWrite)
	if a := low.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminMyAccounts}); a.Type != "error" || a.Code != "42501" {
		t.Fatalf("accounts below DBA: %+v", a)
	}

	// The password is nowhere in the recording.
	h.close()
	files, _ := os.ReadDir(m.dir)
	for _, f := range files {
		b, _ := os.ReadFile(m.dir + "/" + f.Name())
		if strings.Contains(string(b), "pass-1") {
			t.Fatalf("the password is in %s", f.Name())
		}
	}
	if !slices.ContainsFunc(h.rec, func(r tunnel.PGRecord) bool {
		return r.Kind == "admin" && strings.HasPrefix(r.SQL, "CREATE USER 't_ana'@'localhost' IDENTIFIED BY [redacted]")
	}) {
		t.Fatal("the account was not recorded before it was made")
	}
}
