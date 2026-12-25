package format4

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// Encrypted records (SDS $FET, stack #829). The engine encrypts and opens; the
// node supplies random bytes and signs. typ is the encrypted type
// ("EPM_SEALED"), which must be registered.

const (
	exportSealedRecord = "flatsql_sealed_record"

	sealedSeal int32 = 1
	sealedOpen int32 = 2

	readerKeySize     = 96 // X25519 key and ML-KEM-768 seed (pqcrypto.HybridPublicKey's argument)
	randomRecordKey   = 32
	randomPerReader   = 76
	maxReaderKeys     = 16
	sealedSignatureSz = 3309
)

// ErrNotSealable is the engine's refusal to encrypt or read a record, with
// its reason.
var ErrNotSealable = errors.New("encrypted record refused")

func (e *Engine) sealedRecord(op int32, in []byte) (map[uint16][]byte, int32, error) {
	if err := e.live("sealed_record"); err != nil {
		return nil, 0, err
	}
	ctl, ok := e.ctl.(interface {
		ControlRequest(export string, op int32, in []byte) ([]byte, int32, error)
	})
	if !ok {
		return nil, 0, errors.New("format5: this engine has no encrypted records")
	}
	var out []byte
	rc, err := e.control(func() (rc int32, err error) {
		out, rc, err = ctl.ControlRequest(exportSealedRecord, op, in)
		return rc, err
	})
	clear(in) // it may hold keys
	if err != nil {
		return nil, 0, fmt.Errorf("format5: sealed_record: %w", err)
	}
	tags := map[uint16][]byte{}
	for b := out; len(b) >= 6; {
		n := int(binary.LittleEndian.Uint32(b[2:]))
		if n > len(b)-6 {
			return nil, 0, errors.New("format5: sealed_record: malformed answer")
		}
		tags[binary.LittleEndian.Uint16(b)] = b[6 : 6+n]
		b = b[6+n:]
	}
	if rc < 0 {
		if why := tags[9]; len(why) > 0 {
			return nil, rc, fmt.Errorf("%w: %s", ErrNotSealable, why)
		}
		return nil, rc, &StatusError{Op: "sealed_record", Status: rc}
	}
	return tags, rc, nil
}

// Seal encrypts a record in the clear for its readers (public keys of 1,216
// bytes) and signs it. It returns the size-prefixed frame.
func (e *Engine) Seal(typ string, record []byte, readers [][]byte, signerKeyID [32]byte, sign func(message []byte) ([]byte, error)) ([]byte, error) {
	var keys []byte
	for _, r := range readers {
		if err := pqcrypto.ValidateHybridPublicKey(r); err != nil {
			return nil, fmt.Errorf("%w: a reader's key: %v", ErrNotSealable, err)
		}
		keys = append(keys, r...)
	}
	random := make([]byte, randomRecordKey+randomPerReader*len(readers))
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	in := tlvText(nil, 1, typ)
	in = tlvBytes(in, 2, record)
	in = tlvBytes(in, 3, keys)
	in = tlvBytes(in, 4, signerKeyID[:])
	in = tlvBytes(in, 5, random)
	clear(random)
	out, _, err := e.sealedRecord(sealedSeal, in)
	if err != nil {
		return nil, err
	}
	signature, err := sign(out[7])
	if err != nil {
		return nil, fmt.Errorf("sign the encrypted record: %w", err)
	}
	frame := out[2]
	at := uint64(binary.LittleEndian.Uint32(out[6]))
	if len(signature) != sealedSignatureSz || at+sealedSignatureSz > uint64(len(frame)) {
		return nil, fmt.Errorf("%w: an ML-DSA-65 signature has %d bytes, not %d", ErrNotSealable, sealedSignatureSz, len(signature))
	}
	copy(frame[at:], signature)
	return frame, nil
}

// OpenSealed returns the size-prefixed record in the clear, or nil when none
// of the keys (96 bytes each) opens the frame.
func (e *Engine) OpenSealed(typ string, frame []byte, readerKeys [][]byte) ([]byte, error) {
	keys, err := joinReaderKeys(readerKeys)
	if err != nil {
		return nil, err
	}
	defer clear(keys)
	in := tlvText(make([]byte, 0, len(typ)+len(frame)+len(keys)+3*6), 1, typ)
	in = tlvBytes(in, 2, frame)
	in = tlvBytes(in, 3, keys)
	out, rc, err := e.sealedRecord(sealedOpen, in)
	if err != nil || rc != 1 {
		return nil, err
	}
	return out[2], nil
}

func joinReaderKeys(keys [][]byte) ([]byte, error) {
	if len(keys) == 0 || len(keys) > maxReaderKeys {
		return nil, fmt.Errorf("format5: %d reader keys, 1 to %d are taken", len(keys), maxReaderKeys)
	}
	out := make([]byte, 0, len(keys)*readerKeySize)
	for _, k := range keys {
		if len(k) != readerKeySize {
			clear(out)
			return nil, fmt.Errorf("format5: a reader key has %d bytes, not %d", readerKeySize, len(k))
		}
		out = append(out, k...)
	}
	return out, nil
}

// keyedRequest puts the reader keys of a statement before its request.
func keyedRequest(keys [][]byte, request []byte) ([]byte, error) {
	joined, err := joinReaderKeys(keys)
	if err != nil {
		return nil, err
	}
	defer clear(joined)
	out := make([]byte, 8, 8+len(joined)+len(request))
	binary.LittleEndian.PutUint32(out, uint32(len(joined)))
	return append(append(out, joined...), request...), nil
}
