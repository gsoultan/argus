package agent

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

/*
MariaDB keeps a trigger's CREATE as it was written, so a trigger made as
CREATE TRIGGER `shop`.t_upper ... ON `shop`.items comes out of mysqldump
naming `shop`, and restoring it into another database creates it back in
shop, where the name is taken: ERROR 1359. MySQL 8 writes the names bare.

A dump holds one database and a trigger lives in its table's database, so
a qualifier on a trigger's name or table can only name the database
dumped. unqualifyTriggers drops both as the dump streams to mysql, which
then creates the trigger in the database restored into. The trigger's body
is left as written: a statement there that names the old database still
does, as it would after any rename.
*/

// myTriggerLine starts the line mysqldump writes a trigger's CREATE on.
var myTriggerLine = []byte("/*!50003 CREATE*/ ")

// myTriggerWord comes before the trigger's name on that line.
var myTriggerWord = []byte("/*!50003 TRIGGER ")

// triggerReader passes a dump through, unqualifying each trigger's CREATE.
type triggerReader struct {
	in   *bufio.Reader
	out  []byte
	mid  bool // in the middle of a line too long to have been looked at
	err  error
	line []byte
}

func unqualifyTriggers(r io.Reader) io.Reader {
	return &triggerReader{in: bufio.NewReaderSize(r, 1<<20)}
}

func (t *triggerReader) Read(p []byte) (int, error) {
	for len(t.out) == 0 {
		if t.err != nil {
			return 0, t.err
		}
		t.fill()
	}
	n := copy(p, t.out)
	t.out = t.out[n:]
	return n, nil
}

// fill reads the next line, or the next part of a long one.
func (t *triggerReader) fill() {
	chunk, err := t.in.ReadSlice('\n')
	full := errors.Is(err, bufio.ErrBufferFull)
	if err != nil && !full {
		t.err = err
	}
	t.line = append(t.line[:0], chunk...)
	if !t.mid && bytes.HasPrefix(t.line, myTriggerLine) {
		t.line = unqualifyTrigger(t.line)
	}
	t.mid = full
	t.out = t.line
}

// unqualifyTrigger drops the database from a trigger's name and table.
func unqualifyTrigger(line []byte) []byte {
	at := bytes.Index(line, myTriggerWord)
	if at < 0 {
		return line
	}
	i := at + len(myTriggerWord)
	line, i = dropQualifier(line, i)
	// BEFORE|AFTER INSERT|UPDATE|DELETE ON <table>
	for range 4 {
		sp := bytes.IndexByte(line[i:], ' ')
		if sp < 0 {
			return line
		}
		i += sp + 1
	}
	if !bytes.HasPrefix(line[i-3:], []byte("ON ")) && !bytes.HasPrefix(line[i-3:], []byte("on ")) {
		return line
	}
	line, _ = dropQualifier(line, i)
	return line
}

// dropQualifier removes "db." from the identifier starting at i, and returns
// where the identifier now ends.
func dropQualifier(line []byte, i int) ([]byte, int) {
	end := identEnd(line, i)
	if end < 0 || end >= len(line) || line[end] != '.' {
		return line, max(end, i)
	}
	second := identEnd(line, end+1)
	if second < 0 {
		return line, end
	}
	out := append(line[:i:i], line[end+1:]...)
	return out, second - (end + 1 - i)
}

// identEnd is where the identifier starting at i ends: a `quoted` one
// with a doubled backtick for one, or a bare one. -1 if there is none.
func identEnd(line []byte, i int) int {
	if i >= len(line) {
		return -1
	}
	if line[i] == '`' {
		for j := i + 1; j < len(line); j++ {
			if line[j] != '`' {
				continue
			}
			if j+1 < len(line) && line[j+1] == '`' {
				j++
				continue
			}
			return j + 1
		}
		return -1
	}
	j := i
	for j < len(line) && bareIdent(line[j]) {
		j++
	}
	if j == i {
		return -1
	}
	return j
}

func bareIdent(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}
