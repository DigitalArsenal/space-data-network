package kubo

// S3/R2-backed Kubo blockstore datastore with bounded local LRU disk cache
// (stack #3225, #3190).
//
// Design:
//   - Wraps the fsrepo's repo.Datastore at the identityRepo seam, routing ONLY
//     /blocks/... keys to the S3-compatible object store (Cloudflare R2) via
//     internal/remotepages.Client (pure Go SigV4 over net/http, zero third-party
//     AWS SDK dependency).
//   - All Kubo metadata (/pins, /local, /provider, /d, /q, etc.) stays on the
//     local fsrepo datastore untouched.
//   - Newly Put blocks are written through to R2 and cached locally under
//     <repoPath>/r2-block-cache up to CacheBytes (LRU eviction removes local
//     cache files only, never R2 objects).
//   - Reads check local LRU cache -> pre-migration local flatfs fallback -> R2
//     GET (populating the local LRU cache on hit).
//   - Kubo GC enumerates /blocks via Query (merging local flatfs and R2 object
//     keys) and deletes unreferenced blocks from local cache, local flatfs, and
//     R2 cleanly.
//   - Seed / Verify / Cutover / Rollback actions allow safe, reversible
//     migration of pre-existing local flatfs blocks to and from R2.

import (
	"container/list"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ds "github.com/ipfs/go-datastore"
	dsq "github.com/ipfs/go-datastore/query"
	"github.com/ipfs/kubo/repo"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
)

const (
	// DefaultKuboRemoteCacheBytes is the default bounded local disk cache size
	// for R2-backed Kubo blocks (2 GiB).
	DefaultKuboRemoteCacheBytes int64 = 2 << 30
	// DefaultKuboRemoteTimeout bounds individual R2 block requests.
	DefaultKuboRemoteTimeout = 30 * time.Second
	kuboBlocksCacheDirName   = "r2-block-cache"
)

var kuboBlocksPrefix = ds.NewKey("blocks")

// RemoteBlocksConfig configures the optional S3/R2 blockstore tier for Kubo.
type RemoteBlocksConfig struct {
	Endpoint    string
	Region      string
	Bucket      string
	Prefix      string
	Credentials func() (remotepages.Credentials, error)
	CacheBytes  int64
	Timeout     time.Duration
	HTTPClient  *http.Client
	Logf        func(format string, args ...any)
}

// RemoteBlocksStatus is a snapshot of the R2-backed Kubo blockstore state.
type RemoteBlocksStatus struct {
	Bucket            string
	Prefix            string
	CacheBytes        int64
	CacheBudgetBytes  int64
	CacheEntries      int64
	CacheHits         int64
	CacheMisses       int64
	CacheEvictions    int64
	LocalFallbackHits int64
	RemotePuts        int64
	RemotePutBytes    int64
	RemoteGets        int64
	RemoteGetBytes    int64
	RemoteHeads       int64
	RemoteDeletes     int64
	RemoteLists       int64
	RemoteFailures    int64
	LastError         string
	LastErrorAge      time.Duration
}

// RemoteBlocksReport describes the outcome of a kubo-tier operator action.
type RemoteBlocksReport struct {
	Action        string
	Blocks        int64
	Uploaded      int64
	AlreadyRemote int64
	Downloaded    int64
	DrainedLocal  int64
	Mismatches    int64
	Bytes         int64
	Detail        string
}

// R2BlockStore wraps an fsrepo repo.Datastore, offloading /blocks/... to R2
// while keeping all other Kubo namespaces local.
type R2BlockStore struct {
	local  repo.Datastore
	client *remotepages.Client
	prefix string // normalized "<prefix>/blocks" without leading/trailing slash
	cache  *r2BlockCache
	logf   func(format string, args ...any)

	cacheHits         atomic.Int64
	cacheMisses       atomic.Int64
	localFallbackHits atomic.Int64

	errMu     sync.Mutex
	lastErr   string
	lastErrAt time.Time
}

var _ repo.Datastore = (*R2BlockStore)(nil)

func newR2BlockStore(local repo.Datastore, repoPath string, cfg RemoteBlocksConfig) (*R2BlockStore, error) {
	if local == nil {
		return nil, errors.New("kubo r2 blockstore: local datastore is required")
	}
	if strings.TrimSpace(cfg.Endpoint) == "" || strings.TrimSpace(cfg.Bucket) == "" {
		return nil, errors.New("kubo r2 blockstore: endpoint and bucket are required")
	}
	if cfg.Credentials == nil {
		return nil, errors.New("kubo r2 blockstore: credentials callback is required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "auto"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultKuboRemoteTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}
	cacheBytes := cfg.CacheBytes
	if cacheBytes == 0 {
		cacheBytes = DefaultKuboRemoteCacheBytes
	}
	if cacheBytes < 0 {
		return nil, fmt.Errorf("kubo r2 blockstore: cache_bytes must be >= 0, got %d", cacheBytes)
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	rawPrefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	blocksPrefix := "blocks"
	if rawPrefix != "" {
		blocksPrefix = rawPrefix + "/blocks"
	}

	cacheDir := filepath.Join(repoPath, kuboBlocksCacheDirName)
	cache, err := openR2BlockCache(cacheDir, cacheBytes)
	if err != nil {
		return nil, fmt.Errorf("kubo r2 blockstore: open local cache: %w", err)
	}

	client := &remotepages.Client{
		Endpoint: strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/"),
		Region:   region,
		Bucket:   strings.TrimSpace(cfg.Bucket),
		Creds:    cfg.Credentials,
		HTTP:     hc,
	}

	return &R2BlockStore{
		local:  local,
		client: client,
		prefix: blocksPrefix,
		cache:  cache,
		logf:   logf,
	}, nil
}

func (s *R2BlockStore) isBlockKey(k ds.Key) bool {
	return kuboBlocksPrefix.IsAncestorOf(k)
}

func (s *R2BlockStore) blockName(k ds.Key) string {
	return strings.TrimPrefix(k.String(), "/blocks/")
}

// objectKey maps /blocks/<name> to <prefix>/<shard>/<name>, where shard is the
// last 2 characters of <name> (matching flatfs/s3ds partition dispersion).
func (s *R2BlockStore) objectKey(blockName string) string {
	shard := "00"
	if len(blockName) >= 2 {
		shard = blockName[len(blockName)-2:]
	}
	return s.prefix + "/" + shard + "/" + blockName
}

func (s *R2BlockStore) objectKeyToDSKey(objKey string) (ds.Key, bool) {
	pfx := s.prefix + "/"
	if !strings.HasPrefix(objKey, pfx) {
		return ds.Key{}, false
	}
	rest := strings.TrimPrefix(objKey, pfx)
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash+1 >= len(rest) {
		return ds.Key{}, false
	}
	blockName := rest[slash+1:]
	if blockName == "" || strings.Contains(blockName, "/") {
		return ds.Key{}, false
	}
	return ds.NewKey("/blocks/" + blockName), true
}

func (s *R2BlockStore) recordError(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	s.lastErr = err.Error()
	s.lastErrAt = time.Now()
	s.errMu.Unlock()
}

// CacheResidentBytes returns the number of bytes currently held in the bounded
// local block cache on disk.
func (s *R2BlockStore) CacheResidentBytes() uint64 {
	if s == nil || s.cache == nil {
		return 0
	}
	n := s.cache.ResidentBytes()
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// Status returns a snapshot of cache and R2 blockstore counters.
func (s *R2BlockStore) Status() RemoteBlocksStatus {
	if s == nil {
		return RemoteBlocksStatus{}
	}
	cacheBytes, cacheEntries, cacheEvictions := s.cache.Stats()
	s.errMu.Lock()
	lastErr := s.lastErr
	var lastErrAge time.Duration
	if !s.lastErrAt.IsZero() {
		lastErrAge = time.Since(s.lastErrAt)
	}
	s.errMu.Unlock()
	return RemoteBlocksStatus{
		Bucket:            s.client.Bucket,
		Prefix:            s.prefix,
		CacheBytes:        cacheBytes,
		CacheBudgetBytes:  s.cache.maxBytes,
		CacheEntries:      cacheEntries,
		CacheHits:         s.cacheHits.Load(),
		CacheMisses:       s.cacheMisses.Load(),
		CacheEvictions:    cacheEvictions,
		LocalFallbackHits: s.localFallbackHits.Load(),
		RemotePuts:        s.client.Stats.Puts.Load(),
		RemotePutBytes:    s.client.Stats.PutBytes.Load(),
		RemoteGets:        s.client.Stats.Gets.Load(),
		RemoteGetBytes:    s.client.Stats.GetBytes.Load(),
		RemoteHeads:       s.client.Stats.Heads.Load(),
		RemoteDeletes:     s.client.Stats.Deletes.Load(),
		RemoteLists:       s.client.Stats.Lists.Load(),
		RemoteFailures:    s.client.Stats.Failures.Load(),
		LastError:         lastErr,
		LastErrorAge:      lastErrAge,
	}
}

func (s *R2BlockStore) Put(ctx context.Context, key ds.Key, value []byte) error {
	if !s.isBlockKey(key) {
		return s.local.Put(ctx, key, value)
	}
	name := s.blockName(key)
	objKey := s.objectKey(name)
	if _, err := s.client.Put(ctx, objKey, value, remotepages.Cond{}); err != nil {
		s.recordError(err)
		return fmt.Errorf("kubo r2 put %s: %w", key, err)
	}
	_ = s.cache.Put(name, value)
	return nil
}

func (s *R2BlockStore) Get(ctx context.Context, key ds.Key) ([]byte, error) {
	if !s.isBlockKey(key) {
		return s.local.Get(ctx, key)
	}
	name := s.blockName(key)
	if data, ok := s.cache.Get(name); ok {
		s.cacheHits.Add(1)
		return data, nil
	}
	if data, err := s.local.Get(ctx, key); err == nil {
		s.localFallbackHits.Add(1)
		return data, nil
	} else if !errors.Is(err, ds.ErrNotFound) {
		return nil, err
	}
	s.cacheMisses.Add(1)
	data, _, err := s.client.Get(ctx, s.objectKey(name), 0, -1)
	if err != nil {
		if errors.Is(err, remotepages.ErrNotFound) {
			return nil, ds.ErrNotFound
		}
		s.recordError(err)
		return nil, fmt.Errorf("kubo r2 get %s: %w", key, err)
	}
	_ = s.cache.Put(name, data)
	return data, nil
}

func (s *R2BlockStore) Has(ctx context.Context, key ds.Key) (bool, error) {
	if !s.isBlockKey(key) {
		return s.local.Has(ctx, key)
	}
	name := s.blockName(key)
	if s.cache.Has(name) {
		return true, nil
	}
	if has, err := s.local.Has(ctx, key); err == nil && has {
		return true, nil
	} else if err != nil {
		return false, err
	}
	_, _, err := s.client.Head(ctx, s.objectKey(name))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, remotepages.ErrNotFound) {
		return false, nil
	}
	s.recordError(err)
	return false, fmt.Errorf("kubo r2 has %s: %w", key, err)
}

func (s *R2BlockStore) GetSize(ctx context.Context, key ds.Key) (int, error) {
	if !s.isBlockKey(key) {
		return s.local.GetSize(ctx, key)
	}
	name := s.blockName(key)
	if sz, ok := s.cache.Size(name); ok {
		return int(sz), nil
	}
	if sz, err := s.local.GetSize(ctx, key); err == nil {
		return sz, nil
	} else if !errors.Is(err, ds.ErrNotFound) {
		return -1, err
	}
	sz, _, err := s.client.Head(ctx, s.objectKey(name))
	if err == nil {
		return int(sz), nil
	}
	if errors.Is(err, remotepages.ErrNotFound) {
		return -1, ds.ErrNotFound
	}
	s.recordError(err)
	return -1, fmt.Errorf("kubo r2 getsize %s: %w", key, err)
}

func (s *R2BlockStore) Delete(ctx context.Context, key ds.Key) error {
	if !s.isBlockKey(key) {
		return s.local.Delete(ctx, key)
	}
	name := s.blockName(key)
	s.cache.Delete(name)
	if err := s.local.Delete(ctx, key); err != nil && !errors.Is(err, ds.ErrNotFound) {
		return err
	}
	if err := s.client.Delete(ctx, s.objectKey(name)); err != nil {
		s.recordError(err)
		return fmt.Errorf("kubo r2 delete %s: %w", key, err)
	}
	return nil
}

func (s *R2BlockStore) Sync(ctx context.Context, prefix ds.Key) error {
	return s.local.Sync(ctx, prefix)
}

func (s *R2BlockStore) Close() error {
	return s.local.Close()
}

func (s *R2BlockStore) Query(ctx context.Context, q dsq.Query) (dsq.Results, error) {
	qKey := ds.NewKey(q.Prefix)
	touchesBlocks := qKey == ds.NewKey("/") || qKey == kuboBlocksPrefix || kuboBlocksPrefix.IsAncestorOf(qKey)
	if !touchesBlocks {
		return s.local.Query(ctx, q)
	}

	// Query local datastore first (covering non-block keys on root queries plus
	// any pre-migration local flatfs blocks).
	localRes, err := s.local.Query(ctx, dsq.Query{
		Prefix:            q.Prefix,
		KeysOnly:          q.KeysOnly,
		ReturnsSizes:      q.ReturnsSizes,
		ReturnExpirations: q.ReturnExpirations,
	})
	if err != nil {
		return nil, err
	}
	localEntries, err := localRes.Rest()
	_ = localRes.Close()
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{}, len(localEntries))
	entries := make([]dsq.Entry, 0, len(localEntries))
	for _, e := range localEntries {
		seen[e.Key] = struct{}{}
		entries = append(entries, e)
	}

	// Merge remote blocks from R2.
	objs, err := s.client.List(ctx, s.prefix+"/")
	if err != nil {
		s.recordError(err)
		return nil, fmt.Errorf("kubo r2 query %q: %w", q.Prefix, err)
	}
	for _, obj := range objs {
		k, ok := s.objectKeyToDSKey(obj.Key)
		if !ok {
			continue
		}
		ks := k.String()
		if q.Prefix != "" && !strings.HasPrefix(ks, q.Prefix) {
			continue
		}
		if _, dup := seen[ks]; dup {
			continue
		}
		seen[ks] = struct{}{}
		entry := dsq.Entry{Key: ks, Size: int(obj.Size)}
		if !q.KeysOnly {
			val, err := s.Get(ctx, k)
			if err != nil {
				if errors.Is(err, ds.ErrNotFound) {
					continue
				}
				return nil, err
			}
			entry.Value = val
			entry.Size = len(val)
		}
		entries = append(entries, entry)
	}

	raw := dsq.ResultsWithEntries(q, entries)
	return dsq.NaiveQueryApply(q, raw), nil
}

func (s *R2BlockStore) Batch(ctx context.Context) (ds.Batch, error) {
	lb, err := s.local.Batch(ctx)
	if err != nil {
		return nil, err
	}
	return &r2BlockBatch{store: s, local: lb}, nil
}

type r2BatchOp struct {
	key    ds.Key
	value  []byte
	delete bool
}

type r2BlockBatch struct {
	store *R2BlockStore
	local ds.Batch
	ops   []r2BatchOp
}

func (b *r2BlockBatch) Put(ctx context.Context, key ds.Key, value []byte) error {
	if !b.store.isBlockKey(key) {
		return b.local.Put(ctx, key, value)
	}
	cp := append([]byte(nil), value...)
	b.ops = append(b.ops, r2BatchOp{key: key, value: cp})
	return nil
}

func (b *r2BlockBatch) Delete(ctx context.Context, key ds.Key) error {
	if !b.store.isBlockKey(key) {
		return b.local.Delete(ctx, key)
	}
	b.ops = append(b.ops, r2BatchOp{key: key, delete: true})
	return nil
}

func (b *r2BlockBatch) Commit(ctx context.Context) error {
	for _, op := range b.ops {
		if op.delete {
			if err := b.store.Delete(ctx, op.key); err != nil {
				return err
			}
		} else {
			if err := b.store.Put(ctx, op.key, op.value); err != nil {
				return err
			}
		}
	}
	return b.local.Commit(ctx)
}

// ---- Operator migration actions (kubo-tier seed|verify|cutover|rollback) ----

// Seed uploads every block currently held in local flatfs that is not already
// present in R2. Local flatfs copies are left untouched until Cutover.
func (s *R2BlockStore) Seed(ctx context.Context) (RemoteBlocksReport, error) {
	rep := RemoteBlocksReport{Action: "seed"}
	res, err := s.local.Query(ctx, dsq.Query{Prefix: kuboBlocksPrefix.String(), KeysOnly: true})
	if err != nil {
		return rep, fmt.Errorf("list local blocks: %w", err)
	}
	entries, err := res.Rest()
	_ = res.Close()
	if err != nil {
		return rep, fmt.Errorf("read local blocks: %w", err)
	}
	for _, e := range entries {
		k := ds.NewKey(e.Key)
		if !s.isBlockKey(k) {
			continue
		}
		rep.Blocks++
		name := s.blockName(k)
		objKey := s.objectKey(name)
		if sz, _, err := s.client.Head(ctx, objKey); err == nil && sz >= 0 {
			rep.AlreadyRemote++
			rep.Bytes += sz
			continue
		} else if err != nil && !errors.Is(err, remotepages.ErrNotFound) {
			s.recordError(err)
			return rep, fmt.Errorf("head %s: %w", objKey, err)
		}
		data, err := s.local.Get(ctx, k)
		if err != nil {
			if errors.Is(err, ds.ErrNotFound) {
				continue
			}
			return rep, fmt.Errorf("read local block %s: %w", k, err)
		}
		if _, err := s.client.Put(ctx, objKey, data, remotepages.Cond{}); err != nil {
			s.recordError(err)
			return rep, fmt.Errorf("upload block %s: %w", k, err)
		}
		rep.Uploaded++
		rep.Bytes += int64(len(data))
	}
	rep.Detail = fmt.Sprintf("seeded %d local blocks (%d uploaded, %d already remote)", rep.Blocks, rep.Uploaded, rep.AlreadyRemote)
	return rep, nil
}

// Verify checks that every local flatfs block exists in R2 with identical byte
// length and that R2 is reachable for listing.
func (s *R2BlockStore) Verify(ctx context.Context) (RemoteBlocksReport, error) {
	rep := RemoteBlocksReport{Action: "verify"}
	objs, err := s.client.List(ctx, s.prefix+"/")
	if err != nil {
		s.recordError(err)
		return rep, fmt.Errorf("list remote blocks: %w", err)
	}
	remoteSizes := make(map[string]int64, len(objs))
	for _, o := range objs {
		if k, ok := s.objectKeyToDSKey(o.Key); ok {
			remoteSizes[k.String()] = o.Size
			rep.Bytes += o.Size
		}
	}
	rep.AlreadyRemote = int64(len(remoteSizes))

	res, err := s.local.Query(ctx, dsq.Query{Prefix: kuboBlocksPrefix.String(), KeysOnly: true, ReturnsSizes: true})
	if err != nil {
		return rep, fmt.Errorf("list local blocks: %w", err)
	}
	entries, err := res.Rest()
	_ = res.Close()
	if err != nil {
		return rep, fmt.Errorf("read local blocks: %w", err)
	}
	for _, e := range entries {
		k := ds.NewKey(e.Key)
		if !s.isBlockKey(k) {
			continue
		}
		rep.Blocks++
		localSize, err := s.local.GetSize(ctx, k)
		if err != nil {
			if errors.Is(err, ds.ErrNotFound) {
				continue
			}
			return rep, fmt.Errorf("size local block %s: %w", k, err)
		}
		rsz, ok := remoteSizes[k.String()]
		if !ok || rsz != int64(localSize) {
			rep.Mismatches++
		}
	}
	if rep.Mismatches > 0 {
		rep.Detail = fmt.Sprintf("%d local block(s) missing or size-mismatched in R2", rep.Mismatches)
		return rep, errors.New(rep.Detail)
	}
	rep.Detail = fmt.Sprintf("verified %d local and %d remote blocks", rep.Blocks, rep.AlreadyRemote)
	return rep, nil
}

// Cutover seeds any unuploaded local flatfs blocks to R2, verifies each local
// block exists in R2 with the exact same byte length, and then deletes the
// duplicate local flatfs copies to reclaim local disk space.
func (s *R2BlockStore) Cutover(ctx context.Context) (RemoteBlocksReport, error) {
	seedRep, err := s.Seed(ctx)
	if err != nil {
		seedRep.Action = "cutover"
		return seedRep, err
	}
	rep := RemoteBlocksReport{
		Action:        "cutover",
		Blocks:        seedRep.Blocks,
		Uploaded:      seedRep.Uploaded,
		AlreadyRemote: seedRep.AlreadyRemote,
	}
	res, err := s.local.Query(ctx, dsq.Query{Prefix: kuboBlocksPrefix.String(), KeysOnly: true})
	if err != nil {
		return rep, fmt.Errorf("list local blocks for cutover: %w", err)
	}
	entries, err := res.Rest()
	_ = res.Close()
	if err != nil {
		return rep, fmt.Errorf("read local blocks for cutover: %w", err)
	}
	for _, e := range entries {
		k := ds.NewKey(e.Key)
		if !s.isBlockKey(k) {
			continue
		}
		localSize, err := s.local.GetSize(ctx, k)
		if err != nil {
			if errors.Is(err, ds.ErrNotFound) {
				continue
			}
			return rep, fmt.Errorf("stat local block %s: %w", k, err)
		}
		name := s.blockName(k)
		remoteSize, _, err := s.client.Head(ctx, s.objectKey(name))
		if err != nil || remoteSize != int64(localSize) {
			rep.Mismatches++
			continue
		}
		if err := s.local.Delete(ctx, k); err != nil && !errors.Is(err, ds.ErrNotFound) {
			return rep, fmt.Errorf("delete migrated local block %s: %w", k, err)
		}
		rep.DrainedLocal++
		rep.Bytes += remoteSize
	}
	if rep.Mismatches > 0 {
		rep.Detail = fmt.Sprintf("cutover left %d unverified local block(s)", rep.Mismatches)
		return rep, errors.New(rep.Detail)
	}
	rep.Detail = fmt.Sprintf("cutover complete: %d uploaded, %d local flatfs blocks drained (%d bytes reclaimed)", rep.Uploaded, rep.DrainedLocal, rep.Bytes)
	return rep, nil
}

// Rollback copies every remote block in R2 back into local flatfs so
// storage.kubo_remote can be safely removed without data loss.
func (s *R2BlockStore) Rollback(ctx context.Context) (RemoteBlocksReport, error) {
	rep := RemoteBlocksReport{Action: "rollback"}
	objs, err := s.client.List(ctx, s.prefix+"/")
	if err != nil {
		s.recordError(err)
		return rep, fmt.Errorf("list remote blocks for rollback: %w", err)
	}
	for _, o := range objs {
		k, ok := s.objectKeyToDSKey(o.Key)
		if !ok {
			continue
		}
		rep.Blocks++
		if has, err := s.local.Has(ctx, k); err == nil && has {
			continue
		}
		data, _, err := s.client.Get(ctx, o.Key, 0, -1)
		if err != nil {
			if errors.Is(err, remotepages.ErrNotFound) {
				continue
			}
			s.recordError(err)
			return rep, fmt.Errorf("fetch remote block %s: %w", k, err)
		}
		if err := s.local.Put(ctx, k, data); err != nil {
			return rep, fmt.Errorf("restore local block %s: %w", k, err)
		}
		rep.Downloaded++
		rep.Bytes += int64(len(data))
	}
	rep.Detail = fmt.Sprintf("rollback complete: %d remote blocks inspected, %d restored locally (%d bytes)", rep.Blocks, rep.Downloaded, rep.Bytes)
	return rep, nil
}

// ---- Bounded local disk LRU cache -------------------------------------------

type r2CacheEntry struct {
	key  string
	path string
	size int64
}

type r2BlockCache struct {
	dir      string
	maxBytes int64

	mu        sync.Mutex
	order     *list.List // front = MRU, back = LRU
	byKey     map[string]*list.Element
	resident  int64
	evictions int64
}

func openR2BlockCache(dir string, maxBytes int64) (*r2BlockCache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c := &r2BlockCache{
		dir:      dir,
		maxBytes: maxBytes,
		order:    list.New(),
		byKey:    make(map[string]*list.Element),
	}
	type diskEntry struct {
		key   string
		path  string
		size  int64
		mtime time.Time
	}
	var existing []diskEntry
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".blk") {
			return nil
		}
		rawHex := strings.TrimSuffix(d.Name(), ".blk")
		decoded, decErr := hex.DecodeString(rawHex)
		if decErr != nil || len(decoded) == 0 {
			_ = os.Remove(p)
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		existing = append(existing, diskEntry{
			key:   string(decoded),
			path:  p,
			size:  info.Size(),
			mtime: info.ModTime(),
		})
		return nil
	})
	// Oldest mtime pushed first so newest ends up at front (MRU).
	sort.Slice(existing, func(i, j int) bool { return existing[i].mtime.Before(existing[j].mtime) })
	for _, e := range existing {
		elem := c.order.PushFront(&r2CacheEntry{key: e.key, path: e.path, size: e.size})
		c.byKey[e.key] = elem
		c.resident += e.size
	}
	c.evictLocked()
	return c, nil
}

func (c *r2BlockCache) filePath(key string) string {
	encoded := hex.EncodeToString([]byte(key))
	shard := "00"
	if len(encoded) >= 2 {
		shard = encoded[:2]
	}
	return filepath.Join(c.dir, shard, encoded+".blk")
}

func (c *r2BlockCache) ResidentBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resident
}

func (c *r2BlockCache) Stats() (residentBytes, entries, evictions int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resident, int64(len(c.byKey)), c.evictions
}

func (c *r2BlockCache) Has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.byKey[key]
	if !ok {
		return false
	}
	entry := elem.Value.(*r2CacheEntry)
	if _, err := os.Stat(entry.path); err != nil {
		c.removeElemLocked(elem, false)
		return false
	}
	c.order.MoveToFront(elem)
	return true
}

func (c *r2BlockCache) Size(key string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.byKey[key]
	if !ok {
		return 0, false
	}
	entry := elem.Value.(*r2CacheEntry)
	if _, err := os.Stat(entry.path); err != nil {
		c.removeElemLocked(elem, false)
		return 0, false
	}
	c.order.MoveToFront(elem)
	return entry.size, true
}

func (c *r2BlockCache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	elem, ok := c.byKey[key]
	if !ok {
		c.mu.Unlock()
		return nil, false
	}
	entry := elem.Value.(*r2CacheEntry)
	path := entry.path
	c.order.MoveToFront(elem)
	c.mu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		c.mu.Lock()
		if cur, still := c.byKey[key]; still && cur == elem {
			c.removeElemLocked(cur, false)
		}
		c.mu.Unlock()
		return nil, false
	}
	return data, true
}

func (c *r2BlockCache) Put(key string, value []byte) error {
	sz := int64(len(value))
	if c.maxBytes <= 0 || sz > c.maxBytes {
		return nil
	}
	dst := c.filePath(key)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".blk-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(value); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.byKey[key]; ok {
		entry := elem.Value.(*r2CacheEntry)
		c.resident -= entry.size
		entry.size = sz
		entry.path = dst
		c.resident += sz
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&r2CacheEntry{key: key, path: dst, size: sz})
		c.byKey[key] = elem
		c.resident += sz
	}
	c.evictLocked()
	return nil
}

func (c *r2BlockCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.byKey[key]; ok {
		c.removeElemLocked(elem, true)
	}
}

func (c *r2BlockCache) evictLocked() {
	for c.resident > c.maxBytes && c.order.Len() > 0 {
		back := c.order.Back()
		c.removeElemLocked(back, true)
		c.evictions++
	}
}

func (c *r2BlockCache) removeElemLocked(elem *list.Element, unlink bool) {
	entry := elem.Value.(*r2CacheEntry)
	c.order.Remove(elem)
	delete(c.byKey, entry.key)
	c.resident -= entry.size
	if c.resident < 0 {
		c.resident = 0
	}
	if unlink {
		_ = os.Remove(entry.path)
	}
}
