package control

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/auth"
)

// People shared across organizations: one sign-in, a row per organization.

func TestSharedPersonSignsInWithHomeCredentialsOnlyWhereAllowed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	home, _, _ := newTenant(t, s)
	other, _, _ := newTenant(t, s)
	hctx, octx := WithTenant(ctx, home), WithTenant(ctx, other)

	// Alice belongs to home. Until home allows it, other cannot have her,
	// and the refusal is the one every unknown address gets.
	alice := strings.ToLower(unique("alice")) + "@northwind.id"
	if _, err := s.CreateAccount(hctx, alice, "Alice", "operator", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.AddSharedMember(octx, SharedMember{Email: alice, Role: "approver"})
	if err != ErrNoShareable {
		t.Fatalf("sharing a person whose home has not allowed it: %v, want ErrNoShareable", err)
	}
	if _, _, err := s.AddSharedMember(octx, SharedMember{Email: "nobody@northwind.id", Role: "approver"}); err != ErrNoShareable {
		t.Fatalf("sharing an unknown address: %v, want the same ErrNoShareable", err)
	}

	// The old "shareable with any organization" flag is not an allowance.
	if err := s.SetAccountShareable(hctx, alice, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddSharedMember(octx, SharedMember{Email: alice, Role: "approver"}); err != ErrNoShareable {
		t.Fatalf("shared on the blanket flag alone: %v, want ErrNoShareable", err)
	}
	// Home names other, and only other.
	if ok, err := s.AllowShare(hctx, "owner@northwind.id", alice, other); err != nil || !ok {
		t.Fatalf("AllowShare: %v %v", ok, err)
	}
	if got, _ := s.Account(hctx, alice); got.Shareable {
		t.Errorf("choosing an organization left the blanket flag on")
	}
	if _, err := s.AllowShare(octx, "owner@northwind.id", alice, home); err != ErrNoAccount {
		t.Errorf("another organization allowed sharing of a person it does not have: %v", err)
	}
	row, h, err := s.AddSharedMember(octx, SharedMember{Email: alice, Role: "approver"})
	if err != nil {
		t.Fatalf("AddSharedMember: %v", err)
	}
	if h.ID != home.ID || row.HomeTenant != home.ID || row.Role != "approver" || row.PasswordHash != "" {
		t.Errorf("shared row = %+v (home %s), want a passwordless approver pointing at %s", row, h.ID, home.ID)
	}
	// Adding her again, or giving her a password here, is refused.
	if _, _, err := s.AddSharedMember(octx, SharedMember{Email: alice, Role: "owner"}); err != ErrAccountExists {
		t.Errorf("sharing twice: %v", err)
	}
	if _, err := s.CreateAccount(octx, alice, "Alice", "owner", "another password entirely"); err != ErrSharedAccount {
		t.Errorf("creating a local account over a shared person: %v", err)
	}
	// The shared-in organization cannot decide who may share her.
	if err := s.SetAccountShareable(octx, alice, false); err != ErrSharedAccount {
		t.Errorf("the guest organization changed shareable: %v", err)
	}

	// Her home password signs her in to both, with each organization's role.
	a, err := s.Authenticate(octx, alice, "correct horse battery staple")
	if err != nil {
		t.Fatalf("home password refused in the other organization: %v", err)
	}
	if a.Role != "approver" {
		t.Errorf("role in the other organization = %q, want approver", a.Role)
	}
	if a, err := s.Authenticate(hctx, alice, "correct horse battery staple"); err != nil || a.Role != "operator" {
		t.Errorf("at home: %v, role %q", err, a.Role)
	}
	// Her second factor is enrolled once, at home, whichever organization she
	// enrols from.
	secret, err := s.BeginMFAEnrolment(octx, alice)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := auth.TOTPCode(secret, time.Now())
	if _, err := s.ConfirmMFAEnrolment(octx, alice, code); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Account(hctx, alice); got.TOTPSecret != secret || !got.MFAEnrolled {
		t.Errorf("enrolment started from the other organization did not land at home")
	}
	if got, _ := s.Account(octx, alice); got.TOTPSecret != "" {
		t.Errorf("the other organization holds a TOTP secret")
	}
	// A password change from the other organization changes the one at home.
	if err := s.SetPassword(octx, alice, "a new and different passphrase"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(hctx, alice, "a new and different passphrase"); err != nil {
		t.Errorf("new password not accepted at home: %v", err)
	}
	if got, _ := s.Account(octx, alice); got.PasswordHash != "" {
		t.Errorf("the other organization holds a password hash")
	}

	// She is a member of both; disabling her in one keeps the other.
	orgs, err := s.OrganizationsFor(octx, alice)
	if err != nil || len(orgs) != 2 {
		t.Fatalf("OrganizationsFor = %v, %v; want two", orgs, err)
	}
	// Home taking other away refuses her there at once, and drops it from her
	// menu, without touching other's table; allowing it again restores her.
	if err := s.RevokeShare(hctx, alice, other); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(octx, alice, "a new and different passphrase"); err == nil {
		t.Errorf("signed in to an organization her home took away")
	}
	if _, err := s.MemberOf(hctx, alice, other); err != ErrNotMember {
		t.Errorf("may switch to an organization her home took away: %v", err)
	}
	if _, err := s.SessionState(octx, alice, ""); err != ErrNoAccount {
		t.Errorf("a cookie in other still works after home took it away: %v", err)
	}
	if orgs, _ := s.OrganizationsFor(hctx, alice); len(orgs) != 1 {
		t.Errorf("menu after taking other away = %v, want home only", orgs)
	}
	if _, err := s.AllowShare(hctx, "owner@northwind.id", alice, other); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(octx, alice, "a new and different passphrase"); err != nil {
		t.Errorf("allowed again and still refused: %v", err)
	}
	if err := s.SetAccountDisabled(octx, alice, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(octx, alice, "a new and different passphrase"); err == nil {
		t.Errorf("disabled in the other organization and still signed in there")
	}
	if _, err := s.Authenticate(hctx, alice, "a new and different passphrase"); err != nil {
		t.Errorf("disabled elsewhere and refused at home: %v", err)
	}
	if orgs, _ := s.OrganizationsFor(hctx, alice); len(orgs) != 1 || orgs[0].ID != home.ID {
		t.Errorf("after disabling in the other organization, memberships = %v", orgs)
	}
	// Disabled at home refuses her everywhere.
	_ = s.SetAccountDisabled(octx, alice, false)
	if _, err := s.CreateAccount(hctx, "second-admin-"+alice, "Second", "owner", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountDisabled(hctx, alice, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(octx, alice, "a new and different passphrase"); err == nil {
		t.Errorf("disabled at home and still signed in to the other organization")
	}
}

func TestSameAddressInTwoOrganizationsIsTwoIdentities(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	x, _, _ := newTenant(t, s)
	y, _, _ := newTenant(t, s)
	z, _, _ := newTenant(t, s)
	xctx, yctx, zctx := WithTenant(ctx, x), WithTenant(ctx, y), WithTenant(ctx, z)

	// X and Y each made their own account for the same address, as any two
	// organizations may. Neither can switch into the other.
	bob := strings.ToLower(unique("bob")) + "@northwind.id"
	if _, err := s.CreateAccount(xctx, bob, "Bob at X", "admin", "x-password-for-bob-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccount(yctx, bob, "Bob at Y", "admin", "y-password-for-bob-2"); err != nil {
		t.Fatal(err)
	}
	if orgs, _ := s.OrganizationsFor(xctx, bob); len(orgs) != 1 || orgs[0].ID != x.ID {
		t.Errorf("X's bob sees organizations %v", orgs)
	}
	if _, err := s.MemberOf(xctx, bob, y); err != ErrNotMember {
		t.Errorf("X's bob is a member of Y: %v", err)
	}
	// Z wants to share bob. Both X and Y allow it: Z must say which.
	_, _ = s.AllowShare(xctx, "x@northwind.id", bob, z)
	_, _ = s.AllowShare(yctx, "y@northwind.id", bob, z)
	if _, _, err := s.AddSharedMember(zctx, SharedMember{Email: bob, Role: "operator"}); err != ErrAmbiguousHome {
		t.Fatalf("two shareable homes: %v, want ErrAmbiguousHome", err)
	}
	row, home, err := s.AddSharedMember(zctx, SharedMember{Email: bob, Role: "operator", HomeSlug: y.Slug})
	if err != nil {
		t.Fatal(err)
	}
	if home.ID != y.ID || row.HomeTenant != y.ID {
		t.Errorf("shared from %s, want %s", home.Slug, y.Slug)
	}
	// Y's password works in Z; X's does not, and X's bob is not a member of Z.
	if _, err := s.Authenticate(zctx, bob, "y-password-for-bob-2"); err != nil {
		t.Errorf("Y's password refused in Z: %v", err)
	}
	if _, err := s.Authenticate(zctx, bob, "x-password-for-bob-1"); err == nil {
		t.Errorf("X's password accepted in Z")
	}
	if _, err := s.MemberOf(xctx, bob, z); err != ErrNotMember {
		t.Errorf("X's bob may switch to Z: %v", err)
	}
	if _, err := s.MemberOf(yctx, bob, z); err != nil {
		t.Errorf("Y's bob may not switch to Z: %v", err)
	}
	// Z's listing says bob is shared and reads his second-factor state from Y.
	list, err := s.Accounts(zctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, a := range list {
		if strings.EqualFold(a.Email, bob) {
			found = true
			if !a.Shared() || a.MFAEnrolled {
				t.Errorf("Z lists bob as %+v", a)
			}
		}
	}
	if !found {
		t.Errorf("Z does not list bob")
	}
}

func TestSwitchingOrganizationsOverHTTP(t *testing.T) {
	h := newTenantHarness(t)
	home, owner, pw := newTenant(t, h.store)
	other, otherOwner, otherPw := newTenant(t, h.store)
	ctx := context.Background()

	// The owner of home allows sharing of their own account; other's owner
	// adds them as an auditor through the console route.
	in := h.signIn(t, home.Slug, owner, pw)
	if code, body := h.call(t, in, "", http.MethodPost, "/api/v1/users/"+owner+"/organizations",
		`{"org":"`+other.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("allow other = %d: %s", code, body)
	}
	otherIn := h.signIn(t, other.Slug, otherOwner, otherPw)
	if code, body := h.call(t, otherIn, "", http.MethodPost, "/api/v1/users/shared",
		`{"email":"`+owner+`","role":"auditor"}`); code != http.StatusCreated {
		t.Fatalf("add shared = %d: %s", code, body)
	}
	// An address that cannot be shared is a 404, however it fails.
	if code, _ := h.call(t, otherIn, "", http.MethodPost, "/api/v1/users/shared",
		`{"email":"stranger@northwind.id","role":"auditor"}`); code != http.StatusNotFound {
		t.Errorf("unknown address = %d, want 404", code)
	}

	// /auth/me lists both; switching lands in other with other's role.
	_, me := h.call(t, in, "", http.MethodGet, "/auth/me", "")
	var id struct {
		Role string           `json:"role"`
		Org  map[string]any   `json:"org"`
		Orgs []map[string]any `json:"orgs"`
	}
	_ = json.Unmarshal([]byte(me), &id)
	if len(id.Orgs) != 2 || id.Role != "owner" {
		t.Fatalf("/auth/me at home = %s", me)
	}
	if code, body := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"`+other.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("switch = %d: %s", code, body)
	}
	_, me = h.call(t, in, "", http.MethodGet, "/auth/me", "")
	_ = json.Unmarshal([]byte(me), &id)
	if id.Org["slug"] != other.Slug || id.Role != "auditor" {
		t.Errorf("after switching: %s", me)
	}
	// Both chains have it: home records the leaving, other the arrival.
	for _, c := range []struct {
		t      *Tenant
		action string
	}{{home, "auth.switch"}, {other, "auth.login"}, {home, "user.shared_out"}, {other, "user.shared_in"}} {
		var n int
		if err := h.store.db(WithTenant(ctx, c.t)).QueryRow(ctx,
			`SELECT count(*) FROM audit_events WHERE action = $1 AND target IN ($2, 'console')`,
			c.action, owner).Scan(&n); err != nil || n == 0 {
			t.Errorf("%s has no %s event (%v)", c.t.Slug, c.action, err)
		}
	}
	// Switching to an organization they are not in, or to the default one
	// where they have no account, is refused the same way.
	if code, _ := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"default"}`); code != http.StatusNotFound {
		t.Errorf("switch to the default organization = %d, want 404", code)
	}
	if code, _ := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"no-such-org"}`); code != http.StatusNotFound {
		t.Errorf("switch to an unknown organization = %d, want 404", code)
	}
	// Other's owner, who only has their own account, has one organization and
	// cannot reach home even though a person of home's is now in theirs.
	_, me = h.call(t, otherIn, "", http.MethodGet, "/auth/me", "")
	_ = json.Unmarshal([]byte(me), &id)
	if len(id.Orgs) != 1 {
		t.Errorf("other's owner sees organizations: %s", me)
	}
	if code, _ := h.call(t, otherIn, "", http.MethodPost, "/auth/switch", `{"org":"`+home.Slug+`"}`); code != http.StatusNotFound {
		t.Errorf("other's owner switched into home: %d", code)
	}
}

func TestAnAdminCreatesAnOrganizationAndCanSwitchToIt(t *testing.T) {
	h := newTenantHarness(t)
	g, admin, pw := globalUser(t, h.store)
	in := h.signIn(t, g.Slug, admin, pw)

	// One of Global's users manages organizations, signed in to Global;
	// nobody in an organization does.
	_, me := h.call(t, in, "", http.MethodGet, "/auth/me", "")
	if !strings.Contains(me, `"platformOwner":true`) {
		t.Fatalf("a Global user is not offered organizations: %s", me)
	}
	op, opPw := newAccount(t, h.store, "operator")
	if code, _ := h.call(t, h.signIn(t, "", op, opPw), "", http.MethodGet,
		"/api/v1/platform/organizations", ""); code != http.StatusNotFound {
		t.Errorf("an operator reached the platform routes: %d", code)
	}

	slug := strings.ToLower(unique("acme"))
	code, body := h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations",
		`{"slug":"`+slug+`","name":"Acme","ownerEmail":"owner-`+slug+`@acme.id","ownerPassword":"correct horse battery staple"}`)
	if code != http.StatusCreated {
		t.Fatalf("create organization = %d: %s", code, body)
	}
	var created Tenant
	_ = json.Unmarshal([]byte(body), &created)
	t.Cleanup(func() {
		h.store.closeTenants()
		_, _ = h.store.pool.Exec(context.Background(), `DELETE FROM argus_platform.memberships WHERE tenant_id = $1`, created.ID)
		_, _ = h.store.pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+created.Schema+`" CASCADE`)
		_, _ = h.store.pool.Exec(context.Background(), `DELETE FROM argus_platform.tenants WHERE id = $1`, created.ID)
	})

	// It is in their organization menu straight away, and choosing it moves
	// the session there as an owner.
	_, me = h.call(t, in, "", http.MethodGet, "/auth/me", "")
	var id struct {
		Role string           `json:"role"`
		Org  map[string]any   `json:"org"`
		Orgs []map[string]any `json:"orgs"`
	}
	_ = json.Unmarshal([]byte(me), &id)
	if len(id.Orgs) != 2 {
		t.Fatalf("after creating, the menu lists %d organizations: %s", len(id.Orgs), me)
	}
	if code, body := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"`+slug+`"}`); code != http.StatusOK {
		t.Fatalf("switch = %d: %s", code, body)
	}
	_, me = h.call(t, in, "", http.MethodGet, "/auth/me", "")
	_ = json.Unmarshal([]byte(me), &id)
	if id.Org["slug"] != slug || id.Role != "owner" {
		t.Errorf("after switching: %s", me)
	}
}

func TestAnAdminCreatesAnOrganizationWithoutASecondPassword(t *testing.T) {
	h := newTenantHarness(t)
	g, admin, pw := globalUser(t, h.store)
	in := h.signIn(t, g.Slug, admin, pw)

	// No first owner named: the admin is the owner, and no account with a
	// password of its own is made in the new organization.
	slug := strings.ToLower(unique("solo"))
	code, body := h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations",
		`{"slug":"`+slug+`","name":"Solo"}`)
	if code != http.StatusCreated {
		t.Fatalf("create organization without an owner = %d: %s", code, body)
	}
	var created Tenant
	_ = json.Unmarshal([]byte(body), &created)
	t.Cleanup(func() {
		h.store.closeTenants()
		_, _ = h.store.pool.Exec(context.Background(), `DELETE FROM argus_platform.memberships WHERE tenant_id = $1`, created.ID)
		_, _ = h.store.pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+created.Schema+`" CASCADE`)
		_, _ = h.store.pool.Exec(context.Background(), `DELETE FROM argus_platform.tenants WHERE id = $1`, created.ID)
	})
	// A named owner still needs a valid email and a long enough password.
	if code, _ := h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations",
		`{"slug":"`+slug+`-2","name":"Two","ownerEmail":"someone@acme.id","ownerPassword":"short"}`); code != http.StatusBadRequest {
		t.Errorf("a named owner with a short password = %d, want 400", code)
	}
	if code, body := h.call(t, in, "", http.MethodPost, "/auth/switch", `{"org":"`+slug+`"}`); code != http.StatusOK {
		t.Fatalf("switch = %d: %s", code, body)
	}
	_, me := h.call(t, in, "", http.MethodGet, "/auth/me", "")
	var id struct {
		Role string         `json:"role"`
		Org  map[string]any `json:"org"`
	}
	_ = json.Unmarshal([]byte(me), &id)
	if id.Org["slug"] != slug || id.Role != "owner" {
		t.Errorf("after switching to an organization created without an owner: %s", me)
	}

}

func TestAnAdminRenamesAnOrganization(t *testing.T) {
	h := newTenantHarness(t)
	tn, owner, opw := newTenant(t, h.store)
	g, admin, pw := globalUser(t, h.store)
	in := h.signIn(t, g.Slug, admin, pw)
	inB := h.signIn(t, tn.Slug, owner, opw)

	var before string
	_ = h.store.pool.QueryRow(context.Background(),
		`SELECT name FROM argus_platform.tenants WHERE id = 'default'`).Scan(&before)
	t.Cleanup(func() {
		_, _ = h.store.pool.Exec(context.Background(),
			`UPDATE argus_platform.tenants SET name = $1 WHERE id = 'default'`, before)
	})

	// Another organization: the name changes, the short name does not, and
	// its own people see the new name and why.
	code, body := h.call(t, in, "", http.MethodPost,
		"/api/v1/platform/organizations/"+tn.ID+"/name", `{"name":"  Northwind Traders  "}`)
	if code != http.StatusOK || !strings.Contains(body, `"name":"Northwind Traders"`) ||
		!strings.Contains(body, `"slug":"`+tn.Slug+`"`) {
		t.Fatalf("rename = %d: %s", code, body)
	}
	_, me := h.call(t, inB, "", http.MethodGet, "/auth/me", "")
	if !strings.Contains(me, `"name":"Northwind Traders"`) {
		t.Errorf("the organization's own console does not show its new name: %s", me)
	}
	_, audit := h.call(t, inB, "", http.MethodGet, "/api/v1/audit?limit=50", "")
	if !strings.Contains(audit, "tenant.renamed") {
		t.Error("the organization's audit log does not record its rename")
	}

	// The default organization too, shown at once on this replica.
	if code, body := h.call(t, in, "", http.MethodPost,
		"/api/v1/platform/organizations/default/name", `{"name":"Head office"}`); code != http.StatusOK {
		t.Fatalf("rename default = %d: %s", code, body)
	}
	defEmail, defPw := newAccount(t, h.store, "operator")
	_, me = h.call(t, h.signIn(t, "", defEmail, defPw), "", http.MethodGet, "/auth/me", "")
	if !strings.Contains(me, `"name":"Head office"`) {
		t.Errorf("the default organization's console does not show its new name: %s", me)
	}

	// Refusals: an empty name, an unknown organization, and anyone who does
	// not manage the platform.
	if code, _ := h.call(t, in, "", http.MethodPost,
		"/api/v1/platform/organizations/"+tn.ID+"/name", `{"name":"   "}`); code != http.StatusBadRequest {
		t.Errorf("empty name = %d, want 400", code)
	}
	if code, _ := h.call(t, in, "", http.MethodPost,
		"/api/v1/platform/organizations/zzzzzzzzzzzz/name", `{"name":"x"}`); code != http.StatusNotFound {
		t.Errorf("unknown organization = %d, want 404", code)
	}
	if code, _ := h.call(t, inB, "", http.MethodPost,
		"/api/v1/platform/organizations/"+tn.ID+"/name", `{"name":"Mine now"}`); code != http.StatusNotFound {
		t.Errorf("an organization's own owner renamed it through the platform route: %d", code)
	}
}
