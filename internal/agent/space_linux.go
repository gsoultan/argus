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
	size := int64(st.Blocks) * 512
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
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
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
				Modified: time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)).UTC(), Kind: spaceKind(p, false, w.swaps)})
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

// remove runs `argus-agent space-delete` outside the agent's sandbox, which
// cannot write most of the disk, and reads what it did from its output.
func (p *linuxSpace) remove(ctx context.Context, plan SpaceDeletePlan) (SpaceRunStatus, error) {
	dir := filepath.Join(p.stateDir, spaceDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return SpaceRunStatus{}, err
	}
	planPath := filepath.Join(dir, "delete-"+plan.ID+".json")
	if err := writeFileAtomic(planPath, mustJSON(plan), 0o600); err != nil {
		return SpaceRunStatus{}, err
	}
	defer os.Remove(planPath)
	cmd := exec.CommandContext(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
		"--service-type=exec", "--description=Argus file deletion", p.executable, "space-delete", "--plan", planPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var st SpaceRunStatus
	if err := json.Unmarshal(stdout.Bytes(), &st); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		return SpaceRunStatus{}, fmt.Errorf("deleting the files failed: %s", tail([]byte(msg), 400))
	}
	return st, nil
}

// RunSpaceDelete is `argus-agent space-delete`: check each file of the plan
// again and delete the ones still as the walk saw them, printing what it did.
func RunSpaceDelete(planPath string, stdout io.Writer) int {
	var plan SpaceDeletePlan
	if b, err := os.ReadFile(planPath); err != nil || json.Unmarshal(b, &plan) != nil {
		fmt.Fprintln(os.Stderr, "space-delete: the plan cannot be read")
		return 2
	}
	if err := validSpaceRequest(plan.SpaceDeleteRequest); err != nil {
		fmt.Fprintln(os.Stderr, "space-delete:", err)
		return 2
	}
	d := spaceDeleter{stateDir: plan.StateDir, swaps: swapFiles("/proc"), open: openFiles("/proc", plan.Files)}
	st := d.run(plan.Files)
	if err := json.NewEncoder(stdout).Encode(st); err != nil {
		return 1
	}
	return 0
}

// spaceDeleter deletes files after checking each again. root is "" on a
// server and a fixture tree in tests; every path it is given is without it.
type spaceDeleter struct {
	root     string
	stateDir string
	swaps    map[string]bool
	// open maps a path a running program holds to that program.
	open map[string]string
}

func (d spaceDeleter) run(files []SpaceFile) SpaceRunStatus {
	st := SpaceRunStatus{State: RunDone}
	for _, f := range files {
		if why := d.check(f); why != "" {
			st.Skipped = append(st.Skipped, SpaceSkipped{Path: f.Path, Why: why})
			continue
		}
		if err := os.Remove(d.root + f.Path); err != nil {
			st.Skipped = append(st.Skipped, SpaceSkipped{Path: f.Path, Why: "could not be deleted: " + err.Error()})
			continue
		}
		st.Removed = append(st.Removed, SpaceRemoved{Path: f.Path, Bytes: f.Bytes, Modified: f.Modified})
		st.Freed += f.Bytes
	}
	switch {
	case len(st.Removed) == 0:
		st.State, st.Message = RunFailed, "nothing was deleted: every file was left alone, each with why"
	case len(st.Skipped) > 0:
		st.Message = fmt.Sprintf("deleted %d of %d files; the rest were left alone, each with why",
			len(st.Removed), len(files))
	}
	return st
}

// check says why f must be left alone, or "" when it may go.
func (d spaceDeleter) check(f SpaceFile) string {
	if !path.IsAbs(f.Path) || path.Clean(f.Path) != f.Path {
		return "not a plain absolute path"
	}
	if why := spaceRefuse(f.Path, d.stateDir, d.swaps); why != "" {
		return why
	}
	real := d.root + f.Path
	dir := filepath.Dir(real)
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir {
		return "its folder is reached through a symlink, or is gone"
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(real, &st); err != nil {
		return "it is gone already"
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return "no longer a regular file"
	}
	if int64(st.Blocks)*512 != f.Bytes || !time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)).UTC().Equal(f.Modified.UTC()) {
		return "it changed since the scan"
	}
	if st.Nlink > 1 {
		return "it has other names, which keep its space"
	}
	if who, ok := d.open[f.Path]; ok {
		return "open in " + who + ", which keeps its space until it lets go"
	}
	return ""
}

// openFiles finds which of files a running program holds open, by each
// process's open descriptors.
func openFiles(proc string, files []SpaceFile) map[string]string {
	want := make(map[string]bool, len(files))
	for _, f := range files {
		want[f.Path] = true
	}
	out := map[string]string{}
	procs, err := os.ReadDir(proc)
	if err != nil {
		return out
	}
	for _, e := range procs {
		pid := e.Name()
		if pid == "" || pid[0] < '0' || pid[0] > '9' {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, pid, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(proc, pid, "fd", fd.Name()))
			if err != nil || !want[target] {
				continue
			}
			comm, _ := os.ReadFile(filepath.Join(proc, pid, "comm"))
			out[target] = fmt.Sprintf("%s (pid %s)", strings.TrimSpace(string(comm)), pid)
		}
	}
	return out
}
