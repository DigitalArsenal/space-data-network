package caps

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"

	EPM "github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	PNM "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNM"
)

const (
	testSelfID     = "16Uiu2HAm1LbvwjEHW2GDP2ZQZvwHLZrz2jbYoRLQmJEQ3wZ5Fm45"
	testProviderID = "16Uiu2HAm9oK2jAeVC2RMESFcYfq7BKGp2K2CCDxzoKhB5s9vpbj3"
)

// buildTestEPM returns a size-prefixed $EPM buffer.
func buildTestEPM(t *testing.T, dn string) []byte {
	t.Helper()
	b := flatbuffers.NewBuilder(256)
	dnOff := b.CreateString(dn)
	EPM.EPMStart(b)
	EPM.EPMAddDN(b, dnOff)
	EPM.EPMAddENTITY_TYPE(b, EPM.EntityTypeNode)
	b.FinishSizePrefixedWithFileIdentifier(EPM.EPMEnd(b), []byte(EPM.EPMIdentifier))
	return b.FinishedBytes()
}

// buildSignedTestPNM returns a size-prefixed $PNM carrying a REAL Ed25519
// signature over the dataset-publication payload ("SDN-DPM-PNM\x00" +
// FILE_ID + "\x00" + CID), matching storage.BuildDatasetPublicationPNM.
func buildSignedTestPNM(t *testing.T, key ed25519.PrivateKey, fileID, cid, ts string) []byte {
	t.Helper()
	payload := make([]byte, 0, len(fileID)+len(cid)+16)
	payload = append(payload, []byte("SDN-DPM-PNM\x00")...)
	payload = append(payload, fileID...)
	payload = append(payload, 0)
	payload = append(payload, cid...)
	signature := ed25519.Sign(key, payload)

	b := flatbuffers.NewBuilder(512)
	fileIDOff := b.CreateString(fileID)
	cidOff := b.CreateString(cid)
	tsOff := b.CreateString(ts)
	fileNameOff := b.CreateString("dataset.fsql")
	sigOff := b.CreateString(hex.EncodeToString(signature))
	sigTypeOff := b.CreateString("Ed25519")
	PNM.PNMStart(b)
	PNM.PNMAddFILE_ID(b, fileIDOff)
	PNM.PNMAddCID(b, cidOff)
	PNM.PNMAddPUBLISH_TIMESTAMP(b, tsOff)
	PNM.PNMAddFILE_NAME(b, fileNameOff)
	PNM.PNMAddSIGNATURE(b, sigOff)
	PNM.PNMAddSIGNATURE_TYPE(b, sigTypeOff)
	b.FinishSizePrefixedWithFileIdentifier(PNM.PNMEnd(b), []byte(PNM.PNMIdentifier))
	return b.FinishedBytes()
}

// publisherKeyBytes encodes an Ed25519 public key the way the node hands
// publisher keys to the capability: libp2p protobuf (crypto.MarshalPublicKey),
// never the raw 32 bytes.
func publisherKeyBytes(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	key, err := libp2pcrypto.UnmarshalEd25519PublicKey(pub)
	if err != nil {
		t.Fatalf("unmarshal ed25519 public key: %v", err)
	}
	raw, err := libp2pcrypto.MarshalPublicKey(key)
	if err != nil {
		t.Fatalf("marshal publisher key: %v", err)
	}
	return raw
}

func latestStreamFixtureBytes() []byte {
	// Two aligned size-prefixed frames (content irrelevant to the cap).
	frame := func(payload string) []byte {
		out := make([]byte, 4+len(payload))
		binary.LittleEndian.PutUint32(out, uint32(len(payload)))
		copy(out[4:], payload)
		return out
	}
	return append(frame("record-1"), frame("record-2")...)
}
