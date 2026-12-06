package tunnel

import "testing"

func TestMSLSN(t *testing.T) {
	a, err := ParseMSLSN("40000000038400001")
	if err != nil || a != (MSLSN{VLF: 40, Block: 384, Slot: 1}) {
		t.Fatalf("%+v %v", a, err)
	}
	b, _ := ParseMSLSN("40000000036800001")
	c, _ := ParseMSLSN("41000000000800001")
	if !a.After(b) || b.After(a) || !c.After(a) || a.After(a) {
		t.Fatal("order")
	}
	if a.Pos()-b.Pos() != 16*512 || c.Pos() <= a.Pos() {
		t.Fatalf("positions %d %d %d", a.Pos(), b.Pos(), c.Pos())
	}
	if z, err := ParseMSLSN("0"); err != nil || z.Pos() != 0 {
		t.Fatalf("zero: %+v %v", z, err)
	}
	// The views print this for a position not reached yet, such as a
	// primary's recovery_lsn before any failover.
	if n, err := ParseMSLSN("4294967295429496729500001"); err != nil || !n.None() {
		t.Fatalf("the views' none: %+v %v", n, err)
	}
	for _, bad := range []string{"", "12x", "-1", "99999999999000000000000000"} {
		if l, err := ParseMSLSN(bad); err == nil {
			t.Fatalf("%q read as %+v", bad, l)
		}
	}
}
