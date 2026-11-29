package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// servicesOn is the set of services on for ctx's organization, from the
// cache when it is fresh.
//
// When the switches cannot be read every service counts as on: the gate is
// what an organization has bought, not who may do what (every route still
// checks its own permissions), and hiding a menu because the database
// hiccupped looks like lost data.
func (a *API) servicesOn(ctx context.Context) map[Service]bool {
	if a.store == nil {
		return allServicesOn()
	}
	t := TenantOf(ctx)
	if t == nil {
		return allServicesOn()
	}
	if t.Global {
		return map[Service]bool{}
	}
	now := time.Now()
	if on, ok := a.serviceSwitches.get(t.ID, now); ok {
		return on
	}
	on, err := a.store.enabledServices(ctx, t.ID)
	if err != nil {
		a.log.Warn("services unreadable; treating every service as on", "tenant", t.ID, "error", err)
		return allServicesOn()
	}
	a.serviceSwitches.put(t.ID, on, now)
	return on
}

func allServicesOn() map[Service]bool {
	on := make(map[Service]bool, len(AllServices))
	for _, s := range AllServices {
		on[s] = true
	}
	return on
}

// serviceForPath is the service a console route belongs to, by its path.
// "" is Assets, or a path that depends on what it names (databases, which
// holds brokers too: see serviceGate).
func serviceForPath(p string) Service {
	under := func(prefix string) bool { return p == prefix || strings.HasPrefix(p, prefix+"/") }
	switch {
	case under("/api/v1/cloud"):
		return ServiceCloud
	case under("/api/v1/secrets"):
		return ServiceSecrets
	case under("/api/v1/websites"):
		return ServiceWebsites
	case under("/api/v1/networks"):
		return ServiceNetworks
	case under("/api/v1/postgres"):
		return ServiceDatabases
	}
	return ""
}

// errServiceOff is what a route of a service that is off answers: the same
// 404 as a route that does not exist, with a reason the console can show.
const errServiceOff = "not available: this service is not switched on for your organization"

// serviceGate refuses the routes of a service that is off for the
// organization. Mounted on the console surface only: agents report what is
// on their servers whatever an organization has bought, and with the service
// off nothing in the console asks for it.
func (a *API) serviceGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if !strings.HasPrefix(p, "/api/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		if svc := serviceForPath(p); svc != "" {
			if !a.servicesOn(r.Context())[svc] {
				writeErr(w, http.StatusNotFound, errServiceOff)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if under(p, "/api/v1/databases") || under(p, "/api/v1/database-access") {
			if !a.databaseRouteOn(r, p) {
				writeErr(w, http.StatusNotFound, errServiceOff)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func under(p, prefix string) bool { return p == prefix || strings.HasPrefix(p, prefix+"/") }

// databaseRouteOn decides a route under /api/v1/databases, which serves
// databases and brokers alike. With both on (most installs) nothing is
// looked up. With neither, nothing is let through. With one, a route naming
// an entry is let through when its engine's service is on; the list and
// create routes filter and check by engine themselves.
func (a *API) databaseRouteOn(r *http.Request, p string) bool {
	on := a.servicesOn(r.Context())
	dbs, brokers := on[ServiceDatabases], on[ServiceBrokers]
	switch {
	case dbs && brokers:
		return true
	case !dbs && !brokers:
		return false
	}
	rest := strings.TrimPrefix(p, "/api/v1/databases/")
	if rest == p || rest == "" || !under(p, "/api/v1/databases") {
		return true // the list, create, and database-access: filtered by engine
	}
	id, _, _ := strings.Cut(rest, "/")
	if a.store == nil {
		return true
	}
	engine, err := a.store.databaseEngine(r.Context(), id)
	if err != nil {
		return true // not found answers 404 from the handler, as it always has
	}
	if isBrokerEngine(engine) {
		return brokers
	}
	return dbs
}

// databaseEngine is one entry's engine, for the gate.
func (s *Store) databaseEngine(ctx context.Context, id string) (string, error) {
	var e string
	err := s.db(ctx).QueryRow(ctx, `SELECT engine FROM databases WHERE id::text = $1`, id).Scan(&e)
	return e, err
}

// engineServiceOn reports whether the service an engine belongs to is on.
func (a *API) engineServiceOn(ctx context.Context, engine string) bool {
	on := a.servicesOn(ctx)
	if isBrokerEngine(engine) {
		return on[ServiceBrokers]
	}
	return on[ServiceDatabases]
}

// filterByService keeps the entries whose service is on.
func (a *API) filterByService(ctx context.Context, list []Database) []Database {
	on := a.servicesOn(ctx)
	if on[ServiceDatabases] && on[ServiceBrokers] {
		return list
	}
	out := list[:0:0]
	for _, d := range list {
		if a.engineServiceOn(ctx, d.Engine) {
			out = append(out, d)
		}
	}
	return out
}

/* ── The organization's own view ───────────────────────────────────────── */

// GET /api/v1/services: which services this organization has, for the
// sidebar and Settings › Services. Admins and owners also see what each
// holds, so they know what a request to switch one off would involve.
func (a *API) getServices(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	t := TenantOf(r.Context())
	out := map[string]any{"assets": true}
	if a.store == nil || t == nil {
		states := make([]ServiceState, 0, len(AllServices))
		for _, s := range AllServices {
			states = append(states, ServiceState{Service: s, Title: s.Title(), On: true})
		}
		out["services"] = states
		writeJSON(w, http.StatusOK, out)
		return
	}
	states, err := a.store.TenantServices(r.Context(), t.ID)
	if err != nil {
		a.fail(w, "services", err)
		return
	}
	if t.Global {
		for i := range states {
			states[i] = ServiceState{Service: states[i].Service, Title: states[i].Title}
		}
	}
	out["services"] = states
	if sess.Role == "admin" || sess.Role == "owner" {
		if usage, err := a.store.ServiceUsage(r.Context()); err == nil {
			out["usage"] = usage
		}
	}
	writeJSON(w, http.StatusOK, out)
}

/* ── The platform's switches ───────────────────────────────────────────── */

// organizationServices is one organization's switches and what each holds,
// for Platform › Organizations.
type organizationServices struct {
	Services []ServiceState     `json:"services"`
	Usage    map[Service]Usage  `json:"usage,omitempty"`
	Upgrade  *servicesUpgradeAt `json:"upgradeProblem,omitempty"`
}

type servicesUpgradeAt struct {
	Detail string `json:"detail"`
}

// GET /api/v1/platform/organizations/{id}/services
func (a *API) getTenantServices(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.platformOwner(w, r); !ok {
		return
	}
	t, err := a.platformTarget(r)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	v, err := a.organizationServices(r.Context(), t)
	if err != nil {
		a.fail(w, "organization services", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (a *API) organizationServices(ctx context.Context, t *Tenant) (organizationServices, error) {
	states, err := a.store.TenantServices(ctx, t.ID)
	if err != nil {
		return organizationServices{}, err
	}
	v := organizationServices{Services: states}
	if !t.Disabled() {
		// Counts only, never contents: the platform cannot see inside.
		if u, err := a.store.ServiceUsage(WithTenant(ctx, t)); err == nil {
			v.Usage = u
		} else {
			a.log.Warn("organization service usage unavailable", "tenant", t.ID, "error", err)
		}
	}
	if fails, err := a.store.ServicesUpgradeFailures(ctx); err == nil {
		if d, ok := fails[t.ID]; ok {
			v.Upgrade = &servicesUpgradeAt{Detail: d}
		}
	}
	return v, nil
}

// POST /api/v1/platform/organizations/{id}/services/{service} {"on": bool}
func (a *API) postTenantService(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.platformOwner(w, r)
	if !ok {
		return
	}
	t, err := a.platformTarget(r)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	svc := Service(r.PathValue("service"))
	if !svc.Valid() {
		writeErr(w, http.StatusNotFound, "no such service")
		return
	}
	var in struct {
		On *bool `json:"on"`
	}
	if err := decode(r, &in); err != nil || in.On == nil {
		writeErr(w, http.StatusBadRequest, `say {"on": true} or {"on": false}`)
		return
	}
	err = a.store.SetService(r.Context(), t, svc, *in.On, sess.Email)
	var inUse *ErrServiceInUse
	switch {
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, map[string]any{"error": inUse.Error(), "inUse": inUse.Items})
		return
	case err != nil:
		a.fail(w, "switch service", err)
		return
	}
	a.serviceSwitches.forget(t.ID)
	v, err := a.organizationServices(r.Context(), t)
	if err != nil {
		a.fail(w, "organization services", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// platformTarget is the organization a platform route names. Global is not
// one: it holds no services.
func (a *API) platformTarget(r *http.Request) (*Tenant, error) {
	id := r.PathValue("id")
	t, err := a.store.TenantByID(r.Context(), id)
	if err != nil || t.Global {
		return nil, errors.New("no such organization")
	}
	if t.IsDefault() {
		t = defaultTenantFrom(t)
	}
	return t, nil
}
