package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/auth"
)

// The sign-in form used to ask for an organization's short name, and a
// person who left it blank was checked against the default organization
// only: an owner of any other organization was refused with their own,
// correct password. These tests sign in without naming one.

// signInBlank signs in naming no organization, as the console now does,
// and returns the client and the organization /auth/me says it landed in.
func (h *tenantHarness) signInBlank(t *testing.T, email, password string) (*http.Client, map[string]any) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	code, body := h.call(t, c, "", http.MethodPost, "/auth/password",
		`{"email":"`+email+`","password":"`+password+`"}`)
	if code != http.StatusOK {
		t.Fatalf("sign in as %s with no organization = %d: %s", email, code, body)
	}
	return c, h.landedIn(t, c)
}

func (h *tenantHarness) landedIn(t *testing.T, c *http.Client) map[string]any {
	t.Helper()
	_, body := h.call(t, c, "", http.MethodGet, "/auth/me", "")
	var me struct {
		Org map[string]any `json:"org"`
	}
	if err := json.Unmarshal([]byte(body), &me); err != nil || me.Org == nil {
		t.Fatalf("/auth/me = %s", body)
	}
	return me.Org
}

func TestSignInFindsTheOnlyOrganization(t *testing.T) {
	h := newTenantHarness(t)
	org, owner, pw := newTenant(t, h.store)

	if _, got := h.signInBlank(t, owner, pw); got["slug"] != org.Slug {
		t.Errorf("landed in %v, want %s", got["slug"], org.Slug)
	}
	// A wrong password, and an address nobody uses, are refused the same way.
	for _, c := range []struct{ email, pw string }{
		{owner, "not the password"},
		{"nobody-" + strings.ToLower(unique("x")) + "@northwind.id", pw},
	} {
		code, body := h.call(t, &http.Client{}, "", http.MethodPost, "/auth/password",
			`{"email":"`+c.email+`","password":"`+c.pw+`"}`)
		if code != http.StatusUnauthorized || !strings.Contains(body, "invalid email or password") {
			t.Errorf("sign in as %s = %d %s, want the usual 401", c.email, code, body)
		}
	}
	// Naming the organization still works, and naming the wrong one still
	// confines the check to it.
	h.signIn(t, org.Slug, owner, pw)
	if code, _ := h.call(t, &http.Client{}, "default", http.MethodPost, "/auth/password",
		`{"email":"`+owner+`","password":"`+pw+`"}`); code != http.StatusUnauthorized {
		t.Errorf("named the default organization, signed in to another: %d", code)
	}
}

func TestSignInOpensTheOrganizationThePersonChose(t *testing.T) {
	h := newTenantHarness(t)
	home, owner, pw := newTenant(t, h.store)
	other, otherOwner, otherPw := newTenant(t, h.store)

	// home's owner is shared into other.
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

	// With no choice made: the first one the menu lists.
	orgs := h.store.mustOrganizationsFor(t, home, owner)
	_, got := h.signInBlank(t, owner, pw)
	if got["slug"] != orgs[0].Slug {
		t.Errorf("with no choice, landed in %v, want the first listed, %s", got["slug"], orgs[0].Slug)
	}
	// Choose each in turn; the next sign-in opens it.
	for _, want := range []*Tenant{other, home} {
		if code, body := h.call(t, in, "", http.MethodPut, "/auth/sign-in-organization",
			`{"org":"`+want.Slug+`"}`); code != http.StatusOK {
			t.Fatalf("choose %s = %d: %s", want.Slug, code, body)
		}
		_, me := h.call(t, in, "", http.MethodGet, "/auth/me", "")
		if !strings.Contains(me, `"signInDefault":true`) {
			t.Errorf("/auth/me does not mark the choice: %s", me)
		}
		if _, got := h.signInBlank(t, owner, pw); got["slug"] != want.Slug {
			t.Errorf("chose %s, landed in %v", want.Slug, got["slug"])
		}
	}
	// An organization they are not in cannot be chosen.
	stranger, _, _ := newTenant(t, h.store)
	if code, _ := h.call(t, in, "", http.MethodPut, "/auth/sign-in-organization",
		`{"org":"`+stranger.Slug+`"}`); code != http.StatusNotFound {
		t.Errorf("chose an organization they are not in: %d, want 404", code)
	}
	// Taken out of the one they chose, they land in one they are still in.
	if code, body := h.call(t, in, "", http.MethodPut, "/auth/sign-in-organization",
		`{"org":"`+other.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("choose other = %d: %s", code, body)
	}
	if code, body := h.call(t, in, "", http.MethodDelete, "/api/v1/users/"+owner+"/organizations/"+other.Slug, ""); code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("revoke other = %d: %s", code, body)
	}
	if _, got := h.signInBlank(t, owner, pw); got["slug"] != home.Slug {
		t.Errorf("after leaving their choice, landed in %v, want %s", got["slug"], home.Slug)
	}
}

func TestSuperAdministratorsSignInToGlobal(t *testing.T) {
	h := newTenantHarness(t)
	g, admin, pw := globalUser(t, h.store)
	org, _, _ := newTenant(t, h.store)
	in := h.signIn(t, g.Slug, admin, pw)
	if code, body := h.call(t, in, "", http.MethodPost, "/api/v1/platform/organizations/"+org.ID+"/members",
		`{"role":"admin"}`); code != http.StatusOK {
		t.Fatalf("join = %d %s", code, body)
	}
	// Even having chosen an organization, a super administrator starts in
	// Global.
	if code, body := h.call(t, in, "", http.MethodPut, "/auth/sign-in-organization",
		`{"org":"`+org.Slug+`"}`); code != http.StatusOK {
		t.Fatalf("choose = %d: %s", code, body)
	}
	if _, got := h.signInBlank(t, admin, pw); got["global"] != true {
		t.Errorf("super administrator landed in %v, want Global", got["slug"])
	}
	// Global itself is not a choice: they open it anyway.
	if code, _ := h.call(t, in, "", http.MethodPut, "/auth/sign-in-organization",
		`{"org":"`+g.Slug+`"}`); code != http.StatusNotFound {
		t.Errorf("chose Global: %d, want 404", code)
	}
}

func TestSignInWithAnAddressTwoOrganizationsUseFollowsThePassword(t *testing.T) {
	h := newTenantHarness(t)
	ctx := context.Background()
	x, _, _ := newTenant(t, h.store)
	y, _, _ := newTenant(t, h.store)
	// Two accounts, two passwords, two people as far as Argus can tell.
	bob := strings.ToLower(unique("bob")) + "@northwind.id"
	if _, err := h.store.CreateAccount(WithTenant(ctx, x), bob, "Bob at X", "admin", "x-password-for-bob-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateAccount(WithTenant(ctx, y), bob, "Bob at Y", "admin", "y-password-for-bob-2"); err != nil {
		t.Fatal(err)
	}
	if _, got := h.signInBlank(t, bob, "x-password-for-bob-1"); got["slug"] != x.Slug {
		t.Errorf("X's password landed in %v", got["slug"])
	}
	if _, got := h.signInBlank(t, bob, "y-password-for-bob-2"); got["slug"] != y.Slug {
		t.Errorf("Y's password landed in %v", got["slug"])
	}
	if code, _ := h.call(t, &http.Client{}, "", http.MethodPost, "/auth/password",
		`{"email":"`+bob+`","password":"neither"}`); code != http.StatusUnauthorized {
		t.Errorf("neither password = %d, want 401", code)
	}
}

func (s *Store) mustOrganizationsFor(t *testing.T, home *Tenant, email string) []Membership {
	t.Helper()
	list, err := s.OrganizationsFor(WithTenant(context.Background(), home), email)
	if err != nil || len(list) == 0 {
		t.Fatalf("OrganizationsFor: %v %v", list, err)
	}
	return list
}

// A super administrator with a second factor could not finish signing in.
// The password placed them in Global and the challenge was signed for
// Global, but the code step, which names no organization, ran in the
// default one and refused the challenge: every authenticator and recovery
// code was rejected, right or wrong, until the failure limit locked them
// out. Here a stale cookie from another organization is in the jar too,
// as one is after switching organizations.
func TestSuperAdministratorsFinishTheSecondFactorInGlobal(t *testing.T) {
	h := newTenantHarness(t)
	_, admin, pw := globalUser(t, h.store)
	org, owner, ownerPW := newTenant(t, h.store)
	gctx, err := h.store.CredentialsContext(PlatformContext(context.Background()), admin)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := h.store.BeginMFAEnrolment(gctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	code, _ := auth.TOTPCode(secret, now)
	recovery, err := h.store.ConfirmMFAEnrolment(gctx, admin, code)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, code, recovery string }{
		{"recovery code", recovery[0], "true"},
		{"authenticator", mustTOTP(t, secret, now.Add(30*time.Second)), "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.signIn(t, org.Slug, owner, ownerPW) // the stale cookie
			code, body := h.call(t, c, "", http.MethodPost, "/auth/password",
				`{"email":"`+admin+`","password":"`+pw+`"}`)
			var res struct {
				MFARequired bool   `json:"mfaRequired"`
				Challenge   string `json:"challenge"`
			}
			if code != http.StatusOK || json.Unmarshal([]byte(body), &res) != nil || !res.MFARequired {
				t.Fatalf("password = %d: %s", code, body)
			}
			code, body = h.call(t, c, "", http.MethodPost, "/auth/mfa",
				`{"challenge":"`+res.Challenge+`","code":"`+tc.code+`","recovery":`+tc.recovery+`}`)
			if code != http.StatusOK {
				t.Fatalf("second factor = %d: %s", code, body)
			}
			if got := h.landedIn(t, c); got["global"] != true {
				t.Errorf("landed in %v, want Global", got["slug"])
			}
		})
	}
}

func mustTOTP(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	code, err := auth.TOTPCode(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	return code
}
