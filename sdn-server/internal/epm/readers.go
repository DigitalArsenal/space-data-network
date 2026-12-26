package epm

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/OGR"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// An encrypted record does not say who can read it, so whoever signs an EPM
// keeps the list to write the next revision for the same people: a $OGR
// record, encrypted for the signer alone, beside the EPM.

const ogrSchema = "OGR.fbs"

var errNoReaders = errors.New("the list of who reads the profile is missing")

// Reader is someone an EPM's details are encrypted for.
type Reader struct {
	ID  string // peer ID, or the signing key of an account
	Key []byte // X25519 and ML-KEM-768 public key, 1,216 bytes
}

// Sharing is who can read the details of an EPM. Its public keys are always
// in the clear.
type Sharing struct {
	// Clear sends the details unencrypted.
	Clear bool
	// Readers can open encrypted details, besides their owner.
	Readers []Reader
}

// Equal reports whether the same readers can read the same way.
func (s Sharing) Equal(other Sharing) bool {
	if s.Clear != other.Clear || len(s.Readers) != len(other.Readers) {
		return false
	}
	for i, r := range s.Readers {
		if r.ID != other.Readers[i].ID || !bytes.Equal(r.Key, other.Readers[i].Key) {
			return false
		}
	}
	return true
}

func (s Sharing) keys() [][]byte {
	keys := make([][]byte, len(s.Readers))
	for i, r := range s.Readers {
		keys[i] = r.Key
	}
	return keys
}

func readersGroup(owner string) string { return owner + "/epm-readers" }

// saveReaders files the readers of the owner's EPM from its given revision on.
func saveReaders(store *storage.FlatSQLStore, tags storage.SourceTags, owner string, id *pqcrypto.Identity, revision uint64, readers []Reader) error {
	group, created := readersGroup(owner), uint64(time.Now().UnixMilli())
	recordID := fmt.Sprintf("%s/%d", group, revision)
	nodes := make([]any, len(readers))
	for i, r := range readers {
		node := map[string]any{"PUBLIC_KEY": hex.EncodeToString(r.Key), "RECIPIENT_KEY_ID": r.ID}
		if i > 0 {
			node["NODE_INDEX"] = i
		}
		nodes[i] = node
	}
	content := map[string]any{
		"RECORD_ID": recordID, "KIND": "GROUP_EPOCH", "GROUP_ID": group,
		"REVISION_SEQ": revision, "CREATED_AT_MS": created, "SIGNATURE_ALGORITHM": PQSigningAlgorithm,
	}
	if len(nodes) > 0 {
		content["TREEKEM_NODES"] = nodes
	}
	message, err := marshalEPMSigningContent(content)
	if err != nil {
		return err
	}
	signature, err := pqcrypto.MLDSA65Sign(id.AuthSeed, append([]byte("SDN-OGR-V1\n"), message...))
	if err != nil {
		return err
	}

	b := flatbuffers.NewBuilder(4096 + 1400*len(readers))
	offsets := make([]flatbuffers.UOffsetT, len(readers))
	for i, r := range readers {
		key, name := b.CreateByteVector(r.Key), b.CreateString(r.ID)
		OGR.OGRTreeNodeStart(b)
		OGR.OGRTreeNodeAddNODE_INDEX(b, uint32(i))
		OGR.OGRTreeNodeAddPUBLIC_KEY(b, key)
		OGR.OGRTreeNodeAddRECIPIENT_KEY_ID(b, name)
		offsets[i] = OGR.OGRTreeNodeEnd(b)
	}
	OGR.OGRStartTREEKEM_NODESVector(b, len(offsets))
	for i := len(offsets) - 1; i >= 0; i-- {
		b.PrependUOffsetT(offsets[i])
	}
	list := b.EndVector(len(offsets))
	recordOff, groupOff, algorithm := b.CreateString(recordID), b.CreateString(group), b.CreateString(PQSigningAlgorithm)
	signatureOff := b.CreateByteVector(signature)
	OGR.OGRStart(b)
	OGR.OGRAddRECORD_ID(b, recordOff)
	OGR.OGRAddKIND(b, OGR.EnumValuesogrRecordKind["GROUP_EPOCH"])
	OGR.OGRAddGROUP_ID(b, groupOff)
	OGR.OGRAddREVISION_SEQ(b, revision)
	OGR.OGRAddTREEKEM_NODES(b, list)
	OGR.OGRAddCREATED_AT_MS(b, created)
	OGR.OGRAddSIGNATURE_ALGORITHM(b, algorithm)
	OGR.OGRAddSIGNATURE(b, signatureOff)
	OGR.FinishSizePrefixedOGRBuffer(b, OGR.OGREnd(b))

	schema, record, err := store.SealRecord(ogrSchema, b.FinishedBytes(), nil)
	if err != nil {
		return err
	}
	_, err = store.StoreWithSourceTags(schema, record, tags.ProducerPeerID, nil, tags)
	return err
}

// loadReaders are the readers of a revision of the owner's EPM: those of the
// newest list up to it. later is true when there is a list for a revision that
// was never filed.
func loadReaders(store *storage.FlatSQLStore, tags storage.SourceTags, owner string, id *pqcrypto.Identity, revision uint64) (readers []Reader, later bool, err error) {
	records, err := store.QueryRawRecords(storage.RawRecordQuery{
		SchemaName: sds.SealedSchemaName(ogrSchema),
		ProviderID: tags.ProviderID, SourceName: tags.SourceName, ProducerPeerID: tags.ProducerPeerID,
		Limit: epmPage,
	})
	if err != nil {
		return nil, false, err
	}
	var found bool
	var since, created uint64
	for _, record := range records {
		// Only the node itself says who reads what it signed.
		if sealed, err := sds.ParseSealedRecord(record.Data); err != nil || id == nil || sealed.Verify(id.AuthPublicKey) != nil {
			continue
		}
		open, err := store.OpenRecord(ogrSchema, record.Data)
		if err != nil {
			return nil, false, err
		}
		if open == nil || sds.VerifyBareStructure(ogrSchema, open) != nil {
			continue
		}
		list := OGR.GetRootAsOGR(open, 0)
		if string(list.GROUP_ID()) != readersGroup(owner) {
			continue
		}
		if list.REVISION_SEQ() > revision {
			later = true
			continue
		}
		if found && (list.REVISION_SEQ() < since || list.REVISION_SEQ() == since && list.CREATED_AT_MS() <= created) {
			continue
		}
		found, since, created, readers = true, list.REVISION_SEQ(), list.CREATED_AT_MS(), nil
		var node OGR.OGRTreeNode
		for i := 0; i < list.TREEKEM_NODESLength(); i++ {
			if list.TREEKEM_NODES(&node, i) {
				readers = append(readers, Reader{ID: string(node.RECIPIENT_KEY_ID()), Key: bytes.Clone(node.PUBLIC_KEYBytes())})
			}
		}
	}
	if !found {
		return nil, later, errNoReaders
	}
	return readers, later, nil
}

// SharingFromQuery reads who can read the details of an EPM from a request:
// ?readers=<peer ID>,<peer ID> or ?unencrypted=true, nil when it says neither.
// readerKey finds the encryption key of a reader.
func SharingFromQuery(query url.Values, readerKey func(string) ([]byte, error)) (*Sharing, error) {
	if query.Get("unencrypted") == "true" {
		if query.Has("readers") {
			return nil, errors.New("send readers or unencrypted, not both")
		}
		return &Sharing{Clear: true}, nil
	}
	if !query.Has("readers") {
		return nil, nil
	}
	sharing := &Sharing{}
	for _, id := range strings.Split(query.Get("readers"), ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		key, err := readerKey(id)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		sharing.Readers = append(sharing.Readers, Reader{ID: id, Key: key})
	}
	return sharing, nil
}
