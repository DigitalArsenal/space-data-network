package ecies

import (
	"bytes"
	"errors"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

func TestPQWrapUnwrap(t *testing.T) {
	seed, pub, err := pqcrypto.GenerateHybrid()
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	encBytes, kmfBytes, err := Wrap(pub, key, WrapOptions{KeyExchange: X25519MLKEM768, RecipientKeyID: []byte("rk")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unwrap(seed, encBytes, kmfBytes, "")
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unwrap: %v", err)
	}
	// Wrong recipient: GCM refuses instead of returning garbage.
	other, _, _ := pqcrypto.GenerateHybrid()
	if _, err := Unwrap(other, encBytes, kmfBytes, ""); err == nil {
		t.Fatal("wrong recipient unwrapped")
	}
}

func TestPQSealFieldTamperAndContext(t *testing.T) {
	seed, pub, _ := pqcrypto.GenerateHybrid()
	h, ct, err := SealField(pub, []byte("payload"), 7, WrapOptions{KeyExchange: X25519MLKEM768, Context: "ctx"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.KEMCiphertext) != 1088 || len(h.EphemeralPub) != 32 || len(h.AuthTag) != 16 || len(h.NonceStart) != 12 {
		t.Fatalf("header sizes %d %d %d %d", len(h.KEMCiphertext), len(h.EphemeralPub), len(h.AuthTag), len(h.NonceStart))
	}
	pt, err := OpenField(seed, h, ct, 7, "ctx")
	if err != nil || string(pt) != "payload" {
		t.Fatalf("open: %v", err)
	}
	if _, err := OpenField(seed, h, ct, 8, "ctx"); err == nil {
		t.Fatal("opened as another field")
	}
	bad := h
	bad.Context = "other"
	if _, err := OpenField(seed, bad, ct, 7, ""); err == nil {
		t.Fatal("opened under another context")
	}
	ct[0] ^= 1
	if _, err := OpenField(seed, h, ct, 7, "ctx"); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
}

func TestWrapForRecipientsRefusesClassical(t *testing.T) {
	_, err := WrapForRecipients(make([]byte, 32), []Recipient{{PublicKey: make([]byte, 32), KeyExchange: X25519}}, "ctx")
	if !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("classical recipient: %v", err)
	}
	_, pub, _ := pqcrypto.GenerateHybrid()
	if _, err := WrapForRecipients(make([]byte, 32), []Recipient{{PublicKey: pub[:32], KeyExchange: X25519MLKEM768}}, "ctx"); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("32-byte key under X25519_MLKEM768: %v", err)
	}
}
