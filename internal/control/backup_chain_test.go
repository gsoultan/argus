package control

import (
	"context"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Backup types: chains of a full and what builds on it, as the control plane
records, keeps and restores them. The agent's side (pg_basebackup and
pg_combinebackup on a real Postgres 17) is in internal/agent.
*/

// chainBackup records a done backup of kind on base, started at.
func chainBackup(t *testing.T, s *Store, dbID, by, kind, base string, at time.Time, res tunnel.BackupResult) DatabaseBackup {
	t.Helper()
	ctx := context.Background()
	b, err := s.StartBackupPlan(ctx, dbID, by, "", "server", BackupPlan{Kind: kind, Format: tunnel.BackupFormatPhysical, BaseID: base})
	if err != nil {
		t.Fatalf("StartBackupPlan: %v", err)
	}
	res.OK, res.Bytes, res.SHA256, res.LocalPath, res.WrappedKey, res.KeyID = true, 10, "ab", "/x/"+b.ID, "w.e", "k"
	if res.Kind == "" {
		res.Kind, res.Format = kind, tunnel.BackupFormatPhysical
	}
	if b, err = s.FinishBackup(ctx, b.ID, res, "", "17.2"); err != nil {
		t.Fatalf("FinishBackup: %v", err)
	}
	if _, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET started_at = $2 WHERE id = $1::uuid`, b.ID, at); err != nil {
		t.Fatal(err)
	}
	b, _ = s.Backup(ctx, b.ID)
	return b
}

func TestBackupChainsAreRecordedAndWalked(t *testing.T) {
	_, s, _, db, admin := dbFixture(t)
	ctx := context.Background()
	now := time.Now()
	full := chainBackup(t, s, db.ID, admin, tunnel.BackupKindFull, "", now.Add(-3*time.Hour), tunnel.BackupResult{})
	if full.ChainID != full.ID || full.BaseID != "" {
		t.Fatalf("a full starts its own chain: %+v", full)
	}
	i1 := chainBackup(t, s, db.ID, admin, tunnel.BackupKindIncremental, full.ID, now.Add(-2*time.Hour), tunnel.BackupResult{})
	i2 := chainBackup(t, s, db.ID, admin, tunnel.BackupKindIncremental, i1.ID, now.Add(-time.Hour), tunnel.BackupResult{})
	if i2.ChainID != full.ID || i2.BaseID != i1.ID || i2.Kind != tunnel.BackupKindIncremental {
		t.Fatalf("an incremental joins its base's chain: %+v", i2)
	}
	chain, err := s.BackupChain(ctx, i2)
	if err != nil || len(chain) != 3 || chain[0].ID != full.ID || chain[1].ID != i1.ID || chain[2].ID != i2.ID {
		t.Fatalf("a restore of the second incremental reads the full and both incrementals: %v %+v", err, chain)
	}
	// The next incremental builds on the newest, a differential on the full.
	if b, _ := s.BackupBase(ctx, db.ID, tunnel.BackupKindIncremental, tunnel.BackupFormatPhysical); b != i2.ID {
		t.Fatalf("incremental base %s, want the newest backup %s", b, i2.ID)
	}
	if b, _ := s.BackupBase(ctx, db.ID, tunnel.BackupKindDifferential, tunnel.BackupFormatPhysical); b != full.ID {
		t.Fatalf("differential base %s, want the full %s", b, full.ID)
	}
	// Deleting the first incremental takes the second with it.
	deps, err := s.BackupDependents(ctx, i1.ID)
	if err != nil || len(deps) != 1 || deps[0].ID != i2.ID {
		t.Fatalf("dependents of the first incremental: %v %+v", err, deps)
	}
	deps, _ = s.BackupDependents(ctx, full.ID)
	if len(deps) != 2 || deps[0].ID != i2.ID {
		t.Fatalf("dependents of the full, newest first: %+v", deps)
	}
	// An incremental whose base had gone became a full: it starts a chain
	// of its own, builds on nothing, and keeps the agent's reason.
	healed := chainBackup(t, s, db.ID, admin, tunnel.BackupKindIncremental, i2.ID, now, tunnel.BackupResult{
		Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatPhysical, Note: "The backup this one would build on is no longer on this server, so this is a full backup"})
	if healed.Kind != tunnel.BackupKindFull || healed.BaseID != "" || healed.ChainID != healed.ID || healed.Note == "" {
		t.Fatalf("a full in place of an incremental: %+v", healed)
	}
	// A backup from an agent that knows no kinds is a logical full.
	old := finishedBackup(t, s, db.ID, admin, now.Add(time.Minute), false)
	if old.Kind != tunnel.BackupKindFull || old.Format != tunnel.BackupFormatLogical || old.ChainID != old.ID {
		t.Fatalf("a plain backup: %+v", old)
	}
}

func TestRetentionKeepsWholeChains(t *testing.T) {
	_, s, _, db, admin := dbFixture(t)
	ctx := context.Background()
	day := 24 * time.Hour
	start := time.Now().Add(-21 * day)
	// Three weeks: a weekly full and six daily incrementals each.
	var chains [][]DatabaseBackup
	for w := range 3 {
		full := chainBackup(t, s, db.ID, admin, tunnel.BackupKindFull, "", start.Add(time.Duration(w*7)*day), tunnel.BackupResult{})
		c := []DatabaseBackup{full}
		for d := 1; d < 7; d++ {
			c = append(c, chainBackup(t, s, db.ID, admin, tunnel.BackupKindIncremental, c[len(c)-1].ID,
				start.Add(time.Duration(w*7+d)*day), tunnel.BackupResult{}))
		}
		chains = append(chains, c)
	}
	// Keep the last 2 fulls and what builds on them: the oldest week goes,
	// whole, its incrementals before its full.
	got, err := s.RetentionCandidates(ctx, db.ID, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 || got[len(got)-1].ID != chains[0][0].ID || got[0].ID != chains[0][6].ID {
		t.Fatalf("keep 2 chains: %d candidates, first %s last %s", len(got), got[0].Kind, got[len(got)-1].Kind)
	}
	// Pinning an incremental pins its chain.
	if _, err := s.PinBackup(ctx, chains[0][3].ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.RetentionCandidates(ctx, db.ID, 1, 0); len(got) != 7 || got[0].ChainID != chains[1][0].ID {
		t.Fatalf("keep 1 with the oldest chain pinned: only the middle chain goes: %d", len(got))
	}
	// Keep 1, and anything newer than 10 days: the middle chain's newest is
	// 8 days old, so it stays.
	if got, _ = s.RetentionCandidates(ctx, db.ID, 1, 10); len(got) != 0 {
		t.Fatalf("keep 1 and 10 days: %d candidates", len(got))
	}
}

func TestScheduleRunsEachKindOnItsRhythm(t *testing.T) {
	_, s, _, db, admin := dbFixture(t)
	ctx := context.Background()
	sched, err := s.SetBackupSchedule(ctx, BackupSchedule{DatabaseID: db.ID, Enabled: true, Every: "weekly", Weekday: 0,
		AtHour: 2, Destination: "server", KeepLast: 4, DiffEvery: "fortnightly"}, admin)
	if err == nil {
		t.Fatalf("an unknown differential rhythm was saved: %+v", sched)
	}
	sched, err = s.SetBackupSchedule(ctx, BackupSchedule{DatabaseID: db.ID, Enabled: true, Every: "weekly", Weekday: 0,
		AtHour: 2, Destination: "server", KeepLast: 4, IncrEvery: "daily", IncrHour: 2}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if !sched.Chains() || sched.FullPlan(tunnel.EnginePostgres).Format != tunnel.BackupFormatPhysical || sched.IncrNextAt == nil || sched.DiffNextAt != nil {
		t.Fatalf("weekly full, daily incremental: %+v", sched)
	}
	if d := sched.Describe(); d != "full every Sunday at 02:00, incremental every day at 02:00" {
		t.Fatalf("described as %q", d)
	}
	// Both due on a Sunday at two: the full wins, and both move on.
	sunday := *sched.NextRunAt
	sched.IncrNextAt = &sunday
	if kind, _ := sched.DueKind(sunday.Add(time.Minute)); kind != tunnel.BackupKindFull {
		t.Fatalf("due together, %s ran instead of the full", kind)
	}
	monday := sunday.Add(24 * time.Hour)
	sched.NextRunAt = func() *time.Time { t := sunday.Add(7 * 24 * time.Hour); return &t }()
	sched.IncrNextAt = &monday
	if kind, _ := sched.DueKind(monday.Add(time.Minute)); kind != tunnel.BackupKindIncremental {
		t.Fatalf("on Monday the incremental is due, not %q", kind)
	}
	// A schedule saved before backup types is a full on its rhythm.
	plain, _ := s.SetBackupSchedule(ctx, BackupSchedule{DatabaseID: db.ID, Enabled: true, Every: "daily", AtHour: 2,
		Destination: "server", KeepLast: 14}, admin)
	if plain.Chains() || plain.DiffEvery != "off" || plain.IncrEvery != "off" || plain.FullPlan(tunnel.EnginePostgres).Format != tunnel.BackupFormatLogical {
		t.Fatalf("a daily full: %+v", plain)
	}
}
