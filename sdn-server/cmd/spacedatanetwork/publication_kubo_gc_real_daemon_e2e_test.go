package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Stack #1240 item 1: the node's in-process Kubo never collected garbage, so
// a follower's repository grew by every publication it imported (host-01,
// 2026-11-28: 157.52 GB against a StorageMax of 120 GB).

// kuboRepoSize is the follower's `ipfs repo stat --size-only` RepoSize.
func (d *publicationDaemon) kuboRepoSize(t *testing.T) uint64 {
	t.Helper()
	var reply struct{ RepoSize uint64 }
	if err := json.Unmarshal(d.kuboRPC(t, "repo/stat", url.Values{"size-only": {"true"}}), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.RepoSize
}

// kuboTry is kuboRPC that answers the error instead of failing the test.
func (d *publicationDaemon) kuboTry(op string, args url.Values) ([]byte, error) {
	client := http.Client{Timeout: 2 * time.Minute}
	response, err := client.Post(d.kubo+"/api/v0/"+op+"?"+args.Encode(), "application/octet-stream", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %.256q", response.StatusCode, raw)
	}
	return raw, nil
}

// kuboHolds reports whether the repository holds the block of cid, without
// asking the network.
func (d *publicationDaemon) kuboHolds(cid string) bool {
	_, err := d.kuboTry("block/stat", url.Values{"arg": {cid}, "offline": {"true"}})
	return err == nil
}

// kuboBlocks lists cid and every block under it, from the repository alone;
// it fails the test when one is missing.
func (d *publicationDaemon) kuboBlocks(t *testing.T, cid string) []string {
	t.Helper()
	raw, err := d.kuboTry("refs", url.Values{"arg": {cid}, "recursive": {"true"}, "unique": {"true"}, "offline": {"true"}})
	if err != nil {
		t.Fatalf("list the blocks of %s from the repository alone: %v", cid, err)
	}
	blocks := []string{cid}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ref struct{ Ref, Err string }
		if err := json.Unmarshal(line, &ref); err != nil {
			t.Fatalf("refs of %s: %v: %q", cid, err, line)
		}
		if ref.Err != "" {
			t.Fatalf("a block under %s is missing from the repository: %s", cid, ref.Err)
		}
		blocks = append(blocks, ref.Ref)
	}
	return blocks
}

// kuboAdd adds data as one UnixFS file through the Kubo RPC.
func (d *publicationDaemon) kuboAdd(t *testing.T, data []byte, pin bool) string {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "data")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(data)
	form.Close()
	query := url.Values{"pin": {strconv.FormatBool(pin)}, "cid-version": {"1"}, "raw-leaves": {"true"}, "chunker": {"size-65536"}}
	response, err := http.Post(d.kubo+"/api/v0/add?"+query.Encode(), form.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("Kubo add: HTTP %d: %.256q", response.StatusCode, raw)
	}
	var added struct{ Hash string }
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if err := json.Unmarshal(lines[len(lines)-1], &added); err != nil || added.Hash == "" {
		t.Fatalf("Kubo add answer: %v: %q", err, raw)
	}
	return added.Hash
}

// startWithKuboGC starts the daemon with a 3-second GCPeriod and a StorageMax
// its repository is always above, so a collection runs every three seconds.
// The first start creates the repository; its config then gets the two
// settings, as an operator sets them (`ipfs config Datastore.GCPeriod 3s`),
// and the node reads it at its next start.
func (d *publicationDaemon) startWithKuboGC(t *testing.T) {
	t.Helper()
	d.start(t)
	d.stop(t)
	kuboConfig := filepath.Join(d.store, "kubo", "config")
	raw, err := os.ReadFile(kuboConfig)
	if err != nil {
		t.Fatalf("the Kubo config: %v", err)
	}
	var kubo map[string]any
	if err := json.Unmarshal(raw, &kubo); err != nil {
		t.Fatal(err)
	}
	datastore, ok := kubo["Datastore"].(map[string]any)
	if !ok {
		t.Fatal("the Kubo config has no Datastore section")
	}
	datastore["GCPeriod"], datastore["StorageMax"], datastore["StorageGCWatermark"] = "3s", "64KB", 90
	if raw, err = json.MarshalIndent(kubo, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kuboConfig, raw, 0600); err != nil {
		t.Fatal(err)
	}
	d.start(t)
}

var kuboGCLine = regexp.MustCompile(`Kubo GC: freed (\d+) bytes \([^)]*\) in (\d+) blocks`)

// TestPublicationKuboGCRealDaemons proves the node's Kubo collects garbage,
// from the repository's own Datastore settings:
//
//   - A follower imports four publications of a replace-current lane it
//     keeps the publications of (host-01's subscription to a producer whose
//     readers fetch from it), with a 3-second GCPeriod and a StorageMax its
//     repository is always above, so a collection runs between and during
//     the imports.
//   - Once the lane's retention has dropped the three superseded
//     publications, their blocks leave the repository and its size falls.
//     On a node without the collection (1.1.21) they stay and it only grows.
//   - The current publication stays whole: every block of its manifest, shard
//     and index is read from the repository alone, and the shard's bytes are
//     the producer's.
//   - A pinned file keeps every block; an unpinned one is collected.
//   - Each collection writes one line naming the bytes it freed.
func TestPublicationKuboGCRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "kubogc-producer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "kubogc-follower", a.address, a.id, "replace-current")
	// The first start creates the repository; its config then gets the short
	// period and the small StorageMax, as an operator sets them
	// (`ipfs config Datastore.GCPeriod 3s`), and the node reads it at start.
	b.startWithKuboGC(t)
	time.Sleep(3 * time.Second)

	// Kubo's own rule, on content the node knows nothing of: a pinned file
	// stays, an unpinned one goes.
	pinnedBytes, loose := make([]byte, 300<<10), make([]byte, 300<<10)
	rand.Read(pinnedBytes)
	rand.Read(loose)
	pinnedCID := b.kuboAdd(t, pinnedBytes, true)
	pinnedBlocks := b.kuboBlocks(t, pinnedCID)
	looseCID := b.kuboAdd(t, loose, false)

	const source, records = "kubo-gc", 2000
	a.ingestOMM(t, source, "g1", 3_100_000, records)
	if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", "publication-e2e",
		"--source-name", source, "--from", a.id, "--start", "current", "--publications", "keep"); err != nil {
		t.Fatalf("subscribe: %v\n%s", err, out)
	}
	var pubs []publicationResult
	var sizes []uint64
	for i, batch := range []string{"g1", "g2", "g3", "g4"} {
		if i > 0 {
			a.ingestOMM(t, source, batch, 3_100_000+i*10_000, records)
		}
		pub := a.publish(t, "OMM.fbs", source, batch)
		awaitListedAvailable(t, a, b.id, "OMM.fbs", source, pub, 4*time.Minute)
		pubs = append(pubs, pub)
		sizes = append(sizes, b.kuboRepoSize(t))
		t.Logf("follower imported %s (shard %s, %d records): Kubo repository %d bytes", batch, pub.ShardCID, pub.RecordCount, sizes[i])
	}
	current, superseded := pubs[len(pubs)-1], pubs[:len(pubs)-1]
	// The follower holds the current batch's records. (What it holds of the
	// batches before it is the lane's record retention, not this test's.)
	wantCurrent := a.scanBatch(t, "OMM.fbs", source, "g4")
	for recordsBy := time.Now().Add(4 * time.Minute); !reflect.DeepEqual(b.scanBatch(t, "OMM.fbs", source, "g4"), wantCurrent); time.Sleep(2 * time.Second) {
		if time.Now().After(recordsBy) {
			t.Fatalf("the follower does not hold the %d records of the current batch g4", len(wantCurrent))
		}
	}
	peak := sizes[0]
	for _, size := range sizes {
		peak = max(peak, size)
	}

	// The superseded publications' blocks leave the repository.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		held := []string{}
		for i, pub := range superseded {
			if pub.ShardCID != current.ShardCID && b.kuboHolds(pub.ShardCID) {
				held = append(held, fmt.Sprintf("g%d shard %s", i+1, pub.ShardCID))
			}
		}
		if b.kuboHolds(looseCID) {
			held = append(held, "the unpinned file "+looseCID)
		}
		if len(held) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no garbage collection: after the lane moved on to g4 the follower's Kubo still holds %s; repository %d bytes after g1, %d now (it only grew)",
				strings.Join(held, ", "), sizes[0], b.kuboRepoSize(t))
		}
		time.Sleep(time.Second)
	}
	after := b.kuboRepoSize(t)
	t.Logf("follower Kubo repository: %d bytes after g1, peak %d over the four imports, %d after the collection", sizes[0], peak, after)
	if after >= peak {
		t.Fatalf("the follower's Kubo repository did not shrink: peak %d bytes, %d after the collection", peak, after)
	}

	// The current publication is whole in the repository, read without the
	// network, and the shard's bytes are the producer's.
	blocks := 0
	for role, cid := range map[string]string{"manifest": current.ManifestCID, "shard": current.ShardCID, "index": current.IndexCID} {
		for _, block := range b.kuboBlocks(t, cid) {
			if !b.kuboHolds(block) {
				t.Fatalf("the collection removed block %s of the current publication's %s %s", block, role, cid)
			}
			blocks++
		}
	}
	got, err := b.kuboTry("cat", url.Values{"arg": {current.ShardCID}, "offline": {"true"}})
	if err != nil {
		t.Fatalf("read the current shard from the follower's repository alone: %v", err)
	}
	if want := a.kuboRPC(t, "cat", url.Values{"arg": {current.ShardCID}}); !bytes.Equal(got, want) {
		t.Fatalf("the follower's current shard is %d bytes, the producer's %d, or they differ", len(got), len(want))
	}
	t.Logf("current publication g4 whole after the collection: %d blocks read from the repository alone, shard %d bytes", blocks, len(got))

	// The pinned file kept every block.
	for _, block := range pinnedBlocks {
		if !b.kuboHolds(block) {
			t.Fatalf("the collection removed block %s of the pinned file %s", block, pinnedCID)
		}
	}
	if got, err := b.kuboTry("cat", url.Values{"arg": {pinnedCID}, "offline": {"true"}}); err != nil || !bytes.Equal(got, pinnedBytes) {
		t.Fatalf("the pinned file no longer reads back from the repository: %v (%d bytes)", err, len(got))
	}

	// The follower still serves the current batch's records, and lists its
	// publication as available.
	if got := b.scanBatch(t, "OMM.fbs", source, "g4"); !reflect.DeepEqual(got, wantCurrent) {
		t.Fatalf("after the collection the follower serves %d records of the current batch g4, want %d", len(got), len(wantCurrent))
	}
	awaitListedAvailable(t, a, b.id, "OMM.fbs", source, current, time.Minute)
	if b.pins(t)[current.ShardCID] {
		t.Fatalf("the follower pins the current shard %s: this test is about content a follower does not pin", current.ShardCID)
	}

	// One line a collection, naming the bytes freed.
	var freed, removed uint64
	runs := 0
	for _, m := range kuboGCLine.FindAllStringSubmatch(readFileString(b.logPath), -1) {
		bytesFreed, _ := strconv.ParseUint(m[1], 10, 64)
		blocksRemoved, _ := strconv.ParseUint(m[2], 10, 64)
		freed, removed, runs = freed+bytesFreed, removed+blocksRemoved, runs+1
	}
	t.Logf("follower log: %d collections, %d bytes freed in %d blocks", runs, freed, removed)
	if runs == 0 || freed == 0 || removed == 0 {
		t.Fatalf("the follower's log names no collection that freed bytes: %d lines, %d bytes, %d blocks", runs, freed, removed)
	}
}
