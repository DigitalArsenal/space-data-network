package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sealed"
)

// fromAway makes a request look like one that a proxy in front of the node
// forwarded: the node treats it as remote.
type fromAway struct{}

func (fromAway) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	r.Header.Set("Origin", "https://spaceaware.io")
	return http.DefaultTransport.RoundTrip(r)
}

// profileAccount is one person: the wallet's sign-in key, and the one-day
// session key the wallet delegated.
type profileAccount struct {
	name, xpub string
	wallet     ed25519.PrivateKey
	session    []byte
}

func newProfileAccount(t *testing.T, name string) *profileAccount {
	t.Helper()
	_, wallet, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	return &profileAccount{name: name, xpub: "account-" + hex.EncodeToString(wallet.Public().(ed25519.PublicKey))[:24], wallet: wallet, session: seed}
}

func (a *profileAccount) key() string {
	return hex.EncodeToString(a.wallet.Public().(ed25519.PublicKey))
}

func profileRecord(name string) []byte {
	b := flatbuffers.NewBuilder(256)
	dn, mail := b.CreateString(name), b.CreateString("person@example.test")
	EPM.EPMStart(b)
	EPM.EPMAddDN(b, dn)
	EPM.EPMAddEMAIL(b, mail)
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func awayRequest(t *testing.T, client *http.Client, method, url, contentType string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, answer
}

// TestAccountProfileFromAnotherSite: an account below Admin stores and reads its
// own profile through the sealed transport, from another site's page, and gets
// nothing else (stack #3982).
func TestAccountProfileFromAnotherSite(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for an account's profile on a real daemon")
	}
	d := newPublicationDaemon(t, publicationBinary(t), "account-profile", "", "", "keep-all")
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "remote_requires_sealed: false") {
		t.Fatal("the test config no longer names remote_requires_sealed")
	}
	if err := os.WriteFile(d.cfg, []byte(strings.Replace(string(raw), "remote_requires_sealed: false", "remote_requires_sealed: true", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	away := &http.Client{Transport: fromAway{}, Timeout: 2 * time.Minute}
	post := func(path string, body any) (int, []byte) {
		t.Helper()
		sent, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return awayRequest(t, away, http.MethodPost, d.base+path, "application/json", sent)
	}
	var info struct {
		Sealed struct {
			EncryptionKey string `json:"encryption_key"`
			SigningKey    string `json:"signing_key"`
		} `json:"sealed_transport"`
	}
	status, body := awayRequest(t, away, http.MethodGet, d.base+"/api/node/info", "", nil)
	if err := json.Unmarshal(body, &info); err != nil || status != http.StatusOK {
		t.Fatalf("node info: HTTP %d, %v", status, err)
	}
	node := sealed.NodeKeys{}
	if node.EncryptionKey, err = hex.DecodeString(info.Sealed.EncryptionKey); err != nil {
		t.Fatal(err)
	}
	if node.SigningKey, err = hex.DecodeString(info.Sealed.SigningKey); err != nil {
		t.Fatal(err)
	}

	enroll := func(a *profileAccount, trust string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"xpub": a.xpub, "name": a.name, "trust_level": trust, "signing_pubkey_hex": a.key()})
		d.request(t, http.MethodPost, "/api/auth/users", "application/json", body, http.StatusCreated)
	}
	signIn := func(a *profileAccount) int {
		t.Helper()
		status, body := post("/api/auth/challenge", map[string]any{"client_pubkey_hex": a.key(), "ts": time.Now().Unix()})
		if status != http.StatusOK {
			return status
		}
		var c struct {
			ID        string `json:"challenge_id"`
			Challenge string `json:"challenge"`
		}
		if err := json.Unmarshal(body, &c); err != nil {
			t.Fatal(err)
		}
		challenge, err := base64.RawStdEncoding.DecodeString(c.Challenge)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := sealed.NewSigner(a.session)
		if err != nil {
			t.Fatal(err)
		}
		expires := uint64(time.Now().Add(time.Hour).UnixMilli())
		status, _ = post("/api/auth/delegate", map[string]any{
			"challenge_id": c.ID, "client_pubkey_hex": a.key(), "session_pubkey_hex": hex.EncodeToString(signer.Public),
			"expires_at_ms": expires,
			"signature_hex": hex.EncodeToString(ed25519.Sign(a.wallet, auth.DelegationDigest(challenge, signer.Public, expires))),
		})
		return status
	}
	call := func(a *profileAccount, method, route string, body []byte) (int, []byte) {
		t.Helper()
		contentType := ""
		if body != nil {
			contentType = epm.EPMContentType
		}
		got, err := sealed.Call(context.Background(), away, d.base, node, a.session, method, route, body, contentType)
		if err != nil {
			t.Fatalf("%s %s %s: %v", a.name, method, route, err)
		}
		return got.Status, got.Body
	}
	want := func(what string, got, wanted int, body []byte) {
		t.Helper()
		if got != wanted {
			t.Fatalf("%s: HTTP %d, want %d; %.300q", what, got, wanted, body)
		}
		t.Logf("%s: HTTP %d", what, got)
	}

	// A page of another site may send a sealed command.
	req, _ := http.NewRequest(http.MethodOptions, d.base+sealed.Route, nil)
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	res, err := away.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent || res.Header.Get("Access-Control-Allow-Origin") != "https://spaceaware.io" || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("preflight of %s: HTTP %d %v", sealed.Route, res.StatusCode, res.Header)
	}

	avery, blake := newProfileAccount(t, "Avery"), newProfileAccount(t, "Blake")
	limited, stranger := newProfileAccount(t, "Limited"), newProfileAccount(t, "Stranger")
	enroll(avery, "standard")
	enroll(blake, "standard")
	enroll(limited, "limited")
	for _, a := range []*profileAccount{avery, blake, limited} {
		want(a.name+" signs in", signIn(a), http.StatusOK, nil)
	}
	if got := signIn(stranger); got == http.StatusOK {
		t.Fatal("an account that is not on the node signed in")
	}

	// Its own profile: stored, signed and read back.
	got, body := call(avery, http.MethodGet, "/api/auth/epm", nil)
	want("Avery's profile before the first save", got, http.StatusNotFound, body)
	got, body = call(avery, http.MethodPut, "/api/auth/epm", profileRecord("Avery Quinn"))
	want("Avery saves a profile", got, http.StatusOK, body)
	if err := epm.VerifyEPMSignature(body); err != nil {
		t.Fatalf("the stored record does not verify: %v", err)
	}
	if name := string(EPM.GetSizePrefixedRootAsEPM(body, 0).DN()); name != "Avery Quinn" {
		t.Fatalf("the stored record names %q", name)
	}
	got, body = call(avery, http.MethodGet, "/api/auth/epm", nil)
	want("Avery reads it back", got, http.StatusOK, body)
	var kept struct {
		CID string `json:"cid"`
	}
	if err := json.Unmarshal(body, &kept); err != nil || kept.CID == "" || !bytes.Contains(body, []byte("Avery Quinn")) {
		t.Fatalf("read back: %v %.300q", err, body)
	}
	got, body = call(blake, http.MethodGet, "/api/auth/epm", nil)
	want("Blake's own profile is still empty", got, http.StatusNotFound, body)

	// Nothing else, however it is spelled.
	for _, c := range []struct{ method, route string }{
		{http.MethodDelete, "/api/auth/epm"}, {http.MethodPost, "/api/auth/epm"},
		{http.MethodGet, "/api/auth/epm/"}, {http.MethodGet, "/api/auth/epm?xpub=" + blake.xpub}, {http.MethodGet, "/api/auth/epm/../users"},
		{http.MethodGet, "//api/auth/epm"}, {http.MethodGet, "/api/auth/users"}, {http.MethodPost, "/api/auth/users"},
		{http.MethodPut, "/api/auth/users/" + avery.xpub}, {http.MethodGet, "/api/node/epm"}, {http.MethodPut, "/api/node/epm"},
		{http.MethodGet, "/api/v1/admin/peers"}, {http.MethodPost, "/api/v1/data/publish/"}, {http.MethodGet, "/api/auth/me"},
	} {
		got, body := call(avery, c.method, c.route, nil)
		want("Avery, "+c.method+" "+c.route, got, http.StatusForbidden, body)
	}
	for _, a := range []*profileAccount{limited, stranger} {
		got, body := call(a, http.MethodPut, "/api/auth/epm", profileRecord(a.name))
		want(a.name+" saves a profile", got, http.StatusForbidden, body)
	}
	status, body = awayRequest(t, away, http.MethodPut, d.base+"/api/auth/epm", epm.EPMContentType, profileRecord("Unsealed"))
	want("a profile sent unsealed", status, http.StatusForbidden, body)

	// An account removed from the node, or signed out, saves nothing more.
	d.request(t, http.MethodDelete, "/api/auth/users/"+blake.xpub, "", nil, http.StatusOK)
	got, body = call(blake, http.MethodPut, "/api/auth/epm", profileRecord("Blake"))
	want("Blake after being removed", got, http.StatusForbidden, body)
	got, body = call(avery, http.MethodPost, sealed.RevokeRoute, nil)
	want("Avery signs out", got, http.StatusOK, body)
	got, body = call(avery, http.MethodGet, "/api/auth/epm", nil)
	want("Avery after signing out", got, http.StatusForbidden, body)
}
