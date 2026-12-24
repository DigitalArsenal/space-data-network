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
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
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
// common/epm/epm_key_proof.cpp), so it is no secret: others have seen it, and
// anyone can sign one that names somebody else's session key. The session key
// therefore signs it too, for this purpose (accountSessionPrefix), and both
// signatures are checked. What the statement says is all this admits: the
// session acts as that account, below Admin whatever trust the account holds.
// It is kept in memory only; the page sends it again after a restart.
//
// These sessions are kept apart from the keys a wallet delegated to this node
// (delegation.go): that ceremony does not ask the session key to sign, so it
// opens nothing here.

// accountKeyScheme is the delegateRequest scheme of an account key proof.
const accountKeyScheme = "account-key"

const accountKeyStatementHeader = "sdn-module-delivery-key/2"

// accountSessionPrefix comes before the statement in what the session key
// signs, apart from everything else it signs.
const accountSessionPrefix = "SDN-ACCOUNT-SESSION/v1\n"

// maxAccountSessions is how many session keys one account holds here at a time,
// one for each browser it is signed in on; one more ends the oldest.
const maxAccountSessions = 8

type accountSession struct {
	xpub      string
	admitted  time.Time
	expiresAt time.Time
}

type accountKeyProof struct {
	session   []byte
	xpub      string
	expiresAt time.Time
}

// verifyAccountKeyProof checks a statement for the page origin that sent it:
// signed (DER) by the account key, and by the session key it names.
func verifyAccountKeyProof(statement string, signature, sessionSignature []byte, origin string, now time.Time) (accountKeyProof, bool) {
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
	if pqcrypto.MLDSA65Verify(session, []byte(accountSessionPrefix+statement), sessionSignature) != nil {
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
	sessionSignature, err2 := hex.DecodeString(req.SessionSignatureHex)
	if err != nil || err2 != nil {
		h.writeAuthenticationFailure(w)
		return
	}
	proof, ok := verifyAccountKeyProof(req.Statement, signature, sessionSignature, r.Header.Get("Origin"), now)
	if !ok || h.userStore == nil {
		h.writeAuthenticationFailure(w)
		return
	}
	if !h.allowRateLimited("verify:pubkey:"+proof.xpub, maxVerifyPerMinutePerXPub, now) {
		writeJSON(w, http.StatusTooManyRequests, errorResponse{Code: "too_many_requests", Message: "rate limit exceeded"})
		return
	}
	// Only the account's own page reaches this line, so it may learn whether the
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
	h.admitAccountSession(proof, now)
	writeJSON(w, http.StatusOK, map[string]any{"status": "delegated", "expires_at_ms": proof.expiresAt.UnixMilli()})
}

func (h *Handler) admitAccountSession(proof accountKeyProof, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accountSessions == nil {
		h.accountSessions = make(map[string]accountSession)
	}
	h.accountSessions[string(proof.session)] = accountSession{xpub: proof.xpub, admitted: now, expiresAt: proof.expiresAt}
	count, oldest := 0, ""
	for key, s := range h.accountSessions {
		switch {
		case !s.expiresAt.After(now):
			delete(h.accountSessions, key)
		case s.xpub == proof.xpub:
			count++
			if oldest == "" || s.admitted.Before(h.accountSessions[oldest].admitted) {
				oldest = key
			}
		}
	}
	if count > maxAccountSessions {
		delete(h.accountSessions, oldest)
	}
}

// AccountSession returns the account a session key was admitted for and the
// trust that account holds now.
func (h *Handler) AccountSession(sessionPub ed25519.PublicKey) (xpub string, trust peers.TrustLevel, ok bool) {
	h.mu.Lock()
	s, ok := h.accountSessions[string(sessionPub)]
	h.mu.Unlock()
	if !ok || !s.expiresAt.After(time.Now()) || h.userStore == nil {
		return "", peers.Never, false
	}
	user, err := h.userStore.GetUser(s.xpub)
	if err != nil || user == nil || user.Revoked {
		return "", peers.Never, false
	}
	return s.xpub, user.TrustLevel, true
}
