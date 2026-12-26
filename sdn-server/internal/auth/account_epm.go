package auth

// The EPMs of a node's accounts (owner 2026-08-28, 2026-12-25; stack #3982,
// #4030), at /api/auth/epm. GET answers the account's own EPM and PUT stores
// it: filed as a record of the node, pinned, and bound to the account's row.
//
// The body is one or two size-prefixed records:
//
//   - A signed EPM is the account's own, as its page signed it, with its
//     details encrypted unless their owner chose otherwise. A second record is
//     the page's list of who reads them, encrypted for the page. The node
//     accepts them only from the key that signed them and cannot read them.
//   - An unsigned EPM is a proposal from a page that has no such key. The node
//     signs it. ?readers=<peer ID>,<peer ID> encrypts its details for those
//     peers and this node, ?unencrypted=true sends them in the clear, and
//     without either whoever could read them still can. GET answers this one
//     in the clear, with headers that say who else can read it.
//
// This file knows nothing about FlatSQL, Kubo or pins: epm.Service makes the
// records and AccountEPMStore, bound in main.go, keeps them.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

const (
	// maxAccountEPMProfileBytes bounds the record an admin proposes: the node's
	// dashboard sends the photo along. Every other account gets epm.MaxEPMSize.
	maxAccountEPMProfileBytes = 6 << 20
	// maxAccountEPMSavesPerDay bounds the records an account below Admin can
	// leave on the node: every version it saves stays stored and pinned.
	maxAccountEPMSavesPerDay = 60
)

// AccountEPMs signs, checks and opens the EPMs of accounts. *epm.Service
// satisfies it.
type AccountEPMs interface {
	IssueAccountEPM(profile *epm.Profile, subject epm.AccountSubject, sharing epm.Sharing) ([]byte, error)
	SaveAccountSharing(subject epm.AccountSubject, sharing epm.Sharing) error
	OpenAccountEPM(record []byte, subject epm.AccountSubject) (open []byte, sharing epm.Sharing, listed bool, err error)
	FileAccountEPM(record, readers, signer []byte) error
	AccountReaders(record []byte) ([]byte, error)
}

// AccountEPMStore is the record + pin lane. Store returns the CID the record
// was filed under; Pinned answers whether the record is still both retained by
// the store AND covered by a pin entry, which is the question the fleet-law
// reconciler asks on every pass; Drop lets go of a record this node signed.
type AccountEPMStore interface {
	StoreAccountEPM(ctx context.Context, subjectKeyHex string, epmBytes []byte) (string, error)
	AccountEPMPinned(ctx context.Context, cid string, epmBytes []byte) (bool, error)
	DropAccountEPM(ctx context.Context, cid string, epmBytes []byte) error
}

// SetAccountEPMServices binds the account-EPM ports; readerKey finds the
// encryption key of a peer. Leaving them unbound is a valid deployment: the
// endpoint then refuses honestly.
func (h *Handler) SetAccountEPMServices(epms AccountEPMs, store AccountEPMStore, readerKey func(string) ([]byte, error)) {
	h.accountEPMs, h.accountEPMStore, h.readerKey = epms, store, readerKey
}

// AccountEPMBinding is one durable account→epm_cid binding, as persisted in the
// operator row. It is what the reconciler walks.
type AccountEPMBinding struct {
	XPub             string
	SigningPubKeyHex string
	CID              string
	EPMData          []byte
	// PhotoDataURL is the photo kept beside a record from before EPM had
	// PHOTO, until the reconciler signs that record again.
	PhotoDataURL string
	UpdatedAt    time.Time
}

func (b AccountEPMBinding) subject() epm.AccountSubject {
	return epm.AccountSubject{SigningPubKeyHex: b.SigningPubKeyHex}
}

// lockAccountEPM lets one change of an account's EPM happen at a time: what is
// stored, who reads it and what the account is bound to belong together.
func (s *UserStore) lockAccountEPM(xpub string) (unlock func()) {
	lock, _ := s.epmChanges.LoadOrStore(strings.TrimSpace(xpub), new(sync.Mutex))
	lock.(*sync.Mutex).Lock()
	return lock.(*sync.Mutex).Unlock
}

// SaveAccountEPM persists the binding: the record as it was published and the
// CID the node pinned it under.
//
// This is the durability half of the owner directive. It survives restarts
// because it is a column write in the same operator row the account signs in
// against, not a cache.
func (s *UserStore) SaveAccountEPM(xpub string, epmBytes []byte, cid string) error {
	trimmed := strings.TrimSpace(xpub)
	if trimmed == "" {
		return fmt.Errorf("account EPM binding requires an xpub")
	}
	if len(epmBytes) == 0 {
		return fmt.Errorf("account EPM binding requires record bytes")
	}
	if strings.TrimSpace(cid) == "" {
		return fmt.Errorf("account EPM binding requires a CID")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	save := func() (bool, error) {
		result, err := s.db.Exec(
			`UPDATE users SET epm_data = ?, epm_cid = ?, epm_updated_at = ?, epm_photo_data_url = '' WHERE xpub = ?`,
			epmBytes, strings.TrimSpace(cid), time.Now().Unix(), trimmed,
		)
		if err != nil {
			return false, fmt.Errorf("failed to persist account EPM binding: %w", err)
		}
		affected, _ := result.RowsAffected()
		return affected > 0, nil
	}
	saved, err := save()
	if err != nil || saved {
		return err
	}
	// An account the config file names has no row until it first needs one.
	if created, err := s.insertConfigUserLocked(trimmed, sql.NullInt64{}, 0); err != nil {
		return fmt.Errorf("failed to create the account's row: %w", err)
	} else if created {
		if saved, err = save(); err != nil || saved {
			return err
		}
	}
	return fmt.Errorf("user not found")
}

// AccountEPM reads back one account's binding. ok is false when the account has
// never published one.
func (s *UserStore) AccountEPM(xpub string) (AccountEPMBinding, bool, error) {
	trimmed := strings.TrimSpace(xpub)
	if trimmed == "" {
		return AccountEPMBinding{}, false, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var binding AccountEPMBinding
	var cid, signing, photo sql.NullString
	var updatedAt sql.NullInt64
	err := s.db.QueryRow(
		`SELECT xpub, signing_pubkey_hex, epm_cid, epm_data, epm_updated_at, epm_photo_data_url
		 FROM users WHERE xpub = ?`, trimmed,
	).Scan(&binding.XPub, &signing, &cid, &binding.EPMData, &updatedAt, &photo)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountEPMBinding{}, false, nil
	}
	if err != nil {
		return AccountEPMBinding{}, false, fmt.Errorf("read account EPM binding: %w", err)
	}
	binding.SigningPubKeyHex = signing.String
	binding.CID = strings.TrimSpace(cid.String)
	binding.PhotoDataURL = photo.String
	if updatedAt.Valid && updatedAt.Int64 > 0 {
		binding.UpdatedAt = time.Unix(updatedAt.Int64, 0).UTC()
	}
	if binding.CID == "" || len(binding.EPMData) == 0 {
		return AccountEPMBinding{}, false, nil
	}
	return binding, true, nil
}

// ListAccountEPMBindings returns every persisted account→epm_cid binding. This
// is the reconciler's work list: every EPM created by an account tied to THIS
// node.
func (s *UserStore) ListAccountEPMBindings() ([]AccountEPMBinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT xpub, signing_pubkey_hex, epm_cid, epm_data, epm_updated_at, epm_photo_data_url
		 FROM users WHERE epm_cid IS NOT NULL AND epm_cid != ''`,
	)
	if err != nil {
		return nil, fmt.Errorf("list account EPM bindings: %w", err)
	}
	defer rows.Close()

	var bindings []AccountEPMBinding
	for rows.Next() {
		var binding AccountEPMBinding
		var cid, signing, photo sql.NullString
		var updatedAt sql.NullInt64
		if err := rows.Scan(&binding.XPub, &signing, &cid, &binding.EPMData, &updatedAt, &photo); err != nil {
			return nil, fmt.Errorf("scan account EPM binding: %w", err)
		}
		binding.SigningPubKeyHex = signing.String
		binding.CID = strings.TrimSpace(cid.String)
		binding.PhotoDataURL = photo.String
		if updatedAt.Valid && updatedAt.Int64 > 0 {
			binding.UpdatedAt = time.Unix(updatedAt.Int64, 0).UTC()
		}
		if binding.CID == "" || len(binding.EPMData) == 0 {
			continue
		}
		bindings = append(bindings, binding)
	}
	return bindings, rows.Err()
}

// handleAccountEPM serves GET and PUT /api/auth/epm. Self-scoped by
// construction, exactly like PATCH /api/auth/me and POST /api/auth/me/photo:
// the row read and written is session.XPub, and the request body carries no
// identifier to tamper with. An account can only ever publish ITS OWN identity
// because there is no way to name another one.
func (h *Handler) handleAccountEPM(w http.ResponseWriter, r *http.Request) {
	session, err := h.sessionFromRequest(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Code: "unauthorized", Message: "not authenticated"})
		return
	}
	session = h.maybeRefreshSessionCookie(w, r, session)
	defer h.userStore.lockAccountEPM(session.XPub)()

	switch r.Method {
	case http.MethodGet:
		h.serveAccountEPM(w, r, session)
	case http.MethodPut:
		h.storeAccountEPM(w, r, session)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, errorResponse{Code: "method_not_allowed", Message: "GET or PUT only"})
	}
}

func (h *Handler) serveAccountEPM(w http.ResponseWriter, r *http.Request, session *Session) {
	binding, ok, err := h.userStore.AccountEPM(session.XPub)
	if err != nil {
		h.accountEPMFailed(w, session, "read", "the stored profile could not be read", err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Code: "not_found", Message: "this account has not published a profile yet"})
		return
	}
	h.writeAccountEPM(w, r, session, binding)
}

func (h *Handler) storeAccountEPM(w http.ResponseWriter, r *http.Request, session *Session) {
	if h.accountEPMs == nil || h.accountEPMStore == nil {
		writeJSON(w, http.StatusNotImplemented, errorResponse{
			Code:    "account_epm_unavailable",
			Message: "this node keeps no records, so it cannot store an account's profile",
		})
		return
	}

	// A missing row is not an auth failure — the session already proved itself
	// — but an account's EPM is bound to its row. Without a row there is
	// neither a subject nor a place to keep it.
	user, err := h.userStore.GetUser(session.XPub)
	if err != nil || user == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{
			Code:    "no_account",
			Message: "this session has no account row on this node",
		})
		return
	}
	mediaType, _, contentTypeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentTypeErr != nil || mediaType != epm.EPMContentType {
		writeJSON(w, http.StatusUnsupportedMediaType, errorResponse{
			Code:    "flatbuffer_required",
			Message: "JSON profiles are not accepted. Send a size-prefixed EPM FlatBuffer.",
		})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAccountEPMProfileBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_request", Message: "could not read the request body"})
		return
	}
	record, readers := splitAccountEPM(body)
	limit := maxAccountEPMProfileBytes
	if session.TrustLevel < peers.Admin {
		limit = epm.MaxEPMSize
	}
	if len(record) > limit || len(readers) > epm.MaxEPMSize {
		writeProfileTooLarge(w, limit)
		return
	}
	if err := epm.VerifyEPMBuffer(record); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_epm", Message: err.Error()})
		return
	}
	current, stored, err := h.userStore.AccountEPM(session.XPub)
	if err != nil {
		h.accountEPMFailed(w, session, "read", "the stored profile could not be read", err)
		return
	}
	if epm.IsOwnEPM(record) {
		h.fileOwnAccountEPM(w, r, session, current, record, readers)
		return
	}
	if stored && epm.IsOwnEPM(current.EPMData) {
		writeJSON(w, http.StatusConflict, errorResponse{
			Code:    "signed_by_owner",
			Message: "this profile is signed with its owner's own key; change it where they signed it",
		})
		return
	}
	h.issueAccountEPM(w, r, session, user, current, record)
}

// splitAccountEPM is the EPM of a request and the record that follows it.
func splitAccountEPM(body []byte) (record, readers []byte) {
	if len(body) >= 4 {
		if n := 4 + uint64(binary.LittleEndian.Uint32(body)); n < uint64(len(body)) {
			return body[:n], body[n:]
		}
	}
	return body, nil
}

// fileOwnAccountEPM keeps the EPM an account's page signed.
func (h *Handler) fileOwnAccountEPM(w http.ResponseWriter, r *http.Request, session *Session, current AccountEPMBinding, record, readers []byte) {
	if epm.IsSealedEPM(record) {
		record = sds.BareRecord(record)
	}
	if !bytes.Equal(record, current.EPMData) && !h.mayChangeAccountEPM(w, session) {
		return
	}
	if err := h.accountEPMs.FileAccountEPM(record, readers, session.SigningKey); err != nil {
		status, code := http.StatusBadRequest, "invalid_epm"
		if errors.Is(err, epm.ErrNotTheAccounts) {
			status, code = http.StatusForbidden, "not_the_accounts"
		} else if errors.Is(err, epm.ErrEPMRevisionRollback) {
			status, code = http.StatusConflict, "newer_stored"
		}
		writeJSON(w, status, errorResponse{Code: code, Message: err.Error()})
		return
	}
	h.keepAccountEPM(w, r, session, current, record)
}

// issueAccountEPM signs the profile an account proposes.
func (h *Handler) issueAccountEPM(w http.ResponseWriter, r *http.Request, session *Session, user *User, current AccountEPMBinding, proposal []byte) {
	if strings.TrimSpace(user.SigningPubKeyHex) == "" {
		writeJSON(w, http.StatusForbidden, errorResponse{
			Code:    "no_signing_key",
			Message: "this account has no bound signing key, so it has no identity to publish",
		})
		return
	}
	profile, err := epm.DecodeProfileEPM(proposal)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_epm", Message: err.Error()})
		return
	}
	asked, err := epm.SharingFromQuery(r.URL.Query(), h.readerKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_readers", Message: err.Error()})
		return
	}
	subject := epm.AccountSubject{SigningPubKeyHex: user.SigningPubKeyHex}
	var open []byte
	var sharing epm.Sharing
	var listed bool
	if len(current.EPMData) > 0 {
		if open, sharing, listed, err = h.accountEPMs.OpenAccountEPM(current.EPMData, subject); err != nil {
			h.accountEPMFailed(w, session, "open", "the stored profile could not be read", err)
			return
		}
		if !listed {
			open, sharing = nil, epm.Sharing{}
		}
	}
	before := sharing
	if asked != nil {
		if !asked.Equal(sharing) {
			open = nil
		}
		sharing = *asked
	}
	record, err := h.accountEPMs.IssueAccountEPM(profile, subject, sharing)
	if err != nil {
		switch {
		case epm.IsKeyPathValidationError(err) || errors.Is(err, epm.ErrNoAccountSigningKey):
			writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_request", Message: err.Error()})
		case errors.Is(err, epm.ErrCannotEncryptProfile):
			writeJSON(w, http.StatusConflict, errorResponse{Code: "cannot_encrypt", Message: err.Error()})
		default:
			h.accountEPMFailed(w, session, "build", "the profile could not be signed", err)
		}
		return
	}
	if len(record) > epm.MaxEPMSize {
		writeProfileTooLarge(w, epm.MaxEPMSize)
		return
	}
	// The node signed it; verify its own output before anything is stored. A
	// record that cannot be verified is never filed under an account's name.
	if err := epm.VerifyEPMSignature(record); err != nil {
		h.accountEPMFailed(w, session, "check", "the profile did not verify", err)
		return
	}
	// Saving what is already stored makes no second record of it.
	if open != nil {
		if now, _, _, err := h.accountEPMs.OpenAccountEPM(record, subject); err == nil && epm.SameAccountEPM(open, now) {
			h.writeAccountEPM(w, r, session, current)
			return
		}
	}
	if !h.mayChangeAccountEPM(w, session) {
		return
	}
	if err := h.accountEPMs.SaveAccountSharing(subject, sharing); err != nil {
		h.accountEPMFailed(w, session, "store", "the node could not store the profile", err)
		return
	}
	if h.keepAccountEPM(w, r, session, current, record) || !listed {
		return
	}
	// The profile stayed as it was, and so does who reads it.
	if err := h.accountEPMs.SaveAccountSharing(subject, before); err != nil {
		log.Warnf("Who reads the profile of %s could not be put back: %v", XPubFingerprint(session.XPub), err)
	}
}

// keepAccountEPM pins an account's EPM, binds it to the account and answers.
// The one it replaces is let go when this node signed it. False when the
// account has the one it had.
func (h *Handler) keepAccountEPM(w http.ResponseWriter, r *http.Request, session *Session, current AccountEPMBinding, record []byte) bool {
	user, err := h.userStore.GetUser(session.XPub)
	if err != nil || user == nil {
		h.accountEPMFailed(w, session, "store", "the account could not be read", err)
		return false
	}
	cid, err := h.accountEPMStore.StoreAccountEPM(r.Context(), user.SigningPubKeyHex, record)
	if err != nil {
		h.accountEPMFailed(w, session, "store", "the node could not store the profile", err)
		return false
	}
	if err := h.userStore.SaveAccountEPM(session.XPub, record, cid); err != nil {
		h.accountEPMFailed(w, session, "store", "the node could not store the profile", err)
		return false
	}
	dropIssuedEPM(r.Context(), h.accountEPMStore, current, cid)
	h.serveAccountEPM(w, r, session)
	return true
}

// dropIssuedEPM lets go of an EPM this node signed for an account, once the
// account has another.
func dropIssuedEPM(ctx context.Context, store AccountEPMStore, old AccountEPMBinding, now string) {
	if old.CID == "" || old.CID == now || epm.IsOwnEPM(old.EPMData) {
		return
	}
	if err := store.DropAccountEPM(ctx, old.CID, old.EPMData); err != nil {
		log.Warnf("The replaced account EPM %s is still kept: %v", old.CID, err)
	}
}

func (h *Handler) mayChangeAccountEPM(w http.ResponseWriter, session *Session) bool {
	if session.TrustLevel >= peers.Admin || h.allowRateLimitedIn("account-epm:"+session.XPub, maxAccountEPMSavesPerDay, 24*time.Hour, time.Now()) {
		return true
	}
	writeJSON(w, http.StatusTooManyRequests, errorResponse{
		Code:    "too_many_saves",
		Message: fmt.Sprintf("a profile can change %d times a day", maxAccountEPMSavesPerDay),
	})
	return false
}

func (h *Handler) accountEPMFailed(w http.ResponseWriter, session *Session, what, message string, err error) {
	log.Warnf("account EPM %s failed for %s: %v", what, XPubFingerprint(session.XPub), err)
	writeJSON(w, http.StatusInternalServerError, errorResponse{Code: "server_error", Message: message})
}

// writeAccountEPM answers an account its own EPM: as its page signed it,
// followed by the page's list of readers, or, when this node signed it, in the
// clear.
func (h *Handler) writeAccountEPM(w http.ResponseWriter, r *http.Request, session *Session, binding AccountEPMBinding) {
	record, readers := binding.EPMData, []byte(nil)
	var err error
	if epm.IsOwnEPM(record) {
		if h.accountEPMs != nil {
			readers, err = h.accountEPMs.AccountReaders(record)
		}
	} else if h.accountEPMs != nil {
		record, _, _, err = h.accountEPMs.OpenAccountEPM(record, binding.subject())
	}
	if err != nil {
		h.accountEPMFailed(w, session, "read", "the stored profile could not be read", err)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), epm.EPMContentType) || r.Method == http.MethodPut {
		w.Header().Set("Content-Type", epm.EPMContentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-SDN-EPM-CID", binding.CID)
		w.Header().Set("Last-Modified", binding.UpdatedAt.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
		for _, frame := range [][]byte{record, readers} {
			if len(frame) > 0 {
				_, _ = w.Write(sds.SizePrefixed(sds.BareRecord(frame)))
			}
		}
		return
	}
	projection := epm.AccountEPMJSON(record)
	if projection == nil {
		h.accountEPMFailed(w, session, "read", "the stored profile is not a readable EPM record", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"cid":        binding.CID,
		"epm":        projection,
		"updated_at": binding.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

func writeProfileTooLarge(w http.ResponseWriter, limit int) {
	writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{
		Code:    "profile_too_large",
		Message: fmt.Sprintf("a profile must be %d bytes or smaller", limit),
	})
}
