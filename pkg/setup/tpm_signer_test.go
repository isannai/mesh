package setup

// The signer is tested against a FAKE CHIP behind openKeySession. The real chip
// takes 3 s to make its key, and the TPM simulator needs a C compiler, so what is
// pinned here is the bookkeeping: how often a session is opened, what a failed
// signature does, and what a changed key does. The last test uses the real chip
// and skips where there is none.

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeChip stands in for the TPM: it counts sessions and can be told to fail.
type fakeChip struct {
	mu            sync.Mutex
	key           *rsa.PrivateKey
	pub           []byte
	opens, closes int
	// openErr fails the next opens while it is set (no TPM).
	openErr error
	// failSigns is how many of the next signatures fail, as a stale handle would.
	failSigns int
	// active and overlapped catch two signatures running at the same time.
	active     int32
	overlapped int32
}

func newFakeChip(t *testing.T) *fakeChip {
	t.Helper()
	c := &fakeChip{}
	c.rotateKey(t)
	return c
}

// rotateKey is a TPM clear: sessions opened afterwards carry a different key.
func (c *fakeChip) rotateKey(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	c.mu.Lock()
	c.key, c.pub = key, pub
	c.mu.Unlock()
}

func (c *fakeChip) counts() (opens, closes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opens, c.closes
}

func (c *fakeChip) open() (tpmKeySession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.openErr != nil {
		return nil, c.openErr
	}
	c.opens++
	return &fakeSession{chip: c, key: c.key, pub: c.pub}, nil
}

type fakeSession struct {
	chip   *fakeChip
	key    *rsa.PrivateKey
	pub    []byte
	closed bool
}

func (s *fakeSession) PublicKeyDER() ([]byte, error) { return s.pub, nil }

func (s *fakeSession) Sign(digest []byte) ([]byte, error) {
	if atomic.AddInt32(&s.chip.active, 1) > 1 {
		atomic.StoreInt32(&s.chip.overlapped, 1)
	}
	defer atomic.AddInt32(&s.chip.active, -1)

	s.chip.mu.Lock()
	fail := s.chip.failSigns > 0
	if fail {
		s.chip.failSigns--
	}
	s.chip.mu.Unlock()
	if s.closed || fail {
		return nil, errors.New("tpm: sign: the handle is not correct for the use")
	}
	return rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest)
}

func (s *fakeSession) Close() error {
	s.closed = true
	s.chip.mu.Lock()
	s.chip.closes++
	s.chip.mu.Unlock()
	return nil
}

// useFakeChip puts the fake behind the signer and restores everything afterwards.
func useFakeChip(t *testing.T, mode string) *fakeChip {
	t.Helper()
	chip := newFakeChip(t)
	was := openKeySession
	openKeySession = chip.open
	if err := SetTPMSignerMode(mode); err != nil {
		t.Fatalf("mode %q: %v", mode, err)
	}
	t.Cleanup(func() {
		SetTPMSignerMode(TPMSignerPerCall)
		openKeySession = was
	})
	return chip
}

// mustVerify checks a signature the way the rendezvous does.
func mustVerify(t *testing.T, pub, msg, sig []byte) {
	t.Helper()
	if err := VerifyTPMChallenge(pub, msg, sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
}

func TestPerCallOpensAndClosesEverySignature(t *testing.T) {
	chip := useFakeChip(t, TPMSignerPerCall)
	for i := 0; i < 3; i++ {
		msg := []byte{byte(i), 1, 2, 3}
		sig, err := SignWithTPMKey(msg)
		if err != nil {
			t.Fatalf("sign %d: %v", i, err)
		}
		mustVerify(t, chip.pub, msg, sig)
	}
	if opens, closes := chip.counts(); opens != 3 || closes != 3 {
		t.Errorf("opens=%d closes=%d, want 3 and 3", opens, closes)
	}
	if _, err := TPMChallengePublicKey(); err != nil {
		t.Fatalf("public key: %v", err)
	}
	if opens, closes := chip.counts(); opens != 4 || closes != 4 {
		t.Errorf("after the public key opens=%d closes=%d, want 4 and 4", opens, closes)
	}
}

func TestKeptOpensOnceAndKeepsIt(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	for i := 0; i < 5; i++ {
		msg := []byte{byte(i), 9, 9}
		sig, err := SignWithTPMKey(msg)
		if err != nil {
			t.Fatalf("sign %d: %v", i, err)
		}
		mustVerify(t, chip.pub, msg, sig)
	}
	// The public key comes from the same session.
	pub, err := TPMChallengePublicKey()
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	if string(pub) != string(chip.pub) {
		t.Error("public key is not the chip's")
	}
	if opens, closes := chip.counts(); opens != 1 || closes != 0 {
		t.Errorf("opens=%d closes=%d, want 1 and 0", opens, closes)
	}
}

func TestKeptPublicKeyFirstThenSigns(t *testing.T) {
	// isannd asks for the public key at start and signs much later: one session.
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := TPMChallengePublicKey(); err != nil {
		t.Fatalf("public key: %v", err)
	}
	if _, err := SignWithTPMKey([]byte("nonce nonce nonce nonce nonce 32")); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if opens, _ := chip.counts(); opens != 1 {
		t.Errorf("opens=%d, want 1", opens)
	}
}

func TestKeptReopensOnceWhenASignatureFails(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := SignWithTPMKey([]byte("first")); err != nil {
		t.Fatalf("first sign: %v", err)
	}

	chip.mu.Lock()
	chip.failSigns = 1 // the handle went stale: the next signature fails once
	chip.mu.Unlock()

	msg := []byte("after the session broke")
	sig, err := SignWithTPMKey(msg)
	if err != nil {
		t.Fatalf("sign after a broken session: %v", err)
	}
	mustVerify(t, chip.pub, msg, sig)
	if opens, closes := chip.counts(); opens != 2 || closes != 1 {
		t.Errorf("opens=%d closes=%d, want 2 and 1 (old session dropped, one new)", opens, closes)
	}
}

func TestKeptGivesUpAfterOneRetryAndOpensAgainNextTime(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := SignWithTPMKey([]byte("first")); err != nil {
		t.Fatalf("first sign: %v", err)
	}

	chip.mu.Lock()
	chip.failSigns = 2 // the retry fails too
	chip.mu.Unlock()
	if _, err := SignWithTPMKey([]byte("doomed")); err == nil {
		t.Fatal("signed although both attempts failed")
	}
	// 1 first + 1 retry. Nothing is left open after the failure.
	if opens, closes := chip.counts(); opens != 2 || closes != 2 {
		t.Errorf("opens=%d closes=%d, want 2 and 2", opens, closes)
	}

	msg := []byte("the chip is back")
	sig, err := SignWithTPMKey(msg)
	if err != nil {
		t.Fatalf("sign after giving up: %v", err)
	}
	mustVerify(t, chip.pub, msg, sig)
	if opens, _ := chip.counts(); opens != 3 {
		t.Errorf("opens=%d, want 3 (a new session for the next call)", opens)
	}
}

// 🔴 The point of the check: a TPM cleared while the process runs must not keep
// handing out signatures from a key the rendezvous has never seen.
func TestKeptRefusesWhenTheKeyChanged(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := SignWithTPMKey([]byte("first")); err != nil {
		t.Fatalf("first sign: %v", err)
	}

	chip.rotateKey(t) // TPM cleared
	chip.mu.Lock()
	chip.failSigns = 1 // and the old handle is gone
	chip.mu.Unlock()

	sig, err := SignWithTPMKey([]byte("after the clear"))
	if !errors.Is(err, ErrTPMKeyChanged) {
		t.Fatalf("err = %v, want ErrTPMKeyChanged", err)
	}
	if sig != nil {
		t.Error("a signature came out although the key changed")
	}
	// It stays refused: the next call sees the same different key.
	if _, err := SignWithTPMKey([]byte("again")); !errors.Is(err, ErrTPMKeyChanged) {
		t.Errorf("second call err = %v, want ErrTPMKeyChanged", err)
	}
	if _, err := TPMChallengePublicKey(); !errors.Is(err, ErrTPMKeyChanged) {
		t.Errorf("public key err = %v, want ErrTPMKeyChanged", err)
	}
}

func TestKeptCloseThenUseOpensAgainWithTheSameKey(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := SignWithTPMKey([]byte("first")); err != nil {
		t.Fatalf("first sign: %v", err)
	}
	if err := currentTPMSigner().Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if opens, closes := chip.counts(); opens != 1 || closes != 1 {
		t.Errorf("after close opens=%d closes=%d, want 1 and 1", opens, closes)
	}
	msg := []byte("second")
	sig, err := SignWithTPMKey(msg)
	if err != nil {
		t.Fatalf("sign after close: %v", err)
	}
	mustVerify(t, chip.pub, msg, sig)
	if opens, _ := chip.counts(); opens != 2 {
		t.Errorf("opens=%d, want 2", opens)
	}
}

// Many callers at once: one session, and the chip never sees two signatures
// overlap. Meaningful under -race, which needs a C compiler this PC lacks, so the
// overlap itself is counted too.
func TestKeptSerialisesConcurrentSignatures(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)

	const callers = 16
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			msg := []byte{byte(i), 7, 7, 7}
			sig, err := SignWithTPMKey(msg)
			if err != nil {
				errs <- err
				return
			}
			if verr := VerifyTPMChallenge(chip.pub, msg, sig); verr != nil {
				errs <- verr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent sign: %v", err)
	}
	if opens, _ := chip.counts(); opens != 1 {
		t.Errorf("opens=%d, want 1", opens)
	}
	if atomic.LoadInt32(&chip.overlapped) != 0 {
		t.Error("two signatures ran on the chip at the same time")
	}
}

func TestSignerModeNames(t *testing.T) {
	t.Cleanup(func() { SetTPMSignerMode(TPMSignerPerCall) })

	// Nothing set: per-call, as it always worked.
	if err := SetTPMSignerMode(""); err != nil {
		t.Fatalf("empty mode: %v", err)
	}
	if _, ok := currentTPMSigner().(perCallSigner); !ok {
		t.Errorf("default signer is %T, want per-call", currentTPMSigner())
	}
	if got := TPMSignerMode(); got != TPMSignerPerCall {
		t.Errorf("TPMSignerMode() = %q, want %q", got, TPMSignerPerCall)
	}

	if err := SetTPMSignerMode(TPMSignerKept); err != nil {
		t.Fatalf("kept: %v", err)
	}
	if _, ok := currentTPMSigner().(*keptSigner); !ok {
		t.Errorf("kept signer is %T", currentTPMSigner())
	}
	if got := TPMSignerMode(); got != TPMSignerKept {
		t.Errorf("TPMSignerMode() = %q, want %q", got, TPMSignerKept)
	}

	// A name nobody knows is an error and changes nothing.
	if err := SetTPMSignerMode("keep"); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if _, ok := currentTPMSigner().(*keptSigner); !ok {
		t.Error("a rejected mode replaced the signer")
	}
	if got := TPMSignerMode(); got != TPMSignerKept {
		t.Errorf("TPMSignerMode() = %q after a rejected mode, want %q", got, TPMSignerKept)
	}
}

func TestSignerSwitchClosesTheKeptSession(t *testing.T) {
	chip := useFakeChip(t, TPMSignerKept)
	if _, err := SignWithTPMKey([]byte("hold")); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := SetTPMSignerMode(TPMSignerPerCall); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if opens, closes := chip.counts(); opens != 1 || closes != 1 {
		t.Errorf("opens=%d closes=%d, want the kept session closed on switch", opens, closes)
	}
}

func TestNoTPMIsAnErrorInBothModes(t *testing.T) {
	for _, mode := range []string{TPMSignerPerCall, TPMSignerKept} {
		t.Run(mode, func(t *testing.T) {
			chip := useFakeChip(t, mode)
			chip.mu.Lock()
			chip.openErr = errors.New("tpm: open: no TPM device")
			chip.mu.Unlock()

			if _, err := SignWithTPMKey([]byte("x")); err == nil {
				t.Error("signed without a TPM")
			}
			if _, err := TPMChallengePublicKey(); err == nil {
				t.Error("returned a public key without a TPM")
			}
		})
	}
}

func TestEmptyMessageIsRefusedInBothModes(t *testing.T) {
	for _, mode := range []string{TPMSignerPerCall, TPMSignerKept} {
		t.Run(mode, func(t *testing.T) {
			chip := useFakeChip(t, mode)
			if _, err := SignWithTPMKey(nil); err == nil {
				t.Error("signed an empty message")
			}
			if opens, _ := chip.counts(); opens != 0 {
				t.Errorf("opened the chip %d times for an empty message", opens)
			}
		})
	}
}

// The real chip, when there is one: both ways must give the same public key and
// signatures the rendezvous accepts. Skips where there is no TPM.
func TestTPMBothModesOnTheRealChip(t *testing.T) {
	perCallPub, err := TPMChallengePublicKey()
	if err != nil {
		t.Skipf("no usable TPM here: %v", err)
	}
	t.Cleanup(func() { SetTPMSignerMode(TPMSignerPerCall) })

	if err := SetTPMSignerMode(TPMSignerKept); err != nil {
		t.Fatalf("kept: %v", err)
	}
	keptPub, err := TPMChallengePublicKey()
	if err != nil {
		t.Fatalf("kept public key: %v", err)
	}
	if string(keptPub) != string(perCallPub) {
		t.Fatal("kept and per-call disagree on the public key")
	}

	for i := 0; i < 3; i++ {
		nonce := make([]byte, 32)
		if _, err := rand.Read(nonce); err != nil {
			t.Fatalf("nonce: %v", err)
		}
		sig, err := SignWithTPMKey(nonce)
		if err != nil {
			t.Fatalf("kept sign %d: %v", i, err)
		}
		if err := VerifyTPMChallenge(perCallPub, nonce, sig); err != nil {
			t.Fatalf("kept signature %d rejected: %v", i, err)
		}
	}

	// A byte-for-byte check that the digest is SHA-256 of the message, as
	// VerifyTPMChallenge expects, independent of the signer.
	nonce := []byte("a nonce the verifier picked")
	sig, err := SignWithTPMKey(nonce)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	pub, err := x509.ParsePKIXPublicKey(keptPub)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	digest := sha256.Sum256(nonce)
	if err := rsa.VerifyPKCS1v15(pub.(*rsa.PublicKey), crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("not a PKCS#1 v1.5 signature over SHA-256 of the message: %v", err)
	}
}
