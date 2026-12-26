package sealed

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// Route is where the node accepts sealed commands.
const Route = "/api/rpc"

// ContentType marks a request or response body that is one $RPC envelope.
const ContentType = "application/x-sds-rpc"

const (
	// maxEnvelope bounds one sealed command.
	maxEnvelope = 16 << 20
	// clockSkew is how far a sealed command's timestamp may be from the
	// node's clock; the replay cache remembers nonces for twice this.
	clockSkew = 2 * time.Minute
)

type (
	admittedKey struct{}
	accountKey  struct{}
)

// Admitted reports whether a request is the unwrapped inner request of a
// verified sealed command from an admin.
func Admitted(ctx context.Context) bool {
	v, _ := ctx.Value(admittedKey{}).(bool)
	return v
}

// AdmittedContext is the context an unwrapped sealed command runs with: the
// admin's session, and the mark Admitted reads.
func AdmittedContext(ctx context.Context, session *auth.Session) context.Context {
	return context.WithValue(auth.ContextWithSession(ctx, session), admittedKey{}, true)
}

// AccountTrust is the least trust an account below Admin needs for the
// commands AccountMay allows it.
const AccountTrust = peers.Standard

// AccountMay reports whether an account below Admin may send this command: the
// exact route of its own profile (stack #3982), whose handler reads the account
// from the session and nothing in the request can name another one. Every other
// command needs an admin.
func AccountMay(method, route string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "", http.MethodGet, http.MethodPut:
		return route == "/api/auth/epm"
	}
	return false
}

// AccountAdmitted reports whether a request is the unwrapped inner request of a
// verified sealed command that AccountMay allows an account below Admin.
// Admitted stays false for it.
func AccountAdmitted(ctx context.Context) bool {
	v, _ := ctx.Value(accountKey{}).(bool)
	return v
}

// Delegations is the session-key registry (auth/delegation.go). Session keys
// are ML-DSA-65 public keys (1952 bytes) carried in the ed25519.PublicKey
// byte-slice type the registry keys by.
type Delegations interface {
	DelegatedWallet(sessionPub ed25519.PublicKey) (wallet ed25519.PublicKey, root bool, ok bool)
	// AccountSession is a session key that an account key admitted for that
	// account alone (auth/account_key_proof.go).
	AccountSession(sessionPub ed25519.PublicKey) (xpub string, trust peers.TrustLevel, ok bool)
	RevokeDelegation(sessionPub ed25519.PublicKey)
}

// RevokeRoute, sent sealed, ends the signing session key's delegation.
const RevokeRoute = "/api/auth/delegate/revoke"

// Admins resolves a sign-in key to its account. *auth.UserStore satisfies it.
type Admins interface {
	GetUserBySigningPubKey(signingPubKeyHex string) (*auth.User, error)
}

// Handler serves Route: it opens a sealed command, admits it when the signer is
// an admin (or an account sending a command AccountMay allows), runs the inner
// request through Next as that signer, and seals the response back to the reply
// key.
type Handler struct {
	// EncryptionPriv is the 96-byte X25519+ML-KEM-768 seed of the encryption
	// key the node advertises; requests are sealed to it.
	EncryptionPriv []byte
	// SignerSeed is the node's 32-byte ML-DSA-65 seed; it signs every response.
	SignerSeed []byte
	Admins     Admins
	// RootKeys are the node's own ML-DSA-65 authentication keys
	// (sdn-pq-hd-purpose-v2 purpose 0), admitted as admin.
	RootKeys [][]byte
	// RootAccount is the account a root-key signer acts as (the node's own
	// account xpub, as root sign-in uses).
	RootAccount string
	// Delegations resolves a browser session key to the wallet that
	// delegated it at sign-in (auth.Handler satisfies it). May be nil.
	Delegations Delegations
	Next        http.Handler
	Now         func() time.Time

	mu     sync.Mutex
	nonces map[string]time.Time
	recent map[string]accountMinute
}

// accountCommandsPerMinute bounds what one account below Admin may send,
// refused commands included: each one costs a decryption and a remembered nonce.
const accountCommandsPerMinute = 30

type accountMinute struct {
	start time.Time
	count int
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxEnvelope+1))
	if err != nil || len(raw) > maxEnvelope {
		http.Error(w, "sealed command too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	env, err := Open(raw)
	if err != nil || env.Response {
		// One opaque refusal for every verification failure, as sign-in does.
		http.Error(w, "sealed command refused", http.StatusBadRequest)
		return
	}
	if skew := h.now().Sub(env.Timestamp); skew > clockSkew || skew < -clockSkew {
		http.Error(w, "sealed command timestamp outside the allowed window", http.StatusBadRequest)
		return
	}
	trust, account := h.trustOfFor(r, env.Signer)
	if trust < AccountTrust {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	if trust < peers.Admin && !h.accountMaySend(account) {
		http.Error(w, "too many sealed commands", http.StatusTooManyRequests)
		return
	}
	if !h.claimNonce(env) {
		http.Error(w, "sealed command replayed", http.StatusConflict)
		return
	}
	body, err := env.Decrypt(h.EncryptionPriv)
	if err != nil {
		http.Error(w, "sealed command refused", http.StatusBadRequest)
		return
	}
	// What an account below Admin asks for is known only now. Signing out ends
	// its own session key and nothing else.
	revoke := body.Route == RevokeRoute && h.Delegations != nil
	if trust < peers.Admin && !revoke && !AccountMay(body.Method, body.Route) {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	if pqcrypto.ValidateHybridPublicKey(body.ReplyKey) != nil {
		// A classical (32/33-byte) reply key is refused like a missing one.
		http.Error(w, "sealed command has no usable reply key", http.StatusBadRequest)
		return
	}

	var status int
	var contentType string
	var out []byte
	if revoke {
		h.Delegations.RevokeDelegation(env.Signer)
		status, contentType, out = http.StatusOK, "application/json", []byte(`{"status":"revoked"}`)
	} else {
		status, contentType, out = h.dispatch(r, body, account, trust, env.Signer)
	}
	reply, err := Seal(Body{
		Status:        uint16(status),
		Body:          out,
		BodyFileID:    contentType,
		RequestNonce:  env.Nonce,
		RequestDigest: Digest(env.Raw),
	}, SealOptions{
		Response:     true,
		RecipientPub: body.ReplyKey,
		SignerSeed:   h.SignerSeed,
		SessionID:    env.SessionID,
		Now:          h.now(),
	})
	if err != nil {
		http.Error(w, "could not seal the response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ContentType)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(reply)
}

// dispatch runs the inner request through Next with the signer's session on
// its context, the same way the auth wall hands a session to a gated route.
func (h *Handler) dispatch(outer *http.Request, body Body, account string, trust peers.TrustLevel, signer []byte) (int, string, []byte) {
	method := strings.ToUpper(strings.TrimSpace(body.Method))
	if method == "" {
		method = http.MethodGet
	}
	route := body.Route
	if !strings.HasPrefix(route, "/") || strings.HasPrefix(route, Route) {
		return http.StatusBadRequest, "text/plain; charset=utf-8", []byte("sealed command has an invalid route")
	}
	session := &auth.Session{XPub: account, TrustLevel: trust, CreatedAt: h.now(), ExpiresAt: h.now(), SigningKey: signer}
	ctx := context.WithoutCancel(outer.Context())
	if trust >= peers.Admin {
		ctx = AdmittedContext(ctx, session)
	} else {
		ctx = context.WithValue(auth.ContextWithSession(ctx, session), accountKey{}, true)
	}
	inner := httptest.NewRequest(method, route, bytes.NewReader(body.Body)).WithContext(ctx)
	inner.RemoteAddr = outer.RemoteAddr
	inner.Host = outer.Host
	// A command relayed by a proxy must still look remote once unwrapped.
	for _, name := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto", "Cf-Connecting-Ip"} {
		if v := outer.Header.Values(name); len(v) > 0 {
			inner.Header[name] = append([]string(nil), v...)
		}
	}
	inner.Header.Set("X-Requested-With", "XMLHttpRequest")
	if body.BodyFileID != "" {
		inner.Header.Set("Content-Type", body.BodyFileID)
		if method == http.MethodGet {
			// A read has no body: the type it names is the one it wants back.
			inner.Header.Set("Accept", body.BodyFileID)
		}
	}
	rec := httptest.NewRecorder()
	h.Next.ServeHTTP(rec, inner)
	return rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes()
}

// trustOfFor is trustOf with the SEC-001 hotfix rules (host-01): a root key,
// or a session delegated by one, is Admin only when the outer request comes
// from this box with no proxy hop (the rule root sign-in already follows); the
// leaked identity's xpub and keys get no trust at all, whatever rows the user
// store holds.
func (h *Handler) trustOfFor(r *http.Request, signer []byte) (peers.TrustLevel, string) {
	if auth.DeniedPublishPrincipal("", hex.EncodeToString(signer)) {
		return peers.Never, ""
	}
	trust, account := h.trustOf(signer)
	if account == h.RootAccount && h.RootAccount != "" && !auth.RootPeerIsLocal(r) {
		return peers.Never, ""
	}
	if auth.DeniedPublishPrincipal(account, "") {
		return peers.Never, ""
	}
	return trust, account
}

// trustOf is the signer's trust now. A session key that an account key admitted
// acts as that account and holds AccountTrust at most. Any other signer is an
// admin or nobody: a sign-in key directly, or a delegated session key at its
// delegating wallet's current trust.
func (h *Handler) trustOf(signer []byte) (peers.TrustLevel, string) {
	if h.Delegations != nil {
		if account, trust, ok := h.Delegations.AccountSession(signer); ok {
			return min(trust, AccountTrust), account
		}
	}
	trust, account := h.walletTrust(signer)
	if trust < peers.Admin {
		return peers.Never, ""
	}
	return trust, account
}

func (h *Handler) walletTrust(signer []byte) (peers.TrustLevel, string) {
	if h.Delegations != nil {
		if wallet, root, ok := h.Delegations.DelegatedWallet(signer); ok {
			if root {
				return peers.Admin, h.RootAccount
			}
			return h.keyTrust(wallet)
		}
	}
	return h.keyTrust(signer)
}

func (h *Handler) keyTrust(signer []byte) (peers.TrustLevel, string) {
	for _, root := range h.RootKeys {
		if bytes.Equal(root, signer) {
			return peers.Admin, h.RootAccount
		}
	}
	if h.Admins == nil {
		return peers.Never, ""
	}
	user, err := h.Admins.GetUserBySigningPubKey(hex.EncodeToString(signer))
	if err != nil || user == nil {
		return peers.Never, ""
	}
	return user.TrustLevel, user.XPub
}

// accountMaySend counts one command of an account below Admin.
func (h *Handler) accountMaySend(account string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if h.recent == nil {
		h.recent = make(map[string]accountMinute)
	}
	for k, seen := range h.recent {
		if now.Sub(seen.start) >= time.Minute {
			delete(h.recent, k)
		}
	}
	seen, ok := h.recent[account]
	if !ok {
		seen.start = now
	}
	seen.count++
	h.recent[account] = seen
	return seen.count <= accountCommandsPerMinute
}

// claimNonce records signer+nonce, refusing one seen inside the window.
func (h *Handler) claimNonce(env Envelope) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if h.nonces == nil {
		h.nonces = make(map[string]time.Time)
	}
	for k, seen := range h.nonces {
		if now.Sub(seen) > 2*clockSkew {
			delete(h.nonces, k)
		}
	}
	key := string(env.Signer) + string(env.Nonce)
	if _, dup := h.nonces[key]; dup {
		return false
	}
	h.nonces[key] = now
	return true
}
