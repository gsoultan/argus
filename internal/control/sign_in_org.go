package control

import (
	"context"
	"errors"
	"fmt"

	"github.com/gsoultan/caduceus"
)

// Which organization a sign-in lands in, found from the address alone.
//
// The sign-in form used to ask for an organization's short name, which
// nobody remembers and which a person in one organization should never
// have to know. The control plane already knows where an address has an
// account: the memberships index. So a sign-in that names no organization
// is placed by it:
//
//   - one of Global's users goes to Global, where the platform is run;
//   - otherwise the organization the person chose to open at sign-in, if
//     they chose one and are still in it;
//   - otherwise the first of their organizations, in the order the
//     organization menu lists them (the default organization first, then
//     by name).
//
// An address that two organizations each made an account for is two
// identities with two passwords (see shared_people.go). Each is a
// candidate, and the password decides which one is meant: the sign-in
// tries them in turn, so whoever knows one of the passwords gets that
// identity and nothing of the other's.
//
// The index only ever offers less than the truth: every candidate is
// confirmed against the organizations' own tables by OrganizationsFor, and
// the password is then checked by Authenticate in the organization picked,
// exactly as when the organization was typed.

// maxSignInIdentities bounds how many passwords one sign-in checks. Each is
// a full argon2 verification, and the address is the caller's to choose.
const maxSignInIdentities = 4

// SignInTenants returns, for each identity that uses email, the
// organization a sign-in as that identity should land in. Empty when the
// address is in no enabled organization; the caller then checks the
// password against the default organization, which refuses it at the same
// cost as any other wrong password.
//
// prefer, when set, is the organization the request already pointed at (a
// cookie from a session that expired): an identity that is still in it
// lands there, so signing in again returns to the same place.
func (s *Store) SignInTenants(ctx context.Context, email string, prefer *Tenant) ([]*Tenant, error) {
	email = normaliseEmail(email)
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT m.home_tenant, t.global, m.home_tenant = 'default', lower(t.name)
		  FROM argus_platform.memberships m
		  JOIN argus_platform.tenants t ON t.id = m.home_tenant
		 WHERE m.email = $1 AND m.tenant_id = m.home_tenant AND t.disabled_at IS NULL
		 ORDER BY t.global DESC, m.home_tenant = 'default' DESC, lower(t.name), m.home_tenant
		 LIMIT $2`, email, maxSignInIdentities)
	if err != nil {
		return nil, err
	}
	var homes []string
	for rows.Next() {
		var (
			id        string
			g, d      bool
			sortLabel string
		)
		if err := rows.Scan(&id, &g, &d, &sortLabel); err != nil {
			rows.Close()
			return nil, err
		}
		homes = append(homes, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]*Tenant, 0, len(homes))
	for _, id := range homes {
		home, err := s.tenantByIDOrDefault(ctx, id)
		if err != nil {
			continue
		}
		list, err := s.OrganizationsFor(WithTenant(ctx, home), email)
		if err != nil || len(list) == 0 {
			continue
		}
		pick, err := s.pickSignInTenant(ctx, email, home.ID, list, prefer)
		if err != nil {
			return nil, err
		}
		out = append(out, pick)
	}
	return out, nil
}

// pickSignInTenant chooses among one identity's organizations, which
// OrganizationsFor has already confirmed and ordered.
func (s *Store) pickSignInTenant(ctx context.Context, email, homeID string, list []Membership, prefer *Tenant) (*Tenant, error) {
	find := func(id string) *Tenant {
		for i := range list {
			if list[i].ID == id {
				t := list[i].Tenant
				return &t
			}
		}
		return nil
	}
	// Back where a session that ended was, so the page it was on opens.
	if prefer != nil {
		if t := find(prefer.ID); t != nil {
			return t, nil
		}
	}
	// Global's users run the platform; that is where they start.
	for i := range list {
		if list[i].Global {
			t := list[i].Tenant
			return &t, nil
		}
	}
	chosen, err := s.SignInDefault(ctx, email, homeID)
	if err != nil {
		return nil, err
	}
	if t := find(chosen); t != nil {
		return t, nil
	}
	t := list[0].Tenant
	return &t, nil
}

// SignInDefault is the id of the organization the identity (email, homeID)
// chose to open at sign-in, or "" for none.
func (s *Store) SignInDefault(ctx context.Context, email, homeID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		SELECT tenant_id FROM argus_platform.sign_in_defaults
		 WHERE email = $1 AND home_tenant = $2`, normaliseEmail(email), homeID).Scan(&id)
	if errors.Is(err, caduceus.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ErrNotSignInChoice refuses opening at sign-in an organization the person
// is not in, or Global, which its users open anyway.
var ErrNotSignInChoice = errors.New("you can only choose one of your organizations")

// SetSignInDefault records which organization the signed-in identity opens
// at sign-in: slug "" forgets the choice. The organization must be one the
// organization menu offers them.
func (s *Store) SetSignInDefault(ctx context.Context, email, slug string) (*Tenant, error) {
	local, err := s.Account(ctx, email)
	if err != nil {
		return nil, err
	}
	homeID := homeIDOf(ctx, local)
	email = normaliseEmail(email)
	if slug == "" {
		_, err := s.pool.Exec(ctx, `
			DELETE FROM argus_platform.sign_in_defaults WHERE email = $1 AND home_tenant = $2`,
			email, homeID)
		return nil, err
	}
	list, err := s.OrganizationsFor(ctx, email)
	if err != nil {
		return nil, err
	}
	var target *Tenant
	for i := range list {
		if list[i].Slug == slug && !list[i].Global {
			t := list[i].Tenant
			target = &t
		}
	}
	if target == nil {
		return nil, ErrNotSignInChoice
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO argus_platform.sign_in_defaults (email, home_tenant, tenant_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (email, home_tenant) DO UPDATE
		   SET tenant_id = EXCLUDED.tenant_id, set_at = now()`,
		email, homeID, target.ID); err != nil {
		return nil, fmt.Errorf("save sign-in organization: %w", err)
	}
	return target, nil
}
