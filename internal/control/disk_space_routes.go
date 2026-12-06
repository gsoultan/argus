package control

import (
	"context"
	"errors"
	"net/http"

	"github.com/gsoultan/caduceus"
)

/* ── On a heartbeat ──────────────────────────────────────────────────────── */

// heartbeatSpace keeps what the agent on host said about its disks' space
// and answers with what it should do. It returns nil for an agent older than
// it, and for a server the inventory does not know, so that agent does not
// walk its disks for nobody.
func (a *API) heartbeatSpace(ctx context.Context, host string, b *SpaceBeat) *SpaceOrders {
	if b == nil {
		return nil
	}
	if err := a.store.recordSpaceBeat(ctx, host, *b); err != nil {
		a.log.Error("heartbeat: cannot keep what uses the disks", "hostname", host, "error", err)
	}
	if _, _, _, err := a.store.assetForAgent(ctx, host); err != nil {
		if !errors.Is(err, caduceus.ErrNoRows) {
			a.log.Error("heartbeat: cannot find the server for its disk space", "hostname", host, "error", err)
		}
		return nil
	}
	o := &SpaceOrders{Scan: true}
	id, err := a.store.spaceScanAsked(ctx, host)
	if err != nil {
		a.log.Error("heartbeat: cannot read a disk space scan asked for", "error", err)
	}
	o.ScanID = id
	return o
}

/* ── Routes ──────────────────────────────────────────────────────────────── */

func (a *API) registerDiskSpaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/assets/{id}/disk-space", a.getAssetDiskSpace)
	mux.HandleFunc("POST /api/v1/assets/{id}/disk-space/scan", a.postAssetDiskSpaceScan)
}

// spaceFor reads a server's "What uses space", and the agent's name.
func (a *API) spaceViewFor(ctx context.Context, asset Asset) (DiskSpaceView, string, error) {
	v := DiskSpaceView{Hostname: asset.Hostname, Before: map[string]SpaceBefore{}}
	agent, err := a.store.AgentHostname(ctx, asset.Hostname)
	if err != nil {
		return v, "", err
	}
	var n int
	if err := a.store.db(ctx).QueryRow(ctx, `SELECT count(*) FROM agents WHERE lower(hostname) = lower($1)`,
		agent).Scan(&n); err != nil {
		return v, agent, err
	}
	v.Enrolled = n > 0
	report, st, asked, err := a.store.spaceFor(ctx, agent)
	if err != nil {
		return v, agent, err
	}
	if st != nil {
		v.Reported, v.Supported, v.Reason, v.Scanning = true, st.Supported, st.Reason, st.Scanning
	}
	v.Report, v.ScanAsked = report, asked
	if report != nil {
		if v.Before, err = a.store.spaceBefore(ctx, agent, *report); err != nil {
			return v, agent, err
		}
	}
	return v, agent, nil
}

func (a *API) getAssetDiskSpace(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "disks are for administrators, owners and auditors")
		return
	}
	asset, err := a.store.AssetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failAsset(w, "asset", err)
		return
	}
	v, _, err := a.spaceViewFor(r.Context(), asset)
	if err != nil {
		a.fail(w, "disk space", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (a *API) postAssetDiskSpaceScan(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "finding what uses a disk", "admin", "owner") {
		return
	}
	asset, err := a.store.AssetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failAsset(w, "asset", err)
		return
	}
	v, agent, err := a.spaceViewFor(r.Context(), asset)
	if err != nil {
		a.fail(w, "disk space", err)
		return
	}
	switch {
	case asset.Protocol != "ssh":
		writeErr(w, http.StatusConflict, "finding what uses the disks is for Linux servers for now")
		return
	case !v.Enrolled:
		writeErr(w, http.StatusConflict, "this server has no enrolled agent; add it from Servers, Add a server")
		return
	case !v.Reported:
		writeErr(w, http.StatusConflict, "this server's agent is too old to find what uses its disks; "+
			"update the agent from its Agent tab first")
		return
	case !v.Supported:
		writeErr(w, http.StatusConflict, "this server's disks cannot be walked from the console: "+v.Reason)
		return
	}
	id, err := a.store.askSpaceScan(r.Context(), agent)
	if err != nil {
		a.fail(w, "disk space scan", err)
		return
	}
	// The walk lists every file's name and size, so who asked for one is
	// on the record.
	a.auditAsset(r, AuditEvent{
		Action: "disks.space_scan_requested", Severity: "info", ActorEmail: sess.Email, Target: asset.Hostname,
		Detail: "Asked " + asset.Hostname + "'s agent what uses its disks: the largest folders and files, " +
			"by name and size.",
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"scanId": id})
}
