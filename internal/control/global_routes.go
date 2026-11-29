package control

import (
	"errors"
	"net/http"
	"net/mail"
	"strings"

	"github.com/gsoultan/argus/internal/auth"
)

// Global › Users, and a Global user joining or leaving an organization
// (global.go). Every route is platformOwner's: signed in to Global.

func (a *API) getGlobalUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.platformOwner(w, r); !ok {
		return
	}
	list, err := a.store.GlobalUsers(r.Context())
	if err != nil {
		a.fail(w, "list Global's users", err)
		return
	}
	if list == nil {
		list = []GlobalUser{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, list)
}

func (a *API) postGlobalUser(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.platformOwner(w, r)
	if !ok {
		return
	}
	var in struct {
		Email       string `json:"email"`
		DisplayName string `json:"displayName"`
		Password    string `json:"password"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	email := normaliseEmail(in.Email)
	if addr, err := mail.ParseAddress(email); err != nil || addr.Address != email {
		writeErr(w, http.StatusBadRequest, "enter their email address, such as you@example.com")
		return
	}
	if len([]rune(in.Password)) < auth.MinPasswordLength {
		writeErr(w, http.StatusBadRequest,
			"the password must be at least "+itoa(auth.MinPasswordLength)+" characters")
		return
	}
	switch err := a.store.CreateGlobalUser(r.Context(), email, in.DisplayName, in.Password, sess.Email); {
	case errors.Is(err, ErrAccountExists):
		writeErr(w, http.StatusConflict, email+" is already one of Global's users")
		return
	case err != nil:
		a.fail(w, "add a user to Global", err)
		return
	}
	if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
		Action: "global.user_added", Severity: "notice", ActorEmail: sess.Email, Target: email,
		Detail: email + " was made one of Global's users, with a password of their own. " +
			"They manage Argus itself and are in no organization until they join one.",
	}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"email": email})
}

func (a *API) deleteGlobalUser(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.platformOwner(w, r)
	if !ok {
		return
	}
	email := normaliseEmail(r.PathValue("email"))
	if email == normaliseEmail(sess.Email) {
		writeErr(w, http.StatusBadRequest, "you cannot remove yourself; ask another of Global's users")
		return
	}
	switch err := a.store.RemoveGlobalUser(r.Context(), email, sess.Email); {
	case errors.Is(err, errGlobalLastUser):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, ErrNoAccount):
		writeErr(w, http.StatusNotFound, email+" is not one of Global's users")
		return
	case err != nil:
		a.fail(w, "remove a user from Global", err)
		return
	}
	if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
		Action: "global.user_removed", Severity: "warning", ActorEmail: sess.Email, Target: email,
		Detail: email + " was removed from Global and signed out. Their sign-in lived here, so it " +
			"no longer works in any organization either; those organizations keep their history.",
	}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": email})
}

// globalMember resolves the organization a join or leave is about. Global
// itself is not one of them.
func (a *API) globalMember(w http.ResponseWriter, r *http.Request) (*Tenant, bool) {
	t, err := a.store.TenantByID(r.Context(), r.PathValue("id"))
	if err != nil || t.Global || t.Disabled() {
		writeErr(w, http.StatusNotFound, ErrUnknownTenant.Error())
		return nil, false
	}
	if t.IsDefault() {
		t = defaultTenantFrom(t)
	}
	return t, true
}

// postGlobalJoin adds a Global user, the caller unless another is named, to
// an organization with a role. The organization's audit log says who did it.
func (a *API) postGlobalJoin(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.platformOwner(w, r)
	if !ok {
		return
	}
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target, ok := a.globalMember(w, r)
	if !ok {
		return
	}
	email := normaliseEmail(in.Email)
	if email == "" {
		email = normaliseEmail(sess.Email)
	}
	if msg, code := roleRefusal("owner", in.Role); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if ok, err := a.store.IsGlobalUser(r.Context(), email); err != nil {
		a.fail(w, "check Global's users", err)
		return
	} else if !ok {
		writeErr(w, http.StatusNotFound, email+" is not one of Global's users")
		return
	}
	acct, err := a.store.JoinOrganization(r.Context(), email, target, in.Role, sess.Email)
	switch {
	case errors.Is(err, ErrAccountExists):
		writeErr(w, http.StatusConflict, email+" is already in "+target.Name)
		return
	case errors.Is(err, ErrOwnAccountHere):
		writeErr(w, http.StatusConflict, email+" "+err.Error())
		return
	case err != nil:
		a.fail(w, "join organization", err)
		return
	}
	who := email + ", one of the users who manage Argus,"
	if email == normaliseEmail(sess.Email) {
		who += " added themselves"
	} else {
		who += " was added by " + sess.Email
	}
	if _, err := a.store.AppendAudit(WithTenant(r.Context(), target), AuditEvent{
		Action: "user.shared_in", Severity: "notice", ActorEmail: sess.Email, Target: email,
		Detail: who + " from Global with role " + in.Role + ". They sign in with their Global account; " +
			"removing them here takes them out.",
	}); err != nil {
		a.log.Error("audit append failed", "tenant", target.ID, "error", err)
	}
	if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
		Action: "global.joined", Severity: "notice", ActorEmail: sess.Email, Target: email,
		Detail: email + " joined " + target.Name + " (" + target.Slug + ") as " + in.Role + ".",
	}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"org": target.Slug, "role": acct.Role})
}

func (a *API) deleteGlobalJoin(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.platformOwner(w, r)
	if !ok {
		return
	}
	target, ok := a.globalMember(w, r)
	if !ok {
		return
	}
	email := normaliseEmail(r.PathValue("email"))
	err := a.store.LeaveOrganization(r.Context(), email, target, sess.Email)
	switch {
	case errors.Is(err, ErrNotMember):
		writeErr(w, http.StatusNotFound, email+" is not in "+target.Name+" from Global")
		return
	case errors.Is(err, ErrLastAdmin):
		writeErr(w, http.StatusConflict, "they are the last admin or owner of "+target.Name+
			"; give someone else that role there first")
		return
	case err != nil:
		a.fail(w, "leave organization", err)
		return
	}
	detail := email + ", one of the users who manage Argus, left from Global."
	if !strings.EqualFold(email, sess.Email) {
		detail = email + ", one of the users who manage Argus, was taken out from Global by " + sess.Email + "."
	}
	if _, err := a.store.AppendAudit(WithTenant(r.Context(), target), AuditEvent{
		Action: "user.disabled", Severity: "notice", ActorEmail: sess.Email, Target: email,
		Detail: detail + " Their row and history here are kept.",
	}); err != nil {
		a.log.Error("audit append failed", "tenant", target.ID, "error", err)
	}
	if _, err := a.store.AppendAudit(r.Context(), AuditEvent{
		Action: "global.left", Severity: "notice", ActorEmail: sess.Email, Target: email,
		Detail: email + " left " + target.Name + " (" + target.Slug + ").",
	}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"org": target.Slug, "left": true})
}
