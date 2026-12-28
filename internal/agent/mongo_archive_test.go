package agent

import (
	"bytes"
	"encoding/binary"
	"hash/crc64"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// moArchiveBuilder writes an archive the way mongodump does.
type moArchiveBuilder struct{ b bytes.Buffer }

func (m *moArchiveBuilder) doc(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := bson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	m.b.Write(raw)
	return raw
}

func (m *moArchiveBuilder) term() { m.b.Write([]byte{0xff, 0xff, 0xff, 0xff}) }

// mongodumpArchive is an archive of db shop: orders with n documents,
// items with none, a view over orders, and a time series collection.
func mongodumpArchive(t *testing.T, n int, badCRC bool) []byte {
	t.Helper()
	m := &moArchiveBuilder{}
	_ = binary.Write(&m.b, binary.LittleEndian, moArchiveMagic)
	m.doc(t, bson.D{{Key: "concurrent_collections", Value: int32(4)}, {Key: "version", Value: "0.1"},
		{Key: "server_version", Value: "8.0.4"}, {Key: "tool_version", Value: "100.10.0"}})
	for _, c := range []bson.D{
		{{Key: "db", Value: "shop"}, {Key: "collection", Value: "orders"}, {Key: "metadata", Value: "{}"}, {Key: "type", Value: ""}},
		{{Key: "db", Value: "shop"}, {Key: "collection", Value: "items"}, {Key: "metadata", Value: "{}"}, {Key: "type", Value: ""}},
		{{Key: "db", Value: "shop"}, {Key: "collection", Value: "big"}, {Key: "metadata", Value: "{}"}, {Key: "type", Value: "view"}},
		{{Key: "db", Value: "shop"}, {Key: "collection", Value: "ts"}, {Key: "metadata", Value: "{}"}, {Key: "type", Value: "timeseries"}},
	} {
		m.doc(t, c)
	}
	m.term()
	ns := func(coll string, eof bool, crc int64) bson.D {
		return bson.D{{Key: "db", Value: "shop"}, {Key: "collection", Value: coll}, {Key: "EOF", Value: eof}, {Key: "CRC", Value: crc}}
	}
	// orders in two segments, as concurrent collections interleave.
	h := crc64.New(crc64.MakeTable(crc64.ECMA))
	for seg := range 2 {
		m.doc(t, ns("orders", false, 0))
		for i := range n {
			if i%2 == seg {
				h.Write(m.doc(t, bson.D{{Key: "_id", Value: int32(i)}}))
			}
		}
		m.term()
		if seg == 0 {
			// A view's segment is empty, and ends like any other.
			m.doc(t, ns("big", false, 0))
			m.term()
			m.doc(t, ns("big", true, 0))
			m.term()
		}
	}
	crc := int64(h.Sum64())
	if badCRC {
		crc++
	}
	m.doc(t, ns("orders", true, crc))
	m.term()
	m.doc(t, ns("items", true, 0))
	m.term()
	// mongodump before 100.9 wrote a time series' buckets under
	// system.buckets.<name>.
	tsh := crc64.New(crc64.MakeTable(crc64.ECMA))
	m.doc(t, bson.D{{Key: "db", Value: "shop"}, {Key: "collection", Value: "system.buckets.ts"}, {Key: "EOF", Value: false}, {Key: "CRC", Value: int64(0)}})
	tsh.Write(m.doc(t, bson.D{{Key: "_id", Value: "bucket"}}))
	m.term()
	m.doc(t, bson.D{{Key: "db", Value: "shop"}, {Key: "collection", Value: "system.buckets.ts"}, {Key: "EOF", Value: true}, {Key: "CRC", Value: int64(tsh.Sum64())}})
	m.term()
	return m.b.Bytes()
}

func TestReadMongodumpArchive(t *testing.T) {
	a, err := readMoArchive(bytes.NewReader(mongodumpArchive(t, 7, false)))
	if err != nil {
		t.Fatal(err)
	}
	if a.Database != "shop" || a.Server != "8.0.4" || a.Tool != "100.10.0" {
		t.Fatalf("header: %+v", a)
	}
	want := []moArchiveColl{{"items", 0}, {"orders", 7}, {"ts", 1}}
	if len(a.Collections) != len(want) {
		t.Fatalf("collections: %+v", a.Collections)
	}
	for i, c := range want {
		if a.Collections[i] != c {
			t.Fatalf("collection %d is %+v, want %+v", i, a.Collections[i], c)
		}
	}
	if len(a.Views) != 1 || a.Views[0] != "big" || a.docs() != 8 {
		t.Fatalf("views %v, %d documents", a.Views, a.docs())
	}
}

// mongorestore --dryRun reads none of the documents, so an archive cut
// short or damaged passes it. These are what a verify used to have no
// reader for at all.
func TestMongodumpArchiveDamage(t *testing.T) {
	good := mongodumpArchive(t, 7, false)
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"not an archive":         {[]byte("-- MySQL dump"), "not a mongodump archive"},
		"empty":                  {nil, "empty"},
		"cut in the prelude":     {good[:60], "cut short"},
		"cut in a document":      {good[:len(good)/2], "cut short"},
		"cut before an EOF":      {good[:len(good)-40], "cut short"},
		"no last terminator":     {good[:len(good)-4], "cut short"},
		"a damaged document":     {mongodumpArchive(t, 7, true), "CRC-64"},
		"two databases":          {twoDatabases(t), "2 databases"},
		"a document of 1 GiB":    {hugeDoc(), "not BSON"},
		"a terminator for a doc": {append(append([]byte{}, good[:len(good)-4]...), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff), "terminator"},
	} {
		_, err := readMoArchive(bytes.NewReader(c.data))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// A byte changed inside a document's value is a CRC mismatch.
	bad := append([]byte{}, good...)
	i := bytes.Index(bad, []byte("_id")) + 4
	for bytes.Index(bad[i:], []byte("_id")) >= 0 && i < len(bad)/2 {
		i += bytes.Index(bad[i:], []byte("_id")) + 4
	}
	bad[i] ^= 1
	if _, err := readMoArchive(bytes.NewReader(bad)); err == nil || !strings.Contains(err.Error(), "CRC-64") {
		t.Errorf("a changed document: %v", err)
	}
}

func twoDatabases(t *testing.T) []byte {
	m := &moArchiveBuilder{}
	_ = binary.Write(&m.b, binary.LittleEndian, moArchiveMagic)
	m.doc(t, bson.D{{Key: "version", Value: "0.1"}})
	m.doc(t, bson.D{{Key: "db", Value: "a"}, {Key: "collection", Value: "x"}})
	m.doc(t, bson.D{{Key: "db", Value: "b"}, {Key: "collection", Value: "y"}})
	m.term()
	return m.b.Bytes()
}

func hugeDoc() []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, moArchiveMagic)
	_ = binary.Write(&b, binary.LittleEndian, int32(1<<30))
	return b.Bytes()
}

// Every collection of the database, and nothing else, is restored, under
// the new name: the patterns escape what the Database Tools treat as
// special.
func TestMongoRestoreNamespaces(t *testing.T) {
	if got := moNSPattern("shop"); got != "shop.*" {
		t.Fatal(got)
	}
	if got := moNSPattern(`we*ird\db`); got != `we\*ird\\db.*` {
		t.Fatal(got)
	}
}

// The tools sign in through a file, never the command line; the password
// is escaped into the address, and the file is the agent's own.
func TestMongoToolConfig(t *testing.T) {
	u := moToolURI("127.0.0.1", 27017, mongoCred("root", `p@ss:w/o"rd`, "admin", "SCRAM-SHA-256"))
	if !strings.HasPrefix(u, "mongodb://root:p%40ss%3Aw%2Fo%22rd@127.0.0.1:27017/?directConnection=true") ||
		!strings.HasSuffix(u, "&authSource=admin&authMechanism=SCRAM-SHA-256") {
		t.Fatal(u)
	}
	u = moToolURI("/run/mongodb/mongodb-27017.sock", 0, mongoCred("root", "pw", "", ""))
	if !strings.HasPrefix(u, "mongodb://root:pw@%2Frun%2Fmongodb%2Fmongodb-27017.sock/") {
		t.Fatal(u)
	}
	var e moToolErr
	_, _ = e.Write([]byte("2026-12-28T03:47:10.413+0000\t503 document(s) restored successfully. 2 document(s) failed to restore.\n" +
		"2026-12-28T03:47:10.414+0000\tFailed: shop.orders: error restoring: E11000 duplicate key\n"))
	if e.failed != 2 || e.last != "Failed: shop.orders: error restoring: E11000 duplicate key" {
		t.Fatalf("%+v", e)
	}
}

func mongoCred(user, pw, source, mech string) options.Credential {
	return options.Credential{Username: user, Password: pw, AuthSource: source, AuthMechanism: mech}
}
