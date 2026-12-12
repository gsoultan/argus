package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Redis and Valkey maintenance (tunnel/maint_redis.go): one run, and the
survey.

The agent signs in as the administrator, as the redis service does, with
the requirepass of the entry's redis.conf, and reads INFO and CONFIG GET
between the commands. One connection does it all: nothing it sends blocks.

BGREWRITEAOF returns at once, with the rewrite started in a child process
or scheduled behind a background save; the run follows aof_rewrite_in_progress
until it ends, with current_fork_perc as its progress on Redis 7 and later.
It cannot be stopped, so a cancel after it was sent is answered by following
it to its end, and says so.

Defragmentation is CONFIG SET activedefrag yes, followed until Redis has
moved nothing for a few samples or the time limit passes, and activedefrag
set back to what it was, whichever way the run ends.
*/

const (
	// rdMaintPoll is how often a run samples INFO.
	rdMaintPoll = 2 * time.Second
	// rdDefragIdle is how many samples in a row with nothing moving end a
	// defragmentation run.
	rdDefragIdle = 3
	// rdRewriteMax bounds how long a run follows a rewrite.
	rdRewriteMax = 12 * time.Hour
	// rdDoctorMax is the most of MEMORY DOCTOR's answer a survey keeps.
	rdDoctorMax = 4000
)

// rdConn signs in to the grant's server as its administrator.
func (j *backupJob) rdConn(ctx context.Context) (*respConn, error) {
	s := &redisSession{host: j.b.Host, port: j.b.Port, conf: redisConf(j.b.ConfigPath),
		db: tunnel.GrantDB{Host: j.b.Host, Port: j.b.Port}}
	return s.adminConn(ctx)
}

// rdInfo reads the INFO sections maintenance looks at, one at a time, as
// every version takes them.
func rdInfo(ctx context.Context, c *respConn) (map[string]string, error) {
	out := map[string]string{}
	for _, sec := range []string{"server", "memory", "persistence", "replication"} {
		v, err := adminDo(ctx, c, "INFO", sec)
		if err != nil {
			return nil, fmt.Errorf("Redis did not answer INFO %s: %w", sec, err)
		}
		for k, x := range parseInfo(v.V) {
			out[k] = x
		}
	}
	return out, nil
}

// rdConfig reads settings one at a time (CONFIG GET takes several only from
// Redis 7); one the server does not have is absent.
func rdConfig(ctx context.Context, c *respConn, names ...string) map[string]string {
	out := map[string]string{}
	for _, n := range names {
		v, err := adminDo(ctx, c, "CONFIG", "GET", n)
		if err != nil || len(v.A) < 2 {
			continue
		}
		out[v.A[0].V] = v.A[1].V
	}
	return out
}

func rdInt(m map[string]string, k string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(m[k]), 10, 64)
	return n
}

func rdFloat(m map[string]string, k string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(m[k]), 64)
	return f
}

// rdBytes is what a kind measures, before and after: the append-only file
// for a rewrite, the memory the system gives Redis for the rest.
func rdBytes(kind string, info map[string]string) int64 {
	if kind == tunnel.MaintRDAOFRewrite {
		return rdInt(info, "aof_current_size")
	}
	return rdInt(info, "used_memory_rss")
}

// rdMaint runs the grant's command and reports how it went.
func (j *backupJob) rdMaint(ctx context.Context) tunnel.BackupResult {
	g := *j.b.Maint
	stmt, err := tunnel.MaintText(g.Kind, g.Target, g.Options)
	if err != nil {
		return j.fail("start", err)
	}
	res := tunnel.MaintResult{Statement: stmt}
	out := func(r tunnel.BackupResult) tunnel.BackupResult {
		r.Maint = &res
		return r
	}

	// 1. What it is now, and whether it may run here.
	j.progress("checking", "", -1)
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	c, err := j.rdConn(hctx)
	if err != nil {
		return out(j.fail("checking", err))
	}
	defer c.close()
	info, err := rdInfo(hctx, c)
	if err != nil {
		return out(j.fail("checking", err))
	}
	version := rdVersion(info)
	conf := rdConfig(hctx, c, "dir", "activedefrag", "active-defrag-ignore-bytes", "active-defrag-threshold-lower")
	free := int64(0)
	if d := conf["dir"]; strings.HasPrefix(d, "/") {
		free = freeBytes(d)
	}
	if why := rdMaintRefusal(g, info, conf, free); why != "" {
		return out(j.fail("checking", errors.New(why)))
	}
	res.BytesBefore = rdBytes(g.Kind, info)
	if ctx.Err() != nil {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: version})
	}

	// 2. The command, followed.
	j.progress("running", "", -1)
	follow := context.WithoutCancel(ctx)
	cancelled := false
	switch g.Kind {
	case tunnel.MaintRDMemoryPurge:
		_, err = adminDo(hctx, c, "MEMORY", "PURGE")
	case tunnel.MaintRDAOFRewrite:
		err = j.rdRewrite(ctx, follow, c)
	case tunnel.MaintRDDefrag:
		cancelled, err = j.rdDefrag(ctx, follow, c, g, info, conf["activedefrag"])
	}
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: version})
	}
	if err != nil {
		return out(j.fail("running", err))
	}

	// 3. What it is after.
	j.progress("measuring", "", -1)
	mctx, mcancel := context.WithTimeout(follow, maintHelperWait)
	defer mcancel()
	if after, err := rdInfo(mctx, c); err == nil {
		res.BytesAfter = rdBytes(g.Kind, after)
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: version})
}

// rdVersion is the server's own version, Valkey's for Valkey.
func rdVersion(info map[string]string) string {
	if v := info["valkey_version"]; v != "" {
		return v
	}
	return info["redis_version"]
}

// rdMaintRefusal says why the run must not start, or "".
func rdMaintRefusal(g tunnel.GrantMaint, info, conf map[string]string, free int64) string {
	if info["loading"] == "1" {
		return "Redis is loading its data from disk; try again once it has"
	}
	jemalloc := strings.HasPrefix(info["mem_allocator"], "jemalloc")
	switch g.Kind {
	case tunnel.MaintRDMemoryPurge:
		if !jemalloc {
			return "MEMORY PURGE works with jemalloc only, and this server uses " + info["mem_allocator"]
		}
	case tunnel.MaintRDAOFRewrite:
		switch {
		case info["aof_enabled"] != "1":
			return "the append-only file is off on this server (appendonly no), so there is nothing to rewrite"
		case info["aof_rewrite_in_progress"] == "1":
			return "a rewrite of the append-only file is running already"
		case info["aof_rewrite_scheduled"] == "1":
			return "a rewrite of the append-only file is scheduled already, behind a background save"
		}
		// The new file is written beside the old one before it replaces
		// it: about the size the last rewrite left, or the data's.
		need := rdInt(info, "aof_base_size")
		if need <= 0 {
			need = rdInt(info, "used_memory_dataset")
		}
		if free > 0 && free < need+g.MinFreeBytes {
			return fmt.Sprintf("the rewrite writes a new file of about %s, and the disk has %s free", humanBytes(need), humanBytes(free))
		}
	case tunnel.MaintRDDefrag:
		if !jemalloc {
			return "active defragmentation needs Redis built with its own jemalloc, and this server uses " + info["mem_allocator"]
		}
		if conf["activedefrag"] == "yes" {
			return "active defragmentation is on already, so Redis defragments on its own"
		}
		// Below either threshold Redis would not move anything.
		bytes, ratio := rdInt(info, "allocator_frag_bytes"), rdFloat(info, "allocator_frag_ratio")
		ignore, lower := rdInt(conf, "active-defrag-ignore-bytes"), rdInt(conf, "active-defrag-threshold-lower")
		if _, ok := info["allocator_frag_bytes"]; ok && ignore > 0 && bytes < ignore {
			return fmt.Sprintf("Redis would find nothing to move: the allocator's fragmentation is %s, under active-defrag-ignore-bytes (%s)",
				humanBytes(max(bytes, 0)), humanBytes(ignore))
		}
		if _, ok := info["allocator_frag_ratio"]; ok && lower > 0 && (ratio-1)*100 < float64(lower) {
			return fmt.Sprintf("Redis would find nothing to move: the allocator's fragmentation is %.0f%%, under active-defrag-threshold-lower (%d%%)",
				max((ratio-1)*100, 0), lower)
		}
	}
	return ""
}

// rdRewrite sends BGREWRITEAOF and follows the rewrite to its end. A
// cancel after it was sent changes nothing but the progress: the rewrite
// cannot be stopped.
func (j *backupJob) rdRewrite(ctx, follow context.Context, c *respConn) error {
	sctx, cancel := context.WithTimeout(follow, maintHelperWait)
	_, err := adminDo(sctx, c, "BGREWRITEAOF")
	cancel()
	if err != nil {
		return err
	}
	phase := "rewriting the append-only file"
	end := time.Now().Add(rdRewriteMax)
	tick := time.NewTicker(rdMaintPoll)
	defer tick.Stop()
	for {
		pctx, cancel := context.WithTimeout(follow, maintHelperWait)
		v, err := adminDo(pctx, c, "INFO", "persistence")
		cancel()
		if err != nil {
			return fmt.Errorf("lost sight of the rewrite: %w", err)
		}
		info := parseInfo(v.V)
		running, scheduled := info["aof_rewrite_in_progress"] == "1", info["aof_rewrite_scheduled"] == "1"
		if !running && !scheduled {
			if info["aof_last_bgrewrite_status"] == "err" {
				return errors.New("Redis could not finish the rewrite; its log says why (often the disk is full)")
			}
			return nil
		}
		p := tunnel.MaintProgress{Phase: phase}
		if scheduled && !running {
			p.Phase = "waiting for a background save to end before rewriting"
		} else if f, ok := info["current_fork_perc"]; ok {
			n, _ := strconv.ParseFloat(f, 64)
			p.Done, p.Total, p.Unit = int64(n), 100, "percent"
		}
		j.maintProgress(p)
		if time.Now().After(end) {
			return fmt.Errorf("the rewrite was still running after %s", rdRewriteMax)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			// Asked to stop: say why it goes on, once, and follow it.
			if phase != rdRewriteGoesOn {
				phase = rdRewriteGoesOn
				j.progress("running", rdRewriteGoesOn, -1)
			}
			select {
			case <-tick.C:
			case <-follow.Done():
				return follow.Err()
			}
		}
	}
}

// rdRewriteGoesOn is what a cancelled rewrite says while it finishes.
const rdRewriteGoesOn = "finishing: a rewrite cannot be stopped once it has started"

// rdDefrag turns active defragmentation on, follows it, and turns it back
// to was however the run ends.
func (j *backupJob) rdDefrag(ctx, follow context.Context, c *respConn, g tunnel.GrantMaint, before map[string]string, was string) (cancelled bool, err error) {
	minutes, err := tunnel.RDDefragMinutes(g.Options)
	if err != nil {
		return false, err
	}
	if was == "" {
		was = "no"
	}
	sctx, cancel := context.WithTimeout(follow, maintHelperWait)
	_, err = adminDo(sctx, c, "CONFIG", "SET", "activedefrag", "yes")
	cancel()
	if err != nil {
		return false, fmt.Errorf("Redis would not turn active defragmentation on: %w", err)
	}
	defer func() {
		var last error
		for range 3 {
			rctx, cancel := context.WithTimeout(follow, maintHelperWait)
			_, last = adminDo(rctx, c, "CONFIG", "SET", "activedefrag", was)
			cancel()
			if last == nil {
				return
			}
			time.Sleep(time.Second)
		}
		if err == nil && !cancelled {
			err = fmt.Errorf("active defragmentation is still on: setting it back to %s failed: %w", was, last)
		}
	}()

	start := rdInt(before, "allocator_frag_bytes")
	end := time.Now().Add(time.Duration(minutes) * time.Minute)
	tick := time.NewTicker(rdMaintPoll)
	defer tick.Stop()
	idle, samples, moved := 0, 0, false
	for {
		select {
		case <-ctx.Done():
			j.progress("cancelling", "", -1)
			return true, nil
		case <-tick.C:
		}
		pctx, cancel := context.WithTimeout(follow, maintHelperWait)
		v, err := adminDo(pctx, c, "INFO", "memory")
		cancel()
		if err != nil {
			return false, fmt.Errorf("lost sight of the defragmentation: %w", err)
		}
		info := parseInfo(v.V)
		samples++
		p := tunnel.MaintProgress{Phase: "waiting for Redis to start moving values"}
		if rdInt(info, "active_defrag_running") > 0 {
			moved, idle = true, 0
			p.Phase = "defragmenting"
		} else {
			idle++
			if moved {
				p.Phase = "defragmenting: nothing to move just now"
			}
		}
		if now := rdInt(info, "allocator_frag_bytes"); start > 0 {
			p.Done, p.Total, p.Unit = min(max(100*(start-now)/start, 0), 100), 100, "percent"
		}
		j.maintProgress(p)
		// Done once Redis has stopped finding anything to move, or never
		// started in the samples it had to begin.
		if idle >= rdDefragIdle && (moved || samples >= 2*rdDefragIdle) {
			return false, nil
		}
		if time.Now().After(end) {
			return false, nil
		}
	}
}

// rdMaintSurvey reads the server's survey.
func (j *backupJob) rdMaintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c, err := j.rdConn(sctx)
	if err != nil {
		return j.fail("reading", err)
	}
	defer c.close()
	s, err := rdMaintSurveyOf(sctx, c)
	if err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, ServerVersion: s.Version, RdMaintSurvey: &s}
}

func rdMaintSurveyOf(ctx context.Context, c *respConn) (tunnel.RdMaintSurvey, error) {
	info, err := rdInfo(ctx, c)
	if err != nil {
		return tunnel.RdMaintSurvey{}, err
	}
	conf := rdConfig(ctx, c, "activedefrag", "active-defrag-ignore-bytes", "active-defrag-threshold-lower", "auto-aof-rewrite-percentage")
	server := ""
	if info["valkey_version"] != "" || info["server_name"] == "valkey" {
		server = "valkey"
	}
	s := tunnel.RdMaintSurvey{
		Server: server, Version: rdVersion(info), Role: info["role"], Allocator: info["mem_allocator"],
		UsedMemory: rdInt(info, "used_memory"), RSS: rdInt(info, "used_memory_rss"),
		FragRatio: rdFloat(info, "mem_fragmentation_ratio"), FragBytes: rdInt(info, "mem_fragmentation_bytes"),
		AllocatorFragRatio: rdFloat(info, "allocator_frag_ratio"), AllocatorFragBytes: rdInt(info, "allocator_frag_bytes"),
		ActiveDefrag: conf["activedefrag"] == "yes", DefragRunning: rdInt(info, "active_defrag_running") > 0,
		DefragIgnoreBytes: rdInt(conf, "active-defrag-ignore-bytes"), DefragLower: rdInt(conf, "active-defrag-threshold-lower"),
		AOF: info["aof_enabled"] == "1", AOFRewriting: info["aof_rewrite_in_progress"] == "1",
		AOFScheduled: info["aof_rewrite_scheduled"] == "1",
		AOFBaseSize:  rdInt(info, "aof_base_size"), AOFCurrentSize: rdInt(info, "aof_current_size"),
		AutoRewritePct:   rdInt(conf, "auto-aof-rewrite-percentage"),
		AOFRewriteFailed: info["aof_last_bgrewrite_status"] == "err", AOFWriteFailed: info["aof_last_write_status"] == "err",
		Saving: info["rdb_bgsave_in_progress"] == "1" || info["aof_rewrite_in_progress"] == "1",
	}
	if _, ok := info["mem_fragmentation_bytes"]; !ok {
		s.FragBytes = s.RSS - s.UsedMemory
	}
	if v, err := adminDo(ctx, c, "MEMORY", "DOCTOR"); err == nil {
		d := strings.TrimSpace(v.V)
		if len(d) > rdDoctorMax {
			d = strings.ToValidUTF8(d[:rdDoctorMax], "") + "…"
		}
		s.Doctor, s.DoctorIssues = d, tunnel.RdDoctorIssues(d)
	}
	return s, nil
}
