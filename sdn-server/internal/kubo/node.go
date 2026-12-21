// Package kubo runs upstream Kubo inside this process, on the node's own
// libp2p host and identity.
//
// Owner, 2026-10-05: "a single peer ID tied into the crypto subsystem of SDN,
// and then updates for kubo / helia are rolled into SDN". Before this a box
// ran two libp2p peers: sdn-server's host and a separate `ipfs daemon` (a
// supervised child in bundles, ipfs.service on the fleet) with its own random
// identity. Now there is one process, one host and one peer ID, and Kubo's
// version moves only with an SDN release.
//
// Kubo is linked as a library through its public seams only: the plugin
// loader, fsrepo, core.NewNode with BuildCfg.Repo/Host/Routing, and corehttp
// for the RPC API and the gateway. No Kubo source is edited, and the module
// graph equals Kubo's own (go.mod carries Kubo's replace and exclude blocks
// verbatim, because those apply only in the main module).
//
// The node keeps the contract the separate Kubo had: the RPC API and the
// gateway answer where the repository's config says (Addresses.API and
// Addresses.Gateway), on loopback only, so every CID, pin, publication and
// archive path that speaks the Kubo RPC keeps working unchanged, and a
// repository taken over keeps its ports.
package kubo

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ipfs "github.com/ipfs/kubo"
	"github.com/ipfs/kubo/commands"
	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/core"
	"github.com/ipfs/kubo/core/corehttp"
	kubolibp2p "github.com/ipfs/kubo/core/node/libp2p"
	"github.com/ipfs/kubo/plugin/loader"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

const (
	// DefaultAPIAddr is where a repository this node creates serves the RPC
	// API: deliberately not Kubo's own 5001, which the node's admin listener
	// uses.
	DefaultAPIAddr = "127.0.0.1:5002"
	// DefaultGatewayAddr is where a repository this node creates serves the
	// HTTP gateway.
	DefaultGatewayAddr = "127.0.0.1:8080"
)

// DHTMode is how much of the public DHT the node takes part in. It maps the
// node's tri-state (network.dht_server) and peers.enable_dht onto Kubo's own
// routing options.
type DHTMode int

const (
	// DHTAuto serves while AutoNAT reports the node reachable and is a client
	// otherwise. The default.
	DHTAuto DHTMode = iota
	// DHTServer serves regardless of reachability.
	DHTServer
	// DHTClient queries and publishes its own records, never serves.
	DHTClient
	// DHTOff takes no part in any DHT: Kubo routes nothing (routing "none").
	// A DHT client with no bootstrap peers is not off: it learns the public
	// DHT through any connected peer that serves it (a fleet's customer node),
	// and dials out to the peers it finds.
	DHTOff
)

func (m DHTMode) routing() kubolibp2p.RoutingOption {
	switch m {
	case DHTServer:
		return kubolibp2p.DHTServerOption
	case DHTClient:
		return kubolibp2p.DHTClientOption
	case DHTOff:
		return kubolibp2p.NilRouterOption
	default:
		return kubolibp2p.DHTOption
	}
}

func (m DHTMode) routingType() string {
	switch m {
	case DHTServer:
		return "dhtserver"
	case DHTClient:
		return "dhtclient"
	case DHTOff:
		return "none"
	default:
		return "dht"
	}
}

// Config describes the in-process Kubo node.
type Config struct {
	// RepoPath is the Kubo repository. An existing repository (from the
	// supervised child or an operator's ipfs.service) is opened in place;
	// a missing one is created.
	RepoPath string
	// Key is the node's identity key from the HD identity bundle. Kubo gets
	// it in memory; the repository on disk keeps the PeerID only.
	Key crypto.PrivKey
	// HostOptions are the node's own libp2p options: transports, listen and
	// announce addresses, limits, relay, NAT and the rest. The host is built
	// from these, with Kubo's peerstore. They must not carry Identity,
	// Routing or ConnectionGater: the identity comes from Key, routing from
	// DHT, and Gate is composed with Kubo's own gate.
	HostOptions []libp2p.Option
	// Gate is the node's connection gate. A connection must pass both it and
	// the gate Kubo always installs.
	Gate connmgr.ConnectionGater
	// DHT is the node's DHT participation.
	DHT DHTMode
	// Bootstrap is the multiaddr list Kubo bootstraps its DHT from. Ignored
	// for DHTOff.
	Bootstrap []string
	// APIAddr and GatewayAddr are where a repository this node creates
	// serves the RPC API and the gateway: loopback host:port pairs, written
	// into its config as Addresses.API and Addresses.Gateway. Empty serves
	// nothing there. Port 0 picks a free port on every start; APIURL and
	// GatewayURL report what was bound. An existing repository keeps its
	// own addresses.
	APIAddr     string
	GatewayAddr string
	// FetchFromNetwork lets the gateway of a repository this node creates
	// fetch content the node does not hold (Gateway.NoFetch off). Off by
	// default: the gateway serves what the node has. An existing repository
	// keeps its own Gateway.NoFetch.
	FetchFromNetwork bool
	// GC runs the repository's periodic garbage collection, as `ipfs daemon
	// --enable-gc` does: every Datastore.GCPeriod, when the repository is
	// above Datastore.StorageGCWatermark percent of Datastore.StorageMax,
	// every block that is neither pinned nor named by GCKeep is removed.
	GC bool
	// GCKeep lists content addresses a collection keeps, with their DAGs,
	// besides the pins: the publications the node's store names as still in
	// use. An error skips the collection. Nil keeps the pins alone.
	GCKeep func() ([]string, error)
	// RemoteBlocks optionally routes Kubo /blocks/... to an S3-compatible
	// object store (Cloudflare R2) with a bounded local disk cache (stack
	// #3225, #3190). Nil keeps Kubo's local flatfs blockstore unchanged.
	RemoteBlocks *RemoteBlocksConfig
	// Logf receives node events; nil discards them.
	Logf func(format string, args ...any)
}

// Node is a running in-process Kubo node.
type Node struct {
	ipfs         *core.IpfsNode
	r2Blocks     *R2BlockStore
	apiURL       string
	gatewayURL string
	served     sync.WaitGroup
	stopOnce   sync.Once
	stopErr    error
	// gcGate keeps collections and imports apart (HoldGC); gcStop ends the
	// collection loop and gcDone closes when it has ended.
	gcGate *gcGate
	gcStop context.CancelFunc
	gcDone chan struct{}
	// heldCache memoizes verified complete-DAG presence checks (Held) so
	// repeated list-published and availability sweeps do not re-walk or
	// re-read multi-GB shard DAGs from the blockstore. Invalidated before
	// and after every Kubo GC sweep (gc.go) and cross-checked against the
	// root block on hit.
	heldGen   atomic.Uint64
	heldMu    sync.RWMutex
	heldCache map[string]heldCacheEntry
}

// AgentVersion is the identify agent string for a node whose own agent is
// sdnAgent: Kubo's, with the node's as its suffix, for example
// "kubo/0.43.2/spacedatanetwork/1.1.0". SDN membership checks match on the
// "spacedatanetwork" it contains.
func AgentVersion(sdnAgent string) string {
	ipfs.SetUserAgentSuffix(sdnAgent)
	return ipfs.GetUserAgentVersion()
}

// Version is the linked Kubo release.
func Version() string { return ipfs.CurrentVersionNumber }

// RepoVersion is the repository version the linked Kubo reads and writes.
func RepoVersion() int { return ipfs.RepoVersion }

var plugins struct {
	once   sync.Once
	loader *loader.PluginLoader
	err    error
}

// loadPlugins registers Kubo's built-in plugins (the datastores among them)
// once per process, with the repository's Plugins settings; a second Inject
// would register them twice. The node is built with -tags noplugin, so an
// executable file in the repository's plugins/ directory is refused, never
// loaded into the process that holds the node's key.
func loadPlugins(repoPath string) (*loader.PluginLoader, error) {
	plugins.once.Do(func() {
		l, err := loader.NewPluginLoader(repoPath)
		if err == nil {
			err = l.Initialize()
		}
		if err == nil {
			err = l.Inject()
		}
		plugins.loader, plugins.err = l, err
	})
	return plugins.loader, plugins.err
}

// Start opens (or creates) the repository and runs the node: Kubo's host is
// built from the node's options and key, the DHT from DHT, and the RPC API
// and gateway listen on loopback where the repository's config says.
func Start(ctx context.Context, cfg Config) (*Node, error) {
	if strings.TrimSpace(cfg.RepoPath) == "" {
		return nil, errors.New("kubo: repository path is required")
	}
	if cfg.Key == nil {
		return nil, errors.New("kubo: the node identity key is required")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	initial, err := cfg.initial()
	if err != nil {
		return nil, err
	}
	pl, err := loadPlugins(cfg.RepoPath)
	if err != nil {
		return nil, fmt.Errorf("kubo: plugins: %w", err)
	}
	id, err := peer.IDFromPrivateKey(cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("kubo: node identity: %w", err)
	}
	r, tookOver, err := openRepo(cfg.RepoPath, id, initial, cfg.Logf)
	if err != nil {
		return nil, err
	}
	onDisk, err := r.Config()
	if err != nil {
		r.Close()
		return nil, fmt.Errorf("kubo: read repository config: %w", err)
	}
	// Bound before the node starts, so an address another process holds
	// fails the start instead of leaving a node without its API.
	apiLis, err := listenLoopback("RPC API", onDisk.Addresses.API)
	if err != nil {
		r.Close()
		return nil, err
	}
	gatewayLis, err := listenLoopback("gateway", onDisk.Addresses.Gateway)
	if err != nil {
		closeAll(apiLis)
		r.Close()
		return nil, err
	}
	settings := cfg.settings
	if tookOver {
		// The repository's content was last announced under the separate
		// Kubo's peer ID, and its provider would resume that schedule: each
		// keyspace region recently reprovided waits for its slot, up to
		// Provide.DHT.Interval (22 h). Kubo's own switch for a fresh start
		// clears that history, so every region is reprovided under the node's
		// peer ID as soon as the provider is online. Later starts resume.
		settings = func(k *config.Config) {
			cfg.settings(k)
			k.Provide.DHT.ResumeEnabled = config.False
		}
	}
	var r2Blocks *R2BlockStore
	if cfg.RemoteBlocks != nil {
		var r2Err error
		r2Blocks, r2Err = newR2BlockStore(r.Datastore(), cfg.RepoPath, *cfg.RemoteBlocks)
		if r2Err != nil {
			r.Close()
			closeAll(apiLis)
			closeAll(gatewayLis)
			return nil, r2Err
		}
		cfg.Logf("Kubo R2 blockstore enabled: bucket=%s prefix=%s cache_budget=%dB",
			r2Blocks.client.Bucket, r2Blocks.prefix, r2Blocks.cache.maxBytes)
	}
	repo := &identityRepo{Repo: r, key: cfg.Key, id: id, settings: settings, r2Blocks: r2Blocks}

	node, err := core.NewNode(ctx, &core.BuildCfg{
		Online:    true,
		Permanent: true,
		Repo:      repo,
		Host:      hostOption(cfg.HostOptions, cfg.Gate),
		Routing:   cfg.DHT.routing(),
	})
	if err != nil {
		r.Close()
		closeAll(apiLis)
		closeAll(gatewayLis)
		return nil, fmt.Errorf("kubo: start node: %w", err)
	}
	if node.Identity != id {
		node.Close()
		closeAll(apiLis)
		closeAll(gatewayLis)
		return nil, fmt.Errorf("kubo: node came up as %s, want the node identity %s", node.Identity, id)
	}

	n := &Node{ipfs: node, r2Blocks: r2Blocks, gcGate: newGCGate()}
	cctx := commands.Context{
		ConfigRoot: cfg.RepoPath,
		ReqLog:     &commands.ReqLog{},
		Plugins:    pl,
		ConstructNode: func() (*core.IpfsNode, error) {
			return node, nil
		},
	}
	// The RPC commands are Kubo's own, handed this node. The gateway serves
	// content only, never the commands.
	for i, lis := range apiLis {
		u, err := n.serve(lis, corehttp.CommandsOption(cctx), corehttp.CheckVersionOption(), corehttp.VersionOption())
		if err != nil {
			closeAll(apiLis[i+1:])
			closeAll(gatewayLis)
			n.Stop()
			return nil, fmt.Errorf("kubo: RPC API: %w", err)
		}
		if i == 0 {
			n.apiURL = u
			if ma, err := manet.FromNetAddr(lis.Addr()); err == nil {
				// The `ipfs` CLI finds a running node through this file.
				_ = r.SetAPIAddr(ma)
			}
		}
	}
	for i, lis := range gatewayLis {
		u, err := n.serve(lis, corehttp.HostnameOption(), corehttp.GatewayOption("/ipfs", "/ipns"), corehttp.VersionOption())
		if err != nil {
			closeAll(gatewayLis[i+1:])
			n.Stop()
			return nil, fmt.Errorf("kubo: gateway: %w", err)
		}
		if i == 0 {
			n.gatewayURL = u
		}
	}
	cfg.Logf("Kubo %s in process as %s (repo %s, repo version %d): RPC %s, gateway %s",
		Version(), id, cfg.RepoPath, RepoVersion(), valueOr(n.apiURL, "off"), valueOr(n.gatewayURL, "off"))
	// The collection loop has its own context: Stop ends it, and waits for a
	// sweep in flight, before the repository closes under it.
	gcCtx, gcStop := context.WithCancel(ctx)
	if n.startGC(gcCtx, cfg, onDisk) {
		n.gcStop = gcStop
	} else {
		gcStop()
	}
	return n, nil
}

func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// initial is how a repository this node creates is set up: where its RPC API
// and gateway listen, and whether its gateway fetches from the network. An
// existing repository keeps its own.
func (c Config) initial() (func(*config.Config), error) {
	api, err := loopbackMultiaddrs(c.APIAddr)
	if err != nil {
		return nil, fmt.Errorf("kubo: RPC API address: %w", err)
	}
	gateway, err := loopbackMultiaddrs(c.GatewayAddr)
	if err != nil {
		return nil, fmt.Errorf("kubo: gateway address: %w", err)
	}
	return func(k *config.Config) {
		k.Addresses.API = api
		k.Addresses.Gateway = gateway
		k.Gateway.NoFetch = !c.FetchFromNetwork
	}, nil
}

// loopbackMultiaddrs is a loopback host:port as Kubo's address list, which is
// empty for "".
func loopbackMultiaddrs(addr string) (config.Strings, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return config.Strings{}, nil
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("bad address %q: %w", addr, err)
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("%q is not a loopback address; the RPC API and gateway listen on loopback only", addr)
	}
	port, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("bad port in %q: %w", addr, err)
	}
	ma, err := manet.FromNetAddr(&net.TCPAddr{IP: ip, Port: int(port)})
	if err != nil {
		return nil, err
	}
	return config.Strings{ma.String()}, nil
}

// listenLoopback binds the repository's addresses for one of Kubo's HTTP
// services. They must be on loopback: the RPC API publishes and signs as the
// node, and the node serves the public web on its own listener.
func listenLoopback(service string, addrs []string) ([]net.Listener, error) {
	var out []net.Listener
	for _, a := range addrs {
		ma, err := multiaddr.NewMultiaddr(strings.TrimSpace(a))
		if err == nil && !manet.IsIPLoopback(ma) {
			err = errors.New("not a loopback address; the RPC API and gateway listen on loopback only")
		}
		var l manet.Listener
		if err == nil {
			l, err = manet.Listen(ma)
		}
		if err != nil {
			closeAll(out)
			return nil, fmt.Errorf("kubo: %s at %s (the repository config's Addresses): %w", service, a, err)
		}
		out = append(out, manet.NetListener(l))
	}
	return out, nil
}

func closeAll(listeners []net.Listener) {
	for _, l := range listeners {
		l.Close()
	}
}

// LoopbackAddr returns the host:port of a loopback http URL, or an error
// naming why the URL cannot be where this node serves.
func LoopbackAddr(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" || u.Host == "" {
		return "", fmt.Errorf("%q is not an http://host:port URL", rawURL)
	}
	h, _, err := net.SplitHostPort(u.Host)
	if err != nil {
		return "", fmt.Errorf("%q has no port: %w", rawURL, err)
	}
	if ip := net.ParseIP(h); ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("%q is not on loopback", rawURL)
	}
	return u.Host, nil
}

// serve runs Kubo's HTTP handler on lis until the node closes, and returns
// the listener's base URL once it is serving.
func (n *Node) serve(lis net.Listener, opts ...corehttp.ServeOption) (string, error) {
	ready := make(chan struct{})
	failed := make(chan error, 1)
	n.served.Add(1)
	go func() {
		defer n.served.Done()
		if err := corehttp.ServeWithReady(n.ipfs, lis, ready, opts...); err != nil {
			failed <- err
		}
	}()
	select {
	case <-ready:
		return "http://" + lis.Addr().String(), nil
	case err := <-failed:
		return "", err
	}
}

// IPFS is the running Kubo node.
func (n *Node) IPFS() *core.IpfsNode { return n.ipfs }

// Host is the node's one libp2p host.
func (n *Node) Host() host.Host { return n.ipfs.PeerHost }

// WANDHT is the public (Amino) DHT, /ipfs/kad/1.0.0.
func (n *Node) WANDHT() *dht.IpfsDHT {
	if n.ipfs.DHT == nil {
		return nil
	}
	return n.ipfs.DHT.WAN
}

// Peer registers ai with Kubo's peering service, which keeps a connection to
// it and protects that connection. Bitswap's broadcast control (on by
// default since Kubo 0.37) sends a want only to peers that served this node
// before, LAN peers and peered peers, so a node with no content routing (its
// DHT off) never asks a merely connected peer for a block: a peered one it
// does. It reports false when ai was peered already (by the repository's
// Peering.Peers or an earlier call), true when this call added it. Nothing
// is written to the repository's config.
func (n *Node) Peer(ai peer.AddrInfo) bool {
	ps := n.ipfs.Peering
	if ps == nil {
		return false
	}
	for _, p := range ps.ListPeers() {
		if p.ID == ai.ID {
			return false
		}
	}
	ps.AddPeer(ai)
	return true
}

// Unpeer removes id from Kubo's peering service (Peer).
func (n *Node) Unpeer(id peer.ID) {
	if n.ipfs.Peering != nil {
		n.ipfs.Peering.RemovePeer(id)
	}
}

// APIURL is the RPC API base URL.
func (n *Node) APIURL() string { return n.apiURL }

// GatewayURL is the gateway base URL, empty when no gateway is served.
func (n *Node) GatewayURL() string { return n.gatewayURL }

// RemoteBlocks returns the R2-backed blockstore tier when storage.kubo_remote
// is configured, or nil when Kubo runs on local flatfs alone (stack #3225).
func (n *Node) RemoteBlocks() *R2BlockStore {
	if n == nil {
		return nil
	}
	return n.r2Blocks
}

// RepoSizeBytes returns the current storage usage of the in-process Kubo
// repository in bytes (stack #3252).
func (n *Node) RepoSizeBytes(ctx context.Context) (uint64, error) {
	if n == nil || n.ipfs == nil || n.ipfs.Repo == nil {
		return 0, errors.New("kubo repository not initialized")
	}
	return n.ipfs.Repo.GetStorageUsage(ctx)
}

// Stop closes the node (host, DHT, repository) and waits for the HTTP
// servers, which end with it.
func (n *Node) Stop() error {
	n.stopOnce.Do(func() {
		if n.gcStop != nil {
			n.gcStop()
			// A sweep in flight ends at once. A collection still waiting for
			// Kubo's collection lock ends only when the add or pin that
			// holds it does, and an RPC client's request ends when the node
			// closes: after gcStopWait the node closes, and the collection,
			// which then takes the lock, reads nothing and returns.
			select {
			case <-n.gcDone:
			case <-time.After(gcStopWait):
			}
		}
		n.stopErr = n.ipfs.Close()
		if n.gcStop != nil {
			<-n.gcDone
		}
		n.served.Wait()
	})
	return n.stopErr
}

// settings are the node-owned Kubo settings, applied in memory on every
// config read so the node's own configuration stays the one source of truth.
// What the host does (listening, transports, limits, relay, NAT) is the
// host options' business, so Kubo's own versions of those are switched off
// here rather than left to build a second, unused copy. Kubo's HTTP services
// stay the repository's: Addresses.API, Addresses.Gateway and Gateway.NoFetch
// are read from its config as they are.
// ApplyNodeSettings applies the node-owned Kubo configuration settings to k.
func ApplyNodeSettings(c Config, k *config.Config) {
	c.settings(k)
}

func (c Config) settings(k *config.Config) {
	k.Addresses.Swarm = nil
	k.Addresses.Announce = nil
	k.Addresses.AppendAnnounce = nil
	k.Addresses.NoAnnounce = nil
	if c.DHT == DHTOff {
		k.Bootstrap = []string{}
	} else {
		k.Bootstrap = append([]string{}, c.Bootstrap...)
	}
	// AutoConf rewrites bootstrap peers and routers from a remote file: this
	// node's routing is libp2p only, and its bootstrap list is its own.
	k.AutoConf.Enabled = config.False
	k.Routing.Type = config.NewOptionalString(c.DHT.routingType())
	// Announce ONLY explicitly pinned CIDs to the public Amino DHT so cached
	// live peer $EPMs and private account/room blocks never flood DHT routing
	// or leak metadata (#3357, T-04).
	k.Provide.Strategy = config.NewOptionalString("pinned")
	k.Routing.DelegatedRouters = nil
	k.Ipns.DelegatedPublishers = nil
	k.DNS.Resolvers = map[string]string{}
	k.AutoTLS.Enabled = config.False
	k.Swarm.ResourceMgr.Enabled = config.False
	k.Swarm.ConnMgr.Type = config.NewOptionalString("none")
	k.Swarm.RelayClient.Enabled = config.False
	k.Swarm.RelayService.Enabled = config.False
	k.Swarm.DisableBandwidthMetrics = true
	k.Swarm.AddrFilters = nil
	k.Discovery.MDNS.Enabled = false
	k.Pubsub.Enabled = config.False
}
