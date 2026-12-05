//go:build !windows

package agent

import (
	"os"
	"syscall"
)

// chownLike gives path the owner and group of info's file, so a file put in
// place of another stays readable by the account that read the old one.
func chownLike(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if err := os.Chown(path, int(st.Uid), int(st.Gid)); err != nil && !os.IsPermission(err) {
		return err
	}
	return nil
}

// fchownLike is chownLike on an open file: by its descriptor, so a path
// swapped for a symlink in a folder another account can write to cannot
// redirect the chown.
func fchownLike(f *os.File, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return f.Chown(int(st.Uid), int(st.Gid))
}
