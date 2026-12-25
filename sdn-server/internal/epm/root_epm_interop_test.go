package epm

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
)

// The node half of the sdn-js E2E of a page's root EPM (root-epm.test.ts). For
// each peer ID on stdin it asks that peer for its EPM, says what it could read,
// and encrypts its own profile for that peer.
func TestRootEPMInteropHost(t *testing.T) {
	dir := os.Getenv("SDN_ROOT_EPM_INTEROP_DIR")
	if dir == "" {
		t.Skip("fixture started by sdn-js root-epm E2E")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(format4.FormatEnv, "5") // encrypted records need it
	key, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	must(err)
	h, err := libp2p.New(libp2p.Identity(key), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	must(err)
	defer h.Close()
	seed := make([]byte, 64)
	_, _ = rand.Read(seed)
	id, err := pqcrypto.DeriveIdentity(seed, 0)
	must(err)
	validator, err := sds.NewValidator(nil)
	must(err)
	store, err := storage.NewFlatSQLStore(filepath.Join(dir, "store"), validator)
	must(err)
	defer store.Close()
	store.SetRecordIdentity(func() (*pqcrypto.Identity, error) { return id.Clone(), nil })
	svc := NewService(nil, peers.NewRegistry(false, nil), h.ID(), "")
	svc.SetStore(store)
	svc.SetTransportKey(key)
	must(svc.SetPQIdentity(id))
	must(svc.Init())
	svc.RegisterProtocol(h)
	must(os.WriteFile(filepath.Join(dir, "addr"), []byte(h.Addrs()[0].String()+"/p2p/"+h.ID().String()), 0o644))

	out := json.NewEncoder(os.Stderr)
	for lines := bufio.NewScanner(os.Stdin); lines.Scan(); {
		var answer struct {
			Error, CID, DN, Email string
			Encrypted             bool
		}
		pid, err := peer.Decode(lines.Text())
		must(err)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if err := svc.RequestPeerEPM(ctx, h, pid); err != nil {
			answer.Error = err.Error()
		}
		cancel()
		if record := svc.PeerEPMBytes(pid); len(record) > 0 {
			answer.CID, _ = ComputeEPMCID(record)
			answer.Encrypted = IsSealedEPM(record)
			read := record
			if answer.Encrypted {
				open, err := store.OpenRecord(epmSchema, record)
				must(err)
				if open != nil {
					read = open
				}
			}
			view := sds.ReadEPM(read)
			answer.DN, answer.Email = string(view.DN()), string(view.EMAIL())
			reader, err := EncryptionKey(record)
			must(err)
			must(svc.ShareProfile(&Profile{DN: "SYNTHETIC-NODE"}, &Sharing{Readers: []Reader{{ID: pid.String(), Key: reader}}}))
		}
		must(out.Encode(answer))
	}
}
