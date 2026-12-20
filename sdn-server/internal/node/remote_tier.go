package node

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/credstore"
	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// remoteTierCredsTTL is how long a revealed credential is reused before the
// credential store is read again (a credential stored while the node runs is
// picked up within it).
const remoteTierCredsTTL = time.Minute

// openRemoteTier builds the remote tier storage.remote describes (stack
// #3224). Its credentials come only from the node's credential store, by
// lane id; they are never read from a file and never logged. A lane with no
// credential yet does not stop the node: the tier answers as an unreachable
// store until one is stored (PUT /api/v1/admin/credentials/<lane>).
func (n *Node) openRemoteTier(rc *config.RemoteStorageConfig, privKey crypto.PrivKey) (*remotepages.Manager, error) {
	if err := credstore.ValidateLaneID(rc.CredentialLane); err != nil {
		return nil, fmt.Errorf("credential_lane: %w", err)
	}
	pid, err := peer.IDFromPrivateKey(privKey)
	if err != nil {
		return nil, err
	}
	raw, err := privKey.Raw()
	if err != nil {
		return nil, err
	}
	store, err := credstore.OpenStore(n.config.Storage.Path, n.config, raw)
	if err != nil {
		return nil, fmt.Errorf("open the credential store: %w", err)
	}
	lane := rc.CredentialLane
	var mu sync.Mutex
	var cached remotepages.Credentials
	var cachedAt time.Time
	creds := func() (remotepages.Credentials, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached.AccessKeyID != "" && time.Since(cachedAt) < remoteTierCredsTTL {
			return cached, nil
		}
		c, err := store.Reveal(lane)
		if errors.Is(err, credstore.ErrNotConfigured) {
			return remotepages.Credentials{}, fmt.Errorf("credential lane %s holds no credential", lane)
		}
		if err != nil {
			return remotepages.Credentials{}, fmt.Errorf("credential lane %s is unreadable", lane)
		}
		cached = remotepages.Credentials{AccessKeyID: c.Username, Secret: remotepages.Secret(c.Secret.Reveal())}
		cachedAt = time.Now()
		return cached, nil
	}
	dur := func(v string, def time.Duration) time.Duration {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		return def
	}
	return remotepages.New(remotepages.Config{
		Endpoint: rc.Endpoint, Region: rc.Region, Bucket: rc.Bucket, Prefix: rc.Prefix,
		Credentials: creds, NodeID: pid.String(), Lanes: rc.Lanes,
		ChunkBytes: rc.ChunkBytes, CacheBytes: rc.CacheBytes, MaxUnreplicatedBytes: rc.MaxUnreplicatedBytes,
		FetchWait:   dur(rc.FetchWait, 10*time.Second),
		UploadEvery: dur(rc.UploadEvery, 2*time.Second),
		WriteHold:   dur(rc.WriteHold, 10*time.Minute),
		StateDir:    filepath.Join(n.config.Storage.Path, storage.RemoteTierStateDir),
		Logf:        log.Infof,
	})
}
