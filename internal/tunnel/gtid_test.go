package tunnel

import (
	"testing"
	"time"
)

func TestGTIDSet(t *testing.T) {
	a, err := ParseGTIDSet("3E11FA47-71CA-11E1-9E33-C80AA9429562:1-5:11-18:6,\n ad9a1c88-71ca-11e1-9e33-c80aa9429562:tag:1-3:7")
	if err != nil {
		t.Fatal(err)
	}
	if got := a.String(); got != "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-6:11-18,ad9a1c88-71ca-11e1-9e33-c80aa9429562:tag:1-3:7" {
		t.Fatalf("parsed as %s", got)
	}
	if a.Count() != 6+8+3+1 {
		t.Fatalf("count %d", a.Count())
	}
	b, _ := ParseGTIDSet("3e11fa47-71ca-11e1-9e33-c80aa9429562:1-20")
	if got := a.Minus(b).String(); got != "ad9a1c88-71ca-11e1-9e33-c80aa9429562:tag:1-3:7" {
		t.Fatalf("a minus b: %s", got)
	}
	if got := b.Minus(a).String(); got != "3e11fa47-71ca-11e1-9e33-c80aa9429562:7-10:19-20" {
		t.Fatalf("b minus a: %s", got)
	}
	if a.Union(b).Count() != 20+4 {
		t.Fatalf("union %s", a.Union(b))
	}
	if e, _ := ParseGTIDSet(""); e.Count() != 0 || e.Minus(a).String() != "" {
		t.Fatal("the empty set")
	}
	for _, bad := range []string{"uuid", "uuid:5-3", "uuid:1-x"} {
		if _, err := ParseGTIDSet(bad); err == nil {
			t.Fatalf("%q was read", bad)
		}
	}
}

func TestMariaPos(t *testing.T) {
	p, err := ParseMariaPos("0-1-1052, 1-3-17")
	if err != nil || p.Count() != 1069 {
		t.Fatalf("%v %v", p, err)
	}
	q, _ := ParseMariaPos("0-2-1060")
	if got := p.Ahead(q); len(got) != 1 || got[0] != "domain 1: 17 (the other has 0)" {
		t.Fatalf("ahead: %v", got)
	}
	if got := q.Ahead(p); len(got) != 1 {
		t.Fatalf("ahead: %v", got)
	}
	if _, err := ParseMariaPos("0-1"); err == nil {
		t.Fatal("a short GTID was read")
	}
}

// The verifiers were checked by signing in to MariaDB 10.11 and MySQL
// 8.0.46 with accounts made from them; the crypt against Drepper's vector,
// which openssl passwd -5 prints too.
func TestMyVerifiers(t *testing.T) {
	if got := sha256Crypt([]byte("Hello world!"), []byte("saltstring"), 5000); got != "5B8vYYiY.CVt1RlTTf8KbXBH3hsxY/GNooZaBBGWEc5" {
		t.Fatalf("sha256-crypt: %s", got)
	}
	v, err := MySHA2Verifier("argus-secret", "abcdefghijABCDEFGHIJ")
	if err != nil || v != "$A$005$abcdefghijABCDEFGHIJXM7sUsapx6W6HG8D9vXXquCmU.YMpUvtPNCDU03KjV8" || !ValidMyVerifier(v) {
		t.Fatalf("caching_sha2: %s %v", v, err)
	}
	if _, err := MySHA2Verifier("x", "short"); err == nil {
		t.Fatal("a short salt was taken")
	}
	if n := MyNativeVerifier("argus-secret"); !ValidMyVerifier(n) || len(n) != 41 {
		t.Fatalf("native: %s", n)
	}
	for _, bad := range []string{"", "*abc", "$A$005$' OR 1=1 -- xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"} {
		if ValidMyVerifier(bad) {
			t.Fatalf("%q passed as a verifier", bad)
		}
	}
	if !ValidMyClusterAccount("argus_repl_db2") || ValidMyClusterAccount("root") || ValidMyClusterAccount("argus_repl_x'y") {
		t.Fatal("cluster account names")
	}
}

func TestMySQLClusterGrants(t *testing.T) {
	ok := []GrantBackup{
		{Cluster: &GrantCluster{Op: ClusterFollow, PrimaryHost: "10.0.0.2", PrimaryPort: 3306}},
		{Cluster: &GrantCluster{Op: ClusterAccount, Account: "argus_repl_db2"}},
		{Cluster: &GrantCluster{Op: ClusterGrant, Account: "argus_repl_db2", Verifier: MyNativeVerifier("x")}},
		{Cluster: &GrantCluster{Op: ClusterRejoin, Account: "argus_repl_db1", PrimaryHost: "db2", PrimaryPort: 3306, PrimaryExecuted: "0-2-17"}},
	}
	for _, g := range ok {
		if err := g.Cluster.validate(EngineMySQL, time.Now()); err != nil {
			t.Fatalf("%+v: %v", g.Cluster, err)
		}
	}
	bad := []*GrantCluster{
		{Op: ClusterGrant, Account: "argus_repl_db2", Verifier: "plain"},
		{Op: ClusterRejoin, Account: "argus_repl_db1", PrimaryHost: "db2", PrimaryPort: 3306, PrimaryExecuted: "0-2-17'; DROP"},
	}
	for _, g := range bad {
		if err := g.validate(EngineMySQL, time.Now()); err == nil {
			t.Fatalf("%+v was taken", g)
		}
	}
	// Postgres still names a slot, and has no account steps.
	if (&GrantCluster{Op: ClusterFollow, PrimaryHost: "10.0.0.2", PrimaryPort: 5432}).Validate(time.Now()) == nil ||
		(&GrantCluster{Op: ClusterAccount, Account: "argus_repl_db2"}).Validate(time.Now()) == nil {
		t.Fatal("Postgres took a MySQL step")
	}
}
