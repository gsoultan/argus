package agent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

/*
mongodump's archive, read without mongorestore: what a verify and a test
restore need to know about a backup of a MongoDB database.

	magic ─ header ─ collection metadata… ─ terminator ─ (segment | EOF)…
	segment = namespace header, documents…, terminator
	EOF     = namespace header with EOF: true and the CRC-64 (ECMA) of
	          every document of the namespace, terminator

The format is mongo-tools' common/archive (spec.md there). mongorestore
--dryRun does not read the documents, so a cut-short archive passes it;
this reader goes to the end, counts each collection's documents and checks
each one's CRC, which is what mongorestore itself checks during a real
restore.
*/

// moArchiveMagic opens every mongodump archive, little-endian.
const moArchiveMagic uint32 = 0x8199e26d

// moArchiveMaxDoc bounds one document: BSON's own limit is 16 MiB, and
// mongodump's headers are small.
const moArchiveMaxDoc = 48 << 20

// moArchive is what an archive holds.
type moArchive struct {
	// Server and Tool are the versions the header records.
	Server, Tool string
	// Database is the one database the archive is of ("" if it holds none).
	Database string
	// Collections are the collections with data, in name order, with their
	// document counts. A time series collection's documents are its
	// buckets; a view has none.
	Collections []moArchiveColl
	// Views and TimeSeries name those, which mongorestore recreates from
	// the metadata.
	Views, TimeSeries []string
}

// moArchiveColl is one collection's documents in an archive.
type moArchiveColl struct {
	Name string
	Docs int64
}

// names are the collections with data, in name order.
func (a moArchive) names() []string {
	out := make([]string, 0, len(a.Collections))
	for _, c := range a.Collections {
		out = append(out, c.Name)
	}
	return out
}

// docs is the documents in all collections.
func (a moArchive) docs() int64 {
	var n int64
	for _, c := range a.Collections {
		n += c.Docs
	}
	return n
}

// moArchiveReader reads one archive.
type moArchiveReader struct {
	r   *bufio.Reader
	buf []byte
}

// next reads one document, or reports the terminator with nil.
func (m *moArchiveReader) next() (bson.Raw, error) {
	var size [4]byte
	if _, err := io.ReadFull(m.r, size[:]); err != nil {
		return nil, err
	}
	n := int32(binary.LittleEndian.Uint32(size[:]))
	if n == -1 {
		return nil, nil
	}
	if n < 5 || n > moArchiveMaxDoc {
		return nil, fmt.Errorf("a document of %d bytes is not BSON", n)
	}
	if cap(m.buf) < int(n) {
		m.buf = make([]byte, n)
	}
	doc := m.buf[:n]
	copy(doc, size[:])
	if _, err := io.ReadFull(m.r, doc[4:]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	raw := bson.Raw(doc)
	if err := raw.Validate(); err != nil {
		return nil, fmt.Errorf("a document is not valid BSON: %w", err)
	}
	return raw, nil
}

// readMoArchive reads an archive to its end. It fails on anything that is
// not one, cut short, or whose documents do not match their CRC.
func readMoArchive(r io.Reader) (moArchive, error) {
	var a moArchive
	m := &moArchiveReader{r: bufio.NewReaderSize(r, 256<<10)}
	var magic [4]byte
	if _, err := io.ReadFull(m.r, magic[:]); err != nil {
		return a, fmt.Errorf("the backup is empty: %w", err)
	}
	if binary.LittleEndian.Uint32(magic[:]) != moArchiveMagic {
		return a, errors.New("the backup is not a mongodump archive")
	}
	head, err := m.next()
	if err != nil {
		return a, fmt.Errorf("the archive is cut short in its header: %w", err)
	}
	if head == nil {
		return a, errors.New("the archive has no header")
	}
	a.Server, _ = head.Lookup("server_version").StringValueOK()
	a.Tool, _ = head.Lookup("tool_version").StringValueOK()

	// The prelude: one document per collection, then the terminator.
	want := map[string]bool{}
	views := map[string]bool{}
	dbs := map[string]bool{}
	for {
		doc, err := m.next()
		if err != nil {
			return a, fmt.Errorf("the archive's list of collections is cut short: %w", err)
		}
		if doc == nil {
			break
		}
		db, _ := doc.Lookup("db").StringValueOK()
		coll, _ := doc.Lookup("collection").StringValueOK()
		typ, _ := doc.Lookup("type").StringValueOK()
		if coll == "" {
			continue
		}
		dbs[db] = true
		switch typ {
		case "view":
			a.Views = append(a.Views, coll)
			views[db+"."+coll] = true
		case "timeseries":
			// Its buckets are under its own name, or under
			// system.buckets.<name> from mongodump before 100.9.
			a.TimeSeries = append(a.TimeSeries, coll)
			want[db+"."+coll] = true
		default:
			want[db+"."+coll] = true
		}
	}
	if len(dbs) > 1 {
		return a, fmt.Errorf("the archive holds %d databases, not one", len(dbs))
	}
	for db := range dbs {
		a.Database = db
	}

	// The data: segments of each namespace, and its EOF with the CRC.
	table := crc64.MakeTable(crc64.ECMA)
	type nsState struct {
		docs int64
		crc  hash.Hash64
		done bool
	}
	seen := map[string]*nsState{}
	for {
		doc, err := m.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return a, fmt.Errorf("the archive is cut short: %w", err)
		}
		if doc == nil {
			return a, errors.New("the archive has a terminator where a collection should start")
		}
		db, _ := doc.Lookup("db").StringValueOK()
		coll, _ := doc.Lookup("collection").StringValueOK()
		eof, _ := doc.Lookup("EOF").BooleanOK()
		ns := db + "." + coll
		st := seen[ns]
		if st == nil {
			st = &nsState{crc: crc64.New(table)}
			seen[ns] = st
		}
		if st.done {
			return a, fmt.Errorf("%s has data after its end", ns)
		}
		if eof {
			crc, _ := doc.Lookup("CRC").Int64OK()
			if t, err := m.next(); err != nil || t != nil {
				return a, fmt.Errorf("the end of %s is cut short", ns)
			}
			if int64(st.crc.Sum64()) != crc {
				return a, fmt.Errorf("%s does not match its CRC-64: the backup is damaged", ns)
			}
			st.done = true
			continue
		}
		for {
			d, err := m.next()
			if err != nil {
				return a, fmt.Errorf("%s is cut short after %d documents: %w", ns, st.docs, err)
			}
			if d == nil {
				break
			}
			st.crc.Write(d)
			st.docs++
		}
	}
	var missing []string
	for ns := range want {
		st := seen[ns]
		if st == nil {
			db, coll, _ := strings.Cut(ns, ".")
			st = seen[db+".system.buckets."+coll]
		}
		if st == nil || !st.done {
			missing = append(missing, ns)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return a, fmt.Errorf("the archive ends before %s does: it was cut short", strings.Join(missing, ", "))
	}
	for ns, st := range seen {
		if !st.done {
			return a, fmt.Errorf("the archive ends in the middle of %s: it was cut short", ns)
		}
		if views[ns] {
			continue
		}
		_, coll, _ := strings.Cut(ns, ".")
		a.Collections = append(a.Collections, moArchiveColl{Name: strings.TrimPrefix(coll, "system.buckets."), Docs: st.docs})
	}
	slices.SortFunc(a.Collections, func(x, y moArchiveColl) int { return strings.Compare(x.Name, y.Name) })
	slices.Sort(a.Views)
	slices.Sort(a.TimeSeries)
	return a, nil
}
