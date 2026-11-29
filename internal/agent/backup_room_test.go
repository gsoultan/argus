package agent

import (
	"bytes"
	"errors"
	"testing"
)

// A backup stops before its disk is down to the reserve Argus leaves free,
// and says why; with room it writes on.
func TestBackupStopsBeforeTheDiskFills(t *testing.T) {
	const g = int64(1) << 30
	free := 50 * g
	old := diskSpace
	diskSpace = func(string) (int64, int64) { return free, 100 * g }
	t.Cleanup(func() { diskSpace = old })

	var out bytes.Buffer
	w := &countWriter{w: &out, job: &backupJob{}, dir: "/backups"}
	chunk := make([]byte, 1<<20)
	for range 70 {
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("stopped with room left: %v", err)
		}
	}
	free = 10 * g // a tenth of the disk: the reserve
	var err error
	for i := 0; i < 70 && err == nil; i++ {
		_, err = w.Write(chunk)
	}
	var full errDiskFull
	if !errors.As(err, &full) {
		t.Fatalf("wrote on into the reserve: %v", err)
	}
	if full.dir != "/backups" || full.reserve != humanBytes(10*g) {
		t.Fatalf("the reason: %+v", full)
	}
}
