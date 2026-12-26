package epm

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// recordSigners are the ML-DSA-65 keys in the EPMs this node holds, by their
// SHA-256: how an encrypted record ($FET SIGNER_KEY_ID) names its writer.
type recordSigners struct {
	mu   sync.RWMutex
	keys map[[sha256.Size]byte][]byte
}

func (r *recordSigners) set(public []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		r.keys = map[[sha256.Size]byte][]byte{}
	}
	r.keys[sha256.Sum256(public)] = public
}

func (r *recordSigners) add(epmBytes []byte) {
	record := sds.ReadEPM(epmBytes)
	if record == nil || VerifyEPMBuffer(epmBytes) != nil {
		return
	}
	var key EPM.CryptoKey
	for i := 0; i < record.KEYSLength(); i++ {
		if !record.KEYS(&key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning || string(key.ALGORITHM()) != PQSigningAlgorithm {
			continue
		}
		if public, err := hex.DecodeString(string(key.PUBLIC_KEY())); err == nil && len(public) > 0 {
			r.set(public)
		}
	}
}

// loadSigners takes the keys from the EPMs in the store. New ones are added as
// their EPMs arrive.
func (s *Service) loadSigners() error {
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		err := s.eachPeerEPM(schema, true, func(record *storage.Record) {
			if _, err := VerifyPeerEPM(record.Data, "", time.Time{}); err == nil {
				s.signers.add(record.Data)
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// RecordSigner is the public ML-DSA-65 key with the given SHA-256, if this
// node holds an EPM with it, its own included. The store calls it while it
// writes, so it reads nothing from there and waits for nothing else.
func (s *Service) RecordSigner(id [sha256.Size]byte) []byte {
	s.signers.mu.RLock()
	defer s.signers.mu.RUnlock()
	return s.signers.keys[id]
}
