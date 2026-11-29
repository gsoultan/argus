package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/caduceus"
)

// freshStore opens a database of its own, as a new install would find it.
// Global is created once per database and the upgrade into it runs once, so
// what they do to an install can only be seen on one that nothing else used.
func freshStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("ARGUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ARGUS_TEST_DATABASE_URL is not set; skipping database tests")
	}
	ctx := context.Background()
	admin, err := caduceus.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("argus_global_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close()
		t.Skipf("cannot create a database for this test: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	s, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		s.Close()
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		admin.Close()
	})
	return s
}

// asBeforeGlobal puts an install back to how it was before Global existed:
// no Global, no marker that the move ran.
func asBeforeGlobal(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	g, err := s.GlobalTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.closeTenants()
	for _, q := range []string{
		`DROP SCHEMA "` + g.Schema + `" CASCADE`,
		`DELETE FROM argus_platform.tenants WHERE global`,
		`DELETE FROM argus_platform.global_upgrade`,
		`DELETE FROM argus_platform.global_grants`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// The install Gembit has: Impack Pratama is the default organization, with
// two people who run the platform (an owner and an admin) and an operator;
// Mulford Indonesia is a second organization with its own owner, and the
// owner of Impack Pratama shared into it. After the upgrade, the two who
// ran the platform sign in through Global with the same password, second
// factor and recovery codes; every role, server and person stays where it
// was; and nobody else changed.
func TestTheUpgradeMovesThePlatformsAdministratorsIntoGlobal(t *testing.T) {
	s := freshStore(t)
	ctx := context.Background()
	def := PlatformContext(ctx)
	if _, err := s.RenameTenant(ctx, DefaultTenantID, "Impack Pratama"); err != nil {
		t.Fatal(err)
	}
	asBeforeGlobal(t, s)

	const pw = "correct horse battery staple"
	gembit, rina, budi := "gembit@impack.id", "rina@impack.id", "budi@impack.id"
	for _, p := range []struct{ email, role string }{{gembit, "owner"}, {rina, "admin"}, {budi, "operator"}} {
		if _, err := s.CreateAccount(def, p.email, strings.Split(p.email, "@")[0], p.role, pw); err != nil {
			t.Fatal(err)
		}
	}
	// Gembit has a second factor and two unused recovery codes.
	if _, err := s.pool.Exec(ctx, `UPDATE users SET totp_secret = 'JBSWY3DPEHPK3PXP',
		mfa_enrolled_at = now(), mfa_enrolled = true WHERE email = $1`, gembit); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO recovery_codes (user_id, code_hash)
		SELECT id, h FROM users, unnest(ARRAY['h1', 'h2']) h WHERE email = $1`, gembit); err != nil {
		t.Fatal(err)
	}
	// A server in Impack Pratama, which must not move.
	if _, err := s.pool.Exec(ctx, `INSERT INTO assets (hostname, address) VALUES ('impack-db-1', '10.0.0.5')`); err != nil {
		t.Fatal(err)
	}
	mulford, err := s.CreateTenant(def, NewTenant{Slug: "mulford", Name: "Mulford Indonesia",
		OwnerEmail: "owner@mulford.id", OwnerName: "Owner", OwnerPassword: pw}, gembit)
	if err != nil {
		t.Fatal(err)
	}
	mctx := WithTenant(ctx, mulford)
	if _, err := s.AllowShare(def, gembit, gembit, mulford); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddSharedMember(mctx, SharedMember{Email: gembit, Role: "owner"}); err != nil {
		t.Fatal(err)
	}

	// The start that brings Global.
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	g, err := s.GlobalTenant(ctx)
	if err != nil {
		t.Fatalf("no Global after the upgrade: %v", err)
	}
	gctx := WithTenant(ctx, g)
	for email, want := range map[string]bool{gembit: true, rina: true, budi: false, "owner@mulford.id": false} {
		if got, _ := s.IsGlobalUser(ctx, email); got != want {
			t.Errorf("%s in Global = %v, want %v", email, got, want)
		}
	}

	// The same password signs in everywhere they were.
	for _, c := range []struct {
		name string
		ctx  context.Context
		who  string
		role string
	}{
		{"Global", gctx, gembit, "owner"}, {"Global", gctx, rina, "owner"},
		{"Impack Pratama", def, gembit, "owner"}, {"Impack Pratama", def, rina, "admin"},
		{"Impack Pratama", def, budi, "operator"}, {"Mulford", mctx, gembit, "owner"},
		{"Mulford", mctx, "owner@mulford.id", "owner"},
	} {
		a, err := s.Authenticate(c.ctx, c.who, pw)
		if err != nil {
			t.Errorf("%s signing in to %s after the upgrade: %v", c.who, c.name, err)
			continue
		}
		if a.Role != c.role {
			t.Errorf("%s in %s is %s, want %s", c.who, c.name, a.Role, c.role)
		}
	}
	// Their rows in the organizations now point to Global.
	for _, c := range []struct {
		ctx context.Context
		who string
	}{{def, gembit}, {def, rina}, {mctx, gembit}} {
		a, err := s.Account(c.ctx, c.who)
		if err != nil || a.HomeTenant != g.ID || a.PasswordHash != "" {
			t.Errorf("%s's row after the upgrade = %+v, %v; want it pointing to Global with no password of its own", c.who, a, err)
		}
	}
	// Second factor and recovery codes came along.
	cred, _, err := s.Credentials(def, gembit)
	if err != nil || cred.TOTPSecret != "JBSWY3DPEHPK3PXP" || !cred.MFAEnrolled {
		t.Errorf("Gembit's second factor after the upgrade = %+v, %v", cred, err)
	}
	var codes int
	if err := s.db(gctx).QueryRow(ctx, `SELECT count(*) FROM recovery_codes r JOIN users u ON u.id = r.user_id
		WHERE u.email = $1`, gembit).Scan(&codes); err != nil || codes != 2 {
		t.Errorf("recovery codes in Global = %d, %v; want 2", codes, err)
	}
	// One sign-in, three places, Global first.
	list, err := s.OrganizationsFor(gctx, gembit)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range list {
		names = append(names, m.Name)
	}
	if strings.Join(names, ", ") != "Global, Impack Pratama, Mulford Indonesia" {
		t.Errorf("Gembit's organizations = %v", names)
	}
	// Impack Pratama kept its server, and its first-run setup stays closed.
	var servers int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM assets WHERE hostname = 'impack-db-1'`).Scan(&servers); err != nil || servers != 1 {
		t.Errorf("Impack Pratama's server after the upgrade = %d, %v", servers, err)
	}
	if done, err := s.SetupComplete(def); err != nil || !done {
		t.Errorf("setup reopened after the upgrade: %v %v", done, err)
	}
	// Global is not one of the organizations people are shared between.
	if many, _ := s.MultiTenant(ctx); !many {
		t.Error("two organizations and Global counted as one organization")
	}

	// It ran once: an admin added later stays where they are at the next start.
	late := "late@impack.id"
	if _, err := s.CreateAccount(def, late, "Late", "admin", pw); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.IsGlobalUser(ctx, late); got {
		t.Error("a second start moved another admin into Global")
	}
	if n, _ := s.GlobalUsers(gctx); len(n) != 2 {
		t.Errorf("Global's users = %d, want 2", len(n))
	}
}

// A fresh install's first account runs Argus: it is Global's first user,
// and keeps its role in the organization it was created in.
func TestTheFirstAccountOfAFreshInstallIsGlobalsFirstUser(t *testing.T) {
	s := freshStore(t)
	ctx := PlatformContext(context.Background())
	if _, err := s.CreateFirstAccount(ctx, "first@northwind.id", "First", "admin", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.IsGlobalUser(ctx, "first@northwind.id"); err != nil || !ok {
		t.Fatalf("first account in Global = %v, %v", ok, err)
	}
	a, err := s.Authenticate(ctx, "first@northwind.id", "correct horse battery staple")
	if err != nil || a.Role != "admin" {
		t.Errorf("first account in its organization = %+v, %v", a, err)
	}
	if done, _ := s.SetupComplete(ctx); !done {
		t.Error("setup still open after the first account")
	}
}

// Global holds no fleet and is where Argus is managed: its users reach the
// platform routes and nothing that would put a server or a person in it;
// an organization's owner reaches neither the platform nor its settings.
// Joining an organization from Global puts the user there with the role
// they chose, and leaving takes them out again.
func TestGlobalIsWhereArgusIsManagedAndHoldsNoFleet(t *testing.T) {
	h := newTenantHarness(t)
	ctx := context.Background()
	g, admin, pw := globalUser(t, h.store)
	gctx := WithTenant(ctx, g)
	org, orgOwner, orgPw := newTenant(t, h.store)

	in := h.signIn(t, g.Slug, admin, pw)
	var me struct {
		PlatformOwner bool           `json:"platformOwner"`
		SuperAdmin    bool           `json:"superAdmin"`
		Org           map[string]any `json:"org"`
	}
	_, body := h.call(t, in, "", http.MethodGet, "/auth/me", "")
	_ = json.Unmarshal([]byte(body), &me)
	if !me.PlatformOwner || !me.SuperAdmin || me.Org["global"] != true {
		t.Fatalf("/auth/me in Global = %s", body)
	}
	// The organizations list does not include Global.
	code, body := h.call(t, in, "", http.MethodGet, "/api/v1/platform/organizations", "")
	if code != http.StatusOK || strings.Contains(body, `"id":"`+g.ID+`"`) || !strings.Contains(body, org.Slug) {
		t.Errorf("organizations from Global = %d %s", code, body)
	}
	// Nothing about a fleet can be added in Global.
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/assets", `{"hostname":"x"}`},
		{http.MethodPost, "/api/v1/users", `{"email":"x@y.z","role":"operator"}`},
		{http.MethodPost, "/api/v1/teams", `{"name":"x"}`},
	} {
		if code, _ := h.call(t, in, "", c.method, c.path, c.body); code != http.StatusNotFound {
			t.Errorf("%s %s in Global = %d, want 404", c.method, c.path, code)
		}
	}
	// Global cannot be disabled.
	if code, _ := h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations/"+g.ID+"/disable", ""); code == http.StatusOK {
		t.Error("Global was disabled")
	}

	// An organization's owner sees no platform and changes no platform setting.
	inOrg := h.signIn(t, org.Slug, orgOwner, orgPw)
	if code, _ := h.call(t, inOrg, "", http.MethodGet, "/api/v1/platform/organizations", ""); code != http.StatusNotFound {
		t.Errorf("platform routes from an organization = %d, want 404", code)
	}
	if code, _ := h.call(t, inOrg, "", http.MethodPut, "/api/v1/settings", `{}`); code == http.StatusOK {
		t.Error("an organization's owner changed the control plane's settings")
	}

	// Join as an admin; the organization now has them, and so does the menu.
	code, body = h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations/"+org.ID+"/members", `{"role":"admin"}`)
	if code != http.StatusOK {
		t.Fatalf("join = %d %s", code, body)
	}
	a, err := h.store.Account(WithTenant(ctx, org), admin)
	if err != nil || a.Role != "admin" || a.HomeTenant != g.ID {
		t.Fatalf("their row in the organization = %+v, %v", a, err)
	}
	if code, body := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"`+org.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("switch to the joined organization = %d %s", code, body)
	}
	_, body = h.call(t, in, "", http.MethodGet, "/auth/me", "")
	_ = json.Unmarshal([]byte(body), &me)
	if me.PlatformOwner || !me.SuperAdmin || me.Org["slug"] != org.Slug {
		t.Errorf("/auth/me after switching to the organization = %s", body)
	}
	// In the organization, the platform routes are closed even to them.
	if code, _ := h.call(t, in, "", http.MethodGet, "/api/v1/platform/organizations", ""); code != http.StatusNotFound {
		t.Errorf("platform routes from inside an organization = %d, want 404", code)
	}
	if code, body := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"`+g.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("switch back to Global = %d %s", code, body)
	}

	// Leave: the organization keeps the row, switched off.
	if code, body := h.call(t, in, "", http.MethodDelete,
		"/api/v1/platform/organizations/"+org.ID+"/members/"+url.PathEscape(admin), ""); code != http.StatusOK {
		t.Fatalf("leave = %d %s", code, body)
	}
	if a, err := h.store.Account(WithTenant(ctx, org), admin); err != nil || !a.Disabled {
		t.Errorf("their row after leaving = %+v, %v", a, err)
	}
	if _, err := h.store.MemberOf(gctx, admin, org); err == nil {
		t.Error("still a member after leaving")
	}
}

// globalUser gives Global a user for a test, removed after it.
func globalUser(t *testing.T, s *Store) (g *Tenant, email, password string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.GlobalTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gctx := WithTenant(ctx, g)
	email, password = strings.ToLower(unique("platform"))+"@northwind.id", "correct horse battery staple"
	if err := s.CreateGlobalUser(gctx, email, "Platform", password, "test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = s.db(gctx).Exec(ctx, `DELETE FROM users WHERE email = $1`, email)
		_, _ = s.pool.Exec(ctx, `DELETE FROM argus_platform.memberships WHERE email = $1`, email)
		_, _ = s.pool.Exec(ctx, `DELETE FROM argus_platform.share_allowances WHERE email = $1`, email)
		_, _ = s.pool.Exec(ctx, `DELETE FROM argus_platform.global_grants WHERE email = $1`, email)
	})
	return g, email, password
}

// globalToken maps a static token to a new Global user, for tests that use
// tokens rather than sign-in. Send it with doGlobal.
func globalToken(t *testing.T, a *API, s *Store) (token, email string) {
	t.Helper()
	_, email, _ = globalUser(t, s)
	if a.UserTokens == nil {
		a.UserTokens = map[string]string{}
	}
	a.UserTokens["global-token"] = email
	return "global-token", email
}

// lastGlobalAuditOn is lastAuditOn in Global's chain, where what is done to
// Argus itself is recorded.
func lastGlobalAuditOn(t *testing.T, s *Store, target string) AuditEvent {
	t.Helper()
	g, err := s.GlobalTenant(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var e AuditEvent
	if err := s.db(WithTenant(context.Background(), g)).QueryRow(context.Background(), `
		SELECT action, severity, actor_email, target, detail FROM audit_events
		 WHERE target = $1 ORDER BY seq DESC LIMIT 1`, target).
		Scan(&e.Action, &e.Severity, &e.ActorEmail, &e.Target, &e.Detail); err != nil {
		t.Fatalf("no audit entry in Global on %s: %v", target, err)
	}
	return e
}

// doGlobal is do, in Global.
func doGlobal(t *testing.T, s *Store, h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	g, err := s.GlobalTenant(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(OrgHeader, g.Slug)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
