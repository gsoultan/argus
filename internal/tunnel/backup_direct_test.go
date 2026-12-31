package tunnel

import (
	"strings"
	"testing"
)

func TestUploadPartSizeKeepsWithinTheBucketsLimits(t *testing.T) {
	for _, n := range []int64{1, UploadPartMin, UploadPartMin*UploadMaxParts - 1, UploadPartMin * UploadMaxParts,
		UploadPartMin*UploadMaxParts + 1, 5 << 40, UploadMaxParts * UploadPartLimit} {
		size := UploadPartSize(n)
		if parts := (n + size - 1) / size; parts > UploadMaxParts || size < UploadPartMin || size > UploadPartLimit || size%(1<<20) != 0 {
			t.Errorf("%d bytes: %d parts of %d", n, parts, size)
		}
	}
}

// A link is only signed for a part the file has, at the size it has: the
// agent cannot be given links to fill a bucket with.
func TestPartRequestsAreHeldToTheFile(t *testing.T) {
	begun := BackupUpload{Bytes: 25, PartSize: 10}
	md5 := strings.Repeat("A", 22) + "=="
	for _, c := range []struct {
		n    int
		size int64
		md5  string
		ok   bool
	}{{1, 10, md5, true}, {2, 10, md5, true}, {3, 5, md5, true},
		{0, 10, md5, false}, {4, 5, md5, false}, {3, 10, md5, false}, {1, 11, md5, false}, {1, 10, "", false}} {
		if err := ValidPartRequest(begun, BackupUpload{N: c.n, Size: c.size, MD5: c.md5}); (err == nil) != c.ok {
			t.Errorf("part %d of %d bytes: %v", c.n, c.size, err)
		}
	}
	if ValidPartRequest(BackupUpload{}, BackupUpload{N: 1, Size: 10, MD5: md5}) == nil {
		t.Error("a link before an upload was begun")
	}
}
