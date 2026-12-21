package kubo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ipfs/boxo/blockservice"
	offline "github.com/ipfs/boxo/exchange/offline"
	"github.com/ipfs/boxo/files"
	"github.com/ipfs/boxo/ipld/merkledag"
	unixfile "github.com/ipfs/boxo/ipld/unixfs/file"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
)

// contentWait bounds one local read of the repository: it never waits on the
// network, so a slow answer is a slow disk.
const (
	contentWait         = 30 * time.Second
	heldCacheTTL        = 5 * time.Minute
	heldCacheMaxEntries = 16384
)

type heldCacheEntry struct {
	size      int64
	checkedAt time.Time
}

// invalidateHeldCache clears cached Held entries and advances heldGen so an
// in-flight walk racing with Kubo GC cannot populate stale entries.
func (n *Node) invalidateHeldCache() {
	n.heldGen.Add(1)
	n.heldMu.Lock()
	clear(n.heldCache)
	n.heldMu.Unlock()
}

// offlineDAG is the repository's DAG with no exchange: a block that is not
// local is an error, never a fetch.
func (n *Node) offlineDAG() ipld.DAGService {
	bs := n.ipfs.Blockstore
	return merkledag.NewDAGService(blockservice.New(bs, offline.Exchange(bs)))
}

// localFile opens the UnixFS file (or raw block) of c from the repository
// alone.
func (n *Node) localFile(ctx context.Context, c cid.Cid) (files.File, error) {
	dag := n.offlineDAG()
	root, err := dag.Get(ctx, c)
	if err != nil {
		return nil, err
	}
	node, err := unixfile.NewUnixfsFile(ctx, dag, root)
	if err != nil {
		return nil, err
	}
	file, ok := node.(files.File)
	if !ok {
		node.Close()
		return nil, fmt.Errorf("%s is not a file", c)
	}
	return file, nil
}

// Held reports whether the repository holds every block of the DAG of
// cidText, without asking the network, and the byte size of its content (a
// UnixFS file, or a raw block's bytes).
func (n *Node) Held(cidText string) (int64, bool) {
	if n == nil || n.ipfs == nil || n.ipfs.Blockstore == nil {
		return 0, false
	}
	c, err := cid.Decode(cidText)
	if err != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), contentWait)
	defer cancel()
	bs := n.ipfs.Blockstore

	now := time.Now()
	n.heldMu.RLock()
	entry, cached := n.heldCache[cidText]
	n.heldMu.RUnlock()
	if cached && now.Sub(entry.checkedAt) < heldCacheTTL {
		has, err := bs.Has(ctx, c)
		if err == nil && has {
			return entry.size, true
		}
		n.heldMu.Lock()
		delete(n.heldCache, cidText)
		n.heldMu.Unlock()
		return 0, false
	}

	gen := n.heldGen.Load()
	size, ok := n.heldUncached(ctx, c)
	if !ok {
		return 0, false
	}
	if n.heldGen.Load() == gen {
		n.heldMu.Lock()
		if n.heldGen.Load() == gen {
			if n.heldCache == nil {
				n.heldCache = make(map[string]heldCacheEntry)
			}
			if len(n.heldCache) >= heldCacheMaxEntries {
				for k, v := range n.heldCache {
					if now.Sub(v.checkedAt) >= heldCacheTTL {
						delete(n.heldCache, k)
					}
				}
				if len(n.heldCache) >= heldCacheMaxEntries {
					clear(n.heldCache)
				}
			}
			n.heldCache[cidText] = heldCacheEntry{size: size, checkedAt: now}
		}
		n.heldMu.Unlock()
	}
	return size, true
}

// heldUncached verifies every block of c's DAG is in the local blockstore
// without asking the network and without reading raw leaf block payloads:
// raw leaves (cid.Raw) carry no links, so Blockstore.Has / GetSize checks
// them via metadata alone instead of streaming multi-MB shard bodies off disk.
func (n *Node) heldUncached(ctx context.Context, c cid.Cid) (int64, bool) {
	bs := n.ipfs.Blockstore
	if c.Type() == cid.Raw {
		size, err := bs.GetSize(ctx, c)
		if err != nil || size < 0 {
			return 0, false
		}
		return int64(size), true
	}
	dag := n.offlineDAG()
	root, err := dag.Get(ctx, c)
	if err != nil {
		return 0, false
	}
	uf, err := unixfile.NewUnixfsFile(ctx, dag, root)
	if err != nil {
		return 0, false
	}
	file, ok := uf.(files.File)
	if !ok {
		uf.Close()
		return 0, false
	}
	size, err := file.Size()
	file.Close()
	if err != nil || size < 0 {
		return 0, false
	}

	seen := map[cid.Cid]struct{}{c: {}}
	queue := make([]cid.Cid, 0, len(root.Links()))
	for _, link := range root.Links() {
		if _, dup := seen[link.Cid]; !dup {
			seen[link.Cid] = struct{}{}
			queue = append(queue, link.Cid)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.Type() == cid.Raw {
			has, err := bs.Has(ctx, cur)
			if err != nil || !has {
				return 0, false
			}
			continue
		}
		nd, err := dag.Get(ctx, cur)
		if err != nil {
			return 0, false
		}
		for _, link := range nd.Links() {
			if _, dup := seen[link.Cid]; !dup {
				seen[link.Cid] = struct{}{}
				queue = append(queue, link.Cid)
			}
		}
	}
	return size, true
}

// Open reads the content of cidText from the repository alone. The returned
// reader seeks within the content.
func (n *Node) Open(cidText string) (io.ReadSeekCloser, int64, error) {
	c, err := cid.Decode(cidText)
	if err != nil {
		return nil, 0, err
	}
	file, err := n.localFile(context.Background(), c)
	if err != nil {
		return nil, 0, err
	}
	size, err := file.Size()
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	if size < 0 {
		file.Close()
		return nil, 0, errors.New("content of unknown size")
	}
	seeker, ok := file.(io.ReadSeekCloser)
	if !ok {
		file.Close()
		return nil, 0, fmt.Errorf("content of %s does not seek", c)
	}
	return seeker, size, nil
}
