package tunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// testCert is a PEM certificate, as an admin would paste a CA's.
func testCert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestValidCACert(t *testing.T) {
	good := testCert(t)
	if err := ValidCACert(good + good); err != nil {
		t.Errorf("two certificates: %v", err)
	}
	for _, bad := range []string{"", "hello", good + "trailing text", strings.Repeat("x", DBProxyMaxCACert+1)} {
		if ValidCACert(bad) == nil {
			t.Errorf("accepted %.30q", bad)
		}
	}
}

func TestDBProxyOpValidate(t *testing.T) {
	route := func(edit func(*DBProxyRoute)) *DBProxyRoute {
		r := &DBProxyRoute{Name: "shop", Host: "db1.internal", Database: "shop", Role: "shop_app"}
		if edit != nil {
			edit(r)
		}
		return r
	}
	for _, tc := range []struct {
		name string
		op   DBProxyOp
		want string // "" is valid
	}{
		{"create defaults", DBProxyOp{Op: DBProxyCreate}, ""},
		{"create low port", DBProxyOp{Op: DBProxyCreate, Port: 80}, "between 1024"},
		{"create too many replication", DBProxyOp{Op: DBProxyCreate, Replication: 999}, "replication"},
		{"add", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(nil)}, ""},
		{"add with replicas", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) {
			r.Replicas = []string{"db2.internal:5432", "10.0.0.3:5433", "[fd00::3]:5432"}
		})}, ""},
		{"name with a quote", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Name = `a"b` })}, "letter"},
		{"name as a path", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Name = "../x" })}, "letter"},
		{"host as a socket", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Host = "/run/postgresql" })}, "not a host"},
		{"host with a list", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Host = "a,b" })}, "not a host"},
		{"host with options", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Host = "db sslmode=disable" })}, "not a host"},
		{"replica without a port", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Replicas = []string{"db2"} })}, "host:port"},
		{"replica twice", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Replicas = []string{"db2:5432", "db2:5432"} })}, "twice"},
		{"database with a space", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Database = "a b" })}, "database name"},
		{"role with a quote", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.Role = "a'b" })}, "role"},
		{"prefer", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.SSLMode = "prefer" })}, "TLS mode"},
		{"a key as the CA", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) {
			r.CACert = "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"
		})}, "never a key"},
		{"CA without TLS", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) {
			r.SSLMode, r.CACert = SSLDisable, testCert(t)
		})}, "without TLS"},
		{"read name same as name", DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: route(func(r *DBProxyRoute) { r.ReadName = "shop" })}, "read name"},
		{"edit nothing", DBProxyOp{Op: DBProxyRouteEdit, Port: 6432, Route: &DBProxyRoute{Name: "shop"}}, "nothing to change"},
		{"edit password", DBProxyOp{Op: DBProxyRouteEdit, Port: 6432, NewPassword: true, Route: &DBProxyRoute{Name: "shop"}}, ""},
		{"edit role", DBProxyOp{Op: DBProxyRouteEdit, Port: 6432, Route: &DBProxyRoute{Name: "shop", Role: "x", MaxConns: 3}}, "cannot change"},
		{"edit pinning over size", DBProxyOp{Op: DBProxyRouteEdit, Port: 6432, Route: &DBProxyRoute{Name: "shop", MaxConns: 4, Pinning: &PGPinning{MaxPinned: 4}}}, "fewer"},
		{"unknown", DBProxyOp{Op: "drop"}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.op.Validate()
			if tc.want == "" && err != nil {
				t.Fatalf("Validate() = %v, want ok", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Validate() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDBProxyAddFillsDefaults(t *testing.T) {
	op := DBProxyOp{Op: DBProxyRouteAdd, Port: 6432, Route: &DBProxyRoute{Name: "shop", Host: "db1", Database: "shop", Role: "app",
		Replicas: []string{"db2:5432"}, ReplicasSet: true}}
	if err := op.Validate(); err != nil {
		t.Fatal(err)
	}
	r := op.Route
	if r.Port != 5432 || r.SSLMode != SSLRequire || r.MaxConns != PoolMaxConnsDefault || r.ReadName != "shop_ro" || r.ReadMaxConns != r.MaxConns || r.ReplicasSet {
		t.Errorf("defaults: %+v", r)
	}
	text := op.Text()
	for _, want := range []string{"shop", "db1:5432", "TLS require", "replicas db2:5432", "shop_ro"} {
		if !strings.Contains(text, want) {
			t.Errorf("Text() = %q, lacks %q", text, want)
		}
	}
	edit := DBProxyOp{Op: DBProxyRouteEdit, Port: 6432, NewPassword: true, Route: &DBProxyRoute{Name: "shop", MaxConns: 9}}
	if got := edit.Text(); !strings.Contains(got, "up to 9 server connections, the role's new password") {
		t.Errorf("edit Text() = %q", got)
	}
}
