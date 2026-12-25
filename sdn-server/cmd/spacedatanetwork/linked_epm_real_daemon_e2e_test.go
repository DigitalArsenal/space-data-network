package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

// TestLinkedEPMIsFetchedFromAConnectedNode: a card links a signed $EPM by its
// address, and a node that is only connected to the one holding it gets it from
// there (stack #4030). The nodes know each other by public addresses, as two
// hosts do: on one LAN Bitswap would ask the other node anyway.
func TestLinkedEPMIsFetchedFromAConnectedNode(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for a linked $EPM on two real daemons")
	}
	t.Setenv("SDN_E2E_PUBLICATION_BINARY", publicationPublicPeersBinary(t))
	exe := publicationBinary(t)
	home := newPublicationDaemon(t, exe, "linked-home", "", "", "keep-all")
	home.start(t)
	other := newPublicationDaemon(t, exe, "linked-other", home.address, "", "keep-all")
	other.start(t)

	record := home.request(t, http.MethodGet, "/api/node/epm", "", nil, http.StatusOK)
	address, err := epm.ComputeEPMCID(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.kuboTry("block/get", url.Values{"arg": {address}, "timeout": {"5s"}}); err == nil {
		t.Fatal("a plain fetch found the record: this test no longer stands for two hosts")
	}
	card := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:;Card;;;\r\nFN:Card\r\nEMAIL;type=INTERNET;type=epmcid:" + address + "@epmcid.spacedatanetwork.org\r\nEND:VCARD\r\n"
	body, _ := json.Marshal(map[string]string{"vcard": card})
	other.request(t, http.MethodPost, "/api/peers/import/vcard", "application/json", body, http.StatusCreated)
}
