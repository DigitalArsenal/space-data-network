package ecies

// Post-quantum $ENC (DigitalArsenal/spacedatanetwork-stack#1629): SDS ENC
// 1.0.3 KEY_EXCHANGE X25519_MLKEM768 + SYMMETRIC AES_256_GCM + KEY_DERIVATION
// HKDF_SHA256.
//
//	ss    = X-Wing(X25519 + ML-KEM-768)            // internal/pqcrypto
//	K     = HKDF-SHA256(ikm = ss, salt = ∅, info = CONTEXT)
//	aad   = "sdn-enc-field-v1" || 0x00 || be16(fieldID) || RECIPIENT_KEY_ID
//	ct,tag = AES-256-GCM(K, nonce = NONCE_START (12 B), aad, plaintext)
//
// $ENC carries EPHEMERAL_PUBLIC_KEY (32 B X25519), KEM_CIPHERTEXT (1088 B
// ML-KEM-768), NONCE_START (12 B) and AUTH_TAG (16 B). The key schedule
// (HKDF-SHA256 over the X-Wing secret with the CONTEXT as info) is the one
// space-data-module-sdk 0.14.0 uses for $ENC 1.0.3. The AAD binds the field
// the ciphertext belongs to and the recipient key id; everything else in the
// header already feeds the key (CONTEXT through HKDF, both KEM ciphertexts
// through X-Wing). sdn-js src/ecies.ts implements the same bytes.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	enc "github.com/DigitalArsenal/spacedatastandards.org/lib/go/ENC"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// X25519MLKEM768 is the hybrid post-quantum key exchange (ENC value 3).
const X25519MLKEM768 = enc.KeyExchangeX25519_MLKEM768

// FieldAADLabel prefixes the GCM additional data of a post-quantum field.
const FieldAADLabel = "sdn-enc-field-v1"

// ErrClassicalRefused is pqcrypto.ErrClassicalRefused.
var ErrClassicalRefused = pqcrypto.ErrClassicalRefused

// RequirePQ refuses every key exchange but X25519_MLKEM768. Network-facing
// contracts ($RPC, multi-recipient delivery, protected publications) call it
// on both the seal and the open side: there is no classical fallback.
func RequirePQ(kx KeyExchange) error {
	if kx == X25519MLKEM768 {
		return nil
	}
	return fmt.Errorf("%w (got $ENC KEY_EXCHANGE %s)", ErrClassicalRefused, enc.EnumNamesKeyExchange[kx])
}

// FieldAAD is the GCM additional data for field fieldID.
func FieldAAD(fieldID uint16, recipientKeyID []byte) []byte {
	out := make([]byte, 0, len(FieldAADLabel)+3+len(recipientKeyID))
	out = append(out, FieldAADLabel...)
	out = append(out, 0)
	out = binary.BigEndian.AppendUint16(out, fieldID)
	return append(out, recipientKeyID...)
}

func sealFieldPQ(recipientPub, plaintext []byte, fieldID uint16, opts WrapOptions) (Header, []byte, error) {
	if opts.Context == "" {
		return Header{}, nil, errors.New("ecies: a post-quantum seal needs an explicit context")
	}
	ct, ss, err := pqcrypto.Encapsulate(recipientPub, opts.encapsSeed)
	if err != nil {
		return Header{}, nil, err
	}
	key, err := pqcrypto.DeriveAESKey(ss, opts.Context)
	zero(ss)
	if err != nil {
		return Header{}, nil, err
	}
	defer zero(key)
	nonce := make([]byte, pqcrypto.GCMNonceSize)
	if _, err := io.ReadFull(opts.reader(), nonce); err != nil {
		return Header{}, nil, err
	}
	rid := append([]byte(nil), opts.RecipientKeyID...)
	body, tag, err := pqcrypto.GCMSeal(key, nonce, FieldAAD(fieldID, rid), plaintext)
	if err != nil {
		return Header{}, nil, err
	}
	return Header{
		KeyExchange:    X25519MLKEM768,
		Symmetric:      enc.SymmetricAlgoAES_256_GCM,
		EphemeralPub:   append([]byte(nil), ct[:pqcrypto.X25519Size]...),
		KEMCiphertext:  append([]byte(nil), ct[pqcrypto.X25519Size:]...),
		NonceStart:     nonce,
		AuthTag:        tag,
		Context:        opts.Context,
		RecipientKeyID: rid,
	}, body, nil
}

func openFieldPQ(recipientSeed []byte, h Header, ciphertext []byte, fieldID uint16) ([]byte, error) {
	if h.Symmetric != enc.SymmetricAlgoAES_256_GCM {
		return nil, fmt.Errorf("ecies: X25519_MLKEM768 requires AES_256_GCM, got %s", enc.EnumNamesSymmetricAlgo[h.Symmetric])
	}
	if len(h.EphemeralPub) != pqcrypto.X25519Size || len(h.KEMCiphertext) != pqcrypto.MLKEM768CipherSize {
		return nil, errors.New("ecies: X25519_MLKEM768 header needs a 32-byte EPHEMERAL_PUBLIC_KEY and a 1088-byte KEM_CIPHERTEXT")
	}
	if len(h.NonceStart) != pqcrypto.GCMNonceSize || len(h.AuthTag) != pqcrypto.GCMTagSize {
		return nil, errors.New("ecies: AES_256_GCM header needs a 12-byte NONCE_START and a 16-byte AUTH_TAG")
	}
	ct := append(append(make([]byte, 0, pqcrypto.HybridCiphertextSize), h.EphemeralPub...), h.KEMCiphertext...)
	ss, err := pqcrypto.Decapsulate(recipientSeed, ct)
	if err != nil {
		return nil, err
	}
	key, err := pqcrypto.DeriveAESKey(ss, h.Context)
	zero(ss)
	if err != nil {
		return nil, err
	}
	defer zero(key)
	return pqcrypto.GCMOpen(key, h.NonceStart, FieldAAD(fieldID, h.RecipientKeyID), ciphertext, h.AuthTag)
}

// BuildENC serializes a Header as a standalone $ENC buffer (VERSION 1).
func BuildENC(h Header) []byte {
	b := flatbuffers.NewBuilder(256 + len(h.KEMCiphertext))
	vec := func(v []byte) flatbuffers.UOffsetT {
		if len(v) == 0 {
			return 0
		}
		return b.CreateByteVector(v)
	}
	ephOff := b.CreateByteVector(h.EphemeralPub)
	nonceOff := b.CreateByteVector(h.NonceStart)
	ridOff := vec(h.RecipientKeyID)
	ctxOff := b.CreateString(h.Context)
	kemOff := vec(h.KEMCiphertext)
	tagOff := vec(h.AuthTag)
	enc.ENCStart(b)
	enc.ENCAddVERSION(b, 1)
	enc.ENCAddKEY_EXCHANGE(b, h.KeyExchange)
	enc.ENCAddSYMMETRIC(b, h.Symmetric)
	enc.ENCAddKEY_DERIVATION(b, enc.KDFHKDF_SHA256)
	enc.ENCAddEPHEMERAL_PUBLIC_KEY(b, ephOff)
	enc.ENCAddNONCE_START(b, nonceOff)
	if ridOff != 0 {
		enc.ENCAddRECIPIENT_KEY_ID(b, ridOff)
	}
	enc.ENCAddCONTEXT(b, ctxOff)
	if kemOff != 0 {
		enc.ENCAddKEM_CIPHERTEXT(b, kemOff)
	}
	if tagOff != 0 {
		enc.ENCAddAUTH_TAG(b, tagOff)
	}
	enc.FinishENCBuffer(b, enc.ENCEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

// SymmetricAlgo is ENC.SymmetricAlgo.
type SymmetricAlgo = enc.SymmetricAlgo

// AES256GCM is the authenticated symmetric the post-quantum path uses.
const AES256GCM = enc.SymmetricAlgoAES_256_GCM
