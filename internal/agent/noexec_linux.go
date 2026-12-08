//go:build linux

package agent

import "golang.org/x/sys/unix"

// mountedNoexec reports whether programs may not be run from dir's
// filesystem. A var for tests.
var mountedNoexec = func(dir string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false
	}
	return st.Flags&unix.ST_NOEXEC != 0
}
