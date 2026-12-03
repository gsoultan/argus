package control

import (
	"errors"
	"net/http"
	"strings"
)

// handleSignInDefault records which of their organizations the signed-in
// person opens when they sign in: {"org": "<slug>"}, or {"org": ""} to go
// back to the first one. Their own preference, about their own sign-in, so
// any role may set it; the organization must be one the menu offers them.
func (a *API) handleSignInDefault(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in struct {
		Org string `json:"org"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	t, err := a.store.SetSignInDefault(r.Context(), sess.Email, strings.ToLower(strings.TrimSpace(in.Org)))
	switch {
	case errors.Is(err, ErrNotSignInChoice), errors.Is(err, ErrNoAccount):
		writeErr(w, http.StatusNotFound, ErrNotSignInChoice.Error())
		return
	case err != nil:
		a.fail(w, "save sign-in organization", err)
		return
	}
	if t == nil {
		writeJSON(w, http.StatusOK, map[string]any{"org": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"org": tenantSummary(r.Context(), t)})
}
