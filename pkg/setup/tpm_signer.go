package setup

// tpm_signer.go — how the challenge key is used: open the chip every time, or
// open it once and keep it.
//
// Creating the key is what costs. Measured on an operator PC (2026-10-28): the
// key takes about 3.0 s to create and a signature with it takes about 0.26 s, so
// a signature that creates the key first costs about 3.3 s. The key is derived
// from the owner seed, so every creation gives the same public key (tpm_challenge.go).
// Doing it once per process is therefore safe, and a prober that signs a ticket per
// passing node pays 0.26 s instead of 3.3 s.
//
// Two ways, picked once at start with SetTPMSignerMode:
//
//	per-call   open, create the key, sign, close — every time. The way it always
//	           worked, and the default.
//	kept       one session and one key handle for the life of the process.
//
// 🔴 THE CALLERS DO NOT CHANGE. SignWithTPMKey and TPMChallengePublicKey keep
// their signatures and go through whichever way is picked.
//
// 🔴 A KEPT HANDLE CAN GO STALE. Sleep, hibernation or a TPM reset drops the key
// the handle pointed to. A failed signature therefore throws the session away,
// opens a new one and tries once more. If the key the new session makes is NOT the
// one the process started with, the TPM was cleared under us and nothing is signed:
// the ticket would carry a signature the rendezvous has no key for.

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/google/go-tpm-tools/client"
	"github.com/google/go-tpm/legacy/tpm2"
)

// The two ways of signing, as SetTPMSignerMode takes them.
const (
	TPMSignerPerCall = "per-call"
	TPMSignerKept    = "kept"
)

// tpmSignRetries is how many times a failed signature is tried again on a new
// session. One: a second failure means the chip is not usable right now, and
// holding the caller longer would not change that.
const tpmSignRetries = 1

// ErrTPMKeyChanged is returned instead of a signature when the challenge key a
// new session creates differs from the one this process started with.
var ErrTPMKeyChanged = errors.New("tpm: challenge key changed since this process started (TPM cleared?), refusing to sign")

// TPMSigner signs with the challenge key. SignWithTPMKey and TPMChallengePublicKey
// call the one picked by SetTPMSignerMode.
type TPMSigner interface {
	// Sign returns the signature over SHA-256 of msg.
	Sign(msg []byte) ([]byte, error)
	// PublicKey returns the key's public half, PKIX DER.
	PublicKey() ([]byte, error)
	// Close lets go of the chip. A signer that is used again afterwards opens it again.
	Close() error
}

// tpmKeySession is one open connection to the chip with the challenge key loaded.
//
// The seam the tests replace. A fake at the level of the chip connection would
// have to speak the TPM wire protocol, and the TPM simulator needs a C compiler.
type tpmKeySession interface {
	PublicKeyDER() ([]byte, error)
	Sign(digest []byte) ([]byte, error)
	Close() error
}

// openKeySession opens a session. A variable so tests can put a fake chip behind it.
var openKeySession = openTPMKeySession

// chipKeySession is the session on the real chip.
type chipKeySession struct {
	rwc io.ReadWriteCloser
	key *client.Key
}

func openTPMKeySession() (tpmKeySession, error) {
	rwc, err := openTPM()
	if err != nil {
		return nil, fmt.Errorf("tpm: open: %w", err)
	}
	key, err := client.NewKey(rwc, tpm2.HandleOwner, tpmChallengeTemplate())
	if err != nil {
		rwc.Close()
		return nil, fmt.Errorf("tpm: challenge key: %w", err)
	}
	return &chipKeySession{rwc: rwc, key: key}, nil
}

func (s *chipKeySession) PublicKeyDER() ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(s.key.PublicKey())
	if err != nil {
		return nil, fmt.Errorf("tpm: marshal public key: %w", err)
	}
	return der, nil
}

func (s *chipKeySession) Sign(digest []byte) ([]byte, error) {
	sig, err := tpm2.Sign(s.rwc, s.key.Handle(), "", digest, nil,
		&tpm2.SigScheme{Alg: tpm2.AlgRSASSA, Hash: tpm2.AlgSHA256})
	if err != nil {
		return nil, fmt.Errorf("tpm: sign: %w", err)
	}
	if sig.RSA == nil {
		return nil, fmt.Errorf("tpm: signature carries no RSA part")
	}
	return sig.RSA.Signature, nil
}

func (s *chipKeySession) Close() error {
	s.key.Close()
	return s.rwc.Close()
}

// perCallSigner opens the chip for every call. Nothing is held between calls.
type perCallSigner struct{}

func (perCallSigner) Sign(msg []byte) ([]byte, error) {
	s, err := openKeySession()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	digest := sha256.Sum256(msg)
	return s.Sign(digest[:])
}

func (perCallSigner) PublicKey() ([]byte, error) {
	s, err := openKeySession()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.PublicKeyDER()
}

func (perCallSigner) Close() error { return nil }

// keptSigner holds one session and the public key the process started with.
//
// One signature at a time: the chip answers one command at a time anyway, and the
// lock is what keeps a session from being thrown away under a signature in flight.
type keptSigner struct {
	mu       sync.Mutex
	sess     tpmKeySession
	firstPub []byte
}

// ensure opens the session if there is none, and checks its key against the first.
// Called with k.mu held.
func (k *keptSigner) ensure() error {
	if k.sess != nil {
		return nil
	}
	s, err := openKeySession()
	if err != nil {
		return err
	}
	pub, err := s.PublicKeyDER()
	if err != nil {
		s.Close()
		return err
	}
	if k.firstPub == nil {
		k.firstPub = pub
	} else if !bytes.Equal(k.firstPub, pub) {
		s.Close()
		return ErrTPMKeyChanged
	}
	k.sess = s
	return nil
}

// drop throws the session away. Called with k.mu held.
func (k *keptSigner) drop() {
	if k.sess != nil {
		k.sess.Close()
		k.sess = nil
	}
}

func (k *keptSigner) Sign(msg []byte) ([]byte, error) {
	digest := sha256.Sum256(msg)

	k.mu.Lock()
	defer k.mu.Unlock()
	for attempt := 0; ; attempt++ {
		if err := k.ensure(); err != nil {
			return nil, err
		}
		sig, err := k.sess.Sign(digest[:])
		if err == nil {
			return sig, nil
		}
		// Whatever the reason, the session is not trusted again: a stale handle and
		// a broken connection look the same from here.
		k.drop()
		if attempt >= tpmSignRetries {
			return nil, err
		}
	}
}

func (k *keptSigner) PublicKey() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.ensure(); err != nil {
		return nil, err
	}
	return append([]byte(nil), k.firstPub...), nil
}

func (k *keptSigner) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.drop()
	return nil
}

var tpmActiveSigner = struct {
	mu     sync.RWMutex
	signer TPMSigner
}{signer: perCallSigner{}}

// SetTPMSignerMode picks how the challenge key signs: TPMSignerPerCall or
// TPMSignerKept. An empty mode means the default, per-call. Meant to be called once
// at start; a later call closes the signer it replaces.
//
// An unknown name is an error and leaves the current signer in place.
func SetTPMSignerMode(mode string) error {
	var next TPMSigner
	switch mode {
	case "", TPMSignerPerCall:
		next = perCallSigner{}
	case TPMSignerKept:
		next = &keptSigner{}
	default:
		return fmt.Errorf("tpm: unknown signer mode %q (want %q or %q)", mode, TPMSignerPerCall, TPMSignerKept)
	}

	tpmActiveSigner.mu.Lock()
	prev := tpmActiveSigner.signer
	tpmActiveSigner.signer = next
	tpmActiveSigner.mu.Unlock()

	return prev.Close()
}

// TPMSignerMode reports which way the challenge key is signing now: TPMSignerPerCall
// or TPMSignerKept. For the start-up log line and for tests of the callers.
func TPMSignerMode() string {
	if _, ok := currentTPMSigner().(*keptSigner); ok {
		return TPMSignerKept
	}
	return TPMSignerPerCall
}

func currentTPMSigner() TPMSigner {
	tpmActiveSigner.mu.RLock()
	defer tpmActiveSigner.mu.RUnlock()
	return tpmActiveSigner.signer
}
