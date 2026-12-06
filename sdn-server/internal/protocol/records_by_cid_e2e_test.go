package protocol

// Records of a schema by CID (flatsql_sync.go schemaRecordsByCID), end to
// end: a real format 5 store behind the read-chunk handler on a libp2p host,
// asked by another libp2p host over TCP and yamux, as sdn-js
// readFlatSqlRecordsByCid asks (stack #1705). The store holds 1,500
// unrelated $PNMs, stored before the one a reader wants, so a scan of the
// PNM.fbs lane does not reach it on its first page; the read by CID answers
// it in one page.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

const recordsByCIDUnrelated = 1500

// readChunkReply sends one read-chunk request and reads its whole answer:
// each run's header and record frames, until the producer closes the stream.
func readChunkReply(t *testing.T, from host.Host, to peer.ID, req syncwire.QRPFields) (headers int, frames [][]byte, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := from.NewStream(ctx, to, libprotocol.ID(syncwire.ProtocolID(syncwire.OpReadChunk)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(30 * time.Second))
	if err := syncwire.Request(s, req); err != nil {
		t.Fatal(err)
	}
	_ = s.CloseWrite()
	for {
		q, _, err := syncwire.ReadPage(s)
		if errors.Is(err, io.EOF) {
			return headers, frames, nil
		}
		if err != nil {
			return headers, frames, err
		}
		headers++
		for i := uint32(0); i < q.RECORD_COUNT(); i++ {
			frame, err := syncwire.ReadFrame(s, syncwire.MaxFrameBytes)
			if err != nil {
				return headers, frames, fmt.Errorf("record frame %d of %d: %w", i, q.RECORD_COUNT(), err)
			}
			frames = append(frames, frame)
		}
	}
}

func frameCID(frame []byte) string { return storage.ComputeCID(frame[syncwire.FramePrefixLength:]) }

func TestReadChunkRecordsOfASchemaByCID(t *testing.T) {
	t.Setenv("SDN_STORE_FORMAT", "4")
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "store"), validator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if !store.Format4() {
		t.Fatal("SDN_STORE_FORMAT=4 did not open a format 5 store")
	}

	// 1,500 unrelated announcements over 15 lanes, then the wanted one in a
	// lane of its own: stored last, as host-01's catalog $PNMs sat on page
	// 701 of 702.
	var unrelated []string
	for i := 0; i < recordsByCIDUnrelated; i++ {
		pnm := buildProtocolTestPNM(t, fmt.Sprintf("bafyunrelatedmanifest%05d", i), fmt.Sprintf("unrelated-%05d", i))
		tags := storage.SourceTags{ProviderID: fmt.Sprintf("provider-%02d", i%15), SourceName: "announcements", BatchID: "b1"}
		cid, err := store.StoreWithSourceTags("PNM.fbs", pnm, "12D3KooWUnrelatedPeer", nil, tags)
		if err != nil {
			t.Fatalf("store unrelated $PNM %d: %v", i, err)
		}
		unrelated = append(unrelated, cid)
	}
	want := buildProtocolTestPNM(t, "bafycatalogmanifest", "catalog-index")
	wantCID, err := store.StoreWithSourceTags("PNM.fbs", want, "12D3KooWCatalogProvider", nil,
		storage.SourceTags{ProviderID: "catalog-provider", SourceName: "sdn-ap", BatchID: "2026-12-06"})
	if err != nil {
		t.Fatal(err)
	}

	producer, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { producer.Close() })
	NewFlatSQLSyncHandler(store).Register(producer)
	reader, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := reader.Connect(ctx, peer.AddrInfo{ID: producer.ID(), Addrs: producer.Addrs()}); err != nil {
		t.Fatal(err)
	}
	cidFilter := func(cids ...string) []syncwire.QRPFilterField {
		return []syncwire.QRPFilterField{{Field: syncwire.FilterCID, Op: syncwire.QRPFilterIn, Value: strings.Join(cids, ",")}}
	}

	// The fixture reproduces #1705: the first 500-record page of the lane
	// does not hold the wanted announcement.
	_, page1, err := readChunkReply(t, reader, producer.ID(), syncwire.QRPFields{SchemaName: "PNM.fbs", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 500 {
		t.Fatalf("first scan page holds %d records, want 500", len(page1))
	}
	for _, f := range page1 {
		if frameCID(f) == wantCID {
			t.Fatal("the wanted $PNM is on the first scan page; the fixture does not reproduce #1705")
		}
	}

	t.Run("one CID, one page, the exact bytes", func(t *testing.T) {
		began := time.Now()
		headers, frames, err := readChunkReply(t, reader, producer.ID(), syncwire.QRPFields{SchemaName: "PNM.fbs", Filters: cidFilter(wantCID)})
		took := time.Since(began)
		if err != nil {
			t.Fatal(err)
		}
		if headers != 1 || len(frames) != 1 {
			t.Fatalf("answer has %d headers and %d records, want 1 and 1", headers, len(frames))
		}
		if got := frameCID(frames[0]); got != wantCID {
			t.Fatalf("answered CID %s, want %s", got, wantCID)
		}
		if !bytes.Equal(frames[0][syncwire.FramePrefixLength:], want) {
			t.Fatal("answered bytes are not the stored $PNM")
		}
		t.Logf("$PNM by CID among %d stored: 1 page, 1 record, %s", recordsByCIDUnrelated+1, took.Round(time.Millisecond))
	})

	t.Run("several CIDs across lanes; one not held is left out", func(t *testing.T) {
		asked := []string{unrelated[3], wantCID, "bafkreinotheldnotheldnotheldnotheldnotheldnotheldnotheldnot", unrelated[1499]}
		_, frames, err := readChunkReply(t, reader, producer.ID(), syncwire.QRPFields{SchemaName: "PNM", Filters: cidFilter(asked...)})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, f := range frames {
			got[frameCID(f)] = true
		}
		if len(frames) != 3 || !got[unrelated[3]] || !got[wantCID] || !got[unrelated[1499]] {
			t.Fatalf("answered %v, want the 3 held CIDs", got)
		}
	})

	t.Run("a CID nobody holds is an empty page", func(t *testing.T) {
		headers, frames, err := readChunkReply(t, reader, producer.ID(), syncwire.QRPFields{SchemaName: "PNM.fbs",
			Filters: cidFilter("bafkreinotheldnotheldnotheldnotheldnotheldnotheldnotheldnot")})
		if err != nil || headers != 1 || len(frames) != 0 {
			t.Fatalf("answer: %d headers, %d records, err %v; want 1 empty page", headers, len(frames), err)
		}
	})

	t.Run("refused, never ignored", func(t *testing.T) {
		tooMany := make([]string, syncwire.FollowFetchMaxCIDs+1)
		for i := range tooMany {
			tooMany[i] = unrelated[i%len(unrelated)]
		}
		for name, req := range map[string]syncwire.QRPFields{
			"cursor":    {SchemaName: "PNM.fbs", Cursor: "x", Filters: cidFilter(wantCID)},
			"origin":    {SchemaName: "PNM.fbs", OriginID: "12D3KooWCatalogProvider", Filters: cidFilter(wantCID)},
			"search":    {SchemaName: "PNM.fbs", Search: "catalog", Filters: cidFilter(wantCID)},
			"too many":  {SchemaName: "PNM.fbs", Filters: cidFilter(tooMany...)},
			"lane only": {SchemaName: "PNM.fbs", ProviderID: "catalog-provider", SourceName: "sdn-ap", Filters: cidFilter(wantCID)},
		} {
			_, frames, err := readChunkReply(t, reader, producer.ID(), req)
			var remote *syncwire.RemoteError
			if !errors.As(err, &remote) || len(frames) != 0 {
				t.Errorf("%s: answered %d records, err %v; want a refusal", name, len(frames), err)
			}
		}
	})

	t.Run("the lane fetch by CID still names its batch", func(t *testing.T) {
		_, frames, err := readChunkReply(t, reader, producer.ID(), syncwire.QRPFields{SchemaName: "PNM.fbs",
			ProviderID: "catalog-provider", SourceName: "sdn-ap", BatchID: "2026-12-06", Filters: cidFilter(wantCID, unrelated[0])})
		if err != nil {
			t.Fatal(err)
		}
		if len(frames) != 1 || frameCID(frames[0]) != wantCID {
			t.Fatalf("lane fetch answered %d records, want the batch's 1", len(frames))
		}
	})
}
