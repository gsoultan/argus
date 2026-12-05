package tunnel

import (
	"strings"
	"testing"
)

func TestMySQLAccessSQL(t *testing.T) {
	yes := true
	cases := []struct {
		name string
		op   PGAdminOp
		run  string
		text string
		err  string
	}{
		{
			name: "a new account, its password redacted, with a role",
			op: PGAdminOp{Kind: AdminMyUserCreate, MyAccount: &MySQLAccountSpec{User: "ana", Host: "%", Password: "it's s3cret",
				Roles: []MySQLAccountRef{{User: "reader"}}}},
			run:  "CREATE USER 'ana'@'%' IDENTIFIED BY 'it''s s3cret';\nGRANT 'reader' TO 'ana'@'%'",
			text: "CREATE USER 'ana'@'%' IDENTIFIED BY [redacted];\nGRANT 'reader' TO 'ana'@'%'",
		},
		{
			name: "a password and a lock",
			op:   PGAdminOp{Kind: AdminMyUserAlter, MyAccount: &MySQLAccountSpec{User: "ana", Host: "10.0.%", Password: "x", Locked: &yes}},
			text: "ALTER USER 'ana'@'10.0.%' IDENTIFIED BY [redacted];\nALTER USER 'ana'@'10.0.%' ACCOUNT LOCK",
		},
		{
			name: "a grant on the database escapes its wildcards",
			op: PGAdminOp{Kind: AdminMyGrant, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "reader"}, On: MyOnDatabase,
				Privileges: []string{"SHOW VIEW", "SELECT"}}},
			text: "GRANT SELECT, SHOW VIEW ON `shop\\_db`.* TO 'reader'",
		},
		{
			name: "a grant on tables names the database as it is",
			op: PGAdminOp{Kind: AdminMyGrant, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "ana", Host: "%"}, On: MyOnTable,
				Tables: []string{"orders", "odd`name"}, Privileges: []string{"UPDATE", "SELECT"}, WithGrant: true}},
			text: "GRANT SELECT, UPDATE ON `shop_db`.`orders` TO 'ana'@'%' WITH GRANT OPTION;\n" +
				"GRANT SELECT, UPDATE ON `shop_db`.`odd``name` TO 'ana'@'%' WITH GRANT OPTION",
		},
		{
			name: "a revoke takes the grant option too",
			op: PGAdminOp{Kind: AdminMyRevoke, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "ana", Host: "%"}, On: MyOnDatabase,
				Privileges: []string{"INSERT"}, WithGrant: true}},
			text: "REVOKE INSERT, GRANT OPTION ON `shop\\_db`.* FROM 'ana'@'%'",
		},
		{
			name: "a default role, MySQL's way",
			op: PGAdminOp{Kind: AdminMyMember, MyMember: &MySQLMemberSpec{Role: MySQLAccountRef{User: "reader", Host: "%"},
				Account: MySQLAccountRef{User: "ana", Host: "%"}, Default: true, Flavor: MyFlavorMySQL}},
			text: "GRANT 'reader'@'%' TO 'ana'@'%';\nSET DEFAULT ROLE ALL TO 'ana'@'%'",
		},
		{
			name: "a default role, MariaDB's way",
			op: PGAdminOp{Kind: AdminMyMember, MyMember: &MySQLMemberSpec{Role: MySQLAccountRef{User: "reader"},
				Account: MySQLAccountRef{User: "ana", Host: "%"}, Admin: true, Default: true, Flavor: MyFlavorMariaDB}},
			text: "GRANT 'reader' TO 'ana'@'%' WITH ADMIN OPTION;\nSET DEFAULT ROLE 'reader' FOR 'ana'@'%'",
		},
		{
			name: "Argus's own users are not touched",
			op:   PGAdminOp{Kind: AdminMyUserDrop, MyAccount: &MySQLAccountSpec{User: "argus-ana-read-1", Host: "localhost"}},
			err:  "Argus's own",
		},
		{
			name: "nor the server's",
			op:   PGAdminOp{Kind: AdminMyGrant, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "root", Host: "localhost"}, On: MyOnDatabase, Privileges: []string{"SELECT"}}},
			err:  "the server's own",
		},
		{
			name: "an account says where it signs in from",
			op:   PGAdminOp{Kind: AdminMyUserCreate, MyAccount: &MySQLAccountSpec{User: "ana", Password: "x"}},
			err:  "signs in from",
		},
		{
			name: "no privilege the level does not take",
			op:   PGAdminOp{Kind: AdminMyGrant, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "ana", Host: "%"}, On: MyOnTable, Tables: []string{"t"}, Privileges: []string{"EXECUTE"}}},
			err:  "not a privilege on a table",
		},
		{
			name: "nor a server privilege",
			op:   PGAdminOp{Kind: AdminMyGrant, MyGrant: &MySQLGrantSpec{Grantee: MySQLAccountRef{User: "ana", Host: "%"}, On: MyOnDatabase, Privileges: []string{"SUPER"}}},
			err:  "not a privilege on a database",
		},
		{
			name: "a default role needs the flavour",
			op: PGAdminOp{Kind: AdminMyMember, MyMember: &MySQLMemberSpec{Role: MySQLAccountRef{User: "r"},
				Account: MySQLAccountRef{User: "ana", Host: "%"}, Default: true}},
			err: "MySQL or MariaDB",
		},
		{
			name: "a quote in a name stays inside it",
			op:   PGAdminOp{Kind: AdminMyRoleCreate, MyAccount: &MySQLAccountSpec{User: `x' TO root; --\`}},
			text: `CREATE ROLE 'x'' TO root; --\\'`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run, text, err := MySQLAccessSQL(&c.op, "shop_db")
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got %v, want an error with %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(text, ";\n"); got != c.text {
				t.Fatalf("text\n%s\nwant\n%s", got, c.text)
			}
			if c.run != "" && strings.Join(run, ";\n") != c.run {
				t.Fatalf("run\n%s\nwant\n%s", strings.Join(run, ";\n"), c.run)
			}
			if c.op.MyAccount != nil && c.op.MyAccount.Password != "" && strings.Contains(strings.Join(text, ""), c.op.MyAccount.Password) {
				t.Fatal("the password is in the text")
			}
		})
	}
}

func TestMySQLAlwaysApproval(t *testing.T) {
	grant := func(g MySQLGrantSpec) *PGAdminOp { return &PGAdminOp{Kind: AdminMyGrant, MyGrant: &g} }
	ana := MySQLAccountRef{User: "ana", Host: "%"}
	for _, c := range []struct {
		op   *PGAdminOp
		want bool
	}{
		{grant(MySQLGrantSpec{Grantee: ana, On: MyOnDatabase, Privileges: []string{"SELECT"}}), false},
		{grant(MySQLGrantSpec{Grantee: ana, On: MyOnDatabase, Privileges: []string{"ALL PRIVILEGES"}}), true},
		{grant(MySQLGrantSpec{Grantee: ana, On: MyOnTable, Tables: []string{"t"}, Privileges: []string{"ALL PRIVILEGES"}}), false},
		{grant(MySQLGrantSpec{Grantee: ana, On: MyOnTable, Tables: []string{"t"}, Privileges: []string{"SELECT"}, WithGrant: true}), true},
		{&PGAdminOp{Kind: AdminMyMember, MyMember: &MySQLMemberSpec{Role: MySQLAccountRef{User: "r"}, Account: ana, Admin: true}}, true},
		{&PGAdminOp{Kind: AdminMyMember, MyMember: &MySQLMemberSpec{Role: MySQLAccountRef{User: "r"}, Account: ana}}, false},
	} {
		if got := MySQLAlwaysApproval(c.op); got != c.want {
			t.Errorf("%+v: got %v", c.op.MyGrant, got)
		}
		// The text an approval names says the same.
		text, err := MySQLAdminText(c.op, "shop")
		if err != nil {
			t.Fatal(err)
		}
		if got := MySQLTextAlwaysApproval(text); got != c.want {
			t.Errorf("%s: got %v", text, got)
		}
	}
	if r := (&PGAdminOp{Kind: AdminMyUserCreate, MyAccount: &MySQLAccountSpec{User: "x", Password: "pw"}}).Redacted(); r.MyAccount.Password != PasswordRedacted {
		t.Fatal("Redacted kept the password")
	}
}
