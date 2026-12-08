package agent

import (
	"os"
	"path/filepath"
)

// WriteFileDurable writes data to path through a temporary file that is
// flushed to disk before it is renamed over path, then flushes the directory
// so the rename itself survives a power cut.
//
// A rename without the flush is atomic only while the machine stays up. A
// server that loses power, or is reset because its shutdown hung, can come
// back with the new name pointing at an empty file -- XFS, the RHEL family's
// default, does exactly that. For the state a run carries across the reboot
// that ends it, the agent's own credential, or an apt source rewritten for a
// release upgrade, an empty file is worse than the old one: the agent cannot
// start, or cannot tell how the run it was following ended.
func WriteFileDurable(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir flushes a directory's entries, so a rename in it is on disk.
// Best effort: Windows cannot open a directory for this, and NTFS journals
// the rename anyway.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
