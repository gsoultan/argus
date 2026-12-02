package control

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Routes for the change capture panel (cdc_watch.go). Reading is for anyone
who may open the database; reading again and quieting a slot need the DBA
level; the settings, the disk guard among them, are an admin's. Dropping a
slot is not here: it is the admin operation slot.drop, run through the
person's DBA session and the database's approval like any other change.
*/

// cdcLocks keeps one reading of a server at a time, so a person's refresh
// and the watch do not ring the same bell twice.
var cdcLocks sync.Map

func cdcLock(tenant string, k cdcKey) *sync.Mutex {
	m, _ := cdcLocks.LoadOrStore(fmt.Sprintf("%s|%s|%d", tenant, k.AssetID, k.Port), &sync.Mutex{})
	return m.(*sync.Mutex)
}

// cdcView is what the panel reads.
type cdcView struct {
	CDCServer
	// Database is the database the panel is open on; a logical slot of
	// another database on the server is still shown.
	Database string `json:"database"`
	// CanSettings says this person may change the settings.
	CanSettings bool `json:"canSettings"`
}

// GET /api/v1/databases/{id}/cdc
func (a *API) getCDC(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	a.writeCDC(w, r, db)
}

// cdcMSView is what the panel reads for a SQL Server database.
type cdcMSView struct {
	CDCMSDatabase
	Engine      string      `json:"engine"`
	Hostname    string      `json:"hostname"`
	Port        int         `json:"port"`
	Database    string      `json:"database"`
	Settings    CDCSettings `json:"settings"`
	CanSettings bool        `json:"canSettings"`
	// Problems is what rings the bell now, with who fixes each.
	Problems []cdcProblem `json:"problems"`
}

// cdcLogView is what the panel reads for a MySQL or MongoDB server.
type cdcLogView struct {
	CDCLogServer
	Engine      string      `json:"engine"`
	Hostname    string      `json:"hostname"`
	Port        int         `json:"port"`
	Database    string      `json:"database"`
	Settings    CDCSettings `json:"settings"`
	CanSettings bool        `json:"canSettings"`
	// WindowS is how long the server keeps what a reader has not read, in
	// seconds; 0 is for ever, or not known.
	WindowS  int64        `json:"windowS"`
	Problems []cdcProblem `json:"problems"`
}

func (a *API) writeCDC(w http.ResponseWriter, r *http.Request, db Database) {
	ctx := r.Context()
	srv, err := a.store.cdcServer(ctx, cdcKey{db.AssetID, db.Port})
	if err != nil {
		a.fail(w, "change capture", err)
		return
	}
	sess, _ := a.authenticate(r)
	canSettings := sess.Role == "admin" || sess.Role == "owner"
	if db.Engine == tunnel.EngineMSSQL {
		d, err := a.store.cdcMSDatabase(ctx, db.ID)
		if err != nil {
			a.fail(w, "change capture", err)
			return
		}
		writeJSON(w, http.StatusOK, cdcMSView{CDCMSDatabase: d, Engine: db.Engine, Hostname: db.Hostname, Port: db.Port,
			Database: db.Name, Settings: srv.Settings, CanSettings: canSettings,
			Problems: cdcMSPanelProblems(db, d.Reading, d, srv.Settings, time.Now())})
		return
	}
	if db.Engine == tunnel.EngineMySQL || db.Engine == tunnel.EngineMongoDB {
		d, err := a.store.cdcLogServer(ctx, cdcKey{db.AssetID, db.Port}, db.Engine)
		if err != nil {
			a.fail(w, "change capture", err)
			return
		}
		a.cdcLogHosts(ctx, d.Readers)
		writeJSON(w, http.StatusOK, cdcLogView{CDCLogServer: d, Engine: db.Engine, Hostname: db.Hostname, Port: db.Port,
			Database: db.Name, Settings: srv.Settings, CanSettings: canSettings,
			WindowS: int64(cdcLogWindow(d) / time.Second), Problems: cdcLogProblems(db, d, srv.Settings, time.Now())})
		return
	}
	if srv.Hostname == "" {
		srv.Hostname = db.Hostname
	}
	var addrs []string
	for _, s := range srv.Slots {
		if s.ReaderAddr != "" {
			addrs = append(addrs, s.ReaderAddr)
		}
	}
	if hosts, err := a.store.cdcReaderHosts(ctx, addrs); err == nil {
		for i := range srv.Slots {
			srv.Slots[i].ReaderHost = hosts[srv.Slots[i].ReaderAddr]
		}
	}
	writeJSON(w, http.StatusOK, cdcView{CDCServer: srv, Database: db.Name, CanSettings: canSettings})
}

// POST /api/v1/databases/{id}/cdc/refresh: read the server now.
func (a *API) postCDCRefresh(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	ctx := r.Context()
	key := cdcKey{db.AssetID, db.Port}
	if db.Engine == tunnel.EngineMSSQL {
		key = cdcKey{db.ID, 0}
	}
	mu := cdcLock(tenantIDOf(ctx), key)
	if !mu.TryLock() {
		writeErr(w, http.StatusConflict, "this server is being read right now; try again in a moment")
		return
	}
	err := a.WatchCDCOf(ctx, db)
	mu.Unlock()
	if err != nil {
		a.fail(w, "change capture", err)
		return
	}
	a.writeCDC(w, r, db)
}

// PUT /api/v1/databases/{id}/cdc/settings: when to ring, and the disk guard.
func (a *API) putCDCSettings(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	sess, _ := a.authenticate(r)
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "only an admin can change when the change capture watch rings, or turn the disk guard on")
		return
	}
	ctx := r.Context()
	k := cdcKey{db.AssetID, db.Port}
	was, err := a.store.cdcServer(ctx, k)
	if err != nil {
		a.fail(w, "change capture", err)
		return
	}
	// What the request leaves out keeps its value: a console from before a
	// setting existed must not turn it off.
	in := was.Settings
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.setCDCSettings(ctx, k, in, email); err != nil {
		a.fail(w, "change capture settings", err)
		return
	}
	detail := fmt.Sprintf("Change capture on %s (port %d): ring after %d min without a reader, at %d GB kept, %d h before the disk is full",
		db.Hostname, db.Port, in.IdleMin, in.KeepGB, in.FullH)
	if in.Autofix != was.Settings.Autofix {
		detail += map[bool]string{true: "; Argus starts a stopped SQL Server capture or cleanup job by itself",
			false: "; Argus no longer starts a stopped SQL Server capture or cleanup job by itself"}[in.Autofix]
	}
	switch {
	case in.Guard && !was.Settings.Guard:
		detail += fmt.Sprintf("; disk guard turned on: drop a slot nobody has read for %d h when the disk is %d h from full", in.GuardIdleH, in.GuardFullH)
	case !in.Guard && was.Settings.Guard:
		detail += "; disk guard turned off"
	case in.Guard:
		detail += fmt.Sprintf("; disk guard on (%d h without a reader, %d h from full)", in.GuardIdleH, in.GuardFullH)
	}
	a.auditDB(ctx, "db.cdc_settings", "notice", email, db.Hostname, detail)
	a.writeCDC(w, r, db)
}

// POST /api/v1/databases/{id}/cdc/slots/{slot}/quiet: stop the bell for a
// slot for some days; 0 days lets it ring again.
func (a *API) postCDCQuiet(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	slot := r.PathValue("slot")
	if !tunnel.ValidSlotName(slot) {
		writeErr(w, http.StatusBadRequest, "not a replication slot name")
		return
	}
	var in struct {
		Days int `json:"days"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Days < 0 || in.Days > 30 {
		writeErr(w, http.StatusBadRequest, "quiet a slot for 1 to 30 days, or 0 to let it ring again")
		return
	}
	ctx := r.Context()
	k := cdcKey{db.AssetID, db.Port}
	var until *time.Time
	detail := fmt.Sprintf("Slot %s on %s may ring the bell again", slot, db.Hostname)
	if in.Days > 0 {
		t := time.Now().UTC().Add(time.Duration(in.Days) * 24 * time.Hour)
		until = &t
		detail = fmt.Sprintf("Slot %s on %s quieted for %d days, until %s", slot, db.Hostname, in.Days, t.Format("2006-01-02 15:04 MST"))
	}
	err := a.store.quietCDCSlot(ctx, k, slot, until, email)
	if errors.Is(err, ErrCDCSlotNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "quiet a slot", err)
		return
	}
	if until != nil {
		// What rang for it stops asking; a lost slot rings again on the
		// next reading, since quiet never hides that.
		a.closeAlerts(ctx, cdcSlotSubject(k, slot), "Quieted by "+email)
	}
	a.auditDB(ctx, "db.cdc_quiet", "notice", email, db.Hostname, detail)
	a.writeCDC(w, r, db)
}

// cdcEngines are the engines the change capture panel is for.
var cdcEngines = []string{tunnel.EnginePostgres, tunnel.EngineMSSQL, tunnel.EngineMySQL, tunnel.EngineMongoDB}
