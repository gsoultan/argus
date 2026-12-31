package tunnel

import (
	"errors"
	"fmt"
	"strings"
)

/*
A statement only an object's owner may run, run by Argus as that owner.

Postgres keeps ALTER TABLE, COMMENT, GRANT and the like to an object's
owner, and ALTER ROLE … SET to the role itself (or a superuser). The DBA
level role owns only what it made or adopted, so on an application's
tables and roles it is refused with 42501. A DBA proposes the statement
instead; someone else approves it, on every database, as for any
maintenance that locks a table; and the agent runs it with SET ROLE to the
owner: the table's, the schema's, or for ALTER ROLE the role's own.

SET ROLE is the point. The statement runs with exactly the rights of the
role that could have run it anyway, so nothing in it (a DEFAULT, a CHECK,
a USING) can do what that role could not, and Postgres does every check.
Argus lends an owner's rights, never a superuser's: the agent refuses an
owner that is a superuser, one of Postgres's own roles, one that may read
or write the server's files or run programs there, and the roles Argus
manages itself.

Which owner is read from the statement, so only forms whose object can be
read for certain are accepted; anything else is refused with what to do
instead. One statement, never several: the agent also sends it over the
extended protocol, which refuses a second.

A new table (CREATE TABLE schema.name) is made as the owner of the schema
it goes in, so it belongs to that role from the start: the application's own
role for an application's schema, rather than Argus's DBA level, which is
what a table typed into a query tab at DBA belongs to.

Handing an object to another role (ALTER … OWNER TO) is the one statement
SET ROLE cannot carry: Postgres lets the owner give its object away only to
a role it is itself a member of, which an application's role seldom is, and
an object a superuser made cannot be run as its owner at all. So a hand-over
is read to its parts (the object, and the role it goes to), and the agent
sends Argus's own text, built from those names alone, on the admin
connection: nothing a person typed runs with those rights. The role it goes
to is held to what an owner is held to (no superuser, none of Postgres's or
Argus's own roles, none that may touch the server's files), and must be
able to create in the relation's schema, as Postgres asks of anyone but a
superuser. Postgres's own schemas are never handed over.
*/

// MaintPGAsOwner runs one statement (MaintOwnerSQL) as its object's owner.
const MaintPGAsOwner = "pg.as_owner"

// MaintOwnerSQL is a pg.as_owner run's statement, as typed.
const MaintOwnerSQL = "sql"

// MaintOwnerMaxSQL bounds the statement: what is approved has to be read.
const MaintOwnerMaxSQL = 8192

// What a pg.as_owner run acts as the owner of (MaintTarget.Object).
const (
	OwnerOfRelation = "relation" // a table, view, sequence, index or foreign table
	OwnerOfSchema   = "schema"
	OwnerOfRole     = "role" // the role itself, for ALTER ROLE … SET
)

// OwnerStatement is what ParseOwnerStatement reads from a statement.
type OwnerStatement struct {
	// Object is OwnerOfRelation, OwnerOfSchema or OwnerOfRole.
	Object string
	// Schema is the relation's schema as written; empty when the
	// statement leaves it to the search path.
	Schema string
	// Name is the relation, schema or role.
	Name string
	// What is the statement's kind, as a person reads it: "ALTER TABLE".
	What string
	// NewOwner is, for ALTER … OWNER TO and nothing else in it, the role
	// the object is handed to (handover.go in the agent).
	NewOwner string
}

// HandOver says the statement only gives its object to another role.
func (s OwnerStatement) HandOver() bool { return s.NewOwner != "" }

// handOverText is the statement a hand-over runs: Argus's own, built from
// the names, never the typed text.
func handOverText(t MaintTarget, s OwnerStatement) string {
	if s.Object == OwnerOfSchema {
		return "ALTER SCHEMA " + PGIdent(t.Schema) + " OWNER TO " + PGIdent(s.NewOwner)
	}
	return s.What + " " + PGIdent(t.Schema) + "." + PGIdent(t.Table) + " OWNER TO " + PGIdent(s.NewOwner)
}

// OwnerTarget is the run's target for s: a relation left to the search path
// is looked for in schema.
func (s OwnerStatement) OwnerTarget(schema string) MaintTarget {
	switch s.Object {
	case OwnerOfSchema:
		return MaintTarget{Object: OwnerOfSchema, Schema: s.Name}
	case OwnerOfRole:
		return MaintTarget{Object: OwnerOfRole, Role: s.Name}
	}
	if s.Schema != "" {
		schema = s.Schema
	}
	return MaintTarget{Object: OwnerOfRelation, Schema: schema, Table: s.Name}
}

// relationWords are what may follow ALTER, COMMENT ON and the like to name
// a relation.
var relationWords = [][]string{
	{"materialized", "view"}, {"foreign", "table"}, {"table"}, {"view"}, {"sequence"}, {"index"},
}

// ownerRefusal is a statement Argus will not run as the owner, with what
// to do instead.
type ownerRefusal string

func (e ownerRefusal) Error() string { return string(e) }

const ownerForms = "Argus runs ALTER TABLE, VIEW, MATERIALIZED VIEW, SEQUENCE, INDEX, FOREIGN TABLE or SCHEMA (OWNER TO included); COMMENT ON; " +
	"GRANT and REVOKE on one table, sequence or schema; CREATE TABLE in a named schema, as that schema's owner; CREATE and DROP INDEX; " +
	"CREATE, ALTER and DROP POLICY or TRIGGER; " +
	"REFRESH MATERIALIZED VIEW; and ALTER ROLE … SET or RESET"

// ParseOwnerStatement reads which object's owner sql needs, or says why
// Argus will not run it as the owner.
func ParseOwnerStatement(sql string) (OwnerStatement, error) {
	if strings.TrimSpace(sql) == "" {
		return OwnerStatement{}, ownerRefusal("there is no statement")
	}
	if len(sql) > MaintOwnerMaxSQL {
		return OwnerStatement{}, ownerRefusal(fmt.Sprintf("the statement is longer than %d characters; an approver has to be able to read it", MaintOwnerMaxSQL))
	}
	if strings.ContainsRune(sql, 0) {
		return OwnerStatement{}, ownerRefusal("the statement holds a NUL character")
	}
	toks := lexSQL(sql)
	for i, t := range toks {
		if t.punct == ';' && t.depth == 0 {
			if i != len(toks)-1 {
				return OwnerStatement{}, ownerRefusal("that is more than one statement; Argus runs one at a time as the owner")
			}
			toks = toks[:i]
		}
	}
	p := ownerParser{toks: toks}
	s, err := p.statement()
	if err != nil {
		return OwnerStatement{}, err
	}
	if s.Name == "" {
		return OwnerStatement{}, ownerRefusal("could not read which object the statement is on")
	}
	return s, nil
}

// OwnerSQL is the statement a pg.as_owner run sends: sql without the
// semicolon it may end with, once it has been read.
func OwnerSQL(sql string) string {
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql), ";"))
}

type ownerParser struct {
	toks []sqlToken
	i    int
}

// word says the next token is the bare word w, and steps past it.
func (p *ownerParser) word(w string) bool {
	if p.i < len(p.toks) && p.toks[p.i].punct == 0 && !p.toks[p.i].quoted && p.toks[p.i].text == w {
		p.i++
		return true
	}
	return false
}

// words steps past ws, all of them, or none.
func (p *ownerParser) words(ws ...string) bool {
	at := p.i
	for _, w := range ws {
		if !p.word(w) {
			p.i = at
			return false
		}
	}
	return true
}

// relationWord reads TABLE, MATERIALIZED VIEW and the like.
func (p *ownerParser) relationWord() (string, bool) {
	for _, ws := range relationWords {
		if p.words(ws...) {
			return strings.ToUpper(strings.Join(ws, " ")), true
		}
	}
	return "", false
}

// name reads a name of up to max parts.
func (p *ownerParser) name(max int) ([]string, error) {
	parts, j := readParts(p.toks, p.i)
	if len(parts) == 0 {
		return nil, ownerRefusal("could not read which object the statement is on")
	}
	if len(parts) > max {
		return nil, ownerRefusal("the name " + strings.Join(parts, ".") + " has more parts than Argus can read; name the object as schema.name")
	}
	for k, part := range parts {
		if part == "" || len(part) > 63 {
			return nil, ownerRefusal("the name " + strings.Join(parts, ".") + " is not a Postgres name")
		}
		// A bare keyword where the name should be is a form Argus does
		// not read (ALL IN TABLESPACE, CURRENT_USER and the like).
		if !p.toks[p.i+2*k].quoted && ownerKeywords[part] {
			return nil, ownerRefusal(strings.ToUpper(part) + " is not an object Argus can find the owner of. " + ownerForms)
		}
	}
	p.i = j
	return parts, nil
}

// ownerKeywords may not stand for an object's name, bare.
var ownerKeywords = map[string]bool{"all": true, "current_user": true, "current_role": true, "session_user": true,
	"if": true, "only": true, "on": true, "to": true, "from": true, "in": true}

// grantElsewhere are the objects GRANT can name that Argus does not grant
// on as the owner.
var grantElsewhere = map[string]bool{"function": true, "functions": true, "procedure": true, "routine": true, "database": true,
	"tablespace": true, "type": true, "domain": true, "language": true, "large": true, "foreign": true, "parameter": true}

// relation reads [schema.]name into s.
func (p *ownerParser) relation(s *OwnerStatement) error {
	parts, err := p.name(2)
	if err != nil {
		return err
	}
	s.Object = OwnerOfRelation
	if len(parts) == 2 {
		s.Schema, s.Name = parts[0], parts[1]
	} else {
		s.Name = parts[0]
	}
	return nil
}

func (p *ownerParser) schema(s *OwnerStatement) error {
	parts, err := p.name(1)
	if err != nil {
		return err
	}
	s.Object, s.Name = OwnerOfSchema, parts[0]
	return nil
}

func (p *ownerParser) statement() (OwnerStatement, error) {
	var s OwnerStatement
	switch {
	case p.word("alter"):
		return s, p.alter(&s)
	case p.words("comment", "on"):
		return s, p.comment(&s)
	case p.word("grant"):
		s.What = "GRANT"
		return s, p.grant(&s, "to")
	case p.word("revoke"):
		s.What = "REVOKE"
		return s, p.grant(&s, "from")
	case p.word("create"):
		return s, p.create(&s)
	case p.word("drop"):
		return s, p.drop(&s)
	case p.words("refresh", "materialized", "view"):
		s.What = "REFRESH MATERIALIZED VIEW"
		p.word("concurrently")
		return s, p.relation(&s)
	}
	return s, ownerRefusal(ownerForms + ".")
}

func (p *ownerParser) alter(s *OwnerStatement) error {
	if w, ok := p.relationWord(); ok {
		s.What = "ALTER " + w
		p.words("if", "exists")
		p.word("only")
		if err := p.relation(s); err != nil {
			return err
		}
		return p.ownerTo(s)
	}
	switch {
	case p.word("schema"):
		s.What = "ALTER SCHEMA"
		if err := p.schema(s); err != nil {
			return err
		}
		return p.ownerTo(s)
	case p.word("role"), p.word("user"):
		s.What = "ALTER ROLE"
		parts, err := p.name(1)
		if err != nil {
			return err
		}
		s.Object, s.Name = OwnerOfRole, parts[0]
		if p.words("in", "database") {
			if _, err := p.name(1); err != nil {
				return err
			}
		}
		if !p.word("set") && !p.word("reset") {
			return ownerRefusal("Argus runs ALTER ROLE as the role only to SET or RESET a setting; change a role's login, password and the like from Roles & access")
		}
		return nil
	case p.word("policy"), p.word("trigger"):
		s.What = "ALTER " + strings.ToUpper(p.toks[p.i-1].text)
		return p.onRelation(s)
	}
	return ownerRefusal(ownerForms + ".")
}

// ownerTo reads a hand-over: OWNER TO a role, and nothing more. OWNER TO
// beside other changes is refused, so a hand-over is always the whole
// statement.
func (p *ownerParser) ownerTo(s *OwnerStatement) error {
	start := p.i
	if p.words("owner", "to") {
		if p.i < len(p.toks) && !p.toks[p.i].quoted && (p.toks[p.i].text == "current_user" ||
			p.toks[p.i].text == "current_role" || p.toks[p.i].text == "session_user") {
			return ownerRefusal("name the role the object goes to; " + strings.ToUpper(p.toks[p.i].text) + " would be Argus's own")
		}
		parts, err := p.name(1)
		if err != nil {
			return err
		}
		if p.i != len(p.toks) {
			return ownerRefusal("hand the object over in a statement of its own: ALTER … OWNER TO a role, and nothing else")
		}
		s.NewOwner = parts[0]
		return nil
	}
	// OWNER TO as one of several changes follows a comma; RENAME owner TO
	// and the like are not a hand-over.
	for k := start + 1; k < len(p.toks); k++ {
		if p.toks[k-1].punct == ',' && p.toks[k].depth == 0 && !p.toks[k].quoted && p.toks[k].punct == 0 && p.toks[k].text == "owner" &&
			k+1 < len(p.toks) && !p.toks[k+1].quoted && p.toks[k+1].text == "to" {
			return ownerRefusal("hand the object over in a statement of its own: ALTER … OWNER TO a role, and nothing else")
		}
	}
	return nil
}

// onRelation reads "name ON [ONLY] relation", as policies, triggers, rules
// and constraints are named.
func (p *ownerParser) onRelation(s *OwnerStatement) error {
	p.words("if", "exists")
	if _, err := p.name(1); err != nil {
		return err
	}
	if !p.word("on") {
		return ownerRefusal("could not read which table the statement is on")
	}
	if p.word("domain") {
		return ownerRefusal("a domain's constraints are not something Argus runs as the owner")
	}
	p.word("only")
	return p.relation(s)
}

func (p *ownerParser) comment(s *OwnerStatement) error {
	if w, ok := p.relationWord(); ok {
		s.What = "COMMENT ON " + w
		return p.relation(s)
	}
	switch {
	case p.word("column"):
		s.What = "COMMENT ON COLUMN"
		parts, err := p.name(3)
		if err != nil {
			return err
		}
		if len(parts) < 2 {
			return ownerRefusal("name the column as table.column")
		}
		s.Object, s.Name = OwnerOfRelation, parts[len(parts)-2]
		if len(parts) == 3 {
			s.Schema = parts[0]
		}
		return nil
	case p.word("schema"):
		s.What = "COMMENT ON SCHEMA"
		return p.schema(s)
	case p.word("constraint"), p.word("policy"), p.word("trigger"), p.word("rule"):
		s.What = "COMMENT ON " + strings.ToUpper(p.toks[p.i-1].text)
		if err := p.onRelation(s); err != nil {
			return err
		}
		return nil
	}
	return ownerRefusal("Argus comments as the owner on a table, view, materialized view, sequence, index, foreign table, column, schema, or a constraint, policy, trigger or rule")
}

// grant reads GRANT|REVOKE privileges ON [TABLE|SEQUENCE|SCHEMA] one name
// TO|FROM ...
func (p *ownerParser) grant(s *OwnerStatement, to string) error {
	// The privileges, up to the ON at the top level; a column list is in
	// parentheses.
	for p.i < len(p.toks) && !(p.toks[p.i].depth == 0 && p.word("on")) {
		p.i++
	}
	if p.i >= len(p.toks) {
		return ownerRefusal("Argus grants as the owner on one table, sequence or schema; a role's membership is changed from Roles & access")
	}
	switch {
	case p.word("schema"):
		if err := p.schema(s); err != nil {
			return err
		}
	case p.i < len(p.toks) && !p.toks[p.i].quoted && grantElsewhere[p.toks[p.i].text]:
		return ownerRefusal("Argus grants as the owner on one table, sequence or schema; " + strings.ToUpper(p.toks[p.i].text) + " is not one of those")
	case p.word("all"):
		return ownerRefusal("ALL … IN SCHEMA can cover objects with different owners; grant on each table, or ask whoever runs this Postgres")
	default:
		if !p.word("table") {
			p.word("sequence")
		}
		if err := p.relation(s); err != nil {
			return err
		}
	}
	if !p.word(to) {
		return ownerRefusal("Argus grants as the owner on one object at a time; split the list into one statement each")
	}
	return nil
}

func (p *ownerParser) create(s *OwnerStatement) error {
	if p.word("temp") || p.word("temporary") || p.word("global") || p.word("local") {
		return ownerRefusal("a temporary table lasts only as long as the session that makes it; Argus makes tables that stay")
	}
	unlogged := p.word("unlogged")
	if p.word("table") {
		return p.createTable(s)
	}
	if unlogged {
		return ownerRefusal(ownerForms + ".")
	}
	p.words("or", "replace")
	p.word("unique")
	switch {
	case p.word("index"):
		s.What = "CREATE INDEX"
		p.word("concurrently")
		p.words("if", "not", "exists")
		// The name is optional: CREATE INDEX ON t (...).
		if !p.word("on") {
			if _, err := p.name(1); err != nil {
				return err
			}
			if !p.word("on") {
				return ownerRefusal("could not read which table the index is on")
			}
		}
		p.word("only")
		return p.relation(s)
	case p.word("policy"):
		s.What = "CREATE POLICY"
		return p.onRelation(s)
	case p.word("trigger"), p.words("constraint", "trigger"):
		s.What = "CREATE TRIGGER"
		if _, err := p.name(1); err != nil {
			return err
		}
		// BEFORE|AFTER|INSTEAD OF event [OR event …] [OF columns] ON table
		for p.i < len(p.toks) && !(p.toks[p.i].depth == 0 && p.word("on")) {
			p.i++
		}
		if p.i >= len(p.toks) {
			return ownerRefusal("could not read which table the trigger is on")
		}
		return p.relation(s)
	}
	return ownerRefusal(ownerForms + ".")
}

// createTable reads CREATE TABLE schema.name …: a new table is made as the
// owner of the schema it goes in, so it belongs to that role, as it would
// had the schema's owner made it. The schema has to be named: left to the
// search path, the table would land wherever the owner's path says.
func (p *ownerParser) createTable(s *OwnerStatement) error {
	s.What = "CREATE TABLE"
	p.words("if", "not", "exists")
	parts, err := p.name(2)
	if err != nil {
		return err
	}
	if len(parts) != 2 {
		return ownerRefusal("name the new table as schema.table; Argus makes it as the owner of that schema")
	}
	s.Object, s.Name = OwnerOfSchema, parts[0]
	return nil
}

func (p *ownerParser) drop(s *OwnerStatement) error {
	switch {
	case p.word("index"):
		s.What = "DROP INDEX"
		p.word("concurrently")
		p.words("if", "exists")
		if err := p.relation(s); err != nil {
			return err
		}
		if p.i < len(p.toks) && p.toks[p.i].punct == ',' {
			return ownerRefusal("Argus drops one index at a time as the owner")
		}
		return nil
	case p.word("policy"), p.word("trigger"):
		s.What = "DROP " + strings.ToUpper(p.toks[p.i-1].text)
		return p.onRelation(s)
	}
	return ownerRefusal("Argus drops an index, policy or trigger as the owner; a table, view or schema is dropped in a query tab, where Trash keeps a copy")
}

// validOwnerTarget checks a pg.as_owner run's target against what its
// statement names.
func validOwnerTarget(t MaintTarget, s OwnerStatement) error {
	if t.Object != s.Object {
		return errors.New("the run's target is not what its statement is on")
	}
	if t.Index != "" {
		return errors.New("a pg.as_owner run names no index")
	}
	switch s.Object {
	case OwnerOfRelation:
		if t.Table != s.Name || t.Role != "" || s.Schema != "" && t.Schema != s.Schema {
			return errors.New("the run's target is not what its statement is on")
		}
		if t.Schema == "" || len(t.Schema) > 63 || strings.ContainsRune(t.Schema, 0) {
			return errors.New("the run names no schema to look for " + s.Name + " in")
		}
	case OwnerOfSchema:
		if t.Schema != s.Name || t.Table != "" || t.Role != "" {
			return errors.New("the run's target is not what its statement is on")
		}
	case OwnerOfRole:
		if t.Role != s.Name || t.Schema != "" || t.Table != "" {
			return errors.New("the run's target is not what its statement is on")
		}
	}
	return nil
}

// pgOwnerText is a pg.as_owner run's statement, once it is known to be one
// Argus runs and its target to be what it names.
func pgOwnerText(t MaintTarget, opts map[string]string) (string, error) {
	for k := range opts {
		if k != MaintOwnerSQL {
			return "", fmt.Errorf("%s takes only %q", MaintPGAsOwner, MaintOwnerSQL)
		}
	}
	s, err := ParseOwnerStatement(opts[MaintOwnerSQL])
	if err != nil {
		return "", err
	}
	if err := validOwnerTarget(t, s); err != nil {
		return "", err
	}
	if s.HandOver() {
		return handOverText(t, s), nil
	}
	return OwnerSQL(opts[MaintOwnerSQL]), nil
}
