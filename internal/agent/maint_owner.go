package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
A pg.as_owner run (tunnel/maint_owner.go), on the helper's side.

The helper signs in as the server's postgres account, which may SET ROLE to
anyone. It looks up who owns the statement's object, refuses an owner whose
rights are more than an owner's, then runs the statement after SET ROLE to
that owner: Postgres checks it as it would for the owner's own session.
*/

// ownerSQL reads who acts for a pg.as_owner target, with what disqualifies
// them: superuser, Postgres's own, server files or programs, Argus's own.
func ownerSQL(object string) string {
	who := `SELECT r.rolname, r.rolsuper, r.oid < 16384 OR r.rolname LIKE 'pg\_%',
		coalesce((SELECT bool_or(pg_has_role(r.oid, g.oid, 'MEMBER')) FROM pg_roles g
		  WHERE g.rolname IN ('pg_execute_server_program', 'pg_write_server_files', 'pg_read_server_files')), false),
		coalesce(shobj_description(r.oid, 'pg_authid'), '')`
	switch object {
	case tunnel.OwnerOfSchema:
		// public belongs to pg_database_owner from Postgres 15 on: a role
		// whose one member is the database's owner, and that is who acts.
		return who + ` FROM pg_namespace n JOIN pg_roles o ON o.oid = n.nspowner
		JOIN pg_database d ON d.datname = current_database()
		JOIN pg_roles r ON r.oid = CASE WHEN o.rolname = 'pg_database_owner' THEN d.datdba ELSE n.nspowner END
		WHERE n.nspname = $1`
	case tunnel.OwnerOfRole:
		return who + ` FROM pg_roles r WHERE r.rolname = $1`
	}
	return who + ` FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_roles r ON r.oid = c.relowner
		WHERE n.nspname = $1 AND c.relname = $2`
}

// maintOwner is the role a pg.as_owner run acts as, or why there is none
// Argus will act as.
func maintOwner(ctx context.Context, conn *caduceus.Conn, t tunnel.MaintTarget) (string, error) {
	var args []string
	switch t.Object {
	case tunnel.OwnerOfSchema:
		args = []string{t.Schema}
	case tunnel.OwnerOfRole:
		args = []string{t.Role}
	case tunnel.OwnerOfRelation:
		args = []string{t.Schema, t.Table}
	default:
		return "", errors.New("the run names no object to act as the owner of")
	}
	r, err := row(ctx, conn, ownerSQL(t.Object), args...)
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", fmt.Errorf("%s is not in this database (dropped or renamed since it was asked for?)", t)
	}
	belongs := fmt.Sprintf("%s belongs to %s,", t, string(r[0]))
	if t.Object == tunnel.OwnerOfRole {
		belongs = string(r[0]) + " is"
	}
	return ownerRefused(r, belongs, false)
}

// maintOwnerRole checks a role by name as maintOwner checks an owner.
// belongs opens the refusal: "the role x would go to,".
func maintOwnerRole(ctx context.Context, conn *caduceus.Conn, role, belongs string) (string, error) {
	r, err := row(ctx, conn, ownerSQL(tunnel.OwnerOfRole), role)
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", fmt.Errorf("there is no role %s in this Postgres", role)
	}
	return ownerRefused(r, belongs+" "+role+", is", true)
}

// ownerRefused is the role in r (ownerSQL's row), or why Argus will not
// act for it; giving words it for a role an object would be handed to.
func ownerRefused(r [][]byte, belongs string, giving bool) (string, error) {
	role := string(r[0])
	if giving {
		why := ""
		switch {
		case string(r[1]) == "t":
			why = "a superuser"
		case string(r[2]) == "t":
			why = "one of Postgres's own roles"
		case string(r[3]) == "t":
			why = "a role that may read or write the server's files or run programs on it"
		case len(r[4]) >= len(roleMarker) && string(r[4][:len(roleMarker)]) == roleMarker:
			why = "one of Argus's own roles (a level's, or a person's)"
		}
		if why != "" {
			return "", fmt.Errorf("%s %s; Argus hands objects only to roles it would act as the owner for", belongs, why)
		}
		return role, nil
	}
	switch {
	case string(r[1]) == "t":
		return "", fmt.Errorf("%s a superuser; Argus runs a statement as its object's owner, never as a superuser. Ask whoever runs this Postgres", belongs)
	case string(r[2]) == "t":
		return "", fmt.Errorf("%s one of Postgres's own roles; Argus does not act as those", belongs)
	case string(r[3]) == "t":
		return "", fmt.Errorf("%s a role that may read or write the server's files or run programs on it; Argus does not lend that", belongs)
	case len(r[4]) >= len(roleMarker) && string(r[4][:len(roleMarker)]) == roleMarker:
		return "", fmt.Errorf("%s one of Argus's own roles (a level's, or a person's); run it in a query tab at that level instead", belongs)
	}
	return role, nil
}

// maintRunAsOwner runs a pg.as_owner statement as its object's owner, read
// again now (ownership may have moved since the run was asked for), and
// says who that was.
func maintRunAsOwner(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint, stmt string) (string, error) {
	owner, err := maintOwner(ctx, conn, g.Target)
	if err != nil {
		return "", err
	}
	lock := g.LockTimeoutMS
	if lock == 0 {
		lock = tunnel.MaintLockTimeoutMS
	}
	steps := []string{
		"SET application_name = " + tunnel.PGLiteral(tunnel.MaintRunTag(g.RunID)),
		"SET lock_timeout = " + strconv.Itoa(lock),
		"SET statement_timeout = 0",
	}
	if g.Target.Object == tunnel.OwnerOfRelation {
		// A name the statement leaves to the search path is the one the
		// owner was read for.
		steps = append(steps, "SET search_path = "+tunnel.PGIdent(g.Target.Schema))
	}
	steps = append(steps, "SET ROLE "+tunnel.PGIdent(owner))
	for _, s := range steps {
		if _, err := pgExec(ctx, conn, s); err != nil {
			return owner, err
		}
	}
	// The extended protocol takes one statement, whatever the text holds.
	if res := pgRead(ctx, conn, stmt, nil); res.Err != nil {
		_, _ = pgExec(context.WithoutCancel(ctx), conn, "RESET ROLE")
		return owner, res.Err
	}
	_, err = pgExec(ctx, conn, "RESET ROLE")
	return owner, err
}

// errText is err's text, or empty for none.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
