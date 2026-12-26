package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// Encrypted records (SDS $FET, stack #829). A record of any standard is stored
// either in the clear or encrypted for its readers, by its writer's choice; an
// encrypted $EPM is an "EPM_SEALED" record. The engine encrypts, opens and
// queries; the node brings its own keys.

// ErrNoRecordIdentity: the node has no keys to encrypt, sign or read with.
var ErrNoRecordIdentity = errors.New("this node has no identity keys")

// SetRecordIdentity gives the store the node's own keys. fn returns a copy
// the store wipes after each use.
func (s *FlatSQLStore) SetRecordIdentity(fn func() (*pqcrypto.Identity, error)) {
	s.recordIdentity.Store(&fn)
}

func (s *FlatSQLStore) identity() (*pqcrypto.Identity, error) {
	fn := s.recordIdentity.Load()
	if fn == nil {
		return nil, ErrNoRecordIdentity
	}
	id, err := (*fn)()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoRecordIdentity, err)
	}
	if id == nil {
		return nil, ErrNoRecordIdentity
	}
	return id, nil
}

// SetRecordSigner gives the store the lookup of a writer's public ML-DSA-65
// key by its SHA-256, nil for a key this node does not know.
func (s *FlatSQLStore) SetRecordSigner(fn func(id [sha256.Size]byte) []byte) {
	s.recordSigner.Store(&fn)
}

// verifySealedRecord refuses an encrypted record that does not verify against
// the key it names. One by a writer whose EPM this node does not hold is kept
// like a record in the clear, which names no signer at all; its readers still
// see any change to what is encrypted.
func (s *FlatSQLStore) verifySealedRecord(record []byte) error {
	r, err := sds.ParseSealedRecord(record)
	if err != nil {
		return err
	}
	if fn := s.recordSigner.Load(); fn != nil {
		if key := (*fn)(r.SignerKeyID); key != nil {
			return r.Verify(key)
		}
	}
	return nil
}

func (s *FlatSQLStore) sealedType(schemaName string) (format4Backend, string, error) {
	b, ok := s.rb.(format4Backend)
	if !ok {
		return b, "", errors.New("encrypted records need the format-5 store")
	}
	if err := b.closed(); err != nil {
		return b, "", err
	}
	if _, sealed := sds.SealedBase(schemaName); !sealed {
		schemaName = sds.SealedSchemaName(schemaName)
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return b, "", err
	}
	return b, typ, b.d.ensureType(typ + ".fbs")
}

// SealRecord encrypts a record in the clear for its readers (public
// encryption keys, 1,216 bytes each) and for this node, and signs it with the
// node's identity key. It returns the schema and the bytes to store or send.
func (s *FlatSQLStore) SealRecord(schemaName string, record []byte, readers [][]byte) (string, []byte, error) {
	b, typ, err := s.sealedType(schemaName)
	if err != nil {
		return "", nil, err
	}
	id, err := s.identity()
	if err != nil {
		return "", nil, err
	}
	defer id.Zero()
	all := [][]byte{id.EncryptionPublic}
	for _, r := range readers {
		known := false
		for _, have := range all {
			known = known || bytes.Equal(have, r)
		}
		if !known {
			all = append(all, r)
		}
	}
	frame, err := b.d.api().Seal(typ, record, all, sha256.Sum256(id.AuthPublicKey), func(message []byte) ([]byte, error) {
		return pqcrypto.MLDSA65Sign(id.AuthSeed, message)
	})
	if err != nil {
		return "", nil, err
	}
	return typ + ".fbs", sds.BareRecord(frame), nil
}

// OpenRecord returns an encrypted record in the clear when it is encrypted
// for this node, and nil when it is not.
func (s *FlatSQLStore) OpenRecord(schemaName string, record []byte) ([]byte, error) {
	b, typ, err := s.sealedType(schemaName)
	if err != nil {
		return nil, err
	}
	id, err := s.identity()
	if err != nil {
		return nil, err
	}
	defer id.Zero()
	record = sds.BareRecord(record)
	frame := append(binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(record)), uint32(len(record))), record...)
	plain, err := b.d.api().OpenSealed(typ, frame, [][]byte{id.EncryptionSeed})
	return sds.BareRecord(plain), err
}

// QuerySandboxedRowsAsNode is QuerySandboxedRows for the node's own admin:
// records encrypted for this node read as if they were in the clear.
func (s *FlatSQLStore) QuerySandboxedRowsAsNode(sql string, caps flatsqlrt.SandboxCaps, params ...interface{}) (*SandboxRows, error) {
	id, err := s.identity()
	if err != nil {
		return s.QuerySandboxedRows(sql, caps, params...)
	}
	defer id.Zero()
	return s.querySandboxedRows([][]byte{id.EncryptionSeed}, sql, caps, params...)
}

// recordSchemas are the types this store covers: every standard the validator
// embeds and the encrypted types it holds.
func (s *FlatSQLStore) recordSchemas() []string {
	schemas := s.validator.Schemas()
	if b, ok := s.rb.(format4Backend); ok {
		b.d.typesMu.Lock()
		schemas = append(schemas, b.d.sealed...)
		b.d.typesMu.Unlock()
	}
	return schemas
}
