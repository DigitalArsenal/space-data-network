// pin-ledger-lane-e2e measures how long the retention pass of one small lane
// holds the storage engine after the lane has published every minute for a month
// (stack #3769).
// The store is a real one on disk, closed and opened again as a node is on a
// release. Before the fix the statement held the engine 3.3 s here.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

const node = "pin-ledger-lane-e2e"

var lane = storage.DatasetPublicationLane{SchemaName: "DSR.fbs", ProviderID: node, SourceName: "every-minute"}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func require(ok bool, format string, args ...any) {
	if !ok {
		panic(fmt.Sprintf(format, args...))
	}
}

func open(root string) *storage.FlatSQLStore {
	v, err := sds.NewValidator(nil)
	check(err)
	s, err := storage.NewFlatSQLStore(root, v)
	check(err)
	return s
}

// seed writes the lane's three publications through the store, then the pins
// of the node's other lanes and the lane's own retired pins.
func seed(s *storage.FlatSQLStore, others, announced, retired int) (oldest []string) {
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 3; i++ {
		at := now.Add(time.Duration(i-3) * time.Minute)
		series := storage.DatasetPublicationSeries{
			SchemaName: lane.SchemaName, ProviderID: lane.ProviderID, SourceName: lane.SourceName,
			SeriesID: fmt.Sprintf("series-%d", i), BatchID: fmt.Sprintf("batch-%d", i), RecordCount: 1,
			ManifestCID: fmt.Sprintf("manifest-%d", i), PublishedAt: at,
		}
		for _, role := range []string{storage.PinLedgerRoleShard, storage.PinLedgerRoleIndex, storage.PinLedgerRoleManifest} {
			cid := fmt.Sprintf("%s-%d", role, i)
			series.Members = append(series.Members, storage.DatasetPublicationSeriesMember{CID: cid, Role: role})
			check(s.UpsertPinLedgerEntry(storage.PinLedgerEntry{
				CID: cid, SchemaName: lane.SchemaName, ProviderPeerID: node, ProviderPublicKey: "key",
				ProviderID: lane.ProviderID, SourceName: lane.SourceName, BatchID: series.BatchID,
				QueryProfile: storage.DatasetPublicationQueryProfile, Role: role, ByteCount: 1,
				VerificationState: "verified", VerifiedAt: at, UpdatedAt: at,
			}))
			if i == 0 {
				oldest = append(oldest, cid)
			}
		}
		check(s.RecordDatasetPublicationSeries(series, node))
	}
	_, db := s.EngineRuntime()
	fill := func(tag, schema, source, role, state string, count int) {
		_, err := db.Query(`
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO sdn_pin_ledger (cid, schema_name, provider_peer_id, provider_public_key, provider_id,
				source_name, batch_id, query_profile, role, verification_state, verified_at, updated_at)
			SELECT printf('%s-%050d', ?, i), ?, ?, 'key', ?, ?, printf('batch-%d', i), ?, ?, ?, ?, ? - i FROM n`,
			int64(count), tag, schema, node, lane.ProviderID, source, storage.DatasetPublicationQueryProfile, role, state, now.Unix(), now.Unix())
		check(err)
	}
	fill("other", "OMM.fbs", "other-lanes", storage.PinLedgerRoleShard, "verified", others)
	fill("announced", lane.SchemaName, lane.SourceName, "pnm", "verified", announced)
	fill("retired", lane.SchemaName, lane.SourceName, storage.PinLedgerRoleShard, storage.PinLedgerStateRetired, retired)
	return oldest
}

func run() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
	}()
	others := flag.Int("others", 40000, "verified pins of the node's other lanes")
	announced := flag.Int("announced", 40000, "publications the lane has made: each leaves one verified PNM pin")
	retired := flag.Int("retired", 120000, "retired pins of the lane itself")
	lookup := flag.Duration("lookup", 20*time.Millisecond, "the longest one lookup of a single content address may hold the engine")
	budget := flag.Duration("budget", 500*time.Millisecond, "the longest one statement of the pass may hold the engine")
	flag.Parse()

	root, err := os.MkdirTemp(os.Getenv("SDN_PIN_LEDGER_E2E_ROOT"), "store-")
	check(err)
	root = filepath.Clean(root)
	defer os.RemoveAll(root)

	s := open(root)
	oldest := seed(s, *others, *announced, *retired)
	check(s.Close())

	began := time.Now()
	s = open(root)
	defer s.Close()
	fmt.Printf("store with %d pins opened in %s\n", *others+*announced+*retired+9, time.Since(began).Round(time.Millisecond))

	rt, _ := s.EngineRuntime()
	var mu sync.Mutex
	var longest, byCID flatsqlrt.QuerySample
	rt.SetQueryObserver(func(sample flatsqlrt.QuerySample) {
		mu.Lock()
		defer mu.Unlock()
		if sample.Held > longest.Held {
			longest = sample
		}
		// A lookup of one content address that walks every verified pin (stack #4756).
		if sample.Held > byCID.Held && strings.Contains(strings.Join(strings.Fields(sample.SQL), " "), "FROM sdn_pin_ledger WHERE cid = ?") {
			byCID = sample
		}
	})
	began = time.Now()
	plan, err := s.PlanDatasetPublicationRetention(lane, node, storage.DatasetPublicationRetentionPolicy{KeepSeries: 2, SnapshotBatches: true})
	took := time.Since(began)
	rt.SetQueryObserver(nil)
	check(err)

	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("retention plan in %s; the longest statement held the engine %s: %.60s\n",
		took.Round(time.Microsecond), longest.Held.Round(time.Microsecond), strings.Join(strings.Fields(longest.SQL), " "))
	fmt.Printf("the longest lookup by content address held the engine %s\n", byCID.Held.Round(time.Microsecond))
	released := make([]string, 0, len(plan.Unpin))
	for _, entry := range plan.Unpin {
		released = append(released, entry.CID)
	}
	sort.Strings(released)
	sort.Strings(oldest)
	require(strings.Join(released, " ") == strings.Join(oldest, " "), "the pass releases %v, want the oldest publication's %v", released, oldest)
	require(longest.Held > 0, "no statement was observed")
	require(longest.Held <= *budget, "one statement held the engine %s, more than %s", longest.Held, *budget)
	require(byCID.Held > 0, "no lookup by content address was observed")
	require(byCID.Held <= *lookup, "one lookup by content address held the engine %s, more than %s", byCID.Held, *lookup)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("PASS")
}
