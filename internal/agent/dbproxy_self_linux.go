//go:build linux

package agent

import (
	"bytes"
	"os"
	"runtime"
	"strconv"
	"syscall"
)

/*
What an argus-dbproxy process uses, read by the process itself and given on
its stats line, so the console can set the pooler's own cost beside what it
serves. The agent cannot read another process's figures as cheaply: the
service runs as a dynamic user, and its descriptors are behind the ptrace
check. Read here they need no privilege at all.

Totals and counts only. The agent turns processor seconds into a share by
comparing two readings, as it does for the machine's own processor.
*/

// dbproxySelf is the process's own usage.
type dbproxySelf struct {
	// CPUSeconds is user plus system time since the process started.
	CPUSeconds float64 `json:"cpuSeconds"`
	// CPUs is how many processors the machine offers it, to read a share of
	// the whole machine from CPUSeconds.
	CPUs int `json:"cpus"`
	// RSS is resident memory in bytes; 0 when it could not be read.
	RSS uint64 `json:"rss"`
	// FDs is the descriptors open now, every client and server connection
	// among them, and FDLimit the most it may open; -1 and 0 when unread.
	FDs     int    `json:"fds"`
	FDLimit uint64 `json:"fdLimit"`
	// Threads is the kernel's count for the process; Goroutines Go's.
	Threads    int `json:"threads"`
	Goroutines int `json:"goroutines"`
}

// readDBProxySelf reads the process's usage from proc, a /proc.
func readDBProxySelf(proc string) dbproxySelf {
	s := dbproxySelf{CPUs: runtime.NumCPU(), FDs: -1, Goroutines: runtime.NumGoroutine()}
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		s.CPUSeconds = tvSeconds(ru.Utime) + tvSeconds(ru.Stime)
	}
	var lim syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) == nil {
		s.FDLimit = lim.Cur
	}
	if b, err := os.ReadFile(proc + "/self/statm"); err == nil {
		s.RSS = statmResident(b) * uint64(os.Getpagesize())
	}
	if b, err := os.ReadFile(proc + "/self/status"); err == nil {
		s.Threads = statusThreads(b)
	}
	if f, err := os.Open(proc + "/self/fd"); err == nil {
		names, err := f.Readdirnames(-1)
		f.Close()
		if err == nil {
			// The directory itself, opened to count it, is not the pool's.
			s.FDs = max(len(names)-1, 0)
		}
	}
	return s
}

func tvSeconds(tv syscall.Timeval) float64 {
	return float64(tv.Sec) + float64(tv.Usec)/1e6
}

// statmResident is the second field of /proc/<pid>/statm: resident pages.
func statmResident(b []byte) uint64 {
	f := bytes.Fields(b)
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.ParseUint(string(f[1]), 10, 64)
	return n
}

// statusThreads is the Threads: line of /proc/<pid>/status.
func statusThreads(b []byte) int {
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if v, ok := bytes.CutPrefix(line, []byte("Threads:")); ok {
			n, _ := strconv.Atoi(string(bytes.TrimSpace(v)))
			return n
		}
	}
	return 0
}
