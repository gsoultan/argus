package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/auth"
)

// Sign-in for accounts Argus holds itself.
//
// Two steps when a second factor is enrolled: the password proves what someone
// knows, and only then does the console learn that a code is owed. The
// intermediate state is a signed, short-lived token rather than a server-side
// record, so a half-finished sign-in costs nothing to keep and expires whether
// or not the browser comes back.
//
// Every outcome is audited. A refused password is the event that matters most
// -- one is a typo, forty is an attack -- and it is the one an investigator
// will look for.

// mfaChallengeTTL is how long a password remains sufficient to present a code.
//
// Long enough to open an authenticator app and read one, short enough that a
// token captured from a log is worthless by the time anyone finds it.
const mfaChallengeTTL = 5 * time.Minute

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// handlePasswordLogin verifies an email and password.
func (a *API) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	if a.signer == nil {
		writeErr(w, http.StatusNotImplemented,
			"this control plane has no signing secret, so it cannot issue a session")
		return
	}
	var in loginRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	in.Email = strings.TrimSpace(in.Email)
	if in.Email == "" || in.Password == "" {
		writeErr(w, http.StatusBadRequest, "email and password are required")
		return
	}

	// Many addresses guessing at one account. A browser that has signed in
	// to it before is let through to the password check, so tripping this
	// from outside does not lock the account holder out.
	known := a.knownDevice(r, in.Email)
	if exhausted, retry := a.accountPasswordsExhausted(in.Email); exhausted && !known {
		a.auditAuth(r, "auth.password_throttled", "warning", in.Email,
			"A password sign-in from an unrecognised browser was refused without checking, "+
				"because this account has had too many wrong passwords recently.")
		a.refuse(w, r, a.clientAddr(r), retry, "too many failed sign-ins for this account; "+
			"try again later, or from a browser that has signed in before")
		return
	}

	acct, signedInto, err := a.authenticateAnywhere(r, in.Email, in.Password)
	if err == nil {
		// From here the request is the organization the password opened:
		// its signer, its cookie, its audit chain.
		r = r.WithContext(signedInto)
	}
	if err != nil {
		// Deliberately the same message whatever went wrong. Telling someone
		// the address exists but the password is wrong hands them half the
		// answer, and hands a scanner the user list.
		a.log.Warn("password sign-in refused", "email", in.Email,
			"client", a.clientAddr(r))
		a.RecordAuthFailure(r)
		if !known {
			a.recordAccountFailure(r, in.Email, false)
		}
		a.auditAuth(r, "auth.password_failed", "warning", in.Email,
			"A password sign-in was refused.")
		writeErr(w, http.StatusUnauthorized, "invalid email or password")
		return
	}

	// A temporary password that was not used in time is refused. Said
	// plainly: whoever typed it knew it, so this reveals nothing, and the
	// remedy -- ask for a new one -- is not "check your password".
	if acct.PasswordChangeRequired && acct.PasswordExpired(time.Now()) {
		a.auditAuth(r, "auth.temporary_password_expired", "notice", acct.Email,
			"A sign-in with an expired temporary password was refused.")
		writeErr(w, http.StatusUnauthorized,
			"your temporary password has expired; ask an administrator to send you a new one")
		return
	}

	// The password was right. If a second factor is enrolled it is owed now,
	// and the account is not signed in until it is presented.
	if acct.MFAEnrolled {
		challenge, err := a.signerFor(r).IssueMFAChallenge(acct.Email, mfaChallengeTTL)
		if err != nil {
			a.fail(w, "issue challenge", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"mfaRequired": true,
			"challenge":   challenge,
		})
		return
	}

	a.completeSignIn(w, r, auth.Session{
		Email: acct.Email, Name: acct.DisplayName, Role: acct.Role,
	}, "password")
}

// authenticateAnywhere checks a password and says which organization it
// signs in to.
//
// A sign-in that named its organization (the X-Argus-Org header, which the
// console no longer sends but an older one or a script may) is checked
// there and nowhere else, as it always was. One that named none is placed
// by the address (sign_in_org.go): each identity using it is tried, in
// order, until a password matches. An address in no organization is
// checked against the request's own, so it costs one argon2 verification
// and is refused like any other.
func (a *API) authenticateAnywhere(r *http.Request, email, password string) (*Account, context.Context, error) {
	ctx := r.Context()
	if a.store == nil || r.Header.Get(OrgHeader) != "" {
		acct, err := a.store.Authenticate(ctx, email, password)
		return acct, ctx, err
	}
	// A cookie, from a session that ended while a page was open, put the
	// request in its organization; landing there again is preferred.
	var prefer *Tenant
	if _, err := r.Cookie(auth.SessionCookieName); err == nil {
		prefer = TenantOf(ctx)
	}
	targets, err := a.store.SignInTenants(ctx, email, prefer)
	if err != nil {
		a.log.Warn("sign-in: could not find the address's organizations; checking the request's own",
			"error", err)
		targets = nil
	}
	if len(targets) == 0 {
		acct, err := a.store.Authenticate(ctx, email, password)
		return acct, ctx, err
	}
	err = ErrNoAccount
	for _, t := range targets {
		tctx := WithTenant(ctx, t)
		var acct *Account
		if acct, err = a.store.Authenticate(tctx, email, password); err == nil {
			return acct, tctx, nil
		}
	}
	return nil, ctx, err
}

type mfaRequest struct {
	Challenge string `json:"challenge"`
	Code      string `json:"code"`
	// Recovery is set when the code is one of the printed single-use codes
	// rather than one from an authenticator app.
	Recovery bool `json:"recovery"`
}

// handleMFAVerify completes a sign-in that owed a second factor.
func (a *API) handleMFAVerify(w http.ResponseWriter, r *http.Request) {
	if a.signer == nil {
		writeErr(w, http.StatusNotImplemented, "no signing secret configured")
		return
	}
	var in mfaRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}

	email, err := a.signerFor(r).RedeemMFAChallenge(in.Challenge)
	if err != nil {
		a.RecordAuthFailure(r)
		// Expired is worth saying, because the remedy differs: start again
		// rather than check the code.
		writeErr(w, http.StatusUnauthorized,
			"this sign-in expired or is not valid; start again")
		return
	}

	// The second factor and the recovery codes live where the password does:
	// at home, for a person shared in from another organization.
	acct, hctx, err := a.store.Credentials(r.Context(), email)
	if err != nil || acct.Disabled {
		a.RecordAuthFailure(r)
		writeErr(w, http.StatusUnauthorized, "invalid email or password")
		return
	}
	// Six digits is a million guesses, and the challenge can be reused for
	// five minutes from any address. Counted per account, without exemption:
	// only someone who has the password gets here.
	if exhausted, retry := a.accountCodesExhausted(acct.Email); exhausted {
		a.refuse(w, r, a.clientAddr(r), retry,
			"too many wrong codes for this account; wait, then sign in again")
		return
	}

	verified := false
	switch {
	case in.Recovery:
		ok, err := a.store.ConsumeRecoveryCode(hctx, acct.ID, in.Code)
		if err != nil {
			a.fail(w, "consume recovery code", err)
			return
		}
		verified = ok
		if ok {
			left, _ := a.store.RemainingRecoveryCodes(hctx, acct.ID)
			// A recovery code means the usual second factor was unavailable,
			// which is either a lost device or somebody else's sign-in.
			detail := "Signed in with a single-use recovery code. " +
				itoa(left) + " remain. If this was not the account holder, " +
				"treat the account as compromised."
			a.auditAuth(r, "auth.recovery_code_used", "warning", acct.Email, detail)
			if !a.signInAlertsTellAdmins() {
				// Otherwise the sign-in alert says so, at more length.
				a.Alerts.SecurityEvent("Argus: "+acct.Email+" signed in with a recovery code", detail)
			}
		}
	default:
		// Spent as it is checked: the same code cannot sign in twice, even
		// inside the minute and a half it would otherwise stay valid.
		ok, err := a.store.ConsumeTOTP(hctx, acct, in.Code, time.Now())
		if err != nil {
			a.fail(w, "check code", err)
			return
		}
		verified = ok
	}

	if !verified {
		a.log.Warn("second factor refused", "email", acct.Email, "client", a.clientAddr(r))
		a.RecordAuthFailure(r)
		a.recordAccountFailure(r, acct.Email, true)
		a.auditAuth(r, "auth.mfa_failed", "warning", acct.Email,
			"A second factor was refused after a correct password.")
		writeErr(w, http.StatusUnauthorized, "that code is not correct")
		return
	}

	how := "password+mfa"
	if in.Recovery {
		how = "password+recovery"
	}
	a.completeSignIn(w, r, auth.Session{
		Email: acct.Email, Name: acct.DisplayName, Role: acct.Role,
	}, how)
}

// completeSignIn issues the session cookie and records the event.
func (a *API) completeSignIn(w http.ResponseWriter, r *http.Request, sess auth.Session, how string) {
	// The cookie works from this browser only; see session_binding.go.
	sess.Browser = browserFamily(r)
	token, err := a.signerFor(r).IssueSession(sess, a.sessionTTL())
	if err != nil {
		a.fail(w, "issue session", err)
		return
	}
	auth.SetCookie(w, auth.SessionCookieName, token, a.sessionTTL(), a.secureCookies)
	a.announceSignIn(r, sess, how)

	_, _ = a.store.db(r.Context()).Exec(r.Context(),
		`UPDATE users SET last_seen_at = now() WHERE lower(email) = lower($1)`, sess.Email)

	a.auditAuth(r, "auth.login", "info", sess.Email,
		"Signed in via "+how+" as role "+sess.Role+".")
	a.RecordAuthSuccess(r)
	a.clearAccountFailures(sess.Email)
	a.rememberDevice(w, r, sess.Email)
	a.log.Info("user signed in", "email", sess.Email, "role", sess.Role, "method", how)

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"email":         sess.Email,
		"displayName":   sess.Name,
		"role":          sess.Role,
	})
}

/* ── Enrolment ───────────────────────────────────────────────────────────── */

// handleMFABegin starts enrolment for the signed-in account.
//
// Proof of the account is required, not only a session: the password, and the
// current second factor when there is one. Otherwise a stolen cookie or an
// unlocked laptop could replace the account's authenticator with the
// attacker's and keep the account after the session ends. The second factor
// in use stays in force until the new one is confirmed.
func (a *API) handleMFABegin(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
		Recovery bool   `json:"recovery"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	if exhausted, retry := a.accountCodesExhausted(sess.Email); exhausted {
		a.refuse(w, r, a.clientAddr(r), retry, "too many wrong attempts for this account; wait and try again")
		return
	}
	acct, err := a.store.Authenticate(r.Context(), sess.Email, in.Password)
	if err != nil {
		a.RecordAuthFailure(r)
		a.recordAccountFailure(r, sess.Email, true)
		a.auditAuth(r, "auth.mfa_enrol_refused", "warning", sess.Email,
			"Setting up a second factor was refused: the password was not correct.")
		writeErr(w, http.StatusUnauthorized, "your password is not correct")
		return
	}
	if acct.MFAEnrolled {
		// The codes live where the password does: at home, for a person
		// shared in from another organization.
		hctx, err := a.store.homeContext(r.Context(), sess.Email)
		if err != nil {
			a.fail(w, "check code", err)
			return
		}
		var proved bool
		if in.Recovery {
			proved, err = a.store.ConsumeRecoveryCode(hctx, acct.ID, in.Code)
		} else {
			proved, err = a.store.ConsumeTOTP(hctx, acct, in.Code, time.Now())
		}
		if err != nil {
			a.fail(w, "check code", err)
			return
		}
		if !proved {
			a.RecordAuthFailure(r)
			a.recordAccountFailure(r, sess.Email, true)
			a.auditAuth(r, "auth.mfa_enrol_refused", "warning", sess.Email,
				"Replacing the second factor was refused: the current code was not correct.")
			writeErr(w, http.StatusUnauthorized,
				"enter a code from your current authenticator, or a recovery code")
			return
		}
	}
	secret, err := a.store.BeginMFAEnrolment(r.Context(), sess.Email)
	if err != nil {
		a.fail(w, "begin enrolment", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"secret": secret,
		"uri":    auth.TOTPEnrolmentURI("Argus", sess.Email, secret),
	})
}

// handleMFAConfirm proves the app holds the same secret, then issues recovery
// codes. They are shown exactly once, because they are stored only as digests.
func (a *API) handleMFAConfirm(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	if exhausted, retry := a.accountCodesExhausted(sess.Email); exhausted {
		a.refuse(w, r, a.clientAddr(r), retry, "too many wrong codes for this account; wait and try again")
		return
	}
	recovery, err := a.store.ConfirmMFAEnrolment(r.Context(), sess.Email, in.Code)
	if err != nil {
		a.recordAccountFailure(r, sess.Email, true)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.auditAuth(r, "auth.mfa_enrolled", "notice", sess.Email,
		"Enrolled a second factor and was issued "+itoa(len(recovery))+" recovery codes. "+
			"Every other session for this account was signed out.")
	// Confirming signed the account out everywhere, this browser included;
	// it proved both factors just now, so it gets a fresh session.
	a.reissue(w, r, sess)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": recovery})
}

// handleChangePassword lets the signed-in account replace its own password.
func (a *API) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	// The current password is required even though the session is already
	// authenticated: a borrowed, unlocked laptop must not be enough to lock the
	// owner out of their own account.
	if exhausted, retry := a.accountPasswordsExhausted(sess.Email); exhausted {
		a.refuse(w, r, a.clientAddr(r), retry, "too many wrong passwords for this account; wait and try again")
		return
	}
	acct, err := a.store.Authenticate(r.Context(), sess.Email, in.Current)
	if err != nil {
		a.RecordAuthFailure(r)
		a.recordAccountFailure(r, sess.Email, false)
		writeErr(w, http.StatusUnauthorized, "your current password is not correct")
		return
	}
	if in.New == in.Current {
		writeErr(w, http.StatusBadRequest, "choose a password different from the current one")
		return
	}
	if err := checkNewPassword(in.New, acct.Email, acct.DisplayName); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.SetPassword(r.Context(), sess.Email, in.New); err != nil {
		if errors.Is(err, ErrNoAccount) {
			writeErr(w, http.StatusNotFound, "no such account")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	detail := "Changed their own password. Every other session for this account was signed out."
	if acct.PasswordChangeRequired {
		detail = "Replaced their temporary password with one of their own. " +
			"Every other session for this account was signed out."
	}
	a.auditAuth(r, "auth.password_changed", "notice", sess.Email, detail)
	a.reissue(w, r, sess)
	writeJSON(w, http.StatusOK, map[string]string{"status": "password changed"})
}

// handleRevokeSessions signs the caller out everywhere, this browser included.
//
// For "I signed in on a machine I no longer trust" and "my cookie may have
// been copied": every session issued before now stops working.
func (a *API) handleRevokeSessions(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := a.store.RevokeAllSessions(r.Context(), sess.Email); err != nil {
		a.fail(w, "revoke sessions", err)
		return
	}
	a.auditAuth(r, "auth.sessions_revoked", "notice", sess.Email,
		"Signed out of every browser and device.")
	auth.ClearCookie(w, auth.SessionCookieName, a.secureCookies)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed out everywhere"})
}

// reissue gives the caller a fresh cookie after their own action revoked every
// session issued before it. Same identity, new id and issue time.
func (a *API) reissue(w http.ResponseWriter, r *http.Request, sess auth.Session) {
	sess.ID = ""
	sess.Browser = browserFamily(r)
	token, err := a.signerFor(r).IssueSession(sess, a.sessionTTL())
	if err != nil {
		a.log.Error("could not reissue a session", "error", err)
		return
	}
	auth.SetCookie(w, auth.SessionCookieName, token, a.sessionTTL(), a.secureCookies)
}

/* ── Helpers ─────────────────────────────────────────────────────────────── */

func (a *API) auditAuth(r *http.Request, action, severity, actor, detail string) {
	if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
		Action: action, Severity: severity, ActorEmail: actor,
		Target: "console", Detail: detail,
	}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
