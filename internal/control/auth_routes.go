package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/auth"
)

// SetAuth enables session signing and terminal tickets.
func (a *API) SetAuth(signer *auth.Signer, consoleURL string, secureCookies bool) {
	a.signer = signer
	a.consoleURL = consoleURL
	a.secureCookies = secureCookies
}

// authenticate resolves the caller.
//
// Order matters: a session cookie is the real credential, and static tokens are
// a development fallback that must never shadow it.
//
// The static path is disabled outright once the deployment has a real way in.
// Gating it on anything narrower was the wrong test: a deployment signing
// people in with a password and a second factor still honoured a bearer token
// from the config file, and handed it admin regardless of whose address it
// named. Every control the login page enforces was one header away from being
// skipped.
//
// StaticTokensDisabled is decided at start-up, where the deployment can be
// refused outright rather than quietly downgraded.
func (a *API) authenticate(r *http.Request) (auth.Session, bool) {
	// The cookie, verified with the key of the organization it claims (scope
	// already resolved that claim) and checked against the account: see
	// session_gate.go.
	if rs := a.sessionOf(r); rs.ok {
		return rs.sess, true
	}
	// Setup finishing in this process counts too. The check that refuses to
	// start with tokens alongside an account runs at start-up, and the account
	// the setup page just made did not exist then.
	// Static tokens are the platform's: the default organization, or Global
	// when the request names it. The account is the one there.
	if a.StaticTokensDisabled || a.setup.done.Load() ||
		(tenantIDOf(r.Context()) != DefaultTenantID && !platformScope(r.Context())) {
		return auth.Session{}, false
	}
	email, ok := a.UserTokens[bearer(r)]
	if !ok {
		return auth.Session{}, false
	}
	// The role comes from the account, not from the fact that a token was
	// presented. Minting admin for whoever holds a string made the token more
	// powerful than any account it could name.
	role := "viewer"
	if acct, err := a.store.Account(r.Context(), email); err == nil && acct.Role != "" {
		role = acct.Role
	}
	return auth.Session{Email: email, Name: email, Role: role}, true
}

func (a *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess, ok := a.authenticate(r); ok {
		// Revoked, not only cleared: a copy of this cookie taken before the
		// sign-out must stop working with it.
		if err := a.store.RevokeSession(r.Context(), sess.ID, sess.ExpiresAt); err != nil {
			a.log.Error("could not revoke a signed-out session", "error", err)
		}
		if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
			Action:     "auth.logout",
			Severity:   "info",
			ActorEmail: sess.Email,
			Target:     "console",
			Detail:     "Signed out.",
		}); err != nil {
			a.log.Error("audit append failed", "error", err)
		}
	}
	auth.ClearCookie(w, auth.SessionCookieName, a.secureCookies)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed out"})
}

// handleMe reports the current identity, and whether login is even available.
func (a *API) handleMe(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		// The console needs to know which doors exist before it can draw one.
		// passwordEnabled is what makes the sign-in form appear; without it the
		// console shows no way in at all, which is the state this product spent
		// its whole life in.
		// accountsExist distinguishes "sign in" from "nobody can yet". On a
		// fresh install the form cannot succeed, and saying so beats letting
		// someone retype a password they never set.
		//
		// "No" has to be an answer the database gave. A query that failed --
		// Postgres stopped, out of disk, out of connections, a role that lost
		// its rights -- used to read as "no accounts", so a deployment full of
		// people showed the first-run page and invited someone to start over
		// on top of it. A failure now says it is one, and is logged.
		accounts, unreadable, disabledOnly := false, false, false
		if a.signer != nil {
			var err error
			if accounts, err = a.store.AnyAccountExists(r.Context()); err != nil {
				unreadable = true
				a.log.Error("sign-in page: could not read the accounts table; "+
					"reporting the database as unreadable, not as a fresh install", "error", err)
			}
		}
		// setupAvailable sends a fresh install to /setup instead of to a
		// command, when this process is offering it. setupState also says
		// whether anyone ever had a password: if so and nobody can sign in
		// now, every account was disabled, which is not a fresh install
		// either.
		setup := false
		if a.signer != nil && !accounts && !unreadable {
			st, err := a.setupState(r.Context())
			switch {
			case err != nil:
				unreadable = true
				a.log.Error("sign-in page: could not tell whether setup is complete", "error", err)
			case st.Complete:
				disabledOnly = true
			default:
				setup = st.Available
			}
		}
		// multiOrg tells the sign-in form to ask which organization. Until
		// a second one exists nobody is asked.
		multi := false
		if a.store != nil {
			multi, _ = a.store.MultiTenant(r.Context())
		}
		body := map[string]any{
			"authenticated":   false,
			"passwordEnabled": a.signer != nil,
			"setupAvailable":  setup,
			"multiOrg":        multi,
			"org":             tenantSummary(r.Context(), TenantOf(r.Context())),
		}
		switch {
		case unreadable:
			// accountsExist is left out: the honest answer is "unknown",
			// and an older console reads a missing field as "sign in".
			body["databaseUnreadable"] = true
		case disabledOnly:
			body["accountsExist"] = false
			body["accountsDisabled"] = true
		default:
			body["accountsExist"] = accounts
		}
		writeJSON(w, http.StatusUnauthorized, body)
		return
	}
	// mfaEnrolled drives the console's prompt to set one up. Looked up rather
	// than carried in the session, so enrolling takes effect immediately
	// instead of at the next sign-in.
	// Credentials rather than Account: a person shared in from another
	// organization enrols where their password is, and this says so.
	mfa, shared, temporary := false, false, false
	var temporaryUntil *time.Time
	if acct, _, err := a.store.Credentials(r.Context(), sess.Email); err == nil {
		mfa, shared = acct.MFAEnrolled, acct.Shared()
		temporary, temporaryUntil = acct.PasswordChangeRequired, acct.PasswordExpiresAt
	}
	t := TenantOf(r.Context())
	// multiOrg, after sign-in, is what offers sharing people between
	// organizations: with one organization there is nobody to share with.
	multi, _ := a.store.MultiTenant(r.Context())
	// orgs is every organization this sign-in can switch to, this one
	// included. Listed from the index and confirmed against each
	// organization's own table; an organization the person is not in is not
	// named, however many exist.
	orgs := []map[string]any{}
	superAdmin := t != nil && t.Global
	if list, err := a.store.OrganizationsFor(r.Context(), sess.Email); err == nil {
		// signInDefault marks the organization this person chose to open
		// when they sign in (sign_in_org.go), for the menu to show.
		chosen := ""
		for i := range list {
			if list[i].Home {
				chosen, _ = a.store.SignInDefault(r.Context(), sess.Email, list[i].ID)
			}
		}
		for i := range list {
			superAdmin = superAdmin || list[i].Global
			m := tenantSummary(r.Context(), &list[i].Tenant)
			m["role"] = list[i].Role
			m["home"] = list[i].Home
			m["signInDefault"] = chosen != "" && list[i].ID == chosen
			orgs = append(orgs, m)
		}
	} else {
		a.log.Warn("organizations of signed-in account unavailable", "email", sess.Email, "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"email":         sess.Email,
		"displayName":   sess.Name,
		"role":          sess.Role,
		"expiresAt":     sess.ExpiresAt,
		"mfaEnrolled":   mfa,
		// The console shows nothing but enrolment while this is true; the
		// API refuses everything else regardless.
		"mfaSetupRequired":   !mfa && a.mfaRequiredFor(sess.Role),
		"mfaRequiredForRole": a.mfaRequiredFor(sess.Role),
		// Signed in with a temporary password: the console shows nothing
		// but "choose your password" until it is changed, and the API
		// refuses everything else.
		"passwordChangeRequired":     temporary,
		"temporaryPasswordExpiresAt": temporaryUntil,
		// Whether a person added now can be emailed their first password.
		"canEmailPeople": a.canEmailPeople(),
		"shared":         shared,
		"orgs":           orgs,
		"multiOrg":       multi,
		"org":            tenantSummary(r.Context(), t),
		// platformOwner: this session is in Global and may use the platform
		// routes. superAdmin: this person is one of Global's users, signed
		// in there or not, so the console offers Global in the menu. Said
		// here to draw the menu; the routes check it again.
		"platformOwner": platformScope(r.Context()) && managesPlatform(sess.Role),
		"superAdmin":    superAdmin,
		// seesChecks draws Monitoring in the menu: every check for the fleet
		// roles, the ones they were given for anyone else.
		"seesChecks": a.seesChecks(r, sess.Role, sess.Email),
	})
}

/* ── Terminal tickets ────────────────────────────────────────────────────── */

// handleTicket issues a single-use ticket for one terminal session.
//
// This is where authorisation happens: the console asks for permission to open
// a specific shell or desktop, the control plane decides, and the agent only
// has to verify the grant it is handed. Without it every agent would need its
// own copy of the policy, which is a second place for the rules to drift.
func (a *API) handleTicket(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var in struct {
		Target    string `json:"target"`
		Principal string `json:"principal"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Target == "" || in.Principal == "" {
		writeErr(w, http.StatusBadRequest, "target and principal are required")
		return
	}

	// An auditor may read every recording and open none. Enforced here rather
	// than in the console, because a UI that hides a button is not a control.
	if sess.Role == "auditor" {
		a.log.Warn("terminal denied by role",
			"email", sess.Email, "role", sess.Role, "target", in.Target)
		writeErr(w, http.StatusForbidden,
			"your role can review sessions but not open them")
		return
	}

	// Assignment decides who may reach a host at all.
	//
	// The principal list on an asset says which accounts Argus can broker
	// there; it never said *for whom*, so until assignments existed every
	// signed-in account could open a session on every host in the inventory by
	// naming it. Admins and owners are exempt for the same reason they are
	// exempt from the grant check below.
	if !a.assignmentPermits(w, r, sess.Role, sess.Email, in.Target, in.Principal) {
		return
	}

	// Elevated principals require a grant, so root cannot be reached by typing
	// it into a form field, and the kernel-evidence policy applies to them.
	// Decided by authorizePrincipal, which audits the decision either way:
	// "who held root on this host, and under which approval" is the question
	// an audit opens with. Admins are exempt from the grant, because someone
	// has to be able to act when the approval chain itself is broken, and the
	// exemption is written down rather than left implicit.
	if a.elevatedOn(r.Context(), in.Target, in.Principal) {
		auth, err := a.authorizePrincipal(r, sess.Email, in.Target, in.Principal)
		if err != nil {
			a.log.Error("refusing a session: elevation could not be checked",
				"email", sess.Email, "target", in.Target, "principal", in.Principal, "error", err)
			writeErr(w, http.StatusServiceUnavailable,
				"the control plane could not check your access; nothing was opened")
			return
		}
		if !auth.Allowed {
			writeErr(w, http.StatusForbidden, auth.Reason)
			return
		}
	}

	ticket, err := a.signerFor(r).IssueTicket(sess.Email, in.Target, in.Principal, a.ticketTTL())
	if err != nil {
		a.fail(w, "issue ticket", err)
		return
	}

	if _, aerr := a.store.AppendAudit(r.Context(), AuditEvent{
		Action:     "terminal.authorized",
		Severity:   "notice",
		ActorEmail: sess.Email,
		Target:     in.Target,
		Detail:     "Browser terminal authorised as " + in.Principal + ".",
	}); aerr != nil {
		a.log.Error("audit append failed", "error", aerr)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":    ticket,
		"expiresIn": int(a.ticketTTL().Seconds()),
	})
}

/* ── Helpers ─────────────────────────────────────────────────────────────── */

// isElevated lists principals that never come for free.
// ElevatedPrincipals is the one definition of "needs an approval first".
func ElevatedPrincipals() []string {
	return []string{"root", "admin", "administrator"}
}

func isElevated(principal string) bool {
	for _, e := range ElevatedPrincipals() {
		if strings.EqualFold(e, principal) {
			return true
		}
	}
	return false
}

// elevatedOn is isElevated for one target: the fixed list, plus "control"
// on a device whose settings say control needs an approval. Not being able
// to read the setting counts as needing one -- a check that fails open when
// its data source is unreachable is no check.
func (a *API) elevatedOn(ctx context.Context, target, principal string) bool {
	if isElevated(principal) {
		return true
	}
	if principal != DeviceControl {
		return false
	}
	needs, err := a.store.ControlNeedsApproval(ctx, target)
	if err != nil {
		a.log.Error("could not read whether control of the device needs an approval; treating it as needed",
			"target", target, "error", err)
		return true
	}
	return needs
}

func (a *API) sessionTTL() time.Duration {
	if a.SessionTTL > 0 {
		return a.SessionTTL
	}
	return 8 * time.Hour
}

// ticketTTL is short by design: long enough to open a WebSocket, short enough
// that a ticket leaked through a URL is worthless by the time anyone finds it.
func (a *API) ticketTTL() time.Duration {
	if a.TicketTTL > 0 {
		return a.TicketTTL
	}
	return 60 * time.Second
}

// ErrNoAuth is returned when a request carries no usable credential.
var ErrNoAuth = errors.New("not authenticated")
