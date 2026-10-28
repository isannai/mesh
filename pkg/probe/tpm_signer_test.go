package probe

import (
	"strings"
	"testing"
	"time"

	"github.com/isannai/mesh/pkg/faucet"
	"github.com/isannai/mesh/pkg/setup"
)

// The setting reaches the signer: conf tpm_signer -> LoadConfig -> ApplyTPMSigner.
func TestTPMSignerSettingIsRead(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"absent", `{"db":"x.db"}`, ""},
		{"kept", `{"db":"x.db","tpm_signer":"kept"}`, "kept"},
		{"per-call", `{"db":"x.db","tpm_signer":"per-call"}`, "per-call"},
	} {
		cfg, err := LoadConfig(writeConfig(t, c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if cfg.TPMSigner != c.want {
			t.Errorf("%s: tpm_signer = %q, want %q", c.name, cfg.TPMSigner, c.want)
		}
	}
}

func TestApplyTPMSigner(t *testing.T) {
	t.Cleanup(func() { setup.SetTPMSignerMode(setup.TPMSignerPerCall) })

	ApplyTPMSigner("")
	if got := setup.TPMSignerMode(); got != setup.TPMSignerPerCall {
		t.Errorf("unset: mode = %q, want per-call", got)
	}
	ApplyTPMSigner("kept")
	if got := setup.TPMSignerMode(); got != setup.TPMSignerKept {
		t.Errorf("kept: mode = %q", got)
	}

	// 🔴 A typo must not stop the prober, and must not flip what was set.
	ApplyTPMSigner("keep")
	if got := setup.TPMSignerMode(); got != setup.TPMSignerKept {
		t.Errorf("after an unknown value: mode = %q, want it left at kept", got)
	}
}

// The ticket path of issueTicket, on the real chip and in both ways: the plain
// signature, then the second one over the model fields, each checked the way the
// rendezvous checks them (faucet.VerifyTicket with setup.VerifyTPMChallenge). The
// HTTP delivery to isannd is left out. Skips where there is no TPM. The times are
// logged: they are what `kept` changes.
func TestTicketsSignedOnTheRealChipInBothModes(t *testing.T) {
	if _, err := setup.TPMChallengePublicKey(); err != nil {
		t.Skipf("no usable TPM here: %v", err)
	}
	const tickets = 2

	prober, _ := faucet.ParseAddr("0x1111111111111111111111111111111111111111")
	owner, _ := faucet.ParseAddr("0x2222222222222222222222222222222222222222")
	faucetAddr, _ := faucet.ParseAddr("0x3333333333333333333333333333333333333333")
	model := "0x" + strings.Repeat("ab", 32)

	for _, mode := range []string{setup.TPMSignerPerCall, setup.TPMSignerKept} {
		t.Run(mode, func(t *testing.T) {
			ApplyTPMSigner(mode)
			t.Cleanup(func() { setup.SetTPMSignerMode(setup.TPMSignerPerCall) })

			pub, err := setup.TPMChallengePublicKey()
			if err != nil {
				t.Fatalf("public key: %v", err)
			}

			begun := time.Now()
			for i := 0; i < tickets; i++ {
				node, _ := faucet.ParseAddr("0x" + strings.Repeat(string(rune('4'+i)), 40))
				tk := faucet.Ticket{
					ChainID: 1339, FaucetAddr: faucetAddr, Prober: prober,
					Node: node, Owner: owner, Root: faucet.Hash{byte(i + 1)},
				}
				if err := faucet.SignTicket(&tk, setup.SignWithTPMKey); err != nil {
					t.Fatalf("ticket %d: %v", i, err)
				}
				tk.Kind, tk.Params, tk.Model, tk.BudgetID = faucet.KindText, "8.000", model, "1"
				if err := faucet.SignTicketExt(&tk, setup.SignWithTPMKey); err != nil {
					t.Fatalf("ticket %d ext: %v", i, err)
				}
				if err := faucet.VerifyTicket(tk, pub, setup.VerifyTPMChallenge); err != nil {
					t.Fatalf("ticket %d: the RV would reject Sig: %v", i, err)
				}
				if err := faucet.VerifyTicketExt(tk, pub, setup.VerifyTPMChallenge); err != nil {
					t.Fatalf("ticket %d: the RV would reject SigExt: %v", i, err)
				}
			}
			t.Logf("%s: %d tickets (two signatures each) took %v",
				mode, tickets, time.Since(begun).Round(time.Millisecond))
		})
	}
}
