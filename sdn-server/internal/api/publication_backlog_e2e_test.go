package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/CAT"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// Count durable lookups across the real publisher and journal boundary.
type backlogService struct {
	*ConcreteDatasetPublicationService
	orders, enumerations int
}

func (s *backlogService) PublicationBatchOrder(req DatasetPublicationRequest) uint64 {
	s.orders++
	return s.ConcreteDatasetPublicationService.PublicationBatchOrder(req)
}

func (s *backlogService) AutoPublishBatches(ctx context.Context) ([]storage.PublicationBatch, error) {
	s.enumerations++
	return s.ConcreteDatasetPublicationService.AutoPublishBatches(ctx)
}

func TestPublicationBacklogE2E(t *testing.T) {
	root := t.TempDir()
	store := pairedStore(t, filepath.Join(root, "store"))
	defer store.Close()
	const schema, provider, source = "CAT.fbs", "fixture", "index"
	if err := store.ConfigurePublicationSources([]storage.PublicationSource{{Schema: schema, Provider: provider, Source: source, CatalogObjectLimit: 8}}); err != nil {
		t.Fatal(err)
	}
	// Two superseding batches fit. A third exceeds the byte budget only
	// when the product digests are included. Keep every batch the same size.
	row := func(id uint32, version string) []byte {
		b := flatbuffers.NewBuilder(256)
		cid := b.CreateString(storage.ComputeCID([]byte(version)))
		CAT.CATProductStart(b)
		CAT.CATProductAddRECORD_CID(b, cid)
		product := CAT.CATProductEnd(b)
		const products = 5700
		CAT.CATStartPRODUCTSVector(b, products)
		for range products {
			b.PrependUOffsetT(product)
		}
		list := b.EndVector(products)
		CAT.CATStart(b)
		CAT.CATAddNORAD_CAT_ID(b, id)
		CAT.CATAddPRODUCTS(b, list)
		CAT.FinishCATBuffer(b, CAT.CATEnd(b))
		return b.FinishedBytes()
	}
	put := func(batch string) error {
		tags := storage.SourceTags{ProviderID: provider, SourceName: source, BatchID: batch, SourceURL: "https://example.org/catalog"}
		_, err := store.StoreBatchWithSourceTags(schema, [][]byte{row(10001, batch), row(10002, batch)}, provider, nil, tags)
		return err
	}
	if err := put("a"); err != nil {
		t.Fatal(err)
	}
	cost := store.PublicationJournalStats().ReferenceBytes
	if cost <= 2*5700*32 {
		t.Fatalf("missing product or file metadata: %d", cost)
	}
	if err := put("b"); err != nil {
		t.Fatal(err)
	}
	before := store.PublicationJournalStats()
	if before.ReferenceBytes != 2*cost || before.Records != 4 {
		t.Fatalf("journal %+v, cost %d", before, cost)
	}
	var pressure *storage.PublicationCapacityError
	if err := put("c"); !errors.As(err, &pressure) || !strings.Contains(err.Error(), fmt.Sprintf("requested total=%d;", 3*cost)) {
		t.Fatalf("admission must charge exactly %d bytes before writing: %v", cost, err)
	}
	if err := put("d"); !errors.Is(err, pressure) {
		t.Fatalf("cooldown restarted: %v", err)
	}
	data := row(10003, "e")
	frame := binary.LittleEndian.AppendUint32(nil, uint32(len(data)))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/data/publish/batch/CAT.fbs?provider_id=fixture&source_name=index&batch_id=e", bytes.NewReader(append(frame, data...)))
	w := httptest.NewRecorder()
	handler := NewPublishHandler(store, nil, nil, &config.PublishingConfig{Enabled: true, MaxRecordBytes: 1 << 20}, nil)
	handler.handlePublishBatch(w, req.WithContext(auth.ContextWithSession(t.Context(), &auth.Session{XPub: provider})))
	if seconds, err := strconv.Atoi(w.Header().Get("Retry-After")); w.Code != 503 || err != nil || seconds < 1 || seconds > 30 {
		t.Fatalf("expected bounded capacity backoff: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if got := store.PublicationJournalStats(); got != before || len(store.PublicationRecoveryStatus()) != 0 {
		t.Fatalf("refusal changed journal or paused recovery: %+v %v", got, store.PublicationRecoveryStatus())
	}

	kubo := newDatasetPublicationKuboTestServer(t, map[string][]byte{})
	defer kubo.Close()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	announcer := &fakeDatasetUpdatePublisher{}
	service := &backlogService{ConcreteDatasetPublicationService: NewConcreteDatasetPublicationService(store, announcer, key, provider, "bafy-provider-epm", kubo.URL, filepath.Join(root, "publications"))}
	pins, err := pinpolicy.New(kubo.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.SetPinPolicy(pins)
	lane := config.AutoPublishLane{Schema: schema, ProviderID: provider, SourceName: source, RetainForPublication: true, MinInterval: time.Nanosecond}
	// Saturate the worker via the real ingestion tap. Overflow must stay
	// durable and no observation may trigger another full reconciliation.
	waiting := lane
	waiting.Settle = time.Hour
	full := NewAutoPublisher(service, []config.AutoPublishLane{waiting})
	for i := 0; i < 4096; i++ {
		full.ObserveIngest(IngestedBatch{Schema: schema, ProviderID: provider, SourceName: source, BatchID: strconv.Itoa(i), Inserted: 1})
	}
	full.Start(t.Context())
	for range 100 {
		full.ObserveIngest(IngestedBatch{Schema: schema, ProviderID: provider, SourceName: source, BatchID: "a", Inserted: 1})
	}
	full.Stop()
	if service.orders != 4096 || service.enumerations != 0 {
		t.Fatalf("full queue repeated durable lookups: orders=%d enumerations=%d", service.orders, service.enumerations)
	}
	if stats := full.Stats(); stats.BacklogError == "" || stats.Published != 0 || stats.Retrying != 0 || len(store.RetainedPublicationBatches()) != 2 {
		t.Fatalf("full worker lost pending batches or retried: %+v", stats)
	}

	publisher := NewAutoPublisher(service, []config.AutoPublishLane{lane})
	done := make(chan string, 4)
	publisher.onPublished = func(req DatasetPublicationRequest, result *DatasetPublicationResult, err error) {
		if err != nil || result == nil || result.RecordCount != 2 {
			t.Errorf("publication %s: %+v %v", req.BatchID, result, err)
		}
		done <- req.BatchID
	}
	publisher.Start(t.Context())
	defer publisher.Stop()
	for _, want := range []string{"a", "b"} {
		select {
		case got := <-done:
			if got != want || !store.PublicationBatchComplete(schema, provider, source, want) {
				t.Fatalf("expected acknowledged %s, got %s", want, got)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("did not drain %s", want)
		}
	}
	publisher.Stop()
	if service.orders != 4096 || service.enumerations != 1 {
		t.Fatalf("reconciliation repeated durable lookups: orders=%d enumerations=%d", service.orders, service.enumerations)
	}
	if err := store.ReclaimPublication(); err != nil {
		t.Fatal(err)
	}
	if got := store.PublicationJournalStats(); got.ReferenceBytes != cost || len(announcer.announcements) != 2 {
		t.Fatalf("after drain: %+v, announcements %d", got, len(announcer.announcements))
	}
	if err := put("c"); err != nil {
		t.Fatalf("capacity did not recover: %v", err)
	}
	if pending := store.RetainedPublicationBatches(); len(pending) != 1 || pending[0].Batch != "c" || store.PublicationJournalStats().ReferenceBytes != 2*cost {
		t.Fatalf("unexpected pending after recovery: %+v", pending)
	}

	// A paired index refusal cancels only its staged generation. Starting
	// over on the product lane must respect the same cooldown.
	if err := store.ConfigurePublicationSources([]storage.PublicationSource{
		{Schema: schema, Provider: provider, Source: "paired", ProductSource: "products", CatalogObjectLimit: 16},
		{Schema: "OMM.fbs", Provider: provider, Source: "products", CatalogObjectLimit: 16},
	}); err != nil {
		t.Fatal(err)
	}
	product := sds.NewOMMBuilder().WithNoradCatID(20001).WithObjectName("fixture").Build()
	stage := func(batch string) error {
		_, err := store.StoreWithSourceTags("OMM.fbs", product, provider, nil, storage.SourceTags{ProviderID: provider, SourceName: "products", BatchID: batch})
		return err
	}
	if err := stage("first"); err != nil {
		t.Fatal(err)
	}
	var rows [][]byte
	for id := uint32(20001); id <= 20016; id++ {
		rows = append(rows, row(id, string(product)))
	}
	_, err = store.StoreBatchWithSourceTags(schema, rows, provider, nil, storage.SourceTags{ProviderID: provider, SourceName: "paired", BatchID: "first:complete"})
	if !errors.As(err, &pressure) || !strings.Contains(err.Error(), "byte capacity") {
		t.Fatalf("expected paired byte refusal, got %v", err)
	}
	if err := stage("second"); !errors.Is(err, pressure) {
		t.Fatalf("product lane bypassed index cooldown: %v", err)
	}
	if pending := store.RetainedPublicationBatches(); len(pending) != 1 || pending[0].Batch != "c" || store.PublicationJournalStats().ReferenceBytes != 2*cost {
		t.Fatalf("staged cancellation changed the pending journal: %+v", pending)
	}
}
