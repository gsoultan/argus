package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// withDataRoot moves the data folders under a temporary root holding dirs.
func withDataRoot(t *testing.T, dirs ...string) string {
	t.Helper()
	root := t.TempDir()
	old := dataRoot
	dataRoot = root
	t.Cleanup(func() { dataRoot = old })
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, d, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDataDirsOf(t *testing.T) {
	cases := map[string][]string{
		"postgresql-16":       {"/var/lib/postgresql/16", "/etc/postgresql/16"},
		"postgresql-16:amd64": {"/var/lib/postgresql/16", "/etc/postgresql/16"},
		"postgresql15-server": {"/var/lib/pgsql/15"},
		"redis-server":        {"/var/lib/redis", "/etc/redis"},
		"mysql-server-8.0":    {"/var/lib/mysql"},
		// Clients and the common package keep nothing of their own.
		"postgresql-client-16": nil,
		"postgresql-common":    nil,
		"memcached":            nil,
	}
	for name, want := range cases {
		if got := dataDirsOf(name); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// A folder another server still installed uses is never offered: removing
// mariadb-server must not take mysql-server's /var/lib/mysql.
func TestDataDirCandidatesSkipShared(t *testing.T) {
	got := dataDirCandidates([]string{"mariadb-server", "postgresql-16"}, []string{"mysql-server-8.0", "postgresql-17"})
	var paths []string
	for _, d := range got {
		paths = append(paths, d.Path)
	}
	if strings.Join(paths, ",") != "/etc/postgresql/16,/var/lib/postgresql/16" {
		t.Errorf("candidates = %v", paths)
	}
}

func pgRemoveRun() *scriptedRun {
	return (&scriptedRun{}).
		on("apt-get -s -q -o Debug::NoLocking=1 autoremove", "", 0).
		on("apt-get -s -q -o Debug::NoLocking=1 remove", "Purg postgresql-16 [16.4]\nPurg postgresql [16+257]\n", 0).
		on("du -s -k -x", "2048\t/x\n", 0)
}

// Keeping the data is the default: the preview says where it stays, the
// removal does not purge, and nothing is deleted.
func TestPreviewRemoveKeepsDataByDefault(t *testing.T) {
	withDataRoot(t, "/var/lib/postgresql/16")
	r := pgRemoveRun()
	pv, _, err := previewChange(context.Background(), r.run, aptManager{}, tunnel.SoftwareRemove,
		[]tunnel.SoftwareItem{{Name: "postgresql-16"}}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Blocked != "" || !pv.KeepsData || pv.Purge || pv.PurgeAllowed || pv.DeleteData {
		t.Fatalf("preview = %+v", pv)
	}
	if len(pv.DataDirs) != 1 || pv.DataDirs[0].Path != "/var/lib/postgresql/16" || pv.DataDirs[0].SizeKB != 2048 {
		t.Errorf("data dirs = %+v (only folders that exist are listed)", pv.DataDirs)
	}
}

// Deleting data purges, lists the folders, and the folders are part of the
// hash: a yes to deleting one folder is not a yes to deleting another.
func TestPreviewDeleteDataHashesFolders(t *testing.T) {
	withDataRoot(t, "/var/lib/postgresql/16")
	r := pgRemoveRun()
	pv, _, err := previewChange(context.Background(), r.run, aptManager{}, tunnel.SoftwareRemove,
		[]tunnel.SoftwareItem{{Name: "postgresql-16"}}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Blocked != "" || !pv.Purge || !pv.PurgeAllowed || !pv.DeleteData || len(pv.DataDirs) != 1 {
		t.Fatalf("preview = %+v", pv)
	}
	if !r.ran("apt-get -s -q -o Debug::NoLocking=1 remove --purge") {
		t.Error("deleting data did not simulate a purge")
	}
	more := pv
	more.DataDirs = append(append([]tunnel.DataDir{}, pv.DataDirs...), tunnel.DataDir{Path: "/etc/postgresql/16"})
	if changesHash(pv) == changesHash(more) {
		t.Error("another folder to delete hashes the same")
	}
	keep, _, _ := previewChange(context.Background(), pgRemoveRun().run, aptManager{}, tunnel.SoftwareRemove,
		[]tunnel.SoftwareItem{{Name: "postgresql-16"}}, false, false)
	if changesHash(keep) == pv.Hash {
		t.Error("keeping and deleting the data hash the same")
	}
}

func TestPreviewDeleteDataNeedsData(t *testing.T) {
	r := (&scriptedRun{}).
		on("apt-get -s -q -o Debug::NoLocking=1 autoremove", "", 0).
		on("apt-get -s -q -o Debug::NoLocking=1 remove", "Purg memcached [1.6.14]\n", 0)
	pv, _, err := previewChange(context.Background(), r.run, aptManager{}, tunnel.SoftwareRemove,
		[]tunnel.SoftwareItem{{Name: "memcached"}}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pv.Blocked, "no data to delete") {
		t.Errorf("blocked = %q", pv.Blocked)
	}
	if _, _, err := previewChange(context.Background(), r.run, aptManager{}, tunnel.SoftwareInstall,
		[]tunnel.SoftwareItem{{Name: "memcached"}}, false, true); err == nil {
		t.Error("deleting data on an install was accepted")
	}
}

func TestDeleteDataDirs(t *testing.T) {
	root := withDataRoot(t, "/var/lib/postgresql/16", "/var/lib/redis")
	// A link is someone's own layout: never followed, never deleted.
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "/etc/postgresql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "/etc/postgresql/16")); err != nil {
		t.Fatal(err)
	}
	r := (&scriptedRun{}).on("dpkg-query", "redis-server\t5:7.0.15\tamd64\tinstall ok installed\n", 0)
	var log bytes.Buffer
	deleted, kept := deleteDataDirs(context.Background(), r.run, aptManager{}, []tunnel.DataDir{
		{Path: "/var/lib/postgresql/16", Package: "postgresql-16"},
		{Path: "/etc/postgresql/16", Package: "postgresql-16"},
		// Not a folder the table names for the package: never deleted.
		{Path: "/var/lib/redis/../../..", Package: "postgresql-16"},
		{Path: "/home", Package: "postgresql-16"},
	}, &log)
	if strings.Join(deleted, ",") != "/var/lib/postgresql/16" {
		t.Errorf("deleted = %v\n%s", deleted, log.String())
	}
	if len(kept) != 2 {
		t.Errorf("kept = %v", kept)
	}
	if _, err := os.Stat(filepath.Join(root, "/var/lib/postgresql/16")); !os.IsNotExist(err) {
		t.Error("the approved folder is still there")
	}
	if _, err := os.Stat(target); err != nil {
		t.Error("a linked folder's target was touched")
	}
	if _, err := os.Stat(filepath.Join(root, "/var/lib/redis")); err != nil {
		t.Error("another server's data was touched")
	}
}
