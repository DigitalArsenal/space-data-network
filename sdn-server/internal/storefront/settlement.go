package storefront

import (
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	acl "github.com/DigitalArsenal/spacedatastandards.org/lib/go/ACL"
	pur "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PUR"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/payments"
)

var (
	ErrWebhookDuplicate      = errors.New("storefront: webhook event already processed")
	ErrWebhookUnpaidRejected = errors.New("storefront: unpaid async checkout event cannot issue grant")
	ErrWebhookAmountMismatch = errors.New("storefront: settled amount/currency does not match canonical purchase")
)

// CanonicalSettlementRecord holds the canonical SDS v1.363.0 binary $PUR and
// $ACL FlatBuffers minted atomically by TransactionalWebhookSettler (#3359).
type CanonicalSettlementRecord struct {
	EventID    string
	RequestID  string
	GrantID    string
	GroupID    string
	SeatLimit  uint32
	Revoked    bool
	KeyEpoch   uint64
	PURBytes   []byte
	ACLBytes   []byte
}

// TransactionalWebhookSettler executes idempotent webhook dedup + canonical
// $PUR + canonical $ACL (STATUS_EXPLICIT=true) issuance/revocation + key epoch
// rotation inside a single atomic SQLite transaction (#3359, T-07).
// Zero encoding/json: persists strictly canonical binary FlatBuffers.
type TransactionalWebhookSettler struct {
	db            *sql.DB
	providerPeer  string
	grantSignPriv ed25519.PrivateKey
	onRevokeEpoch func(grantID, reason string) uint64
}

func NewTransactionalWebhookSettler(
	db *sql.DB,
	providerPeer string,
	grantSignPriv ed25519.PrivateKey,
	onRevokeEpoch func(grantID, reason string) uint64,
) (*TransactionalWebhookSettler, error) {
	if db == nil {
		return nil, fmt.Errorf("storefront: sql.DB is required")
	}
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS sdn_settlement_webhooks (
			processor TEXT NOT NULL,
			event_id TEXT NOT NULL,
			request_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			processed_at_ms INTEGER NOT NULL,
			PRIMARY KEY (processor, event_id)
		);
		CREATE TABLE IF NOT EXISTS sdn_settlement_records (
			request_id TEXT PRIMARY KEY,
			grant_id TEXT NOT NULL,
			buyer_peer_id TEXT NOT NULL,
			group_id TEXT NOT NULL DEFAULT '',
			seat_limit INTEGER NOT NULL DEFAULT 0,
			listing_id TEXT NOT NULL,
			tier_name TEXT NOT NULL,
			amount_minor INTEGER NOT NULL,
			currency TEXT NOT NULL,
			status TEXT NOT NULL,
			key_epoch INTEGER NOT NULL DEFAULT 1,
			revision_seq INTEGER NOT NULL DEFAULT 1,
			pur_bytes BLOB NOT NULL,
			acl_bytes BLOB NOT NULL
		);
	`)
	if err != nil {
		return nil, fmt.Errorf("storefront: init settlement tables: %w", err)
	}
	return &TransactionalWebhookSettler{
		db:            db,
		providerPeer:  strings.TrimSpace(providerPeer),
		grantSignPriv: grantSignPriv,
		onRevokeEpoch: onRevokeEpoch,
	}, nil
}

// RegisterPendingPurchase records a canonical server-priced pending purchase
// before checkout starts so webhook settlement verifies exact canonical terms.
func (s *TransactionalWebhookSettler) RegisterPendingPurchase(price payments.CanonicalPrice, methodName string) ([]byte, error) {
	nowMs := uint64(time.Now().UTC().UnixMilli())
	purBytes := BuildCanonicalPUR(price, s.providerPeer, methodName, "Pending", "", 1, nowMs, s.grantSignPriv)
	aclBytes := BuildCanonicalACL("", price, s.providerPeer, methodName, "Pending", 1, nowMs, 0, s.grantSignPriv)
	_, err := s.db.Exec(`
		INSERT OR REPLACE INTO sdn_settlement_records
			(request_id, grant_id, buyer_peer_id, group_id, seat_limit, listing_id, tier_name, amount_minor, currency, status, key_epoch, revision_seq, pur_bytes, acl_bytes)
		VALUES (?, '', ?, ?, ?, ?, ?, ?, ?, 'Pending', 1, 1, ?, ?)
	`, price.RequestID, price.BuyerPeerID, price.GroupID, price.SeatLimit, price.ListingID, price.TierName,
		price.AmountMinor, strings.ToLower(strings.TrimSpace(price.Currency)), purBytes, aclBytes)
	if err != nil {
		return nil, err
	}
	return purBytes, nil
}

// ApplyWebhookAtomic settles or revokes a verified payments.WebhookEvent inside
// a single atomic database transaction. Duplicate event IDs are rejected cleanly
// without double-issuing grants; unpaid async events NEVER mint an Active $ACL.
func (s *TransactionalWebhookSettler) ApplyWebhookAtomic(evt *payments.WebhookEvent, methodName string) (*CanonicalSettlementRecord, error) {
	if evt == nil || strings.TrimSpace(evt.EventID) == "" || strings.TrimSpace(evt.RequestID) == "" {
		return nil, fmt.Errorf("storefront: webhook event_id and request_id are required")
	}
	nowMs := uint64(time.Now().UTC().UnixMilli())
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Atomic webhook deduplication inside the SAME transaction as $PUR/$ACL.
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO sdn_settlement_webhooks (processor, event_id, request_id, event_type, processed_at_ms)
		VALUES (?, ?, ?, ?, ?)
	`, strings.ToLower(strings.TrimSpace(evt.Processor)), strings.TrimSpace(evt.EventID),
		strings.TrimSpace(evt.RequestID), strings.TrimSpace(evt.EventType), nowMs)
	if err != nil {
		return nil, err
	}
	rows, err := res.RowsAffected()
	if err != nil || rows == 0 {
		return nil, ErrWebhookDuplicate
	}

	// 2. Load canonical server-priced purchase terms.
	var (
		grantID     string
		buyerPeer   string
		groupID     string
		seatLimit   uint32
		listingID   string
		tierName    string
		canonAmount uint64
		canonCurr   string
		keyEpoch    uint64
		revSeq      uint64
	)
	err = tx.QueryRow(`
		SELECT grant_id, buyer_peer_id, group_id, seat_limit, listing_id, tier_name, amount_minor, currency, key_epoch, revision_seq
		FROM sdn_settlement_records WHERE request_id = ?
	`, strings.TrimSpace(evt.RequestID)).Scan(
		&grantID, &buyerPeer, &groupID, &seatLimit, &listingID, &tierName,
		&canonAmount, &canonCurr, &keyEpoch, &revSeq,
	)
	if err != nil {
		return nil, fmt.Errorf("storefront: load purchase %s: %w", evt.RequestID, err)
	}

	price := payments.CanonicalPrice{
		RequestID:   strings.TrimSpace(evt.RequestID),
		ListingID:   listingID,
		TierName:    tierName,
		BuyerPeerID: buyerPeer,
		GroupID:     groupID,
		SeatLimit:   seatLimit,
		AmountMinor: canonAmount,
		Currency:    canonCurr,
	}
	nextRev := revSeq + 1

	// 3. Handle revocation (refund / dispute / subscription delete/pause / invoice failure).
	if evt.Revoke {
		nextEpoch := keyEpoch + 1
		if s.onRevokeEpoch != nil && grantID != "" {
			if bumped := s.onRevokeEpoch(grantID, evt.RevokeReason); bumped > nextEpoch {
				nextEpoch = bumped
			}
		}
		purStatus := "Cancelled"
		if strings.Contains(strings.ToLower(evt.RevokeReason), "refund") || strings.Contains(strings.ToLower(evt.RevokeReason), "dispute") {
			purStatus = "Refunded"
		}
		purBytes := BuildCanonicalPUR(price, s.providerPeer, methodName, purStatus, evt.PaymentIntentID, nextRev, nowMs, s.grantSignPriv)
		aclBytes := BuildCanonicalACL(grantID, price, s.providerPeer, methodName, "Revoked", nextRev, nowMs, nowMs, s.grantSignPriv)
		if _, err := tx.Exec(`
			UPDATE sdn_settlement_records
			SET status = ?, key_epoch = ?, revision_seq = ?, pur_bytes = ?, acl_bytes = ?
			WHERE request_id = ?
		`, purStatus, nextEpoch, nextRev, purBytes, aclBytes, price.RequestID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &CanonicalSettlementRecord{
			EventID:   evt.EventID,
			RequestID: price.RequestID,
			GrantID:   grantID,
			GroupID:   groupID,
			SeatLimit: seatLimit,
			Revoked:   true,
			KeyEpoch:  nextEpoch,
			PURBytes:  purBytes,
			ACLBytes:  aclBytes,
		}, nil
	}

	// 4. Reject failed or unpaid async events (NEVER mint Active $ACL on status="complete" + payment_status="unpaid").
	if evt.Failed || !evt.Paid {
		purBytes := BuildCanonicalPUR(price, s.providerPeer, methodName, "Pending", evt.PaymentIntentID, nextRev, nowMs, s.grantSignPriv)
		if evt.Failed {
			purBytes = BuildCanonicalPUR(price, s.providerPeer, methodName, "Failed", evt.PaymentIntentID, nextRev, nowMs, s.grantSignPriv)
			_, _ = tx.Exec(`UPDATE sdn_settlement_records SET status = 'Failed', revision_seq = ?, pur_bytes = ? WHERE request_id = ?`,
				nextRev, purBytes, price.RequestID)
			_ = tx.Commit()
		}
		return nil, ErrWebhookUnpaidRejected
	}

	// 5. Verify settled amount & currency against canonical server-side $STF price.
	if evt.AmountMinor > 0 && evt.AmountMinor != canonAmount {
		return nil, fmt.Errorf("%w: settled %d != canonical %d", ErrWebhookAmountMismatch, evt.AmountMinor, canonAmount)
	}
	if evt.Currency != "" && !strings.EqualFold(evt.Currency, canonCurr) {
		return nil, fmt.Errorf("%w: settled %q != canonical %q", ErrWebhookAmountMismatch, evt.Currency, canonCurr)
	}

	// 6. Mint canonical Active $PUR + $ACL (STATUS_EXPLICIT=true) inside the transaction.
	if grantID == "" {
		sum := sha256.Sum256([]byte("acl|" + price.RequestID + "|" + evt.EventID))
		grantID = "acl-" + hex.EncodeToString(sum[:12])
	}
	purBytes := BuildCanonicalPUR(price, s.providerPeer, methodName, "Completed", evt.PaymentIntentID, nextRev, nowMs, s.grantSignPriv)
	aclBytes := BuildCanonicalACL(grantID, price, s.providerPeer, methodName, "Active", nextRev, nowMs, 0, s.grantSignPriv)
	if _, err := tx.Exec(`
		UPDATE sdn_settlement_records
		SET grant_id = ?, status = 'Completed', revision_seq = ?, pur_bytes = ?, acl_bytes = ?
		WHERE request_id = ?
	`, grantID, nextRev, purBytes, aclBytes, price.RequestID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &CanonicalSettlementRecord{
		EventID:   evt.EventID,
		RequestID: price.RequestID,
		GrantID:   grantID,
		GroupID:   groupID,
		SeatLimit: seatLimit,
		Revoked:   false,
		KeyEpoch:  keyEpoch,
		PURBytes:  purBytes,
		ACLBytes:  aclBytes,
	}, nil
}

// BuildCanonicalPUR constructs a canonical SDS v1.363.0 $PUR FlatBuffer.
func BuildCanonicalPUR(
	price payments.CanonicalPrice,
	providerPeer string,
	methodName string,
	statusName string,
	paymentRef string,
	revSeq uint64,
	nowMs uint64,
	signPriv ed25519.PrivateKey,
) []byte {
	b := flatbuffers.NewBuilder(512)
	reqOff := b.CreateString(price.RequestID)
	listOff := b.CreateString(price.ListingID)
	tierOff := b.CreateString(price.TierName)
	buyerOff := b.CreateString(price.BuyerPeerID)
	provOff := b.CreateString(providerPeer)
	currOff := b.CreateString(strings.ToUpper(price.Currency))
	var refOff flatbuffers.UOffsetT
	if paymentRef != "" {
		refOff = b.CreateString(paymentRef)
	}
	var sigOff flatbuffers.UOffsetT
	var algOff flatbuffers.UOffsetT
	if len(signPriv) == ed25519.PrivateKeySize {
		algOff = b.CreateString("Ed25519")
		pre := []byte(fmt.Sprintf("SDN-PUR-V1|%s|%s|%d|%s|%d", price.RequestID, statusName, price.AmountMinor, price.Currency, revSeq))
		sigOff = b.CreateByteVector(ed25519.Sign(signPriv, pre))
	}

	pur.PURStart(b)
	pur.PURAddREQUEST_ID(b, reqOff)
	pur.PURAddLISTING_ID(b, listOff)
	pur.PURAddTIER_NAME(b, tierOff)
	pur.PURAddBUYER_PEER_ID(b, buyerOff)
	pur.PURAddPROVIDER_PEER_ID(b, provOff)
	pur.PURAddPAYMENT_METHOD(b, pur.EnumValuespaymentMethod[methodName])
	pur.PURAddPAYMENT_AMOUNT(b, price.AmountMinor)
	pur.PURAddPAYMENT_CURRENCY(b, currOff)
	if refOff != 0 {
		pur.PURAddPAYMENT_REFERENCE(b, refOff)
	}
	pur.PURAddSTATUS(b, pur.EnumValuespurchaseLifecycleStatus[statusName])
	pur.PURAddREVISION_SEQ(b, revSeq)
	pur.PURAddCREATED_AT(b, nowMs/1000)
	pur.PURAddUPDATED_AT(b, nowMs/1000)
	if algOff != 0 {
		pur.PURAddPROVIDER_SIGNATURE_ALGORITHM(b, algOff)
	}
	if sigOff != 0 {
		pur.PURAddPROVIDER_SIGNATURE(b, sigOff)
	}
	pur.FinishSizePrefixedPURBuffer(b, pur.PUREnd(b))
	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out
}

// BuildCanonicalACL constructs a canonical SDS v1.363.0 $ACL FlatBuffer with
// STATUS_EXPLICIT=true (eliminating the FlatBuffers default-0 Active hazard!),
// hierarchical GROUP_ID, SEAT_LIMIT, and monotonic REVISION_SEQ.
func BuildCanonicalACL(
	grantID string,
	price payments.CanonicalPrice,
	providerPeer string,
	methodName string,
	statusName string,
	revSeq uint64,
	nowMs uint64,
	revokedAtMs uint64,
	signPriv ed25519.PrivateKey,
) []byte {
	b := flatbuffers.NewBuilder(512)
	gidOff := b.CreateString(grantID)
	listOff := b.CreateString(price.ListingID)
	tierOff := b.CreateString(price.TierName)
	buyerOff := b.CreateString(price.BuyerPeerID)
	provOff := b.CreateString(providerPeer)
	currOff := b.CreateString(strings.ToUpper(price.Currency))
	var grpOff flatbuffers.UOffsetT
	if price.GroupID != "" {
		grpOff = b.CreateString(price.GroupID)
	}
	var sigOff flatbuffers.UOffsetT
	var algOff flatbuffers.UOffsetT
	if len(signPriv) == ed25519.PrivateKeySize {
		algOff = b.CreateString("Ed25519")
		pre := []byte(fmt.Sprintf("SDN-ACL-V1|%s|%s|%s|%s|%d", grantID, price.RequestID, statusName, price.GroupID, revSeq))
		sigOff = b.CreateByteVector(ed25519.Sign(signPriv, pre))
	}

	acl.ACLStart(b)
	acl.ACLAddGRANT_ID(b, gidOff)
	acl.ACLAddLISTING_ID(b, listOff)
	acl.ACLAddTIER_NAME(b, tierOff)
	acl.ACLAddBUYER_PEER_ID(b, buyerOff)
	acl.ACLAddPROVIDER_PEER_ID(b, provOff)
	if grpOff != 0 {
		acl.ACLAddGROUP_ID(b, grpOff)
	}
	if price.SeatLimit > 0 {
		acl.ACLAddSEAT_LIMIT(b, price.SeatLimit)
	}
	acl.ACLAddPAYMENT_METHOD(b, acl.EnumValuespaymentMethod[methodName])
	acl.ACLAddPAYMENT_AMOUNT(b, price.AmountMinor)
	acl.ACLAddPAYMENT_CURRENCY(b, currOff)
	acl.ACLAddSTATUS(b, acl.EnumValuesgrantLifecycleStatus[statusName])
	// Rev 3 fail-closed guard: explicit status flag MUST be true on every newly minted $ACL!
	acl.ACLAddSTATUS_EXPLICIT(b, true)
	acl.ACLAddREVISION_SEQ(b, revSeq)
	acl.ACLAddGRANTED_AT(b, nowMs/1000)
	acl.ACLAddCREATED_AT(b, nowMs/1000)
	acl.ACLAddUPDATED_AT(b, nowMs/1000)
	if revokedAtMs > 0 {
		acl.ACLAddREVOKED_AT_MS(b, revokedAtMs)
	}
	if algOff != 0 {
		acl.ACLAddSIGNATURE_ALGORITHM(b, algOff)
	}
	if sigOff != 0 {
		acl.ACLAddPROVIDER_SIGNATURE(b, sigOff)
	}
	acl.FinishSizePrefixedACLBuffer(b, acl.ACLEnd(b))
	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out
}
