// Follower phase of stage-publications.e2e.mjs. The JS reader supplies
// the exact size-prefixed notices it verified against the producer's ID.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// The follower keeps the content it actually downloaded, independently of
// the producer and of the importer's temporary files.
type followerFiles struct {
	dir    *os.Root
	hidden string
}

func (f followerFiles) Held(name string) (int64, bool) {
	if name == f.hidden {
		return 0, false
	}
	info, err := f.dir.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	return info.Size(), true
}

func (f followerFiles) Open(name string) (io.ReadSeekCloser, int64, error) {
	size, ok := f.Held(name)
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	file, err := f.dir.Open(name)
	return file, size, err
}

func (f followerFiles) local(_ context.Context, name string, limit int64) ([]byte, error) {
	file, size, err := f.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if limit >= 0 && size > limit {
		return nil, fmt.Errorf("retained %s exceeds signed size %d", name, limit)
	}
	return io.ReadAll(file)
}

func TestFollowStagedPublication(t *testing.T) {
	input := os.Getenv("SDN_FOLLOWER_INPUT")
	if input == "" {
		t.Skip("stage-publications.e2e.mjs provides a verified feed")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	origin := os.Getenv("SDN_FOLLOWER_ORIGIN")
	endpoint, err := netip.ParseAddrPort(strings.TrimPrefix(origin, "http://"))
	if err != nil || endpoint.Addr().String() != "127.0.0.1" || endpoint.Port() == 0 || origin != "http://"+endpoint.String() {
		t.Fatal("expected the loopback producer origin")
	}
	producer, err := peer.Decode(os.Getenv("SDN_FOLLOWER_PEER"))
	check(err)
	verifier, err := producer.ExtractPublicKey()
	check(err)
	revision := os.Getenv("SDN_FOLLOWER_REVISION")
	total, err := strconv.ParseInt(os.Getenv("SDN_FOLLOWER_TOTAL"), 10, 64)
	check(err)
	schema := os.Getenv("SDN_FOLLOWER_SCHEMA")
	code := strings.TrimSuffix(schema, ".fbs")
	root := os.Getenv("SPACE_DATA_STANDARDS_ROOT")
	if root == "" || !schemaCode.MatchString(code) || schema != code+".fbs" || total <= 0 || revision == "" {
		t.Fatal("expected canonical SDS schema root and a complete revision")
	}
	notices, err := os.ReadDir(input)
	check(err)
	if len(notices) == 0 {
		t.Fatal("missing signed windows")
	}

	ctx := t.Context()
	definition, err := os.ReadFile(filepath.Join(root, "schema", code, "main.fbs"))
	check(err)
	validator, err := sds.NewValidator(nil)
	check(err)
	check(validator.AddSchema(ctx, schema, definition))
	dir, err := os.OpenRoot(t.TempDir())
	check(err)
	defer dir.Close()
	held := followerFiles{dir: dir}
	store, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "store"), validator)
	check(err)
	defer store.Close()
	store.SetPublicationContent(held)

	client := &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	fetch := func(ctx context.Context, name string, limit int64) ([]byte, error) {
		c, err := cid.Decode(name)
		if err != nil || c.String() != name {
			return nil, fmt.Errorf("invalid publication CID %q", name)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/ipfs/"+name, nil)
		if err != nil {
			return nil, err
		}
		response, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("fetch %s: %s", name, response.Status)
		}
		var reader io.Reader = response.Body
		if limit >= 0 {
			reader = io.LimitReader(reader, limit+1)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		if limit >= 0 && int64(len(data)) > limit {
			return nil, fmt.Errorf("%s exceeds signed size %d", name, limit)
		}
		return data, dir.WriteFile(name, data, 0600)
	}

	var lane storage.DatasetPublicationLane
	var batch string
	var windows []storage.DatasetPublicationStatedWindow
	var rows []storage.DatasetShardPublication
	var next int
	for i, entry := range notices {
		if !entry.Type().IsRegular() || entry.Name() != fmt.Sprintf("%08d.pnm", i) {
			t.Fatalf("unexpected input %s", entry.Name())
		}
		notice, err := os.ReadFile(filepath.Join(input, entry.Name()))
		check(err)
		noticeCID := storage.ComputeCID(notice)
		check(dir.WriteFile(noticeCID, notice, 0600))
		result, err := storage.MaterializeDatasetPublication(ctx, store, storage.DatasetPublicationReplayOptions{
			PNM: notice, ProviderPublicKey: verifier, FetchByCID: fetch,
		})
		check(err)
		if i == 0 {
			lane = storage.DatasetPublicationLane{SchemaName: schema, ProviderID: result.ProviderID, SourceName: result.SourceName}
			batch = result.BatchID
		}
		if result.AlreadyImported || result.RecordCount <= 0 || result.Imported != result.RecordCount ||
			result.SchemaName != schema || result.ProviderID != lane.ProviderID || result.SourceName != lane.SourceName || result.BatchID != batch || batch == "" {
			t.Fatalf("page %d inconsistent fresh import: %+v", i, result)
		}
		row, found, err := store.FindDatasetShardPublicationByCID(storage.DatasetShardPublicationQuery{
			SchemaName: schema, ProviderID: lane.ProviderID, SourceName: lane.SourceName, BatchID: batch, QueryProfile: storage.DatasetPublicationQueryProfile,
		}, result.ShardCID)
		check(err)
		if !found || row.Offset != next || row.PNMCID != noticeCID || row.ManifestCID != result.ManifestCID || row.IndexCID != result.IndexCID || row.RecordCount != result.RecordCount {
			t.Fatalf("page %d at offset %d does not match materialized listing: %+v", i, next, row)
		}
		manifest, err := held.local(ctx, row.ManifestCID, -1)
		check(err)
		proof, err := storage.VerifySignedDatasetPublicationManifest(manifest, verifier)
		check(err)
		if proof.ProviderPeer != producer.String() || !proof.MatchesPage(row) || proof.RowWindow.TotalCount != uint64(total) {
			t.Fatalf("page %d differs from its signed producer window", i)
		}
		if state, why := store.DatasetPublicationAvailability(row); state != "available" {
			t.Fatalf("page %d not held: %s", i, why)
		}
		rows = append(rows, row)
		windows = append(windows, storage.DatasetPublicationStatedWindow{
			Offset: row.Offset, RecordCount: row.RecordCount, ShardCID: row.ShardCID, IndexCID: row.IndexCID, ManifestCID: row.ManifestCID,
		})
		next += row.RecordCount
		if i == 0 && len(notices) > 1 {
			// The prefix has a legitimate page, no missing members, no
			// gaps and a valid hash of exactly those assets. Only the
			// original signed total proves the claimed completion false.
			prefix := storage.DatasetPublicationSeries{SchemaName: schema, ProviderID: lane.ProviderID, SourceName: lane.SourceName, BatchID: batch}
			prefix.BindWindows(rows)
			if int64(next) >= total || prefix.SeriesID == revision {
				t.Fatal("expected a proper prefix")
			}
			already, err := store.RecordFollowedDatasetPublicationCompletion(lane, batch, prefix.SeriesID, int64(next), windows)
			if already || !errors.Is(err, storage.ErrDatasetPublicationCompletionMisstated) {
				t.Fatalf("self-consistent short completion returned already=%t, err=%v", already, err)
			}
			_, found, err := store.LatestDatasetPublicationSeries(lane, batch)
			check(err)
			if found {
				t.Fatal("rejected prefix left a completion behind")
			}
		}
	}
	if int64(next) != total {
		t.Fatalf("imported %d of %d rows", next, total)
	}
	opts := storage.DatasetBatchOptions{ProviderID: lane.ProviderID, SourceName: lane.SourceName, IncludeBytes: true}
	checkRetention := func(ready bool) {
		t.Helper()
		current, _, ok, pending, err := store.NewestServableSourceBatch(schema, lane.ProviderID, lane.SourceName)
		check(err)
		if ok != ready || pending == ready || (ready && current != batch) {
			t.Fatalf("latest batch %q, ok=%t, pending=%t, expected ready=%t", current, ok, pending, ready)
		}
		// A collection cycle must retain every part, including while the
		// follower is still waiting for a completion or a missing shard.
		inUse, err := store.PublicationContentInUse()
		check(err)
		keep := make(map[string]bool, len(inUse))
		for _, id := range inUse {
			keep[id] = true
		}
		for _, row := range rows {
			for _, id := range []string{row.PNMCID, row.ManifestCID, row.IndexCID, row.ShardCID} {
				if !keep[id] {
					t.Fatalf("unprotected publication content at offset %d: %s", row.Offset, id)
				}
			}
		}
	}
	unavailable := func(message string) {
		t.Helper()
		_, ok, err := store.MaterializedDatasetBatch(schema, batch, opts)
		check(err)
		if ok {
			t.Fatal(message)
		}
	}
	unavailable("served a batch before its producer declared it complete")
	checkRetention(false)
	if len(rows) == 1 && rows[0].Limit != rows[0].RecordCount {
		t.Fatal("single-page fixture must end on a full window")
	}
	store.SetPublicationContent(followerFiles{dir: dir, hidden: rows[0].ManifestCID})
	already, err := store.RecordFollowedDatasetPublicationCompletion(lane, batch, revision, total, windows)
	if already || !errors.Is(err, storage.ErrDatasetPublicationWindowsNotHeld) {
		t.Fatalf("missing manifest returned already=%t, err=%v", already, err)
	}
	unavailable("served a batch missing its first manifest")
	store.SetPublicationContent(held)

	for _, replay := range []bool{false, true} {
		if replay {
			// No HTTP on the second pass. All publication content is held locally.
			for _, row := range rows {
				notice, err := held.local(ctx, row.PNMCID, -1)
				check(err)
				result, err := storage.MaterializeDatasetPublication(ctx, store, storage.DatasetPublicationReplayOptions{
					PNM: notice, ProviderPublicKey: verifier, FetchByCID: held.local,
				})
				check(err)
				if !result.AlreadyImported || result.Imported != 0 || result.ManifestCID != row.ManifestCID || result.RecordCount != row.RecordCount {
					t.Fatalf("repeat import changed page at %d: %+v", row.Offset, result)
				}
			}
		}
		already, err := store.RecordFollowedDatasetPublicationCompletion(lane, batch, revision, total, windows)
		check(err)
		if already != replay {
			t.Fatalf("completion already=%t, want %t", already, replay)
		}
		checkRetention(true)
		// DatasetPublicationCompletions accepts at most 1,000 listings at once.
		for page := range slices.Chunk(rows, 1000) {
			got, err := store.DatasetPublicationCompletions(page)
			check(err)
			if len(got) != len(page) {
				t.Fatal("incomplete follower listing")
			}
			for i, completion := range got {
				if completion.State != "complete" || completion.Revision != revision || completion.TotalRecords != total {
					t.Fatalf("follower completion at offset %d: %+v", page[i].Offset, completion)
				}
			}
		}
		count, err := store.CountRawRecords(storage.RawRecordQuery{SchemaName: schema, ProviderID: lane.ProviderID, SourceName: lane.SourceName, BatchID: batch})
		check(err)
		if count != total {
			t.Fatalf("follower has %d records, want %d", count, total)
		}
		content, ok, err := store.MaterializedDatasetBatch(schema, batch, opts)
		check(err)
		if !ok || int64(content.RecordCount) != total || len(content.Parts) != len(rows) {
			t.Fatalf("incomplete batch at replay=%t", replay)
		}
		remaining := content.Bytes
		for i, row := range rows {
			part, err := held.local(ctx, row.ShardCID, row.ByteCount)
			check(err)
			if content.Parts[i].ShardCID != row.ShardCID || !bytes.HasPrefix(remaining, part) {
				t.Fatalf("published bytes differ at offset %d", row.Offset)
			}
			remaining = remaining[len(part):]
		}
		if len(remaining) != 0 {
			t.Fatal("materialized stream contains trailing bytes")
		}
		store.SetPublicationContent(followerFiles{dir: dir, hidden: rows[len(rows)-1].ShardCID})
		unavailable("served a batch missing its last shard")
		checkRetention(false)
		store.SetPublicationContent(held)
		// Damage only the follower's temporary copy. A matching local name
		// and byte count are insufficient to serve a signed record.
		last := rows[len(rows)-1]
		payload, err := held.local(ctx, last.ShardCID, last.ByteCount)
		check(err)
		if len(payload) == 0 {
			t.Fatal("empty final shard")
		}
		payload[len(payload)-1] ^= 1
		check(dir.WriteFile(last.ShardCID, payload, 0600))
		unavailable("served a corrupt shard of the signed length")
		payload[len(payload)-1] ^= 1
		check(dir.WriteFile(last.ShardCID, payload, 0600))
		repaired, ok, err := store.MaterializedDatasetBatch(schema, batch, opts)
		check(err)
		if !ok || !bytes.Equal(repaired.Bytes, content.Bytes) {
			t.Fatal("restoring the shard did not restore the exact batch")
		}
	}
	t.Logf("retained %d signed %s windows, rejected incomplete data, served and replayed %d records", len(rows), schema, total)
}
