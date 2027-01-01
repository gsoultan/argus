package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

func TestBackupNamePatternIsCheckedBeforeItIsSaved(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		ok      bool
		why     string
	}{
		{"", true, ""},
		{"{db}_{type}_{YYYYMMDD}_{HHmmss}", true, ""},
		{"{server}/{db}/{YYYY}/{MM}/{db}-{type}-{DD}T{HH}{mm}{ss}", true, ""},
		{"nightly.{engine}.{YY}{MM}{DD}.{id}", true, ""},
		{"{db}_{date}", false, "{date} is not a placeholder"},
		{"{db} {YYYYMMDD}", false, "letters, digits"},
		{"../{db}_{YYYYMMDD}", false, "dot"},
		{"{db}/../{YYYYMMDD}", false, "dot"},
		{"/{db}_{YYYYMMDD}", false, "both sides"},
		{"{db}//{YYYYMMDD}", false, "both sides"},
		{"{db}_{YYYYMMDD}/", false, "both sides"},
		{"{db}\\{YYYYMMDD}", false, "letters, digits"},
		{".hidden_{YYYYMMDD}", false, "dot"},
		{"sales_backup", false, "same name"},
		{strings.Repeat("{db}", 41), false, "up to 160"},
	} {
		err := ValidBackupNamePattern(tc.pattern)
		if (err == nil) != tc.ok || (err != nil && !strings.Contains(err.Error(), tc.why)) {
			t.Errorf("%q: %v", tc.pattern, err)
		}
	}
}

func TestBackupNameRendersEachPlaceholder(t *testing.T) {
	at := time.Date(2026, 12, 23, 2, 0, 7, 0, time.UTC)
	v := backupNameVars{DB: "Sales DB", Server: "db1.example.com", Engine: "postgres",
		Kind: tunnel.BackupKindFull, ID: "0a1b2c3d-4e5f-6789-abcd-ef0123456789", At: at}
	if got := RenderBackupName("{db}_{type}_{YYYYMMDD}_{HHmmss}", v); got != "Sales_DB_full_20261223_020007" {
		t.Fatalf("got %q", got)
	}
	if got := RenderBackupName("{server}/{engine}/{YYYY}-{MM}-{DD}/{YY}{HH}{mm}{ss}-{id}", v); got != "db1_example_com/postgres/2026-12-23/26020007-0a1b2c3d" {
		t.Fatalf("got %q", got)
	}
	// {type} tells the kinds apart, and a selective full from a whole one.
	for kind, want := range map[string]string{tunnel.BackupKindFull: "full", tunnel.BackupKindDifferential: "diff",
		tunnel.BackupKindIncremental: "incr", "": "full"} {
		v.Kind = kind
		if got := RenderBackupName("{type}", v); got != want {
			t.Errorf("%q: got %q, want %q", kind, got, want)
		}
	}
	v.Kind, v.Selective = tunnel.BackupKindFull, true
	if got := RenderBackupName("{type}", v); got != "part" {
		t.Errorf("selective: %q", got)
	}
	// A database or host name cannot add a folder or leave one.
	v.DB, v.Server = "../../etc/passwd", "/"
	if got := RenderBackupName("{db}_{server}", v); got != "etc_passwd_x" {
		t.Errorf("got %q", got)
	}
}

// A scheduled backup that leaves the server is stored under the name its
// schedule's pattern gives it. A name already used, by a backup Argus keeps
// or by a file Argus did not write, is never overwritten: the backup's id is
// added. Deleting a backup frees its name.
func TestBackupsAreStoredUnderTheSchedulesFileName(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	root := t.TempDir()
	dir, err := storage.NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	a.SetStorage(nil)
	a.SetRecordingDir(dir)
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	body := []byte("an encrypted archive")
	agent := &dumpAgent{t: t, pub: pub, body: body}
	a.openAgent = agent.open
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}

	// The console saves the pattern; one it cannot use is refused.
	put := func(pattern string) int {
		return do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/backup-schedule", "admin-token",
			`{"enabled":true,"every":"daily","atHour":2,"destination":"control","keepLast":14,"namePattern":"`+pattern+`"}`).Code
	}
	if c := put("{db}_{date}"); c != http.StatusBadRequest {
		t.Fatalf("an unknown placeholder: %d", c)
	}
	if c := put("{db}_{type}_{YYYYMMDD}"); c != http.StatusOK {
		t.Fatalf("save: %d", c)
	}
	if sc, _ := s.BackupSchedule(ctx, db.ID); sc.NamePattern != "{db}_{type}_{YYYYMMDD}" {
		t.Fatalf("saved: %+v", sc)
	}

	stored := func(b DatabaseBackup) string {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(b.StorageKey())))
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("%s: %v", b.StorageKey(), err)
		}
		return filepath.Base(b.StorageKey())
	}
	run := func() DatabaseBackup {
		t.Helper()
		b, err := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestControl, BackupPlan{})
		if err != nil || b.State != "done" {
			t.Fatalf("backup: %+v %v", b, err)
		}
		return b
	}
	idPart := func(b DatabaseBackup) string { return strings.ReplaceAll(b.ID, "-", "")[:8] }

	first := run()
	name := "ledger_full_" + first.StartedAt.Local().Format("20060102")
	if got := stored(first); got != name+".argusdump" || first.FileName != name+".argusdump" {
		t.Fatalf("first: %q (%q)", got, first.FileName)
	}
	// The download is saved under the same name.
	dl := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/backups/"+first.ID+"/download", "admin-token", "")
	if dl.Code != http.StatusOK || !strings.Contains(dl.Header().Get("Content-Disposition"), name+".argusdump") {
		t.Fatalf("download: %d %q", dl.Code, dl.Header().Get("Content-Disposition"))
	}

	// The same day again: the name is taken by a backup Argus keeps.
	second := run()
	if got := stored(second); got != name+"_"+idPart(second)+".argusdump" {
		t.Fatalf("second: %q", got)
	}
	if got := stored(first); got != name+".argusdump" {
		t.Fatalf("the first backup's file changed: %q", got)
	}

	// Deleting the first frees its name; a file Argus did not write under
	// it is still never overwritten.
	if err := a.deleteBackup(ctx, db, first, admin, "test"); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, "backups", db.ID, name+".argusdump")
	if err := os.WriteFile(foreign, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	third := run()
	if got := stored(third); got != name+"_"+idPart(third)+".argusdump" {
		t.Fatalf("third: %q", got)
	}
	if got, _ := os.ReadFile(foreign); string(got) != "someone else's" {
		t.Fatalf("a file Argus did not write was overwritten: %q", got)
	}
	_ = os.Remove(foreign)
	fourth := run()
	if got := stored(fourth); got != name+".argusdump" {
		t.Fatalf("a freed name was not used again: %q", got)
	}

	// Without a pattern, Argus's own naming.
	if c := put(""); c != http.StatusOK {
		t.Fatalf("clear: %d", c)
	}
	plain := run()
	if plain.StorageKey() != "backups/"+db.ID+"/"+plain.ID+".argusdump" || plain.FileName != "" {
		t.Fatalf("plain: %q %q", plain.StorageKey(), plain.FileName)
	}
	stored(plain)
}

// Two backups, of any databases, can never be given one name in one place,
// even when they race for it: the reservation is a unique index.
func TestOneBackupFileNamePerPlace(t *testing.T) {
	_, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	asset, _ := enrolledAsset(t, s, h)
	var rows []DatabaseBackup
	for _, n := range []string{"one", "two"} {
		db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
			Port: 5432, Name: n}, admin)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.StartBackup(ctx, db.ID, admin, "", tunnel.BackupDestControl)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, b)
	}
	key := unique("nightly") + ".argusdump"
	if ok, err := s.ReserveBackupFile(ctx, rows[0].ID, key); !ok || err != nil {
		t.Fatalf("first: %v %v", ok, err)
	}
	if ok, err := s.ReserveBackupFile(ctx, rows[1].ID, key); ok || err != nil {
		t.Fatalf("second took a name in use: %v %v", ok, err)
	}
	// A failed backup holds no name.
	if _, err := s.FinishBackup(ctx, rows[0].ID, tunnel.BackupResult{Stage: "dump", Error: "x"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReserveBackupFile(ctx, rows[1].ID, key); !ok || err != nil {
		t.Fatalf("after the first failed: %v %v", ok, err)
	}
}

// What nameBackupFile asks of a destination: anything but a clear "not
// there" keeps the name from being used.
type probeFiles struct {
	storage.Uploader
	err error
}

func (p probeFiles) PutKey(context.Context, string, string) (string, error) { return "", nil }
func (p probeFiles) Delete(context.Context, string) error                   { return nil }
func (p probeFiles) Get(context.Context, string) (io.ReadCloser, error) {
	if p.err != nil {
		return nil, p.err
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func TestAnUnreadableDestinationNeverGivesAwayAName(t *testing.T) {
	ctx := context.Background()
	if backupFileTaken(ctx, probeFiles{err: os.ErrNotExist}, "k") {
		t.Fatal("a name nothing has is free")
	}
	if !backupFileTaken(ctx, probeFiles{}, "k") {
		t.Fatal("a name a file has is taken")
	}
	if !backupFileTaken(ctx, probeFiles{err: os.ErrPermission}, "k") {
		t.Fatal("a destination that cannot say counts as taken")
	}
}

// A backup started by hand can be given its own name for that one run,
// over the schedule's pattern, or Argus's own naming with "". A pattern
// that cannot be used is refused before anything runs. Before, Backup now
// always took the schedule's pattern.
func TestBackupNowNamesItsOwnFile(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	root := t.TempDir()
	dir, err := storage.NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	a.SetStorage(nil)
	a.SetRecordingDir(dir)
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	agent := &dumpAgent{t: t, pub: pub, body: []byte("an encrypted archive")}
	a.openAgent = agent.open
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if c := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/backup-schedule", "admin-token",
		`{"enabled":true,"every":"daily","atHour":2,"destination":"control","keepLast":14,"namePattern":"{db}_{type}_{YYYYMMDD}"}`).Code; c != http.StatusOK {
		t.Fatalf("schedule: %d", c)
	}
	if c := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/backups", "admin-token",
		`{"destination":"control","namePattern":"{db}_{date}"}`).Code; c != http.StatusBadRequest {
		t.Fatalf("an unknown placeholder was accepted: %d", c)
	}
	run := func(pattern *string) DatabaseBackup {
		t.Helper()
		b, err := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestControl, BackupPlan{NamePattern: pattern})
		if err != nil || b.State != "done" {
			t.Fatalf("backup: %+v %v", b, err)
		}
		return b
	}
	own := "before-upgrade/{db}_{YYYYMMDD}_{HHmmss}"
	b := run(&own)
	want := "before-upgrade/ledger_" + b.StartedAt.Local().Format("20060102_150405") + ".argusdump"
	if b.StorageKey() != "backups/"+db.ID+"/"+want {
		t.Fatalf("own name: %q", b.StorageKey())
	}
	empty := ""
	if b := run(&empty); b.StorageKey() != "backups/"+db.ID+"/"+b.ID+".argusdump" {
		t.Fatalf("Argus's own naming: %q", b.StorageKey())
	}
	if b := run(nil); !strings.HasPrefix(filepath.Base(b.StorageKey()), "ledger_full_") {
		t.Fatalf("the schedule's pattern: %q", b.StorageKey())
	}
}
