//go:build !windows

package agent

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The watch reads a MySQL server's binlog settings and, while a binlog
// reader is attached, names it. A reader is made with mysqlbinlog
// --stop-never when it is installed; without it only the settings are
// checked.
func TestMySQLCDCStatus(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	ctx := context.Background()
	var version string
	if err := root.QueryRow("SELECT VERSION()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	st := myCDCStatus(ctx, root, version)
	if len(st.Missing) > 0 {
		t.Fatalf("root could not read: %v", st.Missing)
	}
	if !st.LogBin || st.Format == "" || st.RowImage == "" {
		t.Fatalf("binlog settings not read: %+v", st)
	}
	if st.Logs == 0 || st.OldestName == "" || st.LogsBytes == 0 {
		t.Fatalf("binary logs not read: %+v", st)
	}

	// Whatever reads the binlog now (a replica, say) is seen, without its
	// port.
	var n int
	if err := root.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE COMMAND LIKE 'Binlog Dump%'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if len(st.Readers) != n {
		t.Fatalf("%d binlog readers, %d seen: %+v", n, len(st.Readers), st.Readers)
	}
	for _, r := range st.Readers {
		if r.User == "" || strings.Count(r.Host, ":") == 1 {
			t.Fatalf("reader not read whole, or kept its port: %+v", r)
		}
	}

	bin, err := exec.LookPath("mysqlbinlog")
	if err != nil {
		t.Log("mysqlbinlog is not installed; the reader is not checked")
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "--read-from-remote-server", "--stop-never", "--protocol=TCP", "-h", "127.0.0.1",
		"-P", strconv.Itoa(port), "-u", "root", "--result-file=/dev/null", st.OldestName)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st = myCDCStatus(ctx, root, version)
		if len(st.Readers) > 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(st.Readers) == 0 || st.Readers[0].User != "root" {
		t.Fatalf("the reader was not seen: %+v", st.Readers)
	}
}

func TestMyCDCHelpers(t *testing.T) {
	for in, want := range map[string]string{"10.0.0.5:51234": "10.0.0.5", "localhost": "localhost",
		"[::1]:40000": "::1", "db.example.com:3306": "db.example.com", "": ""} {
		if got := myClientHost(in); got != want {
			t.Errorf("myClientHost(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct {
		vars map[string]string
		want int64
	}{
		{map[string]string{"binlog_expire_logs_seconds": "259200"}, 259200},
		// MariaDB before 10.6 knows only days, and they may be fractional.
		{map[string]string{"expire_logs_days": "1.5"}, 129600},
		{map[string]string{"binlog_expire_logs_seconds": "0", "expire_logs_days": "7"}, 604800},
		{map[string]string{"binlog_expire_logs_seconds": "0", "expire_logs_days": "0"}, 0},
	} {
		if got := myExpireSeconds(c.vars); got != c.want {
			t.Errorf("myExpireSeconds(%v) = %d, want %d", c.vars, got, c.want)
		}
	}
}
