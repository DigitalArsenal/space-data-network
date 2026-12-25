package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
)

// TestNodeQRCodeLinksItsRecord: a node's QR code links the node's signed record
// instead of holding its keys, which no longer fit (owner 2026-12-24, stack
// #4021), and a node that reads such a code gets the record from the network.
// A restart keeps the signed record, and so the code (owner 2026-12-25: "restarting
// shouldn't resign EPM", stack #4029).
func TestNodeQRCodeLinksItsRecord(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for a node's QR code on a real daemon")
	}
	d := newPublicationDaemon(t, publicationBinary(t), "node-qr", "", "", "keep-all")
	d.start(t)
	self, err := peer.Decode(d.id)
	if err != nil {
		t.Fatal(err)
	}
	// ownCode reads the node's code and checks that it leads to the node's record.
	var revision uint64
	ownCode := func() (card, address string) {
		t.Helper()
		record := d.request(t, http.MethodGet, "/api/node/epm", "", nil, http.StatusOK)
		address, err := epm.ComputeEPMCID(record)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/node/epm/qr", "/identity/" + d.id + ".qr.png"} {
			card, err = vcard.QRToVCard(d.request(t, http.MethodGet, path, "", nil, http.StatusOK))
			if err != nil {
				t.Fatalf("%s does not read back: %v", path, err)
			}
			if link := vcard.RecordCIDFromVCard(card); link != address {
				t.Fatalf("%s links %q, want the record at %s", path, link, address)
			}
			if len(vcard.SignKeyFromVCard(card)) != 0 || len(card) > vcard.QRPhotoBudgetBytes {
				t.Fatalf("%s still holds a key, or is too dense: %d bytes", path, len(card))
			}
		}
		served := d.request(t, http.MethodGet, "/ipfs/"+address, "", nil, http.StatusOK)
		if verified, err := epm.VerifyPeerEPM(served, self, time.Now()); err != nil || verified.SigningAlgorithm != epm.PQSigningAlgorithm {
			t.Fatalf("the record the code links does not prove this node: %+v, %v", verified, err)
		} else {
			revision = verified.RevisionSeq
		}
		return card, address
	}
	restartKeeps := func(address string) {
		t.Helper()
		before := revision
		d.stop(t)
		d.start(t)
		if _, after := ownCode(); after != address || revision != before {
			t.Fatalf("a restart signed the record again: %s revision %d, was %s revision %d", after, revision, address, before)
		}
	}
	_, printed := ownCode()
	restartKeeps(printed)
	first := revision

	// An edit moves the code to the new record; the printed one still leads
	// to the record it was made for.
	_, editor, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	draft := epm.NewService(nil, nil, self, "", t.TempDir())
	if err := draft.SetRuntimeSigningKey(editor, "test"); err != nil {
		t.Fatal(err)
	}
	if err := draft.UpdateProfile(&epm.Profile{DN: "Harbor Station", LegalName: "Example Space", Email: "ops@example.org", Telephone: "+1 555 0100"}); err != nil {
		t.Fatal(err)
	}
	d.request(t, http.MethodPut, "/api/node/epm", epm.EPMContentType, draft.GetNodeEPM(), http.StatusOK)
	card, current := ownCode()
	if current == printed {
		t.Fatal("the code did not follow the edit")
	}
	if revision <= first {
		t.Fatalf("the edited record is revision %d, not after %d", revision, first)
	}
	restartKeeps(current)
	for _, want := range []string{"FN:Harbor Station", "ORG:Example Space", "ops@example.org", "TEL:+1 555 0100"} {
		if !strings.Contains(card, want) {
			t.Fatalf("the code lacks %q: %s", want, card)
		}
	}
	if !d.pins(t)[printed] {
		t.Fatal("the node no longer keeps the record a printed code links")
	}
	d.request(t, http.MethodGet, "/ipfs/"+printed, "", nil, http.StatusOK)

	// Another node, which this one has never met.
	transport, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := peer.IDFromPrivateKey(transport)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, 64)
	_, _ = rand.Read(seed)
	keys, err := pqcrypto.DeriveIdentity(seed, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	service := epm.NewService(nil, peers.NewRegistry(false, nil), other, "", t.TempDir())
	service.SetTransportKey(transport)
	if err := service.SetPQIdentity(keys); err != nil {
		t.Fatal(err)
	}
	if err := service.Init(); err != nil {
		t.Fatal(err)
	}
	version := func(name string) (record []byte, code string) {
		t.Helper()
		if err := service.UpdateProfile(&epm.Profile{DN: name}); err != nil {
			t.Fatal(err)
		}
		record = service.GetNodeEPM()
		png, err := vcard.EPMToQR(record, 0)
		if err != nil {
			t.Fatal(err)
		}
		return record, base64.StdEncoding.EncodeToString(png)
	}
	send := func(path, field, value string, want int) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]string{field: value})
		reply := map[string]any{}
		if err := json.Unmarshal(d.request(t, http.MethodPost, path, "application/json", body, want), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	onNetwork := func(record []byte) string {
		t.Helper()
		address, err := epm.ComputeEPMCID(record)
		if err != nil {
			t.Fatal(err)
		}
		if added := d.kuboAdd(t, record, false); added != address {
			t.Fatalf("the record was stored at %s, want %s", added, address)
		}
		return address
	}
	const contacts, book = "/api/peers/import/vcard", "/api/v1/address-book/entries"
	older, olderCode := version("Relay One")
	second, secondCode := version("Relay Two")

	// Nobody has the record: the code is refused, not guessed at.
	if reply := send(contacts, "qr", secondCode, http.StatusUnprocessableEntity); !strings.Contains(reply["message"].(string), "not found on the network") {
		t.Fatalf("a code whose record is nowhere: %v", reply)
	}
	onNetwork(older)
	onNetwork(second)
	if reply := send(contacts, "qr", secondCode, http.StatusCreated); reply["peer_id"] != other.String() {
		t.Fatalf("the contact is %v, want %s", reply["peer_id"], other)
	}
	// The contact has the full card, not the code's short one.
	full := string(d.request(t, http.MethodGet, "/identity/"+other.String()+".vcf", "", nil, http.StatusOK))
	if err := epm.VerifyEPMSignatureBindingKey(second, vcard.SignKeyFromVCard(full)); err != nil {
		t.Fatalf("the contact's card does not carry its signing key: %v", err)
	}
	// An older printed code enters as the newer record this node holds.
	entry := send(book, "qr", olderCode, http.StatusCreated)["entry"].(map[string]any)
	if entry["peer_id"] != other.String() || !strings.Contains(entry["vcard"].(string), "Relay Two") {
		t.Fatalf("an older code of a known node: %v", entry)
	}

	// A record that names another node without that node's key is nobody's.
	stranger, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	victim, err := peer.IDFromPrivateKey(stranger)
	if err != nil {
		t.Fatal(err)
	}
	forged := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:;Imposter;;;\r\nFN:Imposter\r\nEMAIL;type=INTERNET;type=epmcid:" +
		onNetwork(buildSignedTestEPM(t, "Imposter", victim, nil, editor, nil, 1, false, 0, false, true)) +
		"@epmcid.spacedatanetwork.org\r\nEND:VCARD\r\n"
	send(contacts, "vcard", forged, http.StatusUnprocessableEntity)
	if entry := send(book, "vcard", forged, http.StatusCreated)["entry"].(map[string]any); entry["peer_id"] != nil {
		t.Fatalf("a forged record entered the address book as node %v", entry["peer_id"])
	}
}
