//go:build !windows

package agent

import (
	"bufio"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Redis maintenance against a real server, as the redis service's tests start
one (redis_test.go): redis-server on PATH, or ARGUS_TEST_REDIS_SERVER for
valkey-server. The server listens on a unix socket only, so the grant's TCP
port answers nothing and the agent finds the socket in the redis.conf, as it
does for an entry whose Redis listens on a socket.
*/

func TestRedisMaintenance(t *testing.T) {
	r := startRedis(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	key, _ := tunnel.GrantKeyFromSecret(testSecret)
	pub := key.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir()})
	grant := func(job string) tunnel.Grant {
		g := backupGrant(job, "127.0.0.1", port, "0")
		g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineRedis, "", r.conf
		return g
	}
	run := func(kind string, opts map[string]string, during func(*backupHarness)) *backupHarness {
		t.Helper()
		g := grant(tunnel.BackupJobMaint)
		g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Options: opts, MinFreeBytes: 1}
		h := runJob(t, svc, pub, key, g, during)
		if !h.answer.OK {
			t.Fatalf("%s refused: %s", kind, h.answer.Error)
		}
		if h.result.Maint == nil {
			t.Fatalf("%s: no maintenance result: %+v", kind, h.result)
		}
		return h
	}
	ok := func(h *backupHarness, kind string) {
		t.Helper()
		if !h.result.OK {
			t.Fatalf("%s failed at %s: %s", kind, h.result.Stage, h.result.Error)
		}
	}
	refused := func(h *backupHarness, kind, says string) {
		t.Helper()
		if h.result.OK || !strings.Contains(h.result.Error, says) {
			t.Fatalf("%s: want a refusal saying %q, got %+v", kind, says, h.result)
		}
	}
	survey := func() *tunnel.RdMaintSurvey {
		t.Helper()
		h := runJob(t, svc, pub, key, grant(tunnel.BackupJobMaintSurvey), nil)
		if !h.result.OK || h.result.RdMaintSurvey == nil {
			t.Fatalf("survey: %s %+v", h.answer.Error, h.result)
		}
		return h.result.RdMaintSurvey
	}
	info := func(field string) string {
		t.Helper()
		return infoField(r.admin(t, "INFO", "everything").V, field)
	}
	settled := func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for info("aof_rewrite_in_progress") == "1" || info("aof_rewrite_scheduled") == "1" {
			if time.Now().After(deadline) {
				t.Fatal("the server's own rewrite never ended")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// The survey of a server with no append-only file.
	s := survey()
	if s.Version == "" || s.UsedMemory <= 0 || s.RSS <= 0 || s.AOF || s.Doctor == "" || s.Role != "master" || s.Allocator == "" {
		t.Fatalf("survey: %+v", s)
	}
	refused(run(tunnel.MaintRDAOFRewrite, nil, nil), "rewrite with no AOF", "append-only file is off")

	// With one: turning it on writes the first file; then data, and a
	// rewrite that shrinks what the writes grew.
	r.admin(t, "CONFIG", "SET", "appendonly", "yes")
	settled()
	for i := range 2000 {
		r.admin(t, "SET", "k"+strconv.Itoa(i%50), strings.Repeat("v", 200))
	}
	s = survey()
	if !s.AOF || s.AOFCurrentSize <= s.AOFBaseSize || s.AutoRewritePct != 100 {
		t.Fatalf("survey with AOF: %+v", s)
	}
	h := run(tunnel.MaintRDAOFRewrite, nil, nil)
	ok(h, "rewrite")
	if h.result.Maint.Statement != "BGREWRITEAOF" || h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 ||
		h.result.Maint.BytesAfter >= h.result.Maint.BytesBefore {
		t.Fatalf("rewrite measured %+v", h.result.Maint)
	}
	if info("aof_last_bgrewrite_status") != "ok" || info("aof_rewrite_in_progress") != "0" {
		t.Fatal("the rewrite did not end cleanly")
	}

	// MEMORY PURGE needs jemalloc.
	h = run(tunnel.MaintRDMemoryPurge, nil, nil)
	if strings.HasPrefix(s.Allocator, "jemalloc") {
		ok(h, "purge")
		if h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 {
			t.Fatalf("purge measured %+v", h.result.Maint)
		}
	} else {
		refused(h, "purge", "jemalloc only")
	}

	// Defragmentation: holes made by deleting every other value, and
	// thresholds lowered so that Redis acts on so little.
	r.admin(t, "CONFIG", "SET", "appendonly", "no")
	if v := r.admin(t, "CONFIG", "SET", "activedefrag", "yes"); v.T == "e" {
		// A build without Redis's own jemalloc refuses the setting, and
		// the run says so rather than pretending.
		h := run(tunnel.MaintRDDefrag, nil, nil)
		if h.result.OK {
			t.Fatalf("defrag on a server without it: %+v", h.result)
		}
		t.Logf("this server cannot defragment: %s", h.result.Error)
		return
	}
	refused(run(tunnel.MaintRDDefrag, nil, nil), "defrag when on", "on already")
	r.admin(t, "CONFIG", "SET", "activedefrag", "no")
	r.admin(t, "CONFIG", "SET", "active-defrag-ignore-bytes", "1")
	r.admin(t, "CONFIG", "SET", "active-defrag-threshold-lower", "1")
	r.admin(t, "CONFIG", "SET", "active-defrag-threshold-upper", "2")
	fragment := func() {
		t.Helper()
		const n = 60000
		for b := 0; b < n; b += 1000 {
			args := []string{"MSET"}
			for i := b; i < b+1000; i++ {
				args = append(args, "f"+strconv.Itoa(i), strings.Repeat("x", 300))
			}
			r.admin(t, args...)
		}
		for b := 0; b < n; b += 2000 {
			args := []string{"DEL"}
			for i := b; i < b+2000; i += 2 {
				args = append(args, "f"+strconv.Itoa(i))
			}
			r.admin(t, args...)
		}
	}
	fragment()
	h = run(tunnel.MaintRDDefrag, map[string]string{"maxMinutes": "1"}, nil)
	ok(h, "defrag")
	if got := r.admin(t, "CONFIG", "GET", "activedefrag"); len(got.A) < 2 || got.A[1].V != "no" {
		t.Fatalf("activedefrag after the run: %+v", got)
	}
	var sawPercent bool
	for _, p := range h.progress {
		sawPercent = sawPercent || (p.Maint != nil && p.Maint.Unit == "percent" && p.Maint.Total == 100)
	}
	if !sawPercent || h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 {
		t.Fatalf("defrag progress or measure: %+v %+v", h.progress, h.result.Maint)
	}

	// A cancel turns it off at once.
	fragment()
	h = run(tunnel.MaintRDDefrag, map[string]string{"maxMinutes": "5"}, func(h *backupHarness) {
		time.Sleep(3 * time.Second)
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled {
		t.Fatalf("cancel: %+v", h.result)
	}
	if got := r.admin(t, "CONFIG", "GET", "activedefrag"); len(got.A) < 2 || got.A[1].V != "no" {
		t.Fatalf("activedefrag after a cancel: %+v", got)
	}
}

func TestRDMaintRefusal(t *testing.T) {
	g := func(kind string) tunnel.GrantMaint { return tunnel.GrantMaint{Kind: kind} }
	je := map[string]string{"mem_allocator": "jemalloc-5.3.0", "aof_enabled": "1", "aof_base_size": "1000",
		"allocator_frag_bytes": "200000000", "allocator_frag_ratio": "1.30"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range je {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	conf := map[string]string{"activedefrag": "no", "active-defrag-ignore-bytes": "104857600", "active-defrag-threshold-lower": "10"}
	for _, c := range []struct {
		kind string
		info map[string]string
		conf map[string]string
		free int64
		want string
	}{
		{tunnel.MaintRDAOFRewrite, je, conf, 0, ""},
		{tunnel.MaintRDAOFRewrite, with("aof_enabled", "0"), conf, 0, "append-only file is off"},
		{tunnel.MaintRDAOFRewrite, with("aof_rewrite_in_progress", "1"), conf, 0, "running already"},
		{tunnel.MaintRDAOFRewrite, with("aof_rewrite_scheduled", "1"), conf, 0, "scheduled already"},
		{tunnel.MaintRDAOFRewrite, with("aof_base_size", "5000000000"), conf, 1 << 30, "disk has 1.00 GB free"},
		{tunnel.MaintRDAOFRewrite, with("loading", "1"), conf, 0, "loading its data"},
		{tunnel.MaintRDMemoryPurge, with("mem_allocator", "libc"), conf, 0, "jemalloc only"},
		{tunnel.MaintRDDefrag, je, conf, 0, ""},
		{tunnel.MaintRDDefrag, with("mem_allocator", "libc"), conf, 0, "own jemalloc"},
		{tunnel.MaintRDDefrag, je, map[string]string{"activedefrag": "yes"}, 0, "on already"},
		{tunnel.MaintRDDefrag, with("allocator_frag_bytes", "1000"), conf, 0, "under active-defrag-ignore-bytes"},
		{tunnel.MaintRDDefrag, with("allocator_frag_ratio", "1.05"), conf, 0, "5%, under active-defrag-threshold-lower (10%)"},
	} {
		got := rdMaintRefusal(g(c.kind), c.info, c.conf, c.free)
		if (c.want == "" && got != "") || (c.want != "" && !strings.Contains(got, c.want)) {
			t.Errorf("%s %v: %q, want %q", c.kind, c.info, got, c.want)
		}
	}
}

// fakeDefragRedis answers what a defragmentation run sends, as a server
// whose active defragmentation works: the redis-server a test machine has is
// often a distribution's build, which refuses activedefrag.
type fakeDefragRedis struct {
	mu   sync.Mutex
	sets []string
	// busy is how many INFO memory samples report it moving values once it
	// is on; -1 for ever.
	busy  int
	frag  int64
	infos int
}

func (f *fakeDefragRedis) answer(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	bulk := func(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }
	up := strings.ToUpper(strings.Join(args, " "))
	on := len(f.sets) > 0 && f.sets[len(f.sets)-1] == "yes"
	switch {
	case up == "ACL WHOAMI":
		return bulk("default")
	case strings.HasPrefix(up, "INFO"):
		running := 0
		if on && strings.HasSuffix(up, "MEMORY") {
			f.infos++
			if f.busy < 0 || f.infos <= f.busy {
				running, f.frag = 25, f.frag*7/10
			}
		}
		return bulk(fmt.Sprintf("redis_version:7.4.2\r\nrole:master\r\nmem_allocator:jemalloc-5.3.0\r\nused_memory:1000000\r\n"+
			"used_memory_rss:%d\r\nallocator_frag_bytes:%d\r\nallocator_frag_ratio:1.50\r\nactive_defrag_running:%d\r\n",
			1000000+f.frag, f.frag, running))
	case strings.HasPrefix(up, "CONFIG GET"):
		v := map[string]string{"ACTIVEDEFRAG": "no", "ACTIVE-DEFRAG-IGNORE-BYTES": "104857600", "ACTIVE-DEFRAG-THRESHOLD-LOWER": "10"}[strings.ToUpper(args[2])]
		if v == "" {
			return "*0\r\n"
		}
		return "*2\r\n" + bulk(args[2]) + bulk(v)
	case strings.HasPrefix(up, "CONFIG SET ACTIVEDEFRAG"):
		f.sets = append(f.sets, args[3])
	}
	return "+OK\r\n"
}

func (f *fakeDefragRedis) serve(t *testing.T) (conf string) {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "fake.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					args := make([]string, n)
					for i := range n {
						h, _ := r.ReadString('\n')
						l, _ := strconv.Atoi(strings.TrimSpace(h[1:]))
						b := make([]byte, l+2)
						if _, err := io.ReadFull(r, b); err != nil {
							return
						}
						args[i] = string(b[:l])
					}
					if _, err := c.Write([]byte(f.answer(args))); err != nil {
						return
					}
				}
			}()
		}
	}()
	conf = filepath.Join(dir, "redis.conf")
	if err := os.WriteFile(conf, []byte("unixsocket "+sock+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return conf
}

func TestRedisDefragFollow(t *testing.T) {
	key, _ := tunnel.GrantKeyFromSecret(testSecret)
	pub := key.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir()})
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	run := func(f *fakeDefragRedis, during func(*backupHarness)) *backupHarness {
		t.Helper()
		g := backupGrant(tunnel.BackupJobMaint, "127.0.0.1", port, "0")
		g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineRedis, "", f.serve(t)
		g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: tunnel.MaintRDDefrag, Options: map[string]string{"maxMinutes": "2"}}
		h := runJob(t, svc, pub, key, g, during)
		if !h.answer.OK || h.result.Maint == nil {
			t.Fatalf("refused: %s %+v", h.answer.Error, h.result)
		}
		return h
	}

	// It moves values for three samples, then finds nothing more: the run
	// ends, says how far the holes went, and turns it off again.
	f := &fakeDefragRedis{busy: 3, frag: 200 << 20}
	h := run(f, nil)
	if !h.result.OK || !slices.Equal(f.sets, []string{"yes", "no"}) {
		t.Fatalf("defrag: %+v, set %v", h.result, f.sets)
	}
	var last *tunnel.MaintProgress
	for _, p := range h.progress {
		if p.Maint != nil {
			last = p.Maint
		}
	}
	if last == nil || last.Unit != "percent" || last.Done < 60 || h.result.Maint.BytesAfter >= h.result.Maint.BytesBefore {
		t.Fatalf("defrag progress %+v, measured %+v", last, h.result.Maint)
	}

	// Still moving when cancelled: turned off at once.
	f = &fakeDefragRedis{busy: -1, frag: 200 << 20}
	start := time.Now()
	h = run(f, func(h *backupHarness) {
		time.Sleep(3 * time.Second)
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled || !slices.Equal(f.sets, []string{"yes", "no"}) || time.Since(start) > 20*time.Second {
		t.Fatalf("cancel: %+v, set %v", h.result, f.sets)
	}

	// Never starts: it ends after its samples rather than at the limit.
	f = &fakeDefragRedis{busy: 0, frag: 200 << 20}
	start = time.Now()
	h = run(f, nil)
	if !h.result.OK || !slices.Equal(f.sets, []string{"yes", "no"}) || time.Since(start) > 30*time.Second {
		t.Fatalf("idle: %+v, set %v", h.result, f.sets)
	}
}
