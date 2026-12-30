package control

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// agentHostKey carries the hostname an agent credential is bound to.
const agentHostKey ctxKey = "argus.agent-host"

// EnrollTrust is what an agent needs to trust this control plane before it
// has anything else: a pin it checks during the one enrollment request, and
// the CA it keeps for every request after.
type EnrollTrust struct {
	// Pin returns "sha256:<hex>" of the serving certificate's public key, or ""
	// when this process does not terminate TLS itself (a proxy in front
	// presents some other key, and a pin of ours would never match).
	Pin func() (string, error)
	// CAPEM is handed to the agent on enrollment so it can verify the control
	// plane after the pin has done its one job. Public; empty when the agent
	// should use the system's trust store.
	CAPEM []byte
}

// agentHost returns the hostname of the agent credential that authenticated r,
// or "" when it was the shared reporter token.
func agentHost(r *http.Request) string {
	if v, ok := r.Context().Value(agentHostKey).(string); ok {
		return v
	}
	return ""
}

// agentReporter gates the three routes an agent reports to: session, heartbeat
// and facts. It accepts the shared reporter token exactly as reporter does, or
// a per-host agent credential.
//
// An agent credential does not also need a client certificate. The certificate
// is there so a leaked shared token is not enough on its own; a per-host
// credential already names one host, can only speak for it, and is revoked on
// its own -- the property the certificate was standing in for. Requiring both
// would make enrolling a host a certificate-issuing exercise again, which is
// the step this exists to remove. A certificate that is offered is still
// verified by the TLS layer.
func (a *API) agentReporter(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	shared := a.reporter(next)
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if !strings.HasPrefix(tok, agentCredentialPrefix) {
			shared(w, r)
			return
		}
		host, ok := a.lookupAgentCredential(r.Context(), tok)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !a.admitMachine(r, hashSecret(tok), host, r.Header.Get(tunnel.MachineHeader)) {
			writeErr(w, http.StatusForbidden, copiedCredential(host))
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), agentHostKey, host)))
	}
}

// lookupAgentCredential resolves a credential to its host, through the cache.
func (a *API) lookupAgentCredential(ctx context.Context, tok string) (string, bool) {
	hash := hashSecret(tok)
	now := time.Now()
	tenant := tenantIDOf(ctx)
	if e, ok := a.agentCreds.get(hash, now); ok && e.tenant == tenant {
		return e.hostname, true
	}
	// Looked up in the organization's own tables, which the credential's
	// prefix chose and scope resolved; a credential can only ever be found
	// where it was minted.
	id, host, err := a.store.agentCredentialHost(ctx, hash)
	if err != nil {
		// Unknown, revoked, or the database is unreachable. All three refuse:
		// a reporter that cannot be identified does not get to write evidence.
		return "", false
	}
	a.agentCreds.put(hash, agentCredEntry{id: id, hostname: host, tenant: tenant, checked: now})
	return host, true
}

// mayReportFor refuses a report an agent credential makes about another host.
// The shared token may still report for any host; that is what gateways do.
func (a *API) mayReportFor(w http.ResponseWriter, r *http.Request, hostname string) bool {
	bound := agentHost(r)
	if bound == "" || strings.EqualFold(bound, hostname) {
		return true
	}
	a.log.Warn("agent credential reported for a host it is not bound to",
		"credential_host", bound, "reported_host", hostname, "remote", a.clientAddr(r))
	writeErr(w, http.StatusForbidden,
		"this agent is enrolled as "+bound+" and may only report for that host")
	return false
}

/* ── Console: minting, listing, revoking ─────────────────────────────────── */

// postEnrollToken mints a token for one agent install. Admin or owner.
func (a *API) postEnrollToken(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "adding a server requires the admin or owner role")
		return
	}
	var in struct {
		Hostname   string `json:"hostname"`
		TTLMinutes int    `json:"ttlMinutes"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	tok, err := a.store.CreateEnrollToken(r.Context(), sess.Email, in.Hostname,
		time.Duration(in.TTLMinutes)*time.Minute)
	if err != nil {
		a.fail(w, "create enrollment token", err)
		return
	}

	target, scope := tok.Hostname, "for "+tok.Hostname+" only"
	if target == "" {
		target, scope = "any host", "for any hostname"
	}
	if _, aerr := a.store.AppendAudit(r.Context(), AuditEvent{
		Action:     "agent.enroll_token.created",
		Severity:   "info",
		ActorEmail: sess.Email,
		Target:     target,
		Detail: "Made a single-use agent enrollment token " + scope + ", valid until " +
			tok.ExpiresAt.UTC().Format(time.RFC3339) + " (token " + tok.ID + ").",
	}); aerr != nil {
		a.log.Error("audit append failed", "error", aerr)
	}

	out := map[string]any{
		"id": tok.ID, "token": tok.Token, "hostname": tok.Hostname,
		"expiresAt": tok.ExpiresAt,
	}
	if a.FleetURL != "" {
		// The address the command uses, as this process has it now. The
		// console read the same setting when its page loaded, which is stale
		// after a save in Settings until the tab is reloaded.
		out["fleetUrl"] = a.FleetURL
	}
	pin, address, problem := a.enrolPin(r)
	if pin != "" {
		out["pin"] = pin
		// The same key, in the form curl's --pinnedpubkey reads, for the
		// one-line install that fetches its script from here.
		out["curlPin"] = curlPin(pin)
	}
	if problem != "" {
		// A command with a pin would fail there, and one without would
		// install an agent that cannot connect. The console says this instead.
		out["address"] = address
		out["addressProblem"] = problem
	}
	writeJSON(w, http.StatusOK, out)
}

// getAgentCredentials lists enrolled agents. Admin or owner: it is a list of
// every host able to write evidence.
func (a *API) getAgentCredentials(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "listing enrolled agents requires the admin or owner role")
		return
	}
	creds, err := a.store.AgentCredentials(r.Context())
	if err != nil {
		a.fail(w, "list agent credentials", err)
		return
	}
	writeJSON(w, http.StatusOK, creds)
}

// postRevokeAgent withdraws one agent's credential. Its reports stop being
// accepted; nothing it reported before is touched.
func (a *API) postRevokeAgent(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "revoking an agent requires the admin or owner role")
		return
	}
	id := r.PathValue("id")
	hostname, err := a.store.RevokeAgentCredential(r.Context(), id, sess.Email)
	if errors.Is(err, ErrAgentCredentialNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "revoke agent credential", err)
		return
	}
	a.agentCreds.forget(id)
	if a.Tunnels != nil {
		a.Tunnels.Revoked(r.Context(), id)
	}

	if _, aerr := a.store.AppendAudit(r.Context(), AuditEvent{
		Action:     "agent.revoked",
		Severity:   "warn",
		ActorEmail: sess.Email,
		Target:     hostname,
		Detail: "Revoked the agent credential for " + hostname + " (" + id + "). " +
			"Its reports are refused from now on; what it reported before is unchanged.",
	}); aerr != nil {
		a.log.Error("audit append failed", "error", aerr)
	}
	a.log.Warn("agent credential revoked", "hostname", hostname, "actor", sess.Email)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "hostname": hostname, "state": "revoked"})
}

/* ── Fleet: the exchange itself ──────────────────────────────────────────── */

// postEnroll exchanges an enrollment token for a per-host credential.
//
// Unauthenticated except by the token, which is the point: the host has no
// other credential yet. Throttled as a sign-in is, and every refusal charges
// the failure budget, so the endpoint cannot be used to guess tokens even
// though 256 bits already makes that hopeless.
func (a *API) postEnroll(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		Hostname string `json:"hostname"`
		// Replaces is the credential of argus-control-host, when argus-agent
		// takes over argus-control's own server from it.
		Replaces string `json:"replaces"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// A shared reporter token pasted where an enrollment token belongs. Said
	// plainly, because the console used to tell people to paste exactly that.
	if a.ReporterToken != "" && subtle.ConstantTimeCompare(
		[]byte(in.Token), []byte(a.ReporterToken)) == 1 {
		writeErr(w, http.StatusBadRequest,
			"that is the shared reporter token, not an enrollment token; "+
				"make one under Servers > Add a server")
		return
	}

	// The token arrives in the body, where scope could not see it, so the
	// organization it names is resolved here: the token is only ever looked
	// up where it was minted.
	ctx, ok := a.scopeSecret(r.Context(), in.Token)
	if !ok {
		a.RecordAuthFailure(r)
		writeErr(w, http.StatusUnauthorized, ErrEnrollTokenInvalid.Error())
		return
	}
	r = r.WithContext(ctx)
	// A scale group's key is checked against AWS before it is taken: the
	// hostname must be that of a server AWS started in the group's Auto
	// Scaling group a short while ago (scale_floor.go).
	keyChecked := false
	if gid, err := a.store.ScaleKeyGroup(r.Context(), in.Token); err != nil {
		a.fail(w, "enroll agent", err)
		return
	} else if gid != "" {
		if err := a.checkScaleKey(r.Context(), gid, in.Hostname); err != nil {
			a.RecordAuthFailure(r)
			a.log.Warn("enrollment refused: scale group key", "hostname", in.Hostname,
				"remote", a.clientAddr(r), "reason", err.Error())
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		keyChecked = true
	}
	enr, err := a.store.EnrollChecked(r.Context(), in.Token, in.Hostname, in.Replaces, keyChecked)
	switch {
	case errors.Is(err, ErrHostAlreadyEnrolled):
		// Not charged as a failure: the token was good, and someone
		// re-installing a host should be able to revoke and retry.
		a.log.Warn("enrollment refused: host already enrolled",
			"hostname", in.Hostname, "remote", a.clientAddr(r))
		writeErr(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, ErrEnrollTokenInvalid), errors.Is(err, ErrEnrollTokenExpired),
		errors.Is(err, ErrEnrollTokenUsed), errors.Is(err, ErrEnrollTokenWrongHost):
		a.RecordAuthFailure(r)
		a.log.Warn("enrollment refused", "hostname", in.Hostname,
			"remote", a.clientAddr(r), "reason", err.Error())
		a.enrollRefused(r, in.Hostname, err)
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	case err != nil && strings.Contains(err.Error(), "hostname is required"):
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		a.fail(w, "enroll agent", err)
		return
	}
	a.RecordAuthSuccess(r)
	if enr.ReplacedID != "" {
		a.controlHostReplaced(r, in.Hostname, enr)
	}

	if enr.ControlHost {
		a.controlHostEnrolled(r, in.Hostname, enr)
	} else {
		a.agentEnrolled(r, in.Hostname, enr)
	}
	a.log.Info("agent enrolled", "hostname", in.Hostname, "credential", enr.CredentialID)

	out := map[string]any{
		"credential":   enr.Credential,
		"credentialId": enr.CredentialID,
		"hostname":     in.Hostname,
	}
	if len(a.Enroll.CAPEM) > 0 {
		out["caPem"] = string(a.Enroll.CAPEM)
	}
	writeJSON(w, http.StatusOK, out)
}

// enrollRefused tells administrators a server tried to join with a token of
// theirs that is spent, out of date or for another server.
//
// It was only a log line. The install stops, but a package that was already
// on the server, or an agent started by hand, runs on unlinked: recording
// locally, reporting nothing, in no list. The usual cause is one token used
// on two servers, or a server cloned from one that was added, and whoever
// ran it is looking in Assets for a server that will never come. An unknown
// token raises nothing: anyone can send one.
func (a *API) enrollRefused(r *http.Request, hostname string, err error) {
	why := "its token was already used to add another server"
	switch {
	case errors.Is(err, ErrEnrollTokenExpired):
		why = "its token had run out"
	case errors.Is(err, ErrEnrollTokenWrongHost):
		why = "its token was made for a different server"
	case errors.Is(err, ErrEnrollTokenInvalid):
		return
	}
	host := strings.TrimSpace(hostname)
	if len(host) > 253 {
		host = host[:253]
	}
	if host == "" {
		host = "A server"
	}
	a.alertServer(r.Context(), "", host+" could not join Argus",
		"It tried to link from "+a.clientAddr(r)+", but "+why+". A token adds one "+
			"server, once. Its agent may be running, but nothing it records reaches "+
			"Argus until it is linked: make a new token under Assets > Add a server "+
			"and run the line it gives on "+host+".")
}

// agentEnrolled is the audit entry and alert for an agent someone enrolled.
func (a *API) agentEnrolled(r *http.Request, hostname string, enr Enrollment) {
	in := struct{ Hostname string }{hostname}
	if _, aerr := a.store.AppendAudit(r.Context(), AuditEvent{
		Action:     "agent.enrolled",
		Severity:   "info",
		ActorEmail: enr.TokenCreatedBy,
		Target:     in.Hostname,
		Detail: "An agent on " + in.Hostname + " enrolled from " + a.clientAddr(r) +
			" with a token made by " + enr.TokenCreatedBy + " (token " + enr.TokenID +
			", credential " + enr.CredentialID + "). It may report only as " +
			in.Hostname + ".",
	}); aerr != nil {
		a.log.Error("audit append failed", "error", aerr)
	}
	a.alertServer(r.Context(), "", in.Hostname+" joined Argus",
		"Its agent enrolled with a token made by "+enr.TokenCreatedBy+".")
}

// postDeregister is an agent being uninstalled: it revokes its own credential
// so the server stops showing as enrolled, and says so in the audit chain.
//
// Only a per-host credential may do this, and only for itself, so the worst
// it does is what the host's root could already do by deleting the agent --
// except that this way the console is told, rather than left waiting for
// heartbeats that will never come. Who ran it is the host's claim, and the
// entry says it is.
func (a *API) postDeregister(w http.ResponseWriter, r *http.Request) {
	tok := bearer(r)
	if !strings.HasPrefix(tok, agentCredentialPrefix) {
		writeErr(w, http.StatusForbidden,
			"only an enrolled agent can deregister itself; revoke it in the console")
		return
	}
	var in struct {
		Hostname string `json:"hostname"`
		RanBy    string `json:"ran_by"`
		// SSHWays is how the server says people can still log in over plain
		// SSH now the agent is gone. Nil from an agent that did not check.
		SSHWays *[]string `json:"ssh_ways"`
	}
	if err := decodeReport(r, &in, a.log, "report/deregister"); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !a.mayReportFor(w, r, in.Hostname) {
		return
	}
	id, hostname, err := a.store.agentCredentialHost(r.Context(), hashSecret(tok))
	if err != nil {
		// Revoked between the gate and here, most likely by someone in the
		// console. Either way it is no longer live.
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	by := "agent on " + hostname
	if _, err := a.store.RevokeAgentCredential(r.Context(), id, by); err != nil {
		if errors.Is(err, ErrAgentCredentialNotFound) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		a.fail(w, "deregister agent", err)
		return
	}
	a.agentCreds.forget(id)
	if a.Tunnels != nil {
		a.Tunnels.Revoked(r.Context(), id)
	}

	ranBy := "the host did not say who ran it"
	if in.RanBy = strings.TrimSpace(in.RanBy); in.RanBy != "" {
		if len(in.RanBy) > 64 {
			in.RanBy = in.RanBy[:64]
		}
		ranBy = "the host says " + strconv.Quote(in.RanBy) + " ran it"
	}
	ssh := ""
	if in.SSHWays != nil {
		ways := *in.SSHWays
		if len(ways) > 8 {
			ways = ways[:8]
		}
		for i, w := range ways {
			if len(w) > 80 {
				ways[i] = w[:80]
			}
		}
		if len(ways) == 0 {
			ssh = " The server reports that nobody can log in to it over plain SSH: " +
				"only its own console reaches it now."
		} else {
			ssh = " The server reports plain SSH works for: " + strings.Join(ways, ", ") + "."
		}
	}
	if _, aerr := a.store.AppendAudit(r.Context(), AuditEvent{
		Action:   "agent.uninstalled",
		Severity: "warn",
		Target:   hostname,
		Detail: "The agent on " + hostname + " was uninstalled there and revoked its own " +
			"credential (" + id + "); " + ranBy + ". Sessions on " + hostname +
			" are no longer opened from the console or recorded. What it reported " +
			"before is unchanged, and its recordings stay on the host." + ssh,
	}); aerr != nil {
		a.log.Error("audit append failed", "error", aerr)
	}
	a.raiseAlert(r.Context(), ConsoleAlert{Kind: AlertServer, Severity: "warning", Audience: AudienceAdmins,
		Title: "The agent on " + hostname + " was uninstalled", Link: "/assets",
		Detail: "Sessions on " + hostname + " are no longer opened from the console or recorded."})
	a.log.Warn("agent uninstalled itself", "hostname", hostname, "credential", id)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "hostname": hostname, "state": "revoked"})
}
