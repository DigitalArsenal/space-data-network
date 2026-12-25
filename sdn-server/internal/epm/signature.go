package epm

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

var (
	ErrEmptyEPMData             = errors.New("empty EPM data")
	ErrInvalidEPMData           = errors.New("invalid EPM data")
	ErrMissingEPMSignature      = errors.New("missing EPM signature")
	ErrInvalidEPMSignature      = errors.New("invalid EPM signature")
	ErrEPMRevoked               = errors.New("EPM is revoked")
	ErrEPMExpired               = errors.New("EPM is expired")
	ErrTransportBindingMismatch = errors.New("EPM PeerID does not match any classical transport key in EPM.KEYS")
	ErrTransportBindingInvalid  = errors.New("EPM TRANSPORT_BINDING_SIGNATURE missing or invalid")
)

const transportBindingDomain = "SDN-EPM-TRANSPORT-BINDING-V1\x00"

// IsSealedEPM reports whether bytes are an encrypted $EPM's.
func IsSealedEPM(epmData []byte) bool {
	bare := sds.BareRecord(epmData)
	return len(bare) >= 8 && string(bare[4:8]) == "#EPM"
}

// VerifiedPeerEPM summarizes a cryptographically verified peer $EPM record.
type VerifiedPeerEPM struct {
	PeerID                peer.ID
	CID                   string
	SigningAlgorithm      string
	SigningPublicKeyHex   string
	TransportAlgorithm    string
	TransportPublicKeyHex string
	RevisionSeq           uint64
	ExpiresAtMs           uint64
}

// TransportBindingPreimage computes the domain-separated payload signed by a
// node's classical libp2p transport PeerID key (Ed25519 or Secp256k1) to bind
// its PeerID to a distinct root identity signing key (e.g., ML-DSA-65).
func TransportBindingPreimage(
	peerID string,
	transportAlg string,
	transportPubHex string,
	identityAlg string,
	identityPubHex string,
	revisionSeq uint64,
) []byte {
	var buf bytes.Buffer
	buf.WriteString(transportBindingDomain)
	buf.WriteString(strings.TrimSpace(peerID))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(transportAlg)))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(transportPubHex)))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(identityAlg)))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(identityPubHex)))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(revisionSeq, 10))
	return buf.Bytes()
}

// SignTransportBinding signs the dual-binding preimage with the classical
// libp2p transport private key (Ed25519 or Secp256k1).
func SignTransportBinding(
	transportPriv libp2pcrypto.PrivKey,
	peerID peer.ID,
	identityAlg string,
	identityPubHex string,
	revisionSeq uint64,
) ([]byte, error) {
	if transportPriv == nil || peerID == "" {
		return nil, errors.New("transport key and peer ID are required")
	}
	derivedID, err := peer.IDFromPrivateKey(transportPriv)
	if err != nil || derivedID != peerID {
		return nil, ErrTransportBindingMismatch
	}
	transportAlg, transportPubHex, err := classicalTransportKeyDescriptor(transportPriv.GetPublic())
	if err != nil {
		return nil, err
	}
	preimage := TransportBindingPreimage(peerID.String(), transportAlg, transportPubHex, identityAlg, identityPubHex, revisionSeq)
	return transportPriv.Sign(preimage)
}

func classicalTransportKeyDescriptor(pub libp2pcrypto.PubKey) (string, string, error) {
	if pub == nil {
		return "", "", errors.New("missing transport public key")
	}
	raw, err := pub.Raw()
	if err != nil || len(raw) == 0 {
		return "", "", fmt.Errorf("export transport public key: %w", err)
	}
	switch pub.Type() {
	case libp2pcrypto.Ed25519:
		return "ed25519", hex.EncodeToString(raw), nil
	case libp2pcrypto.Secp256k1:
		return "secp256k1", hex.EncodeToString(raw), nil
	default:
		return "", "", fmt.Errorf("unsupported libp2p transport key type %v", pub.Type())
	}
}

func peerIDFromClassicalKey(alg string, rawPub []byte) (peer.ID, libp2pcrypto.PubKey, bool) {
	switch strings.ToLower(strings.TrimSpace(alg)) {
	case "", "ed25519":
		if len(rawPub) != ed25519.PublicKeySize {
			return "", nil, false
		}
		pub, err := libp2pcrypto.UnmarshalEd25519PublicKey(rawPub)
		if err != nil {
			return "", nil, false
		}
		pid, err := peer.IDFromPublicKey(pub)
		if err != nil {
			return "", nil, false
		}
		return pid, pub, true
	case "secp256k1":
		if len(rawPub) != secp256k1.PubKeyBytesLenCompressed && len(rawPub) != secp256k1.PubKeyBytesLenUncompressed {
			return "", nil, false
		}
		parsed, err := secp256k1.ParsePubKey(rawPub)
		if err != nil {
			return "", nil, false
		}
		pub, err := libp2pcrypto.UnmarshalSecp256k1PublicKey(parsed.SerializeCompressed())
		if err != nil {
			return "", nil, false
		}
		pid, err := peer.IDFromPublicKey(pub)
		if err != nil {
			return "", nil, false
		}
		return pid, pub, true
	default:
		return "", nil, false
	}
}

// VerifyPeerEPM validates buffer safety, revocation, expiry, outer EPM
// signature, and cryptographic dual-binding between the claimed libp2p PeerID
// and the outer signing key (T-03).
func VerifyPeerEPM(epmData []byte, expectedPeerID peer.ID, now time.Time) (*VerifiedPeerEPM, error) {
	epmRecord, signature, payload, err := verifyEPMSignaturePrep(epmData)
	if err != nil {
		return nil, err
	}
	if epmRecord.REVOKED() {
		return nil, ErrEPMRevoked
	}
	if !now.IsZero() && epmRecord.EXPIRES_AT_MS() > 0 && uint64(now.UnixMilli()) > epmRecord.EXPIRES_AT_MS() {
		return nil, ErrEPMExpired
	}
	outerAlg, outerPubBytes, ok := verifyEPMSignatureAgainstKeysWithMatch(epmRecord, payload, signature)
	if !ok {
		return nil, ErrInvalidEPMSignature
	}
	outerPubHex := hex.EncodeToString(outerPubBytes)

	epmPeerStr, peerErr := PeerIDFromEPM(epmData)
	if peerErr != nil || strings.TrimSpace(epmPeerStr) == "" {
		return nil, errors.New("EPM missing required peer ID in MULTIFORMAT_ADDRESS")
	}
	claimedPeerID, err := peer.Decode(epmPeerStr)
	if err != nil {
		return nil, fmt.Errorf("invalid peer ID %q in EPM: %w", epmPeerStr, err)
	}
	if expectedPeerID != "" && claimedPeerID != expectedPeerID {
		return nil, fmt.Errorf("EPM advertises peer %s, expected %s", claimedPeerID, expectedPeerID)
	}

	var (
		matchedTransportPub libp2pcrypto.PubKey
		matchedTransportAlg string
		matchedTransportRaw []byte
		matchedExplicitRole bool
	)
	key := new(EPM.CryptoKey)
	for i := 0; i < epmRecord.KEYSLength(); i++ {
		if !epmRecord.KEYS(key, i) {
			continue
		}
		rawPub, decErr := decodeHexString(string(key.PUBLIC_KEY()))
		if decErr != nil || len(rawPub) == 0 {
			continue
		}
		keyAlg := strings.ToLower(strings.TrimSpace(string(key.ALGORITHM())))
		if keyAlg == "" {
			keyAlg = "ed25519"
		}
		pid, lpPub, ok := peerIDFromClassicalKey(keyAlg, rawPub)
		if !ok || pid != claimedPeerID {
			continue
		}
		isTransportRole := key.KEY_ROLE() == EPM.EnumValuesepmKeyRole["TRANSPORT_PEER_ID"]
		if matchedTransportPub == nil || (isTransportRole && !matchedExplicitRole) {
			matchedTransportPub = lpPub
			matchedTransportAlg = keyAlg
			matchedTransportRaw = rawPub
			matchedExplicitRole = isTransportRole
		}
	}
	if matchedTransportPub == nil {
		return nil, ErrTransportBindingMismatch
	}

	sameAsOuter := strings.EqualFold(outerAlg, matchedTransportAlg) && bytes.Equal(outerPubBytes, matchedTransportRaw)
	if !sameAsOuter {
		bindingSig := epmRecord.TRANSPORT_BINDING_SIGNATUREBytes()
		if len(bindingSig) == 0 {
			return nil, ErrTransportBindingInvalid
		}
		transportPubHex := hex.EncodeToString(matchedTransportRaw)
		bindingPreimage := TransportBindingPreimage(
			claimedPeerID.String(),
			matchedTransportAlg,
			transportPubHex,
			outerAlg,
			outerPubHex,
			epmRecord.REVISION_SEQ(),
		)
		valid, verifyErr := matchedTransportPub.Verify(bindingPreimage, bindingSig)
		if verifyErr != nil || !valid {
			return nil, ErrTransportBindingInvalid
		}
	}

	epmCID, cidErr := ComputeEPMCID(epmData)
	if cidErr != nil {
		return nil, cidErr
	}
	return &VerifiedPeerEPM{
		PeerID:                claimedPeerID,
		CID:                   epmCID,
		SigningAlgorithm:      outerAlg,
		SigningPublicKeyHex:   outerPubHex,
		TransportAlgorithm:    matchedTransportAlg,
		TransportPublicKeyHex: hex.EncodeToString(matchedTransportRaw),
		RevisionSeq:           epmRecord.REVISION_SEQ(),
		ExpiresAtMs:           epmRecord.EXPIRES_AT_MS(),
	}, nil
}

// VerifyEPMSignature verifies the embedded EPM signature against the canonical
// EPM payload. The signature field itself is excluded; the signature timestamp
// is included so it cannot be altered without invalidating the signature.
//
// This is the WIRE verifier: it accepts a signature produced by ANY signing key
// carried in the record's KEYS vector. Chain verification bound to a card's
// sign-alias key (§21) must use VerifyEPMSignatureBindingKey instead — there the
// record's SIGNATURE has to verify against the FIRST signing key, the one the
// vCard advertises as the sign@ alias.
func VerifyEPMSignature(epmData []byte) error {
	epmRecord, signature, payload, err := verifyEPMSignaturePrep(epmData)
	if err != nil {
		return err
	}
	if verifyEPMSignatureAgainstKeys(epmRecord, payload, signature) {
		return nil
	}
	return ErrInvalidEPMSignature
}

// VerifyEPMSignatureBindingKey verifies the embedded EPM signature against
// EXACTLY the card's sign-alias key (§21). signAliasKey is the raw public key
// bytes carried on the vCard sign@ alias — the base64url literal decoded.
//
// The sign alias is emitted from the FIRST signing key's PUBLIC_KEY
// (appleIdentityEntriesFromEPM, one-row invariant), so binding enforces:
//  1. the record's first signing key IS signAliasKey (card and record
//     advertise the same key), and
//  2. SIGNATURE verifies against that key.
//
// A signature produced by any OTHER signing key in the record — even a key that
// would verify on its own — is rejected. This closes the loophole where a
// record could carry the legitimate key first and an attacker's signing key
// second and still pass chain verification.
func VerifyEPMSignatureBindingKey(epmData []byte, signAliasKey []byte) error {
	epmRecord, signature, payload, err := verifyEPMSignaturePrep(epmData)
	if err != nil {
		return err
	}
	if len(signAliasKey) == 0 {
		return ErrInvalidEPMSignature
	}
	if verifyEPMSignatureAgainstSignAlias(epmRecord, payload, signature, signAliasKey) {
		return nil
	}
	return ErrInvalidEPMSignature
}

// VerifyDetachedSignature verifies a detached signature against any Signing
// key carried by an already-held EPM. Callers that use the EPM as an identity
// binding must first verify the EPM's own signature and peer ID; this helper
// deliberately does only the detached-signature operation so it is reusable by
// SDS records such as TRE.
func VerifyDetachedSignature(epmData, payload, signature []byte) error {
	if len(epmData) == 0 {
		return ErrEmptyEPMData
	}
	if VerifyEPMBuffer(epmData) != nil {
		return ErrInvalidEPMData
	}
	if len(payload) == 0 || len(signature) == 0 {
		return ErrInvalidEPMSignature
	}
	record := sds.ReadEPM(epmData)
	if verifyEPMSignatureAgainstKeys(record, payload, signature) {
		return nil
	}
	return ErrInvalidEPMSignature
}

// verifyAnnouncementSignature verifies the signature on an EPM's announcement
// against the signing keys the EPM lists. The announcement names its algorithm
// itself: it is signed with the node's classical key, the EPM with its
// post-quantum one.
func verifyAnnouncementSignature(epmData []byte, algorithm string, payload, signature []byte) error {
	record, key := sds.ReadEPM(epmData), new(EPM.CryptoKey)
	for i := 0; i < record.KEYSLength(); i++ {
		if !record.KEYS(key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning {
			continue
		}
		pub, err := decodeHexString(string(key.PUBLIC_KEY()))
		if err != nil {
			continue
		}
		keyAlgorithm := strings.TrimSpace(string(key.ALGORITHM()))
		if keyAlgorithm == "" {
			keyAlgorithm = "ed25519"
		}
		if strings.EqualFold(keyAlgorithm, algorithm) && verifySignatureForKey(pub, keyAlgorithm, payload, signature) {
			return nil
		}
	}
	return ErrInvalidEPMSignature
}

// verifyEPMSignaturePrep loads and validates an EPM buffer, returning the parsed
// record, its decoded SIGNATURE bytes, and the canonical signing payload. An
// encrypted record is signed as a whole, in its trailer, by the key it names.
func verifyEPMSignaturePrep(epmData []byte) (*EPM.EPM, []byte, []byte, error) {
	if len(epmData) == 0 {
		return nil, nil, nil, ErrEmptyEPMData
	}
	if VerifyEPMBuffer(epmData) != nil {
		return nil, nil, nil, ErrInvalidEPMData
	}

	epmRecord := sds.ReadEPM(epmData)
	if IsSealedEPM(epmData) {
		sealed, err := sds.ParseSealedRecord(epmData)
		if err != nil {
			return nil, nil, nil, ErrInvalidEPMData
		}
		key := new(EPM.CryptoKey)
		for i := 0; i < epmRecord.KEYSLength(); i++ {
			if !epmRecord.KEYS(key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning {
				continue
			}
			if pub, err := decodeHexString(string(key.PUBLIC_KEY())); err == nil && sha256.Sum256(pub) == sealed.SignerKeyID {
				message, signature := sealed.Signature()
				return epmRecord, signature, message, nil
			}
		}
		return nil, nil, nil, fmt.Errorf("%w: it is signed by a key it does not list", ErrInvalidEPMSignature)
	}
	signatureHex := strings.TrimSpace(string(epmRecord.SIGNATURE()))
	if signatureHex == "" {
		return nil, nil, nil, ErrMissingEPMSignature
	}
	if epmRecord.SIGNATURE_TIMESTAMP() == 0 {
		return nil, nil, nil, fmt.Errorf("%w: missing signature timestamp", ErrMissingEPMSignature)
	}

	signature, err := decodeHexString(signatureHex)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %v", ErrInvalidEPMSignature, err)
	}
	payload, err := canonicalSigningContentFromEPM(epmRecord)
	if err != nil {
		return nil, nil, nil, err
	}
	return epmRecord, signature, payload, nil
}

// verifyEPMSignatureAgainstKeys tries each signing key in the EPM, dispatching on
// its ALGORITHM (§21: the verifier dispatches on ALGORITHM, never on
// ADDRESS_TYPE, which is an address-format tag). When EPM.SIGNATURE_ALGORITHM
// is set, only keys matching that algorithm are accepted; when absent, only
// classical ed25519 / secp256k1 keys are tried (CANONICAL_SERIALIZATION §6).
func verifyEPMSignatureAgainstKeys(epmRecord *EPM.EPM, payload, signature []byte) bool {
	_, _, ok := verifyEPMSignatureAgainstKeysWithMatch(epmRecord, payload, signature)
	return ok
}

func verifyEPMSignatureAgainstKeysWithMatch(epmRecord *EPM.EPM, payload, signature []byte) (string, []byte, bool) {
	declaredAlg := strings.ToLower(strings.TrimSpace(string(epmRecord.SIGNATURE_ALGORITHM())))
	key := new(EPM.CryptoKey)
	for i := 0; i < epmRecord.KEYSLength(); i++ {
		if !epmRecord.KEYS(key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning {
			continue
		}
		pub, err := decodeHexString(string(key.PUBLIC_KEY()))
		if err != nil {
			continue
		}
		keyAlg := strings.ToLower(strings.TrimSpace(string(key.ALGORITHM())))
		effectiveKeyAlg := keyAlg
		if effectiveKeyAlg == "" {
			effectiveKeyAlg = "ed25519"
		}
		if declaredAlg != "" {
			if effectiveKeyAlg != declaredAlg {
				continue
			}
		} else if keyAlg == "ml-dsa-65" || keyAlg == "ml-dsa-87" || keyAlg == "slh-dsa-sha2-256s" {
			// CANONICAL_SERIALIZATION §6: absent SIGNATURE_ALGORITHM never tries PQ.
			continue
		}
		if verifySignatureForKey(pub, keyAlg, payload, signature) {
			return effectiveKeyAlg, pub, true
		}
	}
	return "", nil, false
}

// verifyEPMSignatureAgainstSignAlias verifies SIGNATURE against EXACTLY the
// card's sign-alias key. The record's FIRST signing key is the sign alias
// (appleIdentityEntriesFromEPM emits the first signing key as the one-row sign@
// alias); if that key is not signAliasKey, or SIGNATURE does not verify against
// it, verification fails — no other signing key in the record is ever tried.
func verifyEPMSignatureAgainstSignAlias(epmRecord *EPM.EPM, payload, signature, signAliasKey []byte) bool {
	declaredAlg := strings.ToLower(strings.TrimSpace(string(epmRecord.SIGNATURE_ALGORITHM())))
	key := new(EPM.CryptoKey)
	for i := 0; i < epmRecord.KEYSLength(); i++ {
		if !epmRecord.KEYS(key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning {
			continue
		}
		pub, err := decodeHexString(string(key.PUBLIC_KEY()))
		if err != nil {
			return false
		}
		if !bytes.Equal(pub, signAliasKey) {
			return false
		}
		keyAlg := strings.ToLower(strings.TrimSpace(string(key.ALGORITHM())))
		if declaredAlg != "" {
			effectiveKeyAlg := keyAlg
			if effectiveKeyAlg == "" {
				effectiveKeyAlg = "ed25519"
			}
			if effectiveKeyAlg != declaredAlg {
				return false
			}
		} else if keyAlg == "ml-dsa-65" || keyAlg == "ml-dsa-87" || keyAlg == "slh-dsa-sha2-256s" {
			return false
		}
		return verifySignatureForKey(pub, keyAlg, payload, signature)
	}
	return false
}

// verifySignatureForKey verifies SIGNATURE against a single public key of the
// given ALGORITHM (§21: dispatch on ALGORITHM, never on ADDRESS_TYPE). ed25519
// (empty or "ed25519") is the default fast path; secp256k1 keys verify as
// ECDSA-DER over sha256(payload).
func verifySignatureForKey(pub []byte, algorithm string, payload, signature []byte) bool {
	switch strings.ToLower(strings.TrimSpace(algorithm)) {
	case "ml-dsa-65", "ml-dsa-87":
		// #1629: pure ML-DSA; the key size selects the parameter set.
		alg, err := pqcrypto.MLDSAVerify(pub, payload, signature)
		return err == nil && strings.EqualFold(alg, algorithm)
	case "", "ed25519":
		return len(pub) == ed25519.PublicKeySize && len(signature) == ed25519.SignatureSize &&
			ed25519.Verify(ed25519.PublicKey(pub), payload, signature)
	case "secp256k1":
		pk, err := secp256k1.ParsePubKey(pub)
		if err != nil {
			return false
		}
		sig, err := ecdsa.ParseDERSignature(signature)
		if err != nil {
			return false
		}
		digest := sha256.Sum256(payload)
		return sig.Verify(digest[:], pk)
	}
	return false
}

// EPMSigningPayload returns the deterministic payload covered by the embedded
// EPM signature.
func EPMSigningPayload(epmData []byte) ([]byte, error) {
	if len(epmData) == 0 {
		return nil, ErrEmptyEPMData
	}
	if VerifyEPMBuffer(epmData) != nil || !EPM.SizePrefixedEPMBufferHasIdentifier(epmData) {
		return nil, ErrInvalidEPMData
	}
	return canonicalSigningContentFromEPM(EPM.GetSizePrefixedRootAsEPM(epmData, 0))
}

func canonicalSigningContentFromEPM(epmRecord *EPM.EPM) ([]byte, error) {
	if epmRecord == nil {
		return nil, ErrInvalidEPMData
	}
	content := make(map[string]interface{})

	addBytesString(content, "DN", epmRecord.DN())
	addBytesString(content, "LEGAL_NAME", epmRecord.LEGAL_NAME())
	addBytesString(content, "FAMILY_NAME", epmRecord.FAMILY_NAME())
	addBytesString(content, "GIVEN_NAME", epmRecord.GIVEN_NAME())
	addBytesString(content, "ADDITIONAL_NAME", epmRecord.ADDITIONAL_NAME())
	addBytesString(content, "HONORIFIC_PREFIX", epmRecord.HONORIFIC_PREFIX())
	addBytesString(content, "HONORIFIC_SUFFIX", epmRecord.HONORIFIC_SUFFIX())
	addBytesString(content, "JOB_TITLE", epmRecord.JOB_TITLE())
	addBytesString(content, "OCCUPATION", epmRecord.OCCUPATION())
	addBytesString(content, "EMAIL", epmRecord.EMAIL())
	addBytesString(content, "TELEPHONE", epmRecord.TELEPHONE())
	// SDS 1.239.0 annex rule 7: the photo is signed like the name it pictures.
	addBytesString(content, "PHOTO", epmRecord.PHOTO())

	addr := new(EPM.Address)
	if epmRecord.ADDRESS(addr) != nil {
		address := make(map[string]interface{})
		addBytesString(address, "COUNTRY", addr.COUNTRY())
		addBytesString(address, "REGION", addr.REGION())
		addBytesString(address, "LOCALITY", addr.LOCALITY())
		addBytesString(address, "POSTAL_CODE", addr.POSTAL_CODE())
		addBytesString(address, "STREET", addr.STREET())
		addBytesString(address, "POST_OFFICE_BOX_NUMBER", addr.POST_OFFICE_BOX_NUMBER())
		if len(address) > 0 {
			content["ADDRESS"] = address
		}
	}

	if n := epmRecord.ALTERNATE_NAMESLength(); n > 0 {
		values := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if value := strings.TrimSpace(string(epmRecord.ALTERNATE_NAMES(i))); value != "" {
				values = append(values, value)
			}
		}
		if len(values) > 0 {
			content["ALTERNATE_NAMES"] = values
		}
	}

	key := new(EPM.CryptoKey)
	if n := epmRecord.KEYSLength(); n > 0 {
		keys := make([]map[string]interface{}, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.KEYS(key, i) {
				continue
			}
			entry := make(map[string]interface{})
			addBytesString(entry, "PUBLIC_KEY", key.PUBLIC_KEY())
			addBytesString(entry, "XPUB", key.XPUB())
			addBytesString(entry, "ADDRESS_TYPE", key.ADDRESS_TYPE())
			addBytesString(entry, "KEY_ADDRESS", key.KEY_ADDRESS())
			// §21 / canonical-serialization annex rule 6: KEY_PATH, ALGORITHM
			// and ENCODING participate in the JCS preimage. They were absent
			// here, which would have made post-flip records carrying
			// ALGORITHM fail Go-side verification (Themis finding). Under §21
			// published records carry no XPUB/KEY_ADDRESS/KEY_PATH, so
			// addBytesString's empty-skip omits them naturally; pre-flip
			// records that DO carry them still verify (annex §3: verification
			// is over stored order).
			addBytesString(entry, "KEY_PATH", key.KEY_PATH())
			addBytesString(entry, "ALGORITHM", key.ALGORITHM())
			addBytesString(entry, "ENCODING", key.ENCODING())
			switch key.KEY_TYPE() {
			case EPM.KeyTypeSigning:
				entry["KEY_TYPE"] = "Signing"
			case EPM.KeyTypeEncryption:
				entry["KEY_TYPE"] = "Encryption"
			}
			if role := key.KEY_ROLE(); role != EPM.EnumValuesepmKeyRole["UNSPECIFIED"] {
				roleName, ok := EPM.EnumNamesepmKeyRole[role]
				if !ok || roleName == "" {
					return nil, fmt.Errorf("%w: unknown CryptoKey KEY_ROLE %d", ErrInvalidEPMData, role)
				}
				entry["KEY_ROLE"] = roleName
			}
			if len(entry) > 0 {
				keys = append(keys, entry)
			}
		}
		if len(keys) > 0 {
			content["KEYS"] = keys
		}
	}

	if n := epmRecord.MULTIFORMAT_ADDRESSLength(); n > 0 {
		addresses := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if value := strings.TrimSpace(string(epmRecord.MULTIFORMAT_ADDRESS(i))); value != "" {
				addresses = append(addresses, value)
			}
		}
		if len(addresses) > 0 {
			content["MULTIFORMAT_ADDRESS"] = addresses
		}
	}

	entityTypeName, ok := EPM.EnumNamesEntityType[epmRecord.ENTITY_TYPE()]
	if !ok || entityTypeName == "" {
		return nil, fmt.Errorf("%w: unknown ENTITY_TYPE %d", ErrInvalidEPMData, epmRecord.ENTITY_TYPE())
	}
	content["ENTITY_TYPE"] = entityTypeName
	addBytesString(content, "SIGNATURE_ALGORITHM", epmRecord.SIGNATURE_ALGORITHM())
	if ts := epmRecord.SIGNATURE_TIMESTAMP(); ts != 0 {
		content["SIGNATURE_TIMESTAMP"] = ts
	}

	proof := new(EPM.ChainProof)
	if n := epmRecord.CHAIN_PROOFSLength(); n > 0 {
		proofs := make([]map[string]interface{}, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.CHAIN_PROOFS(proof, i) {
				continue
			}
			entry := make(map[string]interface{})
			addBytesString(entry, "CHAIN", proof.CHAIN())
			addBytesString(entry, "ADDRESS", proof.ADDRESS())
			addBytesString(entry, "PUBLIC_KEY", proof.PUBLIC_KEY())
			addBytesString(entry, "KEY_PATH", proof.KEY_PATH())
			addBytesString(entry, "SIGNATURE", proof.SIGNATURE())
			addBytesString(entry, "SIGNED_PAYLOAD", proof.SIGNED_PAYLOAD())
			addBytesString(entry, "ALGORITHM", proof.ALGORITHM())
			addBytesString(entry, "ENCODING", proof.ENCODING())
			if len(entry) > 0 {
				proofs = append(proofs, entry)
			}
		}
		if len(proofs) > 0 {
			content["CHAIN_PROOFS"] = proofs
		}
	}

	domainProof := new(EPM.DomainProof)
	if n := epmRecord.DOMAIN_PROOFSLength(); n > 0 {
		dproofs := make([]map[string]interface{}, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.DOMAIN_PROOFS(domainProof, i) {
				continue
			}
			entry := make(map[string]interface{})
			if dn := domainProof.DOMAINSLength(); dn > 0 {
				domains := make([]string, 0, dn)
				for j := 0; j < dn; j++ {
					if v := strings.TrimSpace(string(domainProof.DOMAINS(j))); v != "" {
						domains = append(domains, v)
					}
				}
				if len(domains) > 0 {
					entry["DOMAINS"] = domains
				}
			}
			addBytesString(entry, "PUBLIC_KEY", domainProof.PUBLIC_KEY())
			addBytesString(entry, "KEY_PATH", domainProof.KEY_PATH())
			addBytesString(entry, "SIGNATURE", domainProof.SIGNATURE())
			addBytesString(entry, "SIGNED_PAYLOAD", domainProof.SIGNED_PAYLOAD())
			addBytesString(entry, "ALGORITHM", domainProof.ALGORITHM())
			addBytesString(entry, "ENCODING", domainProof.ENCODING())
			if len(entry) > 0 {
				dproofs = append(dproofs, entry)
			}
		}
		if len(dproofs) > 0 {
			content["DOMAIN_PROOFS"] = dproofs
		}
	}

	// EPM v1.0.13 organization fields: include whenever present so relays
	// cannot tamper with organization identity, status, roles, contacts,
	// external identifiers, or logo provenance under a valid signature.
	addBytesString(content, "ORGANIZATION_ID", epmRecord.ORGANIZATION_ID())
	addBytesString(content, "PARENT_ORGANIZATION_ID", epmRecord.PARENT_ORGANIZATION_ID())
	if status := epmRecord.ORGANIZATION_STATUS(); status != 0 {
		statusName, ok := EPM.EnumNamesepmOrganizationStatus[status]
		if !ok || statusName == "" {
			return nil, fmt.Errorf("%w: unknown ORGANIZATION_STATUS %d", ErrInvalidEPMData, status)
		}
		content["ORGANIZATION_STATUS"] = statusName
	}
	if n := epmRecord.ORGANIZATION_ROLESLength(); n > 0 {
		roles := make([]string, 0, n)
		for i := 0; i < n; i++ {
			r := epmRecord.ORGANIZATION_ROLES(i)
			roleName, ok := EPM.EnumNamesepmOrganizationRole[r]
			if !ok || roleName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_ROLE %d", ErrInvalidEPMData, r)
			}
			roles = append(roles, roleName)
		}
		if len(roles) > 0 {
			content["ORGANIZATION_ROLES"] = roles
		}
	}
	addBytesString(content, "WEBSITE", epmRecord.WEBSITE())

	cp := new(EPM.EPMContactPoint)
	if n := epmRecord.CONTACT_POINTSLength(); n > 0 {
		cps := make([]map[string]interface{}, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.CONTACT_POINTS(cp, i) {
				continue
			}
			entry := make(map[string]interface{})
			if kind := cp.KIND(); kind != 0 {
				kindName, ok := EPM.EnumNamesepmContactKind[kind]
				if !ok || kindName == "" {
					return nil, fmt.Errorf("%w: unknown CONTACT_POINT KIND %d", ErrInvalidEPMData, kind)
				}
				entry["KIND"] = kindName
			}
			addBytesString(entry, "LABEL", cp.LABEL())
			addBytesString(entry, "EMAIL", cp.EMAIL())
			addBytesString(entry, "TELEPHONE", cp.TELEPHONE())
			addBytesString(entry, "URL", cp.URL())
			addBytesString(entry, "LANGUAGE", cp.LANGUAGE())
			addBytesString(entry, "SOURCE_URL", cp.SOURCE_URL())
			cpAddr := new(EPM.Address)
			if cp.ADDRESS(cpAddr) != nil {
				address := make(map[string]interface{})
				addBytesString(address, "COUNTRY", cpAddr.COUNTRY())
				addBytesString(address, "REGION", cpAddr.REGION())
				addBytesString(address, "LOCALITY", cpAddr.LOCALITY())
				addBytesString(address, "POSTAL_CODE", cpAddr.POSTAL_CODE())
				addBytesString(address, "STREET", cpAddr.STREET())
				addBytesString(address, "POST_OFFICE_BOX_NUMBER", cpAddr.POST_OFFICE_BOX_NUMBER())
				if len(address) > 0 {
					entry["ADDRESS"] = address
				}
			}
			if len(entry) > 0 {
				cps = append(cps, entry)
			}
		}
		if len(cps) > 0 {
			content["CONTACT_POINTS"] = cps
		}
	}

	extID := new(EPM.EPMExternalIdentifier)
	if n := epmRecord.EXTERNAL_IDENTIFIERSLength(); n > 0 {
		exts := make([]map[string]interface{}, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.EXTERNAL_IDENTIFIERS(extID, i) {
				continue
			}
			entry := make(map[string]interface{})
			addBytesString(entry, "REGISTRY", extID.REGISTRY())
			addBytesString(entry, "RECORD_ID", extID.RECORD_ID())
			addBytesString(entry, "URL", extID.URL())
			if len(entry) > 0 {
				exts = append(exts, entry)
			}
		}
		if len(exts) > 0 {
			content["EXTERNAL_IDENTIFIERS"] = exts
		}
	}

	logoProv := new(EPM.EPMLogoProvenance)
	if epmRecord.LOGO_PROVENANCE(logoProv) != nil {
		lp := make(map[string]interface{})
		addBytesString(lp, "SOURCE_URL", logoProv.SOURCE_URL())
		addBytesString(lp, "SOURCE_SHA256", logoProv.SOURCE_SHA256())
		addBytesString(lp, "RETRIEVED_AT", logoProv.RETRIEVED_AT())
		addBytesString(lp, "LICENSE", logoProv.LICENSE())
		addBytesString(lp, "ATTRIBUTION", logoProv.ATTRIBUTION())
		addBytesString(lp, "TRADEMARK_NOTE", logoProv.TRADEMARK_NOTE())
		if len(lp) > 0 {
			content["LOGO_PROVENANCE"] = lp
		}
	}

	// EPM 1.0.14 normative annex rule 9 (#3356): omit default/zero/false/empty values
	// so pre-1.0.14 records keep byte-identical preimages.
	if seq := epmRecord.REVISION_SEQ(); seq > 0 {
		content["REVISION_SEQ"] = seq
	}
	addBytesString(content, "PREVIOUS_EPM_CID", epmRecord.PREVIOUS_EPM_CID())
	if exp := epmRecord.EXPIRES_AT_MS(); exp > 0 {
		content["EXPIRES_AT_MS"] = exp
	}
	if epmRecord.REVOKED() {
		content["REVOKED"] = true
	}
	if bindingSig := epmRecord.TRANSPORT_BINDING_SIGNATUREBytes(); len(bindingSig) > 0 {
		content["TRANSPORT_BINDING_SIGNATURE"] = strings.ToLower(hex.EncodeToString(bindingSig))
	}
	addBytesString(content, "PHOTO_CID", epmRecord.PHOTO_CID())

	// EPM 1.0.15 normative annex rule 10 (#3233): sourced organization size and
	// founding year participate in the signed JCS preimage whenever present and
	// non-default; omit empty/default values so 1.0.12–1.0.14 records keep
	// byte-identical preimages, and fail closed on unknown enum ordinals.
	orgSize := new(EPM.EPMOrganizationSize)
	if epmRecord.ORGANIZATION_SIZE(orgSize) != nil {
		osMap := make(map[string]interface{})
		if tier := orgSize.TIER(); tier != 0 {
			tierName, ok := EPM.EnumNamesepmSizeTier[tier]
			if !ok || tierName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_SIZE.TIER %d", ErrInvalidEPMData, tier)
			}
			osMap["TIER"] = tierName
		}
		if basis := orgSize.BASIS(); basis != 0 {
			basisName, ok := EPM.EnumNamesepmSizeBasis[basis]
			if !ok || basisName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_SIZE.BASIS %d", ErrInvalidEPMData, basis)
			}
			osMap["BASIS"] = basisName
		}
		if bv := orgSize.BASIS_VALUE(); bv > 0 {
			osMap["BASIS_VALUE"] = bv
		}
		addBytesString(osMap, "STATED_VALUE", orgSize.STATED_VALUE())
		addBytesString(osMap, "AS_OF", orgSize.AS_OF())
		addBytesString(osMap, "SOURCE_URL", orgSize.SOURCE_URL())
		addBytesString(osMap, "RETRIEVED_AT", orgSize.RETRIEVED_AT())
		if len(osMap) > 0 {
			content["ORGANIZATION_SIZE"] = osMap
		}
	}

	founding := new(EPM.EPMFounding)
	if epmRecord.FOUNDING(founding) != nil {
		fMap := make(map[string]interface{})
		if year := founding.YEAR(); year > 0 {
			fMap["YEAR"] = year
		}
		addBytesString(fMap, "STATED_VALUE", founding.STATED_VALUE())
		addBytesString(fMap, "SOURCE_URL", founding.SOURCE_URL())
		addBytesString(fMap, "RETRIEVED_AT", founding.RETRIEVED_AT())
		if len(fMap) > 0 {
			content["FOUNDING"] = fMap
		}
	}

	return marshalEPMSigningContent(content)
}

// marshalEPMSigningContent serializes the canonical EPM content as RFC 8785 (JCS):
// encoding/json sorts map keys recursively (the EPM key set is ASCII, so byte
// order == UTF-16 code-unit order), and SetEscapeHTML(false) emits & < > and
// U+2028/U+2029 raw instead of \u00XX. The result is byte-identical to the
// isomorphic wasm verifier (space-data-network-modules common/jcs) and the wallet
// (hd-wallet-wasm buildEPMSigningContent), so wallet/node/module signatures match.
func marshalEPMSigningContent(content map[string]interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(content); err != nil {
		return nil, fmt.Errorf("marshal EPM signing content: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func decodeHexString(value string) ([]byte, error) {
	trimmed := strings.TrimSpace(value)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	return hex.DecodeString(trimmed)
}

func addBytesString(target map[string]interface{}, key string, value []byte) {
	if trimmed := strings.TrimSpace(string(value)); trimmed != "" {
		target[key] = trimmed
	}
}
