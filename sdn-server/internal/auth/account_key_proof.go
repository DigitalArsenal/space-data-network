package auth

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/mr-tron/base58"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
)

// ACCOUNT KEY PROOF — how a page of another site that already holds its
// account's session signs that session in here without asking the wallet again.
//
// At sign-in the wallet signs, with the account key (the secp256k1 key the
// account's xpub names), that one ML-DSA-65 session key acts for the account
// until a time, for one page origin:
//
//	sdn-module-delivery-key/2
//	ml-dsa-65:<session key, hex>
//	xpub:<account xpub>
//	origin:<page origin>
//	expires:<unix seconds>
//
// The module key server admits the same statement (modules
// common/epm/epm_key_proof.cpp). It is no secret and needs no challenge: it
// names the only key it serves, and a command counts only when that key signed
// it. It says less than a delegation the wallet signed for this node, so it
// carries less: whatever trust the account holds, the session it admits is an
// account's, never an admin's (DelegatedWallet's accountOnly). It is kept in
// memory only; the page sends it again after a restart.

// accountKeyScheme is the delegateRequest scheme of an account key proof.
const accountKeyScheme = "account-key"

const accountKeyStatementHeader = "sdn-module-delivery-key/2"

type accountKeyProof struct {
	session   []byte
	xpub      string
	expiresAt time.Time
}

// verifyAccountKeyProof checks a statement and its DER signature for the page
// origin that sent it.
func verifyAccountKeyProof(statement string, signature []byte, origin string, now time.Time) (accountKeyProof, bool) {
	var none accountKeyProof
	body, terminated := strings.CutSuffix(statement, "\n")
	lines := strings.Split(body, "\n")
	if !terminated || len(lines) != 5 || lines[0] != accountKeyStatementHeader {
		return none, false
	}
	var fields [4]string
	for i, name := range []string{"ml-dsa-65:", "xpub:", "origin:", "expires:"} {
		value, ok := strings.CutPrefix(lines[i+1], name)
		if !ok || value == "" {
			return none, false
		}
		fields[i] = value
	}
	session, err := hex.DecodeString(fields[0])
	if err != nil || len(session) != SessionKeySize {
		return none, false
	}
	if origin == "" || fields[2] != origin {
		return none, false
	}
	seconds, err := strconv.ParseInt(fields[3], 10, 64)
	expiresAt := time.Unix(seconds, 0).UTC()
	if err != nil || !expiresAt.After(now) || expiresAt.After(now.Add(MaxDelegation+delegationSkew)) {
		return none, false
	}
	if _, ok := XPubDepth(fields[1]); !ok {
		return none, false
	}
	xpub, err := base58.Decode(fields[1])
	if err != nil {
		return none, false
	}
	key, err := secp256k1.ParsePubKey(xpub[45:78])
	if err != nil {
		return none, false
	}
	parsed, err := ecdsa.ParseDERSignature(signature)
	if err != nil {
		return none, false
	}
	digest := sha256.Sum256([]byte(statement))
	if !parsed.Verify(digest[:], key) {
		return none, false
	}
	return accountKeyProof{session: session, xpub: fields[1], expiresAt: expiresAt}, true
}

// delegateByAccountKey admits the session key an account key proof names.
func (h *Handler) delegateByAccountKey(w http.ResponseWriter, r *http.Request, req delegateRequest, now time.Time) {
	if !h.allowRateLimited("verify:ip:"+clientIPForRequest(r), maxVerifyPerMinutePerIP, now) {
		writeJSON(w, http.StatusTooManyRequests, errorResponse{Code: "too_many_requests", Message: "rate limit exceeded"})
		return
	}
	signature, err := hex.DecodeString(req.SignatureHex)
	if err != nil {
		h.writeAuthenticationFailure(w)
		return
	}
	proof, ok := verifyAccountKeyProof(req.Statement, signature, r.Header.Get("Origin"), now)
	if !ok || h.userStore == nil {
		h.writeAuthenticationFailure(w)
		return
	}
	if !h.allowRateLimited("verify:pubkey:"+proof.xpub, maxVerifyPerMinutePerXPub, now) {
		writeJSON(w, http.StatusTooManyRequests, errorResponse{Code: "too_many_requests", Message: "rate limit exceeded"})
		return
	}
	// Only the account's own key reaches this line, so it may learn whether the
	// account is on this node. That is an answer, not a failure: any signed-in
	// page may ask.
	user, err := h.userStore.GetUser(proof.xpub)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Code: "server_error", Message: "the account could not be read"})
		return
	}
	if user == nil || user.Revoked || user.TrustLevel < peers.Standard {
		writeJSON(w, http.StatusOK, map[string]any{"status": "no_account"})
		return
	}
	wallet, err := hex.DecodeString(strings.TrimSpace(user.SigningPubKeyHex))
	if err != nil || len(wallet) != ed25519.PublicKeySize {
		writeJSON(w, http.StatusForbidden, errorResponse{Code: "no_signing_key", Message: "this account has no sign-in key on this node"})
		return
	}
	h.recordAccountDelegation(proof, wallet, now)
	if _, _, _, ok := h.DelegatedWallet(proof.session); !ok {
		writeJSON(w, http.StatusForbidden, errorResponse{Code: "shared_signing_key", Message: "another account on this node has this account's sign-in key"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "delegated", "expires_at_ms": proof.expiresAt.UnixMilli()})
}

// recordAccountDelegation keeps an account-only session key in memory. A
// session key the wallet delegated to this node itself stays as it is.
func (h *Handler) recordAccountDelegation(proof accountKeyProof, wallet ed25519.PublicKey, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.delegations == nil {
		h.delegations = make(map[string]delegation)
	}
	for key, d := range h.delegations {
		if d.expiresAt.Before(now) {
			delete(h.delegations, key)
		}
	}
	if held, ok := h.delegations[string(proof.session)]; ok && held.account == "" {
		return
	}
	h.delegations[string(proof.session)] = delegation{wallet: wallet, expiresAt: proof.expiresAt, account: proof.xpub}
}
