package main

// installed-v1.1.9-push: THE ONE-WAY Ed25519 -> ML-DSA-65 UPGRADE-CHANNEL
// RATCHET ON THE UNMODIFIED PUBLISHED 1.1.9 RECEIVER (owner 2026-12-05: "all
// of this should land automatically on all running nodes through the upgrade
// channel"; internal/update/legacy_bridge.go). A subtest of
// TestUpdateChannelRealDaemonE2E, CI group `fleet`.
//
//	setup    receiver b is the published 1.1.9 bundle (pinned sha256), its
//	         trust/update-roots.json holding one Ed25519 release root K_ed, as
//	         every running v1.1.9..v1.1.24 node holds 12cb25de07c0. Publisher a
//	         is a fresh PQ node on the ML-DSA-65 root K_mldsa65.
//	Hop 1    the PQ binary, Ed25519-signed by K_ed with no trust_roots (the
//	         explicit legacy bridge), signal Ed25519-signed by K_ed with
//	         rollout_window_seconds 600 under its signature, relayed by a with
//	         `update signal --from-feed --legacy-ed25519-bridge` (a refuses it
//	         without the flag). 1.1.9 installs it, restarts on the same peer
//	         id, records health-passed, and now advertises an X25519_MLKEM768
//	         sealed-transport key and a 1952-byte ML-DSA-65 signing key. Its
//	         roots are still K_ed only.
//	control  an ordinary Ed25519 release (no trust_roots) signed by K_ed: the
//	         PQ node on legacy roots takes the signal, refuses the manifest as
//	         classical, and stays where it is.
//	Hop 2    trust_roots {K_mldsa65}, Ed25519-signed by K_ed and co-signed
//	         (pq_signature) by K_mldsa65, Ed25519 signal: installed, healthy,
//	         and trust/update-roots.json now holds K_mldsa65 only.
//	dead     an Ed25519 rotation (trust_roots + pq_signature) after the
//	         cutover: refused for good, on the wire and against the roots on
//	         disk.
//	Hop 3    a pure ML-DSA-65 release and signal signed by K_mldsa65 only:
//	         installed, same peer id, health-passed.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ps "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/update"
	"github.com/spacedatanetwork/sdn-server/internal/updatesign"
)

// installedRatchet holds K_ed, the legacy Ed25519 release root, generated at
// test time (no key material is committed).
type installedRatchet struct {
	edPriv          ed25519.PrivateKey
	edID            string
	legacyRoots     update.TrustedRoots
	legacyRootsPath string
	edPEM           []byte
}

func newInstalledRatchet(t *testing.T, work string) *installedRatchet {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	r := &installedRatchet{
		edPriv:          priv,
		edID:            update.RootKeyID(pub),
		legacyRoots:     update.TrustedRoots{update.RootKeyID(pub): base64.StdEncoding.EncodeToString(spki)},
		legacyRootsPath: filepath.Join(work, "pipeline-legacy-roots.json"),
		edPEM:           pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
	}
	if !r.legacyRoots.LegacyEd25519Only() {
		t.Fatal("the legacy roots are not a pure Ed25519 set")
	}
	writeE2EJSON(t, r.legacyRootsPath, r.legacyRoots)
	return r
}

type ratchetRun struct {
	a, b           *pushDaemon
	feed           *realE2EFeed
	work, signer   string
	builds         []realBuild
	template       string
	health         int
	boot           time.Duration
	mldsaKey       []byte
	mldsaPub       []byte
	mldsaRoots     update.TrustedRoots
	mldsaRootsPath string
	mldsaKeyPEM    []byte
	publisher      peer.AddrInfo
	originalPeer   peer.ID
	ctx            context.Context
	third          host.Host
	topic          *ps.Topic
	subscription   *ps.Subscription
}

func ratchetBuild(from realBuild, template, name, version, updateID string, sequence int64) realBuild {
	from.template, from.name, from.version, from.updateID, from.sequence = template, name, version, updateID, sequence
	return from
}

func (r *installedRatchet) run(t *testing.T, x *ratchetRun) {
	hop1 := ratchetBuild(x.builds[1], x.template, "v2-pq", "1.1.2-e2e.2", "cli-bundle-release-e2e-2", 200)
	bad := ratchetBuild(x.builds[2], x.template, "v-bad-ed25519", "1.1.2-e2e.25", "cli-bundle-release-e2e-ratchet-bad", 250)
	hop2 := ratchetBuild(x.builds[0], x.template, "v3-rotate", "1.1.2-e2e.3", "cli-bundle-release-e2e-3-rotate", 300)
	dead := ratchetBuild(x.builds[2], x.template, "v-ed25519-after", "1.1.2-e2e.35", "cli-bundle-release-e2e-ratchet-dead", 350)
	hop3 := ratchetBuild(x.builds[1], x.template, "v4-pure", "1.1.2-e2e.4", "cli-bundle-release-e2e-4", 400)
	upgradeBudget := x.boot + 2*time.Duration(x.health)*time.Second
	mldsaID := update.RootKeyID(x.mldsaPub)

	bridgeSigner := func(cosign []byte) *updatesign.Signer {
		t.Helper()
		signer, err := updatesign.NewSignerWithOptions(r.edPriv, updatesign.NewAuditLog(filepath.Join(x.feed.dir, "audit-bridge.jsonl")),
			updatesign.SignerOptions{AllowLegacyEd25519Bridge: true, CoSignMLDSA: cosign})
		if err != nil {
			t.Fatal(err)
		}
		return signer
	}
	signalPath := func(v realBuild) string {
		return filepath.Join(x.feed.dir, strings.TrimPrefix(x.feed.lane(), "/"), v.version, "signal.json")
	}
	// signSignals is the release workflow's signer over the whole feed: the
	// explicit legacy bridge with K_ed (bridge), or ML-DSA-65 with K_mldsa65.
	signSignals := func(v realBuild, bridge bool, window string) []byte {
		t.Helper()
		args := []string{"--key-env", "SDN_UPDATE_SIGNING_KEY_PEM", "--feed-dir", x.feed.dir, "--rollout-window-seconds", window}
		env, roots := []string{"SDN_UPDATE_SIGNING_KEY_PEM=" + string(x.mldsaKeyPEM)}, x.mldsaRootsPath
		if bridge {
			args = append(args, "--legacy-ed25519-bridge")
			env, roots = []string{"SDN_UPDATE_SIGNING_KEY_PEM=" + string(r.edPEM)}, r.legacyRootsPath
		}
		runSignalPipelineEnv(t, x.signer, x.work, "sign-"+v.name, env, append(args, "--roots", roots)...)
		runSignalPipelineEnv(t, x.signer, x.work, "verify-"+v.name, nil, "--verify-only", "--roots", roots, "--feed-dir", x.feed.dir)
		raw, err := os.ReadFile(signalPath(v))
		if err != nil {
			t.Fatal(err)
		}
		signal, err := update.ParseSignal(raw)
		if err != nil {
			t.Fatal(err)
		}
		want := update.UpdateSignatureAlgorithm
		if bridge {
			want = update.LegacyBridgeAlgorithm
		}
		if signal.Signing.Algorithm != want {
			t.Fatalf("%s signal is signed %q, want %s", v.name, signal.Signing.Algorithm, want)
		}
		return raw
	}
	// send relays the feed's signal through publisher a's real admin API and
	// GossipSub, and returns the bytes the topic carried.
	send := func(v realBuild, raw []byte, bridge bool) {
		t.Helper()
		args := []string{"update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v.version}
		if bridge {
			args = append(args, "--legacy-ed25519-bridge")
		}
		x.a.command(t, true, "push-"+v.name, args...)
		ctx, cancel := context.WithTimeout(x.ctx, 30*time.Second)
		defer cancel()
		for {
			message, err := nextUpdateSignal(ctx, x.subscription)
			if err != nil {
				t.Fatalf("the %s signal was not carried on the topic: %v", v.name, err)
			}
			signal, err := update.ParseSignal(message.Data)
			if err == nil && signal.UpdateID == v.updateID {
				if string(message.Data) != string(raw) {
					t.Fatalf("the %s signal bytes changed on the wire", v.name)
				}
				return
			}
		}
	}
	// settle reconnects the observing host to b after a restart and gives
	// b's own link to a time to join the topic mesh.
	settle := func() {
		t.Helper()
		info := pushPeer(t, x.b.adminBase)
		if err := x.third.Connect(x.ctx, info); err != nil {
			t.Fatal(err)
		}
		waitPush(t, 30*time.Second, "b back on the update topic", func() bool { return slices.Contains(x.topic.ListPeers(), info.ID) })
		time.Sleep(5 * time.Second)
	}
	requireTrigger := func(v realBuild) {
		t.Helper()
		if !slices.ContainsFunc(readLedger(t, x.b.paths.Root), func(e update.DeployLedgerEntry) bool { return e.UpdateID == v.updateID && e.Trigger == "signal" }) {
			t.Fatalf("no signal trigger for %s in b's deploy ledger", v.name)
		}
	}
	requirePeer := func(what string) {
		t.Helper()
		if got := pushPeer(t, x.b.adminBase).ID; got != x.originalPeer {
			t.Fatalf("%s changed b's peer identity: %s, was %s", what, got, x.originalPeer)
		}
	}
	diskRoots := func() update.TrustedRoots {
		t.Helper()
		roots, err := update.ReadTrustRootsFile(x.b.paths.Trust)
		if err != nil {
			t.Fatal(err)
		}
		return roots
	}
	// requireStill watches b for budget: it must not accept, stage or apply
	// v, and must keep serving want.
	requireStill := func(v, want realBuild, budget time.Duration) {
		t.Helper()
		deadline := time.Now().Add(budget)
		for time.Now().Before(deadline) {
			text := x.b.logs()
			for _, bad := range []string{"Update " + v.updateID + " staged and verified", "Self-upgrade to " + v.version, "panicked"} {
				if strings.Contains(text, bad) {
					t.Fatalf("b logged %q for %s:\n%s", bad, v.name, tailString(text, 40))
				}
			}
			time.Sleep(time.Second)
		}
		requireRealIdentity(t, x.b.adminBase, want)
		for _, e := range readLedger(t, x.b.paths.Root) {
			if e.UpdateID == v.updateID {
				t.Fatalf("b's deploy ledger names %s: %+v", v.name, e)
			}
		}
		requirePeer("a refused " + v.name)
	}

	// --- Hop 1: unmodified 1.1.9 takes the PQ binary --------------------------
	x.feed.publishSigned(t, hop1, bridgeSigner(nil), nil)
	hop1Manifest, err := os.ReadFile(filepath.Join(filepath.Dir(signalPath(hop1)), "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := update.VerifyLegacyHop1Manifest(hop1Manifest, r.legacyRoots); err != nil {
		t.Fatalf("Hop 1 manifest does not verify as v1.1.x verifies it: %v", err)
	}
	// A field the published receiver does not know, under the signature: it
	// must verify the signal and act on it at once.
	hop1Signal := signSignals(hop1, true, "600")
	// The publisher is post-quantum: by default it refuses to relay Ed25519.
	x.a.command(t, false, "push-"+hop1.name+"-default-refused", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", hop1.version)
	if out := readFileString(filepath.Join(x.a.work, "push-"+hop1.name+"-default-refused.log")); !strings.Contains(out, "classical") {
		t.Fatalf("the PQ publisher's default refusal of the Ed25519 signal does not name it classical:\n%s", out)
	}
	send(hop1, hop1Signal, true)
	x.b.waitUpgrade(t, hop1, upgradeBudget)
	requireTrigger(hop1)
	requirePeer("Hop 1")
	requirePublishedReceiverIgnoredNewMessages(t, hop1Signal, x.publisher.ID, x.b.logPaths[0])
	var info struct {
		Sealed struct {
			KeyExchange string `json:"key_exchange"`
			SigningKey  string `json:"signing_key"`
		} `json:"sealed_transport"`
	}
	response, err := http.Get(x.b.adminBase + "/api/node/info")
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewDecoder(response.Body).Decode(&info)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if info.Sealed.KeyExchange != "X25519_MLKEM768" || len(info.Sealed.SigningKey) != 2*pqcrypto.MLDSA65PublicKeySize {
		t.Fatalf("after Hop 1 b advertises sealed_transport key_exchange=%q signing_key=%d hex chars, want X25519_MLKEM768 and a %d-byte ML-DSA-65 key",
			info.Sealed.KeyExchange, len(info.Sealed.SigningKey), pqcrypto.MLDSA65PublicKeySize)
	}
	if roots := diskRoots(); !roots.LegacyEd25519Only() || roots[r.edID] == "" {
		t.Fatalf("after Hop 1 b's roots are %v, want the legacy K_ed only", roots)
	}
	t.Logf("HOP 1: unmodified published 1.1.9 accepted the Ed25519 bridge release %s (K_ed %s, no trust_roots), installed it, restarted on peer %s, health-passed; now sealed_transport=%s, ML-DSA-65 signing key %d bytes; roots still K_ed only",
		hop1.updateID, r.edID, x.originalPeer, info.Sealed.KeyExchange, len(info.Sealed.SigningKey)/2)
	settle()

	// --- Negative control: an ordinary Ed25519 release ------------------------
	x.feed.publishSigned(t, bad, bridgeSigner(nil), nil)
	badSignal := signSignals(bad, true, "0")
	send(bad, badSignal, true)
	waitPush(t, 2*time.Minute, "b refuses the ordinary Ed25519 release as classical", func() bool {
		text := x.b.logs()
		return strings.Contains(text, "Update signal "+bad.updateID+" failed") && strings.Contains(text, "classical-only cryptography refused")
	})
	requireStill(bad, hop1, 30*time.Second)
	t.Logf("RATCHET CONTROL: the PQ binary on legacy roots took the Ed25519 signal for %s, refused its Ed25519 manifest without ML-DSA trust_roots (pqcrypto.ErrClassicalRefused), and still serves %s", bad.updateID, hop1.version)

	// --- Hop 2: the atomic rotation to K_mldsa65 -------------------------------
	x.feed.publishSigned(t, hop2, bridgeSigner(x.mldsaKey), x.mldsaRoots)
	hop2Signal := signSignals(hop2, true, "0")
	send(hop2, hop2Signal, true)
	x.b.waitUpgrade(t, hop2, upgradeBudget)
	requireTrigger(hop2)
	requirePeer("Hop 2")
	roots := diskRoots()
	if len(roots) != 1 || roots[mldsaID] != x.mldsaRoots[mldsaID] || roots.LegacyEd25519Only() {
		t.Fatalf("after Hop 2 b's trust/update-roots.json is %v, want only the ML-DSA-65 root %s", roots, mldsaID)
	}
	t.Logf("HOP 2: b installed %s (Ed25519 by K_ed + ML-DSA-65 pq_signature by %s), health-passed; trust/update-roots.json now holds only ML-DSA-65 root %s", hop2.updateID, mldsaID, mldsaID)
	settle()

	// --- Ed25519 is dead on b, permanently ------------------------------------
	x.feed.publishSigned(t, dead, bridgeSigner(x.mldsaKey), x.mldsaRoots)
	deadSignal := signSignals(dead, true, "0")
	parsedSignal, err := update.ParseSignal(deadSignal)
	if err != nil {
		t.Fatal(err)
	}
	if err := parsedSignal.Verify(update.SignalVerifyOptions{TrustedRoots: roots}); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("b's on-disk roots: the Ed25519 signal for %s: %v, want ErrClassicalRefused", dead.name, err)
	}
	deadManifest, err := os.ReadFile(filepath.Join(filepath.Dir(signalPath(dead)), "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsedManifest, err := update.ParseManifest(deadManifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := parsedManifest.VerifySignature(roots); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("b's on-disk roots: the Ed25519 rotation manifest for %s (trust_roots + pq_signature): %v, want ErrClassicalRefused", dead.name, err)
	}
	send(dead, deadSignal, true)
	requireStill(dead, hop2, 60*time.Second)
	t.Logf("PERMANENT: after the rotation b refused the Ed25519 release %s carrying ML-DSA trust_roots + a valid pq_signature (on the wire and against its on-disk roots: pqcrypto.ErrClassicalRefused); still serving %s", dead.updateID, hop2.version)

	// --- Hop 3: pure ML-DSA-65 --------------------------------------------------
	x.feed.publish(t, hop3, x.mldsaKey)
	hop3Signal := signSignals(hop3, false, "0")
	send(hop3, hop3Signal, false)
	x.b.waitUpgrade(t, hop3, upgradeBudget)
	requireTrigger(hop3)
	requirePeer("Hop 3")
	t.Logf("HOP 3: b installed the pure ML-DSA-65 release %s (manifest and signal by %s only), same peer %s, health-passed", hop3.updateID, mldsaID, x.originalPeer)
}
