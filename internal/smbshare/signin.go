package smbshare

import (
	"bytes"
	"context"
	"encoding/asn1"
	"errors"

	"github.com/cloudsoda/go-smb2"
)

/*
Signing in for someone else.

A database server writes its backup to a share itself, without ever being
told the account's password. It opens the connection, and what the share asks
of whoever signs in is passed to the control plane, which answers it: the
NTLM exchange (MS-NLMP), of which the share's challenge goes one way and the
account's response the other. What the server ends up with is the key of that
one session. It signs that session's messages and is worth nothing on another
connection, or after the session ends.

While the session lasts it can do on the share what the account can. That is
why a destination says whether servers may do this (control, BackupTarget
Direct), and why its account should reach the backups' folder and no more.
*/

// SignIn answers a share's questions for an account this program does not
// know the password of.
type SignIn interface {
	// Hello is the first message, which asks the share for its challenge.
	Hello() ([]byte, error)
	// Answer answers the challenge.
	Answer(challenge []byte) (Answer, error)
}

// Answer is what the account says to one challenge.
type Answer struct {
	// Token goes to the share; Key is the session's; MIC signs the list of
	// ways to sign in that was offered.
	Token, Key, MIC []byte
}

// mechs is the list of ways to sign in this package offers, NTLM alone, as
// SPNEGO signs it.
var ntlmOID = (&smb2.NTLMInitiator{}).OID()

func mechs() []byte {
	b, _ := asn1.Marshal([]asn1.ObjectIdentifier{ntlmOID})
	return b
}

// ntlmSignature starts every NTLM message; the number after it is its kind.
var ntlmSignature = []byte("NTLMSSP\x00")

// signer signs in with the password, here.
type signer struct{ i smb2.NTLMInitiator }

// Signer answers for the share's account. It answers one challenge: each
// session needs its own.
func (s *Share) Signer() SignIn {
	return &signer{smb2.NTLMInitiator{User: s.cfg.User, Password: s.cfg.Password, Domain: s.cfg.Domain}}
}

func (s *signer) Hello() ([]byte, error) { return s.i.InitSecContext() }

func (s *signer) Answer(challenge []byte) (ans Answer, err error) {
	// What a server passes on is read by a parser written for shares.
	defer func() {
		if recover() != nil {
			ans, err = Answer{}, errors.New("the share's challenge could not be read")
		}
	}()
	// The library reads the challenge's fields by the offsets in it.
	if len(challenge) < 48 || len(challenge) > 8<<10 || !bytes.HasPrefix(challenge, ntlmSignature) || challenge[8] != 2 {
		return Answer{}, errors.New("that is not a share's challenge")
	}
	tok, err := s.i.AcceptSecContext(challenge)
	if err != nil {
		return Answer{}, errors.New("the share's challenge could not be answered")
	}
	return Answer{Token: tok, Key: s.i.SessionKey(), MIC: s.i.Sum(mechs())}, nil
}

// NewSignedIn is a share that is signed in to through signIn, which is asked
// for a new SignIn for each connection.
func NewSignedIn(host string, port int, share string, signIn func(ctx context.Context) SignIn) (*Share, error) {
	s, err := New(Config{Host: host, Port: port, Share: share, User: "-"})
	if err != nil {
		return nil, err
	}
	s.signIn = signIn
	return s, nil
}

// relayed is a SignIn as the library takes one.
type relayed struct {
	s   SignIn
	ans Answer
	err error
}

func (r *relayed) OID() asn1.ObjectIdentifier { return ntlmOID }

func (r *relayed) InitSecContext() ([]byte, error) {
	b, err := r.s.Hello()
	r.err = err
	return b, err
}

func (r *relayed) AcceptSecContext(challenge []byte) ([]byte, error) {
	r.ans, r.err = r.s.Answer(challenge)
	return r.ans.Token, r.err
}

func (r *relayed) Sum(b []byte) []byte {
	if !bytes.Equal(b, mechs()) {
		return nil // nothing else is ever signed this way
	}
	return r.ans.MIC
}

func (r *relayed) SessionKey() []byte { return r.ans.Key }

// refused is a sign-in that whoever answers for the account would not make.
type refused struct{ err error }

func (r refused) Error() string { return r.err.Error() }
func (r refused) Unwrap() error { return r.err }
