package routing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	// RoutingLeaseDomain is the normative domain separator for user-signed
	// home-node routing leases (#3357, T-02).
	RoutingLeaseDomain = "SDN-HOME-LEASE-V1\x00"

	// RoutingTagDomain derives opaque binary account lookup tags from a user's
	// $EPM CID + optional org/network salt. Raw or unsalted email hashes are
	// strictly forbidden on global routing shards.
	RoutingTagDomain = "SDN-ROUTING-TAG-V1\x00"

	leaseWireMagic   = "SDNL"
	leaseWireVersion = uint8(1)
	maxLeaseFallbacks = 16
	maxLeaseFieldLen  = 512
	maxLeaseSigLen    = 8192
)

var (
	ErrInvalidLease        = errors.New("routing: invalid user-signed routing lease")
	ErrExpiredLease        = errors.New("routing: user-signed routing lease expired")
	ErrLeaseSignature      = errors.New("routing: user-signed routing lease signature invalid")
	ErrLeaseRollback       = errors.New("routing: routing lease sequence rollback")
	ErrForbiddenEmailTag   = errors.New("routing: email-like or invalid routing tag rejected")
	ErrTagQuotaExceeded    = errors.New("routing: per-node routing tag quota exceeded")
)

// UserSignedRoutingLease binds an account's $EPM CID to an authoritative home
// full node (and ordered fallback full nodes) under the user's own signature.
// Backbone routers verify this lease before admitting any shard entry so a
// rogue full node cannot hijack a victim account's routing entry (T-02).
type UserSignedRoutingLease struct {
	UserEPMCID           string
	HomeNodeEPMCID       string
	FallbackNodeEPMCIDs  []string
	LeaseSeq             uint64
	ExpiresAtMs          uint64
	SignatureAlgorithm   string
	Signature            []byte
}

// ComputeAccountRoutingTag derives a 32-byte opaque binary routing tag from a
// user's $EPM CID (never from an email address).
func ComputeAccountRoutingTag(userEPMCID string, salt []byte) ([]byte, error) {
	cid := strings.TrimSpace(userEPMCID)
	if cid == "" {
		return nil, errors.New("routing: user EPM CID is required")
	}
	if strings.Contains(cid, "@") {
		return nil, ErrForbiddenEmailTag
	}
	mac := hmac.New(sha256.New, append([]byte(RoutingTagDomain), salt...))
	_, _ = mac.Write([]byte(cid))
	return mac.Sum(nil), nil
}

// ValidateRoutingTag checks that a wire routing tag is a well-formed opaque
// binary tag (16..64 bytes) and never carries plaintext ASCII email strings.
func ValidateRoutingTag(tag []byte) error {
	if len(tag) < 16 || len(tag) > 64 {
		return fmt.Errorf("%w: length %d outside [16,64]", ErrForbiddenEmailTag, len(tag))
	}
	// Only check ASCII email patterns when the tag is printable ASCII text;
	// random 32-byte binary HMAC digests naturally contain byte 0x40 (~12%).
	allPrintableASCII := true
	for _, b := range tag {
		if b < 0x20 || b > 0x7e {
			allPrintableASCII = false
			break
		}
	}
	if allPrintableASCII {
		lower := strings.ToLower(string(tag))
		if strings.Contains(lower, "@") || strings.Contains(lower, "mailto:") || strings.Contains(lower, "email:") {
			return ErrForbiddenEmailTag
		}
	}
	return nil
}

// CanonicalPayload returns the deterministic signing payload for a routing lease.
func (l *UserSignedRoutingLease) CanonicalPayload() ([]byte, error) {
	if l == nil {
		return nil, ErrInvalidLease
	}
	userCID := strings.TrimSpace(l.UserEPMCID)
	homeCID := strings.TrimSpace(l.HomeNodeEPMCID)
	if userCID == "" || homeCID == "" || l.LeaseSeq == 0 || l.ExpiresAtMs == 0 {
		return nil, ErrInvalidLease
	}
	if len(l.FallbackNodeEPMCIDs) > maxLeaseFallbacks {
		return nil, fmt.Errorf("%w: too many fallback nodes (%d)", ErrInvalidLease, len(l.FallbackNodeEPMCIDs))
	}
	var buf bytes.Buffer
	buf.WriteString(RoutingLeaseDomain)
	buf.WriteString(userCID)
	buf.WriteByte(0)
	buf.WriteString(homeCID)
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(l.LeaseSeq, 10))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(l.ExpiresAtMs, 10))
	for _, fb := range l.FallbackNodeEPMCIDs {
		trimmed := strings.TrimSpace(fb)
		if trimmed == "" {
			continue
		}
		buf.WriteByte(0)
		buf.WriteString(trimmed)
	}
	return buf.Bytes(), nil
}

// SignWithEd25519 signs the routing lease using the user's Ed25519 private key.
func (l *UserSignedRoutingLease) SignWithEd25519(priv ed25519.PrivateKey) error {
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("routing: invalid ed25519 private key")
	}
	payload, err := l.CanonicalPayload()
	if err != nil {
		return err
	}
	l.SignatureAlgorithm = "ed25519"
	l.Signature = ed25519.Sign(priv, payload)
	return nil
}

// SignWithMLDSA65 signs the routing lease using the user's ML-DSA-65 seed.
func (l *UserSignedRoutingLease) SignWithMLDSA65(seed []byte) error {
	payload, err := l.CanonicalPayload()
	if err != nil {
		return err
	}
	sig, err := pqcrypto.MLDSA65Sign(seed, payload)
	if err != nil {
		return err
	}
	l.SignatureAlgorithm = "ml-dsa-65"
	l.Signature = sig
	return nil
}

// MarshalBinary encodes the lease in compact deterministic binary format
// (zero JSON on the wire).
func (l *UserSignedRoutingLease) MarshalBinary() ([]byte, error) {
	if _, err := l.CanonicalPayload(); err != nil {
		return nil, err
	}
	if len(l.Signature) == 0 || len(l.Signature) > maxLeaseSigLen {
		return nil, ErrLeaseSignature
	}
	var buf bytes.Buffer
	buf.WriteString(leaseWireMagic)
	buf.WriteByte(leaseWireVersion)
	writeLenPrefixedString(&buf, strings.TrimSpace(l.UserEPMCID))
	writeLenPrefixedString(&buf, strings.TrimSpace(l.HomeNodeEPMCID))
	_ = binary.Write(&buf, binary.BigEndian, l.LeaseSeq)
	_ = binary.Write(&buf, binary.BigEndian, l.ExpiresAtMs)
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(l.FallbackNodeEPMCIDs)))
	for _, fb := range l.FallbackNodeEPMCIDs {
		writeLenPrefixedString(&buf, strings.TrimSpace(fb))
	}
	writeLenPrefixedString(&buf, strings.ToLower(strings.TrimSpace(l.SignatureAlgorithm)))
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(l.Signature)))
	buf.Write(l.Signature)
	return buf.Bytes(), nil
}

// UnmarshalRoutingLease decodes a binary-encoded UserSignedRoutingLease.
func UnmarshalRoutingLease(data []byte) (*UserSignedRoutingLease, error) {
	if len(data) < 5+8+8+2+4 {
		return nil, ErrInvalidLease
	}
	r := bytes.NewReader(data)
	var magic [4]byte
	if _, err := r.Read(magic[:]); err != nil || string(magic[:]) != leaseWireMagic {
		return nil, ErrInvalidLease
	}
	ver, err := r.ReadByte()
	if err != nil || ver != leaseWireVersion {
		return nil, ErrInvalidLease
	}
	userCID, err := readLenPrefixedString(r, maxLeaseFieldLen)
	if err != nil {
		return nil, ErrInvalidLease
	}
	homeCID, err := readLenPrefixedString(r, maxLeaseFieldLen)
	if err != nil {
		return nil, ErrInvalidLease
	}
	var leaseSeq, expiresAtMs uint64
	if err := binary.Read(r, binary.BigEndian, &leaseSeq); err != nil {
		return nil, ErrInvalidLease
	}
	if err := binary.Read(r, binary.BigEndian, &expiresAtMs); err != nil {
		return nil, ErrInvalidLease
	}
	var fbCount uint16
	if err := binary.Read(r, binary.BigEndian, &fbCount); err != nil || int(fbCount) > maxLeaseFallbacks {
		return nil, ErrInvalidLease
	}
	fallbacks := make([]string, 0, fbCount)
	for i := 0; i < int(fbCount); i++ {
		fb, err := readLenPrefixedString(r, maxLeaseFieldLen)
		if err != nil {
			return nil, ErrInvalidLease
		}
		if fb != "" {
			fallbacks = append(fallbacks, fb)
		}
	}
	sigAlg, err := readLenPrefixedString(r, 64)
	if err != nil {
		return nil, ErrInvalidLease
	}
	var sigLen uint32
	if err := binary.Read(r, binary.BigEndian, &sigLen); err != nil || sigLen == 0 || sigLen > maxLeaseSigLen || int(sigLen) > r.Len() {
		return nil, ErrInvalidLease
	}
	sig := make([]byte, sigLen)
	if _, err := r.Read(sig); err != nil {
		return nil, ErrInvalidLease
	}
	if r.Len() != 0 {
		return nil, ErrInvalidLease
	}
	return &UserSignedRoutingLease{
		UserEPMCID:          userCID,
		HomeNodeEPMCID:      homeCID,
		FallbackNodeEPMCIDs: fallbacks,
		LeaseSeq:            leaseSeq,
		ExpiresAtMs:         expiresAtMs,
		SignatureAlgorithm:  sigAlg,
		Signature:           sig,
	}, nil
}

// VerifyAgainstUserEPM verifies that the lease is non-expired, that userEPMBytes
// hashes to l.UserEPMCID and passes EPM signature verification, and that the
// lease signature verifies against a signing key inside userEPMBytes.
func (l *UserSignedRoutingLease) VerifyAgainstUserEPM(userEPMBytes []byte, now time.Time) error {
	payload, err := l.CanonicalPayload()
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if uint64(now.UnixMilli()) > l.ExpiresAtMs {
		return ErrExpiredLease
	}
	if len(userEPMBytes) == 0 {
		return fmt.Errorf("%w: missing user EPM", ErrLeaseSignature)
	}
	computedCID, err := epm.ComputeEPMCID(userEPMBytes)
	if err != nil || computedCID != strings.TrimSpace(l.UserEPMCID) {
		return fmt.Errorf("%w: user EPM CID mismatch", ErrLeaseSignature)
	}
	if err := epm.VerifyEPMSignature(userEPMBytes); err != nil {
		return fmt.Errorf("%w: invalid user EPM: %v", ErrLeaseSignature, err)
	}
	if err := epm.VerifyDetachedSignature(userEPMBytes, payload, l.Signature); err != nil {
		return fmt.Errorf("%w: %v", ErrLeaseSignature, err)
	}
	return nil
}

func writeLenPrefixedString(buf *bytes.Buffer, s string) {
	b := []byte(s)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(b)))
	buf.Write(b)
}

func readLenPrefixedString(r *bytes.Reader, maxLen int) (string, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return "", err
	}
	if int(n) > maxLen || int(n) > r.Len() {
		return "", errors.New("field exceeds bounds")
	}
	b := make([]byte, n)
	if _, err := r.Read(b); err != nil {
		return "", err
	}
	return string(b), nil
}
