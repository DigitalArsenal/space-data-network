// Package streamseal is the node's signature on the data_proxy answers it
// serves (stack #2414, owner approval 2026-12-15): one $SSG Stream Signature
// (SDS 1.341.0) appended as the final size-prefixed frame of a records
// answer, over every byte before it, the request-target it answered and the
// time it was signed.
//
// SEAL COUNCIL 2026-12-15 (HERMES in-node, HEPHAESTUS ship-time: CONCUR).
// The key is the node's ML-DSA-65 publication key (sdn-pq-hd-purpose-v2
// purpose 2, Node.PublicationSeed), the publisher key GET /api/v1/id
// publishes as publisher_key. The signed preimage is the SDS canonical
// statement, LF text whose first line is Domain. It is never a bare digest
// and never sigdomain.Statement's shape (domain, NUL, 32-byte hash), and
// Domain is kept out of the sigdomain registry so Statement refuses it: no
// module, update-manifest or update-signal verifier can be handed a stream
// signature as one of its own, and no other preimage form exists under
// Domain. The signer is built once per node and writes no audit line per
// answer.
//
// The node vouches that it served these bytes for that request at that time.
// It does not vouch for the upstream: the records are the upstream's content
// as the data_proxy module translated it.
package streamseal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	SSG "github.com/DigitalArsenal/spacedatastandards.org/lib/go/SSG"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	// Domain is the first line of every signed statement. No other SDN
	// signature begins with it (see the TEXT-PREIMAGE LABELS note in
	// internal/sigdomain).
	Domain = "SDN-STREAM-SIGNATURE-V1"
	// Algorithm is the $SSG SIGNATURE_ALGORITHM of a node signature.
	Algorithm = "ml-dsa-65"
)

// Statement is the $SSG canonical statement: ASCII lines, each LF-terminated,
// integers in base 10, digests in lowercase hex.
func Statement(target string, signedAtMs int64, length uint64, streamSHA256, keySHA256 []byte) []byte {
	var b bytes.Buffer
	b.WriteString(Domain)
	b.WriteString("\ntarget:")
	b.WriteString(target)
	b.WriteString("\nsigned-at-ms:")
	b.WriteString(strconv.FormatInt(signedAtMs, 10))
	b.WriteString("\nlength:")
	b.WriteString(strconv.FormatUint(length, 10))
	b.WriteString("\nsha256:")
	b.WriteString(hex.EncodeToString(streamSHA256))
	b.WriteString("\nalgorithm:")
	b.WriteString(Algorithm)
	b.WriteString("\nkey-sha256:")
	b.WriteString(hex.EncodeToString(keySHA256))
	b.WriteString("\n")
	return b.Bytes()
}

// ValidTarget reports whether target can be signed: an origin-form
// request-target of octets 0x21-0x7E.
func ValidTarget(target string) bool {
	if target == "" || target[0] != '/' {
		return false
	}
	for i := 0; i < len(target); i++ {
		if target[i] < 0x21 || target[i] > 0x7e {
			return false
		}
	}
	return true
}

// Signer signs answer streams with one ML-DSA-65 key.
type Signer struct {
	seed      []byte
	keySHA256 [32]byte
}

// NewSigner returns the signer of a 32-byte ML-DSA-65 seed.
func NewSigner(seed []byte) (*Signer, error) {
	if len(seed) != pqcrypto.MLDSASeedSize {
		return nil, fmt.Errorf("streamseal: an ML-DSA-65 seed is %d bytes, got %d", pqcrypto.MLDSASeedSize, len(seed))
	}
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		return nil, err
	}
	return &Signer{seed: append([]byte(nil), seed...), keySHA256: sha256.Sum256(pub)}, nil
}

// Trailer is the size-prefixed $SSG frame for a stream of length bytes whose
// SHA-256 is sum, served for target, signed at.
func (s *Signer) Trailer(target string, length uint64, sum [32]byte, at time.Time) ([]byte, error) {
	if !ValidTarget(target) {
		return nil, errors.New("streamseal: the request-target is not origin-form printable ASCII")
	}
	ms := at.UnixMilli()
	signature, err := pqcrypto.MLDSA65Sign(s.seed, Statement(target, ms, length, sum[:], s.keySHA256[:]))
	if err != nil {
		return nil, err
	}
	b := flatbuffers.NewBuilder(4096)
	targetOff := b.CreateString(target)
	algorithmOff := b.CreateString(Algorithm)
	sumOff := b.CreateByteVector(sum[:])
	keyOff := b.CreateByteVector(s.keySHA256[:])
	signatureOff := b.CreateByteVector(signature)
	SSG.SSGStart(b)
	SSG.SSGAddREQUEST_TARGET(b, targetOff)
	SSG.SSGAddSIGNED_AT_MS(b, ms)
	SSG.SSGAddSTREAM_LENGTH(b, length)
	SSG.SSGAddSTREAM_SHA256(b, sumOff)
	SSG.SSGAddSIGNATURE_ALGORITHM(b, algorithmOff)
	SSG.SSGAddSIGNER_KEY_SHA256(b, keyOff)
	SSG.SSGAddSIGNATURE(b, signatureOff)
	SSG.FinishSizePrefixedSSGBuffer(b, SSG.SSGEnd(b))
	return b.FinishedBytes(), nil
}

// Verified is a stream whose $SSG trailer verified.
type Verified struct {
	Covered    []byte // the bytes the signature covers: every frame before the trailer
	SignedAtMs int64
}

// Verify checks body's $SSG trailer (the SDS verification steps 1-6) against
// target and the trusted ML-DSA-65 public key. How old the signature may be
// is the caller's policy.
func Verify(body []byte, target string, publicKey []byte) (*Verified, error) {
	var last, at int
	for at < len(body) {
		if len(body)-at < 4 {
			return nil, fmt.Errorf("streamseal: a size prefix is cut short at byte %d", at)
		}
		size := int(uint32(body[at]) | uint32(body[at+1])<<8 | uint32(body[at+2])<<16 | uint32(body[at+3])<<24)
		if size > len(body)-at-4 {
			return nil, fmt.Errorf("streamseal: the frame at byte %d declares %d bytes past the end", at, size)
		}
		if at+4+size < len(body) && SSG.SSGBufferHasIdentifier(body[at+4:at+4+size]) {
			return nil, fmt.Errorf("streamseal: a $SSG frame at byte %d is not the last frame", at)
		}
		last, at = at, at+4+size
	}
	frame := body[last+4:]
	if len(body) == 0 || len(frame) < 8 || !SSG.SSGBufferHasIdentifier(frame) {
		return nil, errors.New("streamseal: the stream does not end in a $SSG frame")
	}
	record, err := readSSG(frame)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body[:last])
	switch {
	case record.length != uint64(last):
		return nil, fmt.Errorf("streamseal: STREAM_LENGTH %d, but the trailer starts at byte %d", record.length, last)
	case !bytes.Equal(record.sum, sum[:]):
		return nil, errors.New("streamseal: STREAM_SHA256 does not match the covered bytes")
	case !ValidTarget(record.target) || record.target != target:
		return nil, fmt.Errorf("streamseal: the answer was signed for %q, not %q", record.target, target)
	case record.algorithm != Algorithm || len(record.signature) != pqcrypto.MLDSA65SignatureSize:
		return nil, fmt.Errorf("streamseal: algorithm %q with a %d-byte signature is not %s", record.algorithm, len(record.signature), Algorithm)
	case record.signedAtMs <= 0:
		return nil, errors.New("streamseal: SIGNED_AT_MS is not positive")
	}
	keySum := sha256.Sum256(publicKey)
	if !bytes.Equal(record.keySum, keySum[:]) {
		return nil, errors.New("streamseal: signed by a key that is not the trusted one")
	}
	if err := pqcrypto.MLDSA65Verify(publicKey, Statement(record.target, record.signedAtMs, record.length, record.sum, record.keySum), record.signature); err != nil {
		return nil, fmt.Errorf("streamseal: the signature does not verify: %w", err)
	}
	return &Verified{Covered: body[:last], SignedAtMs: record.signedAtMs}, nil
}

type ssgFields struct {
	target, algorithm      string
	signedAtMs             int64
	length                 uint64
	sum, keySum, signature []byte
}

// readSSG reads a $SSG root, refusing one whose offsets run outside it.
func readSSG(frame []byte) (fields ssgFields, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("streamseal: the $SSG frame is malformed: %v", r)
		}
	}()
	record := SSG.GetRootAsSSG(frame, 0)
	fields = ssgFields{
		target:     string(record.REQUEST_TARGET()),
		algorithm:  string(record.SIGNATURE_ALGORITHM()),
		signedAtMs: record.SIGNED_AT_MS(),
		length:     record.STREAM_LENGTH(),
		sum:        record.STREAM_SHA256Bytes(),
		keySum:     record.SIGNER_KEY_SHA256Bytes(),
		signature:  record.SIGNATUREBytes(),
	}
	if len(fields.sum) != sha256.Size || len(fields.keySum) != sha256.Size {
		return fields, errors.New("streamseal: STREAM_SHA256 and SIGNER_KEY_SHA256 are 32 bytes")
	}
	return fields, nil
}
