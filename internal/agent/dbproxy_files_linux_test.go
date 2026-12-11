//go:build linux

package agent

import (
	"bytes"
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// recordFiles routes h's file changes through a recorder that applies them,
// as the dbproxy-file helper does on a server.
func recordFiles(h *dbproxyHost) *[]dbproxyFileOp {
	var ops []dbproxyFileOp
	h.Files = func(_ context.Context, op dbproxyFileOp) error {
		ops = append(ops, op)
		return applyDBProxyFileOp(op)
	}
	return &ops
}

// filesUnder is every regular file under root.
func filesUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			out = append(out, p)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// Creating a pool always failed on a real server with "mkdir /etc/argus:
// read-only file system": the agent runs with ProtectSystem=strict, and it
// wrote the pool's files itself. Every file of a pool, and every removal,
// must now go through h.Files, which on a server is the helper that runs
// outside the sandbox.
func TestDBProxyFilesGoThroughTheHelper(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	ops := recordFiles(&h)
	spec := tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "s3cret-pw", MaxConns: 20, MaxClients: 500}
	if err := h.setup(context.Background(), poolDB, spec, "dba@corp.example"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	var written []string
	for _, op := range *ops {
		if op.Op == "write" {
			written = append(written, op.Path)
		}
	}
	slices.Sort(written)
	if got := filesUnder(t, h.Root); !slices.Equal(got, written) {
		t.Errorf("files on disk %v, but the helper wrote %v", got, written)
	}
	if len(written) != 4 {
		t.Errorf("setup wrote %d files, want 4", len(written))
	}

	*ops = nil
	if err := h.remove(context.Background(), 6433); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got := filesUnder(t, h.Root); len(got) != 0 {
		t.Errorf("left behind %v", got)
	}
	for _, op := range *ops {
		if op.Op != "remove" {
			t.Errorf("remove did %s %s", op.Op, op.Path)
		}
	}
}

// A database proxy is made of the same kind of files, and failed the same way.
func TestDBProxyHubFilesGoThroughTheHelper(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	ops := recordFiles(&h)
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 6440, MaxClients: 100, ClientTLS: true}
	if err := h.hubCreate(context.Background(), op, "admin@corp.example"); err != nil {
		t.Fatalf("create: %v", err)
	}
	var written []string
	for _, o := range *ops {
		if o.Op == "write" {
			written = append(written, o.Path)
		}
	}
	slices.Sort(written)
	if got := filesUnder(t, h.Root); len(got) == 0 || !slices.Equal(got, written) {
		t.Errorf("files on disk %v, but the helper wrote %v", got, written)
	}
}

// The helper runs as root outside the sandbox, so it must touch nothing but
// argus-dbproxy's own files.
func TestDBProxyFileHelperRefusesOtherPaths(t *testing.T) {
	for _, c := range []struct {
		op dbproxyFileOp
		ok bool
	}{
		{dbproxyFileOp{Op: "write", Path: "/etc/argus/dbproxy/6432.json"}, true},
		{dbproxyFileOp{Op: "write", Path: "/etc/argus/dbproxy/6440-orders.ca.pem"}, true},
		{dbproxyFileOp{Op: "remove", Path: "/etc/systemd/system/argus-dbproxy-6432.service"}, true},
		{dbproxyFileOp{Op: "mkdir", Path: "/etc/argus/dbproxy"}, true},
		{dbproxyFileOp{Op: "mkdir", Path: "/etc/systemd/system"}, true},
		{dbproxyFileOp{Op: "write", Path: "/etc/passwd"}, false},
		{dbproxyFileOp{Op: "write", Path: "/etc/argus/dbproxy/../../shadow"}, false},
		{dbproxyFileOp{Op: "write", Path: "/etc/argus/dbproxy/sub/x"}, false},
		{dbproxyFileOp{Op: "write", Path: "/etc/argus/dbproxy/.hidden"}, false},
		{dbproxyFileOp{Op: "write", Path: "/etc/systemd/system/sshd.service"}, false},
		{dbproxyFileOp{Op: "write", Path: "/etc/systemd/system/argus-dbproxy-1.service.d"}, false},
		{dbproxyFileOp{Op: "mkdir", Path: "/etc/cron.d"}, false},
		{dbproxyFileOp{Op: "remove", Path: "etc/argus/dbproxy/6432.json"}, false},
	} {
		if err := dbproxyPathAllowed(c.op); (err == nil) != c.ok {
			t.Errorf("%s %s: allowed=%v, want %v (%v)", c.op.Op, c.op.Path, err == nil, c.ok, err)
		}
	}
	var stderr bytes.Buffer
	in := strings.NewReader(`{"op":"write","path":"/etc/passwd","body":"x","mode":420}`)
	if code := RunDBProxyFile(in, &stderr); code == 0 || !strings.Contains(stderr.String(), "not a file of argus-dbproxy's") {
		t.Errorf("helper wrote /etc/passwd: code %d, %q", code, stderr.String())
	}
}
