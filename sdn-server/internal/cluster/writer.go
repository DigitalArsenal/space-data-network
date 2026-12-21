package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	_ "modernc.org/sqlite"
)

const (
	// OrgClusterWriteProtocolID forwards linearizable org mutations from
	// follower Nodes 2..N to the elected Org Primary over authenticated libp2p
	// streams using compact binary framing (zero JSON, #3358 T-05).
	OrgClusterWriteProtocolID = protocol.ID("/space-data-network/org-cluster-write/1.0.0")

	opClaimInvite       uint8 = 1
	opBindTOFUKey       uint8 = 2
	opDebitCredits      uint8 = 3
	opConsumeOnChainTx  uint8 = 4
	opConsumeWebhook    uint8 = 5
	opMutateGroupMember uint8 = 6

	clusterWriteDeadline = 10 * time.Second
	maxClusterWriteFrame = 64 * 1024
)

var (
	ErrStalePrimaryTerm       = errors.New("cluster: stale primary fencing term")
	ErrNotClusterPrimary      = errors.New("cluster: node is not the elected org primary")
	ErrInviteAlreadyClaimed   = errors.New("cluster: invite nonce already claimed")
	ErrTOFUAlreadyBound       = errors.New("cluster: account TOFU key already bound")
	ErrInsufficientCredits    = errors.New("cluster: insufficient credits")
	ErrOnChainTxAlreadyUsed   = errors.New("cluster: on-chain tx_hash already consumed")
	ErrWebhookAlreadyConsumed = errors.New("cluster: payment webhook event already consumed")
)

// WriteReceipt records a linearizable mutation committed by the Org Primary.
type WriteReceipt struct {
	Term        uint64
	OrgLogSeq   uint64
	GroupEpoch  uint64
	Balance     int64
	Members     []string
	CommittedAt int64
}

// OrgPrimaryWriter serializes all single-use and balance-critical org state
// mutations on the elected Org Primary with monotonic term + org_log_seq
// fencing (#3358, T-05). Prevents multi-claim invites, 10x credit double-spend,
// tx_hash/webhook replays, and forked group key epochs under concurrent writes
// across Nodes 1..N.
type OrgPrimaryWriter struct {
	mu          sync.Mutex
	db          *sql.DB
	localPeerID string
	term        uint64
	orgLogSeq   uint64
	isPrimary   bool
	onCommit    func(op uint8, receipt WriteReceipt, summary string)
}

// OpenOrgPrimaryWriter opens (or creates) a durable linearizable write store.
// Empty dataDir opens an in-memory SQLite store for ephemeral nodes/tests.
func OpenOrgPrimaryWriter(dataDir string, localPeerID string, initialTerm uint64) (*OrgPrimaryWriter, error) {
	dsn := ":memory:"
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		if err := os.MkdirAll(trimmed, 0o700); err != nil {
			return nil, fmt.Errorf("create cluster writer dir: %w", err)
		}
		dsn = filepath.Join(trimmed, "org-primary-log.db")
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open org primary writer db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = FULL;
		CREATE TABLE IF NOT EXISTS org_meta (
			key TEXT PRIMARY KEY,
			val INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_invite_claims (
			invite_nonce TEXT PRIMARY KEY,
			claimant_cid TEXT NOT NULL,
			org_log_seq INTEGER NOT NULL,
			claimed_at_ms INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_tofu_keys (
			account_id TEXT PRIMARY KEY,
			pubkey_hex TEXT NOT NULL,
			org_log_seq INTEGER NOT NULL,
			bound_at_ms INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_credit_balances (
			account_id TEXT PRIMARY KEY,
			balance INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_credit_debits (
			idempotency_key TEXT PRIMARY KEY,
			account_id TEXT NOT NULL,
			amount INTEGER NOT NULL,
			org_log_seq INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_onchain_txs (
			chain_tx TEXT PRIMARY KEY,
			buyer_id TEXT NOT NULL,
			org_log_seq INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_webhooks (
			provider_event TEXT PRIMARY KEY,
			org_log_seq INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS org_group_epochs (
			group_id TEXT PRIMARY KEY,
			epoch INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS org_group_members (
			group_id TEXT NOT NULL,
			member_id TEXT NOT NULL,
			PRIMARY KEY (group_id, member_id)
		);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init org primary writer schema: %w", err)
	}

	w := &OrgPrimaryWriter{
		db:          db,
		localPeerID: strings.TrimSpace(localPeerID),
		term:        initialTerm,
		isPrimary:   initialTerm > 0,
	}
	var savedTerm, savedSeq int64
	_ = db.QueryRow(`SELECT COALESCE((SELECT val FROM org_meta WHERE key='term'), 0)`).Scan(&savedTerm)
	_ = db.QueryRow(`SELECT COALESCE((SELECT val FROM org_meta WHERE key='org_log_seq'), 0)`).Scan(&savedSeq)
	if uint64(savedTerm) > w.term {
		w.term = uint64(savedTerm)
	}
	w.orgLogSeq = uint64(savedSeq)
	if w.term > 0 {
		_, _ = db.Exec(`INSERT OR REPLACE INTO org_meta(key, val) VALUES('term', ?)`, int64(w.term))
	}
	return w, nil
}

// Close closes the underlying SQLite writer database.
func (w *OrgPrimaryWriter) Close() error {
	if w == nil || w.db == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.db.Close()
}

// SetOnCommit installs a hook invoked after every linearizable primary commit
// (used to append to the signed Org IPFS Merkle-DAG).
func (w *OrgPrimaryWriter) SetOnCommit(fn func(op uint8, receipt WriteReceipt, summary string)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.onCommit = fn
	w.mu.Unlock()
}

// PromotePrimary elevates this node to primary under newTerm (strictly monotonic).
func (w *OrgPrimaryWriter) PromotePrimary(newTerm uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if newTerm <= w.term {
		return fmt.Errorf("%w: new term %d <= current %d", ErrStalePrimaryTerm, newTerm, w.term)
	}
	if _, err := w.db.Exec(`INSERT OR REPLACE INTO org_meta(key, val) VALUES('term', ?)`, int64(newTerm)); err != nil {
		return err
	}
	w.term = newTerm
	w.isPrimary = true
	return nil
}

// Demote steps down from primary leadership (fencing out stale in-flight writes).
func (w *OrgPrimaryWriter) Demote() {
	w.mu.Lock()
	w.isPrimary = false
	w.mu.Unlock()
}

// Term returns the current fencing term.
func (w *OrgPrimaryWriter) Term() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.term
}

// LogSeq returns the latest committed monotonic org_log_seq.
func (w *OrgPrimaryWriter) LogSeq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.orgLogSeq
}

// SeedCredits initializes or sets an account's starting credit balance.
func (w *OrgPrimaryWriter) SeedCredits(accountID string, balance int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.db.Exec(
		`INSERT OR REPLACE INTO org_credit_balances(account_id, balance) VALUES(?, ?)`,
		strings.TrimSpace(accountID), balance,
	)
	return err
}

// SeedGroupMembers seeds initial members and epoch for a group.
func (w *OrgPrimaryWriter) SeedGroupMembers(groupID string, members []string, epoch uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	tx, err := w.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	gid := strings.TrimSpace(groupID)
	if _, err := tx.Exec(`INSERT OR REPLACE INTO org_group_epochs(group_id, epoch) VALUES(?, ?)`, gid, int64(epoch)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM org_group_members WHERE group_id = ?`, gid); err != nil {
		return err
	}
	for _, m := range members {
		if m = strings.TrimSpace(m); m != "" {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO org_group_members(group_id, member_id) VALUES(?, ?)`, gid, m); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (w *OrgPrimaryWriter) checkFenceLocked(term uint64) error {
	if !w.isPrimary {
		return ErrNotClusterPrimary
	}
	if term != 0 && term < w.term {
		return fmt.Errorf("%w: req term %d < primary term %d", ErrStalePrimaryTerm, term, w.term)
	}
	return nil
}

func (w *OrgPrimaryWriter) bumpSeqLocked(tx *sql.Tx) (uint64, error) {
	next := w.orgLogSeq + 1
	if _, err := tx.Exec(`INSERT OR REPLACE INTO org_meta(key, val) VALUES('org_log_seq', ?)`, int64(next)); err != nil {
		return 0, err
	}
	return next, nil
}

// ClaimInviteOnce atomically claims a single-use invite nonce exactly once.
func (w *OrgPrimaryWriter) ClaimInviteOnce(term uint64, inviteNonce, claimantCID string) (WriteReceipt, error) {
	nonce := strings.TrimSpace(inviteNonce)
	claimant := strings.TrimSpace(claimantCID)
	if nonce == "" || claimant == "" {
		return WriteReceipt{}, errors.New("cluster: invite nonce and claimant CID required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var existing string
	if scanErr := tx.QueryRow(`SELECT claimant_cid FROM org_invite_claims WHERE invite_nonce = ?`, nonce).Scan(&existing); scanErr == nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrInviteAlreadyClaimed
	}
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	nowMs := time.Now().UTC().UnixMilli()
	if _, err := tx.Exec(
		`INSERT INTO org_invite_claims(invite_nonce, claimant_cid, org_log_seq, claimed_at_ms) VALUES(?, ?, ?, ?)`,
		nonce, claimant, int64(seq), nowMs,
	); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrInviteAlreadyClaimed
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	rec := WriteReceipt{Term: w.term, OrgLogSeq: seq, CommittedAt: nowMs}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opClaimInvite, rec, "invite:"+nonce+":"+claimant)
	}
	return rec, nil
}

// BindTOFUKeyOnce atomically binds an account's first-use public key exactly once.
func (w *OrgPrimaryWriter) BindTOFUKeyOnce(term uint64, accountID, pubKeyHex string) (WriteReceipt, error) {
	acct := strings.TrimSpace(accountID)
	pub := strings.ToLower(strings.TrimSpace(pubKeyHex))
	if acct == "" || pub == "" {
		return WriteReceipt{}, errors.New("cluster: accountID and pubKeyHex required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var existing string
	if scanErr := tx.QueryRow(`SELECT pubkey_hex FROM org_tofu_keys WHERE account_id = ?`, acct).Scan(&existing); scanErr == nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrTOFUAlreadyBound
	}
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	nowMs := time.Now().UTC().UnixMilli()
	if _, err := tx.Exec(
		`INSERT INTO org_tofu_keys(account_id, pubkey_hex, org_log_seq, bound_at_ms) VALUES(?, ?, ?, ?)`,
		acct, pub, int64(seq), nowMs,
	); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrTOFUAlreadyBound
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	rec := WriteReceipt{Term: w.term, OrgLogSeq: seq, CommittedAt: nowMs}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opBindTOFUKey, rec, "tofu:"+acct+":"+pub)
	}
	return rec, nil
}

// DebitCreditsAtomic atomically debits amount from accountID under an
// idempotency key so concurrent spends across Nodes 1..N never double-spend.
func (w *OrgPrimaryWriter) DebitCreditsAtomic(term uint64, accountID string, amount int64, idempotencyKey string) (WriteReceipt, error) {
	acct := strings.TrimSpace(accountID)
	idem := strings.TrimSpace(idempotencyKey)
	if acct == "" || amount <= 0 || idem == "" {
		return WriteReceipt{}, errors.New("cluster: accountID, positive amount, and idempotencyKey required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var prevSeq int64
	if scanErr := tx.QueryRow(`SELECT org_log_seq FROM org_credit_debits WHERE idempotency_key = ?`, idem).Scan(&prevSeq); scanErr == nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrInsufficientCredits
	}
	var bal int64
	if scanErr := tx.QueryRow(`SELECT balance FROM org_credit_balances WHERE account_id = ?`, acct).Scan(&bal); scanErr != nil || bal < amount {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrInsufficientCredits
	}
	newBal := bal - amount
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if _, err := tx.Exec(`UPDATE org_credit_balances SET balance = ? WHERE account_id = ?`, newBal, acct); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO org_credit_debits(idempotency_key, account_id, amount, org_log_seq) VALUES(?, ?, ?, ?)`,
		idem, acct, amount, int64(seq),
	); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	nowMs := time.Now().UTC().UnixMilli()
	rec := WriteReceipt{Term: w.term, OrgLogSeq: seq, Balance: newBal, CommittedAt: nowMs}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opDebitCredits, rec, fmt.Sprintf("debit:%s:%d", acct, newBal))
	}
	return rec, nil
}

// ConsumeOnChainTxOnce records an on-chain tx_hash atomically so concurrent
// replay attempts across Nodes 1..N produce strictly 1 grant.
func (w *OrgPrimaryWriter) ConsumeOnChainTxOnce(term uint64, chain, txHash, buyerID string) (WriteReceipt, error) {
	key := strings.ToLower(strings.TrimSpace(chain)) + ":" + strings.ToLower(strings.TrimSpace(txHash))
	buyer := strings.TrimSpace(buyerID)
	if strings.TrimSpace(chain) == "" || strings.TrimSpace(txHash) == "" || buyer == "" {
		return WriteReceipt{}, errors.New("cluster: chain, txHash, and buyerID required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var existing string
	if scanErr := tx.QueryRow(`SELECT buyer_id FROM org_onchain_txs WHERE chain_tx = ?`, key).Scan(&existing); scanErr == nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrOnChainTxAlreadyUsed
	}
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if _, err := tx.Exec(`INSERT INTO org_onchain_txs(chain_tx, buyer_id, org_log_seq) VALUES(?, ?, ?)`, key, buyer, int64(seq)); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrOnChainTxAlreadyUsed
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	nowMs := time.Now().UTC().UnixMilli()
	rec := WriteReceipt{Term: w.term, OrgLogSeq: seq, CommittedAt: nowMs}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opConsumeOnChainTx, rec, "tx:"+key+":"+buyer)
	}
	return rec, nil
}

// ConsumeWebhookOnce claims a fiat processor webhook event_id atomically.
func (w *OrgPrimaryWriter) ConsumeWebhookOnce(term uint64, provider, eventID string) (WriteReceipt, error) {
	key := strings.ToLower(strings.TrimSpace(provider)) + ":" + strings.TrimSpace(eventID)
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(eventID) == "" {
		return WriteReceipt{}, errors.New("cluster: provider and eventID required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var prev int64
	if scanErr := tx.QueryRow(`SELECT org_log_seq FROM org_webhooks WHERE provider_event = ?`, key).Scan(&prev); scanErr == nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrWebhookAlreadyConsumed
	}
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if _, err := tx.Exec(`INSERT INTO org_webhooks(provider_event, org_log_seq) VALUES(?, ?)`, key, int64(seq)); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, ErrWebhookAlreadyConsumed
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	nowMs := time.Now().UTC().UnixMilli()
	rec := WriteReceipt{Term: w.term, OrgLogSeq: seq, CommittedAt: nowMs}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opConsumeWebhook, rec, "webhook:"+key)
	}
	return rec, nil
}

// MutateGroupMembersLinear linearizes concurrent member additions/removals into
// a strictly monotonic group_key_epoch so concurrent removals of Alice and Bob
// across different cluster nodes produce a final epoch containing NEITHER.
func (w *OrgPrimaryWriter) MutateGroupMembersLinear(term uint64, groupID string, addMembers, removeMembers []string) (WriteReceipt, error) {
	gid := strings.TrimSpace(groupID)
	if gid == "" {
		return WriteReceipt{}, errors.New("cluster: groupID required")
	}
	w.mu.Lock()
	if err := w.checkFenceLocked(term); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	tx, err := w.db.Begin()
	if err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var currentEpoch int64
	_ = tx.QueryRow(`SELECT epoch FROM org_group_epochs WHERE group_id = ?`, gid).Scan(&currentEpoch)
	nextEpoch := uint64(currentEpoch) + 1
	if _, err := tx.Exec(`INSERT OR REPLACE INTO org_group_epochs(group_id, epoch) VALUES(?, ?)`, gid, int64(nextEpoch)); err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	for _, m := range addMembers {
		if m = strings.TrimSpace(m); m != "" {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO org_group_members(group_id, member_id) VALUES(?, ?)`, gid, m); err != nil {
				_ = tx.Rollback()
				w.mu.Unlock()
				return WriteReceipt{}, err
			}
		}
	}
	for _, m := range removeMembers {
		if m = strings.TrimSpace(m); m != "" {
			if _, err := tx.Exec(`DELETE FROM org_group_members WHERE group_id = ? AND member_id = ?`, gid, m); err != nil {
				_ = tx.Rollback()
				w.mu.Unlock()
				return WriteReceipt{}, err
			}
		}
	}
	rows, err := tx.Query(`SELECT member_id FROM org_group_members WHERE group_id = ? ORDER BY member_id ASC`, gid)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	var members []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err == nil {
			members = append(members, mid)
		}
	}
	_ = rows.Close()
	seq, err := w.bumpSeqLocked(tx)
	if err != nil {
		_ = tx.Rollback()
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		w.mu.Unlock()
		return WriteReceipt{}, err
	}
	w.orgLogSeq = seq
	nowMs := time.Now().UTC().UnixMilli()
	rec := WriteReceipt{
		Term:        w.term,
		OrgLogSeq:   seq,
		GroupEpoch:  nextEpoch,
		Members:     members,
		CommittedAt: nowMs,
	}
	cb := w.onCommit
	w.mu.Unlock()
	if cb != nil {
		cb(opMutateGroupMember, rec, fmt.Sprintf("group:%s:epoch=%d:members=%s", gid, nextEpoch, strings.Join(members, ",")))
	}
	return rec, nil
}

// GroupState returns the current linearizable epoch and sorted members of groupID.
func (w *OrgPrimaryWriter) GroupState(groupID string) (uint64, []string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	gid := strings.TrimSpace(groupID)
	var epoch int64
	_ = w.db.QueryRow(`SELECT epoch FROM org_group_epochs WHERE group_id = ?`, gid).Scan(&epoch)
	rows, err := w.db.Query(`SELECT member_id FROM org_group_members WHERE group_id = ? ORDER BY member_id ASC`, gid)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var members []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err == nil {
			members = append(members, m)
		}
	}
	sort.Strings(members)
	return uint64(epoch), members, rows.Err()
}

// RegisterProtocol registers `/space-data-network/org-cluster-write/1.0.0` on h
// so follower Nodes 2..N forward mutations to the elected Org Primary.
func (w *OrgPrimaryWriter) RegisterProtocol(h host.Host) {
	if w == nil || h == nil {
		return
	}
	h.SetStreamHandler(OrgClusterWriteProtocolID, w.handleWriteStream)
}

func (w *OrgPrimaryWriter) handleWriteStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
	var frameLen uint32
	if err := binary.Read(s, binary.BigEndian, &frameLen); err != nil || frameLen == 0 || frameLen > maxClusterWriteFrame {
		_ = s.Reset()
		return
	}
	payload := make([]byte, frameLen)
	if _, err := io.ReadFull(s, payload); err != nil {
		_ = s.Reset()
		return
	}
	r := bytes.NewReader(payload)
	op, err := r.ReadByte()
	if err != nil {
		writeClusterError(s, "invalid frame")
		return
	}
	var term uint64
	if err := binary.Read(r, binary.BigEndian, &term); err != nil {
		writeClusterError(s, "missing term")
		return
	}

	var (
		receipt WriteReceipt
		opErr   error
	)
	switch op {
	case opClaimInvite:
		nonce, _ := readBinStr(r)
		claimant, _ := readBinStr(r)
		receipt, opErr = w.ClaimInviteOnce(term, nonce, claimant)
	case opBindTOFUKey:
		acct, _ := readBinStr(r)
		pub, _ := readBinStr(r)
		receipt, opErr = w.BindTOFUKeyOnce(term, acct, pub)
	case opDebitCredits:
		acct, _ := readBinStr(r)
		var amt int64
		_ = binary.Read(r, binary.BigEndian, &amt)
		idem, _ := readBinStr(r)
		receipt, opErr = w.DebitCreditsAtomic(term, acct, amt, idem)
	case opConsumeOnChainTx:
		chain, _ := readBinStr(r)
		txHash, _ := readBinStr(r)
		buyer, _ := readBinStr(r)
		receipt, opErr = w.ConsumeOnChainTxOnce(term, chain, txHash, buyer)
	case opConsumeWebhook:
		prov, _ := readBinStr(r)
		evID, _ := readBinStr(r)
		receipt, opErr = w.ConsumeWebhookOnce(term, prov, evID)
	case opMutateGroupMember:
		gid, _ := readBinStr(r)
		adds, _ := readBinStrSlice(r)
		rems, _ := readBinStrSlice(r)
		receipt, opErr = w.MutateGroupMembersLinear(term, gid, adds, rems)
	default:
		writeClusterError(s, "unsupported cluster write op")
		return
	}
	if opErr != nil {
		writeClusterError(s, opErr.Error())
		return
	}
	writeClusterReceipt(s, receipt)
}

// ForwardWrite forwards a binary org mutation from a follower node to the
// elected Org Primary over `/space-data-network/org-cluster-write/1.0.0`.
type ForwardClient struct {
	Host        host.Host
	PrimaryPeer peer.ID
}

func (fc ForwardClient) send(ctx context.Context, body []byte) (WriteReceipt, error) {
	sCtx, cancel := context.WithTimeout(ctx, clusterWriteDeadline)
	defer cancel()
	s, err := fc.Host.NewStream(sCtx, fc.PrimaryPeer, OrgClusterWriteProtocolID)
	if err != nil {
		return WriteReceipt{}, err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := s.Write(hdr[:]); err != nil {
		return WriteReceipt{}, err
	}
	if _, err := s.Write(body); err != nil {
		return WriteReceipt{}, err
	}
	var respLen uint32
	if err := binary.Read(s, binary.BigEndian, &respLen); err != nil || respLen == 0 || respLen > maxClusterWriteFrame {
		return WriteReceipt{}, errors.New("cluster: invalid primary response frame")
	}
	resp := make([]byte, respLen)
	if _, err := io.ReadFull(s, resp); err != nil {
		return WriteReceipt{}, err
	}
	rr := bytes.NewReader(resp)
	status, err := rr.ReadByte()
	if err != nil {
		return WriteReceipt{}, err
	}
	if status != 0 {
		msg, _ := readBinStr(rr)
		return WriteReceipt{}, errors.New(msg)
	}
	var rec WriteReceipt
	_ = binary.Read(rr, binary.BigEndian, &rec.Term)
	_ = binary.Read(rr, binary.BigEndian, &rec.OrgLogSeq)
	_ = binary.Read(rr, binary.BigEndian, &rec.GroupEpoch)
	_ = binary.Read(rr, binary.BigEndian, &rec.Balance)
	_ = binary.Read(rr, binary.BigEndian, &rec.CommittedAt)
	rec.Members, _ = readBinStrSlice(rr)
	return rec, nil
}

func (fc ForwardClient) ClaimInvite(ctx context.Context, term uint64, inviteNonce, claimantCID string) (WriteReceipt, error) {
	var buf bytes.Buffer
	buf.WriteByte(opClaimInvite)
	_ = binary.Write(&buf, binary.BigEndian, term)
	writeBinStr(&buf, inviteNonce)
	writeBinStr(&buf, claimantCID)
	return fc.send(ctx, buf.Bytes())
}

func (fc ForwardClient) DebitCredits(ctx context.Context, term uint64, accountID string, amount int64, idempotencyKey string) (WriteReceipt, error) {
	var buf bytes.Buffer
	buf.WriteByte(opDebitCredits)
	_ = binary.Write(&buf, binary.BigEndian, term)
	writeBinStr(&buf, accountID)
	_ = binary.Write(&buf, binary.BigEndian, amount)
	writeBinStr(&buf, idempotencyKey)
	return fc.send(ctx, buf.Bytes())
}

func (fc ForwardClient) ConsumeOnChainTx(ctx context.Context, term uint64, chain, txHash, buyerID string) (WriteReceipt, error) {
	var buf bytes.Buffer
	buf.WriteByte(opConsumeOnChainTx)
	_ = binary.Write(&buf, binary.BigEndian, term)
	writeBinStr(&buf, chain)
	writeBinStr(&buf, txHash)
	writeBinStr(&buf, buyerID)
	return fc.send(ctx, buf.Bytes())
}

func (fc ForwardClient) MutateGroupMembers(ctx context.Context, term uint64, groupID string, addMembers, removeMembers []string) (WriteReceipt, error) {
	var buf bytes.Buffer
	buf.WriteByte(opMutateGroupMember)
	_ = binary.Write(&buf, binary.BigEndian, term)
	writeBinStr(&buf, groupID)
	writeBinStrSlice(&buf, addMembers)
	writeBinStrSlice(&buf, removeMembers)
	return fc.send(ctx, buf.Bytes())
}

func writeClusterError(s network.Stream, msg string) {
	var buf bytes.Buffer
	buf.WriteByte(1)
	writeBinStr(&buf, msg)
	writeFramed(s, buf.Bytes())
}

func writeClusterReceipt(s network.Stream, rec WriteReceipt) {
	var buf bytes.Buffer
	buf.WriteByte(0)
	_ = binary.Write(&buf, binary.BigEndian, rec.Term)
	_ = binary.Write(&buf, binary.BigEndian, rec.OrgLogSeq)
	_ = binary.Write(&buf, binary.BigEndian, rec.GroupEpoch)
	_ = binary.Write(&buf, binary.BigEndian, rec.Balance)
	_ = binary.Write(&buf, binary.BigEndian, rec.CommittedAt)
	writeBinStrSlice(&buf, rec.Members)
	writeFramed(s, buf.Bytes())
}

func writeFramed(s network.Stream, body []byte) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	_, _ = s.Write(hdr[:])
	_, _ = s.Write(body)
}

func writeBinStr(buf *bytes.Buffer, s string) {
	b := []byte(s)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(b)))
	buf.Write(b)
}

func readBinStr(r *bytes.Reader) (string, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || int(n) > r.Len() {
		return "", errors.New("invalid binary string")
	}
	b := make([]byte, n)
	if _, err := r.Read(b); err != nil {
		return "", err
	}
	return string(b), nil
}

func writeBinStrSlice(buf *bytes.Buffer, xs []string) {
	_ = binary.Write(buf, binary.BigEndian, uint16(len(xs)))
	for _, x := range xs {
		writeBinStr(buf, x)
	}
}

func readBinStrSlice(r *bytes.Reader) ([]string, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for i := 0; i < int(n); i++ {
		s, err := readBinStr(r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
