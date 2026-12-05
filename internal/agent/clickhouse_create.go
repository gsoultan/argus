package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Making a ClickHouse database from Argus, and its owner: a user of the app's
own with every grant on that one database (GRANT ALL ON db.*). Every
statement comes from tunnel.CreatePlan and tunnel.OwnerPlan; a new password
becomes ClickHouse's salted SHA-256 here, so the statement that runs carries
the hash and the one shown says [redacted].
*/

// chPasswordHash is what stands for pw in IDENTIFIED WITH sha256_hash BY:
// the hex SHA-256 of pw and a fresh salt, and the salt.
func chPasswordHash(pw string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	salt := hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(pw + salt))
	return tunnel.ClickHouseString(hex.EncodeToString(sum[:])) + " SALT " + tunnel.ClickHouseString(salt), nil
}

func (a *chAdmin) hasDatabase(ctx context.Context, name string) (bool, error) {
	var n uint64
	err := a.conn.QueryRow(ctx, "SELECT count() FROM system.databases WHERE name = {db:String}",
		clickhouse.Named("db", name)).Scan(&n)
	return n > 0, err
}

// chUserInfo says whether a user is there, and whether it reaches every
// database already (a grant on *.*).
func chUserInfo(ctx context.Context, admin *chAdmin, user string) (exists, all bool, err error) {
	var n, g uint64
	err = admin.conn.QueryRow(ctx, `SELECT (SELECT count() FROM system.users WHERE name = {u:String}),
	  (SELECT count() FROM system.grants WHERE user_name = {u:String} AND database IS NULL)`,
		clickhouse.Named("u", user)).Scan(&n, &g)
	return n > 0, g > 0, err
}

// chOwns says whether user holds CREATE TABLE on db, which an owner made
// here does.
func chOwns(ctx context.Context, admin *chAdmin, user, db string) (bool, error) {
	var n uint64
	err := admin.conn.QueryRow(ctx, `SELECT count() FROM system.grants WHERE user_name = {u:String}
	  AND database = {db:String} AND access_type IN ('ALL', 'CREATE TABLE', 'CREATE')`,
		clickhouse.Named("u", user), clickhouse.Named("db", db)).Scan(&n)
	return n > 0, err
}

func chOwnerBefore(ctx context.Context, admin *chAdmin, c tunnel.GrantCreate, pw string, res *tunnel.CreateResult) (made, ok bool) {
	o := c.Owner
	if c.OwnerName() == "" {
		return false, true
	}
	exists, all, err := chUserInfo(ctx, admin, o.Name)
	if err != nil {
		res.Error = "ClickHouse did not answer: " + chMessage(err)
		return false, false
	}
	if o.Kind == tunnel.OwnerExisting {
		switch {
		case !exists:
			res.Error = "there is no user " + o.Name + " on this server"
			return false, false
		case all:
			res.Error = o.Name + " already has every database; pick a user of the app's own"
			return false, false
		}
		res.Steps = append(res.Steps, tunnel.CreateStep{Text: "The owner " + o.Name + " is a user on this server", OK: true})
		return false, true
	}
	if exists {
		res.Error = "the user " + o.Name + " is already on this server; pick it under an existing user, or another name"
		return false, false
	}
	secret, err := chPasswordHash(pw)
	if err != nil {
		res.Error = err.Error()
		return false, false
	}
	pre, _ := tunnel.OwnerPlan(c, secret)
	shown, _ := tunnel.OwnerPlan(c, tunnel.PasswordRedacted)
	for _, q := range pre {
		if err := admin.exec(ctx, q); err != nil {
			res.Error = chMessage(err)
			return false, false
		}
	}
	res.Statements = append(res.Statements, shown...)
	res.Steps = append(res.Steps, tunnel.CreateStep{Text: "Made the user " + o.Name + ", which can sign in", OK: true})
	return true, true
}

func chUndoUser(ctx context.Context, admin *chAdmin, o *tunnel.CreateOwner) tunnel.CreateStep {
	err := admin.exec(ctx, "DROP USER IF EXISTS "+tunnel.ClickHouseIdent(o.Name))
	return step(true, "Removed the user "+o.Name+" again, since the database was not made", err, chMessage)
}

func chOwnerAfter(ctx context.Context, admin *chAdmin, c tunnel.GrantCreate, pw string, res *tunnel.CreateResult) bool {
	if c.OwnerName() == "" {
		return true
	}
	_, post := tunnel.OwnerPlan(c, tunnel.PasswordRedacted)
	for _, q := range post {
		if err := admin.exec(ctx, q); err != nil {
			res.Steps = append(res.Steps, tunnel.CreateStep{Text: "Give " + c.Name + " to " + c.Owner.Name, Error: chMessage(err)})
			res.Error = "the database was made, but " + c.Owner.Name + " was not given it: " + chMessage(err)
			return false
		}
		res.Statements = append(res.Statements, q)
	}
	res.Steps = append(res.Steps, tunnel.CreateStep{Text: "Gave " + c.Owner.Name + " every grant on " + c.Name, OK: true})
	chSignInStep(ctx, c, pw, res)
	return true
}

// chSignInStep signs in as the owner with its new password, so the person
// knows it works before handing it to the app.
func chSignInStep(ctx context.Context, c tunnel.GrantCreate, pw string, res *tunnel.CreateResult) {
	if pw == "" {
		return
	}
	conn, err := chConnect(ctx, c.Host, c.Port, c.Owner.Name, pw, c.Name, nil)
	if err == nil {
		err = conn.Ping(ctx)
		_ = conn.Close(ctx)
	}
	res.Steps = append(res.Steps, step(true, c.Owner.Name+" signs in to "+c.Name, err, chMessage))
}

// chOwnerUsers are the users the dialog offers as an owner, with what each
// reaches today.
func chOwnerUsers(ctx context.Context, admin *chAdmin) []tunnel.OwnerUser {
	rows, err := admin.strings(ctx, `SELECT u.name,
	  toString(countIf(g.database IS NULL AND g.user_name != '') > 0),
	  arrayStringConcat(arraySort(groupUniqArrayIf(assumeNotNull(g.database), g.database IS NOT NULL)), ', ')
	FROM system.users u LEFT JOIN system.grants g ON g.user_name = u.name
	WHERE NOT startsWith(u.name, 'argus') AND u.name != 'default'
	GROUP BY u.name ORDER BY 2, 1 LIMIT 500`)
	if err != nil {
		return nil
	}
	var out []tunnel.OwnerUser
	for _, r := range rows {
		u := tunnel.OwnerUser{Name: r[0], All: r[1] == "true"}
		switch {
		case u.All:
			u.Reach = "every database already"
		case r[2] != "":
			u.Reach = "on " + r[2]
		}
		out = append(out, u)
	}
	return out
}

func createClickHouse(ctx context.Context, defFile string, c tunnel.GrantCreate, pw string) tunnel.CreateResult {
	admin, err := chAdminConn(ctx, c.Host, c.Port, c.ConfigPath, defFile)
	if err != nil {
		return tunnel.CreateResult{Error: err.Error()}
	}
	defer admin.close()
	res := tunnel.CreateResult{Version: admin.version}
	if c.Op == tunnel.CreateOpOptions {
		o := &tunnel.CreateOptions{Version: admin.version, Users: chOwnerUsers(ctx, admin)}
		if rows, err := admin.strings(ctx, "SELECT name FROM system.databases ORDER BY name LIMIT 2000"); err == nil {
			for _, r := range rows {
				o.Taken = append(o.Taken, r[0])
			}
		}
		res.OK, res.Options = true, o
		return res
	}
	taken, err := admin.hasDatabase(ctx, c.Name)
	if err != nil {
		res.Error = "ClickHouse did not answer: " + chMessage(err)
		return res
	}
	if taken {
		res.Exists, res.Error = true, "this server already has a database named "+c.Name
		return res
	}
	res.Steps = append(res.Steps, tunnel.CreateStep{Text: "The name " + c.Name + " is free", OK: true})
	made, ok := chOwnerBefore(ctx, admin, c, pw, &res)
	if !ok {
		return res
	}
	plan := tunnel.CreateDBPlan(c)
	if err := admin.exec(ctx, plan[0]); err != nil {
		res.Error = chMessage(err)
		res.Exists = strings.Contains(res.Error, "already exists")
		if made {
			res.Steps = append(res.Steps, chUndoUser(ctx, admin, c.Owner))
		}
		return res
	}
	res.Steps = append(res.Steps, tunnel.CreateStep{Text: "Created the database " + c.Name, OK: true})
	res.Statements = append(res.Statements, plan...)
	res.OK = chOwnerAfter(ctx, admin, c, pw, &res)
	return res
}

// ownClickHouse gives an existing database to a user, or the owner a new
// password.
func ownClickHouse(ctx context.Context, defFile string, c tunnel.GrantCreate, pw string) tunnel.CreateResult {
	admin, err := chAdminConn(ctx, c.Host, c.Port, c.ConfigPath, defFile)
	if err != nil {
		return tunnel.CreateResult{Error: err.Error()}
	}
	defer admin.close()
	res := tunnel.CreateResult{Version: admin.version}
	if ok, err := admin.hasDatabase(ctx, c.Name); err != nil || !ok {
		res.Error = "this server has no database named " + c.Name
		return res
	}
	if c.Op == tunnel.CreateOpSetPassword {
		o := c.Owner
		exists, all, err := chUserInfo(ctx, admin, o.Name)
		owns := false
		if err == nil && exists {
			owns, err = chOwns(ctx, admin, o.Name, c.Name)
		}
		switch {
		case err != nil:
			res.Error = chMessage(err)
		case !exists:
			res.Error = "there is no user " + o.Name + " on this server"
		case all:
			res.Error = o.Name + " has every database; its password is not changed from here"
		case !owns:
			res.Error = o.Name + " does not own " + c.Name + "; only the owner's password is set here"
		}
		if res.Error != "" {
			return res
		}
		secret, err := chPasswordHash(pw)
		if err == nil {
			err = admin.exec(ctx, tunnel.SetPasswordPlanWith(c, secret)[0])
		}
		if err != nil {
			res.Error = chMessage(err)
			return res
		}
		res.Statements = tunnel.SetPasswordPlan(c)
		res.Steps = append(res.Steps, tunnel.CreateStep{Text: "Gave " + o.Name + " a new password", OK: true})
		chSignInStep(ctx, c, pw, &res)
		res.OK = true
		return res
	}
	made, ok := chOwnerBefore(ctx, admin, c, pw, &res)
	if !ok {
		return res
	}
	if !chOwnerAfter(ctx, admin, c, pw, &res) {
		if made {
			res.Steps = append(res.Steps, chUndoUser(ctx, admin, c.Owner))
		}
		return res
	}
	res.OK = true
	return res
}
