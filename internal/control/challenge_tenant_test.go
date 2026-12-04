package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/auth"
)

// The second-factor step is scoped by its challenge.
//
// Since the sign-in form lost its organization box, the console sends no
// X-Argus-Org header. A password that opened Global issued a challenge signed
// for Global, but /auth/mfa carries that challenge only in its body, so the
// request landed in the default organization -- or in whichever one a cookie
// left behind named -- and RedeemMFAChallenge refused it under the wrong key.
// Every code, authenticator or recovery, right or wrong, was refused and
// counted as a failure, until the failure limit locked the super
// administrator out of the console.
func TestSecondFactorStepIsScopedByItsChallenge(t *testing.T) {
	root, err := auth.NewSigner("a-development-secret-of-sufficient-length")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const global, other = "gggggggggggg", "oooooooooooo"
	challenge, _ := root.ForTenant(global).IssueMFAChallenge("boss@northwind.id", time.Minute)
	defaultChallenge, _ := root.IssueMFAChallenge("x@northwind.id", time.Minute)
	staleCookie, _ := root.ForTenant(other).IssueSession(auth.Session{Email: "boss@northwind.id"}, time.Hour)

	cases := []struct {
		name      string
		challenge string
		cookie    string
		wantID    string
	}{
		{"no header, no cookie", challenge, "", global},
		{"a cookie from another organization", challenge, staleCookie, global},
		{"a default-organization challenge", defaultChallenge, staleCookie, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"challenge":"` + tc.challenge + `","code":"123456","recovery":false}`
			r := httptest.NewRequest(http.MethodPost, "/auth/mfa", strings.NewReader(body))
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tc.cookie})
			}
			id, slug, ok := claimedTenant(r)
			if !ok || id != tc.wantID || slug != "" {
				t.Errorf("claimedTenant = (%q, %q, %v), want (%q, \"\", true)", id, slug, ok, tc.wantID)
			}
			// The handler still reads the whole body.
			if got, _ := io.ReadAll(r.Body); string(got) != body {
				t.Errorf("body after peeking = %q, want %q", got, body)
			}
		})
	}
}

// A challenge naming something that cannot be an organization id is refused
// before any lookup, like a cookie that does.
func TestSecondFactorStepRefusesAMalformedOrganization(t *testing.T) {
	root, err := auth.NewSigner("a-development-secret-of-sufficient-length")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	bad, _ := root.ForTenant("Not-An-Id!").IssueMFAChallenge("x@northwind.id", time.Minute)
	r := httptest.NewRequest(http.MethodPost, "/auth/mfa",
		strings.NewReader(`{"challenge":"`+bad+`","code":"1"}`))
	if _, _, ok := claimedTenant(r); ok {
		t.Error("a challenge naming an invalid organization id was accepted")
	}
}
