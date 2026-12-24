package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
)

// SESSION-KEY DELEGATION — how a browser signs every sealed ($RPC) command
// without asking the wallet each time.
//
// The wallet confirms each signature it makes, on purpose, so it cannot sign
// every command. At sign-in the browser makes a throwaway ML-DSA-65 session key
// (FIPS 204, 1952-byte public key; DigitalArsenal/spacedatanetwork-stack#1629),
// and the wallet approves it once through the ordinary raw-challenge ceremony.
// What the wallet signs is not the node's challenge itself but
//
//	DelegationDigest = SHA-256("SDN-RPC-DELEGATION/v1" || challenge ||
//	                           sessionPub || be64(expiresAtMs))
//
// computed by the page. Because the page commits to its own session key, a
// party in the middle of a plain-HTTP connection cannot substitute its own:
// the node recomputes the digest from what it receives and the wallet's
// signature only matches the page's key. The challenge is the node's fresh,
// single-use one, so a delegation cannot be replayed.
//
// A delegation grants nothing by itself: every sealed command signed by the
// session key is admitted at whatever trust the delegating wallet holds at
// that moment, so demoting or removing an admin takes effect immediately.

// DelegationPrefix domain-separates a delegation digest from every other
// signature the wallet's sign-in key makes.
const DelegationPrefix = "SDN-RPC-DELEGATION/v1"

// SessionKeySize is the size of a delegated session key: an ML-DSA-65 public
// key. Session keys sign sealed $RPC commands (internal/sealed).
const SessionKeySize = 1952

// MaxDelegation is the longest a session key may be delegated for (owner
// 2026-10-07: "shorten the session to 24 hours"). The browser asks for a day
// and keeps the key across page loads (sdn-js sealed-transport.ts).
const MaxDelegation = 24 * time.Hour

// delegationSkew is how far past MaxDelegation a browser's expiry may land:
// its clock and this node's are not the same clock.
const delegationSkew = 5 * time.Minute

// DelegationDigest is the 32 bytes the wallet signs to delegate sessionPub.
func DelegationDigest(challenge []byte, sessionPub ed25519.PublicKey, expiresAtMs uint64) []byte {
	var expiry [8]byte
	binary.BigEndian.PutUint64(expiry[:], expiresAtMs)
	h := sha256.New()
	h.Write([]byte(DelegationPrefix))
	h.Write(challenge)
	h.Write(sessionPub)
	h.Write(expiry[:])
	return h.Sum(nil)
}

type delegation struct {
	wallet    ed25519.PublicKey
	expiresAt time.Time
	// account is the xpub whose account key admitted this session
	// (account_key_proof.go); it acts only as that account. "" for a session
	// the wallet delegated to this node.
	account string
}

type delegateRequest struct {
	ChallengeID      string `json:"challenge_id"`
	ClientPubKeyHex  string `json:"client_pubkey_hex"`
	SessionPubKeyHex string `json:"session_pubkey_hex"`
	ExpiresAtMs      uint64 `json:"expires_at_ms"`
	SignatureHex     string `json:"signature_hex"`
	// Scheme "siws": an external Solana wallet signed SIWSMessage (siws.go)
	// instead of the raw digest; Origin and IssuedAtMs are the message
	// fields the node cannot know on its own.
	Scheme     string `json:"scheme,omitempty"`
	Origin     string `json:"origin,omitempty"`
	IssuedAtMs uint64 `json:"issued_at_ms,omitempty"`
	// Scheme "account-key": Statement is the account key proof
	// (account_key_proof.go) SignatureHex signs; no other field is read.
	Statement string `json:"statement,omitempty"`
}

// handleDelegate is POST /api/auth/delegate: consume a pending challenge and
// record the wallet's delegation of a session key.
func (h *Handler) handleDelegate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req delegateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_request", Message: "invalid JSON body"})
		return
	}
	now := time.Now().UTC()
	if req.Scheme == accountKeyScheme {
		h.delegateByAccountKey(w, r, req, now)
		return
	}
	clientPubHex := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.ClientPubKeyHex), "0x"))
	if !h.allowRateLimited("verify:ip:"+clientIPForRequest(r), maxVerifyPerMinutePerIP, now) ||
		!h.allowRateLimited("verify:pubkey:"+clientPubHex, maxVerifyPerMinutePerXPub, now) {
		writeJSON(w, http.StatusTooManyRequests, errorResponse{Code: "too_many_requests", Message: "rate limit exceeded"})
		return
	}
	walletPub, err1 := hex.DecodeString(clientPubHex)
	sessionPub, err2 := hex.DecodeString(strings.ToLower(strings.TrimSpace(req.SessionPubKeyHex)))
	signature, err3 := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(req.SignatureHex), "0x"))
	if err1 != nil || err2 != nil || err3 != nil || len(walletPub) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_request", Message: "the wallet key must be 32-byte and the signature 64-byte hex"})
		return
	}
	// The session key signs every sealed $RPC command, so it is post-quantum
	// only: a classical 32-byte session key is refused by name.
	if len(sessionPub) != SessionKeySize {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "classical_session_key_refused", Message: "the session key must be a 1952-byte ML-DSA-65 public key (hex)"})
		return
	}
	expiresAt := time.UnixMilli(int64(req.ExpiresAtMs)).UTC()
	if !expiresAt.After(now) || expiresAt.After(now.Add(MaxDelegation+delegationSkew)) {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_expiry", Message: "a delegation must expire within 24 hours"})
		return
	}

	h.cleanupChallenges(now)
	h.mu.Lock()
	pending, ok := h.challenges[strings.TrimSpace(req.ChallengeID)]
	if ok {
		delete(h.challenges, strings.TrimSpace(req.ChallengeID))
	}
	h.mu.Unlock()
	if !ok || pending.expiresAt.Before(now) || !bytes.Equal(pending.pubKey, walletPub) {
		h.writeAuthenticationFailure(w)
		return
	}
	var signed []byte
	switch req.Scheme {
	case "":
		signed = DelegationDigest(pending.challenge, sessionPub, req.ExpiresAtMs)
	case "siws":
		message, ok := siwsMessageFor(r, req, pending.pubKey, pending.challenge, sessionPub, expiresAt, now)
		if !ok {
			h.writeAuthenticationFailure(w)
			return
		}
		signed = []byte(message)
	default:
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "invalid_request", Message: "unknown delegation scheme"})
		return
	}
	if !ed25519.Verify(pending.pubKey, signed, signature) {
		h.writeAuthenticationFailure(w)
		return
	}

	h.recordDelegation(sessionPub, walletPub, expiresAt, now)
	writeJSON(w, http.StatusOK, map[string]any{"status": "delegated", "expires_at_ms": req.ExpiresAtMs})
}

// DelegatedWallet returns the wallet key that delegated sessionPub, whether
// that wallet is the node's own root, and whether the session may act only as
// an account (never as an admin), while the delegation is live. Root is decided
// now, from the node's current root keys.
func (h *Handler) DelegatedWallet(sessionPub ed25519.PublicKey) (wallet ed25519.PublicKey, root, accountOnly, ok bool) {
	h.mu.Lock()
	d, ok := h.delegations[string(sessionPub)]
	h.mu.Unlock()
	if !ok || !d.expiresAt.After(time.Now()) {
		return nil, false, false, false
	}
	isRoot := h.isNodeRootSigningKey(d.wallet)
	// Re-evaluate live user revocation state on every delegated session check (#3358).
	if !isRoot && h.userStore != nil {
		u, err := h.userStore.GetUserBySigningPubKey(hex.EncodeToString(d.wallet))
		if err != nil || u == nil || u.Revoked || u.TrustLevel <= peers.Untrusted ||
			// Two rows can carry one sign-in key; an account key speaks for its own.
			(d.account != "" && u.XPub != d.account) {
			h.RevokeDelegation(sessionPub)
			return nil, false, false, false
		}
	}
	return d.wallet, isRoot, d.account != "", true
}

// enforceLiveUserState re-evaluates users.trust_level, revoked flag, and
// revocation_epoch on every authenticated cookie request (#3358).
func (h *Handler) enforceLiveUserState(session *Session, rawToken string) (*Session, error) {
	if session == nil || h.userStore == nil {
		return session, nil
	}
	// Node root sessions are always authorized by the node's own key.
	if rootID := h.NodeRootIdentity(); rootID != nil && strings.EqualFold(strings.TrimSpace(session.XPub), strings.TrimSpace(rootID.XPub)) {
		return session, nil
	}
	u, err := h.userStore.GetUser(session.XPub)
	if err != nil {
		return nil, fmt.Errorf("re-evaluate user trust: %w", err)
	}
	if u == nil || u.Revoked || u.TrustLevel <= peers.Untrusted || u.RevocationEpoch > session.RevocationEpoch {
		if h.sessions != nil && rawToken != "" {
			_ = h.sessions.RevokeSession(rawToken)
		}
		return nil, fmt.Errorf("session revoked by live user state")
	}
	session.TrustLevel = u.TrustLevel
	session.RevocationEpoch = u.RevocationEpoch
	return session, nil
}

// RevokeDelegation ends sessionPub's delegation (sign-out), here and in
// auth.db.
func (h *Handler) RevokeDelegation(sessionPub ed25519.PublicKey) {
	h.mu.Lock()
	delete(h.delegations, string(sessionPub))
	h.mu.Unlock()
	if h.userStore == nil {
		return
	}
	if err := h.userStore.deleteDelegation(sessionPub); err != nil {
		log.Warnf("Signed-out session still stored until it expires: %v", err)
	}
}

// siwsMessageFor rebuilds the Sign-In With Solana text from the node's own
// view: the host is this request's Host, and the origin the page names must
// be that same host over http or https. The issue time must be recent.
func siwsMessageFor(r *http.Request, req delegateRequest, wallet, challenge, sessionPub []byte, expiresAt, now time.Time) (string, bool) {
	domain := strings.TrimSpace(r.Host)
	origin := strings.TrimSpace(req.Origin)
	if domain == "" || (origin != "https://"+domain && origin != "http://"+domain) {
		return "", false
	}
	issuedAt := time.UnixMilli(int64(req.IssuedAtMs)).UTC()
	if req.IssuedAtMs == 0 || issuedAt.After(now.Add(2*time.Minute)) || issuedAt.Before(now.Add(-5*time.Minute)) {
		return "", false
	}
	return SIWSMessage(domain, origin, wallet, challenge, sessionPub, issuedAt, expiresAt), true
}
