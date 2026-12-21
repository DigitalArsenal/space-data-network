package api

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/IQC"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/ipfs/boxo/ipns"
	boxopath "github.com/ipfs/boxo/path"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// dataset_publication_kubo_live_test.go — the retention and IPNS pointer
// acceptance against a REAL Kubo (graph: sdn-publication-hygiene-20260928).
// It needs an `ipfs` binary on PATH and is skipped without one (and under
// -short). The daemon runs offline on a throwaway repository whose
// Datastore.StorageMax is the cap under test; Kubo is driven only through its
// RPC API, exactly as the node drives it.

const liveKuboStorageMax = 8_000_000

type liveKubo struct {
	api  string
	repo string
}

func startLiveKubo(t *testing.T) *liveKubo {
	t.Helper()
	return startLiveKuboWithArgs(t, "--offline")
}

func startLiveKuboWithArgs(t *testing.T, daemonArgs ...string) *liveKubo {
	t.Helper()
	if testing.Short() {
		t.Skip("live Kubo test skipped under -short")
	}
	binary, err := exec.LookPath("ipfs")
	if err != nil {
		t.Skip("no ipfs binary on PATH")
	}
	repo := filepath.Join(t.TempDir(), "kubo")
	env := append(os.Environ(), "IPFS_PATH="+repo)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ipfs %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init", "--profile=test", "--empty-repo")
	run("config", "Datastore.StorageMax", fmt.Sprintf("%dB", liveKuboStorageMax))
	cmdArgs := append([]string{"daemon"}, daemonArgs...)
	daemon := exec.Command(binary, cmdArgs...)
	daemon.Env = env
	stdout, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	daemon.Stderr = daemon.Stdout
	if err := daemon.Start(); err != nil {
		t.Fatalf("start ipfs daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = daemon.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = daemon.Process.Kill()
			<-done
		}
	})
	ready := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stdout)
		signaled := false
		for scanner.Scan() {
			if !signaled && strings.Contains(scanner.Text(), "Daemon is ready") {
				close(ready)
				signaled = true
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(60 * time.Second):
		t.Fatal("ipfs daemon did not become ready")
	}
	raw, err := os.ReadFile(filepath.Join(repo, "api"))
	if err != nil {
		t.Fatalf("read api address: %v", err)
	}
	// /ip4/127.0.0.1/tcp/<port>
	parts := strings.Split(strings.TrimSpace(string(raw)), "/")
	if len(parts) < 5 {
		t.Fatalf("unexpected api address %q", raw)
	}
	return &liveKubo{api: "http://" + parts[2] + ":" + parts[4], repo: repo}
}

func (k *liveKubo) rpc(t *testing.T, command string, args url.Values) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, k.api+"/api/v0/"+command+"?"+args.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("kubo %s: %v", command, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("kubo %s: %d %s", command, resp.StatusCode, body)
	}
	return body
}

func (k *liveKubo) recursivePins(t *testing.T) map[string]bool {
	t.Helper()
	var listed struct {
		Keys map[string]struct{ Type string }
	}
	if err := json.Unmarshal(k.rpc(t, "pin/ls", url.Values{"type": {"recursive"}}), &listed); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for value := range listed.Keys {
		out[value] = true
	}
	return out
}

func (k *liveKubo) repoSize(t *testing.T) int64 {
	t.Helper()
	// repo/gc streams one object per removed block.
	_ = k.rpc(t, "repo/gc", url.Values{})
	var stat struct {
		RepoSize   int64
		StorageMax int64
	}
	if err := json.Unmarshal(k.rpc(t, "repo/stat", url.Values{"size-only": {"true"}}), &stat); err != nil {
		t.Fatal(err)
	}
	if stat.StorageMax != liveKuboStorageMax {
		t.Fatalf("repo StorageMax = %d, want %d", stat.StorageMax, liveKuboStorageMax)
	}
	return stat.RepoSize
}

// liveIQC is a ~4 KB $IQC record.
func liveIQC(seq int, stamp string) []byte {
	b := flatbuffers.NewBuilder(5000)
	id := b.CreateString(fmt.Sprintf("iqengine:local/local/capture-%06d", seq))
	capture := b.CreateString(fmt.Sprintf("capture-%06d", seq))
	source := b.CreateString(hygieneSource)
	desc := b.CreateString(strings.Repeat(fmt.Sprintf("SigMF capture %06d, ", seq), 180))
	retrieved := b.CreateString(stamp)
	IQC.IQCStart(b)
	IQC.IQCAddID(b, id)
	IQC.IQCAddCAPTURE_ID(b, capture)
	IQC.IQCAddSOURCE_NAME(b, source)
	IQC.IQCAddRETRIEVED_AT(b, retrieved)
	IQC.IQCAddDESCRIPTION(b, desc)
	IQC.IQCAddCREATED_AT(b, retrieved)
	IQC.IQCAddUPDATED_AT(b, retrieved)
	root := IQC.IQCEnd(b)
	b.FinishWithFileIdentifier(root, []byte(IQC.IQCIdentifier))
	return append([]byte(nil), b.FinishedBytes()...)
}

func TestLiveKuboRetentionHoldsStorageMaxAndIPNSPointerTracksLatestDPM(t *testing.T) {
	kubo := startLiveKubo(t)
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
	_, signingKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	service := newPublicationServiceWithPinPolicy(t, store, &fakeDatasetUpdatePublisher{}, signingKey, hygienePeerID, "bafy-provider-epm", kubo.api, filepath.Join(dir, "dataset-publications"))
	service.SetPublicationPolicy(config.PublicationRetentionConfig{KeepSeries: 2},
		[]config.IPNSPointerConfig{{Schema: "IQC.fbs", SourceName: hygieneSource, Key: "self", Lifetime: time.Hour}})

	// What a fresh repository already pins (the empty directory) is Kubo's.
	baseline := kubo.recursivePins(t)
	const batch = "60cc968008101521f0f062a74bf83f9c7e72fcc3bcd8bc3ed84b97d12f4a29e3"
	var published int64
	var previous map[string]bool
	for round := 0; round < 8; round++ {
		// The pre-fix host-02 shape: the same batch grows every run.
		var records [][]byte
		for seq := 0; seq < 125+25*round; seq++ {
			records = append(records, liveIQC(seq, fmt.Sprintf("2026-09-%02dT00:00:00Z", 10+round)))
		}
		if _, err := store.StoreBatchWithSourceTags("IQC.fbs", records, "module:sigmf", nil,
			storage.SourceTags{ProviderID: hygieneProvider, SourceName: hygieneSource, BatchID: batch, ContentKeyID: "public"}); err != nil {
			t.Fatal(err)
		}
		result, err := service.PublishDatasetUpdate(context.Background(), DatasetPublicationRequest{
			Schema: "IQC.fbs", ProviderID: hygieneProvider, SourceName: hygieneSource, BatchID: batch, MaxShardBytes: 512 << 10,
		})
		if err != nil {
			t.Fatalf("round %d publish: %v", round, err)
		}

		// The pointer names this round's DPM.
		service.hygiene.ipns.wait()
		status, ok := service.hygiene.ipns.lastStatus("self")
		if !ok || status.Err != nil {
			t.Fatalf("round %d: IPNS publish %+v", round, status)
		}
		var resolved struct{ Path string }
		if err := json.Unmarshal(kubo.rpc(t, "name/resolve", url.Values{"arg": {"/ipns/" + status.Name}, "nocache": {"true"}}), &resolved); err != nil {
			t.Fatal(err)
		}
		if want := "/ipfs/" + result.ManifestCID; resolved.Path != want {
			t.Fatalf("round %d: /ipns/%s resolves to %s, want %s", round, status.Name, resolved.Path, want)
		}

		// Kubo pins exactly the newest two series.
		series, err := store.ListDatasetPublicationSeries(storage.DatasetPublicationLane{SchemaName: "IQC.fbs", ProviderID: hygieneProvider, SourceName: hygieneSource})
		if err != nil || len(series) == 0 {
			t.Fatalf("round %d series: %v", round, err)
		}
		// Bundles follow the current head: a newer series of the same scope
		// unpins the older bundle at once. The previous series keeps its
		// shards, indexes and DPMs.
		current := map[string]bool{}
		carried := map[string]bool{}
		for _, member := range series[0].Members {
			current[member.CID] = true
			if member.Role != storage.PinLedgerRoleShardGroupCAR {
				carried[member.CID] = true
			}
		}
		want := map[string]bool{}
		for value := range current {
			want[value] = true
		}
		for value := range previous {
			want[value] = true
		}
		pins := kubo.recursivePins(t)
		for value := range want {
			if !pins[value] {
				t.Fatalf("round %d: kept CID %s is not pinned", round, value)
			}
		}
		for value := range pins {
			if !want[value] && !baseline[value] {
				t.Fatalf("round %d: %s is pinned but belongs to no kept series", round, value)
			}
		}
		previous = carried
	}
	// Everything the lane ever pinned, from the pin ledger (each CID once).
	entries, err := store.ListPinLedgerEntries(storage.PinLedgerQuery{SchemaName: "IQC.fbs", ProviderID: hygieneProvider, SourceName: hygieneSource})
	if err != nil {
		t.Fatal(err)
	}
	counted := map[string]bool{}
	for _, entry := range entries {
		if !counted[entry.CID] {
			counted[entry.CID] = true
			published += entry.ByteCount
		}
	}
	size := kubo.repoSize(t)
	if published <= liveKuboStorageMax {
		t.Fatalf("fixture error: %d bytes published in all, which never tests the %d-byte cap", published, liveKuboStorageMax)
	}
	if size > liveKuboStorageMax {
		t.Fatalf("after GC kubo holds %d bytes, over its %d-byte StorageMax", size, liveKuboStorageMax)
	}
	t.Logf("8 series pinned %d bytes in all; kubo holds %d bytes after GC (StorageMax %d)", published, size, liveKuboStorageMax)
}

// TestExpiredIPNSRecordRecoversWithDelegatedPublisher verifies stack #3487:
// when Kubo's local datastore holds an expired IPNS record, ReadLocalIPNSRecord
// treats it as absent/stale rather than aborting publishIPNSPointer, so the
// next publish signs a fresh record and PUTs it to delegated Routing V1
// publishers.
func TestExpiredIPNSRecordRecoversWithDelegatedPublisher(t *testing.T) {
	t.Run("delegated-rpc-and-validate-expired", func(t *testing.T) {
		const (
			keyName  = "celestrak-ipns"
			oldPath  = "/ipfs/bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
			newPath  = "/ipfs/bafkreiblev4yfpg6duwvcam6nujlu6cofzhpmqlc4tjpfb44knchaycyei"
			startSeq = uint64(234)
		)
		priv, _, err := libp2pcrypto.GenerateEd25519Key(nil)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := peer.IDFromPrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		name := ipns.NameFromPeer(pid)
		oldParsed, err := boxopath.NewPath(oldPath)
		if err != nil {
			t.Fatal(err)
		}
		expiredRec, err := ipns.NewRecord(priv, oldParsed, startSeq, time.Now().Add(-time.Hour), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		expiredBytes, err := ipns.MarshalRecord(expiredRec)
		if err != nil {
			t.Fatal(err)
		}

		for _, mode := range []string{"kubo-http-500-expired", "validate-expired-record"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				var (
					mu            sync.Mutex
					currentRecord []byte
					published     bool
					putRecords    [][]byte
					putPaths      []string
				)
				if mode == "validate-expired-record" {
					currentRecord = expiredBytes
				}

				kuboSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v0/key/list":
						fmt.Fprintf(w, "%s %s\n", name.String(), keyName)
					case "/api/v0/name/get":
						if r.URL.Query().Get("offline") != "true" {
							http.Error(w, "expected offline=true", http.StatusBadRequest)
							return
						}
						mu.Lock()
						rec := append([]byte(nil), currentRecord...)
						hasPublished := published
						mu.Unlock()
						if !hasPublished && mode == "kubo-http-500-expired" {
							w.WriteHeader(http.StatusInternalServerError)
							_, _ = w.Write([]byte(`{"Message":"record is expired","Code":0,"Type":"error"}`))
							return
						}
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(rec)
					case "/api/v0/name/publish":
						target := r.URL.Query().Get("arg")
						parsedPath, err := boxopath.NewPath(target)
						if err != nil {
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						fresh, err := ipns.NewRecord(priv, parsedPath, startSeq+1, time.Now().Add(time.Hour), 5*time.Minute)
						if err != nil {
							http.Error(w, err.Error(), http.StatusInternalServerError)
							return
						}
						raw, err := ipns.MarshalRecord(fresh)
						if err != nil {
							http.Error(w, err.Error(), http.StatusInternalServerError)
							return
						}
						mu.Lock()
						currentRecord = raw
						published = true
						mu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]string{
							"Name":  name.String(),
							"Value": target,
						})
					default:
						http.NotFound(w, r)
					}
				}))
				defer kuboSrv.Close()

				publisherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPut {
						http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
						return
					}
					if got := r.Header.Get("Content-Type"); got != storage.IPNSRecordContentType {
						http.Error(w, "unexpected content-type: "+got, http.StatusUnsupportedMediaType)
						return
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					mu.Lock()
					putPaths = append(putPaths, r.URL.Path)
					putRecords = append(putRecords, body)
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				}))
				defer publisherSrv.Close()

				gotName, err := publishIPNSPointer(context.Background(), ipnsPointerJob{
					APIURL:     kuboSrv.URL,
					Key:        keyName,
					Path:       newPath,
					Lifetime:   time.Hour,
					TTL:        5 * time.Minute,
					Lane:       "OMM.fbs space-data-network-02/celestrak-gp",
					Publishers: []string{publisherSrv.URL},
				})
				if err != nil {
					t.Fatalf("publishIPNSPointer failed on %s: %v", mode, err)
				}
				if gotName != name.String() {
					t.Fatalf("got IPNS name %q, want %q", gotName, name.String())
				}

				mu.Lock()
				defer mu.Unlock()
				if len(putRecords) != 1 {
					t.Fatalf("delegated publisher received %d PUTs, want 1", len(putRecords))
				}
				if wantPath := "/routing/v1/ipns/" + name.String(); putPaths[0] != wantPath {
					t.Fatalf("delegated publisher path = %q, want %q", putPaths[0], wantPath)
				}
				rec, err := ipns.UnmarshalRecord(putRecords[0])
				if err != nil {
					t.Fatalf("unmarshal delegated record: %v", err)
				}
				if err := ipns.ValidateWithName(rec, name); err != nil {
					t.Fatalf("delegated record did not verify: %v", err)
				}
				val, err := rec.Value()
				if err != nil || val.String() != newPath {
					t.Fatalf("delegated record value = %q (err=%v), want %q", val.String(), err, newPath)
				}
				seq, err := rec.Sequence()
				if err != nil || seq != startSeq+1 {
					t.Fatalf("delegated record sequence = %d (err=%v), want %d", seq, err, startSeq+1)
				}
				eol, err := rec.Validity()
				if err != nil || !eol.After(time.Now()) {
					t.Fatalf("delegated record validity = %s (err=%v), want future", eol, err)
				}
			})
		}

		// Non-expiry Kubo errors must still surface rather than being silently treated as absent.
		errKubo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"Message":"datastore unavailable","Code":0,"Type":"error"}`))
		}))
		defer errKubo.Close()
		if _, held, err := storage.ReadLocalIPNSRecord(context.Background(), errKubo.URL, name.String()); err == nil || held {
			t.Fatalf("expected non-expiry Kubo error to surface, got held=%v err=%v", held, err)
		}
	})

	t.Run("real-kubo-expired-record", func(t *testing.T) {
		// Kubo's /api/v0/name/get RPC requires an online daemon even with
		// offline=true; --profile=test uses an empty bootstrap list so the
		// daemon stays completely local.
		kubo := startLiveKuboWithArgs(t)
		ctx := context.Background()
		ipnsName, err := storage.KuboKeyIPNSName(ctx, kubo.api, "self")
		if err != nil {
			t.Fatalf("KuboKeyIPNSName(self): %v", err)
		}
		parsedName, err := ipns.NameFromString(ipnsName)
		if err != nil {
			t.Fatalf("NameFromString(%q): %v", ipnsName, err)
		}

		// Seed Kubo's local datastore with a 1s-lifetime IPNS record and wait
		// until Kubo's /api/v0/name/get?offline=true actually rejects it with
		// HTTP 500 "record is expired" (reproducing host-02 #3487).
		const emptyDirPath = "/ipfs/QmUNLLsPACCz1vLxQVkXqqLX5R1X345qqfHbsf67hvA3Nn"
		if _, _, err := storage.PublishIPNSName(ctx, kubo.api, "self", emptyDirPath, time.Second, 0); err != nil {
			t.Fatalf("seed short-lived IPNS record: %v", err)
		}
		deadline := time.Now().Add(10 * time.Second)
		sawExpired := false
		for time.Now().Before(deadline) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, kubo.api+"/api/v0/name/get?arg="+url.QueryEscape(ipnsName)+"&offline=true", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusInternalServerError && strings.Contains(strings.ToLower(string(body)), "record is expired") {
				sawExpired = true
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		if !sawExpired {
			t.Fatal("real Kubo did not return HTTP 500 'record is expired' after 1s IPNS lifetime elapsed")
		}
		if _, held, err := storage.ReadLocalIPNSRecord(ctx, kubo.api, ipnsName); err != nil || held {
			t.Fatalf("ReadLocalIPNSRecord on expired Kubo record = (held=%v, err=%v), want (false, nil)", held, err)
		}

		var (
			mu         sync.Mutex
			putRecords [][]byte
		)
		publisherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut || r.URL.Path != "/routing/v1/ipns/"+ipnsName {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			putRecords = append(putRecords, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer publisherSrv.Close()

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
		_, signingKey, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		service := newPublicationServiceWithPinPolicy(t, store, &fakeDatasetUpdatePublisher{}, signingKey, hygienePeerID, "bafy-provider-epm", kubo.api, filepath.Join(dir, "dataset-publications"))
		service.SetPublicationPolicy(config.PublicationRetentionConfig{KeepSeries: 2},
			[]config.IPNSPointerConfig{{
				Schema:              "IQC.fbs",
				SourceName:          hygieneSource,
				Key:                 "self",
				Lifetime:            time.Hour,
				DelegatedPublishers: []string{publisherSrv.URL},
			}})

		const batch = "70cc968008101521f0f062a74bf83f9c7e72fcc3bcd8bc3ed84b97d12f4a29e4"
		if _, err := store.StoreBatchWithSourceTags("IQC.fbs", [][]byte{liveIQC(1, "2026-12-21T15:00:00Z")}, "module:sigmf", nil,
			storage.SourceTags{ProviderID: hygieneProvider, SourceName: hygieneSource, BatchID: batch, ContentKeyID: "public"}); err != nil {
			t.Fatal(err)
		}
		result, err := service.PublishDatasetUpdate(ctx, DatasetPublicationRequest{
			Schema: "IQC.fbs", ProviderID: hygieneProvider, SourceName: hygieneSource, BatchID: batch, MaxShardBytes: 512 << 10,
		})
		if err != nil {
			t.Fatalf("PublishDatasetUpdate: %v", err)
		}
		service.hygiene.ipns.wait()
		status, ok := service.hygiene.ipns.lastStatus("self")
		if !ok || status.Err != nil {
			t.Fatalf("IPNS publish after expired record failed: ok=%v status=%+v", ok, status)
		}

		wantPath := "/ipfs/" + result.ManifestCID
		mu.Lock()
		gotPuts := len(putRecords)
		var lastPut []byte
		if gotPuts > 0 {
			lastPut = append([]byte(nil), putRecords[gotPuts-1]...)
		}
		mu.Unlock()
		if gotPuts != 1 {
			t.Fatalf("delegated publisher received %d PUTs, want 1", gotPuts)
		}
		rec, err := ipns.UnmarshalRecord(lastPut)
		if err != nil {
			t.Fatalf("unmarshal live delegated record: %v", err)
		}
		if err := ipns.ValidateWithName(rec, parsedName); err != nil {
			t.Fatalf("live delegated record did not verify: %v", err)
		}
		val, err := rec.Value()
		if err != nil || val.String() != wantPath {
			t.Fatalf("live delegated record value = %q (err=%v), want %q", val.String(), err, wantPath)
		}
		seq, err := rec.Sequence()
		if err != nil || seq < 1 {
			t.Fatalf("live delegated record sequence = %d (err=%v), want >= 1", seq, err)
		}
		var resolved struct{ Path string }
		if err := json.Unmarshal(kubo.rpc(t, "name/resolve", url.Values{"arg": {"/ipns/" + status.Name}, "nocache": {"true"}}), &resolved); err != nil {
			t.Fatal(err)
		}
		if resolved.Path != wantPath {
			t.Fatalf("real Kubo /ipns/%s resolves to %s, want %s", status.Name, resolved.Path, wantPath)
		}
	})
}
