package peers

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	sdsdva "github.com/DigitalArsenal/spacedatastandards.org/lib/go/DVA"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const dvaSigningDomain = "$DVA\x00"

// Device attestation verification errors.
var (
	ErrDVAMalformed         = errors.New("peers: malformed $DVA record")
	ErrDVABadRootSignature  = errors.New("peers: $DVA root signature verification failed")
	ErrDVABadDeviceSig      = errors.New("peers: $DVA device countersignature verification failed")
	ErrDVAExpired           = errors.New("peers: $DVA certificate is outside its validity window")
	ErrDVAStaleRevision     = errors.New("peers: $DVA revision sequence is older than recorded revision")
)

// VerifiedDeviceAttestation summarizes a cryptographically verified SDS $DVA
// delegation certificate and its effective trust-tier ceiling (owner ruling
// 2026-12-20, stack #3320):
//   - Verified hardware enclave (Apple Secure Enclave, Android StrongBox, TPM2,
//     or hardware token) with matching platform attestation evidence unlocks up
//     to TrustLevel 5 (Ultimate), bounded by MAX_TRUST_TIER.
//   - Software or unattested devices are strictly capped at TrustLevel 4 (Admin),
//     even if MAX_TRUST_TIER requests 5.
//   - Revoked devices evaluate to Never (instant single-device veto without
//     rotating the root identity key).
type VerifiedDeviceAttestation struct {
	DelegationID       string
	RootPubKeyHex      string
	RootEPMCID         string
	DeviceID           string
	DeviceLabel        string
	Platform           string
	AttestationFormat  string
	RevisionSeq        uint32
	Revoked            bool
	HardwareAttested   bool
	RequestedMaxTier   TrustLevel
	EffectiveMaxTier   TrustLevel
	NotBefore          time.Time
	NotAfter           time.Time
}

// DVASigningPayload computes the deterministic canonical signing digest covered
// by ROOT_SIGNATURE and DEVICE_COUNTERSIGNATURE on a $DVA record.
func DVASigningPayload(rec *sdsdva.DVA) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte(dvaSigningDomain))
	writeLP := func(b []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(b)))
		_, _ = h.Write(l[:])
		_, _ = h.Write(b)
	}
	writeU64 := func(v uint64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], v)
		_, _ = h.Write(b[:])
	}
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		_, _ = h.Write(b[:])
	}
	writeU8 := func(v byte) {
		_, _ = h.Write([]byte{v})
	}

	writeLP(rec.DELEGATION_ID())
	writeLP(rec.ROOT_PUBKEY())
	writeLP(rec.ROOT_EPM_CID())
	writeLP(rec.DEVICE_ID())
	writeLP(rec.DEVICE_LABEL())
	writeU8(byte(rec.PLATFORM()))
	writeU8(byte(rec.ATTESTATION_FORMAT()))
	writeLP(rec.SIGNING_ALGORITHM())
	writeLP(rec.ENCRYPTION_ALGORITHM())
	writeLP(rec.ROOT_SIGNATURE_ALGORITHM())
	writeU8(rec.MAX_TRUST_TIER())
	writeU64(rec.NOT_BEFORE_MS())
	writeU64(rec.NOT_AFTER_MS())
	writeU32(rec.REVISION_SEQ())
	if rec.REVOKED() {
		writeU8(1)
	} else {
		writeU8(0)
	}
	writeU64(rec.REVOKED_AT_MS())
	writeLP(rec.REVOCATION_REASON())
	writeLP(rec.DELEGATED_SIGNING_PUBKEYBytes())
	writeLP(rec.DELEGATED_ENCRYPTION_PUBKEYBytes())
	writeLP(rec.HARDWARE_P256_PUBKEYBytes())
	writeLP(rec.ATTESTATION_BLOBBytes())
	writeLP(rec.ATTESTATION_NONCEBytes())

	scopeCount := rec.ALLOWED_SCOPESLength()
	writeU32(uint32(scopeCount))
	for i := 0; i < scopeCount; i++ {
		writeU8(byte(rec.ALLOWED_SCOPES(i)))
	}
	return h.Sum(nil)
}

func verifyDVASig(alg string, pub, msg, sig []byte) error {
	if len(pub) == 0 || len(sig) == 0 {
		return errors.New("missing public key or signature")
	}
	switch strings.ToLower(strings.TrimSpace(alg)) {
	case "", "ml-dsa-65", "mldsa65", "ml-dsa-87", "mldsa87":
		_, err := pqcrypto.MLDSAVerify(pub, msg, sig)
		return err
	case "ed25519":
		if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
			return errors.New("invalid ed25519 key or signature length")
		}
		if !ed25519.Verify(pub, msg, sig) {
			return errors.New("ed25519 signature mismatch")
		}
		return nil
	default:
		return fmt.Errorf("unsupported signature algorithm %q", alg)
	}
}

func isHardwareAttestedDVA(rec *sdsdva.DVA) bool {
	platform := sdsdva.EnumNamesdvaPlatform[rec.PLATFORM()]
	format := sdsdva.EnumNamesdvaAttestationFormat[rec.ATTESTATION_FORMAT()]
	if len(rec.ATTESTATION_BLOBBytes()) == 0 || len(rec.HARDWARE_P256_PUBKEYBytes()) == 0 || len(rec.ATTESTATION_NONCEBytes()) < 16 {
		return false
	}
	switch platform {
	case "APPLE_SECURE_ENCLAVE":
		return format == "APPLE_APP_ATTEST_CBOR"
	case "ANDROID_STRONGBOX":
		return format == "ANDROID_KEY_ATTEST_X509"
	case "TPM2":
		return format == "TPM2_QUOTE"
	case "HARDWARE_TOKEN":
		return format == "WEBAUTHN_ATTESTATION" || format == "TPM2_QUOTE"
	default:
		return false
	}
}

// VerifyDVA parses and cryptographically verifies a canonical SDS $DVA
// FlatBuffer (size-prefixed or unprefixed) at reference time `now`.
func VerifyDVA(raw []byte, now time.Time) (*VerifiedDeviceAttestation, error) {
	var rec *sdsdva.DVA
	switch {
	case len(raw) >= 12 && sdsdva.SizePrefixedDVABufferHasIdentifier(raw):
		frameLen := binary.LittleEndian.Uint32(raw[:4])
		if int(frameLen)+4 != len(raw) {
			return nil, fmt.Errorf("%w: size prefix mismatch", ErrDVAMalformed)
		}
		rec = sdsdva.GetSizePrefixedRootAsDVA(raw, 0)
	case len(raw) >= 8 && sdsdva.DVABufferHasIdentifier(raw):
		rec = sdsdva.GetRootAsDVA(raw, 0)
	default:
		return nil, fmt.Errorf("%w: expected canonical SDS $DVA FlatBuffer", ErrDVAMalformed)
	}

	delegationID := strings.TrimSpace(string(rec.DELEGATION_ID()))
	rootHex := strings.TrimPrefix(strings.TrimSpace(string(rec.ROOT_PUBKEY())), "0x")
	deviceID := strings.TrimSpace(string(rec.DEVICE_ID()))
	if delegationID == "" || rootHex == "" || deviceID == "" {
		return nil, fmt.Errorf("%w: missing required identifier or root pubkey", ErrDVAMalformed)
	}
	rootPub, err := hex.DecodeString(rootHex)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ROOT_PUBKEY hex: %v", ErrDVAMalformed, err)
	}
	delegatedSignPub := rec.DELEGATED_SIGNING_PUBKEYBytes()
	delegatedEncPub := rec.DELEGATED_ENCRYPTION_PUBKEYBytes()
	if len(delegatedSignPub) == 0 || len(delegatedEncPub) == 0 {
		return nil, fmt.Errorf("%w: missing delegated signing or encryption pubkey", ErrDVAMalformed)
	}

	payload := DVASigningPayload(rec)
	rootAlg := string(rec.ROOT_SIGNATURE_ALGORITHM())
	if rootAlg == "" {
		rootAlg = string(rec.SIGNING_ALGORITHM())
	}
	if err := verifyDVASig(rootAlg, rootPub, payload, rec.ROOT_SIGNATUREBytes()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDVABadRootSignature, err)
	}

	revoked := rec.REVOKED()
	if !revoked {
		if err := verifyDVASig(string(rec.SIGNING_ALGORITHM()), delegatedSignPub, payload, rec.DEVICE_COUNTERSIGNATUREBytes()); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrDVABadDeviceSig, err)
		}
		nowMs := uint64(now.UTC().UnixMilli())
		if nb := rec.NOT_BEFORE_MS(); nb > 0 && nowMs < nb {
			return nil, fmt.Errorf("%w: certificate not yet valid", ErrDVAExpired)
		}
		if na := rec.NOT_AFTER_MS(); na > 0 && nowMs > na {
			return nil, fmt.Errorf("%w: certificate expired", ErrDVAExpired)
		}
	}

	requested := TrustLevel(rec.MAX_TRUST_TIER())
	if requested > Ultimate {
		requested = Ultimate
	}
	hwAttested := isHardwareAttestedDVA(rec)
	var effective TrustLevel
	switch {
	case revoked:
		effective = Never
	case hwAttested:
		effective = requested
	default:
		// Owner ruling 2026-12-20: software / unattested keys strictly cap at Tier <= 4.
		effective = requested
		if effective > Admin {
			effective = Admin
		}
	}

	var nbTime, naTime time.Time
	if nb := rec.NOT_BEFORE_MS(); nb > 0 {
		nbTime = time.UnixMilli(int64(nb)).UTC()
	}
	if na := rec.NOT_AFTER_MS(); na > 0 {
		naTime = time.UnixMilli(int64(na)).UTC()
	}

	return &VerifiedDeviceAttestation{
		DelegationID:      delegationID,
		RootPubKeyHex:     strings.ToLower(rootHex),
		RootEPMCID:        string(rec.ROOT_EPM_CID()),
		DeviceID:          deviceID,
		DeviceLabel:       string(rec.DEVICE_LABEL()),
		Platform:          sdsdva.EnumNamesdvaPlatform[rec.PLATFORM()],
		AttestationFormat: sdsdva.EnumNamesdvaAttestationFormat[rec.ATTESTATION_FORMAT()],
		RevisionSeq:       rec.REVISION_SEQ(),
		Revoked:           revoked,
		HardwareAttested:  hwAttested,
		RequestedMaxTier:  requested,
		EffectiveMaxTier:  effective,
		NotBefore:         nbTime,
		NotAfter:          naTime,
	}, nil
}

// ApplyDeviceAttestation verifies a canonical SDS $DVA FlatBuffer and binds it
// to peerID in the registry. Monotonic REVISION_SEQ per DEVICE_ID prevents
// revocation rollback; revoked devices immediately veto EffectiveTrustLevel to
// Never, and software-backed devices cap EffectiveTrustLevel at Admin (Tier 4).
func (r *Registry) ApplyDeviceAttestation(peerID peer.ID, raw []byte, now time.Time) (*VerifiedDeviceAttestation, error) {
	if peerID == "" {
		return nil, ErrInvalidPeerID
	}
	att, err := VerifyDVA(raw, now)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deviceAttestations == nil {
		r.deviceAttestations = make(map[peer.ID]*VerifiedDeviceAttestation)
	}
	if r.deviceRevisions == nil {
		r.deviceRevisions = make(map[string]uint32)
	}
	if prevSeq, ok := r.deviceRevisions[att.DeviceID]; ok && att.RevisionSeq < prevSeq {
		return nil, fmt.Errorf("%w: got %d < recorded %d", ErrDVAStaleRevision, att.RevisionSeq, prevSeq)
	}
	r.deviceRevisions[att.DeviceID] = att.RevisionSeq
	r.deviceAttestations[peerID] = att
	return att, nil
}

// DeviceAttestation returns the verified $DVA binding for peerID, if any.
func (r *Registry) DeviceAttestation(peerID peer.ID) (*VerifiedDeviceAttestation, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	att, ok := r.deviceAttestations[peerID]
	return att, ok
}
