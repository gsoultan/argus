package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
A pg.as_owner run that hands its object to another role (ALTER … OWNER TO),
on the helper's side; tunnel/maint_owner.go says why it is not run with SET
ROLE like the rest.

The statement sent is Argus's own (tunnel.MaintText), built from the names
alone, on the admin connection. Before it runs the helper reads, again, who
owns the object now and checks the role it goes to: what an owner is held
to (maintOwner's refusals), and CREATE on the relation's schema, which
Postgres asks of anyone but a superuser who hands a relation over.
*/

// handOver is what a hand-over did: whose account ran it, and whose the
// object was before.
type handOver struct {
	RanAs      string `json:"ranAs"`
	HandedFrom string `json:"handedFrom"`
}

// systemSchema is a schema Postgres keeps for itself; nothing in it is
// handed over.
func systemSchema(s string) bool {
	return s == "information_schema" || strings.HasPrefix(s, "pg_")
}

// handOverCheck reads who owns the object now and who runs the hand-over,
// or says why Argus will not hand it over.
func handOverCheck(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint) (handOver, error) {
	s, err := tunnel.ParseOwnerStatement(g.Options[tunnel.MaintOwnerSQL])
	if err != nil {
		return handOver{}, err
	}
	t := g.Target
	if systemSchema(t.Schema) {
		return handOver{}, fmt.Errorf("%s is Postgres's own; Argus does not hand it over", t)
	}
	var r [][]byte
	switch t.Object {
	case tunnel.OwnerOfSchema:
		r, err = row(ctx, conn, `SELECT pg_get_userbyid(n.nspowner), current_user FROM pg_namespace n WHERE n.nspname = $1`, t.Schema)
	case tunnel.OwnerOfRelation:
		r, err = row(ctx, conn, `SELECT pg_get_userbyid(c.relowner), current_user FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, t.Schema, t.Table)
	default:
		return handOver{}, errors.New("only a relation or a schema is handed to another role")
	}
	if err != nil {
		return handOver{}, err
	}
	if r == nil {
		return handOver{}, fmt.Errorf("%s is not in this database (dropped or renamed since it was asked for?)", t)
	}
	h := handOver{HandedFrom: string(r[0]), RanAs: string(r[1])}
	// The role it goes to is held to what Argus holds an owner to.
	if _, err := maintOwnerRole(ctx, conn, s.NewOwner, "the role "+t.String()+" would go to,"); err != nil {
		return h, err
	}
	if t.Object == tunnel.OwnerOfRelation {
		c, err := row(ctx, conn, `SELECT has_schema_privilege($1, $2, 'CREATE')`, s.NewOwner, t.Schema)
		if err != nil {
			return h, err
		}
		if c == nil || string(c[0]) != "t" {
			return h, fmt.Errorf("%s may not create in schema %s, and Postgres gives a relation only to a role that may; "+
				"grant it CREATE on the schema first (GRANT CREATE ON SCHEMA %s TO %s)", s.NewOwner, t.Schema,
				tunnel.PGIdent(t.Schema), tunnel.PGIdent(s.NewOwner))
		}
	}
	return h, nil
}

// maintHandOver hands the run's object to the role its statement names,
// with the checks read again now.
func maintHandOver(ctx context.Context, conn *caduceus.Conn, g tunnel.GrantMaint, stmt string) (handOver, error) {
	h, err := handOverCheck(ctx, conn, g)
	if err != nil {
		return h, err
	}
	lock := g.LockTimeoutMS
	if lock == 0 {
		lock = tunnel.MaintLockTimeoutMS
	}
	for _, s := range []string{
		"SET application_name = " + tunnel.PGLiteral(tunnel.MaintRunTag(g.RunID)),
		"SET lock_timeout = " + strconv.Itoa(lock),
		"SET statement_timeout = 0",
	} {
		if _, err := pgExec(ctx, conn, s); err != nil {
			return h, err
		}
	}
	if res := pgRead(ctx, conn, stmt, nil); res.Err != nil {
		return h, res.Err
	}
	return h, nil
}
