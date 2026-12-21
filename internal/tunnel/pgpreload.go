package tunnel

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

/*
Extensions that only work once Postgres has loaded their library at start.

pg_stat_statements installs with CREATE EXTENSION like any other, and then
every read of it fails with "pg_stat_statements must be loaded via
shared_preload_libraries" until the library is in that setting and Postgres
has restarted. Installing it from Extensions used to stop at CREATE
EXTENSION, so it looked installed and the Performance panel still had
nothing. extension.setup does the whole of it: adds the library to
shared_preload_libraries (keeping what is there), restarts Postgres when the
person says so, and installs the extension in this database. Without the
restart the setting waits for the next one, and the list says so; an
extension that refuses to install before its library is loaded (timescaledb,
pg_cron) is installed by running the setup again after it.

shared_preload_libraries loads code into every backend, which is why
settings.set never touches it. This changes it only to add a library from
the list below, named for an extension the server itself has available, so
it never loads something Argus was not asked to install.
*/

// Extension setup kinds. AdminExtensionSetup adds an extension's library to
// shared_preload_libraries, installs it, and restarts Postgres when Restart
// is set.
const AdminExtensionSetup = "extension.setup"

// pgPreloadLibraries are the extensions that need their library preloaded,
// and that library. Each is the extension's own name.
var pgPreloadLibraries = []string{
	"citus",
	"pg_cron",
	"pg_qualstats",
	"pg_squeeze",
	"pg_stat_kcache",
	"pg_stat_monitor",
	"pg_stat_statements",
	"pg_wait_sampling",
	"pgaudit",
	"pglogical",
	"timescaledb",
}

// PGPreloadLibrary is the library ext needs in shared_preload_libraries, ""
// when it needs none.
func PGPreloadLibrary(ext string) string {
	if slices.Contains(pgPreloadLibraries, ext) {
		return ext
	}
	return ""
}

// PGPreloadSplit reads a shared_preload_libraries value into its entries,
// the way Postgres does: comma separated, an entry in double quotes may hold
// a comma, and "" inside one is a quote.
func PGPreloadSplit(v string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"' && quoted && i+1 < len(v) && v[i+1] == '"':
			cur.WriteByte('"')
			i++
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// PGPreloadHas says the entries load lib: by its name, or by a path to it
// ($libdir/pg_stat_statements, /usr/lib/.../pg_stat_statements.so).
func PGPreloadHas(entries []string, lib string) bool {
	for _, e := range entries {
		base := e[strings.LastIndexByte(e, '/')+1:]
		if strings.TrimSuffix(base, ".so") == lib {
			return true
		}
	}
	return false
}

// PGPreloadAdd is entries with lib added, every entry already there kept in
// its place. citus must load first, so it goes at the front; the rest go at
// the end.
func PGPreloadAdd(entries []string, lib string) []string {
	if PGPreloadHas(entries, lib) {
		return entries
	}
	if lib == "citus" {
		return append([]string{lib}, entries...)
	}
	return append(slices.Clone(entries), lib)
}

// PGPreloadSQL is the ALTER SYSTEM that sets the list: each entry its own
// literal, which is how a list setting takes several values (one literal
// holding "a,b" would name a single library called a,b).
func PGPreloadSQL(entries []string) string {
	if len(entries) == 0 {
		return "ALTER SYSTEM RESET shared_preload_libraries"
	}
	q := make([]string, len(entries))
	for i, e := range entries {
		q[i] = "'" + strings.ReplaceAll(e, "'", "''") + "'"
	}
	return "ALTER SYSTEM SET shared_preload_libraries = " + strings.Join(q, ", ")
}

// PGExtensionSetupText is what an extension setup is recorded and approved
// as. It names what is done, not the list it ends with, which is the
// server's and only known there: the same op gives the same text in the
// control plane and on the agent.
func PGExtensionSetupText(op *PGAdminOp) (string, error) {
	if op == nil || op.Kind != AdminExtensionSetup {
		return "", errors.New("not an extension setup")
	}
	lib := PGPreloadLibrary(op.Name)
	if lib == "" {
		return "", fmt.Errorf("%q does not need shared_preload_libraries; install it the usual way", op.Name)
	}
	n, err := QuoteIdent(op.Name)
	if err != nil {
		return "", err
	}
	create := "CREATE EXTENSION IF NOT EXISTS " + n
	if op.Schema != "" {
		sc, err := QuoteIdent(op.Schema)
		if err != nil {
			return "", err
		}
		create += " SCHEMA " + sc
	}
	if op.Version != "" {
		if !extVersion.MatchString(op.Version) {
			return "", fmt.Errorf("%q is not an extension version", op.Version)
		}
		create += " VERSION '" + op.Version + "'"
	}
	if op.Cascade {
		create += " CASCADE"
	}
	lines := []string{
		"ADD " + lib + " TO shared_preload_libraries (ALTER SYSTEM, keeping what is there)",
		"SELECT pg_reload_conf()",
	}
	if op.Restart {
		lines = append(lines, "RESTART POSTGRES")
	}
	return strings.Join(append(lines, create), ";\n"), nil
}

// extVersion is an extension version: 1.10, 2.0.0-beta1.
var extVersion = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,64}$`)
