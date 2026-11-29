//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus/wire"
)

/*
	ARGUS_TEST_PITR=1 go test -run PITR ./internal/agent/   (as root, with Postgres installed)
*/

func TestWALFileNames(t *testing.T) {
	const seg = 16 << 20
	for _, c := range []struct {
		tl     int
		hi, lo uint64
		want   string
	}{
		{1, 0, 0x2000028, "000000010000000000000002"},
		{1, 0x1, 0xFF000000, "0000000100000001000000FF"},
		{3, 0x2A, 0x01000000, "000000030000002A00000001"},
	} {
		if got := walFile(c.tl, c.hi, c.lo, seg); got != c.want {
			t.Errorf("walFile(%d, %X/%X) = %s, want %s", c.tl, c.hi, c.lo, got, c.want)
		}
	}
}

func TestPITRValidation(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	ok := []tunnel.PGAdminOp{
		{Kind: tunnel.AdminPITREnable},
		{Kind: tunnel.AdminPITRRestore, PITR: &tunnel.PGPITRSpec{Target: "2026-11-29T11:00:00Z", Port: 15432}},
		{Kind: tunnel.AdminPITRDrop, PITR: &tunnel.PGPITRSpec{Copy: "20261129T110000Z-15432"}},
	}
	for _, op := range ok {
		if err := tunnel.ValidatePGPITR(&op, now); err != nil {
			t.Errorf("%s: %v", op.Kind, err)
		}
	}
	bad := []tunnel.PGAdminOp{
		{Kind: tunnel.AdminPITRRestore, PITR: &tunnel.PGPITRSpec{Target: "2026-11-29T13:00:00Z", Port: 15432}}, // the future
		{Kind: tunnel.AdminPITRRestore, PITR: &tunnel.PGPITRSpec{Target: "yesterday", Port: 15432}},
		{Kind: tunnel.AdminPITRRestore, PITR: &tunnel.PGPITRSpec{Target: "2026-11-29T11:00:00Z", Port: 80}},
		{Kind: tunnel.AdminPITRDrop, PITR: &tunnel.PGPITRSpec{Copy: "../../etc"}},
		{Kind: tunnel.AdminPITRBase, PITR: &tunnel.PGPITRSpec{Keep: 500}},
	}
	for _, op := range bad {
		if tunnel.ValidatePGPITR(&op, now) == nil {
			t.Errorf("accepted %s %+v", op.Kind, op.PITR)
		}
	}
}

// The whole of point-in-time recovery on a real, throwaway Postgres: turn
// archiving on, take a base backup, write before and after a moment, and
// restore a copy of the server as of that moment. The copy holds exactly
// what was there then; the live server is untouched and keeps running.
func TestPITRRestoresTheServerAsItWasAtAMoment(t *testing.T) {
	if os.Getenv("ARGUS_TEST_PITR") == "" || os.Geteuid() != 0 {
		t.Skip("set ARGUS_TEST_PITR=1 and run as root, with Postgres installed and a postgres account")
	}
	major := 0
	for v := 18; v >= 13; v-- {
		if _, err := os.Stat("/usr/lib/postgresql/" + strconv.Itoa(v) + "/bin/initdb"); err == nil {
			major = v
			break
		}
	}
	if major == 0 {
		t.Skip("no Postgres installed under /usr/lib/postgresql")
	}
	bin := "/usr/lib/postgresql/" + strconv.Itoa(major) + "/bin/"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	work, err := os.MkdirTemp("/tmp", "argus-pitr-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	if err := os.Chmod(work, 0o755); err != nil {
		t.Fatal(err)
	}
	asPG := func(name string, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "runuser", append([]string{"-u", "postgres", "--", name}, args...)...).CombinedOutput()
		return string(out), err
	}
	if out, err := exec.Command("chown", "postgres:postgres", work).CombinedOutput(); err != nil {
		t.Fatalf("chown: %s", out)
	}
	agentBin := filepath.Join(work, "argus-agent")
	if out, err := exec.Command("go", "build", "-o", agentBin, "github.com/gsoultan/argus/cmd/argus-agent").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	data, sock := filepath.Join(work, "data"), filepath.Join(work, "sock")
	if out, err := asPG("mkdir", "-p", sock); err != nil {
		t.Fatal(out)
	}
	if out, err := asPG(bin+"initdb", "-D", data, "-A", "trust", "-U", "postgres"); err != nil {
		t.Fatalf("initdb: %s", out)
	}
	port := freePort(t)
	opts := "-p " + strconv.Itoa(port) + " -k " + sock + " -c listen_addresses=''"
	if out, err := asPG(bin+"pg_ctl", "-D", data, "-o", opts, "-l", filepath.Join(work, "log"), "-w", "start"); err != nil {
		t.Fatalf("start: %s", out)
	}
	t.Cleanup(func() { _, _ = asPG(bin+"pg_ctl", "-D", data, "-m", "immediate", "stop") })

	archive := filepath.Join(work, "archive")
	helper := func(op string, spec tunnel.PGPITRSpec) PITRResult {
		t.Helper()
		in, _ := json.Marshal(PITRRequest{Op: op, Socket: sock, Port: port, Spec: spec, Root: archive})
		cmd := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", agentBin, "pg-pitr")
		cmd.Stdin = bytes.NewReader(in)
		out, _ := cmd.Output()
		var res PITRResult
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("%s: unreadable answer %q", op, out)
		}
		return res
	}
	sql := func(port int, socket, q string) string {
		t.Helper()
		cfg, _ := wire.ParseConfig("dbname=postgres sslmode=disable user=postgres")
		cfg.Host, cfg.Port = socket, uint16(port)
		c, err := pgConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("connect %d: %v", port, err)
		}
		defer c.Close(context.WithoutCancel(ctx))
		var out string
		if err := c.QueryRow(ctx, q).Scan(&out); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return out
	}

	if r := helper("base", tunnel.PGPITRSpec{Keep: 3}); r.OK || !strings.Contains(r.Error, "not on yet") {
		t.Fatalf("a base backup before archiving: %+v", r)
	}
	r := helper("enable", tunnel.PGPITRSpec{Keep: 3})
	if !r.OK || !r.State.Pending || r.State.Archiving {
		t.Fatalf("enable: %+v", r)
	}
	if out, err := asPG(bin+"pg_ctl", "-D", data, "-o", opts, "-l", filepath.Join(work, "log"), "-w", "restart"); err != nil {
		t.Fatalf("restart: %s", out)
	}
	if r := helper("status", tunnel.PGPITRSpec{}); !r.OK || !r.State.Archiving {
		t.Fatalf("after the restart: %+v", r)
	}

	cfg, _ := wire.ParseConfig("dbname=postgres sslmode=disable user=postgres")
	cfg.Host, cfg.Port = sock, uint16(port)
	live, err := pgConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close(context.WithoutCancel(ctx))
	run := func(q string) {
		t.Helper()
		if _, err := live.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	run("CREATE TABLE orders (id int)")
	run("INSERT INTO orders SELECT generate_series(1, 1)")
	if r := helper("base", tunnel.PGPITRSpec{Keep: 3}); !r.OK || len(r.State.Bases) != 1 || r.State.Bases[0].StartWAL == "" {
		t.Fatalf("base: %+v", r)
	}
	run("INSERT INTO orders SELECT generate_series(2, 11)")
	time.Sleep(1200 * time.Millisecond)
	moment := time.Now().UTC().Truncate(time.Second)
	time.Sleep(1200 * time.Millisecond)
	run("INSERT INTO orders SELECT generate_series(12, 111)")
	run("SELECT pg_switch_wal()")
	// Wait until the segment holding the moment is archived.
	for i := 0; ; i++ {
		if r := helper("status", tunnel.PGPITRSpec{}); r.OK && r.State.LastArchived != "" {
			if at, _ := time.Parse(time.RFC3339, r.State.LastArchived); at.After(moment) {
				break
			}
		}
		if i > 30 {
			t.Fatal("the WAL after the moment was never archived")
		}
		time.Sleep(500 * time.Millisecond)
	}

	copyPort := freePort(t)
	r = helper("restore", tunnel.PGPITRSpec{Target: moment.Format(time.RFC3339), Port: copyPort})
	if !r.OK || len(r.State.Copies) != 1 || !r.State.Copies[0].Running {
		t.Fatalf("restore: %+v", r)
	}
	copyDir := filepath.Join(archive, "copies", r.State.Copies[0].Name)
	if got := sql(copyPort, copyDir, "SELECT count(*)::text FROM orders"); got != "11" {
		t.Errorf("the copy as of the moment holds %s orders, want the 11 written before it", got)
	}
	if got := sql(port, sock, "SELECT count(*)::text FROM orders"); got != "111" {
		t.Errorf("the live server holds %s orders, want all 111: a restore must not touch it", got)
	}
	if r := helper("drop", tunnel.PGPITRSpec{Copy: r.State.Copies[0].Name}); !r.OK || len(r.State.Copies) != 0 {
		t.Fatalf("drop: %+v", r)
	}
	if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
		t.Error("the copy's directory is still there")
	}
}
