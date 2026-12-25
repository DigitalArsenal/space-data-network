package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/mr-tron/base58"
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

// profileAccount is one person: the wallet's sign-in key and account key, and
// the one-day session key of their page.
type profileAccount struct {
	name, xpub string
	wallet     ed25519.PrivateKey
	account    *secp256k1.PrivateKey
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
	account, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	// A BIP-44 account xpub (depth 3) of that key.
	raw := append([]byte{0x04, 0x88, 0xB2, 0x1E, 3, 0, 0, 0, 0, 0x80, 0, 0, 0}, seed...)
	raw = append(raw, account.PubKey().SerializeCompressed()...)
	sum := sha256.Sum256(raw)
	sum = sha256.Sum256(sum[:])
	return &profileAccount{name: name, xpub: base58.Encode(append(raw, sum[:4]...)), wallet: wallet, account: account, session: seed}
}

// statement is what the wallet signs with the account key at sign-in.
func (a *profileAccount) statement(t *testing.T, origin string, expires time.Time) string {
	t.Helper()
	signer, err := sealed.NewSigner(a.session)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("sdn-module-delivery-key/2\nml-dsa-65:%x\nxpub:%s\norigin:%s\nexpires:%d\n", signer.Public, a.xpub, origin, expires.Unix())
}

// proof is what the page sends: an identity record about the session key that
// carries a statement signed by a's account key, and is signed by a session key.
func (a *profileAccount) proof(t *testing.T, statement string, session []byte) []byte {
	t.Helper()
	digest := sha256.Sum256([]byte(statement))
	return a.record(t, statement, hex.EncodeToString(ecdsa.Sign(a.account, digest[:]).Serialize()), session)
}

func (a *profileAccount) record(t *testing.T, statement, signature string, session []byte) []byte {
	t.Helper()
	sessionKey := strings.TrimPrefix(strings.Split(statement, "\n")[1], "ml-dsa-65:")
	build := func(recordSignature string) []byte {
		b := flatbuffers.NewBuilder(32 << 10)
		text := func(s string) flatbuffers.UOffsetT { return b.CreateString(s) }
		mlDSA, secp := text("ml-dsa-65"), text("secp256k1")
		account := text(hex.EncodeToString(a.account.PubKey().SerializeCompressed()))
		var keys []flatbuffers.UOffsetT
		for _, k := range []struct{ public, algorithm, xpub flatbuffers.UOffsetT }{{text(sessionKey), mlDSA, 0}, {account, secp, text(a.xpub)}} {
			EPM.CryptoKeyStart(b)
			EPM.CryptoKeyAddPUBLIC_KEY(b, k.public)
			EPM.CryptoKeyAddALGORITHM(b, k.algorithm)
			EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
			if k.xpub != 0 {
				EPM.CryptoKeyAddXPUB(b, k.xpub)
			}
			keys = append(keys, EPM.CryptoKeyEnd(b))
		}
		signedPayload, by, der := text(hex.EncodeToString([]byte(statement))), text(signature), text("der")
		EPM.ChainProofStart(b)
		EPM.ChainProofAddPUBLIC_KEY(b, account)
		EPM.ChainProofAddSIGNED_PAYLOAD(b, signedPayload)
		EPM.ChainProofAddSIGNATURE(b, by)
		EPM.ChainProofAddALGORITHM(b, secp)
		EPM.ChainProofAddENCODING(b, der)
		entry := EPM.ChainProofEnd(b)
		EPM.EPMStartKEYSVector(b, len(keys))
		for i := len(keys) - 1; i >= 0; i-- {
			b.PrependUOffsetT(keys[i])
		}
		keyList := b.EndVector(len(keys))
		EPM.EPMStartCHAIN_PROOFSVector(b, 1)
		b.PrependUOffsetT(entry)
		proofs := b.EndVector(1)
		signed := text(recordSignature)
		EPM.EPMStart(b)
		EPM.EPMAddKEYS(b, keyList)
		EPM.EPMAddCHAIN_PROOFS(b, proofs)
		EPM.EPMAddSIGNATURE(b, signed)
		EPM.EPMAddSIGNATURE_ALGORITHM(b, mlDSA)
		EPM.EPMAddSIGNATURE_TIMESTAMP(b, 1_798_000_000)
		EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
		return append([]byte(nil), b.FinishedBytes()...)
	}
	payload, err := epm.EPMSigningPayload(build(""))
	if err != nil {
		t.Fatal(err)
	}
	bySession, err := pqcrypto.MLDSA65Sign(session, payload)
	if err != nil {
		t.Fatal(err)
	}
	return build(hex.EncodeToString(bySession))
}

func (a *profileAccount) key() string {
	return hex.EncodeToString(a.wallet.Public().(ed25519.PublicKey))
}

func profileRecord(name string) []byte { return profileWithPhoto(name, "") }

func profileWithPhoto(name, photo string) []byte {
	b := flatbuffers.NewBuilder(256)
	dn, mail := b.CreateString(name), b.CreateString("person@example.test")
	var picture flatbuffers.UOffsetT
	if photo != "" {
		picture = b.CreateString(photo)
	}
	EPM.EPMStart(b)
	if picture != 0 {
		EPM.EPMAddPHOTO(b, picture)
	}
	EPM.EPMAddDN(b, dn)
	EPM.EPMAddEMAIL(b, mail)
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

// altNames is a record whose ALTERNATE_NAMES holds count entries that all point
// at one string of size bytes.
func altNames(count, size int) []byte {
	b := flatbuffers.NewBuilder(size + 4*count + 256)
	name := b.CreateString(strings.Repeat("n", size))
	EPM.EPMStartALTERNATE_NAMESVector(b, count)
	for i := 0; i < count; i++ {
		b.PrependUOffsetT(name)
	}
	names := b.EndVector(count)
	EPM.EPMStart(b)
	EPM.EPMAddALTERNATE_NAMES(b, names)
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

// claimedNames is a small record that claims four billion alternate names.
func claimedNames(t *testing.T) []byte {
	t.Helper()
	record := altNames(1, 9)
	text := bytes.Index(record, []byte("nnnnnnnnn")) - 4
	for at := 4; at+4 <= len(record); at += 4 {
		if at+int(binary.LittleEndian.Uint32(record[at:])) == text && binary.LittleEndian.Uint32(record[at-4:]) == 1 {
			binary.LittleEndian.PutUint32(record[at-4:], 0xFFFFFFF0)
			if n := EPM.GetSizePrefixedRootAsEPM(record, 0).ALTERNATE_NAMESLength(); n != 0xFFFFFFF0 {
				t.Fatalf("the record claims %d names", n)
			}
			return record
		}
	}
	t.Fatal("no ALTERNATE_NAMES vector in the record")
	return nil
}

// oneTextEverywhere repeats one long string in every name field.
func oneTextEverywhere(size int) []byte {
	b := flatbuffers.NewBuilder(size + 256)
	text := b.CreateString(strings.Repeat("t", size))
	EPM.EPMStart(b)
	EPM.EPMAddDN(b, text)
	EPM.EPMAddLEGAL_NAME(b, text)
	EPM.EPMAddFAMILY_NAME(b, text)
	EPM.EPMAddGIVEN_NAME(b, text)
	EPM.EPMAddJOB_TITLE(b, text)
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

// recordAbout is a profile that claims to be about another key.
func recordAbout(name, key string) []byte {
	b := flatbuffers.NewBuilder(512)
	dn, pub := b.CreateString(name), b.CreateString(key)
	EPM.CryptoKeyStart(b)
	EPM.CryptoKeyAddPUBLIC_KEY(b, pub)
	EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
	claimed := EPM.CryptoKeyEnd(b)
	EPM.EPMStartKEYSVector(b, 1)
	b.PrependUOffsetT(claimed)
	keys := b.EndVector(1)
	EPM.EPMStart(b)
	EPM.EPMAddDN(b, dn)
	EPM.EPMAddKEYS(b, keys)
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
	// Casey is an account the config file names, so it starts without a row.
	casey := newProfileAccount(t, "Casey")
	entry := fmt.Sprintf("users:\n  - xpub: %q\n    name: Casey\n    trust_level: standard\n    signing_pubkey_hex: %q\n", casey.xpub, casey.key())
	cfg := strings.Replace(string(raw), "remote_requires_sealed: false", "remote_requires_sealed: true", 1)
	if strings.Contains(cfg, "\nusers: []\n") {
		cfg = strings.Replace(cfg, "users: []\n", entry, 1)
	} else if !strings.Contains(cfg, "\nusers:") {
		cfg += entry
	} else {
		t.Fatal("the test config already names accounts")
	}
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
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
	// The wallet's own sign-in to this node, which admins use.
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

	// The page's sign-in, by the proof its wallet signed on the page's own site.
	const site = "https://spaceaware.io"
	day := time.Now().Add(24 * time.Hour)
	byProof := func(what string, proof []byte, wanted int, answer string) {
		t.Helper()
		got, body := awayRequest(t, away, http.MethodPost, d.base+"/api/auth/delegate", epm.EPMContentType, proof)
		want(what, got, wanted, body)
		if !bytes.Contains(body, []byte(answer)) {
			t.Fatalf("%s: %.300q, want %q", what, body, answer)
		}
	}
	pageProof := func(a *profileAccount, origin string, expires time.Time) []byte {
		t.Helper()
		return a.proof(t, a.statement(t, origin, expires), a.session)
	}
	admit := func(a *profileAccount) {
		t.Helper()
		byProof(a.name+"'s proof", pageProof(a, site, day), http.StatusNoContent, "")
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
	admit(avery)
	admit(blake)
	for _, a := range []*profileAccount{limited, stranger} {
		byProof(a.name+"'s proof", pageProof(a, site, day), http.StatusOK, "no_account")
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

	// Saving it again unchanged keeps the one record; a change makes a new one.
	saved := func(a *profileAccount, record []byte) []byte {
		t.Helper()
		got, body := call(a, http.MethodPut, "/api/auth/epm", record)
		want(a.name+" saves a profile", got, http.StatusOK, body)
		return body
	}
	first := saved(blake, profileRecord("Blake Reyes"))
	time.Sleep(1100 * time.Millisecond) // records are stamped in whole seconds
	if !bytes.Equal(first, saved(blake, profileRecord("Blake Reyes"))) {
		t.Fatal("saving an unchanged profile made a second record")
	}
	if bytes.Equal(first, saved(blake, profileRecord("Blake M. Reyes"))) {
		t.Fatal("a changed profile kept the old record")
	}
	if got, body = call(avery, http.MethodGet, "/api/auth/epm", nil); got != http.StatusOK || !bytes.Contains(body, []byte("Avery Quinn")) || bytes.Contains(body, []byte("Blake")) {
		t.Fatalf("Avery reads another profile: HTTP %d %.300q", got, body)
	}
	if got := epm.AccountEPMSubjectKeyHex(saved(blake, recordAbout("Blake", avery.key()))); got != blake.key() {
		t.Fatalf("Blake's record is about %s", got)
	}

	// The photo is part of the record; the record itself is read back by its type.
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	photo := "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())
	withPhoto := saved(avery, profileWithPhoto("Avery Quinn", photo))
	if err := epm.VerifyEPMSignature(withPhoto); err != nil {
		t.Fatalf("the record with a photo does not verify: %v", err)
	}
	read, err := sealed.Call(context.Background(), away, d.base, node, avery.session, http.MethodGet, "/api/auth/epm", nil, epm.EPMContentType)
	if err != nil || read.Status != http.StatusOK || !bytes.Equal(read.Body, withPhoto) || string(EPM.GetSizePrefixedRootAsEPM(read.Body, 0).PHOTO()) != photo {
		t.Fatalf("the record read back: HTTP %d %v", read.Status, err)
	}
	if string(EPM.GetSizePrefixedRootAsEPM(saved(avery, profileWithPhoto("Avery Quinn", "data:text/html;base64,PGI+")), 0).PHOTO()) != "" {
		t.Fatal("something that is no picture became the photo")
	}

	// Records made to exhaust the node are refused, and it keeps answering.
	for _, c := range []struct {
		what   string
		record []byte
		wanted int
	}{
		{"four billion claimed names", claimedNames(t), http.StatusBadRequest},
		{"10,000 names of one 20 KB text", altNames(10_000, 20_000), http.StatusBadRequest},
		{"one 60 KB text in five fields", oneTextEverywhere(60_000), http.StatusRequestEntityTooLarge},
		{"a record of 70 KB", oneTextEverywhere(70_000), http.StatusRequestEntityTooLarge},
		{"no record at all", []byte("not a record"), http.StatusBadRequest},
	} {
		got, body := call(blake, http.MethodPut, "/api/auth/epm", c.record)
		want(c.what, got, c.wanted, body)
	}
	saved(blake, profileRecord("Blake Reyes"))

	// The account of the config file stores its profile too.
	admit(casey)
	saved(casey, profileRecord("Casey Lind"))
	if got, body = call(casey, http.MethodGet, "/api/auth/epm", nil); got != http.StatusOK || !bytes.Contains(body, []byte("Casey Lind")) {
		t.Fatalf("Casey reads it back: HTTP %d %.300q", got, body)
	}

	// A proof counts from the page's own site, for a day at most, unchanged, and
	// signed by the session key it names.
	drew, robin := newProfileAccount(t, "Drew"), newProfileAccount(t, "Robin")
	byProof("Drew's proof before the account is active", pageProof(drew, site, day), http.StatusOK, "no_account")
	enroll(drew, "standard")
	enroll(robin, "admin")
	const refused = "authentication_failed"
	byProof("a proof for another site", pageProof(drew, "https://example.test", day), http.StatusForbidden, refused)
	byProof("a proof that has ended", pageProof(drew, site, time.Now().Add(-time.Minute)), http.StatusForbidden, refused)
	byProof("a proof for a week", pageProof(drew, site, time.Now().Add(7*24*time.Hour)), http.StatusForbidden, refused)
	its := drew.statement(t, site, day)
	digest := sha256.Sum256([]byte(its))
	byProof("Drew's proof in Robin's name", drew.record(t, strings.Replace(its, drew.xpub, robin.xpub, 1), hex.EncodeToString(ecdsa.Sign(drew.account, digest[:]).Serialize()), drew.session), http.StatusForbidden, refused)
	byProof("a proof another session key signed", drew.proof(t, its, robin.session), http.StatusForbidden, refused)
	altered := pageProof(drew, site, day)
	altered[bytes.LastIndex(altered, []byte(hex.EncodeToString([]byte("expires:"))))+16] ^= 1
	byProof("a proof changed on its way", altered, http.StatusForbidden, refused)
	byProof("no record at all", []byte("not a record"), http.StatusForbidden, refused)

	// Blake, and Robin the admin, claim the session key of Drew's page. It never
	// acts as either of them.
	claimed := strings.Replace(its, drew.xpub, blake.xpub, 1)
	byProof("Blake's proof naming Drew's session key", blake.proof(t, claimed, blake.session), http.StatusForbidden, refused)
	for _, a := range []*profileAccount{blake, robin} {
		claimant := *a
		claimant.session = drew.session
		want(a.name+"'s wallet delegates Drew's session key", signIn(&claimant), http.StatusOK, nil)
		if a == blake {
			got, body = call(drew, http.MethodPut, "/api/auth/epm", profileRecord("Drew"))
			want("Drew's page before its own proof", got, http.StatusForbidden, body)
		}
		admit(drew)
		saved(drew, profileRecord("Drew Vale"))
		if got, body = call(a, http.MethodGet, "/api/auth/epm", nil); bytes.Contains(body, []byte("Drew")) {
			t.Fatalf("Drew's profile went to %s: HTTP %d %.300q", a.name, got, body)
		}
	}

	// A wallet's sign-in to the node opens nothing for an account below Admin,
	// and a page's proof makes no admin.
	lee := newProfileAccount(t, "Lee")
	enroll(lee, "standard")
	want("Lee signs in with the wallet", signIn(lee), http.StatusOK, nil)
	got, body = call(lee, http.MethodGet, "/api/auth/epm", nil)
	want("Lee, signed in with the wallet: reads the profile", got, http.StatusForbidden, body)
	admit(robin)
	saved(robin, profileRecord("Robin Oak"))
	got, body = call(robin, http.MethodGet, "/api/auth/users", nil)
	want("Robin, an admin, by proof: lists the accounts", got, http.StatusForbidden, body)

	// Two accounts enrolled with one sign-in key stay two accounts.
	twin := newProfileAccount(t, "Twin")
	twin.wallet = drew.wallet
	enroll(twin, "standard")
	admit(twin)
	saved(twin, profileRecord("Twin Moss"))
	for _, a := range []struct {
		who        *profileAccount
		its, other string
	}{{drew, "Drew Vale", "Twin Moss"}, {twin, "Twin Moss", "Drew Vale"}} {
		got, body = call(a.who, http.MethodGet, "/api/auth/epm", nil)
		if got != http.StatusOK || !bytes.Contains(body, []byte(a.its)) || bytes.Contains(body, []byte(a.other)) {
			t.Fatalf("%s's profile: HTTP %d %.300q", a.who.name, got, body)
		}
	}

	// Nine browsers of one account: the first is signed out, nobody else is.
	browsers := make([]*profileAccount, 9)
	for i := range browsers {
		browser := *lee
		browser.session = newProfileAccount(t, "").session
		browsers[i] = &browser
		admit(browsers[i])
	}
	for i, wanted := range map[int]int{0: http.StatusForbidden, 1: http.StatusNotFound, 8: http.StatusNotFound} {
		got, body = call(browsers[i], http.MethodGet, "/api/auth/epm", nil)
		want(fmt.Sprintf("Lee's browser %d", i+1), got, wanted, body)
	}
	got, body = call(drew, http.MethodGet, "/api/auth/epm", nil)
	want("Drew after that", got, http.StatusOK, body)

	// An admin's sealed commands work as before.
	admin := newProfileAccount(t, "Admin")
	enroll(admin, "admin")
	want("Admin signs in", signIn(admin), http.StatusOK, nil)
	got, body = call(admin, http.MethodGet, "/api/auth/users", nil)
	want("Admin lists the accounts", got, http.StatusOK, body)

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

	// One account cannot flood the node with commands.
	chatty := newProfileAccount(t, "Chatty")
	enroll(chatty, "standard")
	admit(chatty)
	began, answered := time.Now(), 0
	for got = http.StatusNotFound; got == http.StatusNotFound && answered < 60; answered++ {
		got, body = call(chatty, http.MethodGet, "/api/auth/epm", nil)
	}
	want(fmt.Sprintf("Chatty's command %d after %s", answered, time.Since(began).Round(time.Second)), got, http.StatusTooManyRequests, body)

	// An account below Standard, removed from the node, or signed out, saves
	// nothing more, whatever its session key could do before.
	d.request(t, http.MethodPut, "/api/auth/users/"+blake.xpub, "application/json", []byte(`{"trust_level":"limited"}`), http.StatusOK)
	got, body = call(blake, http.MethodPut, "/api/auth/epm", profileRecord("Blake"))
	want("Blake at Limited", got, http.StatusForbidden, body)
	d.request(t, http.MethodPut, "/api/auth/users/"+blake.xpub, "application/json", []byte(`{"trust_level":"standard"}`), http.StatusOK)
	got, body = call(blake, http.MethodGet, "/api/auth/epm", nil)
	want("Blake at Standard again", got, http.StatusOK, body)
	d.request(t, http.MethodDelete, "/api/auth/users/"+blake.xpub, "", nil, http.StatusOK)
	got, body = call(blake, http.MethodPut, "/api/auth/epm", profileRecord("Blake"))
	want("Blake after being removed", got, http.StatusForbidden, body)
	got, body = call(avery, http.MethodPost, sealed.RevokeRoute, nil)
	want("Avery signs out", got, http.StatusOK, body)
	got, body = call(avery, http.MethodGet, "/api/auth/epm", nil)
	want("Avery after signing out", got, http.StatusForbidden, body)
}
