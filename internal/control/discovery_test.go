package control

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// cleanHost removes a test host so reruns start from the same place.
func cleanHost(t *testing.T, s *Store, hostname string) {
	t.Helper()
	ctx := context.Background()
	_, _ = s.pool.Exec(ctx, `DELETE FROM agents WHERE hostname = $1`, hostname)
	_, _ = s.pool.Exec(ctx, `DELETE FROM assets WHERE agent_hostname = $1 OR hostname = $1`, hostname)
	t.Cleanup(func() {
		_, _ = s.pool.Exec(ctx, `DELETE FROM agents WHERE hostname = $1`, hostname)
		_, _ = s.pool.Exec(ctx, `DELETE FROM assets WHERE agent_hostname = $1 OR hostname = $1`, hostname)
	})
}

func seedDiscovered(t *testing.T, s *Store, hostname string) {
	t.Helper()
	ctx := context.Background()
	// Heartbeat first, as a real agent does: it creates the row and, finding no
	// matching asset, marks it unmatched.
	if err := s.Heartbeat(ctx, hostname, "1.0.0", 0, nil, false, "", nil, nil, nil); err != nil &&
		!errors.Is(err, ErrAgentUnmatched) {
		t.Fatalf("Heartbeat: %v", err)
	}
	if err := s.RecordFacts(ctx, hostname, HostFacts{
		FQDN:      hostname + ".payments.northwind.id",
		MachineID: "mid-" + hostname,
		OS:        "Debian GNU/Linux 13 (trixie)",
		Addresses: []string{"10.20.0.7"},
		SSHPorts:  []int{22, 2222},
		Accounts:  []string{"root", "ops"},
	}); err != nil {
		t.Fatalf("RecordFacts: %v", err)
	}
}

// The gap this feature exists to close: an agent running somewhere the
// inventory has no entry for is a privileged host Argus is not managing, and it
// must be visible rather than a log line.
func TestDiscoveredHostSurfacesUnmanagedMachine(t *testing.T) {
	s := testStore(t)
	cleanHost(t, s, "disc-01")
	seedDiscovered(t, s, "disc-01")

	hosts, err := s.DiscoveredHosts(context.Background(), "unreviewed")
	if err != nil {
		t.Fatalf("DiscoveredHosts: %v", err)
	}
	i := slices.IndexFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == "disc-01" })
	if i < 0 {
		t.Fatal("an agent with no matching asset did not appear in discovery")
	}
	h := hosts[i]
	if h.OS != "Debian GNU/Linux 13 (trixie)" {
		t.Errorf("OS = %q", h.OS)
	}
	if !slices.Equal(h.SSHPorts, []int{22, 2222}) {
		t.Errorf("SSHPorts = %v; a port the inventory does not know is an unmonitored way in", h.SSHPorts)
	}
	if !slices.Equal(h.Accounts, []string{"root", "ops"}) {
		t.Errorf("Accounts = %v", h.Accounts)
	}
	if h.State != "unreviewed" {
		t.Errorf("State = %q, want unreviewed", h.State)
	}
}

// Enrolment must not grant anything. Discovery reports which accounts exist; it
// does not get to decide who may assume them, or anyone able to start an agent
// could grant themselves a login.
func TestEnrolCreatesAssetWithNoPrincipals(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-02")
	seedDiscovered(t, s, "disc-02")

	id, err := s.EnrolHost(ctx, "disc-02", "admin@northwind.id", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	if id == "" {
		t.Fatal("no asset id returned")
	}

	var (
		principals []string
		agentHost  string
		discovered *string
		port       int
	)
	err = s.pool.QueryRow(ctx, `
		SELECT principals, COALESCE(agent_hostname,''), discovered_by, port
		FROM assets WHERE id = $1`, id).
		Scan(&principals, &agentHost, &discovered, &port)
	if err != nil {
		t.Fatalf("read asset: %v", err)
	}
	if len(principals) != 0 {
		t.Errorf("enrolment granted principals %v; it must grant nothing", principals)
	}
	if agentHost != "disc-02" {
		t.Errorf("agent_hostname = %q; coverage would not be tracked", agentHost)
	}
	if discovered == nil || *discovered != "admin@northwind.id" {
		t.Error("discovered_by does not record who enrolled the host")
	}
	if port != 22 {
		t.Errorf("port = %d, want the first reported SSH port", port)
	}

	// Now matched, so it leaves the unreviewed list.
	hosts, _ := s.DiscoveredHosts(ctx, "unreviewed")
	if slices.ContainsFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == "disc-02" }) {
		t.Error("an enrolled host is still listed as unreviewed")
	}
}

// The admin approving a server says who may use it, and those people can reach
// it the moment the approval lands. Before, approval granted nothing and the
// admin who had just added a server was told to "ask an admin".
func TestEnrolGrantsWhatTheAdminPicked(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-05")
	seedDiscovered(t, s, "disc-05")
	who := unique("teammate") + "@northwind.id"

	id, err := s.EnrolHost(ctx, "disc-05", "admin@northwind.id", []string{"ops"}, []string{" " + strings.ToUpper(who) + " "}, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	asset, err := s.AssetByID(ctx, id)
	if err != nil {
		t.Fatalf("AssetByID: %v", err)
	}
	if !slices.Equal(asset.Principals, []string{"ops"}) {
		t.Errorf("principals = %v, want [ops]", asset.Principals)
	}
	ok, err := s.AssignmentAllows(ctx, who, asset.Hostname, "ops")
	if err != nil {
		t.Fatalf("AssignmentAllows: %v", err)
	}
	if !ok {
		t.Error("the teammate picked at approval cannot reach the server")
	}
	// Only what was picked: root was reported by the agent and not chosen.
	if ok, _ := s.AssignmentAllows(ctx, who, asset.Hostname, "root"); ok {
		t.Error("approval granted root, which the admin did not pick")
	}
}

// People with no account to log in as is refused rather than stored, and the
// refusal leaves the host waiting rather than half approved.
func TestEnrolRefusesPeopleWithNoAccount(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-06")
	seedDiscovered(t, s, "disc-06")

	_, err := s.EnrolHost(ctx, "disc-06", "admin@northwind.id", nil, []string{"someone@northwind.id"}, nil, false)
	var invalid ErrInvalidAsset
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want ErrInvalidAsset", err)
	}
	if _, err := s.EnrolHost(ctx, "disc-06", "admin@northwind.id", []string{"bad:name"}, nil, nil, false); !errors.As(err, &invalid) {
		t.Fatalf("a malformed account was accepted: %v", err)
	}
	hosts, _ := s.DiscoveredHosts(ctx, "unreviewed")
	if !slices.ContainsFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == "disc-06" }) {
		t.Error("a refused approval took the host off the waiting list")
	}
}

func TestEnrolIsNotRepeatable(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-03")
	seedDiscovered(t, s, "disc-03")

	if _, err := s.EnrolHost(ctx, "disc-03", "admin@northwind.id", nil, nil, nil, false); err != nil {
		t.Fatalf("first enrol: %v", err)
	}
	_, err := s.EnrolHost(ctx, "disc-03", "someone.else@northwind.id", nil, nil, nil, false)
	if !errors.Is(err, ErrAlreadyReviewed) {
		t.Errorf("second enrol err = %v, want ErrAlreadyReviewed", err)
	}
}

// A dismissal is kept, not deleted: one that leaves no trace is
// indistinguishable from a host nobody ever looked at.
func TestIgnoreKeepsTheDecisionVisible(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-04")
	seedDiscovered(t, s, "disc-04")

	if err := s.IgnoreHost(ctx, "disc-04", "admin@northwind.id", "ephemeral CI runner"); err != nil {
		t.Fatalf("IgnoreHost: %v", err)
	}
	if err := s.IgnoreHost(ctx, "disc-04", "admin@northwind.id", "again"); !errors.Is(err, ErrAlreadyReviewed) {
		t.Errorf("second ignore err = %v, want ErrAlreadyReviewed", err)
	}

	hosts, _ := s.DiscoveredHosts(ctx, "ignored")
	i := slices.IndexFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == "disc-04" })
	if i < 0 {
		t.Fatal("a dismissed host vanished; the decision must stay visible")
	}
	if hosts[i].ReviewNote != "ephemeral CI runner" {
		t.Errorf("ReviewNote = %q; the next reviewer has to redo the work", hosts[i].ReviewNote)
	}
	if hosts[i].ReviewedBy != "admin@northwind.id" {
		t.Errorf("ReviewedBy = %q", hosts[i].ReviewedBy)
	}

	// And it is out of the queue that demands attention.
	unreviewed, _ := s.DiscoveredHosts(ctx, "unreviewed")
	if slices.ContainsFunc(unreviewed, func(h DiscoveredHost) bool { return h.Hostname == "disc-04" }) {
		t.Error("a dismissed host is still unreviewed")
	}
}

// Both directions are gaps and neither implies the other.
func TestCoverageCountsBothKindsOfGap(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-05")

	before, err := s.Coverage(ctx)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	seedDiscovered(t, s, "disc-05")

	after, err := s.Coverage(ctx)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if after.UnreviewedHosts != before.UnreviewedHosts+1 {
		t.Errorf("UnreviewedHosts %d → %d, want +1", before.UnreviewedHosts, after.UnreviewedHosts)
	}
	if after.Assets != before.Assets {
		t.Errorf("an unmanaged host changed the asset count: %d → %d", before.Assets, after.Assets)
	}
}

func TestRecordFactsRequiresHostname(t *testing.T) {
	s := testStore(t)
	if err := s.RecordFacts(context.Background(), "", HostFacts{}); err == nil {
		t.Error("RecordFacts accepted an empty hostname")
	}
}

// A Windows host has no agent available yet, so counting it as an unmonitored
// gap would report something nobody can act on — and reporting those trains
// people to ignore the gaps they can close.
func TestCoverageDoesNotBlameRDPAssetsForHavingNoAgent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	before, err := s.Coverage(ctx)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO assets (hostname, address, protocol, agent_state)
		VALUES ('cov-win-01', '10.0.0.9', 'rdp', 'absent')
		ON CONFLICT (hostname) DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(),
			`DELETE FROM assets WHERE hostname = 'cov-win-01'`)
	})

	after, err := s.Coverage(ctx)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}

	if after.RDPAssets != before.RDPAssets+1 {
		t.Errorf("RDPAssets %d → %d, want +1", before.RDPAssets, after.RDPAssets)
	}
	if after.AssetsUnmonitored != before.AssetsUnmonitored {
		t.Errorf("an RDP asset was counted as an unmonitored gap: %d → %d",
			before.AssetsUnmonitored, after.AssetsUnmonitored)
	}
	// It is still surfaced, just honestly: as awaiting an agent that does not
	// exist rather than as a deployment mistake.
	if after.RDPAwaitingAgent != before.RDPAwaitingAgent+1 {
		t.Errorf("RDPAwaitingAgent %d → %d, want +1",
			before.RDPAwaitingAgent, after.RDPAwaitingAgent)
	}
}

// An SSH asset with no agent is a real gap and must still be counted.
func TestCoverageStillCountsSSHAssetsWithoutAgents(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	before, _ := s.Coverage(ctx)
	_, err := s.pool.Exec(ctx, `
		INSERT INTO assets (hostname, address, protocol, agent_state)
		VALUES ('cov-lin-01', '10.0.0.10', 'ssh', 'absent')
		ON CONFLICT (hostname) DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(),
			`DELETE FROM assets WHERE hostname = 'cov-lin-01'`)
	})

	after, _ := s.Coverage(ctx)
	if after.AssetsUnmonitored != before.AssetsUnmonitored+1 {
		t.Errorf("an SSH asset with no agent was not counted: %d → %d",
			before.AssetsUnmonitored, after.AssetsUnmonitored)
	}
}

// A server approved from the console has no vaulted credential, because
// sessions open through its agent and need none. Editing it -- to add a login
// account, say -- must not demand one.
func TestEditingAnEnrolledServerNeedsNoCredential(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-07")
	seedDiscovered(t, s, "disc-07")

	id, err := s.EnrolHost(ctx, "disc-07", "admin@northwind.id", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	a, err := s.AssetByID(ctx, id)
	if err != nil {
		t.Fatalf("AssetByID: %v", err)
	}
	_, err = s.UpdateAsset(ctx, id, AssetInput{
		Hostname: a.Hostname, Address: a.Address, Port: a.Port, Protocol: "ssh",
		OS: a.OS, Principals: []string{"ops"}, CredentialMode: a.CredentialMode,
	})
	if err != nil {
		t.Fatalf("adding a login account to an approved server failed: %v", err)
	}
}

// An enrolled host that is upgraded must show its new OS. Enrolment copies the
// OS into the asset, and the asset header kept showing Ubuntu 24.04 after the
// host moved to 26.04 while the System card, reading the agent, said 26.04.
func TestRecordFactsKeepsAssetOSCurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-os")
	seedDiscovered(t, s, "disc-os")

	id, err := s.EnrolHost(ctx, "disc-os", "admin@northwind.id", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	assetOS := func() string {
		t.Helper()
		var os string
		if err := s.pool.QueryRow(ctx, `SELECT os FROM assets WHERE id = $1`, id).Scan(&os); err != nil {
			t.Fatalf("read asset: %v", err)
		}
		return os
	}
	if got := assetOS(); got != "Debian GNU/Linux 13 (trixie)" {
		t.Fatalf("OS after enrolment = %q", got)
	}

	if err := s.RecordFacts(ctx, "disc-os", HostFacts{OS: "Debian GNU/Linux 14 (forky)"}); err != nil {
		t.Fatalf("RecordFacts: %v", err)
	}
	if got := assetOS(); got != "Debian GNU/Linux 14 (forky)" {
		t.Errorf("OS after an upgrade = %q; the asset still shows the version it was enrolled with", got)
	}

	// A pass that could not read os-release says nothing about the OS.
	if err := s.RecordFacts(ctx, "disc-os", HostFacts{}); err != nil {
		t.Fatalf("RecordFacts: %v", err)
	}
	if got := assetOS(); got != "Debian GNU/Linux 14 (forky)" {
		t.Errorf("OS after an empty report = %q; it must keep the last known value", got)
	}
}

// A server removed from Argus keeps its row, archived, so its recordings still
// name it. Installing the agent on it again used to be invisible: the
// heartbeat matched the archived row, so the host was "matched" and never
// waited to be added, while Assets hides archived rows. The agent ran and
// nobody could see it. A removed server's agent must wait to be added again.
func TestAReinstalledAgentOnARemovedServerWaitsToBeAdded(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	cleanHost(t, s, "disc-back")
	seedDiscovered(t, s, "disc-back")

	id, err := s.EnrolHost(ctx, "disc-back", "admin@northwind.id", []string{"ops"},
		[]string{"old@northwind.id"}, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	if err := s.ArchiveAsset(ctx, id); err != nil {
		t.Fatalf("ArchiveAsset: %v", err)
	}

	// The agent is installed again and checks in.
	err = s.Heartbeat(ctx, "disc-back", "1.9.9", 0, nil, false, "", nil, nil, nil)
	if !errors.Is(err, ErrAgentUnmatched) {
		t.Fatalf("Heartbeat = %v; a removed server must not count as the agent's asset", err)
	}
	hosts, err := s.DiscoveredHosts(ctx, "unreviewed")
	if err != nil {
		t.Fatalf("DiscoveredHosts: %v", err)
	}
	if !slices.ContainsFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == "disc-back" }) {
		t.Fatal("the reinstalled agent is neither in Assets nor waiting to be added")
	}

	// Adding it again brings the server back, granting only what the admin
	// picks now: whoever could reach it before it was removed cannot.
	again, err := s.EnrolHost(ctx, "disc-back", "admin@northwind.id", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost again: %v", err)
	}
	if _, err := s.AssetByID(ctx, again); err != nil {
		t.Fatalf("the server added again is not live: %v", err)
	}
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM asset_assignments WHERE asset_id = $1::uuid`, again).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d assignments from before the removal came back", n)
	}
	if err := s.Heartbeat(ctx, "disc-back", "1.9.9", 0, nil, false, "", nil, nil, nil); err != nil {
		t.Errorf("Heartbeat after adding it again = %v", err)
	}
}

// Removing a server asks its agent to uninstall, which it does at its next
// check-in or two. Until then it is leaving, not a server to be added.
func TestAnAgentStillUninstallingIsNotWaitingToBeAdded(t *testing.T) {
	_, s, h, _ := enrollAPI(t)
	ctx := context.Background()
	host := unique("disc-leaving")
	cleanEnrollment(t, s, host)
	enrolled(t, s, h, host)
	seedDiscovered(t, s, host)
	id, err := s.EnrolHost(ctx, host, "admin@northwind.id", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("EnrolHost: %v", err)
	}
	if err := s.ArchiveAsset(ctx, id); err != nil {
		t.Fatalf("ArchiveAsset: %v", err)
	}
	if asked, err := s.RequestAgentUninstall(ctx, host, "admin@northwind.id"); err != nil || !asked {
		t.Fatalf("RequestAgentUninstall = %v, %v", asked, err)
	}

	err = s.Heartbeat(ctx, host, "1.9.9", 0, nil, false, "", nil, nil, nil)
	if !errors.Is(err, ErrAgentUnmatched) {
		t.Fatalf("Heartbeat = %v", err)
	}
	hosts, err := s.DiscoveredHosts(ctx, "unreviewed")
	if err != nil {
		t.Fatalf("DiscoveredHosts: %v", err)
	}
	if slices.ContainsFunc(hosts, func(h DiscoveredHost) bool { return h.Hostname == host }) {
		t.Error("an agent on its way out is offered to be added again")
	}
}
