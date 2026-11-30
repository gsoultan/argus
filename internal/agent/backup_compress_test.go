package agent

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// pg_dump's --compress for each method. Every dump used to be gzip 6, one
// core flat out: an 86 GB database took far longer than Postgres needs to
// read it.
func TestDumpCompress(t *testing.T) {
	for _, c := range []struct {
		method string
		level  int
		want   string
	}{
		{"", 0, "6"},
		{tunnel.CompressionGzip, 0, "6"},
		{tunnel.CompressionGzip, 3, "3"},
		{tunnel.CompressionGzip, 12, "6"},
		{tunnel.CompressionZstd, 0, "zstd:1"},
		{tunnel.CompressionZstd, 3, "zstd:3"},
		{tunnel.CompressionZstd, 40, "zstd:1"},
		{"brotli", 0, "6"},
	} {
		if got := dumpCompress(c.method, c.level); got != c.want {
			t.Errorf("dumpCompress(%q, %d) = %q, want %q", c.method, c.level, got, c.want)
		}
	}
}

// zstd only where both tools are 16 or later: pg_dump 15 has no zstd, and a
// pg_restore 15 could not read the archive back to verify or restore it.
func TestZstdNeedsBothToolsAtSixteen(t *testing.T) {
	for _, c := range []struct{ dump, restore string }{
		{"15.8", "16.4"}, {"16.4", "15.8"}, {"9.6.24", "9.6.24"}, {"", ""},
	} {
		if zstdUsable(c.dump, c.restore, "/nonexistent/pg_dump") {
			t.Errorf("zstd with pg_dump %q and pg_restore %q", c.dump, c.restore)
		}
	}
	if toolMajor("16.4") != 16 || toolMajor("17") != 17 || toolMajor("x") != 0 {
		t.Error("toolMajor")
	}
}

// The probe tells a pg_dump built with zstd from one without, without a
// server: the installed one, when there is one at 16 or later.
func TestPGDumpHasZstd(t *testing.T) {
	bin, err := pgTool("pg_dump")
	if err != nil {
		t.Skip("pg_dump is not installed")
	}
	out, err := exec.Command(bin, "--version").Output()
	if err != nil || toolMajor(toolVersion(string(out))) < 16 {
		t.Skip("pg_dump before 16 has no zstd")
	}
	if !pgDumpHasZstd(bin) {
		t.Error("the installed pg_dump 16+ was not seen to have zstd")
	}
}

// A dump asks the catalog how to compress, and anything but a clear zstd
// (the helper failing, an old helper's answer, gzip) is gzip, which every
// pg_restore reads.
func TestDumpCompressionFollowsTheCatalog(t *testing.T) {
	for _, c := range []struct {
		name string
		out  string
		err  error
		want string
	}{
		{"zstd", `{"dumpVersion":"16.4","compression":"zstd"}`, nil, tunnel.CompressionZstd},
		{"gzip", `{"dumpVersion":"15.8","compression":"gzip"}`, nil, tunnel.CompressionGzip},
		{"failed", ``, errors.New("exit status 1"), tunnel.CompressionGzip},
		{"unreadable", `nope`, nil, tunnel.CompressionGzip},
		{"older helper", `{"dumpVersion":"16.4"}`, nil, tunnel.CompressionGzip},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked PGBackupRequest
			j := &backupJob{cfg: BackupConfig{Tool: func(_ context.Context, req PGBackupRequest, _ io.Reader, stdout, _ io.Writer) error {
				asked = req
				if c.err != nil {
					return c.err
				}
				_, err := io.WriteString(stdout, c.out)
				return err
			}}, b: tunnel.GrantBackup{Port: 5432, AdminUser: "postgres"}}
			if got := j.compression(t.Context()); got != c.want {
				t.Fatalf("compression = %q, want %q", got, c.want)
			}
			if asked.Op != "catalog" {
				t.Fatalf("asked the helper for %q", asked.Op)
			}
		})
	}
	// The request carries the method to the helper intact.
	r, err := DecodePGBackupRequest(EncodePGBackupRequest(PGBackupRequest{Op: "dump", Method: tunnel.CompressionZstd}))
	if err != nil || r.Method != tunnel.CompressionZstd {
		t.Fatalf("method lost on the command line: %+v %v", r, err)
	}
}
