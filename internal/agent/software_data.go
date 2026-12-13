package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The data a database or broker server leaves behind when it is removed.

Removing postgresql-16 takes the program and leaves /var/lib/postgresql/16
and /etc/postgresql/16, so a reinstall finds its databases again. That is the
default, and the console says where the data stays. A person can instead ask
for the data to go too: then the removal purges where the package manager can,
and once the packages are gone the agent deletes the folders below, the ones
the preview listed and the person said yes to (they are part of its hash).

The folders come from this table and nowhere else: no path from the console,
the package or the server's own configuration is ever deleted. A folder is
left alone while any package still installed is one the table points at it
(removing mariadb-server leaves /var/lib/mysql while mysql-server is there),
when it is not a plain directory (a symbolic link is someone's own layout),
and when it is not where the table says.
*/

// dataDirRule is a package pattern and the folders its server keeps data in;
// $1 in a folder is the pattern's first group (a major version).
type dataDirRule struct {
	re   *regexp.Regexp
	dirs []string
}

var dataDirRules = []dataDirRule{
	{regexp.MustCompile(`^postgresql-(\d+)$`), []string{"/var/lib/postgresql/$1", "/etc/postgresql/$1"}},
	{regexp.MustCompile(`^postgresql(\d+)-server$`), []string{"/var/lib/pgsql/$1"}},
	{regexp.MustCompile(`^postgresql-server$`), []string{"/var/lib/pgsql/data"}},
	{regexp.MustCompile(`^redis-server$|^redis$`), []string{"/var/lib/redis", "/etc/redis"}},
	{regexp.MustCompile(`^valkey-server$|^valkey$`), []string{"/var/lib/valkey", "/etc/valkey"}},
	{regexp.MustCompile(`^(mysql-server|mysql-server-core|mariadb-server|mariadb-server-core)(-[0-9.]+)?$`),
		[]string{"/var/lib/mysql"}},
	{regexp.MustCompile(`^mongodb-org-server$|^mongodb-server$`), []string{"/var/lib/mongodb", "/var/lib/mongo"}},
	{regexp.MustCompile(`^rabbitmq-server$`), []string{"/var/lib/rabbitmq"}},
	{regexp.MustCompile(`^clickhouse-server$`), []string{"/var/lib/clickhouse"}},
	{regexp.MustCompile(`^etcd(-server)?$`), []string{"/var/lib/etcd"}},
	{regexp.MustCompile(`^influxdb2?$`), []string{"/var/lib/influxdb"}},
	{regexp.MustCompile(`^elasticsearch$`), []string{"/var/lib/elasticsearch"}},
	{regexp.MustCompile(`^opensearch$`), []string{"/var/lib/opensearch"}},
}

// dataRoot is prepended to every folder; tests move it.
var dataRoot = ""

// dataSizeWait bounds measuring one folder.
const dataSizeWait = 20 * time.Second

// dataDirsOf is the folders the table names for one package.
func dataDirsOf(name string) []string {
	base, _, _ := strings.Cut(name, ":")
	var out []string
	for _, r := range dataDirRules {
		m := r.re.FindStringSubmatch(base)
		if m == nil {
			continue
		}
		for _, d := range r.dirs {
			if len(m) > 1 {
				d = strings.ReplaceAll(d, "$1", m[1])
			}
			out = append(out, d)
		}
	}
	return out
}

// dataDirCandidates is the folders of the packages removed that no package
// staying behind also points at, each with the package it belongs to.
func dataDirCandidates(removed, staying []string) []tunnel.DataDir {
	kept := map[string]bool{}
	for _, n := range staying {
		for _, d := range dataDirsOf(n) {
			kept[d] = true
		}
	}
	seen := map[string]bool{}
	var out []tunnel.DataDir
	for _, n := range removed {
		for _, d := range dataDirsOf(n) {
			if kept[d] || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, tunnel.DataDir{Path: d, Package: n, SizeKB: -1})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > tunnel.MaxDataDirs {
		out = out[:tunnel.MaxDataDirs]
	}
	return out
}

// plainDir says whether path is a directory itself, not a link to one.
func plainDir(path string) bool {
	st, err := os.Lstat(dataRoot + path)
	return err == nil && st.IsDir()
}

// dataDirs is the data folders a removal of these packages leaves behind (or
// deletes), as they are on this server now, with their sizes.
func dataDirs(ctx context.Context, run cmdRunner, m swManager, removed []string) []tunnel.DataDir {
	gone := map[string]bool{}
	for _, n := range removed {
		gone[n] = true
	}
	var staying []string
	if pkgs, err := m.installedList(ctx, run); err == nil {
		for _, p := range pkgs {
			if !gone[p.Name] && !gone[p.Name+":"+p.Arch] {
				staying = append(staying, p.Name)
			}
		}
	}
	var out []tunnel.DataDir
	for _, d := range dataDirCandidates(removed, staying) {
		if !plainDir(d.Path) {
			continue
		}
		d.SizeKB = dirSizeKB(ctx, run, dataRoot+d.Path)
		out = append(out, d)
	}
	return out
}

// dirSizeKB is du's answer for one folder, -1 when it gives none in time.
func dirSizeKB(ctx context.Context, run cmdRunner, path string) int64 {
	ctx, cancel := context.WithTimeout(ctx, dataSizeWait)
	defer cancel()
	b, code, err := output(ctx, run, nil, "du", "-s", "-k", "-x", "--", path)
	if err != nil || code != 0 {
		return -1
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return -1
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// deleteDataDirs deletes the folders a removal was approved to delete, each
// only when the table still names it for a package that is now gone and none
// still installed names it too. It returns what it deleted and what it kept,
// and why, for the run's message.
func deleteDataDirs(ctx context.Context, run cmdRunner, m swManager, approved []tunnel.DataDir, log io.Writer) (
	deleted []string, kept []string) {
	installed := map[string]bool{}
	var staying []string
	if pkgs, err := m.installedList(ctx, run); err == nil {
		for _, p := range pkgs {
			installed[p.Name] = true
			staying = append(staying, p.Name)
		}
	}
	keptBy := map[string]bool{}
	for _, n := range staying {
		for _, d := range dataDirsOf(n) {
			keptBy[d] = true
		}
	}
	for _, d := range approved {
		// Server paths, slash-separated whatever the agent was built for.
		path := pathpkg.Clean(d.Path)
		switch {
		case path != d.Path || !strings.HasPrefix(path, "/") || !hasString(dataDirsOf(d.Package), path):
			fmt.Fprintf(log, "argus: kept %s: it is not a data folder Argus knows for %s\n", d.Path, d.Package)
			kept = append(kept, d.Path)
		case installed[d.Package] || keptBy[path]:
			fmt.Fprintf(log, "argus: kept %s: a package still installed keeps its data there\n", path)
			kept = append(kept, path)
		case !plainDir(path):
			fmt.Fprintf(log, "argus: %s is no longer a plain folder; left alone\n", path)
		default:
			if err := os.RemoveAll(dataRoot + path); err != nil {
				fmt.Fprintf(log, "argus: could not delete %s: %v\n", path, err)
				kept = append(kept, path)
				continue
			}
			fmt.Fprintf(log, "argus: deleted %s, as approved\n", path)
			deleted = append(deleted, path)
		}
	}
	return deleted, kept
}
