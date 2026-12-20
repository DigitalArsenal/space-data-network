// This file (grants.go) implements canonical SDS $TRE signed trust grants for
// the web-of-trust graph (internal/trust) that peers.ComputeValidity /
// Registry.SetTrustGraph consume (#3320, owner ruling 2026-12-20).
//
// Grants serialize as canonical size-prefixed SDS $TRE (Trust Edge Record)
// FlatBuffers and verify against both Secp256k1 (HD-derived SDN node PeerIDs)
// and Ed25519 libp2p identities.
package peers

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	sdstre "github.com/DigitalArsenal/spacedatastandards.org/lib/go/TRE"
	flatbuffers "github.com/google/flatbuffers/go"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/trust"
)

// Grant-related errors.
var (
	// ErrGrantMissingFields is returned when Granter or Subject is empty.
	ErrGrantMissingFields = errors.New("peers: grant is missing required fields (granter/subject)")
	// ErrGrantNotEd25519 is returned when a grant's identity does not
	// resolve to an Ed25519 public key (either the signing key passed to
	// SignGrant, or the key embedded in a SignedGrant's Granter peer ID).
	ErrGrantNotEd25519 = errors.New("peers: grant identity does not resolve to an Ed25519 public key")
	// ErrGrantBadSignature is returned when a grant's signature does not
	// verify (missing, wrong key, or any tampered field).
	ErrGrantBadSignature = errors.New("peers: grant signature verification failed")
	// ErrGrantExpired is returned by Verify/VerifyAt for a grant whose
	// ExpiresAt is non-zero and not after the reference time.
	ErrGrantExpired = errors.New("peers: grant has expired")
	// ErrGrantMalformed is returned by UnmarshalSignedGrant for input that
	// is not validly encoded.
	ErrGrantMalformed = errors.New("peers: malformed grant encoding")
)

// Grant is the canonical, unsigned trust/permission assertion: Granter
// vouches for Subject at TrustLevel Level, valid from IssuedAt and (if
// ExpiresAt is non-zero) until ExpiresAt.
type Grant struct {
	// Granter is the peer ID of the identity making the assertion.
	Granter peer.ID
	// Subject is the peer ID the assertion is about.
	Subject peer.ID
	// Level is the trust level Granter asserts for Subject.
	Level TrustLevel
	// IssuedAt is when the grant was signed.
	IssuedAt time.Time
	// ExpiresAt is when the grant stops being valid. The zero value means
	// "no expiry".
	ExpiresAt time.Time
}

// SignedGrant is a Grant plus the granter's Ed25519 signature over its
// canonical encoding (see (Grant).canonicalBytes). It is self-verifying:
// Verify derives the granter's public key directly from the Granter peer
// ID, with no other input required.
type SignedGrant struct {
	Grant
	// Signature is the Ed25519 signature over Grant.canonicalBytes(),
	// produced by the Granter's own private key.
	Signature []byte
}

func isSupportedGrantPubKey(pub libp2pcrypto.PubKey) bool {
	switch pub.(type) {
	case *libp2pcrypto.Ed25519PublicKey, *libp2pcrypto.Secp256k1PublicKey:
		return true
	default:
		return false
	}
}

// SignGrant signs g with priv, which MUST be an Ed25519 or Secp256k1 libp2p
// private key (matching both Ed25519 and HD-derived secp256k1 SDN nodes).
//
//   - If g.Granter is unset, it is filled in from priv's own peer ID.
//   - If g.Granter IS set, it must equal priv's peer ID: a grant cannot be
//     signed on behalf of a different granter.
//   - If g.IssuedAt is zero, it defaults to time.Now().UTC().
//
// The returned SignedGrant's Signature covers exactly g (post-defaulting),
// via g.canonicalBytes().
func SignGrant(priv libp2pcrypto.PrivKey, g Grant) (SignedGrant, error) {
	if priv == nil {
		return SignedGrant{}, errors.New("peers: SignGrant: signing key is required")
	}
	pub := priv.GetPublic()
	if !isSupportedGrantPubKey(pub) {
		return SignedGrant{}, fmt.Errorf("%w: signing key type %s", ErrGrantNotEd25519, pub.Type())
	}
	granterID, err := peer.IDFromPublicKey(pub)
	if err != nil {
		return SignedGrant{}, fmt.Errorf("peers: SignGrant: derive granter peer ID: %w", err)
	}
	if g.Granter == "" {
		g.Granter = granterID
	} else if g.Granter != granterID {
		return SignedGrant{}, fmt.Errorf("peers: SignGrant: grant.Granter %s does not match signing key's peer ID %s", g.Granter, granterID)
	}
	if g.Subject == "" {
		return SignedGrant{}, ErrGrantMissingFields
	}
	if g.IssuedAt.IsZero() {
		g.IssuedAt = time.Now().UTC().Truncate(time.Millisecond)
	} else {
		g.IssuedAt = g.IssuedAt.UTC().Truncate(time.Millisecond)
	}

	sig, err := priv.Sign(g.canonicalBytes())
	if err != nil {
		return SignedGrant{}, fmt.Errorf("peers: SignGrant: sign: %w", err)
	}
	return SignedGrant{Grant: g, Signature: append([]byte(nil), sig...)}, nil
}

// Verify checks sg's signature under the Ed25519 public key embedded in its
// own Granter peer ID, and that it is not expired as of time.Now(). See
// VerifyAt to check against an explicit reference time.
func (sg SignedGrant) Verify() error {
	return sg.VerifyAt(time.Now())
}

// VerifyAt is Verify against an explicit reference time `now` (used by
// BuildTrustGraphAt, and by tests that need deterministic expiry checks).
//
// Verification fails (distinct sentinel errors, wrapped with details) when:
//   - Granter or Subject is empty, or Signature is empty (ErrGrantMissingFields / ErrGrantBadSignature).
//   - The Granter peer ID does not embed a recoverable Ed25519 public key (ErrGrantNotEd25519).
//   - The signature does not verify over the CURRENT field values — i.e. it
//     also fails if Subject, Level, IssuedAt, or ExpiresAt was tampered
//     with after signing, since canonicalBytes() covers all of them
//     (ErrGrantBadSignature).
//   - ExpiresAt is non-zero and not after `now` (ErrGrantExpired) — checked
//     only once the signature itself is confirmed valid.
func (sg SignedGrant) VerifyAt(now time.Time) error {
	if sg.Granter == "" || sg.Subject == "" {
		return ErrGrantMissingFields
	}
	if len(sg.Signature) == 0 {
		return ErrGrantBadSignature
	}
	pub, err := sg.Granter.ExtractPublicKey()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrGrantNotEd25519, err)
	}
	if !isSupportedGrantPubKey(pub) {
		return fmt.Errorf("%w: got %s", ErrGrantNotEd25519, pub.Type())
	}
	ok, err := pub.Verify(sg.Grant.canonicalBytes(), sg.Signature)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrGrantBadSignature, err)
	}
	if !ok {
		return ErrGrantBadSignature
	}
	if !sg.ExpiresAt.IsZero() && !now.Before(sg.ExpiresAt) {
		return ErrGrantExpired
	}
	return nil
}

const treGrantSigningDomain = "SDN-TRE-GRANT-V1\x00"

func (g Grant) treUpdatedAtMs() uint64 {
	if g.IssuedAt.IsZero() {
		return 0
	}
	ms := g.IssuedAt.UTC().UnixMilli()
	if ms < 0 {
		return 0
	}
	return uint64(ms)
}

func (g Grant) treDeleted() bool {
	return g.Level == Never
}

// canonicalBytes returns the deterministic signing preimage aligned to the
// canonical SDS $TRE (Trust Edge Record) fields so a signed $TRE FlatBuffer
// round-trips and self-verifies across runtimes without any custom binary format.
func (g Grant) canonicalBytes() []byte {
	truster := g.Granter.String()
	trustee := g.Subject.String()
	weight := g.Level.EdgeWeight()
	deleted := byte(0)
	if g.treDeleted() {
		deleted = 1
	}
	buf := make([]byte, 0, len(treGrantSigningDomain)+4+len(truster)+4+len(trustee)+17)
	buf = append(buf, treGrantSigningDomain...)
	buf = appendLP(buf, []byte(truster))
	buf = appendLP(buf, []byte(trustee))
	buf = appendUint64(buf, math.Float64bits(weight))
	buf = appendUint64(buf, g.treUpdatedAtMs())
	buf = append(buf, deleted)
	return buf
}

// MarshalBinary serializes sg as a canonical size-prefixed SDS $TRE FlatBuffer
// (file_identifier "$TRE"), replacing the legacy custom binary format (#3320).
func (sg SignedGrant) MarshalBinary() ([]byte, error) {
	if sg.Granter == "" || sg.Subject == "" {
		return nil, ErrGrantMissingFields
	}
	truster := sg.Granter.String()
	trustee := sg.Subject.String()
	edgeID := truster + "->" + trustee

	builder := flatbuffers.NewBuilder(256 + len(sg.Signature))
	edgeOff := builder.CreateString(edgeID)
	trusterOff := builder.CreateString(truster)
	trusteeOff := builder.CreateString(trustee)
	providerOff := builder.CreateString(truster)
	var sigOff flatbuffers.UOffsetT
	if len(sg.Signature) > 0 {
		sigOff = builder.CreateByteVector(sg.Signature)
	}

	sdstre.TREStart(builder)
	sdstre.TREAddEDGE_ID(builder, edgeOff)
	sdstre.TREAddTRUSTER_ID(builder, trusterOff)
	sdstre.TREAddTRUSTEE_ID(builder, trusteeOff)
	sdstre.TREAddWEIGHT(builder, sg.Level.EdgeWeight())
	sdstre.TREAddUPDATED_AT(builder, sg.treUpdatedAtMs())
	sdstre.TREAddDELETED(builder, sg.treDeleted())
	sdstre.TREAddPROVIDER_PEER_ID(builder, providerOff)
	if sigOff != 0 {
		sdstre.TREAddPROVIDER_SIGNATURE(builder, sigOff)
	}
	sdstre.FinishSizePrefixedTREBuffer(builder, sdstre.TREEnd(builder))
	return append([]byte(nil), builder.FinishedBytes()...), nil
}

// UnmarshalSignedGrant parses a canonical SDS $TRE FlatBuffer (size-prefixed
// or unprefixed) produced by SignedGrant.MarshalBinary. Callers should call
// Verify/VerifyAt on the result.
func UnmarshalSignedGrant(data []byte) (SignedGrant, error) {
	var rec *sdstre.TRE
	switch {
	case len(data) >= 12 && sdstre.SizePrefixedTREBufferHasIdentifier(data):
		frameLen := binary.LittleEndian.Uint32(data[:4])
		if int(frameLen)+4 != len(data) {
			return SignedGrant{}, fmt.Errorf("%w: size-prefixed $TRE length mismatch", ErrGrantMalformed)
		}
		rec = sdstre.GetSizePrefixedRootAsTRE(data, 0)
	case len(data) >= 8 && sdstre.TREBufferHasIdentifier(data):
		rec = sdstre.GetRootAsTRE(data, 0)
	default:
		return SignedGrant{}, fmt.Errorf("%w: expected canonical SDS $TRE FlatBuffer", ErrGrantMalformed)
	}

	granter, err := peer.Decode(string(rec.TRUSTER_ID()))
	if err != nil {
		return SignedGrant{}, fmt.Errorf("%w: truster peer id: %v", ErrGrantMalformed, err)
	}
	subject, err := peer.Decode(string(rec.TRUSTEE_ID()))
	if err != nil {
		return SignedGrant{}, fmt.Errorf("%w: trustee peer id: %v", ErrGrantMalformed, err)
	}

	level := Untrusted
	if rec.DELETED() {
		level = Never
	} else if w := rec.WEIGHT(); w >= FullEdgeWeight {
		level = Trusted
	} else if w >= MarginalEdgeWeight {
		level = Limited
	}

	var issuedAt time.Time
	if ms := rec.UPDATED_AT(); ms > 0 {
		issuedAt = time.UnixMilli(int64(ms)).UTC()
	}

	sig := append([]byte(nil), rec.PROVIDER_SIGNATUREBytes()...)
	return SignedGrant{
		Grant: Grant{
			Granter:  granter,
			Subject:  subject,
			Level:    level,
			IssuedAt: issuedAt,
		},
		Signature: sig,
	}, nil
}

func appendLP(buf, b []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(b)))
	buf = append(buf, lenBuf[:]...)
	buf = append(buf, b...)
	return buf
}

func appendUint64(buf []byte, v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return append(buf, b[:]...)
}

// trustEdgeKey identifies a (granter, subject) pair for de-duplication in
// BuildTrustGraphAt.
type trustEdgeKey struct {
	granter peer.ID
	subject peer.ID
}

// BuildTrustGraph converts grants into the internal/trust graph shape
// consumed by ComputeValidity / Registry.SetTrustGraph, checking expiry
// against time.Now(). See BuildTrustGraphAt for a deterministic variant
// with an explicit reference time.
func BuildTrustGraph(grants []SignedGrant) (*trust.Graph, int) {
	return BuildTrustGraphAt(grants, time.Now())
}

// BuildTrustGraphAt is BuildTrustGraph against an explicit reference time.
//
// Only grants that verify — valid Ed25519 signature under the granter's OWN
// embedded peer-ID public key, unexpired as of now — contribute an edge.
// Anything else (bad/missing signature, ANY tampered field, expired,
// unknown/never-level, a self-grant, or an edge that would close a cycle in
// the underlying DAG — see internal/trust.Graph.SetEdge/ErrCycle) is
// silently dropped and counted in the returned skipped total, so callers
// can log it without this function needing a logger dependency.
//
// Level -> edge mapping (task C4 step 4; reuses the existing
// TrustLevel.EdgeWeight() classification from trust.go verbatim, so this is
// always in sync with the PGP ownertrust bucketing used elsewhere):
//
//	Never / Untrusted (Unknown)        -> NO edge added (EdgeWeight() == 0)
//	Limited (Marginal) / Standard      -> MarginalEdgeWeight (0.5) edge
//	Trusted (Full) / Admin / Ultimate  -> FullEdgeWeight (1.0) edge
//
// When multiple valid grants exist for the same (Granter, Subject) pair,
// the one with the latest IssuedAt wins (last-writer-wins on the edge).
func BuildTrustGraphAt(grants []SignedGrant, now time.Time) (g *trust.Graph, skipped int) {
	g = trust.NewGraph()
	applied := make(map[trustEdgeKey]time.Time, len(grants))
	for _, sg := range grants {
		if err := sg.VerifyAt(now); err != nil {
			skipped++
			continue
		}
		if sg.Granter == sg.Subject {
			skipped++
			continue
		}
		weight := sg.Level.EdgeWeight()
		if weight <= 0 {
			skipped++
			continue
		}
		key := trustEdgeKey{sg.Granter, sg.Subject}
		if prev, ok := applied[key]; ok && !sg.IssuedAt.After(prev) {
			// An already-applied grant for this pair is at least as new, so
			// this one is dropped exactly like any other rejected grant —
			// count it in skipped too (the doc comment above promises
			// "anything else ... is silently dropped and counted in the
			// returned skipped total").
			skipped++
			continue
		}
		if err := g.SetEdge(trust.Edge{
			Truster:     sg.Granter.String(),
			Trustee:     sg.Subject.String(),
			Weight:      weight,
			UpdatedAtMs: sg.IssuedAt.UnixMilli(),
		}); err != nil {
			skipped++
			continue
		}
		applied[key] = sg.IssuedAt
	}
	return g, skipped
}
