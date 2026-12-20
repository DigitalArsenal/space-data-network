package caps

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"golang.org/x/crypto/ed25519"
	"golang.org/x/crypto/hkdf"
)

// keyslotUnwrapHKDFInfo domain-separates the HKDF step of keyslot.unwrap from
// every other HKDF use in this codebase (e.g. crypto.kdf). Changing this
// string is a breaking change for any previously wrapped payload.
const keyslotUnwrapHKDFInfo = "sdn-server/keyslot.unwrap/v1"

// NewKeyslotCapFactory returns a CapFactory for the manifest-level "wallet_sign"
// capability. The current plugin manifest schema has no dedicated keyslot
// capability, so keyslot host operations are gated behind wallet_sign until
// the manifest schema is standardized upstream.
//
// This capability is a host-side crypto oracle: it never returns the slot's
// private key material to the guest. Guests get the *outputs* of private-key
// operations (a signature, or the plaintext that was wrapped to a slot's
// public key) — never the key itself. See keyslot.sign and keyslot.unwrap.
//
// ⛔ IT IS BRIDGE-AWARE, AND THAT IS NOT A STYLE CHOICE. A FLOW BUNDLE HAS NO
// *Module: ProvisionBridge calls every factory as factory(mod, bridge) and
// passes mod == nil for flow bundles, which are "not driven through the Module
// invocation surface" (capability_provision.go). While this factory resolved
// its NodeContext from mod alone, EVERY keyslot.* call from EVERY flow died at
// the first line of resolveKeySlot with "keyslot context is not available" —
// the slot was never looked up and no crypto was ever attempted.
//
// The defect was invisible because the neighbors are fine: secrets.* is
// registered with RegisterBridgeAware and node.publicKey answers off the bridge,
// both of which carry the real NodeContext. So one flow, in one request, could
// publish the node's X25519 wrapping-slot public key AND store a secret, while
// being structurally unable to OPEN anything sealed to that key. Measured on
// host-01 2026-08-09: signed DELETE (secrets.clear) 200, signed PUT (which is
// the same path plus keyslot.unwrap) 400, for every envelope including one
// sealed by the shipped client to the live slot.
//
// The module path is unchanged: when there IS a Module its own NodeContext
// still wins, because a module carries the context it was loaded with.
func NewKeyslotCapFactory() modulert.BridgeCapFactory {
	return func(mod *modulert.Module, bridge *modulert.HostBridge) modulert.CapHandler {
		if mod != nil {
			return newKeyslotCapHandler(mod.NodeContext())
		}
		return newKeyslotCapHandler(bridge.NodeContext())
	}
}

func newKeyslotCapHandler(nodeCtx *modulert.NodeContext) modulert.CapHandler {
	return func(operation string, payload []byte) ([]byte, error) {
		switch operation {
		case "keyslot.sign":
			return handleKeyslotSign(nodeCtx, payload), nil
		case "keyslot.unwrap":
			return handleKeyslotUnwrap(nodeCtx, payload), nil
		default:
			// Deliberately includes the removed "keyslot.get" raw-export
			// operation: it must resolve here, as an unknown operation, not
			// as a distinct (deprecated-but-working) branch. Never add a
			// case that returns slot key bytes to the caller.
			return errCapJSON(fmt.Sprintf("unknown keyslot operation: %s", operation)), nil
		}
	}
}

// resolveKeySlot looks up a slot's private key material for use with exactly
// one algorithm. The returned slice aliases the host-side slot map — callers
// MUST NOT return it, or any encoding of it, to the guest. Only derived
// outputs (signatures, decrypted plaintext of a wrapped payload) may cross
// the host/guest boundary.
//
// Algorithm domain separation (loop B9.5): a 32-byte slot is bit-compatible
// with both an Ed25519 seed and an X25519 scalar, so without this gate a
// guest could drive the same key through keyslot.sign AND keyslot.unwrap —
// cross-protocol key reuse. The slot provider declares each slot's single
// algorithm in NodeContext.KeySlotAlgorithms; an undeclared slot or a
// mismatched algorithm fails closed here, before any key material is used.
func resolveKeySlot(nodeCtx *modulert.NodeContext, slotID, algorithm string) ([]byte, error) {
	if nodeCtx == nil {
		return nil, fmt.Errorf("keyslot context is not available")
	}
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return nil, fmt.Errorf("missing slotId")
	}
	keySlots := nodeCtx.KeySlots
	if len(keySlots) == 0 {
		return nil, fmt.Errorf("keyslot map is not configured")
	}
	raw, ok := keySlots[slotID]
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("keyslot not found")
	}
	declared := strings.TrimSpace(nodeCtx.KeySlotAlgorithms[slotID])
	if declared == "" {
		return nil, fmt.Errorf("keyslot %q has no declared algorithm", slotID)
	}
	if declared != algorithm {
		return nil, fmt.Errorf("keyslot %q is not declared for algorithm %q", slotID, algorithm)
	}
	return raw, nil
}

// handleKeyslotSign performs a host-side signature over a guest-supplied
// payload using the named slot's private key. Request:
//
//	{"slotId":"...", "payload":"base64", "algorithm":"ed25519|secp256k1|ml-dsa-65"}
//
// "ml-dsa-65" signs with pure ML-DSA-65 (FIPS 204, deterministic, empty
// context) over a 32-byte seed slot and answers the 3,309-byte signature —
// the licensing grant signer (HostOps cryptoAlgorithm 9).
//
// algorithm defaults to "ed25519" (the node identity / provider signing slot
// algorithm). Response: {"signature":"base64","algorithm":"..."}. The slot's
// key material never appears in the response.
func handleKeyslotSign(nodeCtx *modulert.NodeContext, payload []byte) []byte {
	var request struct {
		SlotID    string `json:"slotId"`
		Payload   string `json:"payload"`
		Algorithm string `json:"algorithm"`
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return errCapJSON("invalid keyslot.sign request payload: " + err.Error())
	}

	algo := strings.TrimSpace(request.Algorithm)
	if algo == "" {
		algo = modulert.KeySlotAlgorithmEd25519
	}
	switch algo {
	case modulert.KeySlotAlgorithmEd25519, modulert.KeySlotAlgorithmSecp256k1, modulert.KeySlotAlgorithmMLDSA65:
	default:
		return errCapJSON(fmt.Sprintf("unsupported keyslot.sign algorithm: %s", algo))
	}

	slotKey, err := resolveKeySlot(nodeCtx, request.SlotID, algo)
	if err != nil {
		return errCapJSON(err.Error())
	}

	data := decodeBase64Cap(request.Payload)

	switch algo {
	case modulert.KeySlotAlgorithmEd25519:
		if len(slotKey) != ed25519.SeedSize {
			return errCapJSON(fmt.Sprintf("keyslot %q is not a %d-byte ed25519 seed", request.SlotID, ed25519.SeedSize))
		}
		signature := ed25519.Sign(ed25519.NewKeyFromSeed(slotKey), data)
		return okCapJSON(map[string]interface{}{
			"signature": encodeBase64Cap(signature),
			"algorithm": "ed25519",
		})

	case modulert.KeySlotAlgorithmMLDSA65:
		if len(slotKey) != pqcrypto.MLDSASeedSize {
			return errCapJSON(fmt.Sprintf("keyslot %q is not a %d-byte ml-dsa-65 seed", request.SlotID, pqcrypto.MLDSASeedSize))
		}
		signature, err := pqcrypto.MLDSA65Sign(slotKey, data)
		if err != nil {
			return errCapJSON("ml-dsa-65 sign: " + err.Error())
		}
		return okCapJSON(map[string]interface{}{
			"signature": encodeBase64Cap(signature),
			"algorithm": modulert.KeySlotAlgorithmMLDSA65,
		})

	case modulert.KeySlotAlgorithmSecp256k1:
		if len(slotKey) != secp256k1PrivKeySize {
			return errCapJSON(fmt.Sprintf("keyslot %q is not a %d-byte secp256k1 private key", request.SlotID, secp256k1PrivKeySize))
		}
		digest := sha256.Sum256(data)
		sig := ecdsa.Sign(secp256k1.PrivKeyFromBytes(slotKey), digest[:])
		return okCapJSON(map[string]interface{}{
			"signature": encodeBase64Cap(sig.Serialize()),
			"algorithm": "secp256k1",
		})

	default:
		return errCapJSON(fmt.Sprintf("unsupported keyslot.sign algorithm: %s", algo))
	}
}

// handleKeyslotUnwrap decrypts a payload sealed to a slot's encryption public
// key and returns only the decrypted plaintext — never the slot's private key.
//
// Supported algorithms (strictly domain-separated by NodeContext.KeySlotAlgorithms):
//   - "x25519" (default): ephemeral X25519(slotPrivateKey, ephemeralPublicKey) ->
//     HKDF-SHA256(shared, context) -> AES-256-GCM.
//   - "x25519-ml-kem-768": hybrid X-Wing Decapsulate(96B seed, 1120B ct) ->
//     HKDF-SHA256(shared, context) -> AES-256-GCM (#3320). Accepts the 1120B
//     SDS-order hybrid ciphertext in either "kemCiphertext" or "ephemeralPublicKey"
//     (and optional detached 16B "tag", optional "aad", optional "context").
//
// Request:
//
//	{"slotId":"...", "algorithm":"x25519|x25519-ml-kem-768", "ephemeralPublicKey":"base64",
//	 "kemCiphertext":"base64", "nonce":"base64", "ciphertext":"base64", "tag":"base64",
//	 "aad":"base64", "context":"..."}
//
// Response: {"plaintext":"base64"}.
func handleKeyslotUnwrap(nodeCtx *modulert.NodeContext, payload []byte) []byte {
	var request struct {
		SlotID             string `json:"slotId"`
		Algorithm          string `json:"algorithm"`
		EphemeralPublicKey string `json:"ephemeralPublicKey"`
		KemCiphertext      string `json:"kemCiphertext"`
		Nonce              string `json:"nonce"`
		Ciphertext         string `json:"ciphertext"`
		Tag                string `json:"tag"`
		AAD                string `json:"aad"`
		Context            string `json:"context"`
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return errCapJSON("invalid keyslot.unwrap request payload: " + err.Error())
	}

	algo := strings.TrimSpace(request.Algorithm)
	if algo == "" {
		algo = modulert.KeySlotAlgorithmX25519
	}
	hkdfContext := request.Context
	if hkdfContext == "" {
		hkdfContext = keyslotUnwrapHKDFInfo
	}

	nonce := decodeBase64Cap(request.Nonce)
	ciphertext := decodeBase64Cap(request.Ciphertext)
	tag := decodeBase64Cap(request.Tag)
	aad := decodeBase64Cap(request.AAD)
	if len(ciphertext) == 0 {
		return errCapJSON("keyslot.unwrap requires ciphertext")
	}

	var shared []byte
	switch algo {
	case modulert.KeySlotAlgorithmX25519:
		slotKey, err := resolveKeySlot(nodeCtx, request.SlotID, modulert.KeySlotAlgorithmX25519)
		if err != nil {
			return errCapJSON(err.Error())
		}
		if len(slotKey) != 32 {
			return errCapJSON(fmt.Sprintf("keyslot %q is not a 32-byte x25519 private key", request.SlotID))
		}
		ephemeralPub := decodeBase64Cap(request.EphemeralPublicKey)
		if len(ephemeralPub) == 0 {
			return errCapJSON("keyslot.unwrap requires ephemeralPublicKey and ciphertext")
		}
		curve := ecdh.X25519()
		priv, err := curve.NewPrivateKey(slotKey)
		if err != nil {
			return errCapJSON("invalid keyslot x25519 key: " + err.Error())
		}
		pub, err := curve.NewPublicKey(ephemeralPub)
		if err != nil {
			return errCapJSON("invalid ephemeral public key: " + err.Error())
		}
		shared, err = priv.ECDH(pub)
		if err != nil {
			return errCapJSON("ECDH failed: " + err.Error())
		}

	case modulert.KeySlotAlgorithmX25519MLKEM768:
		slotKey, err := resolveKeySlot(nodeCtx, request.SlotID, modulert.KeySlotAlgorithmX25519MLKEM768)
		if err != nil {
			return errCapJSON(err.Error())
		}
		if len(slotKey) != pqcrypto.HybridSeedSize {
			return errCapJSON(fmt.Sprintf("keyslot %q is not a %d-byte x25519-ml-kem-768 seed", request.SlotID, pqcrypto.HybridSeedSize))
		}
		hybridCT := decodeBase64Cap(request.KemCiphertext)
		if len(hybridCT) == 0 {
			hybridCT = decodeBase64Cap(request.EphemeralPublicKey)
		}
		if len(hybridCT) != pqcrypto.HybridCiphertextSize {
			return errCapJSON(fmt.Sprintf("keyslot.unwrap x25519-ml-kem-768 requires %d-byte hybrid ciphertext, got %d", pqcrypto.HybridCiphertextSize, len(hybridCT)))
		}
		shared, err = pqcrypto.Decapsulate(slotKey, hybridCT)
		if err != nil {
			return errCapJSON("x25519-ml-kem-768 decapsulation failed: " + err.Error())
		}

	default:
		return errCapJSON(fmt.Sprintf("unsupported keyslot.unwrap algorithm: %s", algo))
	}

	aesKey := make([]byte, 32)
	kdf := hkdf.New(sha256.New, shared, nil, []byte(hkdfContext))
	if _, err := io.ReadFull(kdf, aesKey); err != nil {
		return errCapJSON("key derivation failed: " + err.Error())
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return errCapJSON("invalid derived key: " + err.Error())
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return errCapJSON("gcm init failed: " + err.Error())
	}
	// gcm.Open panics on a nonce of the wrong length: the guest chooses it, so check it.
	if len(nonce) != gcm.NonceSize() {
		return errCapJSON(fmt.Sprintf("invalid nonce: AES-GCM takes a %d-byte nonce, got %d", gcm.NonceSize(), len(nonce)))
	}
	sealed := ciphertext
	if len(tag) > 0 {
		if len(tag) != gcm.Overhead() {
			return errCapJSON(fmt.Sprintf("invalid tag: AES-GCM takes a %d-byte tag, got %d", gcm.Overhead(), len(tag)))
		}
		sealed = append(append(make([]byte, 0, len(ciphertext)+len(tag)), ciphertext...), tag...)
	}
	plaintext, err := gcm.Open(nil, nonce, sealed, aad)
	if err != nil {
		return errCapJSON("unwrap failed: " + err.Error())
	}
	return okCapJSON(map[string]interface{}{
		"plaintext": encodeBase64Cap(plaintext),
	})
}
