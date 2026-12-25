package storage

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spacedatanetwork/sdn-server/internal/ecies"
	"github.com/spacedatanetwork/sdn-server/internal/encfield"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
)

// fieldEncryptionContext is the encfield/ecies domain separator for storage's
// field-encryption envelopes -- distinct from ecies.DefaultGrantContext
// (module-delivery grants) so the two purposes can never be cross-unwrapped.
const fieldEncryptionContext = "space-data-network/storage/field-encryption/v1"

// fieldEncryptionIdentityFileName is the durable sidecar file (under
// s.basePath, next to flatsql-streams/ and the record catalog journal) that
// holds this store's field-encryption keypair. It deliberately does NOT live
// in sdn_metadata/the SQL layer, and the reason has CHANGED SHAPE without going
// away.
//
// It used to be absolute: FlatSQLStore's `db` was a driver over an IN-MEMORY
// FlatSQL engine, so a raw `INSERT INTO sdn_metadata` simply vanished on
// restart. That engine is now disk-backed (flatsql_boot_state.go) and
// sdn_metadata does survive — the warm-boot mark itself lives there.
//
// But it survives CONDITIONALLY. Every recovery path in that file discards the
// control database and re-derives the whole catalog from the journals: a corrupt
// file, a compacted journal, a format bump, an engine that cannot reach a
// filesystem. Anything reconstructed by replay comes back; anything that was
// only ever an arbitrary INSERT does not. A KEYPAIR IS NOT RECOVERABLE, so it
// must not depend on a file whose documented recovery is "delete it". A plain
// JSON sidecar, written the same atomic write-then-rename way
// datastore_identity.go's writeDatastoreRegistry already does, is unconditional.
// Same for datastore_identity.go's own row, which NewFlatSQLStoreForIdentity
// re-supplies and re-records on every open rather than relying on read-back.
const fieldEncryptionIdentityFileName = "field-encryption-identity.json"

func (s *FlatSQLStore) fieldEncryptionIdentityPath() string {
	return filepath.Join(s.basePath, fieldEncryptionIdentityFileName)
}

func init() {
	// KMF.KEY_BYTES (internal/sds/schemas/KMF.fbs:44) is, today, the only
	// `(encrypted)`-attributed field across the ~150 in-tree SDS schemas --
	// this registration is what makes it flow through the general encfield
	// path (Append/readFlatSQLStreamRecord below) instead of remaining the
	// one-off internal/ecies wrap used only by the module-license-grant path.
	// Adding a future schema's encrypted field only requires one more
	// RegisterSchema call; no other storage code changes. A sealed standard
	// stays off every engine's SQL surface, and one whose sealed field an
	// extraction rule reads is refused (format2.SealedRuleField, C-46 (7)).
	encfield.RegisterSchema("KMF", []encfield.FieldSpec{{Name: "KEY_BYTES", FieldID: 4}})
}

// fieldEncryptionIdentity is the on-disk JSON shape of
// fieldEncryptionIdentityFileName. Records are sealed with the hybrid key
// (X25519 and ML-KEM-768); the X25519 key of an older store stays, to read what
// was sealed with it.
type fieldEncryptionIdentity struct {
	HybridSeed string `json:"hybrid_seed_hex"`
	PublicKey  string `json:"public_key_hex,omitempty"`
	PrivateKey string `json:"private_key_hex,omitempty"`
}

// fieldKeys are a store's keys for its own sealed fields.
type fieldKeys struct {
	seed, public []byte // hybrid: 96-byte seed, 1,216-byte public key
	classical    []byte // X25519 private key, nil for a store that never had one
}

// fieldEncryptionKeys returns this store's field-encryption keys, generating
// and durably persisting them (fieldEncryptionIdentityFileName, under this
// store's own basePath) the first time they are needed.
//
// Guarded by fieldEncMu, which is intentionally separate from s.mu: this is
// called from inside Append (holding s.mu.Lock, via storeOne/storeBatchChunk)
// and from inside readFlatSQLStreamRecord (holding s.mu.RLock or no lock at
// all, depending on caller), and sync.RWMutex is not reentrant.
func (s *FlatSQLStore) fieldEncryptionKeys() (*fieldKeys, error) {
	s.fieldEncMu.Lock()
	defer s.fieldEncMu.Unlock()
	if s.fieldEnc != nil {
		return s.fieldEnc, nil
	}

	path := s.fieldEncryptionIdentityPath()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read field-encryption identity file %s: %w", path, err)
	}
	var identity fieldEncryptionIdentity
	if len(raw) > 0 { // none: a store with no keys yet
		if err := json.Unmarshal(raw, &identity); err != nil {
			return nil, fmt.Errorf("parse field-encryption identity file %s: %w", path, err)
		}
	}
	keys, err := identity.keys()
	if err != nil {
		return nil, fmt.Errorf("field-encryption identity file %s: %w", path, err)
	}
	if keys.seed == nil {
		if keys.seed, keys.public, err = pqcrypto.GenerateHybrid(); err != nil {
			return nil, fmt.Errorf("generate field-encryption key: %w", err)
		}
		identity.HybridSeed = hex.EncodeToString(keys.seed)
		encoded, err := json.MarshalIndent(identity, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("encode field-encryption identity: %w", err)
		}
		if err := replaceKeyFile(path, encoded); err != nil {
			return nil, fmt.Errorf("write field-encryption identity file: %w", err)
		}
	}
	s.fieldEnc = keys
	return keys, nil
}

func (identity fieldEncryptionIdentity) keys() (*fieldKeys, error) {
	keys := &fieldKeys{}
	var err error
	if identity.PrivateKey != "" {
		if keys.classical, err = hex.DecodeString(identity.PrivateKey); err != nil || len(keys.classical) != 32 {
			return nil, errors.New("malformed X25519 key")
		}
	}
	if identity.HybridSeed != "" {
		if keys.seed, err = hex.DecodeString(identity.HybridSeed); err != nil {
			return nil, errors.New("malformed X25519 and ML-KEM-768 seed")
		}
		if keys.public, err = pqcrypto.HybridPublicKey(keys.seed); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// replaceKeyFile replaces the identity file only once the new one, which
// carries every key the old one held, is on disk.
func replaceKeyFile(path string, encoded []byte) error {
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(encoded)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// sealRecordFields encrypts schemaName's registered `(encrypted)` fields
// (encfield.HasEncryptedFields) in data for this store's own default
// recipient key, returning a self-describing frame. For any schema with no
// registered encrypted fields it returns a copy of data unchanged and never
// touches the field-encryption identity (no on-disk key material is
// provisioned unless a record actually needs it).
//
// Every format seals here before any index sees the record (CID, rules and
// full text read the plaintext), so a standard whose sealed field an
// extraction rule reads is refused here on every format
// (format2.ErrSealedRuleField, contract C-46 (7)): its rows would carry that
// field's plaintext. Formats 2 and 4 also refuse its type registration.
func (s *FlatSQLStore) sealRecordFields(schemaName string, data []byte) ([]byte, error) {
	if !encfield.HasEncryptedFields(schemaName) {
		return data, nil
	}
	if err := format2.SealedRuleField(schemaName); err != nil {
		return nil, err
	}
	keys, err := s.fieldEncryptionKeys()
	if err != nil {
		return nil, fmt.Errorf("field-encryption identity: %w", err)
	}
	sealed, err := encfield.Seal(schemaName, data, keys.public, ecies.WrapOptions{
		KeyExchange: ecies.X25519MLKEM768,
		Context:     fieldEncryptionContext,
	})
	if err != nil {
		return nil, fmt.Errorf("seal %s encrypted fields: %w", schemaName, err)
	}
	return sealed, nil
}

// openRecordFields decrypts a frame previously produced by sealRecordFields
// for schemaName. Bytes that were never sealed (encfield.IsSealed is false --
// true for every schema with no registered encrypted fields, which is the
// overwhelming majority) are returned completely unchanged.
func (s *FlatSQLStore) openRecordFields(schemaName string, data []byte) ([]byte, error) {
	if !encfield.IsSealed(data) {
		return data, nil
	}
	keys, err := s.fieldEncryptionKeys()
	if err != nil {
		return nil, fmt.Errorf("field-encryption identity: %w", err)
	}
	opened, _, err := encfield.Open(schemaName, data, keys.seed, fieldEncryptionContext)
	if err != nil && keys.classical != nil {
		opened, _, err = encfield.Open(schemaName, data, keys.classical, fieldEncryptionContext)
	}
	if err != nil {
		return nil, fmt.Errorf("decrypt %s encrypted fields: %w", schemaName, err)
	}
	return opened, nil
}
