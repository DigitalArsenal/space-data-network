package storage

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
)

// Until 1.2.35 a node kept its own EPM in a table of its own, sealed under a
// password of the machine, beside the store's records. It is an ordinary
// record now (stack #4030). What is here reads that one row, once, so that a
// node keeps its profile when it updates. Remove it with the release after.

func (s *FlatSQLStore) initLocalEPMTable() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS sdn_local_epms (
			peer_id TEXT PRIMARY KEY,
			schema_name TEXT NOT NULL DEFAULT 'EPM.fbs',
			encrypted_epm_bytes TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)
	`)
	return err
}

func (s *FlatSQLStore) applyLocalEPMEncryptedUpsert(record auxiliaryLocalEPMRecord) error {
	peerID := strings.TrimSpace(record.PeerID)
	if peerID == "" {
		return errors.New("local EPM peer_id is required")
	}
	if strings.TrimSpace(record.EncryptedEPMBytes) == "" {
		return errors.New("local EPM encrypted bytes are required")
	}
	updatedAt := record.UpdatedAt
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
	}

	_, err := s.auxWrite().Exec(`
		INSERT INTO sdn_local_epms (
			peer_id, schema_name, encrypted_epm_bytes, updated_at
		)
		VALUES (?, 'EPM.fbs', ?, ?)
		ON CONFLICT(peer_id) DO UPDATE SET
			schema_name = 'EPM.fbs',
			encrypted_epm_bytes = excluded.encrypted_epm_bytes,
			updated_at = excluded.updated_at
	`, peerID, record.EncryptedEPMBytes, updatedAt)
	if err != nil {
		return fmt.Errorf("save local EPM record: %w", err)
	}
	return nil
}

func (s *FlatSQLStore) applyLocalEPMDelete(record auxiliaryLocalEPMRecord) error {
	if s.closedErr() != nil {
		return nil
	}
	if _, err := s.auxWrite().Exec(`DELETE FROM sdn_local_epms WHERE peer_id = ? AND encrypted_epm_bytes = ?`,
		strings.TrimSpace(record.PeerID), record.EncryptedEPMBytes); err != nil {
		return fmt.Errorf("delete local EPM record: %w", err)
	}
	return nil
}

// OldLocalEPM is the EPM a node before 1.2.36 kept for peerID, or nil.
func (s *FlatSQLStore) OldLocalEPM(peerID string) ([]byte, error) {
	row, err := s.oldLocalEPMRow(peerID)
	if err != nil || row == "" {
		return nil, err
	}
	var envelope struct{ IV, Ciphertext []byte }
	if err := json.Unmarshal([]byte(row), &envelope); err != nil {
		return nil, fmt.Errorf("read the profile kept by an older version: %w", err)
	}
	candidates, err := s.localEPMKeys()
	if err != nil {
		return nil, err
	}
	for _, key := range candidates {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		if len(envelope.IV) != gcm.NonceSize() {
			break
		}
		if plaintext, err := gcm.Open(nil, envelope.IV, envelope.Ciphertext, []byte("EPM.fbs")); err == nil {
			return plaintext, nil
		}
	}
	return nil, errors.New("the profile kept by an older version does not open with this node's keys")
}

// DropOldLocalEPM deletes what OldLocalEPM read, once it is a record.
func (s *FlatSQLStore) DropOldLocalEPM(peerID string) error {
	row, err := s.oldLocalEPMRow(peerID)
	if err != nil || row == "" {
		return err
	}
	defer s.lockWrite("DropOldLocalEPM")()
	record := auxiliaryLocalEPMRecord{PeerID: peerID, EncryptedEPMBytes: row}
	if err := s.applyLocalEPMDelete(record); err != nil {
		return err
	}
	return s.appendAuxiliaryMetadata(auxiliaryMetadataEvent{Kind: auxiliaryEventLocalEPMDelete, LocalEPM: &record})
}

func (s *FlatSQLStore) oldLocalEPMRow(peerID string) (row string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	err = s.db.QueryRow(`SELECT encrypted_epm_bytes FROM sdn_local_epms WHERE peer_id = ?`, peerID).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return row, err
}

// localEPMKeyPasswords are the passwords a row may be sealed under: the
// node's key password, and the machine's own from before one was set.
func (s *FlatSQLStore) localEPMKeyPasswords() ([]string, error) {
	password, err := config.KeyPassword(nil)
	if err != nil {
		return nil, fmt.Errorf("resolve local EPM key password: %w", err)
	}
	if password == "" {
		password, err = keys.DeriveDefaultPassword()
		if err != nil {
			return nil, fmt.Errorf("derive machine-default local EPM key password: %w", err)
		}
	}
	passwords := make([]string, 0, 4)

	// This explicit EPM-only override predates the shared at-rest resolver and
	// remains an intentional migration/testing escape hatch. In normal node
	// operation it is unset, so the canonical password above selects writes.
	if p := strings.TrimSpace(os.Getenv("SDN_EPM_STORE_PASSWORD")); p != "" {
		passwords = append(passwords, p)
	}
	if len(passwords) == 0 || passwords[len(passwords)-1] != password {
		passwords = append(passwords, password)
	}

	// A password file can be introduced while rows remain sealed under the
	// prior machine-derived key. Keep that key as a read candidate, never as
	// the write key when an explicit password resolved above.
	derivedPassword, deriveErr := keys.DeriveDefaultPassword()
	if deriveErr == nil && derivedPassword != password {
		passwords = append(passwords, derivedPassword)
	}
	hostname, _ := os.Hostname()
	homeDir, _ := os.UserHomeDir()
	legacyPassword := strings.Join([]string{
		"sdn-local-epm",
		hostname,
		runtime.GOOS,
		runtime.GOARCH,
		homeDir,
		filepath.Dir(s.dbPath),
	}, "|")
	if legacyPassword != password {
		passwords = append(passwords, legacyPassword)
	}
	return passwords, nil
}

func (s *FlatSQLStore) localEPMKeys() ([][]byte, error) {
	passwords, err := s.localEPMKeyPasswords()
	if err != nil {
		return nil, err
	}
	salt := sha256.Sum256([]byte("space-data-network-local-epm-store-v1|" + s.dbPath))
	candidates := make([][]byte, 0, len(passwords))
	for _, password := range passwords {
		key, err := scrypt.Key([]byte(password), salt[:], 32768, 8, 1, 32)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, key)
	}
	return candidates, nil
}
