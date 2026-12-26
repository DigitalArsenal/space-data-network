package sds

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/FET"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// Encrypted records (SDS $FET, stack #829). An encrypted $EPM has the file
// identifier "#EPM" and is stored, sent and queried as schema
// "EPM_SEALED.fbs"; the same holds for every standard. FlatSQL encrypts and
// opens them. What is here needs no reader's key: the names, a frame's parts
// and the check of its signature.

const (
	sealedSuffix        = "_SEALED"
	sealedTrailerMagic  = "$FET"
	sealedFooterSize    = 16 // $FET length, signature length, trailer length, "$FET"
	sealedTagSize       = 16
	sealedSignatureSize = 3309 // ML-DSA-65
	sealedMaxReaders    = 64
)

// ErrSealedRecord refuses an encrypted record whose trailer is missing,
// damaged or not signed by the key it names.
var ErrSealedRecord = errors.New("not a valid encrypted record")

// SealedSchemaName is the schema of a standard's encrypted records:
// "EPM_SEALED.fbs" for "EPM.fbs".
func SealedSchemaName(schemaName string) string {
	return strings.TrimSuffix(schemaName, ".fbs") + sealedSuffix + ".fbs"
}

// SealedBase is the standard whose encrypted records schemaName names:
// "EPM.fbs" for "EPM_SEALED.fbs" (the ".fbs" is optional and kept as given).
func SealedBase(schemaName string) (string, bool) {
	name, file := strings.CutSuffix(schemaName, ".fbs")
	base, sealed := strings.CutSuffix(name, sealedSuffix)
	if !sealed || base == "" {
		return "", false
	}
	if file {
		base += ".fbs"
	}
	return base, true
}

// FileIdentifierOf is the identifier a type's records carry: "$OMM" for
// "OMM.fbs", "#OMM" for "OMM_SEALED.fbs".
func FileIdentifierOf(schemaName string) string {
	if standard, sealed := SealedBase(schemaName); sealed {
		return "#" + strings.TrimSuffix(standard, ".fbs")
	}
	return "$" + strings.TrimSuffix(schemaName, ".fbs")
}

// BareRecord is a record without its size prefix, if it has one.
func BareRecord(data []byte) []byte {
	if inner, ok := sizePrefixedPayload(data); ok {
		return inner
	}
	return data
}

// SealedRecord is what an encrypted record shows without a key.
type SealedRecord struct {
	SignerKeyID [sha256.Size]byte // SHA-256 of the writer's public signing key
	Readers     int
	record      []byte
	signed      []byte // record | $FET | tag
	signature   []byte
	spans       [][2]int // offset and length of every encrypted part
}

// ParseSealedRecord reads the frame of an encrypted record of any standard,
// with or without its size prefix.
func ParseSealedRecord(data []byte) (*SealedRecord, error) {
	data = BareRecord(data)
	refuse := func(why string) (*SealedRecord, error) { return nil, fmt.Errorf("%w: %s", ErrSealedRecord, why) }
	n := len(data)
	if n < minFlatBufferLength+sealedFooterSize || string(data[n-4:]) != sealedTrailerMagic || data[4] != '#' {
		return refuse("no trailer")
	}
	fetLen := int64(binary.LittleEndian.Uint32(data[n-16:]))
	sigLen := int64(binary.LittleEndian.Uint32(data[n-12:]))
	size := int64(binary.LittleEndian.Uint32(data[n-8:]))
	want := (fetLen+sealedTagSize+sealedSignatureSize+7)&^7 + sealedFooterSize
	if sigLen != sealedSignatureSize || size != want || size > int64(n)-minFlatBufferLength {
		return refuse("trailer sizes")
	}
	at := n - int(size)
	for _, b := range data[at+int(fetLen)+sealedTagSize+sealedSignatureSize : n-sealedFooterSize] {
		if b != 0 {
			return refuse("padding")
		}
	}
	fetBytes := data[at : at+int(fetLen)]
	// A copy, so that the FlatBuffer sits at its own alignment.
	if err := VerifyBareStructure("FET.fbs", bytes.Clone(fetBytes)); err != nil {
		return refuse("$FET: " + err.Error())
	}
	fet := FET.GetRootAsFET(fetBytes, 0)
	if fet.SIGNER_KEY_IDLength() != sha256.Size || fet.READERSLength() == 0 || fet.READERSLength() > sealedMaxReaders {
		return refuse("$FET")
	}
	signature := at + int(fetLen) + sealedTagSize
	r := &SealedRecord{Readers: fet.READERSLength(), record: data[:at], signed: data[:signature], signature: data[signature : signature+sealedSignatureSize]}
	copy(r.SignerKeyID[:], fet.SIGNER_KEY_IDBytes())
	var span FET.FETSpan
	end := int64(minFlatBufferLength) // the root offset and the identifier are never encrypted
	for i := 0; i < fet.SPANSLength(); i++ {
		if !fet.SPANS(&span, i) || int64(span.OFFSET()) < end || span.LENGTH() == 0 || int64(span.OFFSET())+int64(span.LENGTH()) > int64(at) {
			return refuse("$FET spans")
		}
		end = int64(span.OFFSET()) + int64(span.LENGTH())
		r.spans = append(r.spans, [2]int{int(span.OFFSET()), int(span.LENGTH())})
	}
	return r, nil
}

// Blanked is the record as one of the standard's records in the clear, bare,
// with zeros where the encrypted bytes are. It reads safely, and only its
// readable fields mean anything.
func (r *SealedRecord) Blanked() []byte {
	out := bytes.Clone(r.record)
	out[4] = '$'
	for _, s := range r.spans {
		clear(out[s[0] : s[0]+s[1]])
	}
	return out
}

// Signature is the writer's ML-DSA-65 signature and the bytes it is over.
func (r *SealedRecord) Signature() (message, signature []byte) {
	digest := sha256.Sum256(r.signed)
	return append([]byte("sdn-sealed-record/1"), digest[:]...), r.signature
}

// Verify checks the record's signature against the writer's ML-DSA-65 public
// key, which must be the one the record names.
func (r *SealedRecord) Verify(publicKey []byte) error {
	if sha256.Sum256(publicKey) != r.SignerKeyID {
		return fmt.Errorf("%w: it names another signing key", ErrSealedRecord)
	}
	message, signature := r.Signature()
	if err := pqcrypto.MLDSA65Verify(publicKey, message, signature); err != nil {
		return fmt.Errorf("%w: signature: %v", ErrSealedRecord, err)
	}
	return nil
}
