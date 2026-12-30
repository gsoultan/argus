package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Selective backups (tunnel/backup_selection.go), on the server.

pg-admin's backup-objects lists what a database holds for the picker, and
backup-plan turns a selection into what pg_dump is told: the schemas to
dump, the relations of a partly picked schema to leave out, and the foreign
keys that would point at a table not in the backup. After the archive is
read back, keepList works out from its table of contents what a restore
applies.
*/

// selectionPlan is what backup-plan found.
type selectionPlan struct {
	// Schemas are dumped (--schema); Exclude are left out of them
	// (--exclude-table): every relation of a schema not picked whole that
	// is not picked, not a partition or child of a picked table, and not a
	// sequence one of them owns.
	Schemas []string              `json:"schemas"`
	Exclude []tunnel.BackupObject `json:"exclude,omitempty"`
	// DropFKs are foreign keys of picked tables to tables not in the
	// backup, as the archive names them: Name is "table constraint".
	DropFKs []tunnel.BackupObject `json:"dropFks,omitempty"`
	// All is a selection that only leaves things out: every schema is
	// dumped, and Schemas is only what the archive's names are read
	// against. ExcludeData are the tables (and partitions) dumped without
	// their rows; AlsoOut the views left out because a table they read
	// was; Gone what was asked to be left out but no longer exists.
	All         bool                  `json:"all,omitempty"`
	ExcludeData []tunnel.BackupObject `json:"excludeData,omitempty"`
	AlsoOut     []tunnel.BackupObject `json:"alsoOut,omitempty"`
	Gone        []tunnel.BackupObject `json:"gone,omitempty"`
}

// dumpSchemas is what pg_dump is told with --schema: nothing when it dumps
// every schema.
func (p selectionPlan) dumpSchemas() []string {
	if p.All {
		return nil
	}
	return p.Schemas
}

// pgSearchPathEmpty makes format_type and regclass qualify every name not
// in pg_catalog, as pg_dump writes them.
const pgSearchPathEmpty = "SELECT pg_catalog.set_config('search_path', '', false)"

// pgUserSchemas leaves out the catalogs and the toast and temp schemas.
const pgUserSchemas = `n.nspname NOT IN ('pg_catalog', 'information_schema')
	  AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp\_%'`

// pgNotExtension leaves out what an extension owns, which pg_dump does too.
const pgNotExtension = `NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d
	  WHERE d.objid = %s AND d.classid = %s::pg_catalog.regclass AND d.deptype = 'e')`

// pgFunctionSignature is a function's name as pg_dump's table of contents
// writes it: the quoted name and its argument types.
const pgFunctionSignature = `pg_catalog.quote_ident(p.proname) || '(' || coalesce((SELECT pg_catalog.string_agg(pg_catalog.format_type(t, NULL), ', ' ORDER BY i)
	  FROM pg_catalog.unnest(p.proargtypes) WITH ORDINALITY AS a(t, i)), '') || ')'`

// pgBackupObjects lists the database's schemas, tables and functions.
func pgBackupObjects(ctx context.Context, conn *caduceus.Conn) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	if err := execAll(ctx, conn, pgSearchPathEmpty, "SET statement_timeout = '30s'"); err != nil {
		return PGAdminResult{Error: err.Error(), Version: version}
	}
	objs := tunnel.DatabaseObjects{Schemas: []string{}, Tables: []tunnel.BackupObject{}, Functions: []tunnel.BackupObject{}}
	limit := []byte(strconv.Itoa(tunnel.MaxListedObjects + 1))
	res := pgRead(ctx, conn, `SELECT n.nspname FROM pg_catalog.pg_namespace n WHERE `+pgUserSchemas+` AND `+
		fmt.Sprintf(pgNotExtension, "n.oid", "'pg_catalog.pg_namespace'")+` ORDER BY 1 LIMIT $1`, [][]byte{limit})
	if res.Err != nil {
		return PGAdminResult{Error: res.Err.Error(), Version: version}
	}
	for _, r := range res.Rows {
		objs.Schemas = append(objs.Schemas, string(r[0]))
	}
	// Tables, views and the like, but not the partitions of a partitioned
	// table: picking the table takes them.
	res = pgRead(ctx, conn, `SELECT n.nspname, c.relname FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND NOT c.relispartition AND `+pgUserSchemas+` AND `+
		fmt.Sprintf(pgNotExtension, "c.oid", "'pg_catalog.pg_class'")+` ORDER BY 1, 2 LIMIT $1`, [][]byte{limit})
	if res.Err != nil {
		return PGAdminResult{Error: res.Err.Error(), Version: version}
	}
	for _, r := range res.Rows {
		objs.Tables = append(objs.Tables, tunnel.BackupObject{Schema: string(r[0]), Name: string(r[1])})
	}
	res = pgRead(ctx, conn, `SELECT n.nspname, `+pgFunctionSignature+` FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prokind IN ('f', 'p', 'w') AND `+pgUserSchemas+` AND `+
		fmt.Sprintf(pgNotExtension, "p.oid", "'pg_catalog.pg_proc'")+` ORDER BY 1, 2 LIMIT $1`, [][]byte{limit})
	if res.Err != nil {
		return PGAdminResult{Error: res.Err.Error(), Version: version}
	}
	for _, r := range res.Rows {
		objs.Functions = append(objs.Functions, tunnel.BackupObject{Schema: string(r[0]), Name: string(r[1])})
	}
	for _, l := range []*[]tunnel.BackupObject{&objs.Tables, &objs.Functions} {
		if len(*l) > tunnel.MaxListedObjects {
			*l = (*l)[:tunnel.MaxListedObjects]
			objs.Truncated = true
		}
	}
	if len(objs.Schemas) > tunnel.MaxListedObjects {
		objs.Schemas = objs.Schemas[:tunnel.MaxListedObjects]
		objs.Truncated = true
	}
	return PGAdminResult{OK: true, Version: version, Objects: &objs}
}

// pgTableTree is a table's relations as oids: itself, its partitions and
// inheritance children, and the sequences any of them own.
const pgTableTree = `WITH RECURSIVE tree(oid) AS (
		SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
		UNION SELECT i.inhrelid FROM pg_catalog.pg_inherits i JOIN tree ON i.inhparent = tree.oid)
	SELECT c.oid::text FROM tree JOIN pg_catalog.pg_class c ON c.oid = tree.oid
	UNION SELECT d.objid::text FROM pg_catalog.pg_depend d JOIN tree ON d.refobjid = tree.oid
	 JOIN pg_catalog.pg_class s ON s.oid = d.objid AND s.relkind = 'S'
	 WHERE d.classid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass
	   AND d.deptype IN ('a', 'i')`

// pgBackupPlan works out what pg_dump is told for a selection. Everything
// it names must exist: a backup that quietly held less than was asked for
// would be found out at the restore.
func pgBackupPlan(ctx context.Context, conn *caduceus.Conn, sel *tunnel.BackupSelection) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	fail := func(err error) PGAdminResult { return PGAdminResult{Error: err.Error(), Version: version} }
	if sel.Empty() {
		return fail(errors.New("nothing is picked"))
	}
	if err := sel.Validate(); err != nil {
		return fail(err)
	}
	if err := execAll(ctx, conn, pgSearchPathEmpty, "SET statement_timeout = '60s'"); err != nil {
		return fail(err)
	}
	if sel.Except() {
		plan, err := pgExceptPlan(ctx, conn, sel)
		if err != nil {
			return fail(err)
		}
		return PGAdminResult{OK: true, Version: version, Plan: plan}
	}
	var missing []string
	for _, s := range sel.Schemas {
		res := pgRead(ctx, conn, `SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1`, [][]byte{[]byte(s)})
		if res.Err != nil {
			return fail(res.Err)
		}
		if len(res.Rows) == 0 {
			missing = append(missing, "schema "+s)
		}
	}
	// The relations a picked table brings: itself, its partitions and
	// inheritance children, and the sequences any of them own.
	picked := map[string]bool{}
	for _, t := range sel.Tables {
		res := pgRead(ctx, conn, pgTableTree, [][]byte{[]byte(t.Schema), []byte(t.Name)})
		if res.Err != nil {
			return fail(res.Err)
		}
		if len(res.Rows) == 0 {
			missing = append(missing, "table "+t.String())
		}
		for _, r := range res.Rows {
			picked[string(r[0])] = true
		}
	}
	for _, f := range sel.Functions {
		res := pgRead(ctx, conn, `SELECT 1 FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND `+pgFunctionSignature+` = $2`, [][]byte{[]byte(f.Schema), []byte(f.Name)})
		if res.Err != nil {
			return fail(res.Err)
		}
		if len(res.Rows) == 0 {
			missing = append(missing, "function "+f.String())
		}
	}
	if len(missing) > 0 {
		return fail(fmt.Errorf("not in the database: %s", strings.Join(missing, ", ")))
	}
	oids := slices.Sorted(func(yield func(string) bool) {
		for o := range picked {
			if !yield(o) {
				return
			}
		}
	})
	pickedArr := []byte("{" + strings.Join(oids, ",") + "}")
	// What goes in: the whole schemas, and the schemas of every picked
	// relation and function.
	res := pgRead(ctx, conn, `SELECT DISTINCT n.nspname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = ANY($1::pg_catalog.oid[])`, [][]byte{pickedArr})
	if res.Err != nil {
		return fail(res.Err)
	}
	schemas := slices.Clone(sel.Schemas)
	for _, r := range res.Rows {
		schemas = append(schemas, string(r[0]))
	}
	for _, f := range sel.Functions {
		schemas = append(schemas, f.Schema)
	}
	slices.Sort(schemas)
	schemas = slices.Compact(schemas)
	plan := selectionPlan{Schemas: schemas}
	var partial []string
	for _, s := range schemas {
		if !sel.Whole(s) {
			partial = append(partial, s)
		}
	}
	if len(partial) > 0 {
		partArr := []byte(pgTextArray(partial))
		res = pgRead(ctx, conn, `SELECT n.nspname, c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = ANY($1::text[]) AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
			  AND NOT c.oid = ANY($2::pg_catalog.oid[]) ORDER BY 1, 2`, [][]byte{partArr, pickedArr})
		if res.Err != nil {
			return fail(res.Err)
		}
		for _, r := range res.Rows {
			plan.Exclude = append(plan.Exclude, tunnel.BackupObject{Schema: string(r[0]), Name: string(r[1])})
		}
	}
	// A foreign key to a table that is not in the backup would fail at the
	// restore; it is left out, and the backup says so.
	res = pgRead(ctx, conn, `SELECT n.nspname, c.relname, k.conname FROM pg_catalog.pg_constraint k
		JOIN pg_catalog.pg_class c ON c.oid = k.conrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_class r ON r.oid = k.confrelid JOIN pg_catalog.pg_namespace rn ON rn.oid = r.relnamespace
		WHERE k.contype = 'f' AND k.conparentid = 0
		  AND (c.oid = ANY($1::pg_catalog.oid[]) OR n.nspname = ANY($2::text[]))
		  AND NOT r.oid = ANY($1::pg_catalog.oid[]) AND NOT rn.nspname = ANY($2::text[])
		ORDER BY 1, 2, 3`, [][]byte{pickedArr, []byte(pgTextArray(sel.Schemas))})
	if res.Err != nil {
		return fail(res.Err)
	}
	for _, r := range res.Rows {
		plan.DropFKs = append(plan.DropFKs, tunnel.BackupObject{Schema: string(r[0]), Name: string(r[1]) + " " + string(r[2])})
	}
	return PGAdminResult{OK: true, Version: version, Plan: &plan}
}

// pgExceptPlan is the plan for a selection that keeps everything but some
// tables. A table left out takes its partitions and children, the
// sequences it owns that no table kept uses, and every view built on any
// of them, which could not be restored without it. A table kept without
// rows takes its partitions' rows too. Foreign keys of what is kept to
// what is left out, or to rows that are not in the backup, are dropped.
// A table that is no longer there is already not in the backup: it is
// named, not refused, so a schedule does not fail on a table dropped
// after it was saved.
func pgExceptPlan(ctx context.Context, conn *caduceus.Conn, sel *tunnel.BackupSelection) (*selectionPlan, error) {
	plan := &selectionPlan{All: true}
	tree := func(objs []tunnel.BackupObject) ([]string, error) {
		var oids []string
		for _, t := range objs {
			res := pgRead(ctx, conn, pgTableTree, [][]byte{[]byte(t.Schema), []byte(t.Name)})
			if res.Err != nil {
				return nil, res.Err
			}
			if len(res.Rows) == 0 {
				plan.Gone = append(plan.Gone, t)
			}
			for _, r := range res.Rows {
				oids = append(oids, string(r[0]))
			}
		}
		slices.Sort(oids)
		return slices.Compact(oids), nil
	}
	asked, err := tree(sel.ExcludeTables)
	if err != nil {
		return nil, err
	}
	dataOids, err := tree(sel.ExcludeData)
	if err != nil {
		return nil, err
	}
	oidArr := func(oids []string) []byte { return []byte("{" + strings.Join(oids, ",") + "}") }
	// Every view built on what is left out, and on those views, in turn.
	res := pgRead(ctx, conn, `WITH RECURSIVE gone(oid) AS (
			SELECT o FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS o
			UNION SELECT r.ev_class FROM pg_catalog.pg_rewrite r
			 JOIN pg_catalog.pg_depend d ON d.classid = 'pg_catalog.pg_rewrite'::pg_catalog.regclass AND d.objid = r.oid
			 JOIN gone ON d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid = gone.oid
			 WHERE r.ev_class <> gone.oid)
		SELECT gone.oid::text FROM gone`, [][]byte{oidArr(asked)})
	if res.Err != nil {
		return nil, res.Err
	}
	out := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		out = append(out, string(r[0]))
	}
	// A sequence a kept table's default still draws on stays.
	res = pgRead(ctx, conn, `SELECT DISTINCT d.refobjid::text FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_attrdef ad ON d.classid = 'pg_catalog.pg_attrdef'::pg_catalog.regclass AND d.objid = ad.oid
		WHERE d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid = ANY($1::pg_catalog.oid[])
		  AND NOT ad.adrelid = ANY($1::pg_catalog.oid[])`, [][]byte{oidArr(out)})
	if res.Err != nil {
		return nil, res.Err
	}
	for _, r := range res.Rows {
		out = slices.DeleteFunc(out, func(o string) bool { return o == string(r[0]) })
	}
	slices.Sort(out)
	res = pgRead(ctx, conn, `SELECT c.oid::text, n.nspname, c.relname, c.relkind::text FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = ANY($1::pg_catalog.oid[]) OR c.oid = ANY($2::pg_catalog.oid[]) ORDER BY 2, 3`, [][]byte{oidArr(out), oidArr(dataOids)})
	if res.Err != nil {
		return nil, res.Err
	}
	for _, r := range res.Rows {
		oid, o, kind := string(r[0]), tunnel.BackupObject{Schema: string(r[1]), Name: string(r[2])}, string(r[3])
		_, isOut := slices.BinarySearch(out, oid)
		switch {
		case isOut:
			plan.Exclude = append(plan.Exclude, o)
			if _, isAsked := slices.BinarySearch(asked, oid); !isAsked && (kind == "v" || kind == "m") {
				plan.AlsoOut = append(plan.AlsoOut, o)
			}
		case kind == "r" || kind == "p" || kind == "m" || kind == "f":
			plan.ExcludeData = append(plan.ExcludeData, o)
		}
	}
	res = pgRead(ctx, conn, `SELECT n.nspname, c.relname, k.conname FROM pg_catalog.pg_constraint k
		JOIN pg_catalog.pg_class c ON c.oid = k.conrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE k.contype = 'f' AND k.conparentid = 0 AND NOT k.conrelid = ANY($1::pg_catalog.oid[])
		  AND (k.confrelid = ANY($1::pg_catalog.oid[])
		    OR (k.confrelid = ANY($2::pg_catalog.oid[]) AND NOT k.conrelid = ANY($2::pg_catalog.oid[])))
		ORDER BY 1, 2, 3`, [][]byte{oidArr(out), oidArr(dataOids)})
	if res.Err != nil {
		return nil, res.Err
	}
	for _, r := range res.Rows {
		plan.DropFKs = append(plan.DropFKs, tunnel.BackupObject{Schema: string(r[0]), Name: string(r[1]) + " " + string(r[2])})
	}
	// The archive's names are read against every schema.
	res = pgRead(ctx, conn, `SELECT nspname FROM pg_catalog.pg_namespace
		WHERE nspname NOT IN ('pg_catalog', 'information_schema') ORDER BY 1`, nil)
	if res.Err != nil {
		return nil, res.Err
	}
	for _, r := range res.Rows {
		plan.Schemas = append(plan.Schemas, string(r[0]))
	}
	return plan, nil
}

// dumpPattern is a name pg_dump matches literally: double-quoted, a quote
// inside doubled. Without the quotes it would fold case and read * ? and
// . as patterns.
func dumpPattern(names ...string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = `"` + strings.ReplaceAll(n, `"`, `""`) + `"`
	}
	return strings.Join(q, ".")
}

// selectionArgs is what pg_dump is told for a plan.
func selectionArgs(schemas []string, exclude, excludeData []tunnel.BackupObject) []string {
	var args []string
	for _, s := range schemas {
		args = append(args, "--schema="+dumpPattern(s))
	}
	for _, o := range exclude {
		args = append(args, "--exclude-table="+dumpPattern(o.Schema, o.Name))
	}
	for _, o := range excludeData {
		args = append(args, "--exclude-table-data="+dumpPattern(o.Schema, o.Name))
	}
	return args
}

// tocEntry is one line of pg_restore --list --verbose.
type tocEntry struct {
	id   int
	desc string // what follows the ids: "FUNCTION app add(integer, integer) owner"
	deps []int
}

var tocLine = regexp.MustCompile(`^(\d+); \d+ \d+ (.*)$`)

// parseTOC reads pg_restore --list --verbose: each entry, and the
// "depends on" line verbose puts under it.
func parseTOC(toc []byte) []tocEntry {
	var out []tocEntry
	sc := bufio.NewScanner(bytes.NewReader(toc))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if m := tocLine.FindStringSubmatch(line); m != nil {
			id, _ := strconv.Atoi(m[1])
			out = append(out, tocEntry{id: id, desc: m[2]})
			continue
		}
		if rest, ok := strings.CutPrefix(line, ";\tdepends on:"); ok && len(out) > 0 {
			for f := range strings.FieldsSeq(rest) {
				if n, err := strconv.Atoi(f); err == nil {
					out[len(out)-1].deps = append(out[len(out)-1].deps, n)
				}
			}
		}
	}
	return out
}

// splitSchema takes the schema off the front of rest. pg_restore prints
// names as they are, so a schema with a space in it is found by trying the
// schemas the backup holds, longest first.
func splitSchema(rest string, schemas []string) (schema, after string, ok bool) {
	best := -1
	for i, s := range schemas {
		if strings.HasPrefix(rest, s+" ") && (best < 0 || len(s) > len(schemas[best])) {
			best = i
		}
	}
	if best < 0 {
		return "", "", false
	}
	return schemas[best], rest[len(schemas[best])+1:], true
}

// function says whether e is a function or procedure, and its schema and
// signature (spaces taken out, to compare).
func (e tocEntry) function(schemas []string) (schema, sig string, ok bool) {
	rest, found := "", false
	for _, p := range []string{"FUNCTION ", "PROCEDURE "} {
		if rest, found = strings.CutPrefix(e.desc, p); found {
			break
		}
	}
	if !found {
		return "", "", false
	}
	schema, tag, ok := splitSchema(rest, schemas)
	if !ok {
		return "", "", false
	}
	if i := strings.LastIndex(tag, ")"); i >= 0 {
		tag = tag[:i+1]
	}
	return schema, squeeze(tag), true
}

// fk says whether e is a foreign key, and its schema and "table name".
func (e tocEntry) fk(schemas []string) (schema, name string, ok bool) {
	rest, found := strings.CutPrefix(e.desc, "FK CONSTRAINT ")
	if !found {
		return "", "", false
	}
	schema, rest, ok = splitSchema(rest, schemas)
	if !ok {
		return "", "", false
	}
	f := strings.Fields(rest)
	if len(f) < 2 {
		return "", "", false
	}
	return schema, f[0] + " " + f[1], true
}

// decoration is an entry about another one: a comment, a grant, a label.
func (e tocEntry) decoration() bool {
	for _, p := range []string{"ACL ", "COMMENT ", "SECURITY LABEL "} {
		if strings.HasPrefix(e.desc, p) {
			return true
		}
	}
	return false
}

func squeeze(s string) string { return strings.Join(strings.Fields(s), "") }

// keepList is the entries of the archive a restore applies, in the
// archive's order, or nil for all of them. Left out: a function of a schema
// not picked whole that was neither picked nor needed by anything kept (a
// trigger, a default, a view), what only describes something left out, and
// the foreign keys the plan dropped.
func keepList(toc []byte, sel *tunnel.BackupSelection, plan selectionPlan) ([]int, error) {
	entries := parseTOC(toc)
	if len(entries) == 0 {
		return nil, errors.New("the archive's table of contents is empty")
	}
	want := map[string]bool{}
	for _, f := range sel.Functions {
		want[f.Schema+" "+squeeze(f.Name)] = true
	}
	dropFK := map[string]bool{}
	for _, f := range plan.DropFKs {
		dropFK[f.Schema+" "+f.Name] = true
	}
	found := map[string]bool{}
	byID := map[int]tocEntry{}
	optional := map[int]bool{}
	for _, e := range entries {
		byID[e.id] = e
		if s, sig, ok := e.function(plan.Schemas); ok {
			key := s + " " + sig
			found[key] = found[key] || want[key]
			if !sel.Whole(s) && !want[key] {
				optional[e.id] = true
			}
		}
		if s, n, ok := e.fk(plan.Schemas); ok && dropFK[s+" "+n] {
			optional[e.id] = true
		}
	}
	for k := range want {
		if !found[k] {
			return nil, fmt.Errorf("the archive does not hold the function %s that was picked", k)
		}
	}
	// Everything else is kept, with whatever it needs.
	keep := map[int]bool{}
	var walk func(id int)
	walk = func(id int) {
		e, ok := byID[id]
		if !ok || keep[id] {
			return
		}
		keep[id] = true
		for _, d := range e.deps {
			walk(d)
		}
	}
	for _, e := range entries {
		if !optional[e.id] && !e.decoration() {
			walk(e.id)
		}
	}
	for _, e := range entries {
		if e.decoration() && !keep[e.id] && !optional[e.id] && allKept(e.deps, keep, byID) {
			keep[e.id] = true
		}
	}
	if len(keep) == len(entries) {
		return nil, nil
	}
	out := make([]int, 0, len(keep))
	for _, e := range entries {
		if keep[e.id] {
			out = append(out, e.id)
		}
	}
	return out, nil
}

func allKept(deps []int, keep map[int]bool, byID map[int]tocEntry) bool {
	for _, d := range deps {
		if _, inArchive := byID[d]; inArchive && !keep[d] {
			return false
		}
	}
	return true
}

// writeKeepList writes a --use-list file for pg_restore, readable only by
// the account the helper runs as, and returns its path.
func writeKeepList(keep []int) (string, error) {
	f, err := os.CreateTemp("", "argus-restore-*.list")
	if err != nil {
		return "", err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, id := range keep {
		fmt.Fprintf(w, "%d;\n", id)
	}
	if err := w.Flush(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
