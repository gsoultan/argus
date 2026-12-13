package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Database proxy: argus-dbproxy on a server of its own, in front of Postgres
databases on other servers and their replicas (tunnel/dbproxy.go). Managed
from the server's Database proxy tab.

	GET  /api/v1/assets/{id}/dbproxy   the proxies on the server, live
	POST /api/v1/assets/{id}/dbproxy   create or delete one, add, change or remove a database

Admins only, like adding a database. A role's password comes in the request,
goes to the agent once in a frame of its own after the grant, and is kept
nowhere here: not in the grant, the log, or Activity. Every change is in
Activity with what it did, and so is every failure.
*/

// dbproxyWait bounds one request: the agent proves each server of a
// database, writes, reloads or starts the proxy, and proves it again.
const dbproxyWait = 150 * time.Second

// DBProxyRequest is the tab's form: the operation and, for adding a
// database or changing its role's password, the password.
type DBProxyRequest struct {
	tunnel.DBProxyOp
	Password string `json:"password,omitempty"`
}

// DBProxyAnswer is what the tab shows. State is ok (the agent answered;
// Result says how it went), offline, unsupported or failed.
type DBProxyAnswer struct {
	State  string                `json:"state"`
	Error  string                `json:"error,omitempty"`
	Result *tunnel.DBProxyResult `json:"result,omitempty"`
}

// GET /api/v1/assets/{id}/dbproxy
func (a *API) getDBProxy(w http.ResponseWriter, r *http.Request, actor string) {
	asset, err := a.store.AssetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "no such server")
		return
	}
	res, state, why := a.askDBProxy(r.Context(), actor, asset.Hostname, tunnel.DBProxyOp{Op: tunnel.DBProxyList}, "")
	ans := DBProxyAnswer{State: state, Error: why}
	if state == "ok" {
		ans.Result = &res
	}
	writeJSON(w, http.StatusOK, ans)
}

// POST /api/v1/assets/{id}/dbproxy
func (a *API) postDBProxy(w http.ResponseWriter, r *http.Request, actor string) {
	ctx := r.Context()
	asset, err := a.store.AssetByID(ctx, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "no such server")
		return
	}
	var in DBProxyRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pw := in.Password
	in.Password = ""
	defer func() { pw = "" }()
	op := in.DBProxyOp
	if op.Route != nil {
		route := *op.Route
		route.Name, route.Host, route.Database = strings.TrimSpace(route.Name), strings.TrimSpace(route.Host), strings.TrimSpace(route.Database)
		op.Route = &route
	}
	if op.Lookup != nil {
		lookup := *op.Lookup
		lookup.Role, lookup.Database = strings.TrimSpace(lookup.Role), strings.TrimSpace(lookup.Database)
		op.Lookup = &lookup
	}
	if op.Op == tunnel.DBProxyList {
		writeErr(w, http.StatusBadRequest, "list with GET")
		return
	}
	op.NewPassword = op.Op == tunnel.DBProxyRouteEdit && pw != ""
	if !op.NeedsPassword() {
		pw = ""
	}
	if err := op.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if op.Op != tunnel.DBProxyRouteEdit && op.NeedsPassword() && pw == "" {
		writeErr(w, http.StatusBadRequest, "the role's password is needed: the proxy signs in to Postgres as that role")
		return
	}
	if len(pw) > tunnel.DBProxyMaxPassword {
		writeErr(w, http.StatusBadRequest, "the password is too long")
		return
	}

	action := dbproxyAction(op.Op)
	text := op.Text() + " on " + asset.Hostname
	res, state, why := a.askDBProxy(ctx, actor, asset.Hostname, op, pw)
	ans := DBProxyAnswer{State: state, Error: why}
	switch {
	case state != "ok":
		a.auditDB(ctx, action+".failed", "warning", actor, asset.Hostname, "Could not "+text+": "+why+".")
	case !res.OK:
		ans.Result = &res
		a.auditDB(ctx, action+".failed", "warning", actor, asset.Hostname, "Could not "+text+": "+res.Error+".")
	default:
		ans.Result = &res
		detail := strings.ToUpper(text[:1]) + text[1:] + "."
		if res.Applied == "live" {
			detail += " Applied without dropping a connection."
		}
		a.auditDB(ctx, action, "notice", actor, asset.Hostname, detail)
	}
	writeJSON(w, http.StatusOK, ans)
}

// dbproxyAction is an operation's Activity action.
func dbproxyAction(op string) string {
	switch op {
	case tunnel.DBProxyCreate:
		return "dbproxy.created"
	case tunnel.DBProxyDelete:
		return "dbproxy.deleted"
	case tunnel.DBProxyRouteAdd:
		return "dbproxy.database.added"
	case tunnel.DBProxyRouteEdit:
		return "dbproxy.database.changed"
	case tunnel.DBProxyRouteRemove:
		return "dbproxy.database.removed"
	case tunnel.DBProxyLookupSet:
		return "dbproxy.lookup.set"
	case tunnel.DBProxyLookupClear:
		return "dbproxy.lookup.cleared"
	case tunnel.PgBouncerRehearse:
		return "dbproxy.pgbouncer.rehearsed"
	case tunnel.PgBouncerCutover, tunnel.PgBouncerReplace:
		return "dbproxy.pgbouncer.replaced"
	case tunnel.PgBouncerRollback:
		return "dbproxy.pgbouncer.rolledback"
	case tunnel.PgBouncerRetire:
		return "dbproxy.pgbouncer.retired"
	case tunnel.DBProxyAdopt:
		return "dbproxy.pool.adopted"
	case tunnel.DBProxySettings:
		return "dbproxy.settings.changed"
	}
	return "dbproxy." + op
}

// askDBProxy sends one operation to the server's agent. The state is ok
// (the agent answered; res says how it went), offline, unsupported or
// failed, with why.
func (a *API) askDBProxy(ctx context.Context, actor, hostname string, op tunnel.DBProxyOp, pw string) (tunnel.DBProxyResult, string, string) {
	var none tunnel.DBProxyResult
	if a.Tunnels == nil || a.Tunnels.GrantKey == nil {
		return none, "failed", "this control plane cannot reach agents: set signing_secret"
	}
	// Under the agent's own name; see askCreate.
	agentHost, shown, err := a.agentAndName(ctx, hostname)
	if err != nil {
		return none, "failed", "could not find the agent on " + shown + ": " + err.Error()
	}
	g := tunnel.NewGrant(actor, agentHost, "dbproxy", "")
	g.Service = tunnel.DBProxyService
	g.DBProxy = &op
	tok, err := tunnel.SignGrant(a.Tunnels.grantKeyFor(ctx), g)
	if err != nil {
		return none, "failed", err.Error()
	}
	octx, cancel := context.WithTimeout(ctx, dbproxyWait)
	defer cancel()
	st, open, err := a.Tunnels.OpenWith(octx, agentHost, tunnel.Header{Service: g.Service, Grant: tok})
	switch {
	case errors.Is(err, ErrNoTunnel):
		return none, "offline", "Argus cannot reach the agent on " + shown + " right now, and the database proxy needs it. " +
			"Check the server's Agent tab; once it shows connected, try again"
	case tunnel.IsRefused(err) && strings.Contains(open.Error, "unknown service"):
		return none, "unsupported", "the agent on " + shown + " is too old to run a database proxy; update it from the server's Agent tab"
	case tunnel.IsRefused(err):
		return none, "failed", open.Error
	case err != nil:
		return none, "failed", agentUnreachable(shown, err)
	}
	defer st.Close()
	stop := context.AfterFunc(octx, func() { _ = st.Close() })
	defer stop()
	if op.NeedsPassword() {
		// Never in the grant: a frame of its own, read once by the agent.
		if err := tunnel.WriteFrame(st, tunnel.FrameDBProxyPassword, []byte(pw)); err != nil {
			return none, "failed", "could not send the password to the agent on " + hostname
		}
	}
	fr := tunnel.NewFrameReader(st)
	for {
		typ, p, err := fr.Next()
		if err != nil {
			if octx.Err() != nil {
				return none, "failed", "the agent on " + hostname + " did not answer in time; check the Database proxy tab before trying again"
			}
			return none, "failed", "the agent went away before it answered; check the server before trying again"
		}
		if typ != tunnel.FrameDBProxyResult {
			continue
		}
		var res tunnel.DBProxyResult
		if err := json.Unmarshal(p, &res); err != nil {
			return none, "failed", "the agent's answer could not be read"
		}
		if res.Proxies == nil {
			res.Proxies = []tunnel.DBProxy{}
		}
		return res, "ok", ""
	}
}
