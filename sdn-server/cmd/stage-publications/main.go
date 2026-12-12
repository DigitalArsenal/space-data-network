// Command stage-publications stages already-produced SDS streams in a new,
// local SDN store and serves two read-only syncwire operations on loopback.
// It never joins a swarm, opens a node identity or accepts a signing key.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

type feed struct {
	path, code, batch, normalized string
	source                        storage.DatasetExportSourceBatch
}

var schemaCode = regexp.MustCompile("^[A-Z][A-Z0-9]{2}$")

type recordKey struct{ schema, cid string }
type publicationID struct{ schema, provider, source, batch string }
type server struct {
	gate      sync.RWMutex
	schemas   string
	published map[publicationID]feed

	root, kubo, peerID string
	verifier           crypto.PubKey
	signingKey         ed25519.PrivateKey
	public             ed25519.PublicKey
	policy             *pinpolicy.Policy
	store              *storage.FlatSQLStore
	validator          *sds.Validator
	schemaHashes       map[string]string
	available          map[string]int64
	readable           map[recordKey]int
	catalog            map[string][]storage.DatasetShardPublication
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type streams struct {
	feeds  []*feed
	assets []string
}

func (source *streams) options(options *flag.FlagSet) {
	options.Func("asset", "GLB to pin (repeatable)", func(path string) error { source.assets = append(source.assets, path); return nil })
	options.Func("stream", "Size-prefixed SDS stream (repeatable; following options apply to it)", func(path string) error { source.feeds = append(source.feeds, &feed{path: path}); return nil })
	field := func(name string, set func(*feed, string)) {
		options.Func(name, "Metadata of the preceding stream", func(v string) error {
			if len(source.feeds) == 0 {
				return errors.New("supply -stream before -" + name)
			}
			set(source.feeds[len(source.feeds)-1], v)
			return nil
		})
	}
	field("schema", func(f *feed, s string) { f.code = s })
	field("provider", func(f *feed, s string) { f.source.ProviderID = s })
	field("source", func(f *feed, s string) { f.source.SourceName = s })
	field("batch", func(f *feed, s string) { f.batch = s })
	field("normalized", func(f *feed, s string) { f.normalized = s })
	field("url", func(f *feed, s string) { f.source.SourceURL = s })
	field("raw-sha256", func(f *feed, s string) { f.source.SourceSHA256 = s })
	field("etag", func(f *feed, s string) { f.source.HTTPETag = s })
	field("last-modified", func(f *feed, s string) { f.source.HTTPLastModified = s })
	field("retrieved", func(f *feed, s string) { f.source.RetrievedAt = s })
	field("parser", func(f *feed, s string) { f.source.ParserVersion = s })
	field("license", func(f *feed, s string) { f.source.License = s })
	field("license-url", func(f *feed, s string) { f.source.LicenseURL = s })
	field("citation", func(f *feed, s string) { f.source.Citation = s })
	field("share-alike", func(f *feed, s string) { f.source.ShareAlike = s == "true" })
}

func (s *server) register(ctx context.Context, feeds []*feed) error {

	for _, f := range feeds {
		if !schemaCode.MatchString(f.code) || f.source.ProviderID == "" || f.source.SourceName == "" || f.source.Citation == "" {
			return fmt.Errorf("missing schema, provider, source or citation for %s", f.path)
		}
		if _, err := time.Parse(time.RFC3339, f.source.RetrievedAt); err != nil {
			return fmt.Errorf("invalid retrieval time for %s: %w", f.path, err)
		}
		if _, ok := s.schemaHashes[f.code]; ok {
			continue
		}
		schema, err := os.ReadFile(filepath.Join(s.schemas, f.code, "main.fbs"))
		if err != nil {
			return err
		}
		if err := s.validator.AddSchema(ctx, f.code+".fbs", schema); err != nil {
			return err
		}
		s.schemaHashes[f.code] = digest(schema)
	}

	return nil
}

// Startup hands off to a single reload worker. Only its final visibility
// changes share a lock with readers, never input, storage or verification.
func (s *server) stage(ctx context.Context, input streams) error {
	if err := s.register(ctx, input.feeds); err != nil {
		return err
	}
	for _, asset := range input.assets {
		if err := s.asset(ctx, asset); err != nil {
			return fmt.Errorf("pin %s: %w", asset, err)
		}
	}
	for _, f := range input.feeds {
		if err := s.publish(ctx, f, len(s.published)); err != nil {
			return fmt.Errorf("publish %s: %w", f.path, err)
		}
	}
	return nil
}

func run(ctx context.Context) error {
	var input streams
	input.options(flag.CommandLine)
	root := flag.String("dir", "", "New output directory")
	schemas := flag.String("schemas", "", "Canonical SDS schema directory")
	port := flag.Uint("port", 0, "Loopback HTTP port (zero chooses a free port)")
	stageOnly := flag.Bool("stage-only", false, "Check and export, then exit")
	reload := flag.Bool("reload", false, "Accept new local CLI arguments in the private staging directory")
	flag.Parse()
	if *root == "" || (*schemas == "" && len(input.feeds) > 0) || len(input.feeds)+len(input.assets) == 0 || flag.NArg() != 0 || *port > 65535 {
		return errors.New("supply a new -dir, -schemas and at least one -stream or -asset")
	}
	if err := os.Mkdir(*root, 0700); err != nil {
		return err
	}
	s := &server{root: *root, schemas: *schemas, published: map[publicationID]feed{}, schemaHashes: map[string]string{}, available: map[string]int64{}, readable: map[recordKey]int{}}
	s.catalog = make(map[string][]storage.DatasetShardPublication)
	var err error
	s.validator, err = sds.NewValidator(nil)
	if err != nil {
		return err
	}
	if err = s.register(ctx, input.feeds); err != nil {
		return err
	}
	s.store, err = storage.NewFlatSQLStore(filepath.Join(s.root, "store"), s.validator)
	if err != nil {
		return err
	}
	defer s.store.Close()
	s.public, s.signingKey, err = ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	s.verifier, err = crypto.UnmarshalEd25519PublicKey(s.public)
	if err != nil {
		return err
	}
	id, err := peer.IDFromPublicKey(s.verifier)
	if err != nil {
		return err
	}
	s.peerID = id.String()
	api, closeKubo, err := startOfflineKubo(ctx)
	if err != nil {
		return err
	}
	defer closeKubo()
	s.kubo = api
	s.policy, err = pinpolicy.New(api, nil)
	if err != nil {
		return err
	}
	defer clear(s.signingKey)
	if err = s.stage(ctx, input); err != nil {
		return err
	}
	if !*reload {
		clear(s.signingKey)
	}
	if err = os.WriteFile(filepath.Join(*root, "peer-id"), []byte(s.peerID+"\n"), 0600); err != nil {
		return err
	}
	if *stageOnly {
		return nil
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	defer listener.Close()
	srv := &http.Server{Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}
	origin := "http://" + listener.Addr().String()
	if err = os.WriteFile(filepath.Join(*root, "origin"), []byte(origin+"\n"), 0600); err != nil {
		return err
	}
	if *reload {
		if err = os.Mkdir(filepath.Join(s.root, "inbox"), 0700); err != nil {
			return err
		}
		current, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); s.reload(current) }()
		defer func() { stop(); <-done }()
	}
	fmt.Printf("Ready %s %s\n", origin, s.peerID)
	go func() { <-ctx.Done(); srv.Close() }()
	if err = srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
