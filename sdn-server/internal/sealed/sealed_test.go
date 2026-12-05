package sealed

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rpc "github.com/DigitalArsenal/spacedatastandards.org/lib/go/RPC"
	flatbuffers "github.com/google/flatbuffers/go"
	"golang.org/x/crypto/curve25519"

	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/ecies"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// testSigner is an ML-DSA-65 key made from a fresh random seed at test time.
type testSigner struct{ seed, pub []byte }

func newTestSigner(t *testing.T) testSigner {
	t.Helper()
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	return testSigner{seed, pub}
}

type fixture struct {
	h                   *Handler
	nodeEnc             []byte // node's 1216-byte X25519+ML-KEM-768 public key
	nodeSign            []byte // node's ML-DSA-65 public key
	admin               testSigner
	viewer              testSigner
	replyPriv, replyPub []byte
	now                 time.Time
}

type users map[string]*auth.User

func (u users) GetUserBySigningPubKey(h string) (*auth.User, error) { return u[h], nil }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	encSeed, encPub, err := pqcrypto.GenerateHybrid()
	if err != nil {
		t.Fatal(err)
	}
	node := newTestSigner(t)
	admin, viewer := newTestSigner(t), newTestSigner(t)
	replyPriv, replyPub, _ := pqcrypto.GenerateHybrid()

	// The inner mux reports who it ran as, and echoes the body.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/echo", func(w http.ResponseWriter, r *http.Request) {
		s := auth.SessionFromContext(r.Context())
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, r.Method+" "+s.XPub+" "+s.TrustLevel.String()+" "+string(body))
	})
	f := &fixture{
		nodeEnc: encPub, nodeSign: node.pub,
		admin: admin, viewer: viewer, replyPriv: replyPriv, replyPub: replyPub,
		now: time.UnixMilli(1_800_000_000_000),
	}
	f.h = &Handler{
		EncryptionPriv: encSeed,
		SignerSeed:     node.seed,
		Admins: users{
			hex.EncodeToString(admin.pub):  {XPub: "xpub-admin", TrustLevel: peers.Admin},
			hex.EncodeToString(viewer.pub): {XPub: "xpub-viewer", TrustLevel: peers.Standard},
		},
		Next: mux,
		Now:  func() time.Time { return f.now },
	}
	return f
}

func (f *fixture) request(t *testing.T, signer testSigner, method, route, body string, at time.Time) []byte {
	t.Helper()
	raw, err := Seal(Body{Method: method, Route: route, Body: []byte(body), ReplyKey: f.replyPub}, SealOptions{
		RecipientPub: f.nodeEnc, SignerSeed: signer.seed, SessionID: "s1", Now: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *fixture) send(raw []byte) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, Route, bytes.NewReader(raw)))
	return rec
}

func TestSealedCommandRoundTrip(t *testing.T) {
	f := newFixture(t)
	req := f.request(t, f.admin, "PUT", "/api/echo", "rename node", f.now)
	if bytes.Contains(req, []byte("rename node")) || bytes.Contains(req, []byte("/api/echo")) {
		t.Fatal("the route or body travels in the clear")
	}
	rec := f.send(req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != ContentType {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}

	// The browser's side: verify the node's signature, open with the reply key.
	env, err := Open(rec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !env.Response || !bytes.Equal(env.Signer, f.nodeSign) {
		t.Fatalf("response not signed by the node: %+v", env)
	}
	body, err := env.Decrypt(f.replyPriv)
	if err != nil {
		t.Fatal(err)
	}
	reqEnv, _ := Open(req)
	if !bytes.Equal(body.RequestNonce, reqEnv.Nonce) || !bytes.Equal(body.RequestDigest, Digest(req)) {
		t.Fatal("response does not bind to the request")
	}
	if body.Status != 200 || string(body.Body) != "PUT xpub-admin admin rename node" {
		t.Fatalf("inner result %d %q", body.Status, body.Body)
	}
}

func TestSealedCommandRefusals(t *testing.T) {
	f := newFixture(t)
	cases := map[string]func() []byte{
		"non-admin signer": func() []byte { return f.request(t, f.viewer, "GET", "/api/echo", "", f.now) },
		"stale timestamp":  func() []byte { return f.request(t, f.admin, "GET", "/api/echo", "", f.now.Add(-3*time.Minute)) },
		"future timestamp": func() []byte { return f.request(t, f.admin, "GET", "/api/echo", "", f.now.Add(3*time.Minute)) },
		"flipped ciphertext bit": func() []byte {
			raw := f.request(t, f.admin, "GET", "/api/echo", "hello", f.now)
			env, _ := Open(raw)
			i := bytes.Index(raw, env.Ciphertext)
			raw[i] ^= 1
			return raw
		},
		"re-signed by another key": func() []byte {
			// Strip the admin's signature and re-sign the same ciphertext
			// as the viewer promoted to admin: the sealed body still names
			// the original signer.
			raw := f.request(t, f.viewer, "GET", "/api/echo", "", f.now)
			env, _ := Open(raw)
			env.Signer = f.admin.pub
			env.SenderKeyID = env.Signer
			buf := encodeEnvelope(env)
			return resign(buf, env, f.admin)
		},
		"garbage": func() []byte { return []byte("not an envelope at all") },
		"sealed to the wrong node": func() []byte {
			_, other, _ := pqcrypto.GenerateHybrid()
			raw, _ := Seal(Body{Method: "GET", Route: "/api/echo", ReplyKey: f.replyPub}, SealOptions{
				RecipientPub: other, SignerSeed: f.admin.seed, Now: f.now,
			})
			return raw
		},
		"classical X25519 reply key": func() []byte {
			// Built by hand: Seal itself refuses a 32-byte REPLY_KEY.
			raw := f.request(t, f.admin, "GET", "/api/echo", "", f.now)
			env, _ := Open(raw)
			x := make([]byte, 32)
			rand.Read(x)
			xpub, _ := curve25519.X25519(x, curve25519.Basepoint)
			h, ct, _ := ecies.SealField(f.nodeEnc, encodeBody(Body{Method: "GET", Route: "/api/echo", SignerKeyID: f.admin.pub, ReplyKey: xpub}), CiphertextField,
				ecies.WrapOptions{KeyExchange: ecies.X25519MLKEM768, Context: ContextRequest})
			env.Header, env.Ciphertext = h, ct
			return resign(encodeEnvelope(env), env, f.admin)
		},
		"classical Ed25519 signature": func() []byte { return classicalEnvelope(t, f) },
	}
	for name, build := range cases {
		if rec := f.send(build()); rec.Code == http.StatusOK {
			t.Errorf("%s: accepted", name)
		}
	}

	// A replay of an accepted command is refused.
	raw := f.request(t, f.admin, "GET", "/api/echo", "", f.now)
	if rec := f.send(raw); rec.Code != http.StatusOK {
		t.Fatalf("first send: %d", rec.Code)
	}
	if rec := f.send(raw); rec.Code != http.StatusConflict {
		t.Fatalf("replay: %d", rec.Code)
	}

	// The sealed route cannot be nested inside itself.
	env, _ := Open(f.send(f.request(t, f.admin, "POST", Route, "", f.now)).Body.Bytes())
	if body, _ := env.Decrypt(f.replyPriv); body.Status != http.StatusBadRequest {
		t.Fatalf("nested route: %d", body.Status)
	}
}

// classicalEnvelope is a well-formed pre-#1629 envelope: Ed25519 signatures
// and a classical X25519 $ENC with AES_256_CTR. The node refuses it unopened.
func classicalEnvelope(t *testing.T, f *fixture) []byte {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	x := make([]byte, 32)
	rand.Read(x)
	xpub, _ := curve25519.X25519(x, curve25519.Basepoint)
	h, ct, err := ecies.SealField(xpub, []byte("body"), CiphertextField, ecies.WrapOptions{KeyExchange: ecies.X25519, Context: ContextRequest})
	if err != nil {
		t.Fatal(err)
	}
	env := Envelope{Header: h, SessionID: "s1", SenderKeyID: pub, Timestamp: f.now, Nonce: make([]byte, NonceSize), Ciphertext: ct, Signer: pub}
	return classicalResign(nil, env, priv)
}

func classicalResign(_ []byte, env Envelope, key ed25519.PrivateKey) []byte {
	// Replace the ML-DSA-65 framing by hand: SIGNATURE_TYPE "Ed25519" and
	// 64-byte vectors, exactly what a pre-#1629 runtime sent.
	buf := encodeClassicalForTest(env)
	fb := ed25519.Sign(key, buf)
	root := rpcRoot(buf)
	for i := range fb {
		root.MutateSIGNATURE(i, fb[i])
		root.MutateCANONICAL_JSON_SIGNATURE(i, fb[i])
	}
	return buf
}

func TestClassicalEnvelopeRefused(t *testing.T) {
	f := newFixture(t)
	if _, err := Open(classicalEnvelope(t, f)); !errors.Is(err, ecies.ErrClassicalRefused) {
		t.Fatalf("classical envelope: %v", err)
	}
	// Seal refuses a classical recipient key and a classical reply key.
	x := make([]byte, 32)
	if _, err := Seal(Body{Method: "GET"}, SealOptions{RecipientPub: x, SignerSeed: f.admin.seed}); !errors.Is(err, ecies.ErrClassicalRefused) {
		t.Fatalf("32-byte recipient: %v", err)
	}
	if _, err := Seal(Body{Method: "GET", ReplyKey: x}, SealOptions{RecipientPub: f.nodeEnc, SignerSeed: f.admin.seed}); !errors.Is(err, ecies.ErrClassicalRefused) {
		t.Fatalf("32-byte reply key: %v", err)
	}
}

func TestCanonicalJSONIsStable(t *testing.T) {
	env := Envelope{
		Header: ecies.Header{KeyExchange: ecies.X25519MLKEM768, Symmetric: ecies.AES256GCM, EphemeralPub: []byte{1, 2}, NonceStart: []byte{3},
			Context: ContextRequest, KEMCiphertext: []byte{9}, AuthTag: []byte{10}},
		SessionID:   "a<b>&c",
		SenderKeyID: []byte{4}, Timestamp: time.UnixMilli(5), Nonce: []byte{6}, Ciphertext: []byte{7}, Signer: []byte{8},
	}
	got := string(CanonicalJSON(env))
	want := `{"VERSION":1,"DIRECTION":"Request","ENCRYPTION":{"VERSION":1,"KEY_EXCHANGE":"X25519_MLKEM768","SYMMETRIC":"AES_256_GCM","KEY_DERIVATION":"HKDF_SHA256","EPHEMERAL_PUBLIC_KEY":"AQI=","NONCE_START":"Aw==","CONTEXT":"RPC/1|request","KEM_CIPHERTEXT":"CQ==","AUTH_TAG":"Cg=="},"SESSION_ID":"a<b>&c","SENDER_KEY_ID":"BA==","TIMESTAMP":5,"NONCE":"Bg==","CIPHERTEXT":"Bw==","SIGNER_PUBLIC_KEY":"CA==","SIGNATURE_TYPE":"ML-DSA-65"}`
	if got != want {
		t.Fatalf("canonical JSON\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, "\\u003c") {
		t.Fatal("HTML escaping leaked into the canonical form")
	}
}

// resign signs buf (built with zeroed signature vectors) as key.
func resign(buf []byte, env Envelope, key testSigner) []byte {
	fb, _ := pqcrypto.MLDSA65Sign(key.seed, buf)
	js, _ := pqcrypto.MLDSA65Sign(key.seed, CanonicalJSON(env))
	root := getRoot(buf)
	for i := range fb {
		root.MutateSIGNATURE(i, fb[i])
		root.MutateCANONICAL_JSON_SIGNATURE(i, js[i])
	}
	return buf
}

func getRoot(buf []byte) interface {
	MutateSIGNATURE(int, byte) bool
	MutateCANONICAL_JSON_SIGNATURE(int, byte) bool
} {
	return rpcRoot(buf)
}

type fakeDelegations map[string]ed25519.PublicKey

func (d fakeDelegations) DelegatedWallet(s ed25519.PublicKey) (ed25519.PublicKey, bool, bool) {
	w, ok := d[string(s)]
	return w, false, ok
}
func (d fakeDelegations) RevokeDelegation(s ed25519.PublicKey) { delete(d, string(s)) }

// A browser session key signs commands at its delegating wallet's trust, now.
func TestDelegatedSessionKeys(t *testing.T) {
	f := newFixture(t)
	viewerSessionPriv, adminSessionPriv := newTestSigner(t), newTestSigner(t)
	delegations := fakeDelegations{
		string(adminSessionPriv.pub):  f.admin.pub,
		string(viewerSessionPriv.pub): f.viewer.pub,
	}
	f.h.Delegations = delegations

	rec := f.send(f.request(t, adminSessionPriv, "GET", "/api/echo", "", f.now))
	env, err := Open(rec.Body.Bytes())
	if rec.Code != http.StatusOK || err != nil {
		t.Fatalf("admin session key: %d %v", rec.Code, err)
	}
	if body, _ := env.Decrypt(f.replyPriv); !strings.Contains(string(body.Body), "xpub-admin admin") {
		t.Fatalf("ran as %q", body.Body)
	}
	if rec := f.send(f.request(t, viewerSessionPriv, "GET", "/api/echo", "", f.now)); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer session key = %d, want 403", rec.Code)
	}

	// Demoting the wallet takes effect on the next command.
	users := f.h.Admins.(users)
	users[hex.EncodeToString(f.admin.pub)].TrustLevel = peers.Standard
	if rec := f.send(f.request(t, adminSessionPriv, "GET", "/api/echo", "", f.now)); rec.Code != http.StatusForbidden {
		t.Fatalf("demoted wallet's session key = %d, want 403", rec.Code)
	}
	users[hex.EncodeToString(f.admin.pub)].TrustLevel = peers.Admin

	// Sign-out revokes the session key.
	if rec := f.send(f.request(t, adminSessionPriv, "POST", RevokeRoute, "", f.now)); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if rec := f.send(f.request(t, adminSessionPriv, "GET", "/api/echo", "", f.now)); rec.Code != http.StatusForbidden {
		t.Fatalf("revoked session key = %d, want 403", rec.Code)
	}
}

// encodeClassicalForTest is encodeEnvelope as a pre-#1629 runtime wrote it:
// SIGNATURE_TYPE "Ed25519" and 64-byte signature vectors.
func encodeClassicalForTest(env Envelope) []byte {
	b := flatbuffers.NewBuilder(512 + len(env.Ciphertext))
	eph := b.CreateByteVector(env.Header.EphemeralPub)
	nonceStart := b.CreateByteVector(env.Header.NonceStart)
	ctx := b.CreateString(env.Header.Context)
	rpc.ENCStart(b)
	rpc.ENCAddVERSION(b, 1)
	rpc.ENCAddKEY_EXCHANGE(b, rpc.KeyExchange(env.Header.KeyExchange))
	rpc.ENCAddSYMMETRIC(b, rpc.SymmetricAlgoAES_256_CTR)
	rpc.ENCAddKEY_DERIVATION(b, rpc.KDFHKDF_SHA256)
	rpc.ENCAddEPHEMERAL_PUBLIC_KEY(b, eph)
	rpc.ENCAddNONCE_START(b, nonceStart)
	rpc.ENCAddCONTEXT(b, ctx)
	encOff := rpc.ENCEnd(b)
	sender := b.CreateByteVector(env.SenderKeyID)
	nonce := b.CreateByteVector(env.Nonce)
	ciphertext := b.CreateByteVector(env.Ciphertext)
	signer := b.CreateByteVector(env.Signer)
	sigType := b.CreateString("Ed25519")
	sig := b.CreateByteVector(make([]byte, 64))
	jsonSig := b.CreateByteVector(make([]byte, 64))
	rpc.RPCStart(b)
	rpc.RPCAddVERSION(b, 1)
	rpc.RPCAddENCRYPTION(b, encOff)
	rpc.RPCAddSENDER_KEY_ID(b, sender)
	rpc.RPCAddTIMESTAMP(b, uint64(env.Timestamp.UnixMilli()))
	rpc.RPCAddNONCE(b, nonce)
	rpc.RPCAddCIPHERTEXT(b, ciphertext)
	rpc.RPCAddSIGNER_PUBLIC_KEY(b, signer)
	rpc.RPCAddSIGNATURE_TYPE(b, sigType)
	rpc.RPCAddSIGNATURE(b, sig)
	rpc.RPCAddCANONICAL_JSON_SIGNATURE(b, jsonSig)
	rpc.FinishSizePrefixedRPCBuffer(b, rpc.RPCEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}
