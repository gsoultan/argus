//go:build linux

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type linuxSpace struct {
	executable string
	stateDir   string
}

func hostSpacePlatform(executable, stateDir string) spacePlatform {
	return &linuxSpace{executable: executable, stateDir: stateDir}
}

func (p *linuxSpace) supported() string {
	switch {
	case os.Geteuid() != 0:
		return "the agent is not running as root, so it cannot see every folder"
	case !systemdRunning():
		return "this server does not run systemd, which finding what uses its space needs"
	}
	return ""
}

// scan runs `argus-agent space-scan` outside the agent's sandbox, at idle
// I/O and CPU priority so a walk of a busy server's disks waits for
// everything else, and reads the report it prints.
func (p *linuxSpace) scan(ctx context.Context, req SpaceScanRequest) (SpaceReport, error) {
	dir := filepath.Join(p.stateDir, spaceDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return SpaceReport{}, err
	}
	reqPath := filepath.Join(dir, "scan.json")
	if err := writeFileAtomic(reqPath, mustJSON(req), 0o600); err != nil {
		return SpaceReport{}, err
	}
	cmd := exec.CommandContext(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
		"--service-type=exec", "--description=Argus disk space scan",
		"--property=IOSchedulingClass=idle", "--property=Nice=19", "--property=CPUSchedulingPolicy=idle",
		p.executable, "space-scan", "--req", reqPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return SpaceReport{}, fmt.Errorf("finding what uses the disks failed: %s", tail([]byte(msg), 400))
	}
	var r SpaceReport
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
		return SpaceReport{}, fmt.Errorf("cannot read the scan's report: %w", err)
	}
	return r, nil
}

// RunSpaceScan is `argus-agent space-scan`: walk every filesystem and print
// the report.
func RunSpaceScan(reqPath string, stdout io.Writer) int {
	var req SpaceScanRequest
	if b, err := os.ReadFile(reqPath); err != nil || json.Unmarshal(b, &req) != nil {
		fmt.Fprintln(os.Stderr, "space-scan: the request cannot be read")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), spaceScanTimeout)
	defer cancel()
	r := scanHostSpace(ctx, liveRoots)
	r.bounded()
	if err := json.NewEncoder(stdout).Encode(r); err != nil {
		return 1
	}
	return 0
}

// scanHostSpace walks every disk readDisks finds, the root first.
func scanHostSpace(ctx context.Context, roots sysRoots) SpaceReport {
	start := time.Now()
	disks := readDisks(roots)
	mounts := mountPoints(roots.proc)
	swaps := swapFiles(roots.proc)
	r := SpaceReport{Filesystems: []SpaceFS{}}
	for _, d := range disks {
		if len(r.Filesystems) >= maxSpaceFS {
			break
		}
		w := spaceWalk{ctx: ctx, mounts: mounts, swaps: swaps, inodes: map[[2]uint64]bool{},
			largest: largestFiles{n: maxSpaceLargest}}
		f := w.walk(d.Mount)
		f.FS, f.Total, f.Used, f.Avail = d.FS, d.Total, d.Used, d.Avail
		r.Filesystems = append(r.Filesystems, f)
	}
	r.ScannedAt = time.Now().UTC()
	r.Took = time.Since(start).Milliseconds()
	return r
}

// spaceWalk is one filesystem's walk, as `du -x` counts: allocated blocks,
// a file linked twice once, nothing on another filesystem or below another
// mount point.
type spaceWalk struct {
	ctx     context.Context
	mounts  map[string]bool
	swaps   map[string]bool
	dev     uint64
	inodes  map[[2]uint64]bool
	largest largestFiles
	out     SpaceFS
	stopped bool
}

func (w *spaceWalk) walk(mount string) SpaceFS {
	w.out = SpaceFS{Mount: mount}
	var st syscall.Stat_t
	if err := syscall.Lstat(mount, &st); err != nil {
		w.out.Unreadable++
		w.out.Dirs, w.out.Largest = []SpaceDir{}, []SpaceFile{}
		return w.out
	}
	w.dev = uint64(st.Dev)
	root := &spaceNode{name: mount}
	w.dir(mount, root)
	w.out.Counted, w.out.Files = root.bytes, root.files
	w.out.Partial = w.stopped
	w.out.Dirs = spaceDirs(root, mount, w.swaps)
	w.out.Largest = w.largest.files
	if w.out.Largest == nil {
		w.out.Largest = []SpaceFile{}
	}
	return w.out
}

// dir sums the folder at p into n.
func (w *spaceWalk) dir(p string, n *spaceNode) {
	w.out.Folders++
	f, err := os.Open(p)
	if err != nil {
		w.out.Unreadable++
		return
	}
	defer f.Close()
	for {
		if w.ctx.Err() != nil {
			w.stopped = true
			return
		}
		names, err := f.Readdirnames(512)
		for _, name := range names {
			w.entry(p, name, n)
		}
		if err != nil {
			if err != io.EOF {
				w.out.Unreadable++
			}
			return
		}
	}
}

func (w *spaceWalk) entry(parent, name string, n *spaceNode) {
	p := path.Join(parent, name)
	var st syscall.Stat_t
	if syscall.Lstat(p, &st) != nil {
		return
	}
	n.items++
	size := st.Blocks * 512
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		if uint64(st.Dev) != w.dev || w.mounts[p] {
			w.out.Skipped = append(w.out.Skipped, p)
			return
		}
		c := &spaceNode{name: name, bytes: size}
		w.dir(p, c)
		n.children = append(n.children, c)
		n.bytes += c.bytes
		n.files += c.files
	default:
		if st.Nlink > 1 && st.Mode&syscall.S_IFMT == syscall.S_IFREG {
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if w.inodes[key] {
				return
			}
			if len(w.inodes) < maxSpaceInodes {
				w.inodes[key] = true
			}
		}
		n.bytes += size
		n.files++
		if st.Mode&syscall.S_IFMT == syscall.S_IFREG && size > 0 {
			w.largest.offer(SpaceFile{Path: p, Bytes: size,
				Modified: time.Unix(st.Mtim.Sec, st.Mtim.Nsec).UTC(), Kind: spaceKind(p, false, w.swaps)})
		}
	}
}

// mountPoints lists every mount point, of any filesystem: a folder that is
// one is not walked into from the filesystem below it, bind mounts of the
// same disk included.
func mountPoints(proc string) map[string]bool {
	out := map[string]bool{}
	f, err := os.Open(filepath.Join(proc, "self/mountinfo"))
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 5 {
			out[unescapeMount(fields[4])] = true
		}
	}
	return out
}

// swapFiles lists the swap files in use (not partitions).
func swapFiles(proc string) map[string]bool {
	out := map[string]bool{}
	b, err := os.ReadFile(filepath.Join(proc, "swaps"))
	if err != nil {
		return out
	}
	for i, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if i == 0 || len(fields) < 2 || fields[1] != "file" {
			continue
		}
		out[unescapeMount(fields[0])] = true
	}
	return out
}
