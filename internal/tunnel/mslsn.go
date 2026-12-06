package tunnel

import (
	"errors"
	"regexp"
	"strconv"
)

/*
A SQL Server log sequence number, as the availability group views print it
(numeric(25,0)): the virtual log file's sequence number, then ten digits of
the block's offset in 512-byte units, then five of the record's slot.

	40000000038400001  =  VLF 40, block 384, slot 1

They order like the log does. A cluster wants a position it can subtract,
so Pos lays them out as bytes: each virtual log file 2^36 bytes on from the
last (no real one is that large), the block at its offset in it. A lag that
crosses a virtual log file is so counted larger than it is, never smaller.
*/

// MSLSN is a SQL Server log sequence number.
type MSLSN struct {
	VLF   uint64
	Block uint64
	Slot  uint64
}

var msLSNText = regexp.MustCompile(`^[0-9]{1,25}$`)

// ParseMSLSN reads a log sequence number as the views print it.
func ParseMSLSN(s string) (MSLSN, error) {
	if !msLSNText.MatchString(s) {
		return MSLSN{}, errors.New("not a SQL Server log sequence number: " + strconv.Quote(s))
	}
	for len(s) < 16 {
		s = "0" + s
	}
	n := len(s)
	slot, _ := strconv.ParseUint(s[n-5:], 10, 64)
	block, _ := strconv.ParseUint(s[n-15:n-5], 10, 64)
	vlf, err := strconv.ParseUint(s[:n-15], 10, 32)
	if err != nil {
		return MSLSN{}, errors.New("a log sequence number past any real log: " + s)
	}
	return MSLSN{VLF: vlf, Block: block, Slot: slot}, nil
}

// None is the views' way of printing no position: every field at its
// largest.
func (l MSLSN) None() bool { return l.VLF == 1<<32-1 }

// Pos is the position as bytes, for lag.
func (l MSLSN) Pos() uint64 { return l.VLF<<36 + l.Block*512 + l.Slot }

// After says whether l is further on in the log than o.
func (l MSLSN) After(o MSLSN) bool {
	if l.VLF != o.VLF {
		return l.VLF > o.VLF
	}
	if l.Block != o.Block {
		return l.Block > o.Block
	}
	return l.Slot > o.Slot
}
