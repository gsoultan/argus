package tunnel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

/*
Creating and dropping a Postgres index through Argus, as the table's owner.

Postgres lets only a table's owner (or a superuser) index it, and the DBA
level role owns only what it made or adopted from a superuser: an
application's tables, owned by the application's role, are out of its
reach. Making the DBA a member of every owner would let a DBA change any
table with nobody asked. Instead a DBA proposes the index here, it is
approved like any other maintenance where the database's changes wait,
and the agent runs it as the server's admin account. The person's own
login never needs owner rights, and every change has a proposer, an
approver and an audit record.

Both go CONCURRENTLY, so the table keeps taking reads and writes. A
concurrent build that fails or is cancelled leaves an invalid index under
the requested name; a concurrent drop that is stopped part way can leave
the index invalid. The agent drops either afterwards (only one that was
not invalid before the run), so neither is left costing every write.

The statement is built from structured options, never from text a person
typed: names are quoted, the access method comes from an allowlist, and
there is no WHERE clause or expression key, because those would run code
of the person's choosing as the admin account. A partial or expression
index is still made in a query tab, as the person's own role.
*/

// Kinds for an index change Argus runs as the table's owner.
const (
	// MaintPGCreateIndex builds a new index CONCURRENTLY, from
	// MaintIndexOptions.
	MaintPGCreateIndex = "pg.create_index"
	// MaintPGDropIndex drops an index CONCURRENTLY. The agent refuses one
	// that backs a constraint, or a partitioned table's.
	MaintPGDropIndex = "pg.drop_index"
)

// The options of a pg.create_index run.
const (
	// MaintIndexColumns is the key, in order: a JSON array of
	// {"name": ..., "desc": true}.
	MaintIndexColumns = "columns"
	// MaintIndexInclude are columns carried in the index but not part of
	// its key: a JSON array of names.
	MaintIndexInclude = "include"
	// MaintIndexMethod is the access method, from MaintIndexMethods;
	// empty is btree.
	MaintIndexMethod = "method"
	// MaintIndexUnique is "true" for a unique index.
	MaintIndexUnique = "unique"
)

// MaintIndexMethods are the access methods a pg.create_index run may use.
var MaintIndexMethods = []string{"btree", "hash", "gin", "gist", "brin", "spgist"}

// MaintIndexMaxColumns is Postgres's INDEX_MAX_KEYS: key and included
// columns together.
const MaintIndexMaxColumns = 32

// MaintIndexColumn is one key column of a new index.
type MaintIndexColumn struct {
	Name string `json:"name"`
	Desc bool   `json:"desc,omitempty"`
}

// MaintIndexSpec is a pg.create_index run's options, read.
type MaintIndexSpec struct {
	Columns []MaintIndexColumn
	Include []string
	Method  string
	Unique  bool
}

// MaintIndexOptions writes a spec as a run's options.
func MaintIndexOptions(s MaintIndexSpec) map[string]string {
	cols, _ := json.Marshal(s.Columns)
	out := map[string]string{MaintIndexColumns: string(cols)}
	if len(s.Include) > 0 {
		inc, _ := json.Marshal(s.Include)
		out[MaintIndexInclude] = string(inc)
	}
	if s.Method != "" {
		out[MaintIndexMethod] = s.Method
	}
	if s.Unique {
		out[MaintIndexUnique] = "true"
	}
	return out
}

// ParseMaintIndexOptions reads and checks a pg.create_index run's options.
func ParseMaintIndexOptions(opts map[string]string) (MaintIndexSpec, error) {
	var s MaintIndexSpec
	for k := range opts {
		switch k {
		case MaintIndexColumns, MaintIndexInclude, MaintIndexMethod, MaintIndexUnique:
		default:
			return s, fmt.Errorf("%s is not something Argus sets on a new index", k)
		}
	}
	if err := strictJSON(opts[MaintIndexColumns], &s.Columns); err != nil {
		return s, errors.New("the columns must be a list of names, each with desc where it sorts descending")
	}
	if v := opts[MaintIndexInclude]; v != "" {
		if err := strictJSON(v, &s.Include); err != nil {
			return s, errors.New("the included columns must be a list of names")
		}
	}
	s.Method = opts[MaintIndexMethod]
	if s.Method == "" {
		s.Method = "btree"
	}
	switch opts[MaintIndexUnique] {
	case "", "false":
	case "true":
		s.Unique = true
	default:
		return s, errors.New(`unique is "true" or nothing`)
	}
	return s, s.check()
}

func strictJSON(v string, into any) error {
	d := json.NewDecoder(bytes.NewReader([]byte(v)))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

func (s MaintIndexSpec) check() error {
	if len(s.Columns) == 0 {
		return errors.New("name at least one column for the index's key")
	}
	if len(s.Columns)+len(s.Include) > MaintIndexMaxColumns {
		return fmt.Errorf("an index has at most %d columns, key and included together", MaintIndexMaxColumns)
	}
	seen := map[string]bool{}
	for _, n := range append(columnNames(s.Columns), s.Include...) {
		if err := maintName(n); err != nil {
			return err
		}
		if seen[n] {
			return fmt.Errorf("%s is named twice", n)
		}
		seen[n] = true
	}
	known := false
	for _, m := range MaintIndexMethods {
		known = known || m == s.Method
	}
	if !known {
		return fmt.Errorf("%s is not an index method Argus builds (%s)", s.Method, strings.Join(MaintIndexMethods, ", "))
	}
	if s.Method != "btree" {
		if s.Unique {
			return errors.New("only a B-tree index can be unique")
		}
		for _, c := range s.Columns {
			if c.Desc {
				return errors.New("only a B-tree index keeps an order, so only it can sort a column descending")
			}
		}
	}
	if len(s.Include) > 0 && s.Method != "btree" && s.Method != "gist" && s.Method != "spgist" {
		return errors.New("only B-tree, GiST and SP-GiST indexes can carry included columns")
	}
	return nil
}

func columnNames(cs []MaintIndexColumn) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}

// maintName is a name Argus will put in an index statement: what Postgres
// accepts as an identifier, on one line.
func maintName(n string) error {
	if _, err := QuoteIdent(n); err != nil {
		return err
	}
	if strings.ContainsAny(n, "\r\n") {
		return errors.New("a name with a line break in it is not one Argus puts in a statement")
	}
	return nil
}

// pgIndexText is the statement of pg.create_index and pg.drop_index.
func pgIndexText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	for _, n := range []string{t.Schema, t.Table, t.Index} {
		if n == "" {
			continue
		}
		if err := maintName(n); err != nil {
			return "", err
		}
	}
	switch kind {
	case MaintPGCreateIndex:
		if t.Schema == "" || t.Table == "" || t.Index == "" {
			return "", errors.New("a new index needs its schema, its table and its own name")
		}
		s, err := ParseMaintIndexOptions(opts)
		if err != nil {
			return "", err
		}
		keys := make([]string, len(s.Columns))
		for i, c := range s.Columns {
			keys[i] = PGIndexIdent(c.Name)
			if c.Desc {
				keys[i] += " DESC"
			}
		}
		text := "CREATE "
		if s.Unique {
			text += "UNIQUE "
		}
		text += "INDEX CONCURRENTLY " + PGIndexIdent(t.Index) + " ON " + PGIndexIdent(t.Schema) + "." + PGIndexIdent(t.Table) +
			" USING " + s.Method + " (" + strings.Join(keys, ", ") + ")"
		if len(s.Include) > 0 {
			inc := make([]string, len(s.Include))
			for i, n := range s.Include {
				inc[i] = PGIndexIdent(n)
			}
			text += " INCLUDE (" + strings.Join(inc, ", ") + ")"
		}
		return text, nil
	case MaintPGDropIndex:
		if len(opts) > 0 {
			return "", errors.New("dropping an index takes no options")
		}
		if t.Schema == "" || t.Index == "" || t.Table != "" {
			return "", errors.New("name the index to drop, and its schema")
		}
		return "DROP INDEX CONCURRENTLY " + PGIndexIdent(t.Schema) + "." + PGIndexIdent(t.Index), nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

var rePlainPG = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// PGIndexIdent quotes a name for an index statement: bare when it is
// lower case and not a word Postgres reserves (so it reads as the
// catalog shows it), quoted otherwise. The console's preview
// (web/src/lib/indexes/owner.ts) quotes the same way.
func PGIndexIdent(n string) string {
	if rePlainPG.MatchString(n) && !pgKeywords[n] {
		return n
	}
	return `"` + strings.ReplaceAll(n, `"`, `""`) + `"`
}

// pgKeywords are Postgres's reserved words and the type and function
// names that cannot stand as a column name unquoted.
var pgKeywords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`all analyse analyze and any array as asc asymmetric authorization binary both case
		cast check collate collation column concurrently constraint create cross current_catalog current_date
		current_role current_schema current_time current_timestamp current_user default deferrable desc distinct
		do else end except false fetch for foreign freeze from full grant group having ilike in initially inner
		intersect into is isnull join lateral leading left like limit localtime localtimestamp natural not
		notnull null offset on only or order outer overlaps placing primary references returning right select
		session_user similar some symmetric system_user table tablesample then to trailing true union unique
		user using variadic verbose when where window with`) {
		m[w] = true
	}
	return m
}()
