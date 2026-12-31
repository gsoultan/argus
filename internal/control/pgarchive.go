package control

import (
	"bytes"
	"errors"
	"fmt"
)

/*
pgArchive reads the head of a file someone uploads as a backup: pg_dump's
custom format starts with a fixed header (pg_backup_archiver.c, WriteHead)
that says which pg_dump wrote it, from which server, of which database, and
how it is compressed. Nothing past the header is read here; pg_restore on
the server reads the rest, and a verify runs it to the end.

	"PGDMP" vmaj vmin vrev intSize offSize format
	compression algorithm (1 byte, archive 1.15+) | compression level (int)
	7 ints (the creation time), dbname, server version, pg_dump version

An int is a sign byte then intSize bytes, least significant first; a string
is an int length then its bytes (-1 is NULL).
*/

// pgArchive is what the header of a pg_dump archive says.
type pgArchive struct {
	// Version is the archive format's, as 1.15.0.
	Version       string
	DBName        string
	ServerVersion string
	DumpVersion   string
	// Compression is none, gzip, lz4 or zstd.
	Compression string
}

// pgArchiveHead is how much of a file pgArchiveInfo needs, at most.
const pgArchiveHead = 4096

// pgArchCustom is the custom format's number in the header. A tar file is
// told by its own header first, so a PGDMP header in any other format is a
// directory dump's toc.dat.
const pgArchCustom = 1

// errNotCustomArchive and its kin say what was uploaded instead, and what
// to run to make one Argus can restore.
var (
	errPlainSQL = errors.New("this is a plain SQL dump, which pg_restore cannot read and which Argus will not run as the server's admin account; " +
		"make the dump again in pg_dump's custom format: pg_dump -Fc -f mydb.dump mydb (in pgAdmin: Backup…, Format Custom)")
	errTarArchive = errors.New("this is a pg_dump archive in tar format; Argus restores the custom format: " +
		"pg_dump -Fc -f mydb.dump mydb, or pg_restore -Fc -f mydb.dump yourfile.tar to convert it")
	errDirArchive = errors.New("this is the table of contents of a directory-format dump, which is a folder, not one file; " +
		"make the dump in pg_dump's custom format: pg_dump -Fc -f mydb.dump mydb")
	errArgusDump = errors.New("this is an Argus backup (.argusdump); restore it from the Backups of the database it was taken of, " +
		"where Restore can put it on another server")
	errNotArchive = errors.New("this is not a pg_dump archive; make one in pg_dump's custom format: pg_dump -Fc -f mydb.dump mydb")
)

// pgArchiveInfo reads head, the first bytes of a file, as a pg_dump
// custom-format archive, or says what it is instead.
func pgArchiveInfo(head []byte) (pgArchive, error) {
	switch {
	case bytes.HasPrefix(head, []byte("ARGUSDUMP")):
		return pgArchive{}, errArgusDump
	case len(head) >= 262 && string(head[257:262]) == "ustar":
		return pgArchive{}, errTarArchive
	case !bytes.HasPrefix(head, []byte("PGDMP")):
		if looksLikeSQL(head) {
			return pgArchive{}, errPlainSQL
		}
		return pgArchive{}, errNotArchive
	}
	r := &archReader{b: head, i: 5}
	vmaj, vmin, vrev := r.byte(), r.byte(), r.byte()
	r.intSize, _ = int(r.byte()), r.byte()
	format := r.byte()
	if r.err != nil || r.intSize < 1 || r.intSize > 8 {
		return pgArchive{}, errNotArchive
	}
	if format != pgArchCustom {
		return pgArchive{}, errDirArchive
	}
	a := pgArchive{Version: fmt.Sprintf("%d.%d.%d", vmaj, vmin, vrev)}
	if vmaj > 1 || vmaj == 1 && vmin >= 15 {
		a.Compression = map[byte]string{0: "none", 1: "gzip", 2: "lz4", 3: "zstd"}[r.byte()]
	} else {
		// A level: -1 is the default (gzip), 0 none.
		if r.int() == 0 {
			a.Compression = "none"
		} else {
			a.Compression = "gzip"
		}
	}
	for range 7 {
		r.int()
	}
	a.DBName, a.ServerVersion, a.DumpVersion = r.str(), r.str(), r.str()
	if r.err != nil {
		return pgArchive{}, fmt.Errorf("the pg_dump archive's header is cut short or damaged: %w", r.err)
	}
	if a.Compression == "" {
		a.Compression = "unknown"
	}
	return a, nil
}

// looksLikeSQL is true for the start of pg_dump's plain format, or of a
// file of SQL statements.
func looksLikeSQL(head []byte) bool {
	t := bytes.TrimLeft(head, "\xef\xbb\xbf \t\r\n")
	for _, p := range []string{"--", "/*", "SET ", "CREATE ", "BEGIN", "\\connect", "\\restrict", "SELECT "} {
		if len(t) >= len(p) && bytes.EqualFold(t[:len(p)], []byte(p)) {
			return true
		}
	}
	return false
}

// archReader reads pg_dump's ints and strings from a header.
type archReader struct {
	b       []byte
	i       int
	intSize int
	err     error
}

var errArchShort = errors.New("short header")

func (r *archReader) byte() byte {
	if r.err != nil || r.i >= len(r.b) {
		r.err = errArchShort
		return 0
	}
	c := r.b[r.i]
	r.i++
	return c
}

func (r *archReader) int() int64 {
	sign := r.byte()
	var v uint64
	for k := range r.intSize {
		v |= uint64(r.byte()) << (8 * k)
	}
	if r.err != nil {
		return 0
	}
	if sign != 0 {
		return -int64(v)
	}
	return int64(v)
}

func (r *archReader) str() string {
	n := r.int()
	switch {
	case r.err != nil:
		return ""
	case n < 0:
		return ""
	case n > 1024 || r.i+int(n) > len(r.b):
		r.err = errArchShort
		return ""
	}
	s := string(r.b[r.i : r.i+int(n)])
	r.i += int(n)
	return s
}
