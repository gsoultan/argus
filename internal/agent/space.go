package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

/*
What uses a server's disk space, from the console.

The agent walks each filesystem the way `du -x` does and reports the
folders that hold most of it and its largest files, so the console can say
what filled a disk without anyone opening a shell. Same halves as log
cleanup (logclean.go):

  - The daemon decides when: once a day while the console asks it to, and
    at once when someone presses Scan. It keeps the last report in its state
    folder and sends it on the heartbeat once.

  - The helper walks: `argus-agent space-scan`, as root, through
    `systemd-run --pipe --wait`, at idle I/O priority. Outside the agent's
    sandbox, which hides /home and other people's files; a walk that cannot
    see a folder would put its space in the wrong place.

The walk reads names, sizes, dates and inode numbers. It never opens a file.

A report rides a heartbeat, so it is bounded: a folder is listed only when
it holds a share of its filesystem worth looking at, at most so many under
one parent and so many in all, and the rest is told as a remainder by the
console from the parent's total. Every filesystem keeps its fifty largest
files.
*/

// SpaceReport is what one walk of the server's filesystems found.
type SpaceReport struct {
	ScannedAt time.Time `json:"scanned_at"`
	// Took is how long the walk took, in milliseconds.
	Took int64 `json:"took_ms"`
	// Error is why the last walk failed; the rest is what the walk before
	// it found.
	Error       string    `json:"error,omitempty"`
	Filesystems []SpaceFS `json:"filesystems"`
}

// SpaceFS is one filesystem's walk.
type SpaceFS struct {
	Mount string `json:"mount"`
	FS    string `json:"fs"`
	// Total, Used and Avail are statfs's figures, as the Disks tab shows
	// them.
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
	Avail uint64 `json:"avail"`
	// Counted is what the walk found in files, by allocated blocks, as du
	// counts them. It falls short of Used by the filesystem's own metadata,
	// the root reserve's bookkeeping, and files deleted but still open.
	Counted int64 `json:"counted"`
	Files   int64 `json:"files"`
	Folders int64 `json:"folders"`
	// Unreadable is how many folders the walk could not list.
	Unreadable int `json:"unreadable,omitempty"`
	// Partial says the walk stopped before it finished: it ran out of
	// time. What it found is still listed.
	Partial bool `json:"partial,omitempty"`
	// Dirs are the folders worth a line, the mount first. A folder's
	// parent is always listed before it.
	Dirs []SpaceDir `json:"dirs"`
	// Largest are the largest files, largest first.
	Largest []SpaceFile `json:"largest"`
	// Skipped are filesystems mounted below this one, which the walk does
	// not enter: each is its own SpaceFS when it is a disk.
	Skipped []string `json:"skipped,omitempty"`
}

// SpaceDir is one folder and everything under it on its filesystem.
type SpaceDir struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	// Files is how many files are under it, at any depth.
	Files int64 `json:"files"`
	// Items is how many entries it holds itself: files and folders.
	Items int `json:"items"`
	// Kind is what the folder is for, when the agent can tell: see
	// spaceKind.
	Kind string `json:"kind,omitempty"`
}

// SpaceFile is one large file.
type SpaceFile struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
	Kind     string    `json:"kind,omitempty"`
}

// What a folder or file is for, as far as its path tells. The console
// turns these into advice; "kept" kinds are ones nobody should delete by
// hand.
const (
	SpaceLog       = "log"
	SpaceContainer = "container"
	SpaceDatabase  = "database"
	SpaceSwap      = "swap"
	SpacePackages  = "packages"
	SpaceDump      = "dump"
	SpaceArchive   = "archive"
	SpaceArgus     = "argus"
	SpaceTrash     = "trash"
)

// Bounds on a report, which rides a heartbeat next to everything else.
const (
	maxSpaceFS        = 8
	maxSpaceDirsTotal = 1500
	maxSpaceDirsFS    = 600
	maxSpaceChildren  = 25
	maxSpaceLargest   = 50
	// spaceShare is the least share of a filesystem's counted bytes a
	// folder needs for a line of its own, as a fraction (1/spaceShare).
	spaceShare = 500
	// minSpaceDir is the least a folder needs for a line, however small
	// the filesystem.
	minSpaceDir = 1 << 20
	// maxSpaceInodes bounds the hard-link set: past it a file linked twice
	// may be counted twice, which only overstates a folder.
	maxSpaceInodes = 1 << 20
)

// SpaceOrders is what the control plane says about space on a heartbeat
// reply. Absent from a control plane older than it: the agent then does
// not walk.
type SpaceOrders struct {
	// Scan is whether to walk once a day.
	Scan bool `json:"scan"`
	// ScanID asks for a walk now; the agent reports it back once done.
	ScanID string `json:"scan_id,omitempty"`
	// Run is a deletion the console asked for and the agent has not
	// reported the end of.
	Run *SpaceDeleteRequest `json:"run,omitempty"`
}

// SpaceBeat is what rides the heartbeat.
type SpaceBeat struct {
	Supported bool            `json:"supported"`
	Reason    string          `json:"reason,omitempty"`
	Report    *SpaceReport    `json:"report,omitempty"`
	ScanID    string          `json:"scan_id,omitempty"`
	Scanning  bool            `json:"scanning,omitempty"`
	Run       *SpaceRunStatus `json:"run,omitempty"`
}

// SpaceScanRequest is what the helper is handed.
type SpaceScanRequest struct {
	StateDir string `json:"state_dir"`
}

const (
	spaceDir         = "space"
	spaceReportFile  = "space.json"
	spaceScanEvery   = 24 * time.Hour
	spaceScanRetry   = time.Hour
	spaceScanTimeout = 20 * time.Minute
)

// spacePlatform is the part that depends on the host.
type spacePlatform interface {
	// supported says why space cannot be walked here, or "" when it can.
	supported() string
	scan(ctx context.Context, req SpaceScanRequest) (SpaceReport, error)
	// remove runs the deletion helper and returns what it did.
	remove(ctx context.Context, plan SpaceDeletePlan) (SpaceRunStatus, error)
}

// Space is the daemon's half of finding what uses the disks.
type Space struct {
	StateDir string
	Log      *slog.Logger
	// Changed is called when there is something new to report.
	Changed func()
	// RunEnded is called once a deletion finishes, so what it freed is
	// read again elsewhere too.
	RunEnded func()

	platform spacePlatform
	now      func() time.Time

	mu       sync.Mutex
	enabled  bool
	report   *SpaceReport
	sent     time.Time
	scanning bool
	lastTry  time.Time
	scanID   string
	scanDone string
	answered string
	loaded   bool
	run      SpaceRunStatus
}

// NewSpace builds the daemon's half for this host. executable is the agent
// binary the helper runs from.
func NewSpace(stateDir, executable string, log *slog.Logger) *Space {
	if log == nil {
		log = slog.Default()
	}
	return &Space{StateDir: stateDir, Log: log, platform: hostSpacePlatform(executable, stateDir), now: time.Now}
}

// Beat is what to put on the next heartbeat.
func (s *Space) Beat() SpaceBeat {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	b := SpaceBeat{Scanning: s.scanning, ScanID: s.scanDone}
	if reason := s.platform.supported(); reason != "" {
		b.Reason = reason
	} else {
		b.Supported = true
	}
	if s.report != nil && s.report.ScannedAt.After(s.sent) {
		r := *s.report
		b.Report = &r
	}
	if s.run.ID != "" {
		r := s.run
		b.Run = &r
	}
	return b
}

// Delivered says a heartbeat carrying b reached the control plane.
func (s *Space) Delivered(b SpaceBeat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.Report != nil && b.Report.ScannedAt.After(s.sent) {
		s.sent = b.Report.ScannedAt
	}
	if b.ScanID != "" && b.ScanID == s.scanDone {
		s.scanDone = ""
	}
}

// Handle acts on what the control plane said on a heartbeat reply. o is nil
// from a control plane older than it.
func (s *Space) Handle(ctx context.Context, o *SpaceOrders) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if o == nil {
		s.enabled = false
		return
	}
	s.enabled = o.Scan
	if o.ScanID != "" && o.ScanID != s.scanID && o.ScanID != s.scanDone && o.ScanID != s.answered {
		s.scanID = o.ScanID
	}
	if o.Run != nil {
		s.startDeleteLocked(ctx, *o.Run)
	}
}

// ScanSoon asks for a walk at the next look, out of turn: a cleanup or a
// grow just changed the disks. Nothing when walks are off, none has been
// made yet, or one is already asked for.
func (s *Space) ScanSoon(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled && s.report != nil && s.scanID == "" {
		s.scanID = "after-" + why
	}
}

func (s *Space) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.loadRunLocked()
	if b, err := os.ReadFile(filepath.Join(s.StateDir, spaceReportFile)); err == nil {
		var r SpaceReport
		if json.Unmarshal(b, &r) == nil {
			s.report = &r
		}
	}
}

// Watch walks when it is time. It returns when ctx ends.
func (s *Space) Watch(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		s.maybeScan(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Space) changed() {
	if s.Changed != nil {
		s.Changed()
	}
}

// maybeScan walks when the console asked for it now, or when it is time.
func (s *Space) maybeScan(ctx context.Context) {
	s.mu.Lock()
	s.loadLocked()
	due := s.enabled && (s.report == nil || s.now().Sub(s.report.ScannedAt) >= spaceScanEvery)
	if due && s.now().Sub(s.lastTry) < spaceScanRetry {
		due = false
	}
	asked := s.scanID
	unsupported := s.platform.supported() != ""
	deleting := s.run.ID != "" && !s.run.Finished()
	if s.scanning || deleting || (!due && asked == "") || unsupported {
		if asked != "" && unsupported {
			s.scanDone, s.scanID, s.answered = asked, "", asked
		}
		s.mu.Unlock()
		return
	}
	s.scanning, s.lastTry = true, s.now()
	s.mu.Unlock()
	s.changed()

	cctx, cancel := context.WithTimeout(ctx, spaceScanTimeout+time.Minute)
	r, err := s.platform.scan(cctx, SpaceScanRequest{StateDir: s.StateDir})
	cancel()

	s.mu.Lock()
	s.scanning = false
	if err != nil {
		prev := SpaceReport{Filesystems: []SpaceFS{}}
		if s.report != nil {
			prev = *s.report
		}
		prev.Error, prev.ScannedAt = err.Error(), s.now().UTC()
		r = prev
		s.Log.Warn("space: scan failed", "error", err)
	}
	r.bounded()
	s.report = &r
	if err := writeFileAtomic(filepath.Join(s.StateDir, spaceReportFile), mustJSON(r), 0o600); err != nil {
		s.Log.Error("space: cannot keep the report", "error", err)
	}
	if asked != "" && s.scanID == asked {
		s.scanDone, s.scanID, s.answered = asked, "", asked
	}
	s.mu.Unlock()
	s.changed()
}

// bounded keeps a report within what a heartbeat carries, whoever made it.
func (r *SpaceReport) bounded() {
	if r.Filesystems == nil {
		r.Filesystems = []SpaceFS{}
	}
	if len(r.Filesystems) > maxSpaceFS {
		r.Filesystems = r.Filesystems[:maxSpaceFS]
	}
	left := maxSpaceDirsTotal
	for i := range r.Filesystems {
		f := &r.Filesystems[i]
		n := min(len(f.Dirs), maxSpaceDirsFS, left)
		f.Dirs = f.Dirs[:n]
		left -= n
		if f.Dirs == nil {
			f.Dirs = []SpaceDir{}
		}
		if len(f.Largest) > maxSpaceLargest {
			f.Largest = f.Largest[:maxSpaceLargest]
		}
		if f.Largest == nil {
			f.Largest = []SpaceFile{}
		}
		if len(f.Skipped) > 32 {
			f.Skipped = f.Skipped[:32]
		}
	}
	if len(r.Error) > 1000 {
		r.Error = r.Error[:1000]
	}
}

/* ── Shaping a walk into a report ────────────────────────────────────────── */

// spaceNode is a folder as the walk sums it.
type spaceNode struct {
	name     string
	bytes    int64
	files    int64
	items    int
	children []*spaceNode
}

// spaceDirs flattens the walk's tree into the folders worth a line: the
// root, then breadth first every folder over the threshold, at most
// maxSpaceChildren under one parent and maxSpaceDirsFS in all. A parent is
// always listed before its children.
func spaceDirs(root *spaceNode, mount string, swaps map[string]bool) []SpaceDir {
	threshold := max(root.bytes/spaceShare, minSpaceDir)
	type item struct {
		n    *spaceNode
		path string
	}
	out := []SpaceDir{{Path: mount, Bytes: root.bytes, Files: root.files, Items: root.items,
		Kind: spaceKind(mount, true, swaps)}}
	queue := []item{{root, mount}}
	for len(queue) > 0 && len(out) < maxSpaceDirsFS {
		it := queue[0]
		queue = queue[1:]
		kids := append([]*spaceNode(nil), it.n.children...)
		sort.Slice(kids, func(i, j int) bool {
			if kids[i].bytes != kids[j].bytes {
				return kids[i].bytes > kids[j].bytes
			}
			return kids[i].name < kids[j].name
		})
		for i, k := range kids {
			if i >= maxSpaceChildren || k.bytes < threshold || len(out) >= maxSpaceDirsFS {
				break
			}
			p := path.Join(it.path, k.name)
			out = append(out, SpaceDir{Path: p, Bytes: k.bytes, Files: k.files, Items: k.items,
				Kind: spaceKind(p, true, swaps)})
			queue = append(queue, item{k, p})
		}
	}
	return out
}

// largestFiles keeps the n largest files seen, largest first.
type largestFiles struct {
	n     int
	files []SpaceFile
}

func (l *largestFiles) offer(f SpaceFile) {
	if len(l.files) == l.n && f.Bytes <= l.files[len(l.files)-1].Bytes {
		return
	}
	i := sort.Search(len(l.files), func(i int) bool { return l.files[i].Bytes < f.Bytes })
	l.files = append(l.files, SpaceFile{})
	copy(l.files[i+1:], l.files[i:])
	l.files[i] = f
	if len(l.files) > l.n {
		l.files = l.files[:l.n]
	}
}

var (
	reSpaceLogName  = regexp.MustCompile(`(?i)(\.log|\.log\.\d+|\.log\.\d+\.gz|\.log\.gz|\.log-\d{8}(\.gz)?|\.out|-\d{8}\.gz)$`)
	reSpaceDumpName = regexp.MustCompile(`^(core|core\.\d+|vgcore\.\d+|.*\.core|hs_err_pid\d+\.log|.*\.hprof|.*\.dmp)$`)
	reSpaceArchive  = regexp.MustCompile(`(?i)\.(tar|tar\.gz|tgz|tar\.xz|tar\.zst|zip|7z|bak|backup|sql|sql\.gz|sql\.zst|dump|iso|img\.gz)$`)
)

// spacePrefixes say what everything under a folder is for. Longest first
// is not needed: none of them is under another of a different kind.
var spacePrefixes = []struct{ prefix, kind string }{
	{"/var/log", SpaceLog},
	{"/var/lib/docker", SpaceContainer},
	{"/var/lib/containerd", SpaceContainer},
	{"/var/lib/containers", SpaceContainer},
	{"/var/lib/kubelet", SpaceContainer},
	{"/var/lib/rancher", SpaceContainer},
	{"/var/lib/snapd", SpacePackages},
	{"/var/cache/apt", SpacePackages},
	{"/var/cache/dnf", SpacePackages},
	{"/var/cache/yum", SpacePackages},
	{"/var/cache/zypp", SpacePackages},
	{"/var/lib/postgresql", SpaceDatabase},
	{"/var/lib/pgsql", SpaceDatabase},
	{"/var/lib/mysql", SpaceDatabase},
	{"/var/lib/mariadb", SpaceDatabase},
	{"/var/lib/mongodb", SpaceDatabase},
	{"/var/lib/mongo", SpaceDatabase},
	{"/var/lib/clickhouse", SpaceDatabase},
	{"/var/lib/redis", SpaceDatabase},
	{"/var/lib/elasticsearch", SpaceDatabase},
	{"/var/lib/opensearch", SpaceDatabase},
	{"/var/lib/kafka", SpaceDatabase},
	{"/var/lib/rabbitmq", SpaceDatabase},
	{"/var/lib/nats", SpaceDatabase},
	{"/var/opt/mssql", SpaceDatabase},
	{"/var/crash", SpaceDump},
	{"/var/lib/systemd/coredump", SpaceDump},
	{"/var/lib/apport/coredump", SpaceDump},
	{"/var/lib/argus", SpaceArgus},
	{"/var/lib/argus-agent", SpaceArgus},
	{"/opt/argus", SpaceArgus},
}

// spaceKind says what a path is for, as far as its path tells: "" when it
// does not. swaps are the swap files /proc/swaps names.
func spaceKind(p string, dir bool, swaps map[string]bool) string {
	if !dir && swaps[p] {
		return SpaceSwap
	}
	for _, x := range spacePrefixes {
		if p == x.prefix || strings.HasPrefix(p, x.prefix+"/") {
			return x.kind
		}
	}
	if strings.Contains(p, "/.local/share/Trash") || strings.HasPrefix(path.Base(p), ".Trash") {
		return SpaceTrash
	}
	if dir {
		return ""
	}
	base := path.Base(p)
	switch {
	case reSpaceDumpName.MatchString(base):
		return SpaceDump
	case reSpaceLogName.MatchString(base):
		return SpaceLog
	case reSpaceArchive.MatchString(base):
		return SpaceArchive
	}
	return ""
}
