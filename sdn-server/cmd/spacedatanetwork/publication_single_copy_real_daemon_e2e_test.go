package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// listPublicationArtifacts walks <root>/dataset-publications and returns any
// .fbshard, .index.fb, .index.json, or .dpm files left on disk.
func listPublicationArtifacts(t *testing.T, pubRoot string) []string {
	t.Helper()
	var found []string
	if _, err := os.Stat(pubRoot); os.IsNotExist(err) {
		return nil
	}
	err := filepath.WalkDir(pubRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".fbshard") ||
			strings.HasSuffix(name, ".index.fb") ||
			strings.HasSuffix(name, ".index.json") ||
			strings.HasSuffix(name, ".dpm") {
			rel, _ := filepath.Rel(pubRoot, path)
			found = append(found, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", pubRoot, err)
	}
	return found
}

// readPublishedAssetFrom asks targetPeerID for shard or index bytes over
// flatsql-sync 2.0.0 via caller's /api/v1/data/remote/{peerID}/{op} relay.
func (d *publicationDaemon) readPublishedAssetFrom(t *testing.T, targetPeerID, op, schema, source, cid string, exactBytes uint64) []byte {
	t.Helper()
	var req bytes.Buffer
	if err := syncwire.Request(&req, syncwire.QRPFields{
		SchemaName: schema,
		ProviderID: "publication-e2e",
		SourceName: source,
		CID:        cid,
		MaxBytes:   exactBytes,
	}); err != nil {
		t.Fatalf("encode %s request: %v", op, err)
	}
	raw := d.request(t, "POST", "/api/v1/data/remote/"+targetPeerID+"/"+op, publicationStreamType, req.Bytes(), http.StatusOK)
	r := bytes.NewReader(raw)
	if _, _, err := syncwire.ReadPage(r); err != nil {
		t.Fatalf("read %s page: %v", op, err)
	}
	payload, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s payload: %v", op, err)
	}
	return payload
}

// TestPublicationSingleCopyKuboRealDaemon verifies stack #3251 end-to-end on
// isolated real daemons:
//  1. Publishing drops staged .fbshard/.index.*/.dpm files once Kubo holds
//     their blocks (one copy on disk, in Kubo's blockstore).
//  2. list-published, read-shard, and read-index serve byte-identically from
//     Kubo with zero files under dataset-publications/.
//  3. Pre-existing duplicate files (simulating an upgrade of host-02) are
//     reclaimed automatically on restart by SweepPublicationFiles while Kubo's
//     copy stays whole and survives restart + Kubo GC.
//  4. Superseding a batch (keep_series: 1) unpins the older batch so Kubo GC
//     collects it while the newer batch stays servable.
//  5. Retracting the lane unpins the remaining batch so Kubo GC collects it.
func TestPublicationSingleCopyKuboRealDaemon(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "singlecopy-producer", "", "", "keep-all")
	localPublishPort := freeLoopbackPort(t)
	localPublishAddr := fmt.Sprintf("127.0.0.1:%d", localPublishPort)
	rawCfg, err := os.ReadFile(a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	updatedCfg := strings.Replace(string(rawCfg),
		"publishing:\n  enabled: true\n",
		fmt.Sprintf("publishing:\n  enabled: true\n  local_publish_addr: %q\n  retention:\n    keep_series: 1\n    lanes:\n      - schema: OMM.fbs\n        source_name: single-copy\n        keep_series: 1\n        snapshot_batches: true\n", localPublishAddr), 1)
	if err := os.WriteFile(a.cfg, []byte(updatedCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	a.startWithKuboGC(t)

	// Pinned ballast keeps Kubo above its 64KB StorageMax so GC runs every 3s.
	ballast := make([]byte, 256<<10)
	rand.Read(ballast)
	a.kuboAdd(t, ballast, true)

	b := newPublicationDaemon(t, exe, "singlecopy-reader", a.address, a.id, "keep-all")
	b.start(t)
	time.Sleep(3 * time.Second)

	const source = "single-copy"
	pubRoot := filepath.Join(a.root, "dataset-publications")

	ingestLocal := func(batch string, baseNORAD, count int) {
		origBase := a.base
		a.base = "http://" + localPublishAddr
		a.ingestOMM(t, source, batch, baseNORAD, count)
		a.base = origBase
	}

	// 1. Publish batch b1 spanning multiple Kubo blocks (>256 KiB chunk boundary,
	// so it exercises multi-block UnixFS DAG Held() checks, stack #3444):
	// zero duplicate files on disk, held and served from Kubo.
	ingestLocal("b1", 950_000, 1200)
	pub1 := a.publish(t, "OMM.fbs", source, "b1")
	if left := listPublicationArtifacts(t, pubRoot); len(left) != 0 {
		t.Fatalf("duplicate publication files left on disk after b1 publish: %v", left)
	}
	for role, cid := range map[string]string{"shard": pub1.ShardCID, "index": pub1.IndexCID, "manifest": pub1.ManifestCID} {
		if !a.kuboHolds(cid) {
			t.Fatalf("Kubo does not hold b1 %s %s", role, cid)
		}
	}
	b1ShardKubo, err := a.kuboTry("cat", url.Values{"arg": {pub1.ShardCID}, "offline": {"true"}})
	if err != nil || len(b1ShardKubo) <= 256<<10 {
		t.Fatalf("Kubo offline cat b1 shard: len=%d (want >256 KiB multi-block DAG) err=%v", len(b1ShardKubo), err)
	}
	b1IndexKubo, err := a.kuboTry("cat", url.Values{"arg": {pub1.IndexCID}, "offline": {"true"}})
	if err != nil || len(b1IndexKubo) == 0 {
		t.Fatalf("Kubo offline cat b1 index: len=%d err=%v", len(b1IndexKubo), err)
	}
	b1ManifestKubo, err := a.kuboTry("cat", url.Values{"arg": {pub1.ManifestCID}, "offline": {"true"}})
	if err != nil || len(b1ManifestKubo) == 0 {
		t.Fatalf("Kubo offline cat b1 manifest: len=%d err=%v", len(b1ManifestKubo), err)
	}

	seg1 := awaitListedAvailable(t, b, a.id, "OMM.fbs", source, pub1, time.Minute)
	if seg1.ByteCount != int64(len(b1ShardKubo)) {
		t.Fatalf("listed b1 ByteCount=%d, want %d", seg1.ByteCount, len(b1ShardKubo))
	}
	// Repeated list-published calls on a multi-block Kubo-only shard must stay
	// fast (cached + metadata-only leaf checks, never re-reading shard payloads).
	listStart := time.Now()
	for i := 0; i < 20; i++ {
		seg := awaitListedAvailable(t, b, a.id, "OMM.fbs", source, pub1, 5*time.Second)
		if seg.ByteCount != int64(len(b1ShardKubo)) {
			t.Fatalf("repeat list %d ByteCount=%d, want %d", i, seg.ByteCount, len(b1ShardKubo))
		}
	}
	if listElapsed := time.Since(listStart); listElapsed > 5*time.Second {
		t.Fatalf("20 repeated multi-block list-published calls took %s (want <= 5s)", listElapsed)
	}
	gotShard1 := b.readPublishedAssetFrom(t, a.id, syncwire.OpReadShard, "OMM.fbs", source, pub1.ShardCID, uint64(len(b1ShardKubo)))
	if !bytes.Equal(gotShard1, b1ShardKubo) {
		t.Fatalf("read-shard b1 mismatch: got %d bytes, want %d", len(gotShard1), len(b1ShardKubo))
	}
	t.Logf("b1 published with 0 files on disk; shard=%d bytes served byte-identically over read-shard from Kubo (index=%d bytes held in Kubo)", len(gotShard1), len(b1IndexKubo))

	// 2. Simulate pre-upgrade duplicate files on disk (as on host-02 before #3251),
	// restart daemon, and verify startup SweepPublicationFiles reclaims them while
	// b1 stays intact across restart and Kubo GC.
	a.stop(t)
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	st, err := storage.NewFlatSQLStore(a.store, validator)
	if err != nil {
		t.Fatalf("open producer store offline: %v", err)
	}
	rows, err := st.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   "OMM.fbs",
		ProviderID:   "publication-e2e",
		SourceName:   source,
		BatchID:      "b1",
		QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil || len(rows) != 1 {
		_ = st.Close()
		t.Fatalf("expected 1 b1 publication row offline: len=%d err=%v", len(rows), err)
	}
	shardDupPath, err := st.DatasetPublicationShardPath(rows[0])
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	indexDupPath, err := st.DatasetPublicationIndexPath(rows[0])
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	// Ordinary publications write .index.fb.
	if strings.HasSuffix(indexDupPath, ".index.json") {
		indexDupPath = strings.TrimSuffix(indexDupPath, ".json") + ".fb"
	}
	manifestSum := sha256.Sum256(b1ManifestKubo)
	manifestDupPath := filepath.Join(pubRoot, "manifests", "sdn-OMM-"+hex.EncodeToString(manifestSum[:])[:16]+".dpm")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-2 * time.Minute)
	for path, content := range map[string][]byte{
		shardDupPath:    b1ShardKubo,
		indexDupPath:    b1IndexKubo,
		manifestDupPath: b1ManifestKubo,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	if planted := listPublicationArtifacts(t, pubRoot); len(planted) != 3 {
		t.Fatalf("expected 3 planted duplicate files before restart, got %v", planted)
	}

	a.start(t)
	reclaimDeadline := time.Now().Add(30 * time.Second)
	for {
		left := listPublicationArtifacts(t, pubRoot)
		if len(left) == 0 {
			break
		}
		if time.Now().After(reclaimDeadline) {
			t.Fatalf("startup sweep did not reclaim pre-existing duplicate files: %v", left)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Log("restart reclaimed all 3 pre-existing duplicate shard/index/manifest files")

	// Prove Kubo GC runs after restart and keeps live b1 intact.
	canary := make([]byte, 128<<10)
	rand.Read(canary)
	canaryCID := a.kuboAdd(t, canary, false)
	gcDeadline := time.Now().Add(60 * time.Second)
	for a.kuboHolds(canaryCID) {
		if time.Now().After(gcDeadline) {
			t.Fatalf("Kubo GC did not collect unpinned canary %s within 60s", canaryCID)
		}
		time.Sleep(time.Second)
	}
	for role, cid := range map[string]string{"shard": pub1.ShardCID, "index": pub1.IndexCID, "manifest": pub1.ManifestCID} {
		if !a.kuboHolds(cid) {
			t.Fatalf("restart + Kubo GC dropped live b1 %s %s", role, cid)
		}
	}
	// Re-verify reader -> producer after producer restart: list-published,
	// read-shard, and offline Kubo cat of index & manifest match pre-restart bytes.
	awaitListedAvailable(t, b, a.id, "OMM.fbs", source, pub1, time.Minute)
	if got := b.readPublishedAssetFrom(t, a.id, syncwire.OpReadShard, "OMM.fbs", source, pub1.ShardCID, uint64(len(b1ShardKubo))); !bytes.Equal(got, b1ShardKubo) {
		t.Fatalf("post-restart read-shard b1 mismatch")
	}
	if gotIdx, err := a.kuboTry("cat", url.Values{"arg": {pub1.IndexCID}, "offline": {"true"}}); err != nil || !bytes.Equal(gotIdx, b1IndexKubo) {
		t.Fatalf("post-restart Kubo cat b1 index mismatch: err=%v len=%d want=%d", err, len(gotIdx), len(b1IndexKubo))
	}
	if gotMan, err := a.kuboTry("cat", url.Values{"arg": {pub1.ManifestCID}, "offline": {"true"}}); err != nil || !bytes.Equal(gotMan, b1ManifestKubo) {
		t.Fatalf("post-restart Kubo cat b1 manifest mismatch: err=%v len=%d want=%d", err, len(gotMan), len(b1ManifestKubo))
	}
	t.Log("b1 survived restart and Kubo GC and serves byte-identically from Kubo")

	// 3. Supersede with batch b2 (keep_series: 1): b1 is retired, unpinned,
	// and collected by Kubo GC while b2 stays intact with 0 files on disk.
	ingestLocal("b2", 960_000, 64)
	pub2 := a.publish(t, "OMM.fbs", source, "b2")
	if left := listPublicationArtifacts(t, pubRoot); len(left) != 0 {
		t.Fatalf("duplicate publication files left on disk after b2 publish: %v", left)
	}
	b2ShardKubo, err := a.kuboTry("cat", url.Values{"arg": {pub2.ShardCID}, "offline": {"true"}})
	if err != nil || len(b2ShardKubo) == 0 {
		t.Fatalf("Kubo offline cat b2 shard: len=%d err=%v", len(b2ShardKubo), err)
	}
	nudge := make([]byte, 64<<10)
	rand.Read(nudge)
	a.kuboAdd(t, nudge, false)

	supersedeDeadline := time.Now().Add(60 * time.Second)
	for {
		stillHeld := []string{}
		for role, cid := range map[string]string{"shard": pub1.ShardCID, "index": pub1.IndexCID, "manifest": pub1.ManifestCID} {
			if a.kuboHolds(cid) {
				stillHeld = append(stillHeld, role+":"+cid)
			}
		}
		if len(stillHeld) == 0 {
			break
		}
		if time.Now().After(supersedeDeadline) {
			t.Fatalf("Kubo GC did not collect superseded b1 blocks: %v", stillHeld)
		}
		time.Sleep(time.Second)
	}
	for role, cid := range map[string]string{"shard": pub2.ShardCID, "index": pub2.IndexCID, "manifest": pub2.ManifestCID} {
		if !a.kuboHolds(cid) {
			t.Fatalf("Kubo GC dropped current b2 %s %s", role, cid)
		}
	}
	if got := b.readPublishedAssetFrom(t, a.id, syncwire.OpReadShard, "OMM.fbs", source, pub2.ShardCID, uint64(len(b2ShardKubo))); !bytes.Equal(got, b2ShardKubo) {
		t.Fatalf("read-shard b2 mismatch after b1 GC")
	}
	t.Log("superseded b1 collected by Kubo GC; b2 intact and servable")

	// 4. Retract lane: b2 is unpinned and collected by Kubo GC, 0 records & 0 files left.
	a.request(t, "POST", "/api/v1/admin/dataset-updates/retract?schema=OMM.fbs&providerId=publication-e2e&sourceName="+source+"&apply=true", "", nil, http.StatusOK)
	nudge2 := make([]byte, 64<<10)
	rand.Read(nudge2)
	a.kuboAdd(t, nudge2, false)

	retractDeadline := time.Now().Add(60 * time.Second)
	for {
		stillHeld := []string{}
		for role, cid := range map[string]string{"shard": pub2.ShardCID, "index": pub2.IndexCID, "manifest": pub2.ManifestCID} {
			if a.kuboHolds(cid) {
				stillHeld = append(stillHeld, role+":"+cid)
			}
		}
		if len(stillHeld) == 0 {
			break
		}
		if time.Now().After(retractDeadline) {
			t.Fatalf("Kubo GC did not collect retracted b2 blocks: %v", stillHeld)
		}
		time.Sleep(time.Second)
	}
	if left := listPublicationArtifacts(t, pubRoot); len(left) != 0 {
		t.Fatalf("publication files left after retraction: %v", left)
	}
	if got := a.scan(t, "OMM.fbs", source); len(got) != 0 {
		t.Fatalf("retracted lane still serves %d records, want 0", len(got))
	}
	t.Log("retracted lane blocks collected by Kubo GC; 0 files and 0 records remain")
}
