package control

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Removing an application, as opposed to a package: what else in Argus stops
working when it goes, and cleaning that up afterwards.

A removal preview (software_routes.go) names the packages that go. Here the
control plane reads what What runs here last found on the server (each
application with its package and the ports it listens on) and the database
entries Argus keeps for that server, and lists the entries that would be
left pointing at nothing:

  - an entry of the application's engine on a port it listens on (or on
    any port, when it was not listening when last seen);
  - for PgBouncer, an entry whose sessions go through it.

The person sees them before saying yes and may pick some or all to be
removed from Argus when the removal finishes. They are removed only after the
run ends done: a removal that fails or is cancelled leaves them as they are.
Removing an entry keeps its sessions and recordings (096) but drops its
backup list, plans and saved queries with it, so the console says how many
backups an entry has and leaves entries with backups unticked.

Deleting the data (the agent's DataDirs) is the one part of a removal that
cannot be undone, so on a server tagged production it always waits for
another admin's approval, whatever the update rule says. Self-approval and
direct-action policy still apply through runWaits, as for every run.
*/

// RetiredEntry is a database entry a removal takes out of Argus when it
// finishes.
type RetiredEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RemovalDependent is a database entry in Argus that uses what a removal
// takes away.
type RemovalDependent struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Engine string `json:"engine"`
	Port   int    `json:"port"`
	// Why is what it uses, in words: "PostgreSQL on port 5432".
	Why string `json:"why"`
	// Backups is how many backups Argus lists for it; they go from Argus's
	// list with the entry.
	Backups int `json:"backups"`
}

// appEngines is the database engine of each application kind Argus can
// keep entries for (web: APP_ENGINES in ApplicationsOnServer.tsx).
var appEngines = map[string]string{
	"postgres": "postgres", "mysql": "mysql", "mariadb": "mysql", "mssql": "mssql", "clickhouse": "clickhouse",
	"mongodb": "mongodb", "redis": "redis", "valkey": "redis", "rabbitmq": "rabbitmq", "kafka": "kafka", "nats": "nats",
}

// removedNames is the packages a preview removes, without architecture.
func removedNames(changes []tunnel.SoftwareChange) map[string]bool {
	out := map[string]bool{}
	for _, c := range changes {
		if c.Kind == tunnel.ChangeRemove {
			base, _, _ := strings.Cut(c.Name, ":")
			out[base] = true
		}
	}
	return out
}

// dependentsOf is the entries that use the applications going with the
// removed packages. Pure, for tests.
func dependentsOf(removed map[string]bool, apps []ServerApp, dbs []Database) []RemovalDependent {
	var out []RemovalDependent
	seen := map[string]bool{}
	add := func(d Database, why string) {
		if seen[d.ID] {
			return
		}
		seen[d.ID] = true
		name := d.Label
		if name == "" {
			name = d.Name
		}
		out = append(out, RemovalDependent{ID: d.ID, Name: name, Engine: d.Engine, Port: d.Port, Why: why})
	}
	for _, app := range apps {
		if app.Container != "" || app.Package == "" || !removed[app.Package] {
			continue
		}
		ports := make([]int, 0, len(app.Listen))
		for _, l := range app.Listen {
			ports = append(ports, l.Port)
		}
		on := func(port int) bool { return len(ports) == 0 || slices.Contains(ports, port) }
		portText := func(port int) string {
			if port == 0 {
				return ""
			}
			return " on port " + strconv.Itoa(port)
		}
		if engine := appEngines[app.Kind]; engine != "" {
			for _, d := range dbs {
				if d.Engine == engine && on(d.Port) {
					add(d, app.Name+portText(d.Port))
				}
			}
		}
		if app.Kind == "pgbouncer" {
			for _, d := range dbs {
				if d.PoolerPort > 0 && on(d.PoolerPort) {
					add(d, "sessions go through "+app.Name+portText(d.PoolerPort))
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b RemovalDependent) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// removalDependents reads what the server runs and the entries Argus keeps
// for it, for a removal's preview. Best-effort: a server that has not said
// what runs on it has nothing listed.
func (a *API) removalDependents(ctx context.Context, assetID string, changes []tunnel.SoftwareChange) []RemovalDependent {
	removed := removedNames(changes)
	if len(removed) == 0 {
		return []RemovalDependent{}
	}
	apps, err := a.store.ApplicationsFor(ctx, assetID)
	if err != nil {
		return []RemovalDependent{}
	}
	dbs, err := a.store.Databases(ctx, assetID)
	if err != nil {
		return []RemovalDependent{}
	}
	out := dependentsOf(removed, apps.Applications, dbs)
	for i := range out {
		_ = a.store.db(ctx).QueryRow(ctx, `SELECT count(*) FROM database_backups WHERE database_id = $1::uuid`,
			out[i].ID).Scan(&out[i].Backups)
	}
	if out == nil {
		out = []RemovalDependent{}
	}
	return out
}

// retirePicked is the entries a person picked to remove that the preview
// listed: anything else is refused, so a run cannot be used to remove
// entries that do not depend on what it removes.
func retirePicked(picked []string, deps []RemovalDependent) ([]RetiredEntry, error) {
	out := []RetiredEntry{}
	for _, id := range picked {
		i := slices.IndexFunc(deps, func(d RemovalDependent) bool { return d.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("entry %s does not use what this removes", id)
		}
		if slices.ContainsFunc(out, func(e RetiredEntry) bool { return e.ID == id }) {
			continue
		}
		out = append(out, RetiredEntry{ID: id, Name: deps[i].Name})
	}
	return out, nil
}

// retireAfterRemoval removes the entries a removal was asked to remove, once
// it has ended done; any other end leaves them.
func (a *API) retireAfterRemoval(ctx context.Context, r PackageRun) {
	if r.Mode != PackagesRemove || r.State != RunDone || len(r.RetireDatabases) == 0 {
		return
	}
	for _, e := range r.RetireDatabases {
		db, err := a.store.Database(ctx, e.ID)
		if err != nil {
			continue // removed by hand since
		}
		if !strings.EqualFold(db.Hostname, r.AssetHostname) {
			continue
		}
		if err := a.store.DeleteDatabase(ctx, db.ID); err != nil {
			a.auditDB(ctx, "db.remove.failed", "warning", r.RequestedBy, db.Hostname,
				fmt.Sprintf("Could not remove database %s from %s after its software was removed (run %s): %v",
					e.Name, db.Hostname, r.ID, err))
			continue
		}
		a.auditDB(ctx, "db.removed", "warning", r.RequestedBy, db.Hostname,
			fmt.Sprintf("Removed database %s from %s: the software it ran on was removed (run %s), as asked. "+
				"Its sessions and recordings are kept.", e.Name, db.Hostname, r.ID))
	}
}
