// Authenticated AES-256-GCM + Post-Quantum X25519+ML-KEM-768 field encryption
// ("SDF2") and per-field $FSM encryption (#3359, T-07).
//
// Replaces unauthenticated AES-256-CTR + classical X25519 for protected data
// lanes and $FSM field streams so any 1-bit ciphertext tamper, AAD mismatch,
// or wrong recipient private key fails closed with an AEAD authentication error.
package encfield

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	magicV2        = "SDF2" // Authenticated AES-256-GCM + PQ X25519+ML-KEM-768
	frameVersion2  = byte(2)
	gcmNonceBytes  = 12
	gcmTagBytes    = 16
)

var (
	ErrPQAuthFailed     = errors.New("encfield: authenticated PQ-GCM verification failed")
	ErrPQInvalidFrame   = errors.New("encfield: invalid SDF2 authenticated frame")
)

// SealPQGCM encrypts every registered `(encrypted)` field of schemaName's
// FlatBuffers record using AES-256-GCM (authenticating schemaName, fieldID, and
// caller AAD) and wraps the 32-byte per-record key strictly for recipientPQPub
// using hybrid post-quantum X25519+ML-KEM-768 (pqcrypto.EciesPQEncrypt).
//
// Wire layout ("SDF2" v2):
//   [0..4)    magic "SDF2"
//   [4]       version 2
//   [5..9)    u32 BE len(pqWrappedKeyEnvelope)
//   [9..9+K)  pqWrappedKeyEnvelope (X25519+ML-KEM-768 sealing 32-byte key)
//   [..+4)    u32 BE numEncryptedFields
//   repeated numEncryptedFields:
//     u16 BE fieldID | [12]nonce | [16]gcmTag
//   [..+4)    u32 BE len(recordBytesWithCiphertextInPlace)
//   [...]     recordBytes (field vector bytes replaced with GCM ciphertext;
//             GCM tags verified out-of-band in the authenticated frame header)
func SealPQGCM(schemaName string, data []byte, recipientPQPub []byte, aad []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty record", ErrPQInvalidFrame)
	}
	if len(recipientPQPub) != pqcrypto.HybridPublicKeySize {
		return nil, fmt.Errorf("encfield: recipient PQ encryption public key must be %d bytes, got %d", pqcrypto.HybridPublicKeySize, len(recipientPQPub))
	}
	fields := EncryptedFields(schemaName)
	if len(fields) == 0 {
		return nil, fmt.Errorf("encfield: schema %q has no registered encrypted fields", schemaName)
	}

	recordKey := make([]byte, aesKeyBytes)
	if _, err := rand.Read(recordKey); err != nil {
		return nil, fmt.Errorf("encfield: random key: %w", err)
	}
	wrapAAD := buildPQWrapAAD(schemaName, aad)
	wrappedKey, err := pqcrypto.EciesPQEncrypt(recipientPQPub, wrapAAD, recordKey)
	if err != nil {
		return nil, fmt.Errorf("encfield: PQ key wrap: %w", err)
	}

	outRec := append([]byte(nil), data...)
	type fieldTagEntry struct {
		fieldID uint16
		nonce   [gcmNonceBytes]byte
		tag     [gcmTagBytes]byte
	}
	entries := make([]fieldTagEntry, 0, len(fields))
	for _, f := range fields {
		start, end, ok, err := locateByteVectorField(outRec, f.FieldID)
		if err != nil {
			return nil, fmt.Errorf("encfield: locate %s.%s: %w", schemaName, f.Name, err)
		}
		if !ok || start == end {
			continue
		}
		fk := derivePQFieldKey(recordKey, schemaName, f.FieldID)
		blk, err := aes.NewCipher(fk)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(blk)
		if err != nil {
			return nil, err
		}
		var ent fieldTagEntry
		ent.fieldID = f.FieldID
		if _, err := rand.Read(ent.nonce[:]); err != nil {
			return nil, err
		}
		fieldAAD := buildPQFieldAAD(schemaName, f.FieldID, aad)
		sealed := gcm.Seal(nil, ent.nonce[:], outRec[start:end], fieldAAD)
		ctLen := end - start
		copy(outRec[start:end], sealed[:ctLen])
		copy(ent.tag[:], sealed[ctLen:ctLen+gcmTagBytes])
		entries = append(entries, ent)
	}

	var buf bytes.Buffer
	buf.WriteString(magicV2)
	buf.WriteByte(frameVersion2)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(wrappedKey)))
	buf.Write(wrappedKey)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(entries)))
	for _, ent := range entries {
		_ = binary.Write(&buf, binary.BigEndian, ent.fieldID)
		buf.Write(ent.nonce[:])
		buf.Write(ent.tag[:])
	}
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(outRec)))
	buf.Write(outRec)
	// Bind the entire frame (including unencrypted FlatBuffers headers, vtables,
	// and metadata alongside all encrypted field ciphertexts & GCM tags) so
	// flipping ANY single bit anywhere in the SDF2 frame fails closed.
	frameMAC := computeSDF2FrameMAC(recordKey, schemaName, aad, buf.Bytes())
	buf.Write(frameMAC)
	return buf.Bytes(), nil
}

// OpenPQGCM decapsulates the PQ X25519+ML-KEM-768 key envelope with
// recipientPQSeed and verifies + decrypts every encrypted field with
// AES-256-GCM. Any 1-bit tamper anywhere in the frame or wrong key fails closed.
func OpenPQGCM(schemaName string, frame []byte, recipientPQSeed []byte, aad []byte) ([]byte, error) {
	if len(frame) < 17+sha256.Size || string(frame[:4]) != magicV2 || frame[4] != frameVersion2 {
		return nil, ErrPQInvalidFrame
	}
	body := frame[:len(frame)-sha256.Size]
	gotMAC := frame[len(frame)-sha256.Size:]

	off := 5
	wrapLen := int(binary.BigEndian.Uint32(body[off : off+4]))
	off += 4
	if wrapLen <= 0 || off+wrapLen+4 > len(body) {
		return nil, ErrPQInvalidFrame
	}
	wrappedKey := body[off : off+wrapLen]
	off += wrapLen

	wrapAAD := buildPQWrapAAD(schemaName, aad)
	recordKey, err := pqcrypto.EciesPQDecrypt(recipientPQSeed, wrapAAD, wrappedKey)
	if err != nil || len(recordKey) != aesKeyBytes {
		return nil, fmt.Errorf("%w: PQ key unwrap failed", ErrPQAuthFailed)
	}

	wantMAC := computeSDF2FrameMAC(recordKey, schemaName, aad, body)
	if !hmac.Equal(gotMAC, wantMAC) {
		return nil, fmt.Errorf("%w: SDF2 whole-frame MAC verification failed", ErrPQAuthFailed)
	}

	numEntries := int(binary.BigEndian.Uint32(body[off : off+4]))
	off += 4
	entrySize := 2 + gcmNonceBytes + gcmTagBytes
	if numEntries < 0 || off+numEntries*entrySize+4 > len(body) {
		return nil, ErrPQInvalidFrame
	}
	type fieldTagEntry struct {
		fieldID uint16
		nonce   []byte
		tag     []byte
	}
	entries := make([]fieldTagEntry, numEntries)
	for i := 0; i < numEntries; i++ {
		fid := binary.BigEndian.Uint16(body[off : off+2])
		off += 2
		nonce := body[off : off+gcmNonceBytes]
		off += gcmNonceBytes
		tag := body[off : off+gcmTagBytes]
		off += gcmTagBytes
		entries[i] = fieldTagEntry{fieldID: fid, nonce: nonce, tag: tag}
	}

	recLen := int(binary.BigEndian.Uint32(body[off : off+4]))
	off += 4
	if recLen <= 0 || off+recLen != len(body) {
		return nil, ErrPQInvalidFrame
	}
	rec := append([]byte(nil), body[off:off+recLen]...)

	for _, ent := range entries {
		start, end, ok, err := locateByteVectorField(rec, ent.fieldID)
		if err != nil || !ok {
			return nil, fmt.Errorf("%w: missing field %d", ErrPQAuthFailed, ent.fieldID)
		}
		fk := derivePQFieldKey(recordKey, schemaName, ent.fieldID)
		blk, err := aes.NewCipher(fk)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(blk)
		if err != nil {
			return nil, err
		}
		combined := make([]byte, 0, (end-start)+gcmTagBytes)
		combined = append(combined, rec[start:end]...)
		combined = append(combined, ent.tag...)
		fieldAAD := buildPQFieldAAD(schemaName, ent.fieldID, aad)
		pt, err := gcm.Open(nil, ent.nonce, combined, fieldAAD)
		if err != nil {
			return nil, fmt.Errorf("%w: AES-256-GCM tag failure on field %d", ErrPQAuthFailed, ent.fieldID)
		}
		copy(rec[start:end], pt)
	}
	return rec, nil
}

// FSMFieldCipher holds one authenticated AES-256-GCM encrypted $FSM field
// payload alongside its PQ-wrapped field key envelope.
type FSMFieldCipher struct {
	StreamID       string
	FieldPath      string
	KeyEpoch       string
	Nonce          []byte // 12 bytes
	Ciphertext     []byte // plaintext len bytes
	Tag            []byte // 16 bytes AES-256-GCM authentication tag
	AADHash        []byte // SHA-256 of canonical field AAD
	WrappedKeyPQ   []byte // X25519+ML-KEM-768 wrapped 32-byte field key
}

// SealFSMFieldPQGCM encrypts a single $FSM field value using AES-256-GCM and
// wraps the 32-byte key with hybrid PQ X25519+ML-KEM-768 for recipientPQPub.
func SealFSMFieldPQGCM(streamID, fieldPath, keyEpoch string, plaintext, recipientPQPub []byte) (*FSMFieldCipher, error) {
	if len(recipientPQPub) != pqcrypto.HybridPublicKeySize {
		return nil, fmt.Errorf("encfield: recipient PQ pub must be %d bytes", pqcrypto.HybridPublicKeySize)
	}
	fieldKey := make([]byte, aesKeyBytes)
	if _, err := rand.Read(fieldKey); err != nil {
		return nil, err
	}
	aad := []byte(fmt.Sprintf("sdn-fsm-gcm-v1|%s|%s|%s", streamID, fieldPath, keyEpoch))
	aadHash := sha256.Sum256(aad)
	wrapped, err := pqcrypto.EciesPQEncrypt(recipientPQPub, aadHash[:], fieldKey)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(fieldKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, plaintext, aad)
	ctLen := len(plaintext)
	return &FSMFieldCipher{
		StreamID:     streamID,
		FieldPath:    fieldPath,
		KeyEpoch:     keyEpoch,
		Nonce:        nonce,
		Ciphertext:   append([]byte(nil), sealed[:ctLen]...),
		Tag:          append([]byte(nil), sealed[ctLen:]...),
		AADHash:      append([]byte(nil), aadHash[:]...),
		WrappedKeyPQ: wrapped,
	}, nil
}

// OpenFSMFieldPQGCM unwraps the PQ field key and authenticates/decrypts the
// AES-256-GCM $FSM field payload.
func OpenFSMFieldPQGCM(fc *FSMFieldCipher, recipientPQSeed []byte) ([]byte, error) {
	if fc == nil || len(fc.Nonce) != gcmNonceBytes || len(fc.Tag) != gcmTagBytes {
		return nil, ErrPQInvalidFrame
	}
	aad := []byte(fmt.Sprintf("sdn-fsm-gcm-v1|%s|%s|%s", fc.StreamID, fc.FieldPath, fc.KeyEpoch))
	aadHash := sha256.Sum256(aad)
	if len(fc.AADHash) > 0 && !bytes.Equal(fc.AADHash, aadHash[:]) {
		return nil, fmt.Errorf("%w: AAD hash mismatch", ErrPQAuthFailed)
	}
	fieldKey, err := pqcrypto.EciesPQDecrypt(recipientPQSeed, aadHash[:], fc.WrappedKeyPQ)
	if err != nil || len(fieldKey) != aesKeyBytes {
		return nil, fmt.Errorf("%w: PQ field key unwrap failed", ErrPQAuthFailed)
	}
	blk, err := aes.NewCipher(fieldKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	combined := make([]byte, 0, len(fc.Ciphertext)+len(fc.Tag))
	combined = append(combined, fc.Ciphertext...)
	combined = append(combined, fc.Tag...)
	pt, err := gcm.Open(nil, fc.Nonce, combined, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: AES-256-GCM tag verification failed", ErrPQAuthFailed)
	}
	return pt, nil
}

func buildPQWrapAAD(schemaName string, aad []byte) []byte {
	h := sha256.New()
	h.Write([]byte("sdn-encfield-sdf2-wrap|"))
	h.Write([]byte(schemaName))
	h.Write([]byte("|"))
	h.Write(aad)
	return h.Sum(nil)
}

func buildPQFieldAAD(schemaName string, fieldID uint16, aad []byte) []byte {
	var fid [2]byte
	binary.BigEndian.PutUint16(fid[:], fieldID)
	out := make([]byte, 0, len("sdn-encfield-sdf2-field|")+len(schemaName)+3+len(aad))
	out = append(out, "sdn-encfield-sdf2-field|"...)
	out = append(out, schemaName...)
	out = append(out, '|')
	out = append(out, fid[:]...)
	out = append(out, aad...)
	return out
}

func derivePQFieldKey(recordKey []byte, schemaName string, fieldID uint16) []byte {
	info := fmt.Sprintf("sdn-encfield-sdf2-key|%s|%d", schemaName, fieldID)
	out := make([]byte, aesKeyBytes)
	_, _ = io.ReadFull(hkdf.New(sha256.New, recordKey, nil, []byte(info)), out)
	return out
}

func computeSDF2FrameMAC(recordKey []byte, schemaName string, aad []byte, body []byte) []byte {
	macKey := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha256.New, recordKey, nil, []byte("sdn-encfield-sdf2-mac|"+schemaName)), macKey)
	m := hmac.New(sha256.New, macKey)
	m.Write([]byte(schemaName))
	m.Write([]byte{0})
	m.Write(aad)
	m.Write([]byte{0})
	m.Write(body)
	return m.Sum(nil)
}
