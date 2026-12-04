package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/auth"
	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
Changing a Linux server's own hostname from its Settings tab.

	POST /api/v1/assets/{id}/hostname/plan   admins and owners: what would change
	POST /api/v1/assets/{id}/hostname        admins and owners, audited: change it

The agent does the work on the server (agent/hostname.go): hostnamectl,
/etc/hosts, a cloud-init drop-in. It keeps reporting under the name it was
enrolled as, so its credential, tunnel and grants are untouched. The
control plane then renames the server in Argus the way an edit does
(updateAsset), which keeps the agent's name in agent_hostname and moves
open access requests to the new name, unless the person asked to keep the
Argus name. Both outcomes are reported, and audited, separately: a server
renamed on the machine but not in Argus says exactly that.
*/

// hostnameWait bounds one question to an agent, its helper included.
const hostnameWait = 60 * time.Second

// hostnameRequest is what the console sends.
type hostnameRequest struct {
	Name string `json:"name"`
	// Expect is the server's hostname as the plan showed it; set only.
	Expect string `json:"expect"`
	// KeepArgusName leaves the server's name in Argus as it is.
	KeepArgusName bool `json:"keepArgusName"`
}

// HostnameAnswer is what the console gets, for a plan and for a change.
type HostnameAnswer struct {
	// State is ok, offline, unsupported or failed.
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Server is what the agent found and did, or would do.
	Server tunnel.HostnameResult `json:"server"`
	// ArgusName is the server's name in Argus afterwards, when it is
	// renamed there too; ArgusTaken says why it cannot be, if it cannot.
	ArgusName  string `json:"argusName"`
	ArgusTaken string `json:"argusTaken,omitempty"`
	// AgentName is the name the agent goes on reporting under.
	AgentName string `json:"agentName"`
	// AliasCleared is the alias that is dropped because it only repeated
	// the old name.
	AliasCleared string `json:"aliasCleared,omitempty"`
	// ArgusError is why renaming the server in Argus failed after the
	// server itself was renamed.
	ArgusError string `json:"argusError,omitempty"`
	// Asset is the server as Argus holds it after a change.
	Asset *Asset `json:"asset,omitempty"`
}

func (a *API) registerHostnameRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/assets/{id}/hostname/plan", a.postHostnamePlan)
	mux.HandleFunc("POST /api/v1/assets/{id}/hostname", a.postHostname)
}

// hostnameRefusal says why a server's hostname is not changed from the
// console, or "" when it may be.
func hostnameRefusal(asset Asset) string {
	switch {
	case asset.Kind == "android":
		return "a device has no hostname to change"
	case isWindowsAsset(asset):
		return "the hostname is changed from the console on Linux servers only"
	case asset.ControlHost:
		return "argus-control runs on this server and finds its own agent by its hostname; " +
			"rename it at its shell with hostnamectl, then restart argus-control"
	}
	return ""
}

// hostnameAsset reads the request and the asset and checks the person may
// change it, answering the request itself when not.
func (a *API) hostnameAsset(w http.ResponseWriter, r *http.Request) (auth.Session, Asset, hostnameRequest, string, bool) {
	var req hostnameRequest
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return sess, Asset{}, req, "", false
	}
	if !a.privileged(w, sess, "changing a server's hostname", "admin", "owner") {
		return sess, Asset{}, req, "", false
	}
	asset, err := a.store.AssetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failAsset(w, "asset", err)
		return sess, asset, req, "", false
	}
	if why := hostnameRefusal(asset); why != "" {
		writeErr(w, http.StatusConflict, why)
		return sess, asset, req, "", false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return sess, asset, req, "", false
	}
	req.Name = strings.TrimSpace(req.Name)
	if err := tunnel.ValidHostname(req.Name); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return sess, asset, req, "", false
	}
	agent, err := a.store.AgentHostname(r.Context(), asset.Hostname)
	if err != nil {
		a.fail(w, "hostname", err)
		return sess, asset, req, "", false
	}
	return sess, asset, req, agent, true
}

// POST /api/v1/assets/{id}/hostname/plan
func (a *API) postHostnamePlan(w http.ResponseWriter, r *http.Request) {
	sess, asset, req, agent, ok := a.hostnameAsset(w, r)
	if !ok {
		return
	}
	res, state, msg := a.askHostname(r.Context(), sess.Email, agent,
		tunnel.GrantHostname{Op: tunnel.HostnamePlan, Name: req.Name})
	ans := HostnameAnswer{State: state, Error: msg, Server: res, AgentName: agent}
	if state == "ok" {
		ans.ArgusName = argusNameAfter(asset.Hostname, res.Before, req.Name)
		ans.AliasCleared = aliasAfterRename(asset, res.Before)
		if !strings.EqualFold(ans.ArgusName, asset.Hostname) {
			taken, err := a.store.hostnameUsedElsewhere(r.Context(), ans.ArgusName, asset.ID)
			if err != nil {
				a.fail(w, "hostname", err)
				return
			}
			ans.ArgusTaken = taken
		}
	}
	writeJSON(w, http.StatusOK, ans)
}

// POST /api/v1/assets/{id}/hostname
func (a *API) postHostname(w http.ResponseWriter, r *http.Request) {
	sess, asset, req, agent, ok := a.hostnameAsset(w, r)
	if !ok {
		return
	}
	q := tunnel.GrantHostname{Op: tunnel.HostnameSet, Name: req.Name, Expect: strings.ToLower(strings.TrimSpace(req.Expect))}
	if err := q.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	argusName := argusNameAfter(asset.Hostname, q.Expect, req.Name)
	renameInArgus := !req.KeepArgusName && !strings.EqualFold(argusName, asset.Hostname)
	if renameInArgus {
		// Refused before the server is touched: a server renamed on the
		// machine and then not in Argus is a half-done change.
		taken, err := a.store.hostnameUsedElsewhere(r.Context(), argusName, asset.ID)
		if err != nil {
			a.fail(w, "hostname", err)
			return
		}
		if taken != "" {
			writeErr(w, http.StatusConflict, taken+". Nothing was changed on the server; "+
				"pick another name, or keep the name in Argus as it is")
			return
		}
	}

	res, state, msg := a.askHostname(r.Context(), sess.Email, agent, q)
	ans := HostnameAnswer{State: state, Error: msg, Server: res, AgentName: agent, ArgusName: asset.Hostname}
	if state != "ok" {
		a.auditAsset(r, AuditEvent{
			Action:     "asset.hostname_change_failed",
			Severity:   "notice",
			ActorEmail: sess.Email,
			Target:     asset.Hostname,
			Detail:     "Asked to change the hostname of " + asset.Hostname + " to " + req.Name + "; " + failedHostname(res, msg),
		})
		writeJSON(w, http.StatusOK, ans)
		return
	}

	detail := "Changed the hostname of " + asset.Hostname + " on the server from " + res.Before +
		" to " + res.After + " (" + res.Tool + "). " + hostnameWork(res)
	if res.Warning != "" {
		detail += " But " + res.Warning + "."
	}
	if renameInArgus {
		renamed, cleared, rename, err := a.renameAfterHostname(r.Context(), asset, argusName, res.Before)
		switch {
		case err != nil:
			ans.ArgusError = argusRenameError(err)
			detail += " Renaming it in Argus to " + argusName + " failed (" + ans.ArgusError +
				"); it is still " + asset.Hostname + " here."
		default:
			ans.Asset, ans.ArgusName, ans.AliasCleared = &renamed, renamed.Hostname, cleared
			detail += " Renamed it in Argus from " + asset.Hostname + " to " + renamed.Hostname + "."
			if rename.Agent != "" {
				detail += " Its agent still goes by " + rename.Agent + ", and is reached under that name."
			}
			if rename.Requests > 0 {
				detail += fmt.Sprintf(" %d open access request(s) now name %s.", rename.Requests, renamed.Hostname)
			}
			if cleared != "" {
				detail += " Removed its alias " + fmt.Sprintf("%q", cleared) + ", which only repeated the old name."
			}
		}
	} else {
		detail += " Its name in Argus stays " + asset.Hostname + "."
	}
	target := asset.Hostname
	if ans.Asset != nil {
		target = ans.Asset.Hostname
	}
	a.auditAsset(r, AuditEvent{
		Action:     "asset.hostname_changed",
		Severity:   "warning",
		ActorEmail: sess.Email,
		Target:     target,
		Detail:     detail,
	})
	a.log.Warn("server hostname changed", "asset", asset.Hostname, "from", res.Before, "to", res.After,
		"argus_name", ans.ArgusName, "actor", sess.Email)
	writeJSON(w, http.StatusOK, ans)
}

// renameAfterHostname renames the server in Argus as an edit would, so the
// agent's name, open access requests and the uniqueness rules are handled
// in one place.
func (a *API) renameAfterHostname(ctx context.Context, asset Asset, argusName, osBefore string) (
	Asset, string, AssetRename, error) {
	in := assetInputOf(asset)
	in.Hostname = argusName
	cleared := aliasAfterRename(asset, osBefore)
	if cleared != "" {
		in.Alias = ""
	}
	renamed, rename, err := a.store.updateAsset(ctx, asset.ID, in)
	return renamed, cleared, rename, err
}

func argusRenameError(err error) string {
	var invalid ErrInvalidAsset
	if errors.As(err, &invalid) {
		return invalid.Reason
	}
	return "the database did not take the change"
}

// assetInputOf is the edit that leaves asset as it is.
func assetInputOf(asset Asset) AssetInput {
	return AssetInput{
		Hostname: asset.Hostname, Alias: asset.Alias, Address: asset.Address, Port: asset.Port,
		Protocol: asset.Protocol, OS: asset.OS, Tags: asset.Tags, GroupName: asset.GroupName,
		Principals: asset.Principals, CredentialMode: asset.CredentialMode,
		CredentialRef: asset.CredentialRef, Domain: asset.Domain, DesktopMode: asset.DesktopMode,
		Kind: asset.Kind, ControlMode: asset.ControlMode, ControlNeedsApproval: asset.ControlNeedsApproval,
		ConnectAsk: asset.ConnectAsk, RotationIntervalDays: asset.RotationIntervalDays,
	}
}

// argusNameAfter is the server's name in Argus once the server is called
// name. Argus often holds the full name of a server that calls itself by
// its short one, or the other way round; the new name keeps that shape, so
// web-01.corp.example in Argus, web-01 on the server, renamed to web-02,
// becomes web-02.corp.example. A name unrelated to the old one is replaced.
func argusNameAfter(argus, osBefore, name string) string {
	argus, osBefore = strings.ToLower(argus), strings.ToLower(osBefore)
	switch {
	case osBefore == "" || argus == osBefore:
		return name
	case !strings.Contains(name, ".") && strings.HasPrefix(argus, osBefore+"."):
		return name + argus[len(osBefore):]
	case strings.Contains(osBefore, ".") && argus == tunnel.ShortHostname(osBefore):
		return tunnel.ShortHostname(name)
	}
	return name
}

// aliasAfterRename is the alias a rename drops, or "": an alias that only
// repeated the old name would otherwise go on showing it in place of the
// new one. An alias someone chose, like "Payments primary", stays.
func aliasAfterRename(asset Asset, osBefore string) string {
	if asset.Alias == "" {
		return ""
	}
	for _, old := range []string{asset.Hostname, tunnel.ShortHostname(asset.Hostname), osBefore, tunnel.ShortHostname(osBefore)} {
		if old != "" && strings.EqualFold(strings.TrimSpace(asset.Alias), old) {
			return asset.Alias
		}
	}
	return ""
}

// hostnameWork says, for the audit entry, what was changed beside the name.
func hostnameWork(res tunnel.HostnameResult) string {
	var b strings.Builder
	switch n := len(res.Hosts); n {
	case 0:
		b.WriteString("/etc/hosts needed no change.")
	case 1:
		b.WriteString("/etc/hosts: one line changed.")
	default:
		fmt.Fprintf(&b, "/etc/hosts: %d lines changed.", n)
	}
	for _, l := range res.Hosts {
		if l.Before == "" {
			fmt.Fprintf(&b, " Added %q.", l.After)
		} else {
			fmt.Fprintf(&b, " %q became %q.", l.Before, l.After)
		}
	}
	if res.CloudInit != "" {
		b.WriteString(" Wrote " + res.CloudInit + " so cloud-init keeps the name on reboot.")
	}
	return b.String()
}

func failedHostname(res tunnel.HostnameResult, msg string) string {
	if res.Before != "" {
		return "it is still " + res.Before + ": " + msg
	}
	return "nothing was changed: " + msg
}

// hostnameUsedElsewhere says why name cannot be another server's name in
// Argus, or "" when it can: it names another server, or one removed from
// Argus whose recordings go by it.
func (s *Store) hostnameUsedElsewhere(ctx context.Context, name, id string) (string, error) {
	var archived bool
	err := s.db(ctx).QueryRow(ctx, `
		SELECT archived_at IS NOT NULL FROM assets
		 WHERE hostname = lower($1) AND id <> $2::uuid
		 LIMIT 1`, name, id).Scan(&archived)
	switch {
	case errors.Is(err, caduceus.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case archived:
		return name + " was the name of a server removed from Argus, and its recordings " +
			"and activity still go by it", nil
	}
	return "another server in Argus is called " + name, nil
}

// askHostname puts one question to a host's agent. state is ok, offline,
// unsupported or failed, with why in msg.
func (a *API) askHostname(ctx context.Context, actor, hostname string, q tunnel.GrantHostname) (
	tunnel.HostnameResult, string, string) {
	var res tunnel.HostnameResult
	if a.Tunnels == nil || a.Tunnels.GrantKey == nil {
		return res, "failed", "this control plane cannot reach agents: set signing_secret"
	}
	if err := q.Validate(); err != nil {
		return res, "failed", err.Error()
	}
	g := tunnel.NewGrant(actor, hostname, "hostname", "")
	g.Service = tunnel.HostnameService
	g.Hostname = &q
	tok, err := tunnel.SignGrant(a.Tunnels.grantKeyFor(ctx), g)
	if err != nil {
		return res, "failed", err.Error()
	}
	octx, cancel := context.WithTimeout(ctx, hostnameWait)
	defer cancel()
	st, open, err := a.Tunnels.OpenWith(octx, hostname, tunnel.Header{Service: tunnel.HostnameService, Grant: tok})
	switch {
	case errors.Is(err, ErrNoTunnel):
		return res, "offline", "the agent on " + hostname + " is not connected"
	case tunnel.IsRefused(err) && strings.Contains(open.Error, "unknown service"):
		return res, "unsupported", "the agent on " + hostname + " is too old to change the hostname; " +
			"update it from the server's Agent tab"
	case tunnel.IsRefused(err):
		return res, "failed", open.Error
	case err != nil:
		return res, "failed", agentUnreachable(hostname, err)
	}
	defer st.Close()
	go func() {
		<-octx.Done()
		_ = st.Close()
	}()
	fr := tunnel.NewFrameReader(st)
	for {
		typ, p, err := fr.Next()
		if err != nil {
			if octx.Err() != nil {
				return res, "failed", "the agent on " + hostname + " did not answer in time; " +
					"the hostname may or may not have changed, so look at the server before trying again"
			}
			return res, "failed", "the agent went away before it answered"
		}
		if typ != tunnel.FrameHostnameResult {
			continue
		}
		if err := json.Unmarshal(p, &res); err != nil {
			return res, "failed", "the agent's answer could not be read"
		}
		if !res.OK {
			return res, "failed", res.Error
		}
		return res, "ok", ""
	}
}
