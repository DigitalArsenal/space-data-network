package routing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/ACL"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	orgInviteDomain   = "SDN-ORG-INVITE-V1\x00"
	inviteClaimDomain = "SDN-INVITE-CLAIM-V1\x00"
)

var (
	ErrInvalidInvite        = errors.New("routing: invalid invite")
	ErrExpiredInvite        = errors.New("routing: invite expired")
	ErrInviteAlreadyClaimed = errors.New("routing: invite nonce already consumed")
	ErrInviteEmailMismatch  = errors.New("routing: invite email commitment mismatch")
	ErrInviteSignature      = errors.New("routing: invite or claim signature invalid")
)

// OrgInviteLink is an out-of-band pre-enrollment invitation delivered directly
// inside an invite URI / QR code. Zero email addresses or email hashes are ever
// published on global routing shards (#3357, T-02).
type OrgInviteLink struct {
	InviteID            string
	InviteNonce         string
	OrgEPMCID           string
	MultiaddrHint       string
	GroupID             string
	SeatLimit           uint32
	ExpiresAtMs         uint64
	RevisionSeq         uint64
	EmailCommitmentHex  string // HMAC-SHA256(invite_nonce, lowercase(email)); stays out-of-band only
	OrgSignatureAlg     string
	OrgInviteSignature  []byte
}

// GenerateInviteNonce returns 32 bytes of CSPRNG entropy encoded as lowercase hex.
func GenerateInviteNonce() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// ComputeInviteEmailCommitment binds an email address to a high-entropy single-use
// invite nonce so it cannot be rainbow-tabled offline. Never leaves the invite link.
func ComputeInviteEmailCommitment(inviteNonce, email string) string {
	emailNorm := strings.ToLower(strings.TrimSpace(email))
	if emailNorm == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(strings.TrimSpace(inviteNonce)))
	_, _ = mac.Write([]byte(emailNorm))
	return hex.EncodeToString(mac.Sum(nil))
}

// CanonicalPayload returns the bytes signed by the organization admin key.
func (inv *OrgInviteLink) CanonicalPayload() ([]byte, error) {
	if inv == nil {
		return nil, ErrInvalidInvite
	}
	id := strings.TrimSpace(inv.InviteID)
	nonce := strings.TrimSpace(inv.InviteNonce)
	orgCID := strings.TrimSpace(inv.OrgEPMCID)
	if id == "" || len(nonce) < 32 || orgCID == "" || inv.ExpiresAtMs == 0 {
		return nil, ErrInvalidInvite
	}
	var buf bytes.Buffer
	buf.WriteString(orgInviteDomain)
	buf.WriteString(id)
	buf.WriteByte(0)
	buf.WriteString(nonce)
	buf.WriteByte(0)
	buf.WriteString(orgCID)
	buf.WriteByte(0)
	buf.WriteString(strings.TrimSpace(inv.GroupID))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(uint64(inv.SeatLimit), 10))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(inv.ExpiresAtMs, 10))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(inv.RevisionSeq, 10))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(inv.EmailCommitmentHex)))
	return buf.Bytes(), nil
}

// SignOrgEd25519 signs the invite using the organization's Ed25519 signing key.
func (inv *OrgInviteLink) SignOrgEd25519(priv ed25519.PrivateKey) error {
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("routing: invalid ed25519 private key")
	}
	payload, err := inv.CanonicalPayload()
	if err != nil {
		return err
	}
	inv.OrgSignatureAlg = "ed25519"
	inv.OrgInviteSignature = ed25519.Sign(priv, payload)
	return nil
}

// SignOrgMLDSA65 signs the invite using the organization's ML-DSA-65 seed.
func (inv *OrgInviteLink) SignOrgMLDSA65(seed []byte) error {
	payload, err := inv.CanonicalPayload()
	if err != nil {
		return err
	}
	sig, err := pqcrypto.MLDSA65Sign(seed, payload)
	if err != nil {
		return err
	}
	inv.OrgSignatureAlg = "ml-dsa-65"
	inv.OrgInviteSignature = sig
	return nil
}

// EncodeURI renders the invite into a shareable `sdn://invite?...` URI containing
// zero plaintext email addresses.
func (inv *OrgInviteLink) EncodeURI() (string, error) {
	if _, err := inv.CanonicalPayload(); err != nil {
		return "", err
	}
	if len(inv.OrgInviteSignature) == 0 {
		return "", ErrInviteSignature
	}
	q := url.Values{}
	q.Set("id", strings.TrimSpace(inv.InviteID))
	q.Set("nonce", strings.TrimSpace(inv.InviteNonce))
	q.Set("org", strings.TrimSpace(inv.OrgEPMCID))
	if hint := strings.TrimSpace(inv.MultiaddrHint); hint != "" {
		q.Set("addr", hint)
	}
	if g := strings.TrimSpace(inv.GroupID); g != "" {
		q.Set("group", g)
	}
	if inv.SeatLimit > 0 {
		q.Set("seats", strconv.FormatUint(uint64(inv.SeatLimit), 10))
	}
	q.Set("exp", strconv.FormatUint(inv.ExpiresAtMs, 10))
	if inv.RevisionSeq > 0 {
		q.Set("rev", strconv.FormatUint(inv.RevisionSeq, 10))
	}
	if inv.EmailCommitmentHex != "" {
		q.Set("ec", strings.ToLower(strings.TrimSpace(inv.EmailCommitmentHex)))
	}
	if inv.OrgSignatureAlg != "" {
		q.Set("alg", strings.ToLower(strings.TrimSpace(inv.OrgSignatureAlg)))
	}
	q.Set("sig", base64.RawURLEncoding.EncodeToString(inv.OrgInviteSignature))
	return "sdn://invite?" + q.Encode(), nil
}

// DecodeInviteURI parses a `sdn://invite?...` URI.
func DecodeInviteURI(rawURI string) (*OrgInviteLink, error) {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || u.Scheme != "sdn" || u.Host != "invite" {
		return nil, ErrInvalidInvite
	}
	q := u.Query()
	exp, err := strconv.ParseUint(q.Get("exp"), 10, 64)
	if err != nil || exp == 0 {
		return nil, ErrInvalidInvite
	}
	var seats uint64
	if s := q.Get("seats"); s != "" {
		seats, err = strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, ErrInvalidInvite
		}
	}
	var rev uint64
	if r := q.Get("rev"); r != "" {
		rev, err = strconv.ParseUint(r, 10, 64)
		if err != nil {
			return nil, ErrInvalidInvite
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(q.Get("sig"))
	if err != nil || len(sig) == 0 {
		return nil, ErrInviteSignature
	}
	inv := &OrgInviteLink{
		InviteID:           q.Get("id"),
		InviteNonce:        q.Get("nonce"),
		OrgEPMCID:          q.Get("org"),
		MultiaddrHint:      q.Get("addr"),
		GroupID:            q.Get("group"),
		SeatLimit:          uint32(seats),
		ExpiresAtMs:        exp,
		RevisionSeq:        rev,
		EmailCommitmentHex: q.Get("ec"),
		OrgSignatureAlg:    q.Get("alg"),
		OrgInviteSignature: sig,
	}
	if _, err := inv.CanonicalPayload(); err != nil {
		return nil, err
	}
	return inv, nil
}

// InviteClaimPayload builds the counter-signature payload signed by the invited
// user's $EPM key: "SDN-INVITE-CLAIM-V1\0" || sha256(orgInvitePayload) || "\0" || userEPMCID || "\0" || inviteNonce.
func InviteClaimPayload(inv *OrgInviteLink, claimantEPMCID string) ([]byte, error) {
	orgPayload, err := inv.CanonicalPayload()
	if err != nil {
		return nil, err
	}
	cid := strings.TrimSpace(claimantEPMCID)
	if cid == "" {
		return nil, ErrInvalidInvite
	}
	h := sha256.Sum256(orgPayload)
	var buf bytes.Buffer
	buf.WriteString(inviteClaimDomain)
	buf.WriteString(hex.EncodeToString(h[:]))
	buf.WriteByte(0)
	buf.WriteString(cid)
	buf.WriteByte(0)
	buf.WriteString(strings.TrimSpace(inv.InviteNonce))
	return buf.Bytes(), nil
}

// InviteClaimRegistry enforces single-use consumption of invite nonces on an
// org node and mints canonical double-signed $ACL records with STATUS_EXPLICIT=true.
type InviteClaimRegistry struct {
	mu       sync.Mutex
	consumed map[string]int64 // invite_nonce -> claimedAtMs
}

// NewInviteClaimRegistry creates a single-use invite claim verifier.
func NewInviteClaimRegistry() *InviteClaimRegistry {
	return &InviteClaimRegistry{consumed: make(map[string]int64)}
}

// ClaimInvite verifies both the organization's invite signature (against
// orgEPMBytes), optional email commitment match, single-use nonce consumption,
// and the claimant's counter-signature (against claimantEPMBytes), then emits a
// canonical size-prefixed `$ACL` FlatBuffer with `STATUS_EXPLICIT = true`.
func (r *InviteClaimRegistry) ClaimInvite(
	inv *OrgInviteLink,
	orgEPMBytes []byte,
	claimantEPMBytes []byte,
	claimantEmail string,
	claimantSig []byte,
	now time.Time,
) ([]byte, error) {
	if r == nil || inv == nil {
		return nil, ErrInvalidInvite
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if uint64(now.UnixMilli()) > inv.ExpiresAtMs {
		return nil, ErrExpiredInvite
	}
	orgPayload, err := inv.CanonicalPayload()
	if err != nil {
		return nil, err
	}
	orgCID, err := epm.ComputeEPMCID(orgEPMBytes)
	if err != nil || orgCID != strings.TrimSpace(inv.OrgEPMCID) {
		return nil, fmt.Errorf("%w: org EPM CID mismatch", ErrInviteSignature)
	}
	if err := epm.VerifyEPMSignature(orgEPMBytes); err != nil {
		return nil, fmt.Errorf("%w: org EPM invalid: %v", ErrInviteSignature, err)
	}
	if err := epm.VerifyDetachedSignature(orgEPMBytes, orgPayload, inv.OrgInviteSignature); err != nil {
		return nil, fmt.Errorf("%w: org invite signature invalid", ErrInviteSignature)
	}
	if inv.EmailCommitmentHex != "" {
		expected := ComputeInviteEmailCommitment(inv.InviteNonce, claimantEmail)
		if !hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(inv.EmailCommitmentHex))), []byte(expected)) {
			return nil, ErrInviteEmailMismatch
		}
	}

	claimantCID, err := epm.ComputeEPMCID(claimantEPMBytes)
	if err != nil {
		return nil, ErrInvalidInvite
	}
	if err := epm.VerifyEPMSignature(claimantEPMBytes); err != nil {
		return nil, fmt.Errorf("%w: claimant EPM invalid: %v", ErrInviteSignature, err)
	}
	claimPayload, err := InviteClaimPayload(inv, claimantCID)
	if err != nil {
		return nil, err
	}
	if err := epm.VerifyDetachedSignature(claimantEPMBytes, claimPayload, claimantSig); err != nil {
		return nil, fmt.Errorf("%w: claimant counter-signature invalid", ErrInviteSignature)
	}

	nonceKey := strings.TrimSpace(inv.InviteNonce)
	r.mu.Lock()
	if _, used := r.consumed[nonceKey]; used {
		r.mu.Unlock()
		return nil, ErrInviteAlreadyClaimed
	}
	r.consumed[nonceKey] = now.UnixMilli()
	r.mu.Unlock()

	// Emit canonical $ACL FlatBuffer with STATUS_EXPLICIT=true (Phase A #3356).
	b := flatbuffers.NewBuilder(1024)
	grantIDOff := b.CreateString("invite:" + strings.TrimSpace(inv.InviteID))
	inviteIDOff := b.CreateString(strings.TrimSpace(inv.InviteID))
	inviteNonceOff := b.CreateString(nonceKey)
	orgSigOff := b.CreateByteVector(inv.OrgInviteSignature)
	claimantCIDOff := b.CreateString(claimantCID)
	claimantSigOff := b.CreateByteVector(claimantSig)
	groupIDOff := b.CreateString(strings.TrimSpace(inv.GroupID))
	sigAlgOff := b.CreateString(strings.ToLower(strings.TrimSpace(inv.OrgSignatureAlg)))
	revSeq := inv.RevisionSeq
	if revSeq == 0 {
		revSeq = 1
	}

	ACL.ACLStart(b)
	ACL.ACLAddGRANT_ID(b, grantIDOff)
	ACL.ACLAddSTATUS(b, ACL.EnumValuesgrantLifecycleStatus["Active"])
	ACL.ACLAddSTATUS_EXPLICIT(b, true)
	ACL.ACLAddGRANTED_AT(b, uint64(now.Unix()))
	ACL.ACLAddEXPIRES_AT(b, inv.ExpiresAtMs/1000)
	ACL.ACLAddSIGNATURE_ALGORITHM(b, sigAlgOff)
	ACL.ACLAddREVISION_SEQ(b, revSeq)
	ACL.ACLAddINVITE_ID(b, inviteIDOff)
	ACL.ACLAddINVITE_NONCE(b, inviteNonceOff)
	ACL.ACLAddORG_INVITE_SIGNATURE(b, orgSigOff)
	ACL.ACLAddCLAIMANT_EPM_CID(b, claimantCIDOff)
	ACL.ACLAddCLAIMANT_SIGNATURE(b, claimantSigOff)
	if strings.TrimSpace(inv.GroupID) != "" {
		ACL.ACLAddGROUP_ID(b, groupIDOff)
	}
	if inv.SeatLimit > 0 {
		ACL.ACLAddSEAT_LIMIT(b, inv.SeatLimit)
	}
	ACL.FinishSizePrefixedACLBuffer(b, ACL.ACLEnd(b))
	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out, nil
}
