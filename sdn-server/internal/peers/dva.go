package peers

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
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

var (
	// OID 1.2.840.113635.100.8.2 — Apple App Attest credCert nonce extension.
	oidAppleAppAttestNonce = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}
	// OID 1.3.6.1.4.1.11129.2.1.17 — Android Key Attestation KeyDescription.
	oidAndroidKeyAttestation = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}
)

// Device attestation verification errors.
var (
	ErrDVAMalformed        = errors.New("peers: malformed $DVA record")
	ErrDVABadRootSignature = errors.New("peers: $DVA root signature verification failed")
	ErrDVABadDeviceSig     = errors.New("peers: $DVA device countersignature verification failed")
	ErrDVAExpired          = errors.New("peers: $DVA certificate is outside its validity window")
	ErrDVAStaleRevision    = errors.New("peers: $DVA revision sequence is older than or equal to recorded revision")
)

// DVAVerifyOptions supplies explicit platform trust anchors for cryptographic
// hardware attestation verification. Without matching trusted root CAs and a
// valid certificate chain + nonce binding, hardware attestation ALWAYS fails
// closed and caps EffectiveMaxTier at Admin (Tier 4).
type DVAVerifyOptions struct {
	TrustedAppleRoots   *x509.CertPool
	TrustedAndroidRoots *x509.CertPool
}

// VerifiedDeviceAttestation summarizes a cryptographically verified SDS $DVA
// delegation certificate and its effective trust-tier ceiling (owner ruling
// 2026-12-20, stack #3320 / #3370):
//   - Cryptographically verified hardware enclave certificate chain (Apple App
//     Attest CBOR x5c + nonce OID, or Android Key Attestation X.509 StrongBox
//     extension + challenge OID) pinned to trusted platform root CAs unlocks up
//     to TrustLevel 5 (Ultimate), bounded by MAX_TRUST_TIER.
//   - Software, unattested, or unverified-blob devices fail closed and strictly
//     cap at TrustLevel 4 (Admin), even if MAX_TRUST_TIER requests 5.
//   - Revoked devices evaluate to Never (instant single-device veto without
//     rotating the root identity key).
type VerifiedDeviceAttestation struct {
	DelegationID      string
	RootPubKeyHex     string
	RootEPMCID        string
	DeviceID          string
	DeviceLabel       string
	Platform          string
	AttestationFormat string
	RevisionSeq       uint32
	Revoked           bool
	HardwareAttested  bool
	RequestedMaxTier  TrustLevel
	EffectiveMaxTier  TrustLevel
	NotBefore         time.Time
	NotAfter          time.Time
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

func verifyHardwareAttestation(rec *sdsdva.DVA, now time.Time, opts DVAVerifyOptions) bool {
	blob := rec.ATTESTATION_BLOBBytes()
	hwKey := rec.HARDWARE_P256_PUBKEYBytes()
	nonce := rec.ATTESTATION_NONCEBytes()
	if len(blob) == 0 || len(hwKey) != 65 || hwKey[0] != 0x04 || len(nonce) < 16 {
		return false
	}
	platform := sdsdva.EnumNamesdvaPlatform[rec.PLATFORM()]
	format := sdsdva.EnumNamesdvaAttestationFormat[rec.ATTESTATION_FORMAT()]

	switch {
	case platform == "APPLE_SECURE_ENCLAVE" && format == "APPLE_APP_ATTEST_CBOR":
		return verifyAppleAppAttestCBOR(blob, hwKey, nonce, now, opts.TrustedAppleRoots)
	case platform == "ANDROID_STRONGBOX" && format == "ANDROID_KEY_ATTEST_X509":
		return verifyAndroidKeyAttestX509(blob, hwKey, nonce, now, opts.TrustedAndroidRoots)
	default:
		// Unverified formats (including raw blobs without platform cert-chain
		// verification) fail closed to Tier <= 4.
		return false
	}
}

func leafMatchesP256Key(leaf *x509.Certificate, hwP256 []byte) bool {
	if leaf == nil || len(hwP256) != 65 || hwP256[0] != 0x04 {
		return false
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return false
	}
	ecdhPub, err := pub.ECDH()
	if err != nil {
		return false
	}
	return bytes.Equal(ecdhPub.Bytes(), hwP256)
}

func verifyCertChain(certs []*x509.Certificate, roots *x509.CertPool, now time.Time) bool {
	if len(certs) == 0 || roots == nil {
		return false
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	verifyOpts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	chains, err := certs[0].Verify(verifyOpts)
	return err == nil && len(chains) > 0
}

func parseDERCertChain(blob []byte) ([]*x509.Certificate, error) {
	if certs, err := x509.ParseCertificates(blob); err == nil && len(certs) > 0 {
		return certs, nil
	}
	// Also support length-prefixed [u32BE len][DER]... chains.
	var certs []*x509.Certificate
	off := 0
	for off+4 <= len(blob) {
		n := int(binary.BigEndian.Uint32(blob[off : off+4]))
		off += 4
		if n <= 0 || off+n > len(blob) {
			return nil, errors.New("invalid length-prefixed cert chain")
		}
		c, err := x509.ParseCertificate(blob[off : off+n])
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
		off += n
	}
	if off != len(blob) || len(certs) == 0 {
		return nil, errors.New("no certificates decoded")
	}
	return certs, nil
}

type androidKeyDescription struct {
	AttestationVersion       int
	AttestationSecurityLevel asn1.Enumerated
	KeymasterVersion         int
	KeymasterSecurityLevel   asn1.Enumerated
	AttestationChallenge     []byte
	UniqueID                 []byte
	SoftwareEnforced         asn1.RawValue
	TeeEnforced              asn1.RawValue
}

func verifyAndroidKeyAttestX509(blob, hwP256, nonce []byte, now time.Time, roots *x509.CertPool) bool {
	if roots == nil {
		return false
	}
	certs, err := parseDERCertChain(blob)
	if err != nil || len(certs) == 0 {
		return false
	}
	if !verifyCertChain(certs, roots, now) {
		return false
	}
	leaf := certs[0]
	if !leafMatchesP256Key(leaf, hwP256) {
		return false
	}
	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(oidAndroidKeyAttestation) {
			continue
		}
		var desc androidKeyDescription
		if rest, err := asn1.Unmarshal(ext.Value, &desc); err != nil || len(rest) != 0 {
			return false
		}
		// Android Key Attestation security level 2 == StrongBox.
		if desc.AttestationSecurityLevel != 2 || desc.KeymasterSecurityLevel != 2 {
			return false
		}
		return bytes.Equal(desc.AttestationChallenge, nonce)
	}
	return false
}

func verifyAppleAppAttestCBOR(blob, hwP256, nonce []byte, now time.Time, roots *x509.CertPool) bool {
	if roots == nil {
		return false
	}
	fmtStr, authData, x5cRaw, err := decodeAppleAppAttestCBOR(blob)
	if err != nil || fmtStr != "apple-appattest" || len(authData) < 37 || len(x5cRaw) == 0 {
		return false
	}
	certs := make([]*x509.Certificate, 0, len(x5cRaw))
	for _, rawCert := range x5cRaw {
		c, err := x509.ParseCertificate(rawCert)
		if err != nil {
			return false
		}
		certs = append(certs, c)
	}
	if !verifyCertChain(certs, roots, now) {
		return false
	}
	leaf := certs[0]
	if !leafMatchesP256Key(leaf, hwP256) {
		return false
	}
	clientDataHash := sha256.Sum256(nonce)
	noncePreimage := make([]byte, 0, len(authData)+len(clientDataHash))
	noncePreimage = append(noncePreimage, authData...)
	noncePreimage = append(noncePreimage, clientDataHash[:]...)
	expectedNonce := sha256.Sum256(noncePreimage)

	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(oidAppleAppAttestNonce) {
			continue
		}
		// Apple App Attest OID 1.2.840.113635.100.8.2:
		// SEQUENCE { [1] EXPLICIT OCTET STRING (32 bytes) }
		var outer asn1.RawValue
		if rest, err := asn1.Unmarshal(ext.Value, &outer); err != nil || len(rest) != 0 || outer.Class != asn1.ClassUniversal || outer.Tag != asn1.TagSequence || !outer.IsCompound {
			return false
		}
		var tagged asn1.RawValue
		if rest, err := asn1.Unmarshal(outer.Bytes, &tagged); err != nil || len(rest) != 0 || tagged.Class != asn1.ClassContextSpecific || tagged.Tag != 1 || !tagged.IsCompound {
			return false
		}
		var extNonce []byte
		if rest, err := asn1.Unmarshal(tagged.Bytes, &extNonce); err != nil || len(rest) != 0 {
			return false
		}
		return bytes.Equal(extNonce, expectedNonce[:])
	}
	return false
}

// Minimal strict CBOR reader for Apple App Attest objects:
// {"fmt": "apple-appattest", "attStmt": {"x5c": [bstr, ...]}, "authData": bstr}.
type cborReader struct {
	b   []byte
	off int
}

func (r *cborReader) readHead() (major byte, val uint64, err error) {
	if r.off >= len(r.b) {
		return 0, 0, errors.New("cbor: unexpected eof")
	}
	ib := r.b[r.off]
	r.off++
	major = ib >> 5
	ai := ib & 0x1f
	switch {
	case ai < 24:
		return major, uint64(ai), nil
	case ai == 24:
		if r.off+1 > len(r.b) {
			return 0, 0, errors.New("cbor: truncated u8")
		}
		v := uint64(r.b[r.off])
		r.off++
		return major, v, nil
	case ai == 25:
		if r.off+2 > len(r.b) {
			return 0, 0, errors.New("cbor: truncated u16")
		}
		v := uint64(binary.BigEndian.Uint16(r.b[r.off : r.off+2]))
		r.off += 2
		return major, v, nil
	case ai == 26:
		if r.off+4 > len(r.b) {
			return 0, 0, errors.New("cbor: truncated u32")
		}
		v := uint64(binary.BigEndian.Uint32(r.b[r.off : r.off+4]))
		r.off += 4
		return major, v, nil
	case ai == 27:
		if r.off+8 > len(r.b) {
			return 0, 0, errors.New("cbor: truncated u64")
		}
		v := binary.BigEndian.Uint64(r.b[r.off : r.off+8])
		r.off += 8
		return major, v, nil
	default:
		return 0, 0, errors.New("cbor: indefinite/unsupported length")
	}
}

func (r *cborReader) readBytes(expectedMajor byte) ([]byte, error) {
	major, n, err := r.readHead()
	if err != nil {
		return nil, err
	}
	if major != expectedMajor || n > uint64(len(r.b)-r.off) {
		return nil, errors.New("cbor: unexpected type or length")
	}
	out := r.b[r.off : r.off+int(n)]
	r.off += int(n)
	return out, nil
}

func (r *cborReader) skip(depth int) error {
	if depth > 16 {
		return errors.New("cbor: nesting too deep")
	}
	major, n, err := r.readHead()
	if err != nil {
		return err
	}
	switch major {
	case 0, 1, 7:
		return nil
	case 2, 3:
		if n > uint64(len(r.b)-r.off) {
			return errors.New("cbor: length out of bounds")
		}
		r.off += int(n)
		return nil
	case 4:
		for i := uint64(0); i < n; i++ {
			if err := r.skip(depth + 1); err != nil {
				return err
			}
		}
		return nil
	case 5:
		for i := uint64(0); i < n; i++ {
			if err := r.skip(depth + 1); err != nil {
				return err
			}
			if err := r.skip(depth + 1); err != nil {
				return err
			}
		}
		return nil
	case 6:
		return r.skip(depth + 1)
	default:
		return errors.New("cbor: unknown major type")
	}
}

func decodeAppleAppAttestCBOR(blob []byte) (fmtStr string, authData []byte, x5c [][]byte, err error) {
	r := &cborReader{b: blob}
	major, mapLen, err := r.readHead()
	if err != nil || major != 5 || mapLen > 16 {
		return "", nil, nil, errors.New("cbor: expected top-level map")
	}
	for i := uint64(0); i < mapLen; i++ {
		kb, err := r.readBytes(3)
		if err != nil {
			return "", nil, nil, err
		}
		switch string(kb) {
		case "fmt":
			vb, err := r.readBytes(3)
			if err != nil {
				return "", nil, nil, err
			}
			fmtStr = string(vb)
		case "authData":
			vb, err := r.readBytes(2)
			if err != nil {
				return "", nil, nil, err
			}
			authData = append([]byte(nil), vb...)
		case "attStmt":
			sm, sn, err := r.readHead()
			if err != nil || sm != 5 || sn > 16 {
				return "", nil, nil, errors.New("cbor: expected attStmt map")
			}
			for j := uint64(0); j < sn; j++ {
				skb, err := r.readBytes(3)
				if err != nil {
					return "", nil, nil, err
				}
				if string(skb) == "x5c" {
					am, an, err := r.readHead()
					if err != nil || am != 4 || an == 0 || an > 8 {
						return "", nil, nil, errors.New("cbor: invalid x5c array")
					}
					x5c = make([][]byte, 0, an)
					for k := uint64(0); k < an; k++ {
						cb, err := r.readBytes(2)
						if err != nil {
							return "", nil, nil, err
						}
						x5c = append(x5c, append([]byte(nil), cb...))
					}
				} else {
					if err := r.skip(1); err != nil {
						return "", nil, nil, err
					}
				}
			}
		default:
			if err := r.skip(1); err != nil {
				return "", nil, nil, err
			}
		}
	}
	return fmtStr, authData, x5c, nil
}

// VerifyDVA parses and cryptographically verifies a canonical SDS $DVA
// FlatBuffer (size-prefixed or unprefixed) at reference time `now`.
// Without explicit trusted hardware root CAs (see VerifyDVAWithOptions),
// hardware attestation fails closed to EffectiveMaxTier <= Admin (Tier 4).
func VerifyDVA(raw []byte, now time.Time) (*VerifiedDeviceAttestation, error) {
	return VerifyDVAWithOptions(raw, now, DVAVerifyOptions{})
}

// VerifyDVAWithOptions verifies a canonical SDS $DVA FlatBuffer against
// explicit hardware attestation trust anchors.
func VerifyDVAWithOptions(raw []byte, now time.Time, opts DVAVerifyOptions) (out *VerifiedDeviceAttestation, err error) {
	defer func() {
		if r := recover(); r != nil {
			out = nil
			err = fmt.Errorf("%w: invalid FlatBuffer table: %v", ErrDVAMalformed, r)
		}
	}()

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
	hwAttested := verifyHardwareAttestation(rec, now, opts)
	var effective TrustLevel
	switch {
	case revoked:
		effective = Never
	case hwAttested:
		effective = requested
	default:
		// Owner ruling 2026-12-20 & Phase 0 security gate (#3370): software or
		// unverified attestation keys strictly cap at Tier <= 4.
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
// to peerID in the registry. Strictly monotonic REVISION_SEQ per DEVICE_ID
// prevents revocation rollback (equal-seq non-revoked certificates can never
// overwrite a revoked certificate).
func (r *Registry) ApplyDeviceAttestation(peerID peer.ID, raw []byte, now time.Time) (*VerifiedDeviceAttestation, error) {
	return r.ApplyDeviceAttestationWithOptions(peerID, raw, now, DVAVerifyOptions{})
}

// ApplyDeviceAttestationWithOptions verifies a canonical SDS $DVA FlatBuffer
// using explicit hardware attestation trust anchors and binds it to peerID.
func (r *Registry) ApplyDeviceAttestationWithOptions(peerID peer.ID, raw []byte, now time.Time, opts DVAVerifyOptions) (*VerifiedDeviceAttestation, error) {
	if peerID == "" {
		return nil, ErrInvalidPeerID
	}
	att, err := VerifyDVAWithOptions(raw, now, opts)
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
	if prevSeq, ok := r.deviceRevisions[att.DeviceID]; ok {
		if att.RevisionSeq < prevSeq {
			return nil, fmt.Errorf("%w: got %d < recorded %d", ErrDVAStaleRevision, att.RevisionSeq, prevSeq)
		}
		if att.RevisionSeq == prevSeq {
			prevAtt := r.deviceAttestations[peerID]
			// Revocation may break an equal-seq tie against an active record,
			// but an equal-seq non-revoked record may NEVER overwrite an
			// existing record (prevents equal-seq un-revocation).
			if !att.Revoked || (prevAtt != nil && prevAtt.Revoked) {
				return nil, fmt.Errorf("%w: equal revision %d cannot supersede recorded state", ErrDVAStaleRevision, att.RevisionSeq)
			}
		}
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
