package epm

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// recordSigners are the ML-DSA-65 keys in the EPMs this node holds, by their
// SHA-256: how an encrypted record ($FET SIGNER_KEY_ID) names its writer.
type recordSigners struct {
	mu   sync.RWMutex
	held sync.Once
	keys map[[sha256.Size]byte][]byte
}

func (r *recordSigners) add(epmBytes []byte) {
	if len(epmBytes) == 0 || sds.VerifySizePrefixedStructure("EPM.fbs", epmBytes) != nil {
		return
	}
	record := EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)
	r.mu.Lock()
	defer r.mu.Unlock()
	var key EPM.CryptoKey
	for i := 0; i < record.KEYSLength(); i++ {
		if !record.KEYS(&key, i) || key.KEY_TYPE() != EPM.KeyTypeSigning || string(key.ALGORITHM()) != PQSigningAlgorithm {
			continue
		}
		if public, err := hex.DecodeString(string(key.PUBLIC_KEY())); err == nil && len(public) > 0 {
			if r.keys == nil {
				r.keys = map[[sha256.Size]byte][]byte{}
			}
			r.keys[sha256.Sum256(public)] = public
		}
	}
}

// RecordSigner is the public ML-DSA-65 key with the given SHA-256, if this
// node holds an EPM with it, its own included.
func (s *Service) RecordSigner(id [sha256.Size]byte) []byte {
	s.signers.held.Do(func() {
		if s.registry != nil {
			for _, p := range s.registry.ListPeers() {
				s.signers.add(s.PeerEPMBytes(p.ID))
			}
		}
	})
	s.mu.RLock()
	if s.pq != nil && sha256.Sum256(s.pq.AuthPublicKey) == id {
		defer s.mu.RUnlock()
		return append([]byte(nil), s.pq.AuthPublicKey...)
	}
	s.mu.RUnlock()
	s.signers.mu.RLock()
	defer s.signers.mu.RUnlock()
	return s.signers.keys[id]
}
