package control

import (
	"context"
	"strings"
	"testing"
)

// The cloud identity is every organization's; only Global, where Argus is
// managed, may see or change it. The default organization is an
// organization like the others.
func TestCloudIdentityIsPlatformOnly(t *testing.T) {
	if platformScope(context.Background()) {
		t.Error("no organization on the context was taken for Global")
	}
	if platformScope(WithTenant(context.Background(), &Tenant{ID: DefaultTenantID})) {
		t.Error("the default organization was let in")
	}
	if platformScope(WithTenant(context.Background(), &Tenant{ID: "a1b2c3d4e5f6"})) {
		t.Error("another organization was let in")
	}
	if !platformScope(WithTenant(context.Background(), &Tenant{ID: "g1b2c3d4e5f6", Global: true})) {
		t.Error("Global was refused")
	}
}

// In an organization there is no Cloud identities setting, so a missing
// identity says who sets it and where, rather than sending an admin to look.
func TestCloudIdentityNextStepNamesWhoSetsIt(t *testing.T) {
	global := WithTenant(context.Background(), &Tenant{ID: "g1b2c3d4e5f6", Global: true})
	if got := cloudIdentityNextStep(global, "aws"); !strings.Contains(got, "Global › Cloud identities") {
		t.Errorf("Global: %q", got)
	}
	for _, ctx := range []context.Context{PlatformContext(context.Background()),
		WithTenant(context.Background(), &Tenant{ID: "a1b2c3d4e5f6"})} {
		got := cloudIdentityNextStep(ctx, "aws")
		if !strings.Contains(got, "users who manage Argus") || !strings.Contains(got, "Global › Cloud identities") {
			t.Errorf("an organization: %q", got)
		}
	}
}
