package license

// SDS protected-publication artifacts.
//
// Every artifact the module-SDK publication lane writes is
//
//	ciphertext || <symmetric trailer> || REC(flatbuffer) || uint32le(REC len) || "$REC"
//
// i.e. the payload with an SDS $REC record collection appended and a fixed
// 8-byte footer. The record collection carries an $ENC record describing how
// the payload was sealed (X25519 ephemeral key + ML-KEM-768 ciphertext, nonce,
// KDF context, GCM tag) and
// optionally $MBL / $PNM records describing the bundle and its publication.
//
// POST-QUANTUM ONLY (DigitalArsenal/spacedatanetwork-stack#1629, zero backward
// compatibility): the $ENC record must say KEY_EXCHANGE X25519_MLKEM768,
// SYMMETRIC AES_256_GCM, KEY_DERIVATION HKDF_SHA256 and carry KEM_CIPHERTEXT
// (1088 B) and AUTH_TAG (16 B), exactly as space-data-module-sdk 0.14.0 writes
// it. A classical X25519 record — either generation, GCM or CTR — is refused
// by name (ErrClassicalRefused), never decrypted.
//
// The recipient key is NOT the node identity. Each artifact is sealed to the
// per-plugin 96-byte X25519+ML-KEM-768 seed stored beside it as `bundle.key`, which the
// registry already reads for the grant lane (ReadBundleKey). Key resolution
// therefore lives here, in the registry that owns the directory, rather than in
// the four callers of DecryptBundle.
//
// The canonical implementation this mirrors is
// space-data-module-sdk/src/transport/pki.js :: decryptProtectedBytes. The one
// byte-exact obligation is the AAD: the GCM AAD is the $ENC record RE-ENCODED
// as a standalone $ENC buffer, so encodeENCRecord below must reproduce the JS
// builder's output bit for bit. protected_publication_test.go pins that against
// real artifacts pulled off the delivery node.
//
// ORDINAL WARNING (Janus, binding, 2026-08-07): the RecordType union ordinals
// are NOT wire-stable — they have renumbered at least three times, and the
// 2026-07-10 generation of artifacts on the delivery node carries MBL=67
// ENC=34 PNM=98 against today's very different numbering. The only stable
// discriminator is Record.standard, the string. Nothing here reads value_type.

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	encsds "github.com/DigitalArsenal/spacedatastandards.org/lib/go/ENC"
	recsds "github.com/DigitalArsenal/spacedatastandards.org/lib/go/REC"
	flatbuffers "github.com/google/flatbuffers/go"
	"golang.org/x/crypto/hkdf"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// The REC record collection is walked with the raw flatbuffers table API rather
// than the generated $REC package, for two independent reasons:
//
//  1. The generated package DOES NOT COMPILE at the pin this repo vendors
//     (lib/go v1.177.0): REC/PRW.go, REC/SDL.go and REC/SPP.go each redeclare a
//     method. That is the Go-side twin of the C++ $CES `MAX` enum collision
//     Janus hit, and it is filed as sds-go-rec-package-duplicate-methods. The
//     node cannot import $REC today even if it wanted to.
//  2. Walking the table directly means nothing here can accidentally start
//     depending on a union ordinal — the exact drift JANUS's ABI ruling
//     forbids. Only `standard` and the union's value offset are read.
//
// Field slots, from the generated accessors (vtable offsets 4, 6, 8 == slots
// 0, 1, 2): REC { version:string, RECORDS:[Record] };
// Record { value_type:union tag, value:union table, standard:string }.
const (
	recVTOffsetRecords    = flatbuffers.VOffsetT(6)
	recordVTOffsetValue   = flatbuffers.VOffsetT(6)
	recordVTOffsetStandrd = flatbuffers.VOffsetT(8)
)

const (
	// publicationTrailerMagic is the 4-byte footer sentinel. It is the SDS $REC
	// file identifier reused as a trailer marker.
	publicationTrailerMagic = "$REC"
	// publicationFooterLength is uint32le(record collection length) + magic.
	publicationFooterLength = 8
	// publicationGCMTagLength is the $ENC AUTH_TAG length.
	publicationGCMTagLength = 16

	// encStandard is the Record.standard string that selects the $ENC record.
	encStandard = "ENC"

	// AES_256_GCM, the only symmetric a protected publication may use (#1629;
	// the 2026-07-10 AES_256_CTR generation is classical and refused).
	symmetricAES256GCM = int8(1)

	keyExchangeX25519         = int8(encsds.KeyExchangeX25519)
	keyExchangeX25519MLKEM768 = int8(encsds.KeyExchangeX25519_MLKEM768)
	kdfHKDFSHA256             = int8(0)
)

// publicationENC is the decoded $ENC record. Byte fields keep their "absent vs
// empty" distinction only where the encoder cares: the JS encoder always emits
// the four byte-vector fields (empty when absent) and omits the two string
// fields when they are empty, so that is what encodeENCRecord reproduces.
type publicationENC struct {
	Version            byte
	KeyExchange        int8
	Symmetric          int8
	KeyDerivation      int8
	EphemeralPublicKey []byte
	NonceStart         []byte
	RecipientKeyID     []byte
	Context            string
	SchemaHash         []byte
	RootType           string
	Timestamp          uint64
	KEMCiphertext      []byte
	AuthTag            []byte
}

// hasPublicationTrailer reports whether data ends in a well-formed SDS $REC
// footer. It checks the magic only; parsePublicationTrailer does the bounds and
// flatbuffer validation, so a truncated or bogus trailer is a hard error rather
// than a silent fall-through to a legacy branch that would MAC the wrong bytes.
func hasPublicationTrailer(data []byte) bool {
	if len(data) < publicationFooterLength {
		return false
	}
	return string(data[len(data)-4:]) == publicationTrailerMagic
}

// parsePublicationTrailer splits data into the sealed payload and the REC
// record-collection bytes.
func parsePublicationTrailer(data []byte) (payload, recordCollection []byte, err error) {
	if !hasPublicationTrailer(data) {
		return nil, nil, errors.New("no $REC publication trailer")
	}
	footerAt := len(data) - publicationFooterLength
	recLen := binary.LittleEndian.Uint32(data[footerAt : footerAt+4])
	if uint64(recLen) > uint64(footerAt) {
		return nil, nil, fmt.Errorf("publication trailer length %d exceeds artifact body %d", recLen, footerAt)
	}
	start := footerAt - int(recLen)
	recordCollection = data[start:footerAt]
	if !flatbuffers.BufferHasIdentifier(recordCollection, publicationTrailerMagic) {
		return nil, nil, errors.New("publication trailer is not a $REC buffer")
	}
	return data[:start], recordCollection, nil
}

// rootTable opens the root table of a finished flatbuffer.
func rootTable(buf []byte) (flatbuffers.Table, error) {
	if len(buf) < 8 {
		return flatbuffers.Table{}, errors.New("flatbuffer is too short to hold a root table")
	}
	pos := flatbuffers.UOffsetT(flatbuffers.GetUOffsetT(buf))
	if uint64(pos) >= uint64(len(buf)) {
		return flatbuffers.Table{}, errors.New("flatbuffer root offset is out of range")
	}
	return flatbuffers.Table{Bytes: buf, Pos: pos}, nil
}

// selectENCRecord finds the $ENC record in a REC collection BY STANDARD STRING.
// Never by union ordinal: see the ORDINAL WARNING at the top of this file.
func selectENCRecord(recordCollection []byte) (*publicationENC, error) {
	collection, err := rootTable(recordCollection)
	if err != nil {
		return nil, err
	}
	recordsOffset := flatbuffers.UOffsetT(collection.Offset(recVTOffsetRecords))
	if recordsOffset == 0 {
		return nil, errors.New("publication trailer carries no records")
	}
	count := collection.VectorLen(recordsOffset)
	vectorStart := collection.Vector(recordsOffset)

	for i := 0; i < count; i++ {
		recordPos := collection.Indirect(vectorStart + flatbuffers.UOffsetT(i)*4)
		record := flatbuffers.Table{Bytes: collection.Bytes, Pos: recordPos}

		standardOffset := flatbuffers.UOffsetT(record.Offset(recordVTOffsetStandrd))
		if standardOffset == 0 || string(record.ByteVector(standardOffset+record.Pos)) != encStandard {
			continue
		}
		valueOffset := flatbuffers.UOffsetT(record.Offset(recordVTOffsetValue))
		if valueOffset == 0 {
			return nil, errors.New("$ENC record has no value table")
		}
		var table flatbuffers.Table
		record.Union(&table, valueOffset)

		var enc encsds.ENC
		enc.Init(table.Bytes, table.Pos)
		return &publicationENC{
			Version:            enc.VERSION(),
			KeyExchange:        int8(enc.KEY_EXCHANGE()),
			Symmetric:          int8(enc.SYMMETRIC()),
			KeyDerivation:      int8(enc.KEY_DERIVATION()),
			EphemeralPublicKey: append([]byte(nil), enc.EPHEMERAL_PUBLIC_KEYBytes()...),
			NonceStart:         append([]byte(nil), enc.NONCE_STARTBytes()...),
			RecipientKeyID:     append([]byte(nil), enc.RECIPIENT_KEY_IDBytes()...),
			Context:            string(enc.CONTEXT()),
			SchemaHash:         append([]byte(nil), enc.SCHEMA_HASHBytes()...),
			RootType:           string(enc.ROOT_TYPE()),
			Timestamp:          enc.TIMESTAMP(),
			KEMCiphertext:      append([]byte(nil), enc.KEM_CIPHERTEXTBytes()...),
			AuthTag:            append([]byte(nil), enc.AUTH_TAGBytes()...),
		}, nil
	}
	return nil, fmt.Errorf("publication trailer carries no %q record", encStandard)
}

// encodeENCRecord re-serializes the $ENC record as a standalone $ENC buffer.
//
// With the AUTH_TAG left empty this is the GCM AAD, so it must be
// byte-identical to the JS SDK's encodeEncRecord({ ...enc, authTag: null }).
// The field-creation order below (byte vectors and strings, then the table in
// field order) mirrors ENCT.pack() of spacedatastandards.org 1.318.0 exactly:
// EPHEMERAL_PUBLIC_KEY, NONCE_START, RECIPIENT_KEY_ID, CONTEXT, SCHEMA_HASH,
// ROOT_TYPE, KEM_CIPHERTEXT, AUTH_TAG. The scalar defaults mirror the
// generated adders (VERSION defaults to 1, the three enums to 0).
func encodeENCRecord(rec *publicationENC) []byte {
	b := flatbuffers.NewBuilder(256 + len(rec.KEMCiphertext))

	// The byte vectors are ALWAYS emitted, empty ones included: the JS encoder
	// normalizes an absent vector to [] and still creates it, so an omitted
	// slot here would change the vtable and break the AAD.
	ephemeralOffset := b.CreateByteVector(rec.EphemeralPublicKey)
	nonceOffset := b.CreateByteVector(rec.NonceStart)
	recipientKeyIDOffset := b.CreateByteVector(rec.RecipientKeyID)
	var contextOffset flatbuffers.UOffsetT
	if rec.Context != "" {
		contextOffset = b.CreateString(rec.Context)
	}
	schemaHashOffset := b.CreateByteVector(rec.SchemaHash)
	var rootTypeOffset flatbuffers.UOffsetT
	if rec.RootType != "" {
		rootTypeOffset = b.CreateString(rec.RootType)
	}
	kemOffset := b.CreateByteVector(rec.KEMCiphertext)
	authTagOffset := b.CreateByteVector(rec.AuthTag)

	encsds.ENCStart(b)
	b.PrependByteSlot(0, rec.Version, 1)
	b.PrependInt8Slot(1, rec.KeyExchange, 0)
	b.PrependInt8Slot(2, rec.Symmetric, 0)
	b.PrependInt8Slot(3, rec.KeyDerivation, 0)
	b.PrependUOffsetTSlot(4, ephemeralOffset, 0)
	b.PrependUOffsetTSlot(5, nonceOffset, 0)
	b.PrependUOffsetTSlot(6, recipientKeyIDOffset, 0)
	b.PrependUOffsetTSlot(7, contextOffset, 0)
	b.PrependUOffsetTSlot(8, schemaHashOffset, 0)
	b.PrependUOffsetTSlot(9, rootTypeOffset, 0)
	b.PrependUint64Slot(10, rec.Timestamp, 0)
	b.PrependUOffsetTSlot(11, kemOffset, 0)
	b.PrependUOffsetTSlot(12, authTagOffset, 0)
	root := encsds.ENCEnd(b)
	encsds.FinishENCBuffer(b, root)

	return append([]byte(nil), b.FinishedBytes()...)
}

// encAAD is the GCM additional data: the $ENC record without its AUTH_TAG.
func encAAD(rec *publicationENC) []byte {
	cp := *rec
	cp.AuthTag = nil
	return encodeENCRecord(&cp)
}

// derivePublicationKey is HKDF-SHA256 with an EMPTY salt and the ENC context
// string as info. Note this is deliberately NOT the removed classical plugin-bundle KDF, which
// uses a 32-zero-byte salt and the fixed "orbpro-plugin-v1" info — the two
// schedules are different and conflating them is what produced three weeks of
// "HMAC verification failed" on artifacts that were never V1.
func derivePublicationKey(sharedSecret []byte, context string) ([]byte, error) {
	key := make([]byte, 32)
	kdf := hkdf.New(sha256.New, sharedSecret, nil, []byte(context))
	if _, err := io.ReadFull(kdf, key); err != nil {
		return nil, fmt.Errorf("hkdf read: %w", err)
	}
	return key, nil
}

// decryptProtectedPublication opens an SDS protected-publication artifact with
// the recipient's 96-byte X25519+ML-KEM-768 seed.
func decryptProtectedPublication(data []byte, recipientSeed []byte) ([]byte, error) {
	payload, recordCollection, err := parsePublicationTrailer(data)
	if err != nil {
		return nil, err
	}
	rec, err := selectENCRecord(recordCollection)
	if err != nil {
		return nil, err
	}
	switch rec.KeyExchange {
	case keyExchangeX25519MLKEM768:
	case keyExchangeX25519:
		return nil, fmt.Errorf("protected publication $ENC KEY_EXCHANGE is X25519 (classical; re-encrypt to the recipient's 1216-byte hybrid key): %w", pqcrypto.ErrClassicalRefused)
	default:
		return nil, fmt.Errorf("unsupported $ENC key exchange %d (only X25519_MLKEM768 is supported)", rec.KeyExchange)
	}
	if rec.Symmetric != symmetricAES256GCM {
		return nil, fmt.Errorf("unsupported $ENC symmetric algorithm %d (only AES_256_GCM is supported)", rec.Symmetric)
	}
	if rec.KeyDerivation != kdfHKDFSHA256 {
		return nil, fmt.Errorf("unsupported $ENC key derivation %d (only HKDF_SHA256 is supported)", rec.KeyDerivation)
	}
	if len(rec.EphemeralPublicKey) != pqcrypto.X25519Size || len(rec.KEMCiphertext) != pqcrypto.MLKEM768CipherSize {
		return nil, fmt.Errorf("$ENC needs a 32-byte EPHEMERAL_PUBLIC_KEY and a %d-byte KEM_CIPHERTEXT", pqcrypto.MLKEM768CipherSize)
	}
	if len(rec.NonceStart) != pqcrypto.GCMNonceSize {
		return nil, fmt.Errorf("$ENC nonce must be 12 bytes, got %d", len(rec.NonceStart))
	}
	if len(rec.AuthTag) != publicationGCMTagLength {
		return nil, fmt.Errorf("$ENC AUTH_TAG must be %d bytes, got %d", publicationGCMTagLength, len(rec.AuthTag))
	}
	if len(recipientSeed) != pqcrypto.HybridSeedSize {
		return nil, fmt.Errorf("recipient key must be the %d-byte X25519+ML-KEM-768 seed, got %d bytes: %w", pqcrypto.HybridSeedSize, len(recipientSeed), pqcrypto.ErrClassicalRefused)
	}

	ct := append(append(make([]byte, 0, pqcrypto.HybridCiphertextSize), rec.EphemeralPublicKey...), rec.KEMCiphertext...)
	sharedSecret, err := pqcrypto.Decapsulate(recipientSeed, ct)
	if err != nil {
		return nil, fmt.Errorf("decapsulate: %w", err)
	}
	defer zeroBytes(sharedSecret)

	symmetricKey, err := derivePublicationKey(sharedSecret, rec.Context)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(symmetricKey)

	plaintext, err := pqcrypto.GCMOpen(symmetricKey, rec.NonceStart, encAAD(rec), payload, rec.AuthTag)
	if err != nil {
		return nil, fmt.Errorf("AES-256-GCM authentication failed: %w", err)
	}
	return plaintext, nil
}

// DecryptProtectedPublication opens the SDK REC/ENC publication envelope. The
// caller must authenticate the publication and authorize the recipient key.
func DecryptProtectedPublication(data, recipientPrivateKey []byte) (plain []byte, err error) {
	defer func() {
		if recover() != nil {
			plain = nil
			err = errors.New("malformed protected publication")
		}
	}()
	return decryptProtectedPublication(data, recipientPrivateKey)
}

// ProtectedPublicationContext is the SDK's default encryptBytesForRecipient context.
const ProtectedPublicationContext = "space-data-module-sdk/package"

// EncryptProtectedPublication seals plaintext to a 1,216-byte X25519+ML-KEM-768
// public key in the layout space-data-module-sdk encryptBytesForRecipient
// writes: ciphertext || REC{$ENC} || uint32le(REC len) || "$REC", with
// HKDF-SHA256(context) and AES-256-GCM over the re-encoded $ENC (AUTH_TAG
// empty) as AAD. It is what decryptProtectedPublication opens with the
// matching 96-byte seed.
func EncryptProtectedPublication(plaintext, recipientPublicKey []byte, context string) ([]byte, error) {
	if err := pqcrypto.ValidateHybridPublicKey(recipientPublicKey); err != nil {
		return nil, fmt.Errorf("recipient key: %w", err)
	}
	if context == "" {
		context = ProtectedPublicationContext
	}
	eseed := make([]byte, pqcrypto.HybridEncapsSeedSize)
	nonce := make([]byte, pqcrypto.GCMNonceSize)
	if _, err := io.ReadFull(pqcrypto.RandomReader, eseed); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(pqcrypto.RandomReader, nonce); err != nil {
		return nil, err
	}
	ct, shared, err := pqcrypto.Encapsulate(recipientPublicKey, eseed)
	zeroBytes(eseed)
	if err != nil {
		return nil, fmt.Errorf("encapsulate: %w", err)
	}
	defer zeroBytes(shared)
	key, err := derivePublicationKey(shared, context)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(key)

	rec := &publicationENC{
		Version:            1,
		KeyExchange:        keyExchangeX25519MLKEM768,
		Symmetric:          symmetricAES256GCM,
		KeyDerivation:      kdfHKDFSHA256,
		EphemeralPublicKey: ct[:pqcrypto.X25519Size],
		NonceStart:         nonce,
		Context:            context,
		Timestamp:          uint64(time.Now().UnixMilli()),
		KEMCiphertext:      ct[pqcrypto.X25519Size:],
	}
	ciphertext, tag, err := pqcrypto.GCMSeal(key, nonce, encAAD(rec), plaintext)
	if err != nil {
		return nil, err
	}
	rec.AuthTag = tag

	// The $ENC table nested in a REC collection; readers key on Record.standard,
	// the union ordinal is today's for completeness.
	encBuf := encodeENCRecord(rec)
	src := encsds.GetRootAsENC(encBuf, 0)
	b := flatbuffers.NewBuilder(len(encBuf) + 256)
	ephemeral := b.CreateByteVector(src.EPHEMERAL_PUBLIC_KEYBytes())
	nonceOff := b.CreateByteVector(src.NONCE_STARTBytes())
	recipient := b.CreateByteVector(src.RECIPIENT_KEY_IDBytes())
	contextOff := b.CreateString(string(src.CONTEXT()))
	schemaHash := b.CreateByteVector(src.SCHEMA_HASHBytes())
	kem := b.CreateByteVector(src.KEM_CIPHERTEXTBytes())
	authTag := b.CreateByteVector(src.AUTH_TAGBytes())
	encsds.ENCStart(b)
	b.PrependByteSlot(0, src.VERSION(), 1)
	b.PrependInt8Slot(1, int8(src.KEY_EXCHANGE()), 0)
	b.PrependInt8Slot(2, int8(src.SYMMETRIC()), 0)
	b.PrependInt8Slot(3, int8(src.KEY_DERIVATION()), 0)
	b.PrependUOffsetTSlot(4, ephemeral, 0)
	b.PrependUOffsetTSlot(5, nonceOff, 0)
	b.PrependUOffsetTSlot(6, recipient, 0)
	b.PrependUOffsetTSlot(7, contextOff, 0)
	b.PrependUOffsetTSlot(8, schemaHash, 0)
	b.PrependUint64Slot(10, src.TIMESTAMP(), 0)
	b.PrependUOffsetTSlot(11, kem, 0)
	b.PrependUOffsetTSlot(12, authTag, 0)
	encTable := encsds.ENCEnd(b)

	standard := b.CreateString(encStandard)
	b.StartObject(3)
	b.PrependByteSlot(0, byte(recsds.RecordTypeENC), 0)
	b.PrependUOffsetTSlot(1, encTable, 0)
	b.PrependUOffsetTSlot(2, standard, 0)
	record := b.EndObject()

	b.StartVector(4, 1, 4)
	b.PrependUOffsetT(record)
	records := b.EndVector(1)
	version := b.CreateString("1.0.0")
	b.StartObject(2)
	b.PrependUOffsetTSlot(0, version, 0)
	b.PrependUOffsetTSlot(1, records, 0)
	b.FinishWithFileIdentifier(b.EndObject(), []byte(publicationTrailerMagic))
	collection := b.FinishedBytes()

	out := make([]byte, 0, len(ciphertext)+len(collection)+publicationFooterLength)
	out = append(out, ciphertext...)
	out = append(out, collection...)
	footer := make([]byte, publicationFooterLength)
	binary.LittleEndian.PutUint32(footer, uint32(len(collection)))
	copy(footer[4:], publicationTrailerMagic)
	return append(out, footer...), nil
}
