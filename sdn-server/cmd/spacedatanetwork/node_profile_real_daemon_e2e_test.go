package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// A node's profile between two real nodes (owner 2026-12-25, stack #4030). A
// new node publishes its public keys and nothing else. What its owner fills in
// is encrypted for the people they choose, or sent in the clear by the same
// means. It is an ordinary record on both nodes, a restart does not sign it
// again, and nobody else sees what it says.
func TestNodeProfileRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for a node's profile between real daemons")
	}
	exe := publicationBinary(t)
	// The reader's node runs without sign-in.
	reader := newPublicationDaemon(t, exe, "reader", "", "", "keep-all")
	raw, err := os.ReadFile(reader.cfg)
	if err != nil || !strings.Contains(string(raw), "  require_auth: true\n  local_console: true\n") {
		t.Fatalf("the test config no longer asks for sign-in (%v)", err)
	}
	if err := os.WriteFile(reader.cfg, []byte(strings.Replace(string(raw), "  require_auth: true\n  local_console: true\n", "  require_auth: false\n  local_console: true\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	reader.start(t)
	owner := newPublicationDaemon(t, exe, "owner", reader.address, reader.id, "keep-all")
	owner.start(t)
	self, err := peer.Decode(owner.id)
	if err != nil {
		t.Fatal(err)
	}

	// public is the record as anyone gets it, checked, and its address.
	public := func() (record []byte, cid string, revision uint64) {
		t.Helper()
		record = owner.request(t, "GET", "/api/node/epm", "", nil, http.StatusOK)
		verified, err := epm.VerifyPeerEPM(record, self, time.Now())
		if err != nil {
			t.Fatalf("the node's EPM does not verify: %v", err)
		}
		return record, verified.CID, verified.RevisionSeq
	}
	// open is the record as its owner reads it, and who else can.
	open := func() (*epm.Profile, string) {
		t.Helper()
		response, err := http.Get(owner.base + "/api/node/epm?open=true")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("the owner's own view: HTTP %d %.300s", response.StatusCode, raw)
		}
		profile, err := epm.ProfileFromEPMBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		var sharing struct {
			Encrypted bool     `json:"encrypted"`
			Readers   []string `json:"readers"`
		}
		if err := json.Unmarshal(owner.request(t, "GET", "/api/node/epm/readers", "", nil, http.StatusOK), &sharing); err != nil {
			t.Fatal(err)
		}
		return profile, fmt.Sprint(sharing.Encrypted, " ", strings.Join(sharing.Readers, ","))
	}
	save := func(profile *epm.Profile, query url.Values, want int) []byte {
		t.Helper()
		record, err := epm.EncodeProfileEPM(profile)
		if err != nil {
			t.Fatal(err)
		}
		return owner.request(t, "PUT", "/api/node/epm?"+query.Encode(), epm.EPMContentType, record, want)
	}
	// heldBy waits until a node's own SQL gives name for the record at cid.
	heldBy := func(d *publicationDaemon, relation, cid, name string) {
		t.Helper()
		// A lane is a table once a record is in it.
		var got map[string]string
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			status, raw := d.query(t, `SELECT _cid, DN, EMAIL FROM "`+relation+`"`)
			if status == http.StatusBadRequest && bytes.Contains(raw, []byte("no such table: "+relation)) {
				continue
			}
			if status != http.StatusOK {
				t.Fatalf("%s: HTTP %d %.512q", relation, status, raw)
			}
			if got = namesIn(t, raw); got[cid] == name {
				return
			}
		}
		t.Fatalf("%s reads %v in %s, want %q at %s", d.id, got, relation, name, cid)
	}
	// saysNothing: no public address of the owner's node, and none of the
	// reader's, shows the details.
	saysNothing := func(secret string) {
		t.Helper()
		pages := map[*publicationDaemon][]string{
			owner:  {"/api/node/epm", "/api/node/epm/json", "/api/node/epm/vcard", "/identity/" + owner.id + ".qr.vcf", "/api/node/info", "/api/v1/nodes"},
			reader: {"/api/v1/nodes", "/api/peers", "/identity/" + owner.id + ".vcf", "/identity/" + owner.id + ".qr.vcf"},
		}
		for d, paths := range pages {
			for _, path := range paths {
				if status, raw := d.answer(t, "GET", path, "", nil); status >= http.StatusInternalServerError || bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("%s (HTTP %d) shows %q, or fails", path, status, secret)
				}
			}
		}
	}
	// Both nodes list the owner's node with the record as it was published.
	listed := func(record []byte) {
		t.Helper()
		for _, d := range []*publicationDaemon{owner, reader} {
			if raw := d.request(t, "GET", "/api/v1/nodes", "", nil, http.StatusOK); !bytes.Contains(raw, sds.SizePrefixed(sds.BareRecord(record))) {
				t.Fatalf("the nodes %s lists do not have the owner's record", d.id)
			}
		}
	}

	// A new node.
	record, first, revision := public()
	if epm.IsSealedEPM(record) || sds.ReadEPM(record).KEYSLength() == 0 {
		t.Fatal("a new node's EPM is not its public keys in the clear")
	}
	if profile, err := epm.ProfileFromEPMBytes(record); err != nil || !profile.IsEmpty() {
		t.Fatalf("a new node's EPM says %+v (%v), want only its keys", profile, err)
	}
	heldBy(owner, "EPM@root", first, "NULL NULL")
	heldBy(reader, "EPM@peers", first, "NULL NULL")
	revised := func(what string) string {
		t.Helper()
		_, cid, now := public()
		if now <= revision {
			t.Fatalf("%s is revision %d, not after %d", what, now, revision)
		}
		revision = now
		return cid
	}

	// Filled in, for one other node.
	const name, mail = "SYNTHETIC-HARBOR", "synthetic-harbor@example.org"
	save(&epm.Profile{DN: name, Email: mail}, url.Values{"readers": {"16Uiu2HAmV963F8WEK6V1jTMNWrjFBkrKodB53RqsDA3qTsFcz3y4"}}, http.StatusBadRequest)
	save(&epm.Profile{DN: name, Email: mail}, url.Values{"readers": {reader.id}}, http.StatusOK)
	record, encrypted, _ := public()
	if !epm.IsSealedEPM(record) {
		t.Fatal("the details were not encrypted")
	}
	revised("the filled-in record")
	if previous := string(sds.ReadEPM(record).PREVIOUS_EPM_CID()); previous != first {
		t.Fatalf("the record follows %q, not %s", previous, first)
	}
	heldBy(owner, "EPM_SEALED@root", encrypted, name+" "+mail)
	heldBy(reader, "EPM_SEALED@peers", encrypted, name+" "+mail)
	if profile, readers := open(); profile.DN != name || profile.Email != mail || readers != "true "+reader.id {
		t.Fatalf("the owner reads %+v for %q", profile, readers)
	}
	saysNothing(name)
	saysNothing(mail)
	listed(record)
	for _, d := range []*publicationDaemon{owner, reader} {
		for _, path := range []string{"/api/node/epm?open=true", "/api/node/epm/readers", "/api/v1/nodes?open=true", "/api/v1/nodes/" + owner.id + "/profile?open=true"} {
			if status, raw := awayRequest(t, &http.Client{Transport: fromAway{}, Timeout: time.Minute}, "GET", d.base+path, "", nil); status != http.StatusUnauthorized {
				t.Fatalf("a visitor asking for %s gets HTTP %d %.300q, want 401", path, status, raw)
			}
		}
		// The admin of either node sees who the owner's node is.
		if raw := d.request(t, "GET", "/api/v1/nodes?open=true", "", nil, http.StatusOK); !bytes.Contains(raw, []byte(name)) {
			t.Fatalf("the nodes the admin of %s lists do not have the name", d.id)
		}
	}
	reader.request(t, "GET", "/api/node/epm?open=true", "", nil, http.StatusOK)
	if served := reader.request(t, "GET", "/ipfs/"+encrypted, "", nil, http.StatusOK); !bytes.Equal(served, record) {
		t.Fatal("the record's address does not give the record")
	}
	// It does so too once Kubo has collected the block, which is not pinned.
	if _, err := reader.kuboTry("block/rm", url.Values{"arg": {encrypted}, "force": {"true"}}); err != nil || reader.kuboHolds(encrypted) {
		t.Fatalf("the block could not be removed: %v", err)
	}
	if served := reader.request(t, "GET", "/ipfs/"+encrypted, "", nil, http.StatusOK); !bytes.Equal(served, record) {
		t.Fatal("the record's address does not give the record without its block")
	}

	// A restart keeps the record; the next edit keeps its reader.
	owner.stop(t)
	owner.start(t)
	if _, cid, now := public(); cid != encrypted || now != revision {
		t.Fatalf("a restart signed the record again: %s revision %d, was %s revision %d", cid, now, encrypted, revision)
	}
	const edited = "SYNTHETIC-HARBOR-EAST"
	save(&epm.Profile{DN: edited, Email: mail}, nil, http.StatusOK)
	heldBy(reader, "EPM_SEALED@peers", revised("the edited record"), edited+" "+mail)
	if _, readers := open(); readers != "true "+reader.id {
		t.Fatalf("after a restart and an edit the details are for %q", readers)
	}

	// The same on the command line: what everyone gets says nothing, and what
	// --open prints goes back whole, for the same reader.
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(owner.exe, append(args, "--config", owner.cfg)...)
		cmd.Dir, cmd.Env = owner.root, appsCLIEnv(t, owner)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v %.2000s", args, err, out)
		}
		return out
	}
	if out := run("identity", "export", "--format", "json"); bytes.Contains(out, []byte(edited)) {
		t.Fatal("the plain export shows the encrypted name")
	}
	const typed = "SYNTHETIC-HARBOR-NORTH"
	printed := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(printed, bytes.ReplaceAll(run("identity", "export", "--open", "--format", "json"), []byte(edited), []byte(typed)), 0o600); err != nil {
		t.Fatal(err)
	}
	run("identity", "set", "--file", printed)
	heldBy(reader, "EPM_SEALED@peers", revised("the record from the command line"), typed+" "+mail)

	// For nobody else: the former reader holds the new record and cannot read it.
	const private = "SYNTHETIC-HARBOR-WEST"
	save(&epm.Profile{DN: private}, url.Values{"readers": {""}}, http.StatusOK)
	closed := revised("the closed record")
	heldBy(owner, "EPM_SEALED@root", closed, private+" NULL")
	heldBy(reader, "EPM_SEALED@peers", closed, "NULL NULL")
	saysNothing(private)

	// In the clear, by choice.
	const known = "SYNTHETIC-OPEN-HARBOR"
	save(&epm.Profile{DN: known, Email: mail}, url.Values{"unencrypted": {"true"}}, http.StatusOK)
	clear := revised("the open record")
	if record, _, _ := public(); epm.IsSealedEPM(record) {
		t.Fatal("the details were encrypted against their owner's choice")
	}
	heldBy(reader, "EPM@peers", clear, known+" "+mail)
	if card := string(owner.request(t, "GET", "/api/node/epm/vcard", "", nil, http.StatusOK)); !strings.Contains(card, "FN:"+known) {
		t.Fatalf("the node's card does not name it: %.300s", card)
	}

	// Emptied, it is the keys alone again.
	save(&epm.Profile{}, nil, http.StatusOK)
	heldBy(reader, "EPM@peers", revised("the emptied record"), "NULL NULL")
	saysNothing(known)

	// The same on the command line, while the node is stopped.
	owner.stop(t)
	const offline = "SYNTHETIC-OFFLINE-HARBOR"
	command := func(args ...string) []byte {
		t.Helper()
		path := filepath.Join(t.TempDir(), "record")
		cmd := exec.Command(owner.exe, append(args, "--format", "flatbuffer", "--output", path, "--config", owner.cfg)...)
		cmd.Dir, cmd.Env = owner.root, appsCLIEnv(t, owner)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %.2000s", args, err, out)
		}
		record, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	wizard := command("identity", "wizard", "--yes", "--set", "dn="+offline, "--readers", reader.id)
	if profile, err := epm.ProfileFromEPMBytes(wizard); err != nil || profile.DN != offline {
		t.Fatalf("the wizard answered %+v (%v)", profile, err)
	}
	exported := command("identity", "export")
	verified, err := epm.VerifyPeerEPM(exported, self, time.Now())
	if err != nil || !epm.IsSealedEPM(exported) || verified.RevisionSeq <= revision {
		t.Fatalf("the exported identity is %+v (%v), want one after revision %d, encrypted", verified, err, revision)
	}

	// No file holds what was encrypted.
	reader.stop(t)
	for _, d := range []*publicationDaemon{owner, reader} {
		for _, secret := range []string{name, edited, typed, private, offline} {
			if hits := publicationPlaintextFiles(t, d.root, []byte(secret)); len(hits) > 0 {
				t.Fatalf("%s is in the clear in %v", secret, hits)
			}
		}
	}

	// A profile an earlier version kept in a file stays there while it
	// cannot be read, and is taken over at the first start that can.
	const earlier = "SYNTHETIC-EARLIER-HARBOR"
	file := filepath.Join(reader.root, "keys", "epm-profile.json")
	for _, start := range []struct{ holds, name string }{{`{"dn": `, ""}, {`{"dn": "` + earlier + `"}`, earlier}, {"", earlier}} {
		if start.holds != "" {
			if err := os.WriteFile(file, []byte(start.holds), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		reader.start(t)
		profile, err := epm.ProfileFromEPMBytes(reader.request(t, "GET", "/api/node/epm", "", nil, http.StatusOK))
		if err != nil || profile.DN != start.name {
			t.Fatalf("with %q in the earlier version's file the node says %+v (%v)", start.holds, profile, err)
		}
		if _, err := os.Stat(file); os.IsNotExist(err) == (start.name == "") {
			t.Fatalf("with %q in it, the earlier version's file: %v", start.holds, err)
		}
		reader.stop(t)
	}
}
