package sds

import (
	"encoding/binary"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
)

// epmReadable are the vtable slots of the $EPM fields that stay in the clear
// in an encrypted one: KEYS, MULTIFORMAT_ADDRESS, SIGNATURE_TIMESTAMP,
// CHAIN_PROOFS, ENTITY_TYPE, SIGNATURE_ALGORITHM, REVISION_SEQ,
// PREVIOUS_EPM_CID, EXPIRES_AT_MS, REVOKED, TRANSPORT_BINDING_SIGNATURE.
var epmReadable = map[int]bool{13: true, 14: true, 16: true, 17: true, 18: true, 19: true, 30: true, 31: true, 32: true, 33: true, 34: true}

// EPMView is an $EPM as anyone may read it, size-prefixed: a record in the
// clear as it is, an encrypted one with every encrypted field absent. The
// view of an encrypted record carries no signature; check the record itself.
// It is nil when the bytes are neither.
func EPMView(data []byte) []byte {
	bare := BareRecord(data)
	if len(bare) < minFlatBufferLength {
		return nil
	}
	switch string(bare[4:8]) {
	case "$EPM":
		if len(bare) < len(data) {
			return data
		}
		return SizePrefixed(bare)
	case "#EPM":
	default:
		return nil
	}
	sealed, err := ParseSealedRecord(bare)
	if err != nil {
		return nil
	}
	view := sealed.Blanked()
	if VerifyBareStructure("EPM.fbs", view) != nil {
		return nil
	}
	root := int64(binary.LittleEndian.Uint32(view))
	vtable := root - int64(int32(binary.LittleEndian.Uint32(view[root:])))
	fields := (int(binary.LittleEndian.Uint16(view[vtable:])) - 4) / 2
	for slot := 0; slot < fields; slot++ {
		if !epmReadable[slot] {
			binary.LittleEndian.PutUint16(view[vtable+4+int64(2*slot):], 0)
		}
	}
	return SizePrefixed(view)
}

func SizePrefixed(record []byte) []byte {
	out := make([]byte, sizePrefixLength+len(record))
	binary.LittleEndian.PutUint32(out, uint32(len(record)))
	copy(out[sizePrefixLength:], record)
	return out
}

// ReadEPM is the $EPM anyone may read in data (EPMView), or nil.
func ReadEPM(data []byte) *EPM.EPM {
	view := EPMView(data)
	if view == nil {
		return nil
	}
	return EPM.GetSizePrefixedRootAsEPM(view, 0)
}
