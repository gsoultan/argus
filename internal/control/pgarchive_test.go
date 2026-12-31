package control

import (
	"encoding/hex"
	"errors"
	"testing"
)

// The first 200 bytes of pg_dump 16's custom archive of a database called
// agenttest, gzip-compressed (pg_dump -Fc agenttest).
const pgDump16Head = "5047444d50010f0004080101002900000000090000000004000000001f000000000b000000007e000000000000000000090000006167656e7474657374002500000031362e313620285562756e74752031362e31362d307562756e7475302e32342e30342e3129002500000031362e313620285562756e74752031362e31362d307562756e7475302e32342e30342e3129000600000000400d000000000000000001000000300001000000300008000000454e434f44494e470008000000454e434f44494e470002"

func TestPGArchiveInfoReadsTheCustomHeader(t *testing.T) {
	head, _ := hex.DecodeString(pgDump16Head)
	a, err := pgArchiveInfo(head)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != "1.15.0" || a.DBName != "agenttest" || a.Compression != "gzip" ||
		a.ServerVersion != "16.16 (Ubuntu 16.16-0ubuntu0.24.04.1)" || a.DumpVersion != a.ServerVersion {
		t.Fatalf("%+v", a)
	}
	// Uncompressed (-Z0): the algorithm byte is 0.
	head[11] = 0
	if a, err := pgArchiveInfo(head); err != nil || a.Compression != "none" {
		t.Fatalf("%+v %v", a, err)
	}
	// Cut short inside the strings: damaged, not a crash.
	if _, err := pgArchiveInfo(head[:60]); err == nil {
		t.Fatal("a cut header was read")
	}
}

func TestPGArchiveInfoNamesWhatItIsInstead(t *testing.T) {
	tar := make([]byte, 600)
	copy(tar, "toc.dat")
	copy(tar[257:], "ustar")
	dirTOC, _ := hex.DecodeString("5047444d50010f0004080301")
	for name, c := range map[string]struct {
		head []byte
		want error
	}{
		"plain":     {[]byte("--\n-- PostgreSQL database dump\n--\n"), errPlainSQL},
		"plain bom": {[]byte("\xef\xbb\xbfSET statement_timeout = 0;"), errPlainSQL},
		"psql meta": {[]byte("\\connect app\n"), errPlainSQL},
		"tar":       {tar, errTarArchive},
		"directory": {dirTOC, errDirArchive},
		"argus":     {[]byte("ARGUSDUMP1\n{}"), errArgusDump},
		"gzip":      {[]byte{0x1f, 0x8b, 8, 0}, errNotArchive},
		"empty":     {nil, errNotArchive},
	} {
		if _, err := pgArchiveInfo(c.head); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}
