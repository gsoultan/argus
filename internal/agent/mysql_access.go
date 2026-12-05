package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB accounts and access for a DBA session (see
tunnel/mysqlaccess.go). Run as the administrator: the person's argus- user
may grant on this database, but not make or drop accounts, nor see who else
holds what.

Who holds what is read from information_schema's privilege tables, which the
administrator sees whole, and from mysql.procs_priv for routines. Roles and
who holds them come from mysql.roles_mapping on MariaDB and mysql.role_edges
and mysql.default_roles on MySQL 8; MySQL 5.7 has none.
*/

// myAccountsMax bounds the accounts one reading looks at.
const myAccountsMax = 5000

// myObjectsMax bounds the tables mysql.objects lists.
const myObjectsMax = 2000

// myAccounts is what the server holds about every account, for one
// database.
type myAccounts struct {
	reading tunnel.MySQLAccountsReading
	all     map[string]*tunnel.MySQLAccountInfo
	order   []string
}

func (m *myAccounts) get(a tunnel.MySQLAccountRef) *tunnel.MySQLAccountInfo {
	return m.all[tunnel.MySQLGrantee(a)]
}

// mysqlEscapeDB is a database name the way a GRANT ON db.* stores it, with
// its wildcards escaped: MySQLGrantDB without the backticks.
func mysqlEscapeDB(name string) string {
	return strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(name)
}

// mysqlMajor is the major version in a VERSION() string, 0 if there is none.
func mysqlMajor(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}

// readMyAccounts reads every account and role, what each holds on db and
// elsewhere, and the roles each holds.
func readMyAccounts(ctx context.Context, c *sql.Conn, admin *mysqlAdmin, db string) (*myAccounts, error) {
	m := &myAccounts{all: map[string]*tunnel.MySQLAccountInfo{}}
	r := &m.reading
	r.Version = admin.version
	r.Flavor = tunnel.MyFlavorMySQL
	if admin.mariaDB() {
		r.Flavor = tunnel.MyFlavorMariaDB
	}
	r.Roles = r.Flavor == tunnel.MyFlavorMariaDB || mysqlMajor(admin.version) >= 8
	r.RoleUseBug = r.Roles && r.Flavor == tunnel.MyFlavorMySQL && mysqlEscapeDB(db) != db

	if err := m.readUsers(ctx, c); err != nil {
		return nil, err
	}
	m.readPrivileges(ctx, c, db)
	if r.Roles {
		m.readRoles(ctx, c)
	}
	m.partition()
	return m, nil
}

func (m *myAccounts) add(a tunnel.MySQLAccountRef, role, locked bool) {
	k := tunnel.MySQLGrantee(a)
	if _, ok := m.all[k]; ok {
		return
	}
	m.all[k] = &tunnel.MySQLAccountInfo{MySQLAccountRef: a, Role: role, Locked: locked,
		Argus: strings.HasPrefix(strings.ToLower(a.User), tunnel.StoreUserPrefix)}
	m.order = append(m.order, k)
}

// readUsers reads every account and role, and which are roles and locked.
func (m *myAccounts) readUsers(ctx context.Context, c *sql.Conn) error {
	q := `SELECT User, Host, account_locked = 'Y', account_locked = 'Y' AND authentication_string = ''
FROM mysql.user ORDER BY User, Host LIMIT ` + strconv.Itoa(myAccountsMax+1)
	if m.reading.Flavor == tunnel.MyFlavorMariaDB {
		q = `SELECT u.User, u.Host, COALESCE(JSON_VALUE(g.Priv, '$.account_locked'), 'false') = 'true', u.is_role = 'Y'
FROM mysql.user u LEFT JOIN mysql.global_priv g ON g.User = u.User AND g.Host = u.Host
ORDER BY u.User, u.Host LIMIT ` + strconv.Itoa(myAccountsMax+1)
	}
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return fmt.Errorf("could not read the accounts: %s", mysqlMessage(err))
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var user, host string
		var locked, role bool
		if err := rows.Scan(&user, &host, &locked, &role); err != nil {
			return err
		}
		if n++; n > myAccountsMax {
			m.reading.Truncated = true
			break
		}
		if user == "" || tunnel.MySQLSystemUser(user) {
			continue
		}
		if !m.reading.Roles {
			role = false
		}
		m.add(tunnel.MySQLAccountRef{User: user, Host: host}, role, locked && !role)
	}
	return rows.Err()
}

// readPrivileges reads what each account holds on db, on every database, and
// on any other.
func (m *myAccounts) readPrivileges(ctx context.Context, c *sql.Conn, db string) {
	esc := mysqlEscapeDB(db)
	here := func(schema string) bool { return schema == db || schema == esc }
	missing := func(what string, err error) {
		m.reading.Missing = append(m.reading.Missing, what+": "+mysqlMessage(err))
	}
	type priv struct{ grantee, schema, table, privilege, grantable string }
	scan := func(q string, cols int) ([]priv, error) {
		rows, err := c.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []priv
		for rows.Next() {
			var p priv
			dest := []any{&p.grantee, &p.schema, &p.table, &p.privilege, &p.grantable}
			if err := rows.Scan(dest[:cols]...); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	}
	elsewhere := func(a *tunnel.MySQLAccountInfo, schema string) {
		if !here(schema) && !slices.Contains(a.Elsewhere, schema) {
			a.Elsewhere = append(a.Elsewhere, schema)
		}
	}

	if ps, err := scan(`SELECT GRANTEE, '', '', PRIVILEGE_TYPE, IS_GRANTABLE FROM information_schema.USER_PRIVILEGES`, 5); err != nil {
		missing("privileges on every database", err)
	} else {
		for _, p := range ps {
			if a := m.all[p.grantee]; a != nil && p.privilege != "USAGE" {
				a.Global = append(a.Global, p.privilege)
			}
		}
	}
	if ps, err := scan(`SELECT GRANTEE, TABLE_SCHEMA, '', PRIVILEGE_TYPE, IS_GRANTABLE FROM information_schema.SCHEMA_PRIVILEGES`, 5); err != nil {
		missing("privileges on databases", err)
	} else {
		for _, p := range ps {
			a := m.all[p.grantee]
			if a == nil {
				continue
			}
			if !here(p.schema) {
				elsewhere(a, p.schema)
				continue
			}
			if !slices.Contains(a.Database, p.privilege) {
				a.Database = append(a.Database, p.privilege)
			}
			a.DatabaseGrant = a.DatabaseGrant || p.grantable == "YES"
		}
	}
	if ps, err := scan(`SELECT GRANTEE, TABLE_SCHEMA, TABLE_NAME, PRIVILEGE_TYPE, IS_GRANTABLE FROM information_schema.TABLE_PRIVILEGES
ORDER BY TABLE_NAME`, 5); err != nil {
		missing("privileges on tables", err)
	} else {
		for _, p := range ps {
			a := m.all[p.grantee]
			if a == nil {
				continue
			}
			if p.schema != db {
				elsewhere(a, p.schema)
				continue
			}
			i := slices.IndexFunc(a.Tables, func(t tunnel.MySQLTableGrant) bool { return t.Table == p.table })
			if i < 0 {
				a.Tables = append(a.Tables, tunnel.MySQLTableGrant{Table: p.table})
				i = len(a.Tables) - 1
			}
			a.Tables[i].Privileges = append(a.Tables[i].Privileges, p.privilege)
			a.Tables[i].Grant = a.Tables[i].Grant || p.grantable == "YES"
		}
	}
	// Columns and routines elsewhere make an account not this database's
	// alone; here they are left for SHOW GRANTS.
	if ps, err := scan(`SELECT DISTINCT GRANTEE, TABLE_SCHEMA FROM information_schema.COLUMN_PRIVILEGES`, 2); err != nil {
		missing("privileges on columns", err)
	} else {
		for _, p := range ps {
			if a := m.all[p.grantee]; a != nil && p.schema != db {
				elsewhere(a, p.schema)
			}
		}
	}
	rows, err := c.QueryContext(ctx, `SELECT DISTINCT User, Host, Db FROM mysql.procs_priv`)
	if err != nil {
		missing("privileges on routines", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var user, host, schema string
		if rows.Scan(&user, &host, &schema) != nil {
			continue
		}
		if a := m.get(tunnel.MySQLAccountRef{User: user, Host: host}); a != nil && schema != db {
			elsewhere(a, schema)
		}
	}
}

// readRoles reads who holds which role, with the admin option, and each
// account's default roles.
func (m *myAccounts) readRoles(ctx context.Context, c *sql.Conn) {
	type edge struct {
		to, role tunnel.MySQLAccountRef
		admin    bool
	}
	var edges []edge
	defaults := map[string][]tunnel.MySQLAccountRef{}
	mariadb := m.reading.Flavor == tunnel.MyFlavorMariaDB
	q := `SELECT TO_USER, TO_HOST, FROM_USER, FROM_HOST, WITH_ADMIN_OPTION = 'Y' FROM mysql.role_edges`
	if mariadb {
		q = `SELECT User, Host, Role, '', Admin_option = 'Y' FROM mysql.roles_mapping`
	}
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		m.reading.Missing = append(m.reading.Missing, "roles: "+mysqlMessage(err))
		return
	}
	for rows.Next() {
		var e edge
		if rows.Scan(&e.to.User, &e.to.Host, &e.role.User, &e.role.Host, &e.admin) == nil {
			edges = append(edges, e)
		}
	}
	rows.Close()

	q = `SELECT USER, HOST, DEFAULT_ROLE_USER, DEFAULT_ROLE_HOST FROM mysql.default_roles`
	if mariadb {
		q = `SELECT User, Host, default_role, '' FROM mysql.user WHERE default_role <> ''`
	}
	if rows, err := c.QueryContext(ctx, q); err == nil {
		for rows.Next() {
			var to, role tunnel.MySQLAccountRef
			if rows.Scan(&to.User, &to.Host, &role.User, &role.Host) == nil {
				k := tunnel.MySQLGrantee(to)
				defaults[k] = append(defaults[k], role)
			}
		}
		rows.Close()
	}

	for _, e := range edges {
		a, r := m.get(e.to), m.get(e.role)
		if a == nil || r == nil {
			continue
		}
		r.Role = true
		r.Locked = false
		a.MemberOf = append(a.MemberOf, tunnel.MySQLRoleHeld{Role: e.role, Admin: e.admin,
			Default: slices.Contains(defaults[tunnel.MySQLGrantee(e.to)], e.role)})
		r.Members = append(r.Members, e.to)
	}
}

// partition splits the accounts into those the panel lists (with a privilege
// here, every role, and whoever holds a role that has one) and the others.
func (m *myAccounts) partition() {
	r := &m.reading
	r.Accounts = []tunnel.MySQLAccountInfo{}
	r.Others = []tunnel.MySQLAccountRef{}
	holdsHere := func(a *tunnel.MySQLAccountInfo) bool { return len(a.Database) > 0 || len(a.Tables) > 0 }
	for _, k := range m.order {
		a := m.all[k]
		listed := a.Role || holdsHere(a)
		for _, h := range a.MemberOf {
			if role := m.get(h.Role); role != nil && holdsHere(role) {
				listed = true
			}
		}
		switch {
		case listed:
			r.Accounts = append(r.Accounts, *a)
		case !a.Argus && len(r.Others) < 500:
			r.Others = append(r.Others, a.MySQLAccountRef)
		}
	}
}

// myReach refuses a change the panel does not make: to an account or role
// that is not there, is the wrong kind, is Argus's, or holds privileges on
// other databases or on every one.
func (m *myAccounts) reach(op *tunnel.PGAdminOp, flavor string) string {
	alone := func(a tunnel.MySQLAccountRef, role bool, what string) string {
		x := m.get(a)
		switch {
		case x == nil:
			return fmt.Sprintf("%s is not on this server", tunnel.MySQLAccount(a))
		case x.Role != role && role:
			return fmt.Sprintf("%s is an account, not a role", tunnel.MySQLAccount(a))
		case x.Role != role:
			return fmt.Sprintf("%s is a role, not an account", tunnel.MySQLAccount(a))
		case len(x.Global) > 0:
			return fmt.Sprintf("%s holds %s on every database; %s it here would reach past this one",
				tunnel.MySQLAccount(a), strings.Join(x.Global, ", "), what)
		case len(x.Elsewhere) > 0:
			return fmt.Sprintf("%s also holds privileges on %s; %s it here would change those too",
				tunnel.MySQLAccount(a), strings.Join(x.Elsewhere, ", "), what)
		}
		return ""
	}
	exists := func(a tunnel.MySQLAccountRef) string {
		if m.get(a) == nil {
			return fmt.Sprintf("%s is not on this server", tunnel.MySQLAccount(a))
		}
		return ""
	}
	free := func(a tunnel.MySQLAccountRef) string {
		if m.get(a) != nil {
			return fmt.Sprintf("%s is already on this server", tunnel.MySQLAccount(a))
		}
		return ""
	}
	roles := func(rs []tunnel.MySQLAccountRef) string {
		for _, r := range rs {
			if why := alone(r, true, "giving"); why != "" {
				return why
			}
		}
		return ""
	}
	if !m.reading.Roles {
		switch op.Kind {
		case tunnel.AdminMyRoleCreate, tunnel.AdminMyRoleDrop, tunnel.AdminMyMember, tunnel.AdminMyUnmember:
			return "MySQL " + m.reading.Version + " has no roles; they came in MySQL 8"
		}
		if op.MyAccount != nil && len(op.MyAccount.Roles) > 0 {
			return "MySQL " + m.reading.Version + " has no roles; they came in MySQL 8"
		}
	}
	a := op.MyAccount
	switch op.Kind {
	case tunnel.AdminMyUserCreate, tunnel.AdminMyRoleCreate:
		if why := free(tunnel.MySQLAccountRef{User: a.User, Host: a.Host}); why != "" {
			return why
		}
		return roles(a.Roles)
	case tunnel.AdminMyUserAlter:
		return alone(tunnel.MySQLAccountRef{User: a.User, Host: a.Host}, false, "changing")
	case tunnel.AdminMyUserDrop:
		return alone(tunnel.MySQLAccountRef{User: a.User, Host: a.Host}, false, "dropping")
	case tunnel.AdminMyRoleDrop:
		return alone(tunnel.MySQLAccountRef{User: a.User, Host: a.Host}, true, "dropping")
	case tunnel.AdminMyMember:
		if op.MyMember.Default && op.MyMember.Flavor != flavor {
			return "this server is " + flavor + ", which sets a default role its own way; read the accounts again"
		}
		if why := alone(op.MyMember.Role, true, "giving"); why != "" {
			return why
		}
		return exists(op.MyMember.Account)
	case tunnel.AdminMyUnmember:
		if why := exists(op.MyMember.Role); why != "" {
			return why
		}
		return exists(op.MyMember.Account)
	case tunnel.AdminMyGrant, tunnel.AdminMyRevoke:
		return exists(op.MyGrant.Grantee)
	}
	return ""
}

// readMyObjects lists the tables and views in db.
func readMyObjects(ctx context.Context, c *sql.Conn, db string) (tunnel.MySQLObjects, error) {
	out := tunnel.MySQLObjects{Tables: []tunnel.MySQLObject{}}
	rows, err := c.QueryContext(ctx, `SELECT TABLE_NAME, TABLE_TYPE = 'VIEW' FROM information_schema.TABLES
WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME LIMIT `+strconv.Itoa(myObjectsMax+1), db)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var o tunnel.MySQLObject
		if err := rows.Scan(&o.Name, &o.View); err != nil {
			return out, err
		}
		if len(out.Tables) == myObjectsMax {
			out.Truncated = true
			break
		}
		out.Tables = append(out.Tables, o)
	}
	return out, rows.Err()
}

// access answers mysql.accounts and mysql.objects, and runs the access
// changes.
func (s *mysqlSession) access(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	answer := func(v any) error {
		b, _ := json.Marshal(v)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "accounts, roles and privileges are DBA work; this session is at " + s.db.Level})
	}
	change := tunnel.MySQLAccessKind(op.Kind)
	var run, text []string
	if change {
		var err error
		if run, text, err = tunnel.MySQLAccessSQL(op, s.db.Name); err != nil {
			return fail(err.Error())
		}
		if op.Preview {
			return answer(PGAdminDone{SQL: strings.Join(text, ";\n")})
		}
	}

	actx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	admin, err := adminConn(actx, s.f.cfg.Sockets, s.db)
	if err != nil {
		return fail(err.Error())
	}
	defer admin.close()
	c, err := admin.db.Conn(actx)
	if err != nil {
		return fail(mysqlMessage(err))
	}
	defer c.Close()

	if op.Kind == tunnel.AdminMyObjects {
		objs, err := readMyObjects(actx, c, s.db.Name)
		if err != nil {
			return fail("could not list the tables: " + mysqlMessage(err))
		}
		return answer(objs)
	}
	accounts, err := readMyAccounts(actx, c, admin, s.db.Name)
	if err != nil {
		return fail(err.Error())
	}
	if !change {
		return answer(accounts.reading)
	}
	if why := accounts.reach(op, accounts.reading.Flavor); why != "" {
		return fail(why)
	}

	// Recorded before anything runs. No record, no change.
	joined := strings.Join(text, ";\n")
	if err := s.rec.write(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: joined, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	for i, q := range run {
		if _, err := c.ExecContext(actx, q); err != nil {
			msg := mysqlMessage(err)
			if i > 0 {
				msg = fmt.Sprintf("%s (after %s, which stands)", msg, strings.Join(text[:i], "; "))
			}
			if rerr := s.rec.write(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: time.Since(start).Milliseconds()}); rerr != nil {
				return rerr
			}
			return fail(msg)
		}
	}
	ms := time.Since(start).Milliseconds()
	tag := myTag(text[0])
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(PGAdminDone{SQL: joined, Tag: tag})
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms})
}

// myTag is a change's command tag: GRANT, REVOKE, or the first statement's
// first two words, CREATE USER and the like.
func myTag(first string) string {
	f := strings.Fields(first)
	if len(f) < 2 || f[0] == "GRANT" || f[0] == "REVOKE" {
		return f[0]
	}
	return f[0] + " " + f[1]
}
