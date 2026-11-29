package control

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
	ARGUS_TEST_DATABASE_URL=postgres://argus:argus@localhost:5433/argus?sslmode=disable \
	  go test -run Service ./internal/control/
*/

// servicesTenant makes an organization of its own, so these tests can switch
// its services without touching the default organization other tests use.
func servicesTenant(t *testing.T, s *Store) (*Tenant, context.Context) {
	t.Helper()
	ctx := context.Background()
	tn, err := s.CreateTenant(ctx, NewTenant{Slug: unique("svc")[:20], Name: "Services test"}, "platform@corp.example")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	return tn, WithTenant(ctx, tn)
}

func onServices(t *testing.T, s *Store, id string) []Service {
	t.Helper()
	states, err := s.TenantServices(context.Background(), id)
	if err != nil {
		t.Fatalf("TenantServices: %v", err)
	}
	var on []Service
	for _, st := range states {
		if st.On {
			on = append(on, st.Service)
		}
	}
	return on
}

// A new organization starts with Assets alone, and the upgrade never runs
// on it: nothing is switched on at the next start either.
func TestNewOrganizationStartsWithAssetsOnly(t *testing.T) {
	s := testStore(t)
	tn, _ := servicesTenant(t, s)
	if on := onServices(t, s, tn.ID); len(on) != 0 {
		t.Fatalf("a new organization has %v on; it should have Assets alone", on)
	}
	if err := s.backfillServices(context.Background()); err != nil {
		t.Fatalf("backfillServices: %v", err)
	}
	if on := onServices(t, s, tn.ID); len(on) != 0 {
		t.Fatalf("the next start switched %v on for an organization created after services existed", on)
	}
}

// The upgrade switches on what an organization already uses, and only that,
// marks those switches as its own (never touching the audit chain, which an
// upgrade must leave as it was), and never runs again: a service switched off later
// stays off. This is what keeps an existing install looking the same.
func TestServicesUpgradeKeepsWhatAnOrganizationUses(t *testing.T) {
	s := testStore(t)
	tn, tctx := servicesTenant(t, s)

	// What the organization had before services existed: a Kafka broker on
	// a server, and a website check.
	asset, err := s.CreateAsset(tctx, AssetInput{Hostname: unique("kf"), Address: "192.0.2.20", Port: 22,
		Protocol: "ssh", Principals: []string{"ubuntu"}})
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}
	if _, err := s.CreateDatabase(tctx, Database{AssetID: asset.ID, Engine: tunnel.EngineKafka,
		Name: "orders.", Host: "127.0.0.1", Port: 9092}, "admin@corp.example"); err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	if _, err := s.db(tctx).Exec(tctx, `INSERT INTO checks (kind, name, created_by) VALUES ('website', 'shop', 'admin@corp.example')`); err != nil {
		t.Fatalf("insert check: %v", err)
	}
	// As if this organization existed before the upgrade.
	if _, err := s.pool.Exec(tctx, `DELETE FROM argus_platform.services_upgrade WHERE tenant_id = $1`, tn.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.backfillServices(context.Background()); err != nil {
		t.Fatalf("backfillServices: %v", err)
	}
	on := onServices(t, s, tn.ID)
	if !slices.Equal(on, []Service{ServiceBrokers, ServiceWebsites}) {
		t.Fatalf("upgrade switched on %v; want exactly brokers and websites", on)
	}

	states, err := s.TenantServices(context.Background(), tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range states {
		if st.On && st.Source != "upgrade" {
			t.Errorf("%s was switched on by %q; the upgrade should say it was the upgrade", st.Service, st.Source)
		}
	}

	// Later switched off (here directly, since it is in use): the next start
	// must not bring it back.
	if _, err := s.pool.Exec(tctx, `DELETE FROM argus_platform.tenant_services WHERE tenant_id = $1 AND service = 'websites'`, tn.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.backfillServices(context.Background()); err != nil {
		t.Fatalf("backfillServices again: %v", err)
	}
	if on := onServices(t, s, tn.ID); slices.Contains(on, ServiceWebsites) {
		t.Fatal("a second start switched websites back on after it was switched off")
	}
}

// The install's own organization keeps every service: a single-organization
// install has nobody above it to ask.
func TestDefaultOrganizationHasEveryService(t *testing.T) {
	s := testStore(t)
	if on := onServices(t, s, DefaultTenantID); !slices.Equal(on, AllServices) {
		t.Fatalf("default organization has %v on; want every service", on)
	}
}

// Switching a service off is refused while something uses it, and says what;
// switching it on and off again is recorded in the organization's chain.
func TestServiceCannotBeSwitchedOffWhileInUse(t *testing.T) {
	s := testStore(t)
	tn, tctx := servicesTenant(t, s)
	ctx := context.Background()

	if err := s.SetService(ctx, tn, ServiceWebsites, true, "platform@corp.example"); err != nil {
		t.Fatalf("switch on: %v", err)
	}
	if _, err := s.db(tctx).Exec(tctx, `INSERT INTO checks (kind, name, created_by) VALUES ('website', 'shop', 'admin@corp.example')`); err != nil {
		t.Fatalf("insert check: %v", err)
	}
	err := s.SetService(ctx, tn, ServiceWebsites, false, "platform@corp.example")
	var inUse *ErrServiceInUse
	if !errors.As(err, &inUse) {
		t.Fatalf("switching off a service in use: err = %v, want ErrServiceInUse", err)
	}
	if len(inUse.Items) != 1 || inUse.Items[0].Count != 1 || inUse.Items[0].What != "website checks" {
		t.Fatalf("in use says %+v; want 1 website check", inUse.Items)
	}
	if _, err := s.db(tctx).Exec(tctx, `DELETE FROM checks`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetService(ctx, tn, ServiceWebsites, false, "platform@corp.example"); err != nil {
		t.Fatalf("switch off once unused: %v", err)
	}
	events, err := s.AuditEvents(tctx, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range events {
		if e.Target == "websites" {
			actions = append(actions, e.Action+" by "+e.ActorEmail)
		}
	}
	slices.Sort(actions)
	want := []string{"service.disabled by platform@corp.example", "service.enabled by platform@corp.example"}
	if !slices.Equal(actions, want) {
		t.Fatalf("chain says %v; want %v", actions, want)
	}
}

// A route of a service that is off answers 404, as if it did not exist; the
// database list hides the entries of the half that is off.
func TestServiceOffRoutesAnswerNotFound(t *testing.T) {
	a, s, h, fixtureDB, admin := dbFixture(t)
	ctx := context.Background()
	if w := do(t, h, http.MethodGet, "/api/v1/cloud/accounts", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("cloud with every service on: %d %s", w.Code, w.Body)
	}
	pg := []Database{fixtureDB}
	broker, err := s.CreateDatabase(ctx, Database{AssetID: pg[0].AssetID, Engine: tunnel.EngineKafka,
		Name: "events.", Host: "127.0.0.1", Port: 9092}, admin)
	if err != nil {
		t.Fatalf("CreateDatabase kafka: %v", err)
	}

	// Cloud and Brokers off for this organization, as the cache holds it.
	a.serviceSwitches.put(DefaultTenantID, map[Service]bool{ServiceDatabases: true}, time.Now())

	for _, p := range []string{"/api/v1/cloud/accounts", "/api/v1/websites", "/api/v1/networks", "/api/v1/secrets/servers"} {
		if w := do(t, h, http.MethodGet, p, "admin-token", ""); w.Code != http.StatusNotFound {
			t.Errorf("GET %s with its service off: %d, want 404", p, w.Code)
		}
	}
	if w := do(t, h, http.MethodGet, "/api/v1/databases/"+broker.ID, "admin-token", ""); w.Code != http.StatusNotFound {
		t.Errorf("a broker with Brokers off: %d, want 404", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/api/v1/databases/"+pg[0].ID, "admin-token", ""); w.Code != http.StatusOK {
		t.Errorf("a database with Databases on: %d %s, want 200", w.Code, w.Body)
	}
	w := do(t, h, http.MethodGet, "/api/v1/databases", "admin-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d", w.Code)
	}
	if body := w.Body.String(); strings.Contains(body, broker.ID) {
		t.Error("the list shows a broker while Brokers is off")
	}
	if w := do(t, h, http.MethodPost, "/api/v1/databases", "admin-token",
		`{"assetId":"`+pg[0].AssetID+`","engine":"kafka","host":"127.0.0.1","port":9092}`); w.Code != http.StatusNotFound {
		t.Errorf("adding a broker with Brokers off: %d, want 404", w.Code)
	}
	// Assets is always on.
	if w := do(t, h, http.MethodGet, "/api/v1/assets", "admin-token", ""); w.Code != http.StatusOK {
		t.Errorf("assets: %d, want 200", w.Code)
	}
	// Nothing of a service is let in when neither half is on.
	a.serviceSwitches.put(DefaultTenantID, map[Service]bool{}, time.Now())
	if w := do(t, h, http.MethodGet, "/api/v1/databases", "admin-token", ""); w.Code != http.StatusNotFound {
		t.Errorf("databases with Databases and Brokers off: %d, want 404", w.Code)
	}
}
