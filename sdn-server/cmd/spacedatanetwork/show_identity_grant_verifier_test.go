package main

import (
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
)

// The public BIP-39 test vector; it guards no real key.
const grantVerifierTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func grantVerifierTestIdentity(t *testing.T) *wasm.DerivedIdentity {
	t.Helper()
	var wasmPath string
	for _, p := range []string{
		os.Getenv("HD_WALLET_WASM_PATH"),
		"../../../sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
	} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			wasmPath = p
			break
		}
	}
	if wasmPath == "" {
		t.Skip("HD wallet WASI artifact not found - set HD_WALLET_WASM_PATH")
	}
	ctx := context.Background()
	hw, err := wasm.NewHDWalletModule(ctx, wasmPath)
	if err != nil {
		t.Fatalf("NewHDWalletModule: %v", err)
	}
	t.Cleanup(func() { hw.Close(ctx) })
	seed, err := hw.MnemonicToSeed(ctx, grantVerifierTestMnemonic, "")
	if err != nil {
		t.Fatalf("MnemonicToSeed: %v", err)
	}
	identity, err := hw.DeriveIdentity(ctx, seed, 0)
	if err != nil {
		t.Fatalf("DeriveIdentity: %v", err)
	}
	return identity
}

// TestGrantVerifierHexIsThePublicGrantKey: `show-identity --grant-verifier`
// prints the 3,904-hex ML-DSA-65 public key of the grant signing child — the
// key the identity itself reports as its grant verifier — and never the seed.
func TestGrantVerifierHexIsThePublicGrantKey(t *testing.T) {
	identity := grantVerifierTestIdentity(t)

	got, err := grantVerifierHex(identity)
	if err != nil {
		t.Fatalf("grantVerifierHex: %v", err)
	}
	if want := 2 * pqcrypto.MLDSA65PublicKeySize; len(got) != want || want != 3904 {
		t.Fatalf("grant verifier is %d hex characters, want 3904", len(got))
	}
	want, err := identity.GrantVerifierPublicKey()
	if err != nil {
		t.Fatalf("GrantVerifierPublicKey: %v", err)
	}
	if got != hex.EncodeToString(want) {
		t.Fatal("grantVerifierHex differs from the identity's grant verifier public key")
	}
	// Deterministic across calls (the seed is zeroed after each one).
	again, err := grantVerifierHex(identity)
	if err != nil || again != got {
		t.Fatalf("second call differs (err=%v)", err)
	}

	seed, err := identity.RawGrantSigningKey()
	if err != nil {
		t.Fatalf("RawGrantSigningKey: %v", err)
	}
	if strings.Contains(got, hex.EncodeToString(seed)) {
		t.Fatal("grant verifier output contains the private grant signing seed")
	}
	if update, err := identity.RawSigningKey(); err == nil && strings.Contains(got, hex.EncodeToString(update)) {
		t.Fatal("grant verifier output contains the update root signing key")
	}
}

// TestShowIdentityGrantVerifierRefusesShowMnemonic: the public-only flag never
// rides along with the mnemonic.
func TestShowIdentityGrantVerifierRefusesShowMnemonic(t *testing.T) {
	prevV, prevM := showGrantVerifier, showMnemonic
	t.Cleanup(func() { showGrantVerifier, showMnemonic = prevV, prevM })
	showGrantVerifier, showMnemonic = true, true
	err := runShowIdentity(showIdentityCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--show-mnemonic") {
		t.Fatalf("runShowIdentity(--grant-verifier --show-mnemonic) error = %v, want refusal", err)
	}
}
