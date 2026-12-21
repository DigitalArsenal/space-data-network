package epm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// DefaultPeerEPMTTL is the standing 30-day retention window for unpinned
	// live peer $EPM records cached on a node (owner ruling 2026-12-20, #3357).
	DefaultPeerEPMTTL = 30 * 24 * time.Hour

	// DefaultPeerEPMSweepInterval is the background expiry sweep cadence.
	DefaultPeerEPMSweepInterval = time.Hour

	peerEPMCacheFileName = "peer-epm-cid-cache.db"
)

// ErrEPMRevisionRollback reports an attempt to overwrite a cached peer $EPM
// with a lower monotonic REVISION_SEQ.
var ErrEPMRevisionRollback = errors.New("epm: revision rollback rejected")

// CachedPeerEPM represents one stored row in the dedicated TTL CID store.
type CachedPeerEPM struct {
	CID         string
	PeerID      string
	EPMBytes    []byte
	PubKeyHex   string
	RevisionSeq uint64
	LastSeenMs  int64
	ExpiresAtMs int64
	Pinned      bool
	PinClass    string
}

// TTLStore is a dedicated TTL-indexed local CID blockstore for live peer $EPM
// records (#3357). Unpinned peer $EPMs live strictly here — NEVER announced to
// the public Amino DHT and NEVER holding Kubo's global GCLock during expiry
// sweeps. Explicitly pinned $EPMs (NODE_EPM, ACCOUNT_EPM, approved home full
// nodes, pinned contacts) are promoted into Kubo's recursive pinset and exempt
// from 30-day expiry until unpinned.
type TTLStore struct {
	db  *sql.DB
	ttl time.Duration
	mu  sync.Mutex
}

// OpenTTLStore opens (or creates) the dedicated peer $EPM TTL CID store under
// dataDir. An empty dataDir opens an in-memory SQLite store for ephemeral nodes
// and tests.
func OpenTTLStore(dataDir string, ttl time.Duration) (*TTLStore, error) {
	if ttl <= 0 {
		ttl = DefaultPeerEPMTTL
	}
	dsn := ":memory:"
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		if err := os.MkdirAll(trimmed, 0o700); err != nil {
			return nil, fmt.Errorf("create peer EPM TTL cache dir: %w", err)
		}
		dsn = filepath.Join(trimmed, peerEPMCacheFileName)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open peer EPM TTL cache: %w", err)
	}
	// Single writer connection keeps WAL writes serialized and avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		CREATE TABLE IF NOT EXISTS peer_epm_cid_cache (
			cid TEXT PRIMARY KEY,
			peer_id TEXT NOT NULL,
			epm_bytes BLOB NOT NULL,
			pubkey_hex TEXT NOT NULL,
			revision_seq INTEGER NOT NULL DEFAULT 0,
			last_seen_ms INTEGER NOT NULL,
			expires_at_ms INTEGER NOT NULL,
			pinned INTEGER NOT NULL DEFAULT 0,
			pin_class TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS idx_peer_epm_expiry
			ON peer_epm_cid_cache (pinned, expires_at_ms);
		CREATE INDEX IF NOT EXISTS idx_peer_epm_peer
			ON peer_epm_cid_cache (peer_id, revision_seq DESC, last_seen_ms DESC);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init peer EPM TTL schema: %w", err)
	}
	return &TTLStore{db: db, ttl: ttl}, nil
}

// Close closes the underlying SQLite handle.
func (s *TTLStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// TTL returns the configured retention window for unpinned peer $EPMs.
func (s *TTLStore) TTL() time.Duration {
	if s == nil || s.ttl <= 0 {
		return DefaultPeerEPMTTL
	}
	return s.ttl
}

// PutPeerEPM inserts or refreshes a verified peer $EPM block in the dedicated
// local CID store without calling Kubo or DHT.Provide. Rejects revision
// rollbacks when an existing non-zero revision for peerID is higher.
func (s *TTLStore) PutPeerEPM(
	peerID string,
	cidStr string,
	epmBytes []byte,
	pubKeyHex string,
	revisionSeq uint64,
	now time.Time,
) error {
	if s == nil || s.db == nil {
		return errors.New("peer EPM TTL store is closed")
	}
	peerID = strings.TrimSpace(peerID)
	cidStr = strings.TrimSpace(cidStr)
	if peerID == "" || cidStr == "" || len(epmBytes) == 0 {
		return errors.New("peerID, cid, and epmBytes are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowMs := now.UnixMilli()
	expiresAtMs := now.Add(s.TTL()).UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()

	var maxRev int64
	err := s.db.QueryRow(
		`SELECT COALESCE(MAX(revision_seq), 0) FROM peer_epm_cid_cache WHERE peer_id = ?`,
		peerID,
	).Scan(&maxRev)
	if err != nil {
		return fmt.Errorf("check peer EPM revision: %w", err)
	}
	if revisionSeq > 0 && maxRev > 0 && revisionSeq < uint64(maxRev) {
		return fmt.Errorf("%w: peer %s revision %d < stored %d", ErrEPMRevisionRollback, peerID, revisionSeq, maxRev)
	}

	_, err = s.db.Exec(`
		INSERT INTO peer_epm_cid_cache (
			cid, peer_id, epm_bytes, pubkey_hex, revision_seq, last_seen_ms, expires_at_ms, pinned, pin_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, '')
		ON CONFLICT(cid) DO UPDATE SET
			peer_id = excluded.peer_id,
			epm_bytes = excluded.epm_bytes,
			pubkey_hex = excluded.pubkey_hex,
			revision_seq = CASE
				WHEN excluded.revision_seq > peer_epm_cid_cache.revision_seq THEN excluded.revision_seq
				ELSE peer_epm_cid_cache.revision_seq
			END,
			last_seen_ms = excluded.last_seen_ms,
			expires_at_ms = excluded.expires_at_ms
	`, cidStr, peerID, epmBytes, strings.ToLower(strings.TrimSpace(pubKeyHex)), int64(revisionSeq), nowMs, expiresAtMs)
	if err != nil {
		return fmt.Errorf("upsert peer EPM cache entry: %w", err)
	}
	return nil
}

// GetByCID returns the cached $EPM bytes for cidStr if present.
func (s *TTLStore) GetByCID(cidStr string) (*CachedPeerEPM, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, nil
	}
	cidStr = strings.TrimSpace(cidStr)
	if cidStr == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var row CachedPeerEPM
	var rev int64
	var pinnedInt int
	err := s.db.QueryRow(`
		SELECT cid, peer_id, epm_bytes, pubkey_hex, revision_seq, last_seen_ms, expires_at_ms, pinned, pin_class
		FROM peer_epm_cid_cache
		WHERE cid = ?
	`, cidStr).Scan(
		&row.CID, &row.PeerID, &row.EPMBytes, &row.PubKeyHex,
		&rev, &row.LastSeenMs, &row.ExpiresAtMs, &pinnedInt, &row.PinClass,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	row.RevisionSeq = uint64(rev)
	row.Pinned = pinnedInt != 0
	return &row, true, nil
}

// GetByPeerID returns the newest cached $EPM for peerID (ordered by revision_seq
// DESC, then last_seen_ms DESC).
func (s *TTLStore) GetByPeerID(peerID string) (*CachedPeerEPM, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, nil
	}
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var row CachedPeerEPM
	var rev int64
	var pinnedInt int
	err := s.db.QueryRow(`
		SELECT cid, peer_id, epm_bytes, pubkey_hex, revision_seq, last_seen_ms, expires_at_ms, pinned, pin_class
		FROM peer_epm_cid_cache
		WHERE peer_id = ?
		ORDER BY revision_seq DESC, last_seen_ms DESC
		LIMIT 1
	`, peerID).Scan(
		&row.CID, &row.PeerID, &row.EPMBytes, &row.PubKeyHex,
		&rev, &row.LastSeenMs, &row.ExpiresAtMs, &pinnedInt, &row.PinClass,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	row.RevisionSeq = uint64(rev)
	row.Pinned = pinnedInt != 0
	return &row, true, nil
}

// PromotePin marks cidStr as pinned (exempt from 30-day TTL expiry) and, when
// kuboPinner is non-nil, promotes its raw block into Kubo's recursive pinset.
func (s *TTLStore) PromotePin(
	ctx context.Context,
	cidStr string,
	pinClass string,
	kuboPinner func(context.Context, []byte) (string, error),
) error {
	if s == nil || s.db == nil {
		return errors.New("peer EPM TTL store is closed")
	}
	entry, ok, err := s.GetByCID(cidStr)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("epm cid %s not found in TTL store", cidStr)
	}
	if kuboPinner != nil {
		pinnedCID, err := kuboPinner(ctx, entry.EPMBytes)
		if err != nil {
			return fmt.Errorf("promote peer EPM %s to Kubo pinset: %w", cidStr, err)
		}
		if strings.TrimSpace(pinnedCID) != "" && strings.TrimSpace(pinnedCID) != entry.CID {
			return fmt.Errorf("promoted CID mismatch: got %s want %s", pinnedCID, entry.CID)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(
		`UPDATE peer_epm_cid_cache SET pinned = 1, pin_class = ? WHERE cid = ?`,
		strings.TrimSpace(pinClass), entry.CID,
	)
	return err
}

// DemotePin clears the pinned flag on cidStr, resets its expiry window to
// now + TTL, and optionally removes its Kubo pin.
func (s *TTLStore) DemotePin(
	ctx context.Context,
	cidStr string,
	now time.Time,
	kuboUnpinner func(context.Context, string) error,
) error {
	if s == nil || s.db == nil {
		return errors.New("peer EPM TTL store is closed")
	}
	cidStr = strings.TrimSpace(cidStr)
	if cidStr == "" {
		return errors.New("cid is required")
	}
	if kuboUnpinner != nil {
		if err := kuboUnpinner(ctx, cidStr); err != nil {
			return fmt.Errorf("demote Kubo pin %s: %w", cidStr, err)
		}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE peer_epm_cid_cache SET pinned = 0, pin_class = '', last_seen_ms = ?, expires_at_ms = ? WHERE cid = ?`,
		now.UnixMilli(), now.Add(s.TTL()).UnixMilli(), cidStr,
	)
	return err
}

// SweepExpired deletes all unpinned entries whose expires_at_ms <= now.
// Uses the composite (pinned, expires_at_ms) index for O(log N + K) performance
// with zero Kubo GCLock contention.
func (s *TTLStore) SweepExpired(now time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(
		`DELETE FROM peer_epm_cid_cache WHERE pinned = 0 AND expires_at_ms <= ?`,
		now.UnixMilli(),
	)
	if err != nil {
		return 0, fmt.Errorf("sweep expired peer EPMs: %w", err)
	}
	return res.RowsAffected()
}

// PinnedCIDs returns every CID currently pinned in the peer EPM store so
// Kubo's GCKeep callback unions them into its keep-set.
func (s *TTLStore) PinnedCIDs() ([]string, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT cid FROM peer_epm_cid_cache WHERE pinned = 1 ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// Counts returns total cached peer $EPM entries and how many are pinned.
func (s *TTLStore) Counts() (total int64, pinned int64, err error) {
	if s == nil || s.db == nil {
		return 0, 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.QueryRow(`
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN pinned = 1 THEN 1 ELSE 0 END), 0)
		FROM peer_epm_cid_cache
	`).Scan(&total, &pinned)
	return total, pinned, err
}

// StartHourlySweep runs a background hourly TTL expiry sweep until ctx closes.
func (s *TTLStore) StartHourlySweep(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(DefaultPeerEPMSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if removed, err := s.SweepExpired(time.Now().UTC()); err != nil {
					log.Warnf("peer EPM TTL sweep failed: %v", err)
				} else if removed > 0 {
					log.Infof("peer EPM TTL sweep evicted %d expired unpinned peer EPM(s)", removed)
				}
			}
		}
	}()
}
