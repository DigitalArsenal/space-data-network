package update

// THE ONE-WAY Ed25519 -> ML-DSA UPDATE-ROOT RATCHET (owner 2026-12-05: "all of
// this should land automatically on all running nodes through the upgrade
// channel").
//
// Every v1.1.x node (v1.1.9 .. v1.1.24) holds Ed25519 update roots (the fleet
// root is 12cb25de07c0) and verifies Ed25519 only. No reinstall is allowed, so
// the post-quantum cutover rides the update channel in two hops:
//
//	Hop 1: the PQ binary, Ed25519-signed by a current root, with NO
//	       trust_roots. The unmodified v1.1.x node verifies it as it always has,
//	       installs it and restarts as a PQ binary whose trust/update-roots.json
//	       still holds only the Ed25519 root (the LEGACY state below).
//	Hop 2: a release whose trust_roots are ML-DSA-65/87 keys only, Ed25519-signed
//	       by the current root AND co-signed (signing.pq_signature) by one of
//	       those new ML-DSA keys over the same SDN-UPDATE-MANIFEST-V1 statement.
//	       Applying it writes the ML-DSA roots, and from then on the node is
//	       PQ-ROOTED: Ed25519 verifies nothing on it, ever again.
//
// The state is a pure function of the active roots:
//
//	PQ-rooted       any root is an ML-DSA-65/87 key. Pure ML-DSA only; an
//	                Ed25519 signal or manifest is refused
//	                (pqcrypto.ErrClassicalRefused), whatever it carries.
//	legacy Ed25519  every root is a valid, non-SEC-001 Ed25519 key listed under
//	                its own key id, and there is no ML-DSA root. An Ed25519
//	                SIGNAL from such a root passes (a signal carries no manifest
//	                body and authorizes only a fetch), and an Ed25519 MANIFEST
//	                passes ONLY as Hop 2: ML-DSA trust_roots plus a valid
//	                ML-DSA proof-of-possession co-signature. Anything else
//	                Ed25519 (an ordinary release, Ed25519 trust_roots, a missing
//	                or forged co-signature) is refused.
//	anything else   (a mixed or undecodable set) is not legacy: Ed25519 is
//	                refused. The ratchet fails closed.
//
// Nothing here touches the runtime data, API, RPC or module surfaces: they stay
// pure X25519_MLKEM768 / ML-DSA-65. This is the update channel's migration
// path and nothing else.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sec001"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
)

// LegacyBridgeAlgorithm is the classical algorithm the ratchet admits, and
// only in the legacy state.
const LegacyBridgeAlgorithm = "Ed25519"

// LegacyEd25519Only reports whether these roots put a node in the legacy
// state: at least one root, every root a valid Ed25519 key listed under its
// own key id and outside SEC-001, and no ML-DSA root. Any ML-DSA-65/87 root,
// any undecodable root and any SEC-001 root make it false, so Ed25519 is
// refused.
func (r TrustedRoots) LegacyEd25519Only() bool {
	if len(r) == 0 {
		return false
	}
	for id, encoded := range r {
		if refuseDeniedRoot(id, encoded) != nil {
			return false
		}
		if _, err := decodeTrustedPublicKey(encoded); err == nil {
			return false // an ML-DSA root: PQ-rooted
		}
		key, ok := decodeClassicalRoot(encoded)
		if !ok || sec001.DeniedEd25519(key) || RootKeyID(key) != id {
			return false
		}
	}
	return true
}

// errClassicalOnPQRoots is the refusal on a PQ-rooted node.
func errClassicalOnPQRoots(what string) error {
	return fmt.Errorf("%s signed with Ed25519, but this node's update roots are post-quantum (or not a pure legacy Ed25519 set): Ed25519 is permanently refused once any ML-DSA root is installed: %w", what, pqcrypto.ErrClassicalRefused)
}

// legacyRootKey returns the Ed25519 key of root keyID in the legacy state.
func legacyRootKey(roots TrustedRoots, keyID, publicKey, what string) (ed25519.PublicKey, error) {
	if !roots.LegacyEd25519Only() {
		return nil, errClassicalOnPQRoots(what)
	}
	trusted, ok := roots[keyID]
	if !ok || trusted == "" {
		return nil, fmt.Errorf("untrusted %s signing key", what)
	}
	if err := refuseDeniedRoot(keyID, trusted); err != nil {
		return nil, err
	}
	if publicKey != "" && publicKey != trusted {
		return nil, fmt.Errorf("%s signing key mismatch", what)
	}
	key, ok := decodeClassicalRoot(trusted)
	if !ok || sec001.DeniedEd25519(key) {
		return nil, fmt.Errorf("%s root %s is not a usable Ed25519 key", what, keyID)
	}
	return key, nil
}

// isClassicalAlgorithm reports whether a signing.algorithm names Ed25519 in
// any spelling.
func isClassicalAlgorithm(algorithm string) bool {
	return strings.EqualFold(strings.TrimSpace(algorithm), LegacyBridgeAlgorithm)
}

// hasPQCoSignatureFields reports whether any co-signature field is present.
func (m *Manifest) hasPQCoSignatureFields() bool {
	return m.Signing.PQKeyID != "" || m.Signing.PQAlgorithm != "" || m.Signing.PQSignature != ""
}

// assertAlgorithmAdmitted is the ratchet's manifest gate, run before anything
// else is judged: a pure ML-DSA manifest carries no co-signature fields; an
// Ed25519 manifest is admitted only as Hop 2 on legacy roots.
func (m *Manifest) assertAlgorithmAdmitted(roots TrustedRoots) error {
	switch {
	case m.Signing.Algorithm == UpdateSignatureAlgorithm:
		if m.hasPQCoSignatureFields() {
			return errors.New("an ML-DSA-65 update manifest carries no pq_* co-signature fields: those belong only to the one-way Ed25519 -> ML-DSA root rotation")
		}
		return nil
	case m.Signing.Algorithm == LegacyBridgeAlgorithm:
		if !roots.LegacyEd25519Only() {
			return errClassicalOnPQRoots("update manifest")
		}
		// Only a full bundle swap installs trust_roots (apply.go); a module
		// update or UI package would leave the node on legacy roots.
		if m.IsModuleUpdate() || m.IsUIPackage() {
			return fmt.Errorf("an Ed25519 rotation manifest must be a full bundle release, not a module update or UI package: %w", pqcrypto.ErrClassicalRefused)
		}
		if len(m.TrustRoots) == 0 {
			return fmt.Errorf("update manifest signed with Ed25519 on legacy roots names no trust_roots: a post-quantum node takes an Ed25519 manifest ONLY as the one-way rotation to ML-DSA-65/87 roots: %w", pqcrypto.ErrClassicalRefused)
		}
		// Every replacement root must be ML-DSA-65/87 under its own key id
		// (assertTrustRoots, which refuses an Ed25519 root as classical).
		if err := m.assertTrustRoots(); err != nil {
			return fmt.Errorf("update manifest signed with Ed25519: %w", err)
		}
		if m.Signing.PQSignature == "" || m.Signing.PQKeyID == "" {
			return fmt.Errorf("update manifest signed with Ed25519 carries no ML-DSA proof-of-possession co-signature (signing.pq_signature / pq_key_id): %w", pqcrypto.ErrClassicalRefused)
		}
		if m.Signing.PQAlgorithm != pqcrypto.AlgMLDSA65 && m.Signing.PQAlgorithm != pqcrypto.AlgMLDSA87 {
			return fmt.Errorf("update manifest co-signature algorithm %q is not ML-DSA-65 or ML-DSA-87: %w", m.Signing.PQAlgorithm, pqcrypto.ErrClassicalRefused)
		}
		if _, ok := m.TrustRoots[m.Signing.PQKeyID]; !ok {
			return fmt.Errorf("update manifest co-signature key %s is not one of its own trust_roots: %w", m.Signing.PQKeyID, pqcrypto.ErrClassicalRefused)
		}
		return nil
	case isClassicalAlgorithm(m.Signing.Algorithm):
		return fmt.Errorf("update signing algorithm %q: %w", m.Signing.Algorithm, pqcrypto.ErrClassicalRefused)
	default:
		return errors.New("unsupported update signing algorithm")
	}
}

// assertBridgeSignature verifies Hop 2: the Ed25519 signature under the legacy
// root, then the ML-DSA co-signature under the named replacement root, both
// over SDN-UPDATE-MANIFEST-V1 || 0x00 || sha256(canonical), the canonical bytes
// omitting signing.signature and signing.pq_signature.
func (m *Manifest) assertBridgeSignature(roots TrustedRoots) error {
	if err := m.assertAlgorithmAdmitted(roots); err != nil {
		return err
	}
	key, err := legacyRootKey(roots, m.Signing.KeyID, m.Signing.PublicKey, "update")
	if err != nil {
		return err
	}
	if strings.TrimSpace(m.Signing.StatementDomain) != sigdomain.DomainUpdateManifestV1 {
		return fmt.Errorf("an Ed25519 rotation manifest must be signed under %s", sigdomain.DomainUpdateManifestV1)
	}
	signature, err := base64.StdEncoding.DecodeString(m.Signing.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return errors.New("invalid update signature encoding")
	}
	pqSignature, err := base64.StdEncoding.DecodeString(m.Signing.PQSignature)
	if err != nil {
		return errors.New("invalid update co-signature encoding")
	}
	canonical, err := CanonicalManifestBytes(m.raw)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canonical)
	preimage, err := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if err != nil {
		return fmt.Errorf("build update signature statement: %w", err)
	}
	if !ed25519.Verify(key, preimage, signature) {
		return errors.New("invalid update signature")
	}
	pqKey, err := decodeTrustedPublicKey(m.TrustRoots[m.Signing.PQKeyID])
	if err != nil {
		return fmt.Errorf("update co-signature root %s: %w", m.Signing.PQKeyID, err)
	}
	algorithm, err := pqcrypto.MLDSAVerify(pqKey, preimage, pqSignature)
	if err != nil {
		return fmt.Errorf("invalid update co-signature (ML-DSA proof of possession of %s): %w", m.Signing.PQKeyID, pqcrypto.ErrClassicalRefused)
	}
	if algorithm != m.Signing.PQAlgorithm {
		return fmt.Errorf("update co-signature is %s, the manifest names %s", algorithm, m.Signing.PQAlgorithm)
	}
	return nil
}

// assertLegacySignalSignature verifies an Ed25519 signal on legacy roots.
func (s *Signal) assertLegacySignalSignature(roots TrustedRoots) error {
	key, err := legacyRootKey(roots, s.Signing.KeyID, s.Signing.PublicKey, "update signal")
	if err != nil {
		return err
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(s.Signing.Signature)
	if err != nil || base64.StdEncoding.EncodeToString(signature) != s.Signing.Signature || len(signature) != ed25519.SignatureSize {
		return errors.New("invalid update signal signature encoding")
	}
	statement, err := SignalStatement(s.raw)
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, statement, signature) {
		return errors.New("invalid update signal signature")
	}
	return nil
}

// VerifyLegacyBridgeSignalSelf checks an Ed25519 bridge signal against the key
// it names itself (signing.public_key, SPKI or raw, listed under its own key
// id, never a SEC-001 key). It is what a PQ-rooted PUBLISHER checks before it
// relays a bridge signal it was explicitly told to relay (`update signal
// --from-feed --legacy-ed25519-bridge`): the publisher does not trust the key,
// its receivers do. Shape and freshness are checked as for any signal.
func VerifyLegacyBridgeSignalSelf(s *Signal) error {
	if s == nil {
		return errors.New("nil update signal")
	}
	if s.Signing.Algorithm != LegacyBridgeAlgorithm {
		return fmt.Errorf("a legacy bridge signal is signed with %s, not %q", LegacyBridgeAlgorithm, s.Signing.Algorithm)
	}
	if err := s.assertShape(); err != nil {
		return err
	}
	key, ok := decodeClassicalRoot(s.Signing.PublicKey)
	if !ok {
		return errors.New("a legacy bridge signal must carry its Ed25519 signing.public_key")
	}
	roots := TrustedRoots{RootKeyID(key): s.Signing.PublicKey}
	if RootKeyID(key) != s.Signing.KeyID {
		return fmt.Errorf("legacy bridge signal key id %s does not name its key (%s)", s.Signing.KeyID, RootKeyID(key))
	}
	if strings.TrimSpace(s.Signing.StatementDomain) != sigdomain.DomainUpdateSignalV1 {
		return fmt.Errorf("update signal must be signed under %s", sigdomain.DomainUpdateSignalV1)
	}
	if err := s.assertLegacySignalSignature(roots); err != nil {
		return err
	}
	return s.assertFreshness(nowOr(time.Time{}))
}

// DecodeTrustedRootKey decodes an update root as a verifier: an ML-DSA-65/87
// key (SPKI, raw or hex). An Ed25519 root is refused as classical.
func DecodeTrustedRootKey(encoded string) ([]byte, error) { return decodeTrustedPublicKey(encoded) }

// VerifyLegacyHop1Manifest checks a Hop 1 manifest as an unmodified v1.1.x
// node does: Ed25519 under a legacy root, SDN-UPDATE-MANIFEST-V1 statement, no
// trust_roots, no pq_* fields. It is the PUBLISHER's self-check only; no PQ
// verifier ever accepts a Hop 1 manifest (assertAlgorithmAdmitted).
func VerifyLegacyHop1Manifest(raw []byte, roots TrustedRoots) error {
	m, err := ParseManifest(raw)
	if err != nil {
		return err
	}
	if m.Signing.Algorithm != LegacyBridgeAlgorithm {
		return fmt.Errorf("a Hop 1 manifest is signed with %s", LegacyBridgeAlgorithm)
	}
	if m.TrustRoots != nil || m.hasPQCoSignatureFields() {
		return errors.New("a Hop 1 manifest carries no trust_roots and no pq_* fields")
	}
	key, err := legacyRootKey(roots, m.Signing.KeyID, m.Signing.PublicKey, "update")
	if err != nil {
		return err
	}
	if strings.TrimSpace(m.Signing.StatementDomain) != sigdomain.DomainUpdateManifestV1 {
		return fmt.Errorf("a Hop 1 manifest is signed under %s", sigdomain.DomainUpdateManifestV1)
	}
	signature, err := base64.StdEncoding.DecodeString(m.Signing.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return errors.New("invalid update signature encoding")
	}
	// v1.1.x canonical bytes omit signing.signature only; with no pq_* field
	// present they equal CanonicalManifestBytes.
	canonical, err := CanonicalManifestBytes(raw)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canonical)
	preimage, err := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, preimage, signature) {
		return errors.New("invalid update signature")
	}
	return nil
}
