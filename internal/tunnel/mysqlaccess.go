package tunnel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

/*
MySQL and MariaDB accounts and roles, for one database: who holds which of
its privileges, making and dropping accounts and roles, giving a role to an
account, and GRANT and REVOKE on the database or on tables in it.

Accounts and roles are the server's, not the database's, so the panel is
scoped by what they hold: it changes the password of, locks, unlocks or
drops only an account or role whose privileges are all on this database,
and gives an account only a role that holds nothing elsewhere. The agent
checks that with the server in hand; a grant here is always confined here,
by the database name this builder writes. Nothing is ever granted ON *.*.

Like SQL Server's access (mssqlaccess.go) these run as the administrator the
agent signs in as, not as the person's user. A password goes to the server
over the agent's own socket or loopback, in IDENTIFIED BY, which the server
rewrites in its own logs; the recording, the approval and the preview say
[redacted].

The builder is pure, so the control plane, which decides whether a change
waits for approval, and the agent, which records and runs it, compute the
same text. MariaDB and MySQL 8 write roles the same way here, as a name
alone for MariaDB's (which have no host) and name@host for MySQL's; they
differ only in setting a default role, so that operation names its flavour,
and the agent refuses one that is not the server's.
*/

// MySQL access operation kinds.
const (
	// AdminMyAccounts lists the accounts and roles with privileges on this
	// database, every role, and the server's other accounts.
	AdminMyAccounts = "mysql.accounts"
	// AdminMyObjects lists the tables and views a grant can name.
	AdminMyObjects = "mysql.objects"

	AdminMyUserCreate = "mysql.user.create"
	AdminMyUserAlter  = "mysql.user.alter"
	AdminMyUserDrop   = "mysql.user.drop"
	AdminMyRoleCreate = "mysql.role.create"
	AdminMyRoleDrop   = "mysql.role.drop"
	AdminMyMember     = "mysql.member"
	AdminMyUnmember   = "mysql.unmember"
	AdminMyGrant      = "mysql.grant"
	AdminMyRevoke     = "mysql.revoke"
)

// MySQL flavours, as the accounts reading names them.
const (
	MyFlavorMySQL   = "mysql"
	MyFlavorMariaDB = "mariadb"
)

// What a MySQL grant is on.
const (
	MyOnDatabase = "database"
	MyOnTable    = "table"
)

// MySQLAccountRef names an account, user@host, or a role: a MariaDB role
// has no host.
type MySQLAccountRef struct {
	User string `json:"user"`
	Host string `json:"host,omitempty"`
}

// MySQLAccountSpec is an account or role to create, change or drop.
type MySQLAccountSpec struct {
	User string `json:"user"`
	// Host is where an account signs in from: "%" anywhere, "localhost",
	// an address or a pattern. A MariaDB role has none; a MySQL role "%".
	Host string `json:"host,omitempty"`
	// Password is a new account's password, or an account's new one. Never
	// recorded, audited or shown.
	Password string `json:"password,omitempty"`
	// Locked locks or unlocks the account, on alter.
	Locked *bool `json:"locked,omitempty"`
	// Roles are given to a new account, or a new role, on create.
	Roles []MySQLAccountRef `json:"roles,omitempty"`
}

// MySQLMemberSpec gives a role to an account or another role, or takes it.
type MySQLMemberSpec struct {
	Role    MySQLAccountRef `json:"role"`
	Account MySQLAccountRef `json:"account"`
	// Admin is WITH ADMIN OPTION: the account may give the role on.
	Admin bool `json:"admin,omitempty"`
	// Default makes the role active when the account signs in. MySQL makes
	// every role the account holds its default (SET DEFAULT ROLE ALL);
	// MariaDB has one default role, and this makes it this one.
	Default bool `json:"default,omitempty"`
	// Flavor is the server's, MyFlavorMySQL or MyFlavorMariaDB, which
	// set a default role differently.
	Flavor string `json:"flavor,omitempty"`
}

// MySQLGrantSpec is a GRANT or REVOKE on this database or tables in it.
type MySQLGrantSpec struct {
	Grantee MySQLAccountRef `json:"grantee"`
	// On is MyOnDatabase or MyOnTable.
	On string `json:"on"`
	// Tables are the tables or views, for MyOnTable.
	Tables     []string `json:"tables,omitempty"`
	Privileges []string `json:"privileges"`
	// WithGrant is WITH GRANT OPTION on a grant; on a revoke it takes the
	// grant option too.
	WithGrant bool `json:"withGrant,omitempty"`
}

// mysqlAccessKinds are the access operations that change something.
var mysqlAccessKinds = []string{AdminMyUserCreate, AdminMyUserAlter, AdminMyUserDrop, AdminMyRoleCreate,
	AdminMyRoleDrop, AdminMyMember, AdminMyUnmember, AdminMyGrant, AdminMyRevoke}

// MySQLAccessKind says whether kind is a MySQL access change.
func MySQLAccessKind(kind string) bool { return slices.Contains(mysqlAccessKinds, kind) }

// myPrivileges are what a grant can give on each, in a fixed order.
var myPrivileges = map[string][]string{
	MyOnDatabase: {"SELECT", "INSERT", "UPDATE", "DELETE", "EXECUTE", "SHOW VIEW", "CREATE", "ALTER", "DROP", "INDEX",
		"REFERENCES", "CREATE VIEW", "CREATE ROUTINE", "ALTER ROUTINE", "CREATE TEMPORARY TABLES", "LOCK TABLES",
		"TRIGGER", "EVENT", "ALL PRIVILEGES"},
	MyOnTable: {"SELECT", "INSERT", "UPDATE", "DELETE", "SHOW VIEW", "CREATE", "ALTER", "DROP", "INDEX", "REFERENCES",
		"TRIGGER", "CREATE VIEW", "ALL PRIVILEGES"},
}

// MySQLPrivilegesFor lists the privileges a grant on on can give.
func MySQLPrivilegesFor(on string) []string { return myPrivileges[on] }

// mysqlSystemUsers are the server's own accounts: never created, changed,
// dropped, given or granted to here.
var mysqlSystemUsers = []string{"root", "mysql.sys", "mysql.session", "mysql.infoschema", "mariadb.sys",
	"debian-sys-maint", "public", "none", "current_user"}

// MySQLSystemUser says whether user is one of the server's own accounts.
func MySQLSystemUser(user string) bool {
	return slices.Contains(mysqlSystemUsers, strings.ToLower(user))
}

// MySQLAccount writes an account or role as MySQL names it: 'user'@'host',
// or 'role' for a MariaDB role, which has no host.
func MySQLAccount(a MySQLAccountRef) string {
	if a.Host == "" {
		return MySQLString(a.User)
	}
	return MySQLString(a.User) + "@" + MySQLString(a.Host)
}

// MySQLGrantee is how information_schema's privilege tables name a, in
// their GRANTEE column: MariaDB writes a role 'role'@”.
func MySQLGrantee(a MySQLAccountRef) string {
	return "'" + a.User + "'@'" + a.Host + "'"
}

// mysqlAccountName checks an account or role to act on. role allows no
// host (MariaDB's); an account needs one.
func mysqlAccountName(a MySQLAccountRef, role bool) (string, error) {
	switch {
	case a.User == "":
		return "", errors.New("a name is required")
	case utf8.RuneCountInString(a.User) > 80:
		return "", errors.New("a name is at most 80 characters")
	case utf8.RuneCountInString(a.Host) > 255:
		return "", errors.New("a host is at most 255 characters")
	case strings.TrimSpace(a.User) != a.User || strings.TrimSpace(a.Host) != a.Host:
		return "", errors.New("a name or host cannot begin or end with a space")
	case !utf8.ValidString(a.User + a.Host):
		return "", errors.New("a name or host must be text")
	case strings.HasPrefix(strings.ToLower(a.User), StoreUserPrefix):
		return "", fmt.Errorf("%s is Argus's own; people's access is set from the database's settings", a.User)
	case MySQLSystemUser(a.User):
		return "", fmt.Errorf("%s is the server's own", a.User)
	case !role && a.Host == "":
		return "", errors.New("say where the account signs in from: % for anywhere")
	}
	for _, r := range a.User + a.Host {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("a name or host cannot contain control characters")
		}
	}
	return MySQLAccount(a), nil
}

func mysqlPasswordFits(pw string) error {
	switch {
	case utf8.RuneCountInString(pw) > 256:
		return errors.New("a password is at most 256 characters")
	case strings.ContainsRune(pw, 0):
		return errors.New("a password cannot contain NUL")
	case !utf8.ValidString(pw):
		return errors.New("a password must be text")
	}
	return nil
}

// MySQLAccessSQL is an access operation's statements, in order: run is what
// the agent runs, text the same with the password redacted. database is the
// session's database.
func MySQLAccessSQL(op *PGAdminOp, database string) (run, text []string, err error) {
	if op == nil {
		return nil, nil, errors.New("no operation")
	}
	both := func(s ...string) { run = append(run, s...); text = append(text, s...) }
	pw := func(prefix, password, suffix string) {
		run = append(run, prefix+"IDENTIFIED BY "+MySQLString(password)+suffix)
		text = append(text, prefix+"IDENTIFIED BY "+PasswordRedacted+suffix)
	}
	a := op.MyAccount
	switch op.Kind {
	case AdminMyUserCreate:
		if a == nil {
			return nil, nil, errors.New("which account?")
		}
		who, err := mysqlAccountName(MySQLAccountRef{a.User, a.Host}, false)
		if err != nil {
			return nil, nil, err
		}
		if a.Password == "" {
			return nil, nil, errors.New("a new account needs a password")
		}
		if err := mysqlPasswordFits(a.Password); err != nil {
			return nil, nil, err
		}
		pw("CREATE USER "+who+" ", a.Password, "")
		if err := myGiveRoles(a.Roles, who, both); err != nil {
			return nil, nil, err
		}
		return run, text, nil

	case AdminMyUserAlter:
		if a == nil {
			return nil, nil, errors.New("which account?")
		}
		who, err := mysqlAccountName(MySQLAccountRef{a.User, a.Host}, false)
		if err != nil {
			return nil, nil, err
		}
		if len(a.Roles) > 0 {
			return nil, nil, errors.New("give and take roles one at a time")
		}
		if err := mysqlPasswordFits(a.Password); err != nil {
			return nil, nil, err
		}
		if a.Password != "" {
			pw("ALTER USER "+who+" ", a.Password, "")
		}
		if a.Locked != nil {
			if *a.Locked {
				both("ALTER USER " + who + " ACCOUNT LOCK")
			} else {
				both("ALTER USER " + who + " ACCOUNT UNLOCK")
			}
		}
		if len(run) == 0 {
			return nil, nil, errors.New("nothing to change")
		}
		return run, text, nil

	case AdminMyUserDrop:
		if a == nil {
			return nil, nil, errors.New("which account?")
		}
		who, err := mysqlAccountName(MySQLAccountRef{a.User, a.Host}, false)
		if err != nil {
			return nil, nil, err
		}
		both("DROP USER " + who)
		return run, text, nil

	case AdminMyRoleCreate, AdminMyRoleDrop:
		if a == nil {
			return nil, nil, errors.New("which role?")
		}
		if a.Password != "" || a.Locked != nil {
			return nil, nil, errors.New("a role does not sign in")
		}
		who, err := mysqlAccountName(MySQLAccountRef{a.User, a.Host}, true)
		if err != nil {
			return nil, nil, err
		}
		if op.Kind == AdminMyRoleDrop {
			both("DROP ROLE " + who)
			return run, text, nil
		}
		both("CREATE ROLE " + who)
		if err := myGiveRoles(a.Roles, who, both); err != nil {
			return nil, nil, err
		}
		return run, text, nil

	case AdminMyMember, AdminMyUnmember:
		m := op.MyMember
		if m == nil {
			return nil, nil, errors.New("which role, to whom?")
		}
		role, err := mysqlAccountName(m.Role, true)
		if err != nil {
			return nil, nil, fmt.Errorf("the role: %w", err)
		}
		who, err := mysqlAccountName(m.Account, true)
		if err != nil {
			return nil, nil, err
		}
		if role == who {
			return nil, nil, errors.New("a role cannot be given to itself")
		}
		if op.Kind == AdminMyUnmember {
			if m.Admin || m.Default {
				return nil, nil, errors.New("taking a role takes all of it")
			}
			both("REVOKE " + role + " FROM " + who)
			return run, text, nil
		}
		s := "GRANT " + role + " TO " + who
		if m.Admin {
			s += " WITH ADMIN OPTION"
		}
		both(s)
		if m.Default {
			switch m.Flavor {
			case MyFlavorMySQL:
				both("SET DEFAULT ROLE ALL TO " + who)
			case MyFlavorMariaDB:
				both("SET DEFAULT ROLE " + role + " FOR " + who)
			default:
				return nil, nil, errors.New("is this MySQL or MariaDB? They set a default role differently")
			}
		}
		return run, text, nil

	case AdminMyGrant, AdminMyRevoke:
		s, err := mysqlGrantSQL(op.MyGrant, op.Kind, database)
		if err != nil {
			return nil, nil, err
		}
		both(s...)
		return run, text, nil
	}
	return nil, nil, fmt.Errorf("%s is not a MySQL access change", op.Kind)
}

func myGiveRoles(roles []MySQLAccountRef, who string, both func(...string)) error {
	for _, r := range roles {
		role, err := mysqlAccountName(r, true)
		if err != nil {
			return fmt.Errorf("the role: %w", err)
		}
		if role == who {
			return errors.New("a role cannot be given to itself")
		}
		both("GRANT " + role + " TO " + who)
	}
	return nil
}

func mysqlGrantSQL(g *MySQLGrantSpec, kind, database string) ([]string, error) {
	if g == nil {
		return nil, errors.New("what is being granted?")
	}
	who, err := mysqlAccountName(g.Grantee, true)
	if err != nil {
		return nil, err
	}
	if !ValidMySQLDB(database) {
		return nil, fmt.Errorf("%q is not a database privileges can be granted on here", database)
	}
	allowed := myPrivileges[g.On]
	if allowed == nil {
		return nil, fmt.Errorf("cannot grant on %q", g.On)
	}
	if len(g.Privileges) == 0 && !(kind == AdminMyRevoke && g.WithGrant) {
		return nil, errors.New("choose at least one privilege")
	}
	for _, p := range g.Privileges {
		if !slices.Contains(allowed, p) {
			return nil, fmt.Errorf("%s is not a privilege on a %s", p, g.On)
		}
	}
	var privs []string
	for _, p := range allowed {
		if slices.Contains(g.Privileges, p) {
			privs = append(privs, p)
		}
	}
	if slices.Contains(privs, "ALL PRIVILEGES") {
		privs = []string{"ALL PRIVILEGES"}
	}

	var targets []string
	switch g.On {
	case MyOnDatabase:
		if len(g.Tables) > 0 {
			return nil, errors.New("a grant on the database names no tables")
		}
		targets = []string{MySQLGrantDB(database) + ".*"}
	case MyOnTable:
		if len(g.Tables) == 0 {
			return nil, errors.New("choose at least one table")
		}
		if len(g.Tables) > 500 {
			return nil, errors.New("at most 500 at a time; grant on the database instead")
		}
		for _, t := range g.Tables {
			if t == "" || utf8.RuneCountInString(t) > 64 || strings.ContainsRune(t, 0) || !utf8.ValidString(t) {
				return nil, fmt.Errorf("%q is not a table name", t)
			}
			// A table grant's database is a name, not a pattern.
			targets = append(targets, MySQLIdent(database)+"."+MySQLIdent(t))
		}
	}

	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if kind == AdminMyGrant {
			s := "GRANT " + strings.Join(privs, ", ") + " ON " + t + " TO " + who
			if g.WithGrant {
				s += " WITH GRANT OPTION"
			}
			out = append(out, s)
			continue
		}
		p := privs
		if g.WithGrant {
			p = append(slices.Clone(p), "GRANT OPTION")
		}
		out = append(out, "REVOKE "+strings.Join(p, ", ")+" ON "+t+" FROM "+who)
	}
	return out, nil
}

// MySQLAlwaysApproval says the change waits for someone else's approval on
// every database, whatever its rules: all of the database's privileges, or
// the right to give privileges or a role on, hands over who else may do
// what in it.
func MySQLAlwaysApproval(op *PGAdminOp) bool {
	if op == nil || op.Preview {
		return false
	}
	switch op.Kind {
	case AdminMyGrant:
		g := op.MyGrant
		return g != nil && (g.WithGrant || (g.On == MyOnDatabase && slices.Contains(g.Privileges, "ALL PRIVILEGES")))
	case AdminMyMember:
		return op.MyMember != nil && op.MyMember.Admin
	}
	return false
}

// MySQLTextAlwaysApproval says text, as MySQLAdminText writes it, gives all
// of a database's privileges or the right to give privileges or a role on:
// an approval for it may be asked on any database.
func MySQLTextAlwaysApproval(text string) bool {
	for _, s := range strings.Split(text, ";\n") {
		if !strings.HasPrefix(s, "GRANT ") {
			continue
		}
		if strings.HasSuffix(s, " WITH GRANT OPTION") || strings.HasSuffix(s, " WITH ADMIN OPTION") ||
			(strings.HasPrefix(s, "GRANT ALL PRIVILEGES ON ") && strings.Contains(s, ".* TO ")) {
			return true
		}
	}
	return false
}

// MySQLAccountsReading answers mysql.accounts.
type MySQLAccountsReading struct {
	// Flavor is MyFlavorMySQL or MyFlavorMariaDB; Version the server's.
	Flavor  string `json:"flavor"`
	Version string `json:"version,omitempty"`
	// Roles says whether the server has roles: MySQL 8 and MariaDB do,
	// MySQL 5.7 does not.
	Roles bool `json:"roles"`
	// Accounts are those with a privilege here, and every role.
	Accounts []MySQLAccountInfo `json:"accounts"`
	// Others are the server's other accounts, which a grant or role can be
	// given to.
	Others    []MySQLAccountRef `json:"others"`
	Truncated bool              `json:"truncated,omitempty"`
	Missing   []string          `json:"missing,omitempty"`
	// RoleUseBug says the server is MySQL and this database's name holds a
	// _ or %: MySQL bug 110582 keeps an account that reads it through a role
	// from choosing it when it signs in (USE, or a database in the
	// connection string), though it can still name its tables.
	RoleUseBug bool `json:"roleUseBug,omitempty"`
}

// MySQLAccountInfo is one account or role, and what it holds here.
type MySQLAccountInfo struct {
	MySQLAccountRef
	Role   bool `json:"role,omitempty"`
	Locked bool `json:"locked,omitempty"`
	// Argus marks Argus's own users, shown but not changed here.
	Argus bool `json:"argus,omitempty"`
	// Database are its privileges on this database; DatabaseGrant says it
	// may give them on.
	Database      []string `json:"database,omitempty"`
	DatabaseGrant bool     `json:"databaseGrant,omitempty"`
	// Tables are its privileges on tables here.
	Tables []MySQLTableGrant `json:"tables,omitempty"`
	// Global are its privileges on every database (ON *.*), USAGE aside;
	// Elsewhere the other databases it holds privileges on. Either means it
	// is not this database's alone, and the panel changes only what it
	// holds here.
	Global    []string `json:"global,omitempty"`
	Elsewhere []string `json:"elsewhere,omitempty"`
	// MemberOf are the roles it holds; Members, for a role, who holds it.
	MemberOf []MySQLRoleHeld   `json:"memberOf,omitempty"`
	Members  []MySQLAccountRef `json:"members,omitempty"`
}

// MySQLTableGrant is what an account holds on one table.
type MySQLTableGrant struct {
	Table      string   `json:"table"`
	Privileges []string `json:"privileges"`
	Grant      bool     `json:"grant,omitempty"`
}

// MySQLRoleHeld is a role an account holds.
type MySQLRoleHeld struct {
	Role    MySQLAccountRef `json:"role"`
	Admin   bool            `json:"admin,omitempty"`
	Default bool            `json:"default,omitempty"`
}

// MySQLObjects answers mysql.objects.
type MySQLObjects struct {
	Tables    []MySQLObject `json:"tables"`
	Truncated bool          `json:"truncated,omitempty"`
}

// MySQLObject is a table or view.
type MySQLObject struct {
	Name string `json:"name"`
	View bool   `json:"view,omitempty"`
}
