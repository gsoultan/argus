//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

/*
The agent runs with ProtectSystem=strict (packaging/systemd/argus-agent.service):
/etc is read only to it. A pool's or a database proxy's files live in
/etc/argus/dbproxy and /etc/systemd/system, so writing them from the agent
itself failed every setup with "mkdir /etc/argus: read-only file system".

So every write, removal and mkdir of those files goes to `argus-agent
dbproxy-file`, run as root in a transient unit of its own (outside the
sandbox), one operation on stdin. The helper refuses any path that is not one
of the pools' own: it is what keeps the hole the sandbox opens for this one
feature to these files.
*/

// dbproxyFileOp is one change to a pool's or proxy's files.
type dbproxyFileOp struct {
	// Op is "write", "remove" or "mkdir".
	Op   string      `json:"op"`
	Path string      `json:"path"`
	Body string      `json:"body,omitempty"`
	Mode os.FileMode `json:"mode,omitempty"`
}

const (
	dbproxyEtcDir  = "/etc/argus/dbproxy"
	dbproxyUnitDir = "/etc/systemd/system"
	// dbproxyFileMax bounds one helper request: a TLS key or a CA bundle
	// is the largest file a pool or proxy has.
	dbproxyFileMax = 1 << 20
	// dbproxyFileTimeout bounds one helper run.
	dbproxyFileTimeout = 30 * time.Second
)

var dbproxyUnitFile = regexp.MustCompile(`^argus-dbproxy-[0-9]{1,5}\.service$`)

// dbproxyPathAllowed reports whether op may touch its path on the server:
// a file directly in /etc/argus/dbproxy, an argus-dbproxy unit, or, for
// mkdir, one of those two directories.
func dbproxyPathAllowed(op dbproxyFileOp) error {
	p := op.Path
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%q is not a clean absolute path", p)
	}
	if op.Op == "mkdir" {
		if p == dbproxyEtcDir || p == dbproxyUnitDir {
			return nil
		}
		return fmt.Errorf("%s is not a directory argus-dbproxy uses", p)
	}
	dir, base := filepath.Dir(p), filepath.Base(p)
	switch {
	case dir == dbproxyEtcDir && base != "" && !strings.HasPrefix(base, "."):
		return nil
	case dir == dbproxyUnitDir && dbproxyUnitFile.MatchString(base):
		return nil
	}
	return fmt.Errorf("%s is not a file of argus-dbproxy's", p)
}

// applyDBProxyFileOp carries out op on this process's view of the disk.
func applyDBProxyFileOp(op dbproxyFileOp) error {
	switch op.Op {
	case "mkdir":
		if err := os.MkdirAll(op.Path, 0o755); err != nil {
			return err
		}
		if filepath.Base(op.Path) == filepath.Base(dbproxyEtcDir) {
			return traversable(filepath.Dir(op.Path))
		}
		return nil
	case "remove":
		if err := os.Remove(op.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case "write":
		if op.Mode != 0o600 && op.Mode != 0o644 {
			return fmt.Errorf("mode %o is not one argus-dbproxy's files have", op.Mode)
		}
		return writeExact(op.Path, []byte(op.Body), op.Mode)
	}
	return fmt.Errorf("unknown file operation %q", op.Op)
}

// traversable lets every account pass through dir, /etc/argus, to the
// proxies' files in it. The package installs it 0750 root:argus, and a
// proxy's unit runs as a DynamicUser outside that group: it could not open
// its own config, exited, and never made its stats socket. Passing through
// is all that is added: nobody new may list dir or read the other files in
// it, each of which keeps its own mode.
func traversable(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o001 != 0 {
		return nil
	}
	return os.Chmod(dir, fi.Mode().Perm()|0o001)
}

// RunDBProxyFile is `argus-agent dbproxy-file`: one dbproxyFileOp on stdin,
// carried out if its path is one of argus-dbproxy's. Errors go to stderr.
func RunDBProxyFile(stdin io.Reader, stderr io.Writer) int {
	var op dbproxyFileOp
	if err := json.NewDecoder(io.LimitReader(stdin, dbproxyFileMax+4096)).Decode(&op); err != nil {
		fmt.Fprintln(stderr, "the request could not be read:", err)
		return 2
	}
	if err := dbproxyPathAllowed(op); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := applyDBProxyFileOp(op); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// dbproxyFileHelper runs each operation in `argus-agent dbproxy-file`, as
// root in a transient unit, outside the agent's sandbox.
func dbproxyFileHelper(executable string) func(ctx context.Context, op dbproxyFileOp) error {
	return func(ctx context.Context, op dbproxyFileOp) error {
		if len(op.Body) > dbproxyFileMax {
			return fmt.Errorf("%s is too large to write", op.Path)
		}
		in, err := json.Marshal(op)
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, dbproxyFileTimeout)
		defer cancel()
		cmd := exec.CommandContext(cctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
			"--service-type=exec", "--description=Argus pooling files", executable, "dbproxy-file")
		var stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), io.Discard, &stderr
		cmd.WaitDelay = helperWaitDelay
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("%s %s: %s", op.Op, op.Path, tail([]byte(msg), 400))
		}
		return nil
	}
}

// fileOp carries out op through h.Files, or here when the host has none
// (tests, whose Root is a temporary directory).
func (h dbproxyHost) fileOp(op dbproxyFileOp) error {
	if h.Files == nil {
		return applyDBProxyFileOp(op)
	}
	return h.Files(context.Background(), op)
}

func (h dbproxyHost) write(path, body string, mode os.FileMode) error {
	return h.fileOp(dbproxyFileOp{Op: "write", Path: path, Body: body, Mode: mode})
}

func (h dbproxyHost) remove1(path string) error {
	return h.fileOp(dbproxyFileOp{Op: "remove", Path: path})
}

func (h dbproxyHost) mkdir(path string) error {
	return h.fileOp(dbproxyFileOp{Op: "mkdir", Path: path})
}
