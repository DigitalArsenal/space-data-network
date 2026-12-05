package sealed

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// Cross-runtime vectors with sdn-js src/sealed-rpc.ts. Fixed, test-only
// seeds: the node's 96-byte X25519+ML-KEM-768 seed, the node's and the
// admin's 32-byte ML-DSA-65 seeds, the one-use 96-byte reply seed.
var (
	vecNodeEncPriv  = bytes.Repeat([]byte{0x11}, pqcrypto.HybridSeedSize)
	vecNodeSignSeed = bytes.Repeat([]byte{0x22}, 32)
	vecAdminSeed    = bytes.Repeat([]byte{0x33}, 32)
	vecReplyPriv    = bytes.Repeat([]byte{0x44}, pqcrypto.HybridSeedSize)
)

type vector struct {
	NodeEncPrivHex string `json:"nodeEncPrivHex"`
	NodeEncPubHex  string `json:"nodeEncPubHex"`
	NodeSignPubHex string `json:"nodeSignPubHex"`
	AdminSeedHex   string `json:"adminSeedHex"`
	ReplyPrivHex   string `json:"replyPrivHex"`
	RequestHex     string `json:"requestHex"`
	RequestJSON    string `json:"requestCanonicalJson"`
	ResponseHex    string `json:"responseHex"`
	Method         string `json:"method"`
	Route          string `json:"route"`
	Body           string `json:"body"`
}

// Regenerate with: SEALED_WRITE_VECTOR=1 go test ./internal/sealed -run TestGoVector
func TestGoVector(t *testing.T) {
	path := filepath.Join("testdata", "go-vector.json")
	if os.Getenv("SEALED_WRITE_VECTOR") == "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("no committed Go vector")
		}
		// The committed Go vector must still open here.
		var v vector
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		req, _ := hex.DecodeString(v.RequestHex)
		env, err := Open(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := env.Decrypt(vecNodeEncPriv)
		if err != nil || body.Route != v.Route {
			t.Fatalf("committed Go vector: %v", err)
		}
		resp, _ := hex.DecodeString(v.ResponseHex)
		renv, err := Open(resp)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := renv.Decrypt(vecReplyPriv); err != nil {
			t.Fatal(err)
		}
		return
	}
	nodePub, _ := pqcrypto.HybridPublicKey(vecNodeEncPriv)
	replyPub, _ := pqcrypto.HybridPublicKey(vecReplyPriv)
	nodeSignPub, _ := pqcrypto.MLDSA65PublicKey(vecNodeSignSeed)
	now := time.UnixMilli(1_800_000_000_000)
	req, err := Seal(Body{Method: "PUT", Route: "/api/node/epm", Body: []byte("hello <node> & co"), ReplyKey: replyPub},
		SealOptions{RecipientPub: nodePub, SignerSeed: vecAdminSeed, SessionID: "s-1", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	env, err := Open(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Seal(Body{Status: 200, Body: []byte("ok"), BodyFileID: "text/plain", RequestNonce: env.Nonce, RequestDigest: Digest(req)},
		SealOptions{Response: true, RecipientPub: replyPub, SignerSeed: vecNodeSignSeed, SessionID: "s-1", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.MarshalIndent(vector{
		NodeEncPrivHex: hex.EncodeToString(vecNodeEncPriv), NodeEncPubHex: hex.EncodeToString(nodePub),
		NodeSignPubHex: hex.EncodeToString(nodeSignPub),
		AdminSeedHex:   hex.EncodeToString(vecAdminSeed), ReplyPrivHex: hex.EncodeToString(vecReplyPriv),
		RequestHex: hex.EncodeToString(req), RequestJSON: string(CanonicalJSON(env)), ResponseHex: hex.EncodeToString(resp),
		Method: "PUT", Route: "/api/node/epm", Body: "hello <node> & co",
	}, "", "  ")
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The committed JavaScript vector must open here.
func TestJSVectorOpensInGo(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "js-vector.json"))
	if err != nil {
		t.Fatal("no committed JS vector")
	}
	var v struct {
		NodeEncPrivHex      string `json:"nodeEncPrivHex"`
		SessionPubHex       string `json:"sessionPubHex"`
		RequestHex          string `json:"requestHex"`
		Method, Route, Body string
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	req, _ := hex.DecodeString(v.RequestHex)
	env, err := Open(req)
	if err != nil {
		t.Fatalf("Go could not verify the JS envelope: %v", err)
	}
	if hex.EncodeToString(env.Signer) != v.SessionPubHex {
		t.Fatal("signer mismatch")
	}
	priv, _ := hex.DecodeString(v.NodeEncPrivHex)
	body, err := env.Decrypt(priv)
	if err != nil {
		t.Fatalf("Go could not open the JS envelope: %v", err)
	}
	if body.Method != v.Method || body.Route != v.Route || string(body.Body) != v.Body {
		t.Fatalf("body %+v", body)
	}
}

// TestClassicalJSVectorRefused (#1629): classical-js-vector.json is the
// envelope sdn-js wrote before the post-quantum cut (Ed25519 signature,
// X25519 + AES-256-CTR $ENC). Go refuses it as classical before anything else.
func TestClassicalJSVectorRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "classical-js-vector.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		RequestHex string `json:"requestHex"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	req, _ := hex.DecodeString(v.RequestHex)
	if _, err := Open(req); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("classical envelope: %v, want ErrClassicalRefused", err)
	}
}
