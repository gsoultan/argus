package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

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
	if b.Run != nil {
		ended, err := a.store.recordSpaceRunStatus(ctx, host, *b.Run)
		if err != nil {
			a.log.Error("heartbeat: cannot keep a deletion's status", "hostname", host, "error", err)
		} else if ended != nil {
			a.spaceRunEnded(ctx, *ended)
		}
	}
	a.expireSpaceRuns(ctx, host)
	o := &SpaceOrders{Scan: true}
	id, err := a.store.spaceScanAsked(ctx, host)
	if err != nil {
		a.log.Error("heartbeat: cannot read a disk space scan asked for", "error", err)
	}
	o.ScanID = id
	run, err := a.store.spaceRunToSend(ctx, host)
	if err != nil {
		a.log.Error("heartbeat: cannot read the deletion to send", "error", err)
		return o
	}
	if run != nil {
		o.Run = &SpaceDeleteRequest{ID: run.ID, Files: run.Files}
	}
	return o
}

func (a *API) expireSpaceRuns(ctx context.Context, host string) {
	stale, err := a.store.expireStaleSpaceRuns(ctx, host)
	if err != nil {
		a.log.Error("cannot end quiet deletions", "hostname", host, "error", err)
		return
	}
	for _, r := range stale {
		a.spaceRunEnded(ctx, r)
	}
}

// spaceRunEnded puts how a deletion ended on the record, every file it
// removed and left by name, and tells the admins when it did not finish.
func (a *API) spaceRunEnded(ctx context.Context, r DiskSpaceRun) {
	action, severity := "disks.space_delete_finished", "notice"
	switch r.State {
	case RunFailed:
		action, severity = "disks.space_delete_failed", "warn"
	case RunInterrupted:
		action, severity = "disks.space_delete_interrupted", "warn"
	}
	who := "asked by " + r.RequestedBy
	if r.DecidedBy != nil {
		who += ", approved by " + *r.DecidedBy
	}
	detail := fmt.Sprintf("The deletion on %s (%s, %s) %s, freeing %s", r.AssetHostname, r.Summary, who,
		strings.ReplaceAll(r.State, "_", " "), gbytes(r.Freed))
	if r.Message != "" {
		detail += ". " + strings.TrimSuffix(r.Message, ".")
	}
	if len(r.Removed) > 0 {
		names := make([]string, len(r.Removed))
		for i, f := range r.Removed {
			names[i] = f.Path + " (" + gbytes(f.Bytes) + ")"
		}
		detail += ". Removed: " + strings.Join(names, ", ")
	}
	if len(r.Skipped) > 0 {
		names := make([]string, len(r.Skipped))
		for i, f := range r.Skipped {
			names[i] = f.Path + ": " + f.Why
		}
		detail += ". Left alone: " + strings.Join(names, "; ")
	}
	a.auditDisks(ctx, AuditEvent{Action: action, Severity: severity, Target: r.AssetHostname,
		Detail: clip(detail+".", 8000)})
	if r.State != RunFailed && r.State != RunInterrupted {
		return
	}
	link := "/assets"
	if id, _, _, err := a.store.assetForAgent(ctx, r.Hostname); err == nil {
		link = "/assets/" + id + "?tab=disks"
	}
	title := "Deleting files on " + r.AssetHostname + " failed"
	if r.State == RunInterrupted {
		title = "Deleting files on " + r.AssetHostname + " was interrupted"
	}
	a.raiseAlert(ctx, ConsoleAlert{
		Kind: AlertServer, Severity: "warning", Audience: AudienceAdmins,
		Title: title, Detail: clip(r.Message, 1000), Link: link,
	})
}

/* ── Routes ──────────────────────────────────────────────────────────────── */

func (a *API) registerDiskSpaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/assets/{id}/disk-space", a.getAssetDiskSpace)
	mux.HandleFunc("POST /api/v1/assets/{id}/disk-space/scan", a.postAssetDiskSpaceScan)
	mux.HandleFunc("POST /api/v1/assets/{id}/disk-space/delete", a.postAssetDiskSpaceDelete)
	mux.HandleFunc("GET /api/v1/disk-space-runs/{id}", a.getSpaceRun)
	mux.HandleFunc("POST /api/v1/disk-space-runs/{id}/approve", a.postSpaceRunDecision(true))
	mux.HandleFunc("POST /api/v1/disk-space-runs/{id}/deny", a.postSpaceRunDecision(false))
	mux.HandleFunc("POST /api/v1/disk-space-runs/{id}/cancel", a.postSpaceRunCancel)
}

// spaceFor reads a server's "What uses space", and the agent's name.
func (a *API) spaceViewFor(ctx context.Context, asset Asset) (DiskSpaceView, string, error) {
	v := DiskSpaceView{Hostname: asset.Hostname, Before: map[string]SpaceBefore{}, Runs: []DiskSpaceRun{},
		Confirm: confirmName(asset.Hostname)}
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
	a.expireSpaceRuns(ctx, agent)
	if v.Runs, err = a.store.SpaceRunsFor(ctx, agent, 10); err != nil {
		return v, agent, err
	}
	for i := range v.Runs {
		v.Runs[i].AssetID = asset.ID
	}
	policy, err := a.store.LogCleanupPolicy(ctx)
	if err != nil {
		return v, agent, err
	}
	v.NeedsApproval = policy.ruleFor(asset.Tags).NeedsApproval
	return v, agent, nil
}

// spaceReady says whether t's disks can be walked or cleared now, answering
// the request itself when not.
func spaceReady(w http.ResponseWriter, asset Asset, v DiskSpaceView) bool {
	switch {
	case asset.Protocol != "ssh":
		writeErr(w, http.StatusConflict, "finding what uses the disks is for Linux servers for now")
	case !v.Enrolled:
		writeErr(w, http.StatusConflict, "this server has no enrolled agent; add it from Servers, Add a server")
	case !v.Reported:
		writeErr(w, http.StatusConflict, "this server's agent is too old to find what uses its disks; "+
			"update the agent from its Agent tab first")
	case !v.Supported:
		writeErr(w, http.StatusConflict, "this server's disks cannot be walked from the console: "+v.Reason)
	default:
		return true
	}
	return false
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
	if !spaceReady(w, asset, v) {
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

// spaceDeleteAsk is a deletion asked for in the console.
type spaceDeleteAsk struct {
	// Mount names the filesystem, as the last walk named it.
	Mount string `json:"mount"`
	// Paths are files from that filesystem's largest files.
	Paths []string `json:"paths"`
	// Confirm is the server's short name, typed: files are removed for good.
	Confirm string `json:"confirm"`
}

func (a *API) postAssetDiskSpaceDelete(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "deleting files", "admin", "owner") {
		return
	}
	var in spaceDeleteAsk
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Mount == "" || len(in.Mount) > maxSpacePath || len(in.Paths) > maxSpaceDelete {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("name a filesystem and at most %d of its files", maxSpaceDelete))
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
	if !spaceReady(w, asset, v) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(in.Confirm), v.Confirm) {
		writeErr(w, http.StatusBadRequest, "type "+v.Confirm+" to confirm: the files are removed for good")
		return
	}
	if v.Report == nil {
		writeErr(w, http.StatusConflict, "this server's disks have not been walked yet; scan them first")
		return
	}
	plan, err := planSpaceDelete(*v.Report, in.Mount, in.Paths)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	state := RunQueued
	dr := directRuns{}
	if a.runWaits(r.Context(), v.NeedsApproval, KindServerUpkeep, asset.Tags, sess.Email, asset.Hostname, dr) {
		state = RunAwaitingApproval
	}
	run, err := a.store.CreateSpaceRun(r.Context(), newSpaceRun{Hostname: agent, AssetHostname: asset.Hostname,
		State: state, Plan: plan, RequestedBy: sess.Email})
	if errors.Is(err, ErrSpaceRunActive) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "deletion", err)
		return
	}
	dr.record(r.Context(), a, sess.Email, asset.Hostname, "Deleted files on "+asset.Hostname+": "+plan.Summary)
	waits := ""
	if state == RunAwaitingApproval {
		waits = "; it waits for another admin to approve it"
	}
	names := make([]string, len(plan.Files))
	for i, f := range plan.Files {
		names[i] = f.Path + " (" + gbytes(f.Bytes) + ")"
	}
	a.auditAsset(r, AuditEvent{
		Action: "disks.space_delete_requested", Severity: "notice", ActorEmail: sess.Email, Target: asset.Hostname,
		Detail: clip(fmt.Sprintf("Asked to %s on %s%s: %s.", plan.Summary, asset.Hostname, waits,
			strings.Join(names, ", ")), 8000),
	})
	if state == RunAwaitingApproval {
		a.raiseAlert(r.Context(), ConsoleAlert{
			Kind: AlertApproval, Severity: "warning", Audience: AudienceAdmins, Actor: sess.Email,
			Title:   sess.Email + " asks to delete files on " + asset.Hostname,
			Detail:  "To " + plan.Summary + ". Approve or deny it on the server's Disks tab, What uses space.",
			Link:    "/assets/" + asset.ID + "?tab=disks",
			Subject: spaceRunSubject(run.ID),
		})
	}
	run.AssetID = asset.ID
	writeJSON(w, http.StatusAccepted, run)
}

func spaceRunSubject(id string) string { return "disk-space-run:" + id }

func (a *API) getSpaceRun(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "disks are for administrators, owners and auditors")
		return
	}
	run, err := a.store.SpaceRunByID(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failSpaceRun(w, err)
		return
	}
	if id, _, _, err := a.store.assetForAgent(r.Context(), run.Hostname); err == nil {
		run.AssetID = id
	}
	writeJSON(w, http.StatusOK, run)
}

func (a *API) failSpaceRun(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrSpaceRunNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrRunState):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), ErrRunState.Error()+": "))
	case errors.Is(err, ErrSpaceRunActive):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		a.fail(w, "deletion", err)
	}
}

func (a *API) postSpaceRunDecision(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := a.authenticate(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !a.privileged(w, sess, "approving deletions", "admin", "owner") {
			return
		}
		run, err := a.store.DecideSpaceRun(r.Context(), r.PathValue("id"), sess.Email, approve, false)
		if errors.Is(err, ErrOwnRequest) {
			// Theirs: approved only when nobody else could (self_approval.go).
			confirm, cerr := readConfirmSelf(r)
			if cerr != nil {
				writeErr(w, http.StatusBadRequest, cerr.Error())
				return
			}
			if !a.approveOwn(w, r, sess.Email, approve, runDeciders, false, confirm,
				strings.TrimPrefix(err.Error(), ErrRunState.Error()+": "), "deletion", run.AssetHostname) {
				return
			}
			run, err = a.store.DecideSpaceRun(r.Context(), r.PathValue("id"), sess.Email, approve, true)
		}
		if err != nil {
			a.failSpaceRun(w, err)
			return
		}
		action, verb := "disks.space_delete_approved", "Approved"
		if !approve {
			action, verb = "disks.space_delete_denied", "Denied"
		}
		a.auditAsset(r, AuditEvent{
			Action: action, Severity: "notice", ActorEmail: sess.Email, Target: run.AssetHostname,
			Detail: fmt.Sprintf("%s the request to %s on %s, asked by %s.", verb, run.Summary, run.AssetHostname,
				run.RequestedBy),
		})
		a.closeAlerts(r.Context(), spaceRunSubject(run.ID), verb+" by "+sess.Email)
		writeJSON(w, http.StatusOK, run)
	}
}

func (a *API) postSpaceRunCancel(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "taking back deletions", "admin", "owner") {
		return
	}
	run, err := a.store.CancelSpaceRun(r.Context(), r.PathValue("id"), sess.Email)
	if err != nil {
		a.failSpaceRun(w, err)
		return
	}
	a.auditAsset(r, AuditEvent{
		Action: "disks.space_delete_cancelled", Severity: "notice", ActorEmail: sess.Email, Target: run.AssetHostname,
		Detail: fmt.Sprintf("Took back the request to %s on %s before it started.", run.Summary, run.AssetHostname),
	})
	a.closeAlerts(r.Context(), spaceRunSubject(run.ID), "Taken back by "+sess.Email)
	writeJSON(w, http.StatusOK, run)
}
