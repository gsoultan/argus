//go:build !windows

package agent

import (
	"os"
	"syscall"
)

// statFree is the space on dir's disk that a process other than root may
// use: what df shows as available, and what a full disk has none of.
func statFree(dir string) (int64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return int64(s.Bavail) * int64(s.Bsize), nil
}

// preallocate makes path size bytes long with its blocks allocated, so the
// space is really held and not a sparse file's promise.
func preallocate(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := allocate(f, size); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// writeZeros allocates by writing, where fallocate is not there.
func writeZeros(f *os.File, size int64) error {
	buf := make([]byte, 1<<20)
	for n := int64(0); n < size; n += int64(len(buf)) {
		if _, err := f.Write(buf[:min(int64(len(buf)), size-n)]); err != nil {
			return err
		}
	}
	return nil
}
