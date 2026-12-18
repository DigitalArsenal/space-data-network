package api

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ipfs/go-cid"
	car "github.com/ipld/go-car/v2"
	carstorage "github.com/ipld/go-car/v2/storage"
	mh "github.com/multiformats/go-multihash"
	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
)

type fakeDatasetUpdatePublisher struct {
	announcement  sdnpubsub.DatasetUpdateAnnouncement
	announcements []sdnpubsub.DatasetUpdateAnnouncement
	called        bool
}

func (f *fakeDatasetUpdatePublisher) PublishDatasetUpdatePNM(ctx context.Context, ann sdnpubsub.DatasetUpdateAnnouncement) error {
	f.called = true
	f.announcement = ann
	f.announcements = append(f.announcements, ann)
	return nil
}

func cidV1RawSHA256ForTest(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	hash, err := mh.Encode(sum[:], mh.SHA2_256)
	if err != nil {
		t.Fatalf("encode multihash: %v", err)
	}
	return cid.NewCidV1(cid.Raw, hash).String()
}

func newDatasetPublicationKuboTestServer(t *testing.T, pinned map[string][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var responseKey string
		var wantField string
		switch r.URL.Path {
		case "/api/v0/add":
			responseKey = "Hash"
			wantField = "file"
			if r.URL.Query().Get("pin") != "true" || r.URL.Query().Get("cid-version") != "1" || r.URL.Query().Get("raw-leaves") != "true" || r.URL.Query().Get("hash") != "sha2-256" {
				t.Fatalf("unexpected IPFS add query: %s", r.URL.RawQuery)
			}
		case "/api/v0/block/put":
			responseKey = "Key"
			wantField = "data"
			codec := r.URL.Query().Get("cid-codec")
			if codec == "" {
				codec = r.URL.Query().Get("format")
			}
			if r.URL.Query().Get("pin") != "true" || codec != "raw" {
				t.Fatalf("unexpected IPFS block put query: %s", r.URL.RawQuery)
			}
		case "/api/v0/dag/export":
			rootCID := r.URL.Query().Get("arg")
			body, ok := pinned[rootCID]
			if !ok {
				t.Fatalf("dag/export root %q was not pinned", rootCID)
			}
			decoded, err := cid.Decode(rootCID)
			if err != nil {
				t.Fatalf("decode dag/export root CID: %v", err)
			}
			w.Header().Set("Content-Type", "application/vnd.ipld.car")
			writeSingleBlockCARForTest(t, w, decoded, body)
			return
		case "/api/v0/cat":
			cidValue := r.URL.Query().Get("arg")
			body, ok := pinned[cidValue]
			if !ok {
				t.Fatalf("cat CID %q was not pinned", cidValue)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
			return
		case "/api/v0/pin/rm":
			cidValue := r.URL.Query().Get("arg")
			delete(pinned, cidValue)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Pins":["` + cidValue + `"]}` + "\n"))
			return
		default:
			t.Fatalf("unexpected IPFS path: %s", r.URL.Path)
		}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Fatalf("multipart reader: %v", err)
		}
		part, err := reader.NextPart()
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		if part.FormName() != wantField {
			t.Fatalf("multipart field = %q, want %s", part.FormName(), wantField)
		}
		body, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read part: %v", err)
		}
		cidValue := cidV1RawSHA256ForTest(t, body)
		pinned[cidValue] = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"` + responseKey + `":"` + cidValue + `"}` + "\n"))
	}))
}

func writeSingleBlockCARForTest(t *testing.T, w io.Writer, root cid.Cid, body []byte) {
	t.Helper()
	writer, err := carstorage.NewWritable(w, []cid.Cid{root}, car.WriteAsCarV1(true))
	if err != nil {
		t.Fatalf("create CAR writer: %v", err)
	}
	if err := writer.Put(context.Background(), root.KeyString(), body); err != nil {
		t.Fatalf("write CAR block: %v", err)
	}
	if err := writer.Finalize(); err != nil {
		t.Fatalf("finalize CAR: %v", err)
	}
}
