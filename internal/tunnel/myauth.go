package tunnel

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

/*
Password verifiers for a MySQL or MariaDB account, so that an account can be
made on one server for a password that only another server knows, as a
Postgres replication role is made from a SCRAM verifier: the member that
replicates makes the password and keeps it, and sends up only this.

	mysql_native_password   *SHA1(SHA1(password)), upper-case hex: MariaDB's
	                        default, and MySQL's before 8.0
	caching_sha2_password   $A$005$<20-byte salt><sha256-crypt of it, 43
	                        characters>: MySQL 8's default, and the only one
	                        MySQL 8.4 enables
*/

// MyNativeVerifier is a mysql_native_password verifier.
func MyNativeVerifier(password string) string {
	a := sha1.Sum([]byte(password))
	b := sha1.Sum(a[:])
	return "*" + strings.ToUpper(hex.EncodeToString(b[:]))
}

// cryptChars is crypt(3)'s base 64 alphabet.
const cryptChars = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// MySHA2Verifier is a caching_sha2_password verifier of password with
// salt, which must be 20 characters of cryptChars.
func MySHA2Verifier(password, salt string) (string, error) {
	if len(salt) != 20 || strings.Trim(salt, cryptChars) != "" {
		return "", fmt.Errorf("a caching_sha2_password salt is 20 characters of %s", cryptChars)
	}
	return "$A$005$" + salt + sha256Crypt([]byte(password), []byte(salt), 5000), nil
}

// sha256Crypt is the SHA-256 crypt of Drepper's specification, without its
// 16-byte limit on the salt (MySQL uses 20), printed without its prefix.
func sha256Crypt(p, s []byte, rounds int) string {
	b := sha256.New()
	b.Write(p)
	b.Write(s)
	b.Write(p)
	db := b.Sum(nil)

	a := sha256.New()
	a.Write(p)
	a.Write(s)
	i := len(p)
	for ; i > 32; i -= 32 {
		a.Write(db)
	}
	a.Write(db[:i])
	for i = len(p); i > 0; i >>= 1 {
		if i&1 != 0 {
			a.Write(db)
		} else {
			a.Write(p)
		}
	}
	da := a.Sum(nil)

	dp := sha256.New()
	for range len(p) {
		dp.Write(p)
	}
	pp := repeatTo(dp.Sum(nil), len(p))
	ds := sha256.New()
	for range 16 + int(da[0]) {
		ds.Write(s)
	}
	ss := repeatTo(ds.Sum(nil), len(s))

	c := da
	for r := range rounds {
		h := sha256.New()
		if r&1 != 0 {
			h.Write(pp)
		} else {
			h.Write(c)
		}
		if r%3 != 0 {
			h.Write(ss)
		}
		if r%7 != 0 {
			h.Write(pp)
		}
		if r&1 != 0 {
			h.Write(c)
		} else {
			h.Write(pp)
		}
		c = h.Sum(nil)
	}

	var out strings.Builder
	put := func(b2, b1, b0 byte, n int) {
		w := uint(b2)<<16 | uint(b1)<<8 | uint(b0)
		for range n {
			out.WriteByte(cryptChars[w&0x3f])
			w >>= 6
		}
	}
	for _, g := range [][3]int{{0, 10, 20}, {21, 1, 11}, {12, 22, 2}, {3, 13, 23}, {24, 4, 14}, {15, 25, 5}, {6, 16, 26}, {27, 7, 17}, {18, 28, 8}, {9, 19, 29}} {
		put(c[g[0]], c[g[1]], c[g[2]], 4)
	}
	put(0, c[31], c[30], 3)
	return out.String()
}

func repeatTo(d []byte, n int) []byte {
	out := make([]byte, 0, n)
	for len(out) < n {
		out = append(out, d[:min(len(d), n-len(out))]...)
	}
	return out
}

var (
	myNativeVerifier = regexp.MustCompile(`^\*[0-9A-F]{40}$`)
	mySHA2Verifier   = regexp.MustCompile(`^\$A\$005\$[./0-9A-Za-z]{63}$`)
	myClusterAccount = regexp.MustCompile(`^argus_repl_[a-z0-9_]{1,21}$`)
)

// ValidMyVerifier says whether v is a verifier MyNativeVerifier or
// MySHA2Verifier makes: nothing else is written into CREATE USER.
func ValidMyVerifier(v string) bool {
	return myNativeVerifier.MatchString(v) || mySHA2Verifier.MatchString(v)
}

// ValidMyClusterAccount says whether a is an account a cluster makes.
func ValidMyClusterAccount(a string) bool { return myClusterAccount.MatchString(a) }
