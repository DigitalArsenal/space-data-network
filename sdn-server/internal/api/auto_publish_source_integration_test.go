package api

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"github.com/libp2p/go-libp2p/core/crypto"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/NCD"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

func TestAutoPublisherSourceReplaysAllRawHashBatchesAfterStartup(t *testing.T) {
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.NewFlatSQLStore(filepath.Join(dir, "store"), validator)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, source := "resource-fixture", "native-containers"
	wantHashes := map[string]bool{}
	for _, resource := range []string{"first resource bytes", "second resource bytes"} {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(resource)))
		wantHashes[digest] = true
		builder := flatbuffers.NewBuilder(256)
		format := builder.CreateString("resource-fixture")
		hash := builder.CreateString(digest)
		NCD.NCDStart(builder)
		NCD.NCDAddFORMAT(builder, NCD.EnumValuesncdContainerFormat["PROVIDER_DEFINED"])
		NCD.NCDAddPROVIDER_DEFINED_FORMAT_NAME(builder, format)
		NCD.NCDAddSOURCE_SHA256(builder, hash)
		NCD.NCDAddSOURCE_BYTE_LENGTH(builder, uint64(len(resource)))
		NCD.FinishNCDBuffer(builder, NCD.NCDEnd(builder))
		tags := storage.SourceTags{
			ProviderID:       provider,
			SourceName:       source,
			BatchID:          digest,
			ContentKeyID:     "public",
			ProducerPeerID:   "fixture-producer",
			License:          "CC0-1.0",
			HTTPETag:         `"etag-` + digest[:8] + `"`,
			HTTPLastModified: "Mon, 21 Dec 2026 00:00:00 GMT",
			RetrievedAt:      "2026-12-21T00:00:05Z",
			ParserVersion:    "dsn-now/0.1.1",
		}
		if _, err := store.StoreWithSourceTags("NCD.fbs", builder.FinishedBytes(), tags.ProducerPeerID, nil, tags); err != nil {
			t.Fatal(err)
		}
	}
	pinned := map[string][]byte{}
	kubo := newDatasetPublicationKuboTestServer(t, pinned)
	defer kubo.Close()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	announcer := &fakeDatasetUpdatePublisher{}
	service := NewConcreteDatasetPublicationService(store, announcer, privateKey, "fixture-producer", "bafy-provider-epm", kubo.URL, filepath.Join(dir, "publications"))
	pins, err := pinpolicy.New(kubo.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.SetPinPolicy(pins)
	publisher := NewAutoPublisher(service, []config.AutoPublishLane{{Schema: "NCD.fbs", ProviderID: provider, SourceName: source, PublishScope: "source", MinInterval: time.Hour}})
	type outcome struct {
		result *DatasetPublicationResult
		err    error
	}
	done := make(chan outcome, 1)
	publisher.onPublished = func(_ DatasetPublicationRequest, result *DatasetPublicationResult, err error) {
		done <- outcome{result, err}
	}
	publisher.Start(context.Background()) // no new ingest: durable source catchup
	defer publisher.Stop()
	var result *DatasetPublicationResult
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		result = got.result
	case <-time.After(30 * time.Second):
		t.Fatal("source catchup did not publish")
	}
	if result == nil || result.RecordCount != 2 || !announcer.called {
		t.Fatalf("source publication omitted stored batches: %+v", result)
	}
	manifest := DPM.GetRootAsDPM(pinned[result.ManifestCID], 0)
	queryBinding := manifest.QUERY(nil)
	if queryBinding == nil {
		t.Fatal("manifest missing QUERY binding")
	}
	canonicalQuery := string(queryBinding.CANONICAL_QUERY())
	if strings.HasPrefix(strings.TrimSpace(canonicalQuery), "{") {
		t.Fatalf("DPM CANONICAL_QUERY must be canonical query text, not JSON: %s", canonicalQuery)
	}
	parsedQuery, err := storage.ParseCanonicalExportQuery([]byte(canonicalQuery))
	if err != nil || parsedQuery.SchemaName != "NCD.fbs" || parsedQuery.ProviderID != provider || parsedQuery.SourceName != source {
		t.Fatalf("ParseCanonicalExportQuery(%q): %+v err=%v", canonicalQuery, parsedQuery, err)
	}
	if manifest.SOURCESLength() != len(wantHashes) {
		t.Fatalf("manifest source batches=%d, want %d", manifest.SOURCESLength(), len(wantHashes))
	}
	seenHashes := map[string]bool{}
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var batch DPM.DPMSourceBatch
		if !manifest.SOURCES(&batch, i) || !wantHashes[string(batch.SOURCE_SHA256())] || string(batch.LICENSE()) != "CC0-1.0" {
			t.Fatal("manifest replaced raw-hash batch provenance")
		}
		digest := string(batch.SOURCE_SHA256())
		wantETag := `"etag-` + digest[:8] + `"`
		if string(batch.HTTP_ETAG()) != wantETag ||
			string(batch.HTTP_LAST_MODIFIED()) != "Mon, 21 Dec 2026 00:00:00 GMT" ||
			string(batch.RETRIEVED_AT()) != "2026-12-21T00:00:05Z" ||
			string(batch.PARSER_VERSION()) != "dsn-now/0.1.1" {
			t.Fatalf("DPMSourceBatch provenance missing: etag=%q lastMod=%q retrievedAt=%q parserVersion=%q",
				batch.HTTP_ETAG(), batch.HTTP_LAST_MODIFIED(), batch.RETRIEVED_AT(), batch.PARSER_VERSION())
		}
		seenHashes[digest] = true
	}
	if len(seenHashes) != len(wantHashes) {
		t.Fatal("manifest duplicated a source batch")
	}
	consumer, err := storage.NewFlatSQLStore(filepath.Join(dir, "consumer"), validator)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	options := storage.DatasetPublicationReplayOptions{
		PNM: announcer.announcement.PNM, ProviderPublicKey: mustLibp2pEd25519(t, publicKey), WorkDir: filepath.Join(dir, "replay"),
		FetchByCID: func(_ context.Context, cid string, _ int64) ([]byte, error) {
			if body, ok := pinned[cid]; ok {
				return body, nil
			}
			return nil, fmt.Errorf("unpublished CID %s", cid)
		},
	}
	materialized, err := storage.MaterializeDatasetPublication(context.Background(), consumer, options)
	if err != nil || materialized.Imported != 2 {
		t.Fatalf("source materialization: %+v err=%v", materialized, err)
	}
	if replay, err := storage.VerifyDatasetPublicationReplay(context.Background(), consumer, options); err != nil || replay.RecordCount != 2 {
		t.Fatalf("source replay: %+v err=%v", replay, err)
	}
	rows, err := consumer.QueryIndexedRecords(storage.IndexedRecordQuery{SchemaName: "NCD.fbs", ProviderID: provider, SourceName: source, Limit: 10})
	if err != nil || len(rows) != 2 {
		t.Fatalf("source rows=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if hash := string(NCD.GetRootAsNCD(row.Data, 0).SOURCE_SHA256()); !wantHashes[hash] {
			t.Fatalf("source descriptor digest changed: %s", hash)
		}
	}
	for digest := range wantHashes {
		meta, found, err := consumer.SourceBatchLicenseFor("NCD.fbs", provider, source, digest)
		if err != nil || !found || meta.HTTPETag != `"etag-`+digest[:8]+`"` || meta.RetrievedAt != "2026-12-21T00:00:05Z" || meta.ParserVersion != "dsn-now/0.1.1" {
			t.Fatalf("consumer did not preserve imported DPM provenance for %s: found=%v meta=%+v err=%v", digest, found, meta, err)
		}
	}
}

func mustLibp2pEd25519(t *testing.T, key ed25519.PublicKey) crypto.PubKey {
	t.Helper()
	pub, err := crypto.UnmarshalEd25519PublicKey(key)
	if err != nil {
		t.Fatalf("wrap ed25519 public key: %v", err)
	}
	return pub
}
