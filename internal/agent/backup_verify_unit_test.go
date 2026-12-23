package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"
)

// manifestOf builds a backup_manifest the way Postgres writes one: the
// files, then a last line with the SHA-256 of everything before it.
func manifestOf(files string) []byte {
	body := `{ "PostgreSQL-Backup-Manifest-Version": 1,
"Files": [
` + files + `
],
"WAL-Ranges": [
{ "Timeline": 1, "Start-LSN": "0/2000028", "End-LSN": "0/2000100" }
],
`
	sum := sha256.Sum256([]byte(body))
	return []byte(body + `"Manifest-Checksum": "` + hex.EncodeToString(sum[:]) + `"}` + "\n")
}

func crc32c(s string) string {
	return crc32cHex(crc32.Checksum([]byte(s), crc32.MakeTable(crc32.Castagnoli)))
}

// Postgres writes a CRC-32C in the machine's byte order: Go's big-endian Sum
// failed every file of every whole-server backup when it was compared.
func TestCRC32CIsWrittenAsPostgresWritesIt(t *testing.T) {
	// PG_VERSION holding "17\n": a Postgres 17 backup_manifest records 64440205.
	if got := crc32cHex(crc32.Checksum([]byte("17\n"), crc32.MakeTable(crc32.Castagnoli))); got != "64440205" {
		t.Fatalf("got %s", got)
	}
}

func TestCompareManifest(t *testing.T) {
	pgVersion := "16\n"
	seen := map[string]fileSum{
		"PG_VERSION":  {size: int64(len(pgVersion)), sums: map[string]string{"CRC32C": crc32c(pgVersion)}},
		"global/1262": {size: 8192, sums: map[string]string{"CRC32C": "00000000"}},
	}
	good := manifestOf(fmt.Sprintf(`{ "Path": "PG_VERSION", "Size": 3, "Last-Modified": "2026-11-01 00:00:00 GMT", "Checksum-Algorithm": "CRC32C", "Checksum": "%s" },
{ "Path": "global/1262", "Size": 8192, "Last-Modified": "2026-11-01 00:00:00 GMT", "Checksum-Algorithm": "CRC32C", "Checksum": "00000000" }`, crc32c(pgVersion)))
	n, err := compareManifest(good, seen)
	if err != nil || n != 2 {
		t.Fatalf("a matching backup: %d %v", n, err)
	}

	cases := []struct {
		name  string
		files string
		want  string
	}{
		{"a file the tar lacks", `{ "Path": "base/1/1259", "Size": 8192, "Checksum-Algorithm": "CRC32C", "Checksum": "00000000" }`, "base/1/1259 is missing"},
		{"a file cut short", `{ "Path": "global/1262", "Size": 16384, "Checksum-Algorithm": "CRC32C", "Checksum": "00000000" }`, "is 8192 bytes, the manifest says 16384"},
		{"a flipped bit", `{ "Path": "global/1262", "Size": 8192, "Checksum-Algorithm": "CRC32C", "Checksum": "00000001" }`, "does not match its CRC32C checksum"},
		{"an unknown algorithm", `{ "Path": "global/1262", "Size": 8192, "Checksum-Algorithm": "MD5", "Checksum": "00" }`, "a kind Argus does not know"},
	}
	for _, c := range cases {
		_, err := compareManifest(manifestOf(c.files), seen)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// No checksum in the manifest still checks the size.
	if _, err := compareManifest(manifestOf(`{ "Path": "global/1262", "Size": 8192, "Checksum-Algorithm": "NONE" }`), seen); err != nil {
		t.Errorf("a manifest without checksums: %v", err)
	}
}

// A manifest edited after the backup, to match a changed file, no longer
// matches its own checksum: that is what makes the per-file sums worth
// anything.
func TestManifestSelfCheck(t *testing.T) {
	m := manifestOf(`{ "Path": "PG_VERSION", "Size": 3, "Checksum-Algorithm": "CRC32C", "Checksum": "aabbccdd" }`)
	if err := manifestSelfCheck(m); err != nil {
		t.Fatalf("a good manifest: %v", err)
	}
	edited := []byte(strings.Replace(string(m), "aabbccdd", "aabbccde", 1))
	if err := manifestSelfCheck(edited); err == nil || !strings.Contains(err.Error(), "its own checksum") {
		t.Fatalf("an edited manifest: %v", err)
	}
	if err := manifestSelfCheck([]byte(`{ "Files": [`)); err == nil {
		t.Fatal("a manifest cut short passed")
	}
	if _, err := compareManifest(edited, nil); err == nil {
		t.Fatal("compareManifest trusted an edited manifest")
	}
}

func TestDumpTablesCountsTablesAcrossWrites(t *testing.T) {
	dump := "-- MySQL dump 10.13\n--\n-- Dumping data for table `orders`\n--\nINSERT INTO `orders` VALUES (1);\n" +
		"-- Dumping data for table `odd``name`\n" + strings.Repeat("x", 10000) + "\n-- Dumping data for table `items`\n" +
		"-- Dumping data for table `broken\n-- Dump completed on 2026-11-01\n"
	for _, chunk := range []int{1, 7, 4096, len(dump)} {
		var d dumpTables
		for i := 0; i < len(dump); i += chunk {
			_, _ = d.Write([]byte(dump[i:min(i+chunk, len(dump))]))
		}
		got := strings.Join(d.names(), ",")
		if got != "orders,odd`name,items" {
			t.Errorf("chunks of %d: %q", chunk, got)
		}
	}
}

func TestAmcheckProblems(t *testing.T) {
	out := `heap table "shop.public.orders", block 12, offset 3:
    xmin 4294967295 precedes relation freeze threshold 0:731
btree index "shop.public.orders_pkey":
    mismatch between parent key and child high key in index "orders_pkey"

`
	got := amcheckProblems(out)
	if len(got) != 2 || !strings.HasPrefix(got[0], `heap table "shop.public.orders", block 12, offset 3: xmin`) ||
		!strings.Contains(got[1], "mismatch between parent key") {
		t.Fatalf("%q", got)
	}
	if p := amcheckProblems("\n"); len(p) != 0 {
		t.Fatalf("nothing found read as %q", p)
	}
	errs := amcheckErrors("0/12 relations (0%), 0/100 pages (0%)\rpg_amcheck: error: connection failed\n12/12 relations (100%), 100/100 pages (100%)\n")
	if errs != "pg_amcheck: error: connection failed" {
		t.Fatalf("progress left in the errors: %q", errs)
	}
}

func TestClickHouseNames(t *testing.T) {
	for engine, want := range map[string]bool{
		"MergeTree": true, "ReplacingMergeTree": true, "ReplicatedMergeTree": true, "Log": true, "TinyLog": true, "StripeLog": true,
		"Memory": false, "View": false, "MaterializedView": false, "Distributed": false, "Dictionary": false,
	} {
		if chCheckable(engine) != want {
			t.Errorf("%s: %v", engine, !want)
		}
	}
	for name, want := range map[string]bool{
		"metadata/events/clicks.sql": true, "metadata/events.sql": false, "data/events/clicks/all_1_1_0/checksums.txt": false,
		"metadata/events/clicks.sql.bak": false, "metadata/a/b/c.sql": false,
	} {
		if isCHTableMetadata(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}
