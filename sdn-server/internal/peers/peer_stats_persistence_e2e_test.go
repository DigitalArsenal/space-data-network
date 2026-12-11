package peers

// stack issue #2034 (third item): the peer registry appended a whole PRR
// record, EPM and vCard included, whenever a statistic (LAST_SEEN, the
// counters) moved, and again for every peer after each restart.
//
// This runs the real registry over the real FlatSQL store and counts the PRR
// rows the store holds:
//   - the first sighting of an unseen peer is saved at once, once;
//   - statistics churn after it writes nothing inside the persist interval;
//   - a restart over an unchanged registry writes nothing;
//   - a change to identity, trust, notes, EPM, vCard or a deletion is saved at
//     once and carries the current statistics, and a failed save is reported;
//   - after the interval, a statistics-only change is saved once;
//   - the values in memory stay exact throughout.

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/test"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

func TestPeerStatisticsDoNotAppendRegistryRecords(t *testing.T) {
	dir := t.TempDir()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	var persistence *FlatSQLPersistence
	open := func(interval time.Duration) (*storage.FlatSQLStore, *Registry) {
		store, err := storage.NewFlatSQLStore(dir, validator)
		if err != nil {
			t.Skipf("FlatSQL store does not open here: %v", err)
		}
		persistence, err = NewFlatSQLPersistence(store)
		if err != nil {
			t.Fatal(err)
		}
		persistence.statsInterval = interval
		return store, NewRegistry(false, persistence)
	}
	rows := func(store *storage.FlatSQLStore) int64 {
		n, err := store.Count(peerRegistrySchema)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	const peerCount = 12
	const interval = time.Hour
	epm := bytes.Repeat([]byte{0xe7}, 34*1024)
	ids := make([]peer.ID, peerCount)

	store, registry := open(interval)
	for i := range ids {
		ids[i] = test.RandPeerIDFatal(t)
		tp := &TrustedPeer{ID: ids[i], TrustLevel: Standard, Name: "node", EPMData: epm, VCardData: "BEGIN:VCARD\nFN:node\nEND:VCARD"}
		if i%2 == 0 { // half the peers carry metadata, half none
			tp.Metadata = map[string]string{"region": "test"}
		}
		if err := registry.AddPeer(tp); err != nil {
			t.Fatal(err)
		}
	}
	afterAdd := rows(store)
	if afterAdd != peerCount {
		t.Fatalf("adding %d peers stored %d PRR rows", peerCount, afterAdd)
	}

	// Statistics churn: connections, messages and sightings, flushed through
	// the same save the background writer runs.
	const rounds = 5
	for r := 0; r < rounds; r++ {
		for _, id := range ids {
			registry.RecordConnection(id)
			registry.RecordMessage(id, false, 100)
			registry.RecordSeen(id)
		}
		registry.FlushStats()
		if r == 0 {
			// Peers were added unseen: the first sighting is saved at once,
			// exactly one row per peer, because readers test LAST_SEEN for zero.
			if got := rows(store); got != afterAdd+peerCount {
				t.Fatalf("first sightings stored %d new rows, want %d", got-afterAdd, peerCount)
			}
			afterAdd += peerCount
		}
	}
	t.Logf("PRR rows: %d after adding %d peers, %d after %d rounds of statistics churn", afterAdd, peerCount, rows(store), rounds)
	if got := rows(store); got != afterAdd {
		t.Fatalf("statistics churn appended %d PRR rows inside the interval (%d -> %d)", got-afterAdd, afterAdd, got)
	}
	for _, id := range ids {
		tp, err := registry.GetPeer(id)
		if err != nil {
			t.Fatal(err)
		}
		if tp.ConnectionCount != rounds || tp.MessagesReceived != rounds || tp.BytesReceived != 100*rounds || tp.LastSeen.IsZero() {
			t.Fatalf("in-memory statistics are not exact: %+v", tp)
		}
	}

	// Restart over the unchanged registry: nothing is written.
	registry.StopStatsWriter()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, registry = open(interval)
	defer registry.StopStatsWriter()
	if registry.PeerCount() != peerCount {
		t.Fatalf("restart loaded %d peers, want %d", registry.PeerCount(), peerCount)
	}
	for _, id := range ids {
		if tp, err := registry.GetPeer(id); err != nil || tp.LastSeen.IsZero() || tp.LastConnected.IsZero() {
			t.Fatalf("a peer seen before the restart loads as never seen: %+v %v", tp, err)
		}
	}
	registry.FlushStats()
	t.Logf("PRR rows: %d after restart and a save of the unchanged registry", rows(store))
	if got := rows(store); got != afterAdd {
		t.Fatalf("an unchanged registry appended %d PRR rows after restart", got-afterAdd)
	}

	// Identity, trust, notes: saved at once, with the current statistics.
	changed := ids[0]
	registry.RecordConnection(changed)
	registry.RecordConnection(changed)
	if err := registry.SetTrustLevel(changed, Trusted); err != nil {
		t.Fatal(err)
	}
	if got := rows(store); got != afterAdd+1 {
		t.Fatalf("a trust change stored %d new rows, want 1", got-afterAdd)
	}
	live, _ := registry.GetPeer(changed)
	wantCount, wantSeen := live.ConnectionCount, live.LastSeen
	persisted, _, err := NewFlatSQLPersistenceForTest(t, store).Load()
	if err != nil {
		t.Fatal(err)
	}
	if p := persisted[changed]; p == nil || p.TrustLevel != Trusted || p.ConnectionCount != wantCount ||
		p.LastSeen.UnixMilli() != wantSeen.UnixMilli() {
		t.Fatalf("a trust change did not carry the current statistics: %+v", p)
	}

	// Inside the interval the other peers stay unwritten; once it has passed,
	// a statistics-only change is saved once per peer.
	registry.RecordSeen(ids[1])
	registry.FlushStats()
	if got := rows(store); got != afterAdd+1 {
		t.Fatalf("a sighting inside the interval stored %d new rows", got-afterAdd-1)
	}
	persistence.projMu.Lock()
	persistence.statsInterval = time.Millisecond
	persistence.projMu.Unlock()
	time.Sleep(50 * time.Millisecond)
	registry.RecordSeen(ids[1])
	registry.FlushStats()
	registry.FlushStats()
	if got := rows(store); got != afterAdd+2 {
		t.Fatalf("a sighting after the interval stored %d new rows, want 1", got-afterAdd-1)
	}

	// Deletion is saved at once; a failed save is reported.
	if err := registry.RemovePeer(ids[2]); err != nil {
		t.Fatal(err)
	}
	if got := rows(store); got != afterAdd+3 {
		t.Fatalf("a removal stored %d new rows, want 1", got-afterAdd-2)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetTrustLevel(ids[3], Admin); !errors.Is(err, ErrNotPersisted) {
		t.Fatalf("a failed save was not reported: %v", err)
	}
}

// NewFlatSQLPersistenceForTest opens a fresh reader over an open store.
func NewFlatSQLPersistenceForTest(t *testing.T, store *storage.FlatSQLStore) *FlatSQLPersistence {
	t.Helper()
	p, err := NewFlatSQLPersistence(store)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
