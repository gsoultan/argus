package tunnel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

/*
Selective backups: a Postgres logical full of some of a database rather than
all of it.

A selection names whole schemas, tables (with their data, indexes,
constraints, triggers and the sequences they own) and functions. The agent
dumps every schema the selection touches with pg_dump --schema, leaves out
the relations of a partly picked schema that were not picked
(--exclude-table), and, after reading the archive back, works out the list
of entries a restore applies (Keep): functions of a partly picked schema
that were not picked, and nothing a picked object needs, are left out, and
so is a foreign key to a table not in the backup. A restore of a selective
backup goes into a new database only, with pg_restore --use-list.

A selection can instead keep everything but some tables: ExcludeTables are
left out with what only they need (their partitions, the sequences they
own, the views built on them), and ExcludeData keeps a table's definition
but none of its rows (pg_dump --exclude-table-data), for logs and caches.
A foreign key that would point at a table left out, or at rows not in the
backup, is left out and named. Picking and leaving out do not mix: a
selection is one or the other.
*/

// BackupJobObjects lists what a database holds, for the console's picker.
const BackupJobObjects = "objects"

// Limits on a selection and on the listing a picker reads.
const (
	MaxSelected      = 500
	MaxListedObjects = 5000
)

// BackupObject is one table or function. Name is a table's name, or a
// function's as pg_dump names it: name(argument types).
type BackupObject struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

// String is schema.name, for messages.
func (o BackupObject) String() string { return o.Schema + "." + o.Name }

// BackupSelection is what a selective backup holds.
type BackupSelection struct {
	Schemas   []string       `json:"schemas,omitempty"`
	Tables    []BackupObject `json:"tables,omitempty"`
	Functions []BackupObject `json:"functions,omitempty"`
	// ExcludeTables and ExcludeData make it everything but these: tables
	// left out, and tables kept without their rows.
	ExcludeTables []BackupObject `json:"excludeTables,omitempty"`
	ExcludeData   []BackupObject `json:"excludeData,omitempty"`
}

// Empty says it picks nothing and leaves nothing out, which is the whole
// database.
func (s *BackupSelection) Empty() bool {
	return s == nil || s.picks()+s.excludes() == 0
}

func (s *BackupSelection) picks() int { return len(s.Schemas) + len(s.Tables) + len(s.Functions) }

func (s *BackupSelection) excludes() int { return len(s.ExcludeTables) + len(s.ExcludeData) }

// Except says it is the whole database but what it leaves out.
func (s *BackupSelection) Except() bool { return s != nil && s.picks() == 0 && s.excludes() > 0 }

// Testable says a test restore can check a backup of it: the whole
// database, or the whole database but the tables it leaves out, which the
// test then leaves out of its comparisons too. A backup of only what was
// picked is not tested: nearly every live table would be missing from it.
func (s *BackupSelection) Testable() bool { return s.Empty() || s.Except() }

// Left says the table is left out of the backup, or kept without its rows.
func (s *BackupSelection) Left(name string) bool {
	if s == nil {
		return false
	}
	for _, o := range slices.Concat(s.ExcludeTables, s.ExcludeData) {
		if o.String() == name {
			return true
		}
	}
	return false
}

// Whole says the schema is picked whole; every schema is, in a selection
// that only leaves things out.
func (s *BackupSelection) Whole(schema string) bool {
	return s.Except() || slices.Contains(s.Schemas, schema)
}

// Touched is every schema the selection reaches, whole or in part, sorted.
func (s *BackupSelection) Touched() []string {
	out := slices.Clone(s.Schemas)
	for _, o := range s.Tables {
		out = append(out, o.Schema)
	}
	for _, o := range s.Functions {
		out = append(out, o.Schema)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Normal drops what a whole schema already covers, and repeats, and sorts
// what is left, so two selections that mean the same thing are the same.
func (s *BackupSelection) Normal() *BackupSelection {
	if s.Empty() {
		return nil
	}
	out := &BackupSelection{Schemas: slices.Clone(s.Schemas)}
	slices.Sort(out.Schemas)
	out.Schemas = slices.Compact(out.Schemas)
	part := func(in []BackupObject) []BackupObject {
		var o []BackupObject
		for _, x := range in {
			if !out.Whole(x.Schema) {
				o = append(o, x)
			}
		}
		slices.SortFunc(o, func(a, b BackupObject) int { return strings.Compare(a.String(), b.String()) })
		return slices.Compact(o)
	}
	out.Tables, out.Functions = part(s.Tables), part(s.Functions)
	sorted := func(in []BackupObject) []BackupObject {
		o := slices.Clone(in)
		slices.SortFunc(o, func(a, b BackupObject) int { return strings.Compare(a.String(), b.String()) })
		return slices.Compact(o)
	}
	out.ExcludeTables = sorted(s.ExcludeTables)
	// A table left out has no rows to leave out.
	for _, o := range sorted(s.ExcludeData) {
		if !slices.Contains(out.ExcludeTables, o) {
			out.ExcludeData = append(out.ExcludeData, o)
		}
	}
	return out
}

// Validate checks names are ones Postgres could have, and the size.
func (s *BackupSelection) Validate() error {
	if s.Empty() {
		return nil
	}
	if s.picks() > 0 && s.excludes() > 0 {
		return errors.New("pick what the backup holds or leave tables out of the whole database, not both")
	}
	if s.picks() > MaxSelected {
		return fmt.Errorf("pick at most %d schemas, tables and functions; a whole schema counts as one", MaxSelected)
	}
	if s.excludes() > MaxSelected {
		return fmt.Errorf("leave out at most %d tables", MaxSelected)
	}
	for _, o := range slices.Concat(s.ExcludeTables, s.ExcludeData) {
		if err := pgName("schema", o.Schema, 63); err != nil {
			return err
		}
		if err := pgName("table", o.Name, 63); err != nil {
			return err
		}
	}
	for _, n := range s.Schemas {
		if err := pgName("schema", n, 63); err != nil {
			return err
		}
	}
	for _, o := range s.Tables {
		if err := pgName("schema", o.Schema, 63); err != nil {
			return err
		}
		if err := pgName("table", o.Name, 63); err != nil {
			return err
		}
	}
	for _, o := range s.Functions {
		if err := pgName("schema", o.Schema, 63); err != nil {
			return err
		}
		// A signature is the name and its argument types.
		if err := pgName("function", o.Name, 1024); err != nil {
			return err
		}
		if !strings.HasSuffix(o.Name, ")") || !strings.Contains(o.Name, "(") {
			return fmt.Errorf("a function is named with its arguments, such as add(integer, integer): %q", o.Name)
		}
	}
	return nil
}

func pgName(what, n string, max int) error {
	if n == "" || len(n) > max || strings.ContainsAny(n, "\x00\n\r") {
		return fmt.Errorf("not a %s name: %q", what, n)
	}
	return nil
}

// Describe is a short account of it, for the audit and the console.
func (s *BackupSelection) Describe() string {
	if s.Empty() {
		return "the whole database"
	}
	var parts []string
	count := func(n int, one, many string) {
		switch {
		case n == 1:
			parts = append(parts, "1 "+one)
		case n > 1:
			parts = append(parts, fmt.Sprintf("%d %s", n, many))
		}
	}
	if s.Except() {
		if n := len(s.ExcludeTables); n > 0 {
			parts = append(parts, fmt.Sprintf("everything but %d table%s", n, plural(n)))
		} else {
			parts = append(parts, "everything")
		}
		if n := len(s.ExcludeData); n > 0 {
			parts = append(parts, fmt.Sprintf("%d table%s without rows", n, plural(n)))
		}
		return strings.Join(parts, ", ")
	}
	count(len(s.Schemas), "schema", "schemas")
	count(len(s.Tables), "table", "tables")
	count(len(s.Functions), "function", "functions")
	return strings.Join(parts, ", ")
}

// DatabaseObjects is what a database holds, for the picker.
type DatabaseObjects struct {
	Schemas   []string       `json:"schemas"`
	Tables    []BackupObject `json:"tables"`
	Functions []BackupObject `json:"functions"`
	// Truncated says there were more than MaxListedObjects tables or
	// functions; the largest schemas' are cut.
	Truncated bool `json:"truncated,omitempty"`
}

// validateSelection is the part of GrantBackup.Validate about selections: a
// Postgres logical full, and a restore of one into a new database only.
func (b *GrantBackup) validateSelection() error {
	pg := b.Engine == "" || b.Engine == EnginePostgres
	if !b.Selection.Empty() {
		if b.Job != BackupJobDump {
			return errors.New("only a dump takes a selection")
		}
		if !pg || b.Format == BackupFormatPhysical || (b.Kind != "" && b.Kind != BackupKindFull) {
			return errors.New("a selective backup is a Postgres logical full")
		}
		if err := b.Selection.Validate(); err != nil {
			return err
		}
	}
	if len(b.Keep) > 0 {
		// A selective backup restores into a new database, or into a test
		// copy, which is one too: never over a database that exists.
		newDB := b.Job == BackupJobRestore && b.Restore != nil && b.Restore.Mode == RestoreNew
		test := b.Job == BackupJobTest && b.Test != nil
		if !(newDB || test) || !pg || len(b.Parts) > 0 {
			return errors.New("a selective backup restores into a new database only")
		}
	}
	return nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
