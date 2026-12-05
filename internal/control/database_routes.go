package control

import (
	"errors"
	"fmt"
	"github.com/gsoultan/argus/internal/tunnel"
	"net/http"
	"strings"
)

/*
Routes for databases. Reading the list is filtered by who may open what;
every write is admin-or-owner and lands in the audit chain, as asset writes
do.
*/

// dbAdmin gates a database write on the admin or owner role.
func (a *API) dbAdmin(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := a.authenticate(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if sess.Role != "admin" && sess.Role != "owner" {
			writeErr(w, http.StatusForbidden, "only an admin can change databases")
			return
		}
		next(w, r, sess.Email)
	}
}

func (a *API) dbErr(w http.ResponseWriter, what string, err error) {
	var invalid ErrInvalidDatabase
	var inUse ErrDatabaseInUse
	switch {
	case errors.As(err, &invalid):
		writeErr(w, http.StatusBadRequest, invalid.Reason)
	case errors.As(err, &inUse):
		a.log.Warn("database removal refused", "error", inUse.Detail)
		writeErr(w, http.StatusConflict, inUse.Error())
	case errors.Is(err, ErrDatabaseNotFound):
		writeErr(w, http.StatusNotFound, "no such database")
	default:
		a.fail(w, what, err)
	}
}

// GET /api/v1/databases: the databases this person may open or ask for,
// with their access on each.
func (a *API) getDatabases(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var (
		list   []Database
		access map[string]DBAccess
		err    error
	)
	if assetID := r.URL.Query().Get("asset"); assetID != "" && (sess.Role == "admin" || sess.Role == "owner" || sess.Role == "auditor") {
		list, err = a.store.Databases(r.Context(), assetID)
		access = map[string]DBAccess{}
	} else {
		list, access, err = a.store.DatabasesFor(r.Context(), sess.Email, sess.Role)
	}
	if err != nil {
		a.fail(w, "databases", err)
		return
	}
	// The newest backup of each, for the list's column; absent when the
	// table is not there yet.
	if kept := a.filterByService(r.Context(), list); len(kept) != len(list) {
		list = kept
		shown := make(map[string]DBAccess, len(list))
		for _, d := range list {
			if acc, ok := access[d.ID]; ok {
				shown[d.ID] = acc
			}
		}
		access = shown
	}
	last, _ := a.store.LastBackups(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"databases": list, "access": access, "lastBackups": last})
}

// GET /api/v1/databases/{id}
func (a *API) getDatabase(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	acc := DBAccess{}
	if sess.Role == "admin" || sess.Role == "owner" {
		acc.Level = "dba"
	} else {
		acc, err = a.store.DatabaseAccess(r.Context(), sess.Email, db.ID)
		if err != nil {
			a.fail(w, "database access", err)
			return
		}
		if acc.Level == "" && acc.Approvable == "" && sess.Role != "auditor" {
			writeErr(w, http.StatusNotFound, "no such database")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"database": db, "access": acc})
}

// POST /api/v1/databases
func (a *API) postDatabase(w http.ResponseWriter, r *http.Request, actor string) {
	var in Database
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Engine == "" {
		in.Engine = "postgres"
	}
	if !a.engineServiceOn(r.Context(), in.Engine) {
		writeErr(w, http.StatusNotFound, errServiceOff)
		return
	}
	db, err := a.store.CreateDatabase(r.Context(), in, actor)
	if err != nil {
		a.dbErr(w, "create database", err)
		return
	}
	a.auditDB(r.Context(), "db.added", "notice", actor, db.Hostname,
		"Added "+engineName(db.Engine)+" "+db.Name+" ("+db.Label+") on "+db.Hostname+" at "+db.Host+":"+itoa(db.Port)+".")
	a.applyRulesTo(r.Context(), db, actor)
	writeJSON(w, http.StatusCreated, db)
}

// PATCH /api/v1/databases/{id}
func (a *API) patchDatabase(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	wasDB := db
	var in struct {
		Label      *string   `json:"label"`
		Host       *string   `json:"host"`
		Port       *int      `json:"port"`
		AdminUser  *string   `json:"adminUser"`
		Policy     *DBPolicy `json:"policy"`
		PoolerHost *string   `json:"poolerHost"`
		PoolerPort *int      `json:"poolerPort"`
		ConfigPath *string   `json:"configPath"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.PoolerHost != nil {
		db.PoolerHost = *in.PoolerHost
	}
	if in.PoolerPort != nil {
		db.PoolerPort = *in.PoolerPort
	}
	if in.ConfigPath != nil {
		db.ConfigPath = *in.ConfigPath
	}
	if in.Label != nil {
		db.Label = *in.Label
	}
	if in.Host != nil {
		db.Host = *in.Host
	}
	if in.Port != nil {
		db.Port = *in.Port
	}
	if in.AdminUser != nil {
		db.AdminUser = *in.AdminUser
	}
	if in.Policy != nil {
		db.Policy = *in.Policy
	}
	before := wasDB
	db, err = a.store.UpdateDatabase(r.Context(), db)
	if err != nil {
		a.dbErr(w, "update database", err)
		return
	}
	a.auditDB(r.Context(), "db.policy_changed", "notice", actor, db.Hostname,
		"Changed settings of database "+db.Name+" on "+db.Hostname+".")
	a.auditApprovalChange(r.Context(), actor, before, db)
	writeJSON(w, http.StatusOK, db)
}

// GET /api/v1/databases/{id}/pooler-setup
//
// What an admin runs once so PgBouncer can authenticate Argus roles: the
// statements come from the tunnel package, which is also what the agent runs
// before every pooled session, so the console never shows a different copy.
func (a *API) getDBPoolerSetup(w http.ResponseWriter, r *http.Request, _ string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	if db.Engine != tunnel.EnginePostgres {
		writeErr(w, http.StatusBadRequest, "PgBouncer is only for Postgres")
		return
	}
	host := db.Host
	if strings.HasPrefix(host, "/") {
		host = "127.0.0.1"
	}
	ini := fmt.Sprintf("[databases]\n%s = host=%s port=%d dbname=%s\n\n[pgbouncer]\nauth_type = scram-sha-256\n"+
		"auth_user = <your auth_user>\nauth_query = %s\n", db.Name, host, db.Port, db.Name, tunnel.PoolerAuthQuery)
	writeJSON(w, http.StatusOK, map[string]any{
		"authRole":   tunnel.PoolerAuthRole,
		"authQuery":  tunnel.PoolerAuthQuery,
		"sql":        tunnel.PoolerAuthSetupSQL(),
		"grant":      "GRANT " + tunnel.PoolerAuthRole + " TO <your auth_user>;",
		"ini":        ini,
		"poolerHost": db.PoolerHost,
		"poolerPort": db.PoolerPort,
	})
}

// DELETE /api/v1/databases/{id}
func (a *API) deleteDatabase(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	if err := a.store.DeleteDatabase(r.Context(), db.ID); err != nil {
		a.dbErr(w, "delete database", err)
		return
	}
	a.auditDB(r.Context(), "db.removed", "warning", actor, db.Hostname,
		"Removed database "+db.Name+" from "+db.Hostname+". Its sessions and recordings are kept.")
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/v1/databases/{id}/assignments
func (a *API) getDBAssignments(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "only an admin can see who may open a database")
		return
	}
	list, err := a.store.DBAssignments(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, "database assignments", err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// PUT /api/v1/databases/{id}/assignments
func (a *API) putDBAssignment(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	var in DBAssignment
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	in.DatabaseID = db.ID
	if err := a.store.SetDBAssignment(r.Context(), in, actor); err != nil {
		a.dbErr(w, "assign database", err)
		return
	}
	who := "person " + strings.ToLower(deref(in.UserEmail))
	if in.TeamID != nil {
		who = "team " + *in.TeamID
	}
	detail := "Gave " + who + " " + in.Level + " on database " + db.Name + " (" + db.Hostname + ")."
	if in.NeedsApproval {
		detail += " Each session needs an approved request."
	}
	a.auditDB(r.Context(), "db.assigned", "notice", actor, db.Hostname, detail)
	list, err := a.store.DBAssignments(r.Context(), db.ID)
	if err != nil {
		a.fail(w, "database assignments", err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// DELETE /api/v1/databases/{id}/assignments/{assignment}
func (a *API) deleteDBAssignment(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	if err := a.store.RemoveDBAssignment(r.Context(), db.ID, r.PathValue("assignment")); err != nil {
		a.dbErr(w, "remove database assignment", err)
		return
	}
	a.auditDB(r.Context(), "db.unassigned", "notice", actor, db.Hostname,
		"Removed an assignment from database "+db.Name+" ("+db.Hostname+").")
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/databases/{id}/requests: ask for a level for a while.
func (a *API) postDatabaseRequest(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in struct {
		Level           string `json:"level"`
		Justification   string `json:"justification"`
		DurationMinutes int    `json:"durationMinutes"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req, err := a.store.CreateDatabaseRequest(r.Context(), sess.Email, r.PathValue("id"), in.Level,
		in.Justification, in.DurationMinutes)
	if err != nil {
		if errors.Is(err, ErrDatabaseNotFound) {
			writeErr(w, http.StatusNotFound, "no such database")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.auditDB(r.Context(), "db.requested", "notice", sess.Email, req.AssetHostnames[0],
		"Asked for "+in.Level+" on a "+map[bool]string{true: "broker", false: "database"}[req.Broker]+" for "+itoa(in.DurationMinutes)+" minutes: "+in.Justification)
	if d, err := a.store.Database(r.Context(), r.PathValue("id")); err == nil {
		if out, ok := a.approveByPolicy(r.Context(), req, d.Label,
			"Opened "+in.Level+" on "+d.Name+" for "+itoa(in.DurationMinutes)+" minutes"); ok {
			writeJSON(w, http.StatusCreated, out)
			return
		}
	}
	a.alertRequestWaiting(r.Context(), req)
	writeJSON(w, http.StatusCreated, req)
}

// engineName is how an engine reads in the audit log.
func engineName(engine string) string {
	switch engine {
	case tunnel.EngineRedis:
		return "Redis db"
	case tunnel.EngineRabbitMQ:
		return "RabbitMQ vhost"
	case tunnel.EngineMySQL:
		return "MySQL database"
	case tunnel.EngineMongoDB:
		return "MongoDB database"
	case tunnel.EngineKafka:
		return "Kafka topics"
	case tunnel.EngineNATS:
		return "NATS account"
	case tunnel.EngineMSSQL:
		return "SQL Server database"
	case tunnel.EngineClickHouse:
		return "ClickHouse database"
	}
	return "database"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
