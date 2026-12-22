package tunnel

import (
	"strings"
	"testing"
)

// The approved text is the whole of what runs: the same keys in any order
// are one text, a key that is not pid@start is refused before it is ever
// offered for approval, and a restart is in the text only when asked for.
func TestPGConnsText(t *testing.T) {
	a, err := PGConnsText(&PGAdminOp{Kind: AdminConnsEnd, Conns: &PGConnsSpec{Keys: []string{"7@2", "5@1", "7@2"}}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := PGConnsText(&PGAdminOp{Kind: AdminConnsEnd, Conns: &PGConnsSpec{Keys: []string{"5@1", "7@2"}}})
	if a != b || !strings.HasPrefix(a, "END CONNECTIONS 5@1, 7@2 ") {
		t.Fatalf("%q / %q", a, b)
	}
	for _, bad := range []string{"0@1", "5", "5@", "5@1; DROP TABLE x", "-5@1", "99999999999@1"} {
		if _, err := PGConnsText(&PGAdminOp{Kind: AdminConnsEnd, Conns: &PGConnsSpec{Keys: []string{bad}}}); err == nil {
			t.Errorf("%q was taken for a connection", bad)
		}
	}
	if _, err := PGConnsText(&PGAdminOp{Kind: AdminConnsEnd, Conns: &PGConnsSpec{}}); err == nil {
		t.Error("ending nothing was accepted")
	}
	keys := make([]string, MaxPGConnsEnd+1)
	for i := range keys {
		keys[i] = PGBackendKey(i+1, 1)
	}
	if _, err := PGConnsText(&PGAdminOp{Kind: AdminConnsEnd, Conns: &PGConnsSpec{Keys: keys}}); err == nil {
		t.Error("too many at once was accepted")
	}

	keep, _ := PGConnsText(&PGAdminOp{Kind: AdminConnsReserve, Conns: &PGConnsSpec{Reserve: 3}})
	if keep != "ALTER SYSTEM SET reserved_connections = '3';\nGRANT pg_use_reserved_connections TO argus_people;\nSELECT pg_reload_conf()" {
		t.Fatalf("%q", keep)
	}
	loud, _ := PGConnsText(&PGAdminOp{Kind: AdminConnsReserve, Conns: &PGConnsSpec{Reserve: 3}, Restart: true})
	if !strings.HasSuffix(loud, ";\nRESTART POSTGRES") {
		t.Fatalf("%q", loud)
	}
	stop, _ := PGConnsText(&PGAdminOp{Kind: AdminConnsReserve, Conns: &PGConnsSpec{}})
	if !strings.Contains(stop, "ALTER SYSTEM RESET reserved_connections") || !strings.Contains(stop, "REVOKE pg_use_reserved_connections FROM argus_people") {
		t.Fatalf("%q", stop)
	}
	for _, n := range []int{-1, PGReserveMax + 1} {
		if _, err := PGConnsText(&PGAdminOp{Kind: AdminConnsReserve, Conns: &PGConnsSpec{Reserve: n}}); err == nil {
			t.Errorf("keeping %d was accepted", n)
		}
	}
	if PGConnsMutates(&PGAdminOp{Kind: AdminConns}) || (&PGAdminOp{Kind: AdminConns}).Mutates() {
		t.Error("reading the connections counts as a change")
	}
}

func TestPGConnCount(t *testing.T) {
	c := PGConnCount{Max: 100, SuperuserReserved: 3, Reserved: 5}
	if c.Ordinary() != 92 {
		t.Fatal(c.Ordinary())
	}
	for _, tc := range []struct {
		inUse         int
		nearly, eased bool
	}{{70, false, true}, {73, false, true}, {74, false, false}, {82, false, false}, {83, true, false}, {100, true, false}} {
		c.InUse = tc.inUse
		if c.NearlyFull() != tc.nearly || c.Eased() != tc.eased {
			t.Errorf("%d of 92: nearly %v eased %v", tc.inUse, c.NearlyFull(), c.Eased())
		}
	}
	if (PGConnCount{Max: 3, SuperuserReserved: 3}).NearlyFull() {
		t.Error("a server with no ordinary slots is always nearly full")
	}
	if (PGConnCount{Reserved: 3}).ArgusKept() || (PGConnCount{ArgusReserved: true}).ArgusKept() {
		t.Error("kept without both the slots and the grant")
	}
}

func TestPGBackendKey(t *testing.T) {
	pid, start, ok := PGBackendKeySplit(PGBackendKey(4242, 1734840000123456))
	if !ok || pid != 4242 || start != 1734840000123456 {
		t.Fatal(pid, start, ok)
	}
}
