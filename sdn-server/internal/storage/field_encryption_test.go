package storage

import (
	"testing"

	kmf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/KMF"
	flatbuffers "github.com/google/flatbuffers/go"
	"golang.org/x/crypto/curve25519"
)

func x25519PublicKeyForTest(priv []byte) ([]byte, error) {
	return curve25519.X25519(priv, curve25519.Basepoint)
}

// buildKMFRecordForTest constructs a fully populated $KMF FlatBuffers record
// (mirrors internal/encfield's own test helper) so storage-level tests can
// confirm fields other than KEY_BYTES survive the round trip untouched.
func buildKMFRecordForTest(t *testing.T, keyID string, keyBytes []byte, version uint32) []byte {
	t.Helper()
	b := flatbuffers.NewBuilder(256)
	keyIDOff := b.CreateString(keyID)
	keyBytesOff := b.CreateByteVector(keyBytes)
	kmf.KMFStart(b)
	kmf.KMFAddKEY_ID(b, keyIDOff)
	kmf.KMFAddROLE(b, 2)
	kmf.KMFAddALGORITHM(b, 5)
	kmf.KMFAddKEY_BYTES(b, keyBytesOff)
	kmf.KMFAddVERSION(b, version)
	root := kmf.KMFEnd(b)
	kmf.FinishKMFBuffer(b, root)
	return append([]byte(nil), b.FinishedBytes()...)
}
