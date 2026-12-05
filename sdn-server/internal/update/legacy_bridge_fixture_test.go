package update

// The JS release tooling (deployment/release/sign-update-manifest.mjs) signs
// the legacy Ed25519 bridge too; what it signs must verify here byte for byte.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

func TestJSLegacyBridgeFixtureVerifies(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deployment", "release", "fixtures-legacy-bridge.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		LegacyRoots TrustedRoots       `json:"legacy_roots"`
		Hop1        json.RawMessage    `json:"hop1_manifest"`
		Hop2        json.RawMessage    `json:"hop2_manifest"`
		FeedBaseURL string             `json:"signal_feed_base_url"`
		SignalEntry ProviderFeedUpdate `json:"signal_entry"`
		Signal      json.RawMessage    `json:"signal"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if !fixture.LegacyRoots.LegacyEd25519Only() {
		t.Fatal("fixture legacy roots are not a pure Ed25519 set")
	}

	// Hop 1: what an unmodified v1.1.x node verifies; refused by every PQ node.
	if err := VerifyLegacyHop1Manifest(fixture.Hop1, fixture.LegacyRoots); err != nil {
		t.Fatalf("JS Hop 1 manifest: %v", err)
	}
	hop1, err := ParseManifest(fixture.Hop1)
	if err != nil {
		t.Fatal(err)
	}
	if err := hop1.VerifySignature(fixture.LegacyRoots); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("JS Hop 1 manifest on a PQ node with legacy roots: %v, want ErrClassicalRefused", err)
	}

	// Hop 2: the rotation verifies on legacy roots, and is refused once the
	// node holds the roots it installs.
	hop2, err := ParseManifest(fixture.Hop2)
	if err != nil {
		t.Fatal(err)
	}
	if err := hop2.VerifySignature(fixture.LegacyRoots); err != nil {
		t.Fatalf("JS Hop 2 manifest on legacy roots: %v", err)
	}
	if err := hop2.VerifySignature(hop2.TrustRoots); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("JS Hop 2 manifest on the ML-DSA roots it installs: %v, want ErrClassicalRefused", err)
	}

	// The signal: Ed25519 under the legacy root, matching its feed entry.
	signal, err := ParseSignal(fixture.Signal)
	if err != nil {
		t.Fatal(err)
	}
	if err := signal.assertShape(); err != nil {
		t.Fatalf("JS bridge signal shape: %v", err)
	}
	if err := signal.assertSignature(fixture.LegacyRoots); err != nil {
		t.Fatalf("JS bridge signal on legacy roots: %v", err)
	}
	if err := MatchFeedSignal(signal, FeedSignalFile{Entry: fixture.SignalEntry, FeedBaseURL: fixture.FeedBaseURL}); err != nil {
		t.Fatalf("JS bridge signal against its feed entry: %v", err)
	}
	if err := signal.assertSignature(hop2.TrustRoots); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("JS bridge signal on ML-DSA roots: %v, want ErrClassicalRefused", err)
	}
}
