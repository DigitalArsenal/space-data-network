// Package node provides the main SDN node implementation.
package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNM"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/ipfs/go-cid"
	logging "github.com/ipfs/go-log/v2"
	p2pforge "github.com/ipshipyard/p2p-forge/client"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	libp2pmetrics "github.com/libp2p/go-libp2p/core/metrics"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	drouting "github.com/libp2p/go-libp2p/p2p/discovery/routing"
	"github.com/libp2p/go-libp2p/p2p/host/autorelay"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/multiformats/go-multiaddr"
	mh "github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/bootstrap"
	"github.com/spacedatanetwork/sdn-server/internal/bundle"
	"github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/compute"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/credstore"
	"github.com/spacedatanetwork/sdn-server/internal/directory"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/flatsqldrv"
	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt/capabilities"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
	"github.com/spacedatanetwork/sdn-server/internal/kubo"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/logservice"
	"github.com/spacedatanetwork/sdn-server/internal/metrics"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/nodereadme"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/protocol"
	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
	"github.com/spacedatanetwork/sdn-server/internal/routing"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/sourcemetrics"
	"github.com/spacedatanetwork/sdn-server/internal/sources"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/streamseal"
	"github.com/spacedatanetwork/sdn-server/internal/tlsmgr"
	"github.com/spacedatanetwork/sdn-server/internal/trust"
	"github.com/spacedatanetwork/sdn-server/internal/versioninfo"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
	"github.com/spacedatanetwork/sdn-server/plugins"
	"github.com/spacedatanetwork/sdn-server/plugins/ailogplugin"
)

var log = logging.Logger("sdn-node")

const (
	// SDNVersion is the current version used for discovery namespace
	SDNVersion = versioninfo.CurrentAdvertisementFlag

	// mDNS service name
	MDNSServiceName = "space-data-network-mdns"

	bootstrapReconnectInterval = time.Minute

	datasetPublicationCatchupInitialDelay = 15 * time.Second
	datasetPublicationCatchupInterval     = 5 * time.Minute
	datasetPublicationCatchupLimit        = 5000
	datasetShardPublicationCatchupLimit   = 5000

	// datasetPublicationFetchBudget bounds a PNM replay's manifest, shard and
	// index fetches. The import that follows runs under the node context
	// (see materializeDatasetPublicationPNM).
	datasetPublicationFetchBudget = 2 * time.Minute

	// The work roots of the two shard-fetching paths under storage.path.
	datasetPublicationReplayWorkRoot = "dataset-publication-replay"
	datasetFeedHeadSyncWorkRoot      = "dataset-feed-head-sync"

	// tipQueueTTLSweepInterval is how often the TipQueue's background
	// sweeper checks for expired auto-pinned content to unpin (Task D1).
	// internal/config has no dedicated tip-queue knob yet (see
	// buildTipQueue's doc comment), so this is a node-local default rather
	// than something read from config.
	tipQueueTTLSweepInterval = 15 * time.Minute

	// nodeStatusBandwidthHistoryCapacity/nodeStatusBandwidthSampleInterval
	// size the node_status_read.status bandwidth sparkline (caps/
	// nodestatus.go, M1 node-status capability): 24 samples at a 5s
	// cadence covers ~2 minutes of history.
	nodeStatusBandwidthHistoryCapacity = 24
	nodeStatusBandwidthSampleInterval  = 5 * time.Second
)

// Node represents a Space Data Network node.
type Node struct {
	// Serializes customer download/installation receipt updates.
	customerModuleMu sync.Mutex

	host host.Host
	dht  *dht.IpfsDHT
	// kubo is upstream Kubo running in this process. Its host IS host and
	// its public DHT IS dht: one peer, one identity (owner 2026-10-05).
	kubo *kubo.Node
	// pins is the node pin policy: every Kubo pin goes through it.
	pins      *pinpolicy.Policy
	pubsub    *pubsub.PubSub
	topicsMu  sync.RWMutex
	topics    map[string]*pubsub.Topic
	flatc     *wasm.FlatcModule
	hdwallet  *wasm.HDWalletModule
	identity  *wasm.DerivedIdentity // nil if using random key (no HD wallet)
	validator *sds.Validator
	// flatsqlSync serves flatsql-sync, followed reads included; follows
	// are the lanes this node follows (follow.go).
	flatsqlSync    *protocol.FlatSQLSyncHandler
	follows        *followManager
	store          *storage.FlatSQLStore
	sourcesOnce    sync.Once
	sources        *sources.Store
	protocol       *protocol.SDSExchangeHandler
	plugins        *plugins.Manager
	onSchemaBroadcastMu sync.RWMutex
	onSchemaBroadcast   func(schema string, data []byte)

	epmService     *epm.Service
	epmTTLStore    *epm.TTLStore
	accountRouter  *routing.BackboneRouter
	directorySvc   *directory.Service
	logService     *logservice.Service
	flowManager    *flowrt.FlowManager
	mountedFlows   []*flowrt.MountedFlow
	config         *config.Config
	identityBundle *IdentityBundle
	// pqIdentity caches the sdn-pq-hd-purpose-v2 identity (#1629) after its
	// first derivation; PQIdentity hands out clones.
	pqIdentityMu sync.Mutex
	pqIdentity   *pqcrypto.Identity

	// alerts is the node's OPERATIONAL ALERT registry (internal/ops): what
	// is currently wrong with this node, kept in memory, rebuilt at boot from
	// durable state, and surfaced on /health, /api/v1/status/alerts and
	// /metrics. Never nil after New().
	alerts *ops.Registry

	// quarantinedStoredPNMs holds the CIDs of stored dataset PNMs whose
	// signature no key the node knows for the producer verifies. The
	// stored-PNM catch-up walks the same records every five minutes; without
	// this it re-verified, re-logged and re-alerted the same junk on every
	// cycle. In memory on purpose: a restart gives each record exactly one
	// more chance (a key the node learns later may verify it).
	quarantinedStoredPNMs sync.Map
	// followCompletions holds, per followed lane (FollowKey), the pace at
	// which its producer is asked for the completion it states
	// (follow_completion.go).
	followCompletions sync.Map
	// followCompletionConnects holds the producers a connection's ask is
	// under way for.
	followCompletionConnects sync.Map
	// followCompletionAsking is set while the catch-up's ask runs.
	followCompletionAsking atomic.Bool

	// sourceMetrics is the node's OPERATIONAL retrieval ledger — its own
	// sqlite file beside (never inside) the record store, holding what the
	// host's connectors did: last fetch per URL, last provenance-tagged batch
	// per source id, last publication notification. It feeds the anonymous
	// $APPS feed. Nil when the store is unavailable; every write path
	// tolerates nil.
	sourceMetrics *sourcemetrics.Store

	// startedAt is captured once, at New(), for the node_status_read
	// capability's uptime_seconds (caps/nodestatus.go, M1 node-status
	// capability).
	startedAt time.Time
	// bandwidthCounter is the libp2p bandwidth reporter wired into the host
	// via libp2p.BandwidthReporter (init(), near hostOptions below) — purely
	// additive instrumentation, does not change any existing host behavior.
	// Feeds node_status_read.status's "bandwidth" totals/rates.
	bandwidthCounter *libp2pmetrics.BandwidthCounter
	// bandwidthHistory is the in-memory sparkline ring node_status_read
	// reads from; runBandwidthHistorySampler (Start()) samples
	// bandwidthCounter into it every bandwidthHistorySampleInterval.
	bandwidthHistory *caps.BandwidthHistoryRing
	// activityRing is the shared, bounded (256-entry) in-memory event ring
	// backing the node_activity_read capability (M2 activity capability,
	// caps/nodeactivity.go — the SpaceAware NODE dashboard's ACTIVITY LOG
	// widget). Constructed once in New() and never nil; taps across this
	// package (and epm_exchange_notifee.go / internal/api/channels.go, via
	// the ChannelHandler's optional ActivityRing field) Append to it, the
	// node_activity_read capability reads it back via Snapshot.
	activityRing *caps.ActivityRing

	// Trusted peer management
	peerRegistry *peers.Registry
	peerGater    *peers.TrustedConnectionGater

	// updateFleet holds the update statuses of other nodes (update_fleet.go).
	updateFleet *updateFleet
	// updateSubscriber is the update lane's feed check, once started.
	updateSubscriber atomic.Pointer[UpdateSignalSubscriber]
	// flowConfigMu serializes updates and YAML persistence of Flows.Services[].Config.
	flowConfigMu sync.Mutex
	// bootstrapIDs are the peer ids of network.bootstrap (bootstrapPeerIDs).
	bootstrapIDsOnce sync.Once
	bootstrapIDs     map[peer.ID]bool

	// peerAdmission is the connection-manager side of trust: which peers this
	// node KEEPS when the public swarm floods it (peer_admission_policy.go).
	// The gater decides who may connect; this decides who survives a trim.
	peerAdmission *peerAdmissionController

	// tipQueue is the PNM auto-fetch/auto-pin/TTL engine (internal/pubsub,
	// Task D1). It consumes the aggregate "PNM.fbs" topic (see
	// handleSubscription) — the per-schema dataset topics (e.g. "OMM.fbs")
	// already materialize directly via materializeDatasetPublicationPNM.
	// nil until buildTipQueue runs in init(); see buildTipQueue's doc
	// comment for why it can also be nil in a fully initialized node
	// (edge mode / no storage).
	tipQueue *sdnpubsub.TipQueue

	pluginRegistry          *license.PluginRegistry
	entitlements            *license.EntitlementStore
	computeSvc              *compute.Service
	licensingModule         *modulert.Module
	licensingHealer         *licensingHealer // replaces a faulted licensing instance (licensing_lifecycle.go)
	capabilityPolicy        *modulert.CapabilityPolicyStore
	moduleSignaturePolicy   *modulert.ModuleSignaturePolicy
	modulePublishAuthorizer license.ModulePublishAuthorizer
	moduleDeliveryDiscovery cid.Cid
	sdnAdvertisementTarget  sdnAdvertisementDiscoveryTarget
	// sdnAdvertisementHealth tracks whether this node is actually findable
	// through the DHT rendezvous, so the answer is reportable rather than
	// buried in debug logs. See announceSDNAdvertisement.
	sdnAdvertisementHealth advertisementHealth
	// sdnAdvertiseInFlight keeps one Provide in flight at a time: the announce
	// ticker is faster than a Provide on the public DHT can complete.
	sdnAdvertiseInFlight    atomic.Bool
	sdnDiscoveryTargets     []sdnAdvertisementDiscoveryTarget
	sdnDiscoveryMu          sync.RWMutex
	sdnDiscoveryFlagsByPeer map[peer.ID]map[string]time.Time
	sdnDiscoveryAddrsByPeer map[peer.ID][]string
	epmExchangeMu           sync.Mutex
	epmExchangeLastRequest  map[peer.ID]time.Time
	peerEPMUpdatedHook      func()
	autoRelayPeerChan       chan peer.AddrInfo

	// natWatchdog wraps go-libp2p's NAT manager and rebuilds it when the
	// router forgets the mappings (nat_watchdog.go); reachability reports
	// whether remote peers can dial this node directly (reachability.go).
	natWatchdog  *natWatchdog
	reachability reachabilityTracker

	// autoTLSCertMgr is the p2p-forge certificate connector (autotls.go); nil
	// unless network.autotls.enabled. Held only so Stop() can stop its
	// renewal goroutines.
	autoTLSCertMgr          *p2pforge.P2PForgeCertMgr
	datasetMaterializeMu    sync.Mutex
	datasetCatalogMu        sync.Mutex
	datasetCatalogReplayMu  sync.Mutex
	datasetCatalogReplayAt  int
	pendingDatasetCatalogAt int
	datasetMaterializedPNMs map[string]time.Time
	datasetSupersedeMu      sync.Mutex

	// laneRetention resolves the subscription retention rule for one lane
	// (schema, provider, source): the subscriber's choice, else the node
	// default. Installed by SetLaneRetentionResolver once the sync lane is
	// mounted; nil until then, in which case imports apply no rule.
	laneRetentionMu sync.RWMutex
	laneRetention   func(schema, providerID, sourceName string) string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	recordCatalogHydrationOnce sync.Once

	moduleLoadFailureMu sync.Mutex
	moduleLoadFailures  []ModuleLoadFailure

	// answerSignerOnce builds answerSigners, the signer of data_proxy answers
	// (answerSigner, stack #2414).
	answerSignerOnce sync.Once
	answerSigners    *streamseal.Signer
}

const licensingModuleID = "licensing"

// ModuleLoadFailure records one WASM module that FAILED to load at boot so the
// failure stays loudly visible after startup (task sdn-licensing-module-load:
// a fail-closed capability rejection or malformed manifest must never be a
// WARN line buried in the boot log — it means the module is NOT running).
// Exposed via Node.ModuleLoadFailures for the node-info API.
type ModuleLoadFailure struct {
	Stage string `json:"stage"` // which load path failed (catalog-decrypt, catalog-load, fallback-read, fallback-load, register)
	Ref   string `json:"ref"`   // module id or wasm path
	Error string `json:"error"` // the load error, verbatim
	At    string `json:"at"`    // RFC3339 UTC
}

// ModuleLoadFailures returns every module load failure recorded this boot.
func (n *Node) ModuleLoadFailures() []ModuleLoadFailure {
	n.moduleLoadFailureMu.Lock()
	defer n.moduleLoadFailureMu.Unlock()
	return append([]ModuleLoadFailure(nil), n.moduleLoadFailures...)
}

// recordModuleLoadFailure appends a failure to the boot ledger and logs it at
// ERROR level with a stable grep-able marker. Loud by design: the module is
// not running and fail-closed policy denials require an operator action
// (record a CapabilityApproval) to clear.
func (n *Node) recordModuleLoadFailure(stage, ref string, err error) {
	failure := ModuleLoadFailure{
		Stage: stage,
		Ref:   ref,
		Error: err.Error(),
		At:    time.Now().UTC().Format(time.RFC3339),
	}
	n.moduleLoadFailureMu.Lock()
	n.moduleLoadFailures = append(n.moduleLoadFailures, failure)
	n.moduleLoadFailureMu.Unlock()
	log.Errorf("SDN BOOT CHECK: MODULE LOAD FAILED (module NOT running, fail closed): stage=%s ref=%q err=%s", stage, ref, failure.Error)
}

// loadFlatcConverter loads the JSON⇄FlatBuffer converter embedded in the
// binary. A node that cannot load it still validates envelopes but converts
// nothing, so the failure goes to the boot-check ledger (/api/node/info
// module_load_failures) and the log at ERROR — never a quiet nil.
func (n *Node) loadFlatcConverter(load func(context.Context) (*wasm.FlatcModule, error)) *wasm.FlatcModule {
	fm, err := load(n.ctx)
	if err != nil {
		n.recordModuleLoadFailure("flatc-converter", "embedded flatc-wasi.wasm ("+wasm.FlatcWasiPackage+")", err)
		return nil
	}
	log.Infof("flatc converter loaded: %s, FlatBuffers %s, ABI %d", wasm.FlatcWasiPackage, fm.Version(), wasm.FlatcABIVersion)
	return fm
}

// newGossipSub constructs the node's GossipSub router. It intentionally
// passes no options so go-libp2p-pubsub's default message signature policy
// (StrictSign: every outgoing message is signed and every incoming message
// must carry a valid signature or is dropped) applies. This is a security
// invariant — see pubsub_strict_sign_test.go, which fails if this call is
// ever changed to weaken that default (e.g. StrictNoSign/LaxNoSign/
// WithNoSigning). Do not add signature-policy options here without updating
// that test and understanding the anti-spoofing implications.
func newGossipSub(ctx context.Context, h host.Host, extraOpts ...pubsub.Option) (*pubsub.PubSub, error) {
	// Keep StrictSign default (never pass StrictNoSign/LaxNoSign/WithNoSigning)
	// while enabling bounded GossipSub peer scoring to penalize protocol
	// misbehaviour and spam without penalizing loopback test peers (#3357).
	scoreParams := &pubsub.PeerScoreParams{
		SkipAtomicValidation:        true,
		TopicScoreCap:               32,
		IPColocationFactorWeight:    0,
		BehaviourPenaltyWeight:      -10,
		BehaviourPenaltyThreshold:   5,
		BehaviourPenaltyDecay:       0.9,
		DecayInterval:               time.Second,
		DecayToZero:                 0.01,
		RetainScore:                 10 * time.Minute,
	}
	scoreThresholds := &pubsub.PeerScoreThresholds{
		GossipThreshold:             -10,
		PublishThreshold:            -50,
		GraylistThreshold:           -100,
		AcceptPXThreshold:           10,
		OpportunisticGraftThreshold: 1,
	}
	opts := make([]pubsub.Option, 0, 1+len(extraOpts))
	opts = append(opts, pubsub.WithPeerScore(scoreParams, scoreThresholds))
	opts = append(opts, extraOpts...)
	return pubsub.NewGossipSub(ctx, h, opts...)
}

// New creates a new SDN node.
func New(ctx context.Context, cfg *config.Config) (*Node, error) {
	nodeCtx, cancel := context.WithCancel(ctx)

	n := &Node{
		topics:                  make(map[string]*pubsub.Topic),
		config:                  cfg,
		ctx:                     nodeCtx,
		cancel:                  cancel,
		startedAt:               time.Now().UTC(),
		bandwidthHistory:        caps.NewBandwidthHistoryRing(nodeStatusBandwidthHistoryCapacity),
		activityRing:            caps.NewActivityRing(caps.ActivityRingCapacity),
		sdnDiscoveryFlagsByPeer: make(map[peer.ID]map[string]time.Time),
		sdnDiscoveryAddrsByPeer: make(map[peer.ID][]string),
		epmExchangeLastRequest:  make(map[peer.ID]time.Time),
		autoRelayPeerChan:       make(chan peer.AddrInfo, 64),
		datasetMaterializedPNMs: make(map[string]time.Time),
		alerts:                  ops.NewRegistry(),
	}

	// The capability gate lives two packages down and is reached from paths
	// that carry no node context, so it is handed the registry once here.
	modulert.SetAlerts(n.alerts)

	if err := n.init(); err != nil {
		cancel()
		return nil, err
	}

	return n, nil
}

// dhtParticipation is how much of the public DHT this node takes part in.
type dhtParticipation int

const (
	// dhtParticipationOff honours `peers.enable_dht: false`: the embedded Kubo
	// routes nothing (routing "none") and n.dht is nil. A constructed but
	// unbootstrapped client was not off: it learned the public DHT through any
	// connected peer that serves it and dialed the peers it found (the owner
	// machine's provider fleet, 2026-11-21). Every n.dht use is behind the
	// participation check or a nil check (runDHTDiscovery returns for off,
	// Start bootstraps only when not off, the relay walk and the gateway's
	// peer lookup test for nil).
	dhtParticipationOff dhtParticipation = iota
	// dhtParticipationClient queries the DHT and publishes its own provider
	// records without serving strangers' lookups. It also means this node
	// CANNOT BE FOUND through the DHT: a client is in nobody's routing table.
	// Explicit opt-out only.
	dhtParticipationClient
	// dhtParticipationServer serves the DHT regardless of reachability. For
	// nodes deliberately deployed as DHT infrastructure and sized for it.
	dhtParticipationServer
	// dhtParticipationAuto serves while AutoNAT reports this node reachable
	// and falls back to client when it does not. THE DEFAULT: a node must be
	// able to discover and to be discovered, and only serving gives the second.
	dhtParticipationAuto
)

// dhtParticipation resolves the two config knobs that govern DHT involvement.
//
// `peers.enable_dht` HAS EXISTED AND BEEN IGNORED. It is set to false on
// host-01's delivery sidecar and was declared with zero read sites
// (config.go, EnableDHT) — the same defect as `network.enable_relay`. An
// operator-set false that the process ignores is worse than no knob, so it is
// honoured here and it wins outright: a node told not to use the DHT does not
// get to serve it.
func (n *Node) dhtParticipation() dhtParticipation {
	if n == nil || n.config == nil {
		return dhtParticipationClient
	}
	if !n.config.Peers.EnableDHT {
		return dhtParticipationOff
	}
	switch n.config.Network.DHTServer {
	case config.DHTServerModeAlways:
		return dhtParticipationServer
	case config.DHTServerModeNever:
		return dhtParticipationClient
	default:
		return dhtParticipationAuto
	}
}

// announceAddrsFactory builds a libp2p AddrsFactory that APPENDS operator-set
// announce addresses to whatever the host actually bound.
//
// This exists because this node's browser-reachable address is not a libp2p
// listener at all: TLS terminates on the node's own :443 HTTPS server, which
// reverse-proxies /p2p/<peerid> websocket upgrades to the loopback libp2p
// listener. libp2p cannot infer that, so a node fronted by TLS advertised only
// its plain `/ws` addresses — which a browser on an HTTPS origin may not dial
// (mixed content) and which every client therefore discards before dialing.
//
// Returns (nil, nil) when nothing is configured, so the host keeps go-libp2p's
// default address behaviour untouched.
func announceAddrsFactory(announce []string) (func([]multiaddr.Multiaddr) []multiaddr.Multiaddr, []string) {
	extra := make([]multiaddr.Multiaddr, 0, len(announce))
	rendered := make([]string, 0, len(announce))
	for _, entry := range announce {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		ma, err := multiaddr.NewMultiaddr(trimmed)
		if err != nil {
			// Refusing to advertise a malformed address is right, but going
			// silent about it is how a node ends up unreachable with a clean
			// log. Announce addresses are the ONLY browser-dialable path on a
			// TLS-fronted node, so a typo here is an outage.
			log.Errorf("network.announce entry %q is not a valid multiaddr and will NOT be advertised: %v", trimmed, err)
			continue
		}
		extra = append(extra, ma)
		rendered = append(rendered, trimmed)
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return func(addrs []multiaddr.Multiaddr) []multiaddr.Multiaddr {
		out := make([]multiaddr.Multiaddr, 0, len(addrs)+len(extra))
		seen := make(map[string]struct{}, len(addrs)+len(extra))
		for _, a := range append(append([]multiaddr.Multiaddr{}, addrs...), extra...) {
			if a == nil {
				continue
			}
			key := a.String()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, a)
		}
		return out
	}, rendered
}

func (n *Node) init() error {
	if err := n.loadHDWallet(); err != nil {
		return err
	}

	// Generate or load identity key
	privKey, err := n.loadOrCreateKey()
	if err != nil {
		return fmt.Errorf("failed to load identity: %w", err)
	}
	if providerPubKey, err := compressedSecp256k1PublicKey(privKey); err != nil {
		log.Warnf("Module delivery provider public key unavailable: %v", err)
	} else if discoveryCID, err := computeModuleDeliveryDiscoveryCID(providerPubKey); err != nil {
		log.Warnf("Module delivery discovery CID unavailable: %v", err)
	} else {
		n.moduleDeliveryDiscovery = discoveryCID
	}
	if currentTarget, discoverTargets, err := sdnAdvertisementDiscoveryTargets(versioninfo.CurrentAdvertisementFlag, versioninfo.CopySupportedAdvertisementFlags()); err != nil {
		log.Warnf("SDN advertisement discovery targets unavailable: %v", err)
	} else {
		n.sdnAdvertisementTarget = currentTarget
		n.sdnDiscoveryTargets = discoverTargets
	}

	n.flatc = n.loadFlatcConverter(wasm.NewEmbeddedFlatcModule)

	// peers.trusted_import is gone: a new node refuses it; a node updated
	// with its data converts it once it starts (subscription_conversion.go).
	if err := n.checkRemovedTrustedImport(); err != nil {
		return err
	}

	// Initialize validator (uses WASM if available)
	n.validator, err = sds.NewValidator(n.flatc)
	if err != nil {
		return fmt.Errorf("failed to create validator: %w", err)
	}

	// Initialize storage (if not edge mode)
	if n.config.Mode != "edge" {
		storeOpts := []storage.StoreOption{
			storage.WithEngineHotWindow(n.config.Storage.EngineHotWindow),
			storage.WithEngineGenericHotWindow(n.config.Storage.EngineGenericHotWindow),
			storage.WithRowCacheBytes(n.config.Storage.RowCacheBytes),
			storage.WithAuxiliaryReplayChunkBytes(n.config.Storage.AuxiliaryReplayChunkBytes),
			storage.WithPrivateSchemas(n.config.Storage.PrivateSchemas),
			storage.WithDeferredBootRebuilds(),
		}
		// Store format 2 hands storage.max_size to the partition store's
		// quota planner at open (§13); format 1 ignores the option and keeps
		// its periodic GarbageCollectToQuota.
		if maxBytes, qerr := n.config.Storage.ResolveMaxSizeBytes(n.config.Storage.Path); qerr == nil && maxBytes > 0 {
			storeOpts = append(storeOpts, storage.WithQuotaBytes(maxBytes))
		}
		if rc := n.config.Storage.Remote; rc != nil {
			tier, terr := n.openRemoteTier(rc, privKey)
			if terr != nil {
				return fmt.Errorf("storage.remote: %w", terr)
			}
			storeOpts = append(storeOpts, storage.WithRemoteTier(tier))
		}
		n.store, err = storage.NewFlatSQLStore(n.config.Storage.Path, n.validator, storeOpts...)
		if err != nil {
			return fmt.Errorf("failed to create storage: %w", err)
		}
		var publicationSources []storage.PublicationSource
		for _, rule := range n.config.Publishing.AutoPublish {
			if rule.RetainForPublication {
				schema := strings.TrimSuffix(rule.Schema, ".fbs") + ".fbs"
				publicationSources = append(publicationSources, storage.PublicationSource{Schema: schema, Provider: rule.ProviderID, Source: rule.SourceName, ProductSource: rule.CatalogProductSource, CatalogObjectLimit: rule.CatalogObjectLimit})
			}
		}
		for i := range publicationSources {
			for _, rule := range n.config.Publishing.AutoPublish {
				if strings.TrimSuffix(rule.Schema, ".fbs")+".fbs" == publicationSources[i].Schema && strings.TrimSpace(rule.ProviderID) == strings.TrimSpace(publicationSources[i].Provider) && strings.TrimSpace(rule.SourceName) == strings.TrimSpace(publicationSources[i].Source) && rule.CatalogProductSource != "" {
					publicationSources[i].ProductSource = rule.CatalogProductSource
				}
			}
		}
		if err := n.store.ConfigurePublicationSources(publicationSources); err != nil {
			return fmt.Errorf("publication retention: %w", err)
		}
		for _, rule := range n.config.Publishing.AutoPublish {
			schema := strings.TrimSuffix(rule.Schema, ".fbs") + ".fbs"
			for action, batches := range map[string][]string{"requeue": rule.RequeuePublicationBatches, "discard": rule.DiscardPublicationBatches} {
				for _, batch := range batches {
					if err := n.store.ManagePublicationBatch(schema, strings.TrimSpace(rule.ProviderID), strings.TrimSpace(rule.SourceName), batch, action); err != nil {
						return err
					}
				}
			}
			if rule.StopPublicationRetention {
				if err := n.store.StopPublicationRetention(schema, strings.TrimSpace(rule.ProviderID), strings.TrimSpace(rule.SourceName)); err != nil {
					return err
				}
			}
			if len(rule.CatalogExcludeCIDs) > 0 {
				if err := n.store.ExcludeCatalogRecords(strings.TrimSpace(rule.ProviderID), strings.TrimSpace(rule.SourceName), rule.CatalogExcludeCIDs); err != nil {
					return err
				}
			}
		}
		if (!n.config.Publishing.Enabled || len(n.config.Publishing.AutoPublish) == 0) && n.store.PublicationRetentionEnabled() {
			log.Warn("publishing is disabled but durable publication retention remains active; drain pending batches and use stop_publication_retention to stop journaling")
		}
		// Warm derived search indexes so a restarted node serves its first
		// cold search instead of answering SEARCH_INDEX_BUILDING. Builds run
		// one at a time in the background on the store's existing slot.
		go func(store *storage.FlatSQLStore) {
			scheduled, skipped, err := store.WarmFullTextIndexes()
			if err != nil {
				log.Warnf("search index warm-up not scheduled: %v", err)
				return
			}
			log.Infof("search index warm-up scheduled for %d schema(s), %d skipped", len(scheduled), len(skipped))
		}(n.store)

		// Operational retrieval ledger. Its own database file beside the
		// record store — a record-store rebuild must not take the node's
		// retrieval history with it, and metric writes must never contend
		// with the single-writer standards store. A failure here is never
		// fatal: the node runs, the $APPS feed simply has nothing to report.
		if metricsStore, mErr := sourcemetrics.Open(filepath.Dir(n.store.Path())); mErr != nil {
			log.Warnf("Source metrics ledger unavailable (retrieval metrics will not be recorded): %v", mErr)
		} else {
			n.sourceMetrics = metricsStore
			n.installSourceMetricsObservers()
			// A lane that was failing when this daemon stopped is still
			// failing now. The streak is in app_attempts; rebuild the
			// alerts from it so a restart does not hide an outage.
			metricsStore.SetAlerts(n.alerts)
			metricsStore.SeedLaneAlerts()
		}
	}

	// Initialize trusted peer registry from SDS PRR/PGM records.
	var persistence peers.PersistenceProvider
	if n.store != nil {
		persistence, err = peers.NewFlatSQLPersistence(n.store)
		if err != nil {
			log.Warnf("Failed to create FlatSQL peer persistence, using in-memory registry: %v", err)
			persistence = nil
		}
	} else if registryPath := strings.TrimSpace(n.config.Peers.RegistryPath); registryPath != "" {
		if strings.HasSuffix(strings.ToLower(registryPath), ".db") {
			log.Warnf("Ignoring legacy peer registry database path %q; peer registry sidecar databases are disabled", registryPath)
		} else {
			persistence = peers.NewJSONFilePersistence(registryPath)
		}
	}
	n.peerRegistry = peers.NewRegistry(n.config.Peers.StrictMode, persistence)
	n.updateFleet = newUpdateFleet(n.peerRegistry.RecordSeen, n.config.Update.PublishStatus)
	n.updateFleet.reserved = n.configuredStatusAuthor

	// PIN STORE (owner ruling 2026-07-30: a peer that has never been seen may
	// only appear if it was "added manually and 'pinned'"). This is DURABLE and
	// deliberately independent of the registry persistence above — a pin that
	// does not survive a restart is not a pin, and on this node the registry
	// path is a legacy ".db" that the branch above refuses outright, so pins
	// would otherwise have had nowhere to live. See internal/peers/pin.go for
	// why the whole registry is not persisted instead.
	pinPath := peers.PinPathFor(n.config.Peers.RegistryPath)
	if pinPath == "" {
		pinPath = peers.PinPathFor(filepath.Join(strings.TrimSpace(n.config.Storage.Path), "peers.json"))
	}
	pinStore, err := peers.NewPinStore(pinPath)
	if err != nil {
		// LOUD, BUT NOT FATAL — and this is a deliberate proportionality call.
		// A pin file is a DISPLAY surface. Refusing to boot the node because a
		// few hundred bytes of JSON went bad would take sdn.spaceaware.io
		// offline over a peer table, which is out of all proportion to the
		// harm. So: preserve the bad file (NewPinStore renames it aside rather
		// than overwriting it — nothing is lost and it can be recovered by
		// hand), shout in the log, and come up with config pins only. The board
		// then degrades to "config-pinned + connected", which is still honest
		// about every row it shows.
		log.Errorf("PEER PIN STORE UNAVAILABLE at %s: %v — operator pins will not appear on the peer board until this is fixed; config pins are unaffected", pinPath, err)
		pinStore, _ = peers.NewPinStore("")
	}
	n.peerRegistry.SetPinStore(pinStore)
	if pinPath != "" {
		log.Infof("Peer pin store at %s (%d pinned)", pinPath, pinStore.Len())
	}

	n.peerGater = peers.NewTrustedConnectionGater(n.peerRegistry)

	// Hydrate the web-of-trust graph from persisted SDS $TNR/$TRE records in
	// FlatSQL (#3320), verifying PROVIDER_SIGNATURE against the truster's
	// identity key or verified EPM before admitting any edge.
	var trustGraph *trust.Graph
	if n.store != nil {
		if tStore, tErr := trust.NewStoreWithFlatSQL(n.store); tErr == nil {
			verifyEdge := func(rec trust.EdgeRecord) bool {
				if rec.ProviderPeerID == "" || rec.ProviderPeerID != rec.Truster || len(rec.ProviderSignature) == 0 {
					return false
				}
				payload, err := trust.EdgeSigningPayload(rec)
				if err != nil {
					return false
				}
				trusterID, err := peer.Decode(rec.Truster)
				if err != nil {
					return false
				}
				if pub, pkErr := trusterID.ExtractPublicKey(); pkErr == nil && pub != nil {
					if ok, vErr := pub.Verify(payload, rec.ProviderSignature); vErr == nil && ok {
						return true
					}
				}
				var trusterEPM []byte
				if n.epmService != nil {
					trusterEPM = n.epmService.PeerEPMBytes(trusterID)
				}
				if len(trusterEPM) == 0 && n.peerRegistry != nil {
					if tp, pErr := n.peerRegistry.GetPeer(trusterID); pErr == nil && tp != nil {
						trusterEPM = tp.EPMData
					}
				}
				if len(trusterEPM) > 0 {
					if epm.VerifyEPMSignature(trusterEPM) == nil && epm.VerifyDetachedSignature(trusterEPM, payload, rec.ProviderSignature) == nil {
						return true
					}
				}
				return false
			}
			if loaded, lErr := tStore.LoadVerifiedGraph(verifyEdge); lErr == nil && loaded != nil {
				trustGraph = loaded
			} else if lErr != nil {
				log.Warnf("Could not hydrate trust graph from FlatSQL $TNR/$TRE: %v", lErr)
			}
		}
	}
	if trustGraph == nil {
		trustGraph, _ = peers.BuildTrustGraph(nil)
	}
	n.peerRegistry.SetTrustGraph(trustGraph)

	// Task D2: auto-subscribe/backfill on promotion to Full trust, and
	// undo it on demotion below Full. Registered here (registration is
	// synchronous) even though n.tipQueue/n.store are not created yet —
	// the handler closes over n and only reads those fields when a trust
	// change actually fires, which cannot happen before init() returns.
	n.peerRegistry.OnTrustChange(n.handleTrustLevelChange)

	// Log trusted peer mode
	if n.config.Peers.StrictMode {
		log.Infof("Trusted peer strict mode ENABLED - only registry peers allowed")
	} else {
		log.Infof("Trusted peer strict mode disabled - unknown peers allowed with Standard trust")
	}

	// Add configured trusted peers to registry.
	//
	// A config trusted peer IS A PIN: the operator wrote it into a file, so it
	// keeps its seat on the peer board whether or not it is reachable, and the
	// board marks it as owned by that file. The note carries the REAL path and
	// key — the owner asked "what does the first row 'config trusted peer'
	// mean?" about a row that told him to go change a config entry without
	// saying which file or which key.
	configPinNote := "peers.trusted_peers"
	if src := strings.TrimSpace(n.config.SourcePath); src != "" {
		configPinNote = src + " · peers.trusted_peers"
	}
	for _, peerAddr := range n.config.Peers.TrustedPeers {
		addrInfo, err := peer.AddrInfoFromString(peerAddr)
		if err != nil {
			log.Warnf("Invalid trusted peer address %s: %v", peerAddr, err)
			continue
		}
		// NO MANUFACTURED NAME. This was literally `Name: "Config Trusted
		// Peer"`, which the board then rendered as the peer's DN — the owner
		// read it as the row's identity and asked what it meant. A peer's name
		// comes from its EPM or from an operator; when there is none, the board
		// shows the short peer id and says where the row came from instead.
		tp := &peers.TrustedPeer{
			ID:         addrInfo.ID,
			Addrs:      addrInfo.Addrs,
			TrustLevel: peers.Trusted,
		}
		if err := upsertConfiguredTrustedPeer(n.peerRegistry, tp); err != nil {
			log.Warnf("Failed to add trusted peer %s: %v", addrInfo.ID, err)
		}
		addrStrings := make([]string, 0, len(addrInfo.Addrs))
		for _, a := range addrInfo.Addrs {
			addrStrings = append(addrStrings, a.String())
		}
		pinStore.DeclareConfigPin(addrInfo.ID, addrStrings, configPinNote)
	}

	// AutoTLS (connector, see autotls.go): built BEFORE the listen addresses
	// are parsed because enabling it adds a `/tls/sni/*.<domain>/ws` address
	// per plain TCP listener, and before the host because the websocket
	// transport needs its TLS config at construction time.
	autoTLSCertMgr, err := newAutoTLSCertManager(n.config.Network.AutoTLS, n.config.Storage.Path)
	if err != nil {
		return err
	}
	configuredListen := n.config.Network.Listen
	if autoTLSCertMgr != nil {
		configuredListen = withAutoTLSListenAddrs(configuredListen, autoTLSDomain(n.config.Network.AutoTLS))
		log.Infof("AutoTLS enabled: listening on %v", configuredListen)
	}

	// Parse listen addresses
	listenAddrs := make([]multiaddr.Multiaddr, 0, len(configuredListen))
	for _, addr := range configuredListen {
		ma, err := multiaddr.NewMultiaddr(addr)
		if err != nil {
			return fmt.Errorf("invalid listen address %s: %w", addr, err)
		}
		listenAddrs = append(listenAddrs, ma)
	}

	// Create connection manager under the resolved peer admission policy.
	//
	// The watermarks are NOT free parameters: they were `NewConnManager(1000,
	// MaxConns)`, a hard-coded low water against a configured high water, which
	// on a default config is low == high (no band — the node lives permanently
	// AT its watermark, the observed host-01 state) and on celestrak.eth's
	// max_connections: 64 is low > high, which go-libp2p does not validate and
	// which makes the manager never trim at all. See
	// peer_admission_policy.go for the measurement behind this.
	admissionPolicy := resolveAdmissionPolicy(n.config.Network)
	connMgr, err := connmgr.NewConnManager(
		admissionPolicy.LowWater,
		admissionPolicy.HighWater,
		connmgr.WithGracePeriod(admissionPolicy.GracePeriod),
		connmgr.WithSilencePeriod(admissionPolicy.SilencePeriod),
	)
	if err != nil {
		return fmt.Errorf("failed to create connection manager: %w", err)
	}
	log.Info(admissionPolicy.Summary())
	resourceManager, err := newNodeResourceManager(
		resourceAllowlist(n.config.Network.Bootstrap, n.config.Peers.TrustedPeers),
		admissionPolicy.HighWater,
	)
	if err != nil {
		return fmt.Errorf("failed to create libp2p resource manager: %w", err)
	}
	hostCreated := false
	defer func() {
		if !hostCreated {
			_ = resourceManager.Close()
		}
	}()

	// The node's one libp2p host is Kubo's (internal/kubo): Kubo builds it
	// from the options below and the node key, and runs its own DHT on it.
	// Bandwidth counter (M1 node-status capability, caps/nodestatus.go):
	// purely additive instrumentation via libp2p.BandwidthReporter — it does
	// not change any existing host behavior, only records byte counters the
	// node_status_read.status hostcall (and its background sparkline
	// sampler, see runBandwidthHistorySampler) later reads back.
	n.bandwidthCounter = libp2pmetrics.NewBandwidthCounter()
	var autoTLSTLSConfig *tls.Config
	if autoTLSCertMgr != nil {
		// Secure WebSockets: TLS 1.3 with X25519MLKEM768 only (#1629).
		autoTLSTLSConfig = tlsmgr.ApplyPQPolicy(autoTLSCertMgr.TLSConfig())
	}
	hostOptions := append([]libp2p.Option{
		libp2p.UserAgent(kubo.AgentVersion(versioninfo.AgentVersion)),
		libp2p.ListenAddrs(listenAddrs...),
	}, HostTransportOptions(autoTLSTLSConfig)...)
	// Public relay service. "always" wires it at construction; "auto" — the
	// default — waits for AutoNAT to say this node is publicly reachable and
	// then starts it (startAutoRelayService), because a node behind NAT cannot
	// relay for anyone and should not advertise that it can.
	switch n.config.Network.EnableRelay {
	case config.RelayModeAlways:
		// BOUNDED, exactly as the auto path is. This used to be a bare
		// EnableRelayService(), i.e. relay.DefaultResources(): 128 reservations
		// and 16 circuits per peer, four times and twice what the auto path
		// deliberately caps at. `enable_relay: true` parses to this mode, and
		// true is what the deploy docs and the production configs carry — so
		// the one mode operators actually select was the unbounded one.
		//
		// Unbounded relay is not hypothetical here: it is what pinned host-01
		// at 98.5% CPU with ~780 inbound connections from ~700 IPs on
		// 2026-08-08. The limits exist because of that day; choosing "always"
		// asks for the service to run regardless of reachability, not for the
		// caps to come off.
		hostOptions = append(hostOptions, libp2p.EnableRelayService(n.relayOptions()...))
		log.Warnf(
			"Circuit-relay HOP service ENABLED unconditionally (network.enable_relay: always): this node relays for "+
				"arbitrary peers whether or not it is reachable. Donated CPU and bandwidth, bounded to %d reservations "+
				"and %d circuits per peer.",
			relayResources().MaxReservations, relayResources().MaxCircuits,
		)
	case config.RelayModeNever:
		log.Infof("Circuit-relay HOP service disabled (network.enable_relay: never); this node can still dial THROUGH relays")
	default:
		log.Infof("Circuit-relay HOP service in AUTO mode: it starts if AutoNAT reports this node publicly reachable, " +
			"so the nodes that CAN carry firewalled peers do. Set network.enable_relay: never to opt out.")
	}
	if announceFactory, announced := announceAddrsFactory(n.config.Network.Announce); announceFactory != nil {
		hostOptions = append(hostOptions, libp2p.AddrsFactory(announceFactory))
		log.Infof("Advertising %d configured announce address(es): %s", len(announced), strings.Join(announced, ", "))
	}
	if autoTLSCertMgr != nil {
		// Rewrites the wildcard SNI listen address into the concrete
		// `<ip-with-dashes>.<peerid>.libp2p.direct` address this node
		// ADVERTISES — the address a browser (and delegated routing) actually
		// sees. Without it the node listens on a browser-dialable socket and
		// tells nobody about it.
		hostOptions = append(hostOptions, libp2p.AddrsFactory(autoTLSCertMgr.AddressFactory()))
	}
	hostOptions = append(hostOptions,
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
		libp2p.ConnectionManager(connMgr),
		libp2p.ResourceManager(resourceManager),
		libp2p.EnableHolePunching(),
		// CLIENT side only: this node may always DIAL through someone else's
		// relay. Serving as a relay for strangers is the separate, config-gated
		// decision immediately below.
		libp2p.EnableRelay(),
		libp2p.EnableAutoRelayWithPeerSource(
			func(ctx context.Context, _ int) <-chan peer.AddrInfo {
				return n.autoRelayPeerChan
			},
			autorelay.WithMinInterval(0),
		),
		libp2p.NATManager(natWatchdogConstructor(&n.natWatchdog)),
		libp2p.EnableNATService(),
		libp2p.BandwidthReporter(n.bandwidthCounter),
	)
	apiAddr, gatewayAddr, err := kuboNewRepoAddrs(n.config.Admin)
	if err != nil {
		return err
	}
	kuboRemote, err := n.openKuboRemoteBlocks(n.config.Storage.KuboRemote, privKey)
	if err != nil {
		return fmt.Errorf("failed to configure Kubo R2 blockstore: %w", err)
	}
	n.kubo, err = kubo.Start(n.ctx, kubo.Config{
		RepoPath:    kuboRepoPath(n.config),
		Key:         privKey,
		HostOptions: hostOptions,
		// Trust-based connection gating, ANDed with Kubo's own gate.
		Gate:        n.peerGater,
		DHT:         kuboDHTMode(n.dhtParticipation()),
		Bootstrap:   kuboBootstrap(n.config.Network.Bootstrap, n.config.Peers.EnableDHT),
		APIAddr:     apiAddr,
		GatewayAddr: gatewayAddr,
		// Kubo's periodic garbage collection (storage.kubo_gc, on unless the
		// config says false). It keeps the pins and the publications still in
		// use: those of each lane's current batch, which a follower does not
		// pin and its readers fetch from this repository.
		GC: n.config.Storage.KuboGCEnabled(),
		GCKeep: func() ([]string, error) {
			return n.kuboGCKeepCIDs()
		},
		RemoteBlocks: kuboRemote,
		Logf:         log.Infof,
	})
	if err != nil {
		return fmt.Errorf("failed to start the node's Kubo: %w", err)
	}
	hostCreated = true
	n.host = n.kubo.Host()
	n.dht = n.kubo.WANDHT()
	kuboClientURLs(&n.config.Admin, n.kubo)
	// A publication whose files retention removed still lists as available,
	// and read-shard and read-index serve it, while the repository holds its
	// content in full (storage/dataset_publication_content.go).
	if n.store != nil {
		n.store.SetPublicationContent(n.kubo)
		n.store.SetRecordIdentity(n.PQIdentity)
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.kubo.MonitorBitswapSends(n.ctx, n.alerts)
	}()
	if autoTLSCertMgr != nil {
		autoTLSCertMgr.ProvideHost(n.host)
		if err := autoTLSCertMgr.Start(); err != nil {
			return fmt.Errorf("start autotls certificate manager: %w", err)
		}
		n.autoTLSCertMgr = autoTLSCertMgr
		log.Infof("AutoTLS certificate manager started (domain %s)", autoTLSDomain(n.config.Network.AutoTLS))
	}
	go n.feedAutoRelayCandidates(n.ctx)
	if n.config.Network.EnableRelay == config.RelayModeAuto {
		go n.runAutoRelayService(n.ctx)
	}
	metrics.SetPeerCountFunc(func() int { return len(n.host.Network().Peers()) })

	// PEER ADMISSION: protect the set that must never be gated out, then start
	// the SDN-protocol reputation tagger.
	//
	// Both halves are required for the trim to be SAFE. Without protection a
	// trim can evict host-02, a browser mid-/p2p/-session or the module-publish
	// lane exactly as readily as a DHT crawler — nothing in this node had ever
	// called Protect(). Without tagging every peer has value 0 and go-libp2p's
	// value-ordered trim has nothing to order by.
	n.peerAdmission = newPeerAdmissionController(admissionPolicy, connMgr, n.peerRegistry)
	n.peerAdmission.ProtectFleet(
		n.config.Network.Bootstrap,
		n.config.Peers.TrustedPeers,
		pinStore.List(),
	)
	n.peerRegistry.OnTrustChange(n.peerAdmission.HandleTrustChange)
	// THE BROWSER SIGNAL (task sdn-ws-upgrade-regression-82cdbf50). Without it
	// the trim evicts every browser on the :443 websocket tunnel first, because
	// an sdn-js browser registers no stream handlers and so advertises nothing
	// but libp2p commons. Topic membership is what makes it OURS.
	n.peerAdmission.SetTopicMembers(n.sdnTopicMembers)
	if stats := n.peerAdmission.Stats(); stats.Enabled {
		n.peerAdmission.AttachNetwork(n.host)
		log.Infof("Peer admission: %d peers protected from trimming (bootstrap + config trusted + pins + registry trust >= %s); browser-transport protection cap=%d",
			stats.ProtectedPeers, stats.ProtectTrustLevel, stats.BrowserProtectCap)
		go func() {
			if err := n.peerAdmission.Run(n.ctx, n.host); err != nil && !errors.Is(err, context.Canceled) {
				log.Warnf("Peer admission reputation tagger stopped: %v — SDN peers will no longer outrank anonymous churn in connection-manager trims", err)
			}
		}()
	}

	// Phase C6: anchor this node's own peer ID as the rooted web-of-trust
	// root now that the libp2p host exists. Without it the rooted validity
	// computation fail-safes to "never valid".
	n.peerRegistry.SetRootIdentity(n.host.ID())

	// Create GossipSub with bounded dynamic relay for operational & channel topics (#2797).
	opsRelay := newOpsPubSubRelay(n.ctx)
	n.pubsub, err = newGossipSub(n.ctx, n.host, pubsub.WithRawTracer(opsRelay))
	if err != nil {
		return fmt.Errorf("failed to create pubsub: %w", err)
	}
	opsRelay.Start(n.pubsub)

	// Setup protocol handler with message limits from config
	limits := protocol.MessageLimits{
		MaxMessageSize: n.config.Network.MaxMessageSize,
		MaxSchemaName:  n.config.Network.MaxSchemaName,
		MaxQuerySize:   n.config.Network.MaxQuerySize,
	}
	// Use defaults if not configured
	if limits.MaxMessageSize <= 0 {
		limits.MaxMessageSize = 10 * 1024 * 1024 // 10MB
	}
	if limits.MaxSchemaName <= 0 {
		limits.MaxSchemaName = 256
	}
	if limits.MaxQuerySize <= 0 {
		limits.MaxQuerySize = 4 * 1024 // 4KB
	}

	// Log security status at startup
	log.Infof("SECURITY: SDS message auth mode = transport-authenticated streams (no detached payload signatures)")

	// Create rate limiter for DoS protection
	var rateLimiter *protocol.PeerRateLimiter
	if n.config.Network.MaxMessagesPerSecond > 0 || n.config.Network.MaxMessagesPerMinute > 0 {
		rateLimitConfig := protocol.RateLimitConfig{
			MaxMessagesPerSecond: n.config.Network.MaxMessagesPerSecond,
			MaxMessagesPerMinute: n.config.Network.MaxMessagesPerMinute,
			Burst:                n.config.Network.RateLimitBurst,
		}
		// Apply defaults if not configured
		if rateLimitConfig.MaxMessagesPerSecond <= 0 {
			rateLimitConfig.MaxMessagesPerSecond = 100
		}
		if rateLimitConfig.MaxMessagesPerMinute <= 0 {
			rateLimitConfig.MaxMessagesPerMinute = 1000
		}
		if rateLimitConfig.Burst <= 0 {
			rateLimitConfig.Burst = 50
		}
		rateLimiter = protocol.NewPeerRateLimiter(rateLimitConfig)
	}

	n.protocol = protocol.NewSDSExchangeHandlerWithOptions(n.store, n.validator, limits, rateLimiter)
	n.protocol.SetPushAuthorizer(n.mayAcceptPush)
	n.protocol.SetGossipRecordAdmitter(n.gossipRecordAdmitted)
	n.protocol.SetPrivateReadAuthorizer(n.mayReadPrivate)
	n.protocol.SetPubSubPNMHandler(n.handleDatasetPublicationPNM)
	n.tipQueue = n.buildTipQueue()
	n.host.SetStreamHandler(protocol.SDSProtocolID, n.protocol.HandleStream)
	epm.RegisterPeerDirectory(n.host, n.peerRegistry).SetAdvertisementSource(n.SDNAdvertisementFlagsByPeer, n.SDNAdvertisementAddrsByPeer)
	if n.store != nil {
		n.flatsqlSync = protocol.NewFlatSQLSyncHandler(n.store).SetPrivateReadAuthorizer(n.mayReadPrivate).SetFollowTrust(n.followTrusted)
		if n.config != nil {
			storageConfig := n.config.Storage
			n.flatsqlSync.SetPrivatePublicationLanes(storageConfig.IsPrivatePublicationLane)
		}
		n.flatsqlSync.Register(n.host)
		n.follows = newFollowManager(n, filepath.Dir(n.store.ArchiveOutputDir()))
	}
	n.host.SetStreamHandler(protocol.IDExchangeProtoID, protocol.HandleLegacyIDExchange)
	n.host.SetStreamHandler(protocol.ChatProtoID, protocol.HandleLegacyChat)

	// Initialize EPM (Entity Profile Message) service for node identity cards.
	basePath := filepath.Dir(n.config.Storage.Path)
	storageBasePath := strings.TrimSpace(n.config.Storage.Path)

	// Module capability policy (loop B1 — defensive hardening, FAIL CLOSED):
	// operator-controlled allowlist of sensitive module-manifest
	// capabilities, consulted by every modulert.NewModule call below via
	// buildModuleNodeContextWithPolicy. A missing/unreadable policy file is
	// a fresh node with an empty policy (default-deny for sensitive caps,
	// not a fatal error) — see capability_policy.go.
	capPolicyPath := strings.TrimSpace(os.Getenv("SDN_MODULE_CAPABILITY_POLICY_PATH"))
	if capPolicyPath == "" && storageBasePath != "" {
		capPolicyPath = modulert.DefaultCapabilityPolicyPath(storageBasePath)
	}
	if capPolicyStore, err := modulert.NewCapabilityPolicyStore(capPolicyPath); err != nil {
		log.Warnf("Module capability policy unavailable (%v); sensitive module capabilities will be denied", err)
	} else {
		n.capabilityPolicy = capPolicyStore
	}

	// Module publication-signature policy (seal council / owner ruling
	// 2026-07-30): the publisher key IS the node key, trust is priced by the
	// Adversarial-Security bond on that key's derived chain addresses, and
	// this binary — which the council found had NO policy attached at all
	// (nil == no verification) — now always attaches one. It lands in
	// REPORT-ONLY: verify everything, log every would-be rejection under the
	// token "module_signature_observe", refuse nothing. See
	// module_signature_policy.go and SDN_MODULE_SIGNATURE_ENFORCE.
	n.moduleSignaturePolicy = n.buildModuleSignaturePolicy()

	var xpubStr string
	if n.identityBundle != nil {
		xpubStr = n.identityBundle.XPub
	}
	// Initialize publication log service for PLG/PLH hash-chained logs.
	var signingKey crypto.PrivKey
	if n.identity != nil {
		signingKey = n.identity.SigningPrivKey
	}
	n.logService = logservice.NewService(n.store, signingKey, n.host.ID().String())

	// Register sync handler for MsgSyncLog requests.
	syncHandler := logservice.NewSyncHandler(n.store)
	n.protocol.SetSyncHandler(syncHandler)

	// The pin policy, before anything below adds or pins content.
	var pinLedger pinpolicy.Ledger
	if n.store != nil {
		pinLedger = n.store
	}
	n.pins, err = pinpolicy.New(n.config.Admin.IPFSAPIURL, pinLedger)
	if err != nil {
		return err
	}

	n.epmService = epm.NewService(n.identity, n.peerRegistry, n.host.ID(), xpubStr, basePath)
	n.epmService.SetTransportKey(privKey)
	if n.store != nil {
		n.store.SetRecordSigner(n.epmService.RecordSigner)
	}
	if ttlStore, ttlErr := epm.OpenTTLStore(basePath, epm.DefaultPeerEPMTTL); ttlErr != nil {
		log.Warnf("Peer EPM 30-day TTL CID store unavailable (non-fatal): %v", ttlErr)
	} else {
		n.epmTTLStore = ttlStore
		n.epmService.SetTTLStore(ttlStore)
		ttlStore.StartHourlySweep(n.ctx)
	}
	if n.store != nil {
		n.epmService.SetProfileStore(n.store)
	}
	// #1629: the EPM carries the ML-DSA-65 and X25519+ML-KEM-768 keys and is
	// signed with ML-DSA-65.
	if id, err := n.PQIdentity(); err == nil {
		if err := n.epmService.SetPQIdentity(id); err != nil {
			log.Warnf("EPM post-quantum identity: %v", err)
		}
		id.Zero()
	} else if n.identity != nil {
		log.Warnf("EPM post-quantum identity unavailable: %v", err)
	}
	if err := n.epmService.Init(); err != nil {
		log.Warnf("EPM service initialization failed (non-fatal): %v", err)
	} else {
		// Pin the node's own $EPM as NODE_EPM in the TTL store + Kubo pinset (#3357).
		if nodeEPM := n.epmService.GetNodeEPM(); len(nodeEPM) > 0 {
			if nodeCID, cidErr := epm.ComputeEPMCID(nodeEPM); cidErr == nil {
				if n.epmTTLStore != nil {
					_ = n.epmTTLStore.PutPeerEPM(n.host.ID().String(), nodeCID, nodeEPM, "", n.epmService.RevisionSeq(), time.Now().UTC())
					var kuboPinner func(context.Context, []byte) (string, error)
					if nodeScope := n.pins.Scope(pinpolicy.NodeEPM, ""); nodeScope.Configured() {
						kuboPinner = nodeScope.PutBlock
					}
					if pinErr := n.epmTTLStore.PromotePin(n.ctx, nodeCID, "NODE_EPM", kuboPinner); pinErr != nil {
						log.Warnf("Could not promote NODE_EPM %s pin: %v", nodeCID, pinErr)
					}
				} else if nodeScope := n.pins.Scope(pinpolicy.NodeEPM, ""); nodeScope.Configured() {
					if _, pinErr := nodeScope.PutBlock(n.ctx, nodeEPM); pinErr != nil {
						log.Warnf("Could not pin NODE_EPM %s in Kubo: %v", nodeCID, pinErr)
					}
				}
			}
		}
		if apiURL := strings.TrimSpace(n.config.Admin.IPFSAPIURL); apiURL != "" {
			n.epmService.SetCIDFetcher(func(ctx context.Context, cidStr string) ([]byte, error) {
				return FetchBlock(ctx, apiURL, cidStr, epm.MaxEPMSize)
			})
		}
		n.epmService.RegisterProtocol(n.host)
		n.epmService.SetOnPeerEPMStored(func(pid peer.ID, epmBytes []byte) {
			if n.directorySvc != nil && len(epmBytes) > 0 {
				if info, err := discoveredNodeEPMJSON(epmBytes, pid); err == nil {
					epmCID, _ := epm.ComputeEPMCID(epmBytes)
					_ = n.directorySvc.UpsertNodeEPMJSON(info, epmCID, "epm-exchange")
				}
			}
			n.notifyPeerEPMUpdated()
		})
	}
	n.initAccountRouter()
	if n.store != nil {
		n.directorySvc = directory.NewService(n.store)
		n.directorySvc.SetLocalPeerID(n.host.ID().String())
		if err := n.indexLocalNodeEPM(); err != nil {
			log.Warnf("Failed to index local node EPM: %v", err)
		}
	}
	n.startIdentifyEPMSubscriber()
	n.host.Network().Notify(&epmExchangeNotifee{node: n})
	n.requestEPMFromConnectedPeers("peer-connect")

	if n.store != nil {
		entStore, entErr := license.NewEntitlementStore(n.store, n.host.ID().String())
		if entErr != nil {
			log.Warnf("Entitlement store initialization failed (compute offload will fail closed): %v", entErr)
		} else {
			n.entitlements = entStore
		}
	}

	// Initialize runtime plugins.
	n.plugins = plugins.New()
	if err := n.plugins.Register(ailogplugin.New()); err != nil {
		log.Warnf("Failed to register plugin %q: %v", ailogplugin.ID, err)
	}
	// $PMM provider module manifest. Registered here rather than wired into the
	// daemon's mux because plugins.Manager.RegisterRoutes is already mounted on
	// it, so the whole surface costs one Register call. It publishes nothing
	// unless a module catalog is present.
	if err := n.plugins.Register(newPMMPlugin(n)); err != nil {
		log.Warnf("Failed to register plugin %q: %v", PMMPluginID, err)
	}

	runtimeIPFSAPIURL := n.resolveRuntimeIPFSAPIURL()
	if runtimeIPFSAPIURL != "" && strings.TrimSpace(n.config.Admin.IPFSAPIURL) == "" {
		log.Infof("Using detected local Kubo API for module runtime capabilities: %s", runtimeIPFSAPIURL)
	}
	go n.reachability.run(n.ctx, n.host, runtimeIPFSAPIURL)

	pluginCtx := plugins.RuntimeContext{
		Host:         n.host,
		DHT:          n.dht,
		BaseDataPath: storageBasePath,
		PeerID:       n.host.ID().String(),
		IPFSAPIURL:   runtimeIPFSAPIURL,
		Mode:         n.config.Mode,
	}
	if _, wrappingKey, err := n.moduleRuntimeKeySlots(); err != nil {
		log.Warnf("Module runtime encryption key unavailable: %v", err)
	} else if len(wrappingKey) == pqcrypto.HybridSeedSize {
		pluginCtx.NodeEncryptionKey = wrappingKey
	} else if envNodeEncKey := strings.TrimSpace(os.Getenv("SDN_DEV_NODE_ENCRYPTION_KEY_HEX")); envNodeEncKey != "" {
		// moduleRuntimeKeySlots already takes a well-formed override; reaching
		// here means it was not one.
		log.Warnf("SDN_DEV_NODE_ENCRYPTION_KEY_HEX ignored: it must be the %d-byte X25519+ML-KEM-768 seed in hex", pqcrypto.HybridSeedSize)
	}

	// Register the unified licensing runtime, then publish encrypted catalog
	// modules through it so the delivery path matches the browser shim flow.
	// Every failure on this path is recorded via recordModuleLoadFailure so a
	// node that boots WITHOUT its licensing module says so loudly (ERROR log
	// + ModuleLoadFailures surface) instead of a WARN buried at boot.
	var licensingModule *modulert.Module
	licensingAttempted := false
	if reg, regErr := n.loadPluginRegistry(); regErr != nil {
		log.Warnf("Plugin registry unavailable: %v", regErr)
	} else if reg != nil {
		n.pluginRegistry = reg
		// Join the declared module families in BEFORE anything publishes a
		// $PLG descriptor below, so the boot-time publication carries the same
		// category the listings endpoint will later serve.
		n.applyModuleCatalogPluginTypes(reg)

		if n.shouldLoadLicensingFromCatalog(reg) {
			licensingAttempted = true
			nodeCtx, err := n.buildModuleNodeContextWithPolicy()
			if err != nil {
				log.Warnf("Failed to build module node context: %v", err)
			} else {
				capReg := n.buildCapRegistry()
				wasmBytes, err := reg.DecryptBundle(licensingModuleID)
				if err != nil {
					n.recordModuleLoadFailure("catalog-decrypt", licensingModuleID, err)
				} else if mod, err := modulert.NewModule(wasmBytes, capReg, nodeCtx); err != nil {
					n.recordModuleLoadFailure("catalog-load", licensingModuleID, err)
				} else {
					licensingModule = mod
				}
			}
		}
	}

	// Register a fallback module-sdk WASM from explicit path.
	// This uses the generic modulert runner — no plugin-type-specific Go code.
	if licensingModule == nil {
		if wasmPath := n.findKeyBrokerWasmPath(); wasmPath != "" {
			licensingAttempted = true
			kbBytes, decryptedEnvelope, loadErr := n.loadKeyBrokerWASMBytes(wasmPath)
			if loadErr != nil {
				n.recordModuleLoadFailure("fallback-read", wasmPath, loadErr)
			} else {
				kbHash := sha256.Sum256(kbBytes)
				if decryptedEnvelope {
					log.Infof("WASM module loaded (decrypted): %s (sha256: %s)", wasmPath, hex.EncodeToString(kbHash[:]))
				} else {
					log.Infof("WASM module loaded: %s (sha256: %s)", wasmPath, hex.EncodeToString(kbHash[:]))
				}

				nodeCtx, err := n.buildModuleNodeContextWithPolicy()
				if err != nil {
					log.Warnf("Failed to build module node context: %v", err)
				} else {
					capReg := n.buildCapRegistry()
					mod, err := modulert.NewModule(kbBytes, capReg, nodeCtx)
					if err != nil {
						n.recordModuleLoadFailure("fallback-load", wasmPath, err)
					} else {
						licensingModule = mod
						log.Infof("Unified licensing module loaded from %s", wasmPath)
					}
				}
			}
		}
	}

	if licensingModule != nil {
		if n.pluginRegistry != nil {
			licensingCopies.use(n.pins, licensingModule.ID())
			if err := bootstrapLicensingModule(licensingModule, n.pluginRegistry); err != nil {
				log.Warnf("Licensing module bootstrap completed with errors: %v", err)
				log.Warnf("licensing module: Kubo copies of old module versions are kept until the whole catalog publishes")
			} else {
				// Every published version's copy is in the book: what Kubo
				// still holds for other versions is let go of.
				go dropStaleLicensingCopies(n.ctx, n.kubo.HoldGC)
			}
			n.licensingHealer = newLicensingHealer(n.ctx, licensingModule, n.pluginRegistry, n.kubo.HoldGC)
			n.licensingHealer.watch()
		}
		if err := n.plugins.Register(licensingModule); err != nil {
			n.recordModuleLoadFailure("register", licensingModule.ID(), err)
		} else {
			log.Infof("Unified licensing module registered")
		}
	}
	// Boot check (task sdn-licensing-module-load): a licensing artifact was
	// present (catalog entry or explicit/fallback wasm path) but no licensing
	// module is running — say so in one unmissable line beyond the per-stage
	// failures above.
	if licensingModule == nil && licensingAttempted {
		log.Errorf("SDN BOOT CHECK: licensing module is NOT running — %d load failure(s) recorded; module delivery/licensing surface is DOWN on this node (see /api/node/info module_load_failures)", len(n.ModuleLoadFailures()))
	}
	n.licensingModule = licensingModule
	n.registerModulePublishHandler()

	// Register the remaining on-disk plugin-catalog modules with the plugin
	// manager so their manifest `timers`/cron blocks get scheduled by the
	// StartAll call below. This must run AFTER the licensing module is
	// registered (so registerCatalogPlugins' already-registered guard skips
	// it, avoiding a double registration) and BEFORE StartAll (so registered
	// modules are actually started and their cron methods scheduled).
	//
	// Regression fix: this call was dropped in b2343a0e ("feat: route
	// licensing bootstrap through wasm runtime"), which replaced the
	// catalog-driven load path with a licensing-module-only static path. The
	// net effect was that a node with modules staged in
	// <storage.path>/license/plugins/catalog.json parsed the catalog (via
	// loadPluginRegistry above) but never registered or ran anything from it,
	// so no catalog module ever reached the scheduler. Failures here are
	// non-fatal by contract: a bad module in the
	// catalog must never take the node down (registerCatalogPlugins collects
	// per-module errors, marks each failing module's runtime status "error",
	// and returns them joined; we log and continue).
	if n.pluginRegistry != nil {
		if err := n.registerCatalogPlugins(n.pluginRegistry, pluginCtx); err != nil {
			log.Warnf("Plugin catalog runtime registration completed with errors: %v", err)
		}
	}

	n.restoreCustomerModules()

	// Initialize flow runtime manager and load installed flows.
	if n.config.Flows.Enabled {
		flowCaps := flowrt.HandlerMap{}
		if n.config.Admin.IPFSAPIURL != "" {
			ipfsHandlers := capabilities.NewIPFSHandlers(capabilities.IPFSConfig{
				APIURL: n.config.Admin.IPFSAPIURL,
				Pins:   n.pins,
			})
			flowCaps = flowCaps.Merge(ipfsHandlers)
		}
		if n.store != nil {
			storageHandlers := capabilities.NewStorageHandlersWithProducer(n.store, n.host.ID().String())
			flowCaps = flowCaps.Merge(storageHandlers)
		}

		fm, err := flowrt.NewFlowManager(n.config.Flows, n.plugins, flowCaps)
		if err != nil {
			log.Warnf("Failed to create flow manager: %v", err)
		} else {
			n.flowManager = fm
			// Flow BUNDLES are admitted through the same publication-signature
			// gate as modules (flowrt calls modulert.EnforceModuleSignaturePolicy),
			// but only if the manager has been handed the policy. The council
			// found SetModuleSignaturePolicy had ZERO callers repo-wide, which
			// left the flow admit path inert even on nodes that gated modules.
			fm.SetModuleSignaturePolicy(n.moduleSignaturePolicy)
			log.Info("Flow manager initialized; installed flow WASM modules load only on explicit start or lazy HTTP request")
		}
	}

	if err := n.plugins.StartAll(n.ctx, pluginCtx); err != nil {
		log.Warnf("Plugin startup completed with errors: %v", err)
	}
	n.initComputeService()

	return nil
}

// buildModuleNodeContextWithPolicy is buildModuleNodeContext plus the
// operator capability policy (loop B1). buildModuleNodeContext itself lives
// in licensing_bootstrap.go (owned by another in-flight task); every
// modulert.NewModule call site in this file must go through this wrapper
// instead, so the policy is consistently attached regardless of which
// caller builds the NodeContext.
func (n *Node) buildModuleNodeContextWithPolicy() (*modulert.NodeContext, error) {
	nodeCtx, err := n.buildModuleNodeContext()
	if err != nil {
		return nil, err
	}
	if nodeCtx != nil {
		nodeCtx.CapabilityPolicy = n.capabilityPolicy
		// The publication-signature gate, attached on the SAME path and for
		// the same reason as the capability policy: every modulert.NewModule
		// call in this file routes through this wrapper, so the gate cannot
		// be missed by whichever caller happens to build the NodeContext.
		// This is the wiring the seal council found absent (node.go:790-799
		// attached only CapabilityPolicy).
		nodeCtx.ModuleSignaturePolicy = n.moduleSignaturePolicy
	}
	return nodeCtx, nil
}

func (n *Node) loadPluginRegistry() (*license.PluginRegistry, error) {
	baseDataPath := strings.TrimSpace(n.config.Storage.Path)
	pluginRoot := strings.TrimSpace(os.Getenv("SDN_PLUGIN_ROOT"))
	if pluginRoot == "" {
		pluginRoot = license.DefaultPluginRoot(baseDataPath)
	}

	reg, err := license.LoadPluginRegistry(pluginRoot)
	if err != nil {
		return nil, fmt.Errorf("load plugin registry from %q: %w", pluginRoot, err)
	}
	if reg == nil {
		return nil, nil
	}
	if reg.Count() > 0 {
		log.Infof("Loaded %d plugin catalog entry(s) from %s", reg.Count(), pluginRoot)
	}
	// Point the delivery-lane audit at the daemon log and give it the policy
	// table, so every licensing frame that crosses the boundary is logged
	// with the policy actually in force for that module.
	license.SetGrantAuditSink(
		func(line string) { log.Infof("%s", line) },
		reg.EffectiveGrantPolicy,
	)
	return reg, nil
}

func (n *Node) shouldLoadLicensingFromCatalog(reg *license.PluginRegistry) bool {
	if reg == nil {
		return false
	}
	if _, ok := reg.Get(licensingModuleID); !ok {
		return false
	}
	return strings.TrimSpace(n.findKeyBrokerWasmPath()) == ""
}

func (n *Node) findPluginDecryptPrivateKey() ([]byte, error) {
	_, wrappingKey, err := n.moduleRuntimeKeySlots()
	if err != nil {
		return nil, err
	}
	if len(wrappingKey) == pqcrypto.HybridSeedSize {
		return wrappingKey, nil
	}

	return nil, nil
}

func upsertConfiguredTrustedPeer(registry *peers.Registry, configured *peers.TrustedPeer) error {
	if registry == nil || configured == nil {
		return nil
	}
	if err := registry.AddPeer(configured); err == nil {
		return nil
	} else if err != peers.ErrPeerAlreadyExists {
		return err
	}

	existing, err := registry.GetPeer(configured.ID)
	if err != nil {
		return err
	}
	existing.Addrs = configured.Addrs
	existing.AddrsStrings = configured.AddrsStrings
	existing.TrustLevel = peers.Trusted
	if strings.TrimSpace(existing.Name) == "" {
		existing.Name = configured.Name
	}
	return registry.UpdatePeer(existing)
}

func (n *Node) registerCatalogPlugins(reg *license.PluginRegistry, pluginCtx plugins.RuntimeContext) error {
	if reg == nil {
		return nil
	}

	nodeCtx, err := n.buildModuleNodeContextWithPolicy()
	if err != nil {
		return fmt.Errorf("build module node context: %w", err)
	}
	capReg := n.buildCapRegistry()

	var errs []error
	var browserOnly []string
	// Register dependency-first so a module's dependencies are brought up before
	// the module that composes with them (WS4.4).
	for _, pluginID := range catalogRegistrationOrder(reg) {
		pluginID = strings.TrimSpace(pluginID)
		if pluginID == "" {
			continue
		}

		if existing := n.plugins.Get(pluginID); existing != nil {
			log.Infof("Plugin %q already registered; skipping catalog registration", pluginID)
			continue
		}

		wasmBytes, err := reg.DecryptBundle(pluginID)
		if err != nil {
			errMsg := fmt.Errorf("plugin %q decryption failed: %w", pluginID, err)
			_ = reg.SetRuntimeStatus(pluginID, "error", errMsg.Error())
			errs = append(errs, errMsg)
			continue
		}

		// The catalog also delivers what only browsers run: shader bundles and
		// browser modules. Loading them here failed at every start, and a
		// browser module was poisoned by the call for a manifest it lacks
		// (stack #2808); the node leaves them to browsers.
		if reason := modulert.NonPluginReason(wasmBytes); reason != "" {
			_ = reg.SetRuntimeStatus(pluginID, "stopped", "browser-only: "+reason+"; the node does not run it")
			browserOnly = append(browserOnly, pluginID)
			continue
		}

		// Use the generic module runner — no plugin-type-specific Go code
		mod, err := modulert.NewModule(wasmBytes, capReg, nodeCtx)
		if err != nil {
			errMsg := fmt.Errorf("plugin %q module load failed: %w", pluginID, err)
			_ = reg.SetRuntimeStatus(pluginID, "error", errMsg.Error())
			errs = append(errs, errMsg)
			continue
		}

		if err := n.plugins.Register(mod); err != nil {
			errMsg := fmt.Errorf("plugin %q registration failed: %w", pluginID, err)
			_ = reg.SetRuntimeStatus(pluginID, "error", errMsg.Error())
			errs = append(errs, errMsg)
			continue
		}

		if err := reg.SetRuntimeStatus(pluginID, "stopped", "registered, waiting for startup"); err != nil {
			log.Warnf("Unable to update runtime status for plugin %q: %v", pluginID, err)
		}
		log.Infof("Registered catalog plugin %q via generic module runner", pluginID)
	}

	if len(browserOnly) > 0 {
		log.Infof("Plugin catalog: %d entries are for browsers only (not WASM, or no plugin manifest) and are not run on the node: %s",
			len(browserOnly), strings.Join(browserOnly, " "))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// buildCapRegistry creates a CapabilityRegistry populated with the SDN node's
// available services. Any module capability that maps to an unavailable service
// (e.g. IPFS when no Kubo URL is configured) is simply not registered — the
// module will receive an "operation not supported" error if it tries to use it.
func (n *Node) buildCapRegistry() *modulert.CapabilityRegistry {
	reg := modulert.NewCapabilityRegistry()

	// IPFS capability — prefer configured Kubo RPC, but fall back to a detected local daemon in dev.
	if runtimeIPFSAPIURL := n.resolveRuntimeIPFSAPIURL(); runtimeIPFSAPIURL != "" {
		reg.Register("ipfs", caps.NewIPFSCapFactory(runtimeIPFSAPIURL, nil, n.pins))
	}

	// Storage capabilities — require an initialized FlatSQL store
	if n.store != nil {
		// Raw-archive root + disk guardrail mirror the in-daemon ingest
		// runner's policy (loop C.8a flow ingest): raw/ lives beside the
		// store directory, guardrail floor from config ingest.min_free_disk_gb.
		basePath := filepath.Dir(n.store.Path())
		rawRoot := strings.TrimSpace(n.config.Ingest.RawPath)
		if rawRoot == "" {
			rawRoot = filepath.Join(filepath.Dir(basePath), "raw")
		}
		var minFreeDiskBytes int64
		if n.config.Ingest.MinFreeDiskGB > 0 {
			minFreeDiskBytes = int64(n.config.Ingest.MinFreeDiskGB * 1024 * 1024 * 1024)
		}
		storageFac := caps.NewStorageCapFactoryWithOptions(n.store, caps.StorageCapOptions{
			RawRoot:          rawRoot,
			MinFreeDiskBytes: minFreeDiskBytes,
			// This node's own identity, stamped as the producer of everything
			// its flows ingest. A peer that later imports these records reads
			// a real peer id here, which is what makes received data
			// distinguishable from data the receiver pulled itself.
			// buildCapRegistry is reachable before the libp2p host exists on
			// some construction paths, so the identity is read defensively:
			// an unknown identity degrades attribution, it must not panic
			// the daemon.
			NodePeerID: nodePeerIDOrEmpty(n),
			// Sandboxed public query caps (gateway loop G.5) — config
			// gateway.query with built-in defense defaults.
			QueryCaps: flatsqlrt.SandboxCaps{
				Timeout:  time.Duration(n.config.Gateway.Query.EffectiveTimeoutMs()) * time.Millisecond,
				MaxRows:  uint64(n.config.Gateway.Query.EffectiveMaxRows()),
				MaxBytes: uint64(n.config.Gateway.Query.EffectiveMaxBytes()),
			},
		})
		reg.RegisterBridgeAware("storage_query", storageFac)
		reg.RegisterBridgeAware("storage_write", storageFac)
		reg.RegisterBridgeAware("storage_adapter", storageFac)
		reg.RegisterBridgeAware("storage_ingest", storageFac)
	}

	// HTTP outbound capability — always available. Egress pacing is host
	// policy applied inside the connector: operator-configured per-host
	// spacing, with compiled-in floors (the binding 2.5 s CelesTrak serial
	// interval) that configuration can raise but never lower.
	if intervals, invalid := n.config.Modules.EffectiveEgressMinIntervals(); len(intervals) > 0 || len(invalid) > 0 {
		for _, host := range invalid {
			log.Warnf("Ignoring unparseable modules.egress_min_interval entry for %q", host)
		}
		caps.SetEgressMinIntervals(intervals)
	}
	// One http.request_batch keeps at most this many requests in flight
	// (modules.http_batch_concurrency, default 8; stack #2391).
	caps.SetHTTPBatchConcurrency(n.config.Modules.HTTPBatchConcurrency)
	reg.RegisterBridgeAware("http", caps.NewHTTPBridgeCapFactory())

	// Crypto capabilities — always available (pure Go stdlib)
	cryptoFac := caps.NewCryptoCapFactory()
	reg.Register("crypto_hash", cryptoFac)
	reg.Register("crypto_sign", cryptoFac)
	reg.Register("crypto_verify", cryptoFac)
	reg.Register("crypto_encrypt", cryptoFac)
	reg.Register("crypto_decrypt", cryptoFac)
	reg.Register("crypto_key_agreement", cryptoFac)
	reg.Register("crypto_kdf", cryptoFac)
	// BRIDGE-AWARE, because a flow bundle has no *Module to carry the node
	// context (see NewKeyslotCapFactory). Registered with Register instead,
	// keyslot.unwrap/keyslot.sign answer "keyslot context is not available"
	// for every flow on this node.
	reg.RegisterBridgeAware("wallet_sign", caps.NewKeyslotCapFactory())

	// Credential-keystore capabilities ("secrets:<lane>") — the node's
	// operator-entered provider credentials, encrypted at rest under the node's
	// own key material (internal/credstore).
	//
	// Registered as a FAMILY, not lane by lane. Lanes are operator-defined
	// (owner 2026-08-04): the admin credentials API accepts an id for ANY
	// service, so the lane set is not knowable at boot and a lane created at
	// 10:05 must work without a daemon restart. RegisterFamily resolves every
	// present and future secrets:* capability to the one handler.
	//
	// APPROVAL IS STILL PER LANE, PER MODULE HASH. Nothing about the family
	// registration widens a grant: every secrets:* name is sensitive
	// (modulert.IsSensitiveCapability gates the whole prefix), so a module
	// declaring one is DENIED AT LOAD unless the operator approved that exact
	// content hash for that exact lane, and caps/secrets.go re-checks the
	// requested lane on every call — a module approved for secrets:spacetrack
	// asking for secrets:acme is refused.
	//
	// The root key is the node's key password when one is configured (same
	// sources and precedence as the identity: n.config), else derived from the
	// UNLOCKED node identity private key (plus the machine fingerprint and
	// hostname) via IdentityKeyMaterial(), which reads the in-memory key the
	// node already unlocked at boot — buildCapRegistry runs well after the
	// libp2p host is up, so the key is available here. If it is NOT, or the
	// configured password cannot be read, OpenStore fails closed and the
	// capability is simply not registered: modules get "operation not
	// supported" — never a silent grant.
	if credStore, cerr := credstore.OpenStore(n.config.Storage.Path, n.config, n.IdentityKeyMaterial()); cerr != nil {
		log.Warnf("credential store unavailable; secrets capabilities not registered: %v", cerr)
	} else {
		// The shared activity ring is passed so credential WRITES
		// (secrets.put / secrets.clear, capability secrets:<lane>:write) leave
		// an operator-visible trail. Lane id and outcome only — never a value.
		reg.RegisterFamily(modulert.SecretsCapabilityPrefix, caps.NewSecretsCapFactoryWithAudit(credStore, n.activityRing))
	}

	// PubSub capability — requires libp2p pubsub to be running. Bridge-aware
	// so compiled flow bundles (mod == nil) can subscribe and receive lossless
	// binary GossipSub frames via bridge.PubSubSink() (#3320).
	if n.pubsub != nil {
		reg.RegisterBridgeAware("pubsub", caps.NewPubSubBridgeCapFactory(n.pubsub))
	}

	// Protocol dial capability — requires the node's libp2p host to be running.
	if n.host != nil {
		reg.Register("protocol_dial", caps.NewProtocolCapFactory())
	}

	// P2P discovery read capability (gateway loop G.2) — read-only snapshots
	// of the peerstore/SDN-flag-verified-DHT/registry view + stored EPM
	// profiles + PNM-derived published standards, feeding the discovery
	// gateway flows. Bridge-aware since G.4: p2p.latest_dataset delivers
	// dataset streams as body references on the calling instance's hostcall
	// bridge.
	reg.RegisterBridgeAware("p2p_read", caps.NewP2PCapFactory(n.buildP2PCapOptions()))

	// Node-status read capability (M1 node-status capability, caps/
	// nodestatus.go) — read-only snapshot of the HOST's own runtime state
	// (uptime, record-store totals, disk headroom, service/mode, libp2p
	// bandwidth) for the SpaceAware NODE dashboard. Pure JSON result, no
	// bridge/body-ref delivery needed.
	reg.Register("node_status_read", caps.NewNodeStatusCapFactory(n.buildNodeStatusMaterials()))

	// Node-activity read capability (M2 activity capability, caps/
	// nodeactivity.go) — read-only, bounded (256-entry) snapshot of the
	// HOST's own recent activity ring for the SpaceAware NODE dashboard's
	// ACTIVITY LOG widget. Pure JSON result, no bridge/body-ref delivery
	// needed.
	reg.Register("node_activity_read", caps.NewNodeActivityCapFactory(n.buildNodeActivityMaterials()))

	return reg
}

// buildNodeStatusMaterials wires the node's live services into the
// node_status_read capability as closures/values (materials only — mirrors
// buildP2PCapOptions above).
func (n *Node) buildNodeStatusMaterials() caps.NodeStatusMaterials {
	materials := caps.NodeStatusMaterials{
		StartedAt:   n.startedAt,
		Mode:        n.config.Mode,
		StoragePath: n.config.Storage.Path,
		DiskStat:    caps.StatDisk,
	}
	if n.store != nil {
		store := n.store
		materials.StorageSummary = func() (int64, int64, error) {
			summary, err := store.DataSummary()
			if err != nil {
				return 0, 0, err
			}
			return summary.TotalBytes, summary.TotalRecords, nil
		}
	}
	if n.bandwidthCounter != nil {
		bwc := n.bandwidthCounter
		materials.BandwidthTotals = func() (int64, int64, float64, float64, bool) {
			stats := bwc.GetBandwidthTotals()
			return stats.TotalIn, stats.TotalOut, stats.RateIn, stats.RateOut, true
		}
	}
	if n.bandwidthHistory != nil {
		history := n.bandwidthHistory
		materials.BandwidthHistory = history.Snapshot
	}
	return materials
}

// RuntimeStatusSnapshot returns this node's own runtime facts — uptime, record
// store totals, disk headroom, service state/mode, libp2p bandwidth totals and
// the sparkline ring — in the node_status_read.status result shape
// (caps/nodestatus.go documents it).
//
// It is the SAME assembler the WASM capability uses; this method only re-uses
// it for the node's admin-gated HTTP read surface (GET /api/node/runtime). No
// new state, no new sampler, no shaping: the dashboard reads exactly what a
// module with node_status_read reads.
func (n *Node) RuntimeStatusSnapshot() map[string]interface{} {
	out := caps.NodeStatusSnapshot(n.buildNodeStatusMaterials())
	if n.store != nil && n.store.PublicationRetentionEnabled() {
		out["publicationRetainedSources"] = n.store.PublicationRetainedSources()
		out["publicationRecoveryErrors"] = n.store.PublicationRecoveryStatus()
		out["publicationJournal"] = n.store.PublicationJournalStats()
	}
	return out
}

// buildNodeActivityMaterials wires the node's shared activityRing into the
// node_activity_read capability (materials only — mirrors
// buildNodeStatusMaterials above). n.activityRing is constructed in New()
// and is never nil, but NodeActivityMaterials.Ring degrades gracefully
// (empty snapshot) if it ever were.
func (n *Node) buildNodeActivityMaterials() caps.NodeActivityMaterials {
	return caps.NodeActivityMaterials{Ring: n.activityRing}
}

// buildP2PCapOptions wires the node's live services into the p2p_read
// capability as closures (materials only — response shaping lives in the
// discovery flow's wasm).
func (n *Node) buildP2PCapOptions() caps.P2PCapOptions {
	opts := caps.P2PCapOptions{
		SelfAgentVersion: versioninfo.AgentVersion,
	}
	if n.host != nil {
		opts.SelfID = n.host.ID().String()
		opts.SelfAddrs = func() []string {
			addrs := make([]string, 0, 8)
			for _, ma := range n.ListenAddrs() {
				addrs = append(addrs, ma.String())
			}
			return addrs
		}
		opts.Peers = func() []caps.P2PPeerInfo {
			// Merged network view: connected peers + peerstore entries with
			// addresses + SDN-advertisement-flag-verified DHT peers +
			// trust-registry peers. Since A1 the node's DHT joins the public
			// IPFS/Amino swarm (Kubo's DHT, internal/kubo), so the raw
			// DHT routing table is full of unrelated public IPFS nodes and
			// must NOT be used here — only peers verified via the SDN
			// membership flag namespace (sdnAdvertisementDiscoveryNamespace,
			// see advertisement_discovery.go) count as known SDN peers.
			ids := make(map[peer.ID]bool)
			for _, pid := range n.host.Network().Peers() {
				ids[pid] = true
			}
			for _, pid := range n.host.Peerstore().PeersWithAddrs() {
				ids[pid] = true
			}
			for _, pid := range n.sdnAdvertisementDiscoveredPeerIDs() {
				ids[pid] = true
			}
			if n.peerRegistry != nil {
				for _, tp := range n.peerRegistry.ListPeers() {
					if tp != nil && tp.ID != "" {
						ids[tp.ID] = true
					}
				}
			}
			self := n.host.ID()
			out := make([]caps.P2PPeerInfo, 0, len(ids))
			for pid := range ids {
				if pid == self {
					continue
				}
				info := caps.P2PPeerInfo{
					ID:        pid.String(),
					Connected: n.host.Network().Connectedness(pid) == network.Connected,
				}
				for _, ma := range n.host.Peerstore().Addrs(pid) {
					info.Addrs = append(info.Addrs, ma.String())
				}
				if av, err := n.host.Peerstore().Get(pid, "AgentVersion"); err == nil {
					if s, ok := av.(string); ok {
						info.AgentVersion = s
					}
				}
				out = append(out, info)
			}
			return out
		}
	}
	if n.epmService != nil {
		opts.SelfEPM = n.epmService.GetNodeEPM
	}
	if n.peerRegistry != nil {
		opts.PeerEPM = func(peerID string) []byte {
			pid, err := peer.Decode(peerID)
			if err != nil {
				return nil
			}
			if n.epmService != nil {
				if raw := n.epmService.PeerEPMBytes(pid); len(raw) > 0 {
					return raw
				}
			}
			tp, err := n.peerRegistry.GetPeer(pid)
			if err != nil || tp == nil {
				return nil
			}
			return tp.EPMData
		}
	}
	if n.store != nil {
		opts.RecentPNMs = func(limit int) []caps.P2PPNMRecord {
			records, err := n.store.QueryRecentDatasetPublicationPNMs(limit)
			if err != nil {
				return nil
			}
			out := make([]caps.P2PPNMRecord, 0, len(records))
			for _, record := range records {
				if record == nil {
					continue
				}
				out = append(out, caps.P2PPNMRecord{PeerID: record.PeerID, Data: record.Data})
			}
			return out
		}
	}
	// Publisher publication-key resolution for p2p.pnm_history: the SAME
	// local key path datasetPublicationPublicKey uses (identity key from the
	// peer id, then the EPM directory signing key), WITHOUT the live network
	// fetch — capability snapshots stay read-only and deterministic.
	opts.PublisherKeys = func(peerID string) []caps.P2PPublisherKey {
		pid, err := peer.Decode(peerID)
		if err != nil {
			return nil
		}
		keys := make([]caps.P2PPublisherKey, 0, 2)
		appendKey := func(key crypto.PubKey, source string) {
			raw, err := crypto.MarshalPublicKey(key)
			if err != nil {
				return
			}
			for _, existing := range keys {
				if string(existing.PublicKey) == string(raw) {
					return
				}
			}
			keys = append(keys, caps.P2PPublisherKey{PublicKey: raw, Source: source})
		}
		if key, err := publicKeyFromPeerID(pid); err == nil {
			appendKey(key, "peer-id")
		}
		if key, err := n.datasetPublicationPublicKeyFromDirectory(pid); err == nil {
			appendKey(key, "epm-directory")
		}
		return keys
	}
	// Latest-dataset materials (gateway loop G.4): schema resolution against
	// the node's validated schema set, the OPT-IN gateway.pin decision, and
	// batch materialization from the store's publication shard files.
	opts.SchemaForStandard = n.schemaForStandard
	opts.PinnedDataset = func(peerID, schemaName string) bool {
		if n.config == nil {
			return false
		}
		return n.config.Gateway.PinnedStandard(peerID, schemaName)
	}
	if n.store != nil {
		opts.LatestDatasetBatch = func(schemaName, batchID string, includeBytes bool) (*caps.P2PDatasetBatch, bool) {
			content, ok, err := n.store.MaterializedDatasetBatch(schemaName, batchID, storage.DatasetBatchOptions{IncludeBytes: includeBytes})
			if err != nil {
				log.Warnf("latest-dataset batch %s %s: %v", schemaName, batchID, err)
				return nil, false
			}
			if !ok {
				return nil, false
			}
			batch := &caps.P2PDatasetBatch{
				ProviderID:  content.ProviderID,
				SourceName:  content.SourceName,
				BatchID:     content.BatchID,
				RecordCount: content.RecordCount,
				Bytes:       content.Bytes,
				FNV1a64:     content.FNV1a64,
				Parts:       len(content.Parts),
			}
			if !content.PublishedAt.IsZero() {
				batch.PublishedAt = content.PublishedAt.UTC().Format(time.RFC3339)
			}
			return batch, true
		}
	}
	return opts
}

// schemaForStandard maps a gateway URL standard segment ("omm", "OMM",
// "OMM.fbs") to the node's canonical schema name; "" = not a validated
// standard on this node.
func (n *Node) schemaForStandard(standard string) string {
	standard = strings.TrimSpace(standard)
	standard = strings.TrimSuffix(strings.TrimSuffix(standard, ".fbs"), ".FBS")
	if standard == "" || n.validator == nil {
		return ""
	}
	if base, sealed := sds.SealedBase(strings.ToUpper(standard)); sealed {
		if schema := n.schemaForStandard(base); schema != "" {
			return sds.SealedSchemaName(schema)
		}
		return ""
	}
	for _, schema := range n.validator.Schemas() {
		if strings.EqualFold(strings.TrimSuffix(schema, ".fbs"), standard) {
			return schema
		}
	}
	return ""
}

func (n *Node) getPluginByID(reg *license.PluginRegistry, pluginID string) (plugins.Plugin, bool) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return nil, false
	}
	if reg != nil {
		if _, ok := reg.Get(pluginID); !ok {
			return nil, false
		}
	}
	if n.plugins == nil {
		return nil, false
	}
	p := n.plugins.Get(pluginID)
	if p == nil {
		return nil, false
	}
	return p, true
}

func (n *Node) hasCatalogLicensingModule(reg *license.PluginRegistry) bool {
	_, ok := n.getPluginByID(reg, licensingModuleID)
	return ok
}

func (n *Node) loadOrCreateKey() (crypto.PrivKey, error) {
	keyDir := filepath.Join(filepath.Dir(n.config.Storage.Path), "keys")
	keyPath := filepath.Join(keyDir, "node.key")

	if n.hdwallet != nil {
		bundle, err := n.loadOrCreateIdentityBundle()
		if err != nil {
			return nil, fmt.Errorf("hd wallet identity derivation failed: %w", err)
		}

		n.identity = bundle.Identity
		n.identityBundle = bundle
		info := bundle.Identity.Info()
		log.Infof("HD wallet identity derived: PeerID=%s IdentityPath=%s SigningPath=%s EncryptionPath=%s GrantSigningPath=%s",
			info.PeerID, info.IdentityKeyPath, info.SigningKeyPath, info.EncryptionKeyPath, info.GrantSigningKeyPath)

		n.logGrantKeyDomainSeparation(info.SigningKeyPath)

		// Also save the serialized key for backward compatibility, encrypted
		// at rest (same Argon2id + XChaCha20-Poly1305 scheme as the mnemonic).
		if keyData, err := bundle.Identity.MarshalPrivateKey(); err == nil {
			if err := n.writeEncryptedNodeKey(keyPath, keyData); err != nil {
				log.Warnf("failed to persist encrypted node identity key at %s: %v", keyPath, err)
			}
		}

		// Return secp256k1 identity key for libp2p PeerID
		return bundle.Identity.IdentityPrivKey, nil
	}

	// NON-HD PATH. The separation line must fire here too, and this is not a
	// nicety: TWO grant-key derivations exist in the fleet precisely BECAUSE
	// non-HD nodes exist, so a boot that says nothing on exactly the nodes using
	// the second scheme defeats the point of naming the scheme at all
	// (SEAL COUNCIL condition Q1, HEPHAESTUS 2026-08-07). Found by booting the
	// linux/amd64 build in a container, which takes this path.
	//
	// Deferred: the fallback identity is not resolved until the key below is
	// loaded or generated, and the grant key derives from it.
	defer n.logGrantKeyDomainSeparation("legacy on-disk identity (not HD-derived)")

	// Fallback: load existing key or generate random one.
	if _, statErr := os.Stat(keyPath); statErr == nil {
		privKey, err := n.readNodeKeyFile(keyPath)
		if err == nil {
			log.Infof("Loaded existing node identity from %s", keyPath)
			return privKey, nil
		}
		// Fail closed on an encrypted key we cannot decrypt: silently
		// regenerating would mint a new PeerID and break every peer's trust
		// map entry for this node.
		if errors.Is(err, errNodeKeyUndecryptable) {
			return nil, err
		}
		log.Warnf("Failed to load existing key, generating new one: %v", err)
	}

	return n.generateRandomKey(keyDir, keyPath)
}

// nodeKeyEncMagic prefixes a node.key file whose body is an encrypted envelope
// (keys.EncryptSecret) rather than a legacy plaintext libp2p marshaled private
// key. The NUL keeps it from ever colliding with protobuf-marshaled key bytes.
var nodeKeyEncMagic = []byte("sdnkey1\x00")

// errNodeKeyUndecryptable marks an on-disk node.key that carries the encrypted
// marker but could not be decrypted (wrong password or corruption). Callers
// must fail closed rather than regenerate the identity.
var errNodeKeyUndecryptable = errors.New("encrypted node identity key could not be decrypted")

// writeEncryptedNodeKey persists marshaled libp2p private-key bytes to keyPath
// as an encrypted-at-rest envelope under the node's key password.
func (n *Node) writeEncryptedNodeKey(keyPath string, keyData []byte) error {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		return fmt.Errorf("create key directory: %w", err)
	}
	password, err := n.resolveKeyPassword()
	if err != nil {
		// Fail closed: sealing under a substitute key is a silent key-space
		// fork — the exact defect the (machine, user) derivation exists to kill.
		return fmt.Errorf("resolve at-rest key password: %w", err)
	}
	enc, err := keys.EncryptSecret(keyData, password)
	if err != nil {
		return fmt.Errorf("encrypt node identity key: %w", err)
	}
	out := make([]byte, 0, len(nodeKeyEncMagic)+len(enc))
	out = append(out, nodeKeyEncMagic...)
	out = append(out, enc...)
	return os.WriteFile(keyPath, out, 0600)
}

// readNodeKeyFile loads node.key, decrypting an encrypted envelope or migrating
// a legacy plaintext file to encrypted-at-rest in place. An encrypted file that
// fails to decrypt returns errNodeKeyUndecryptable (fail closed).
func (n *Node) readNodeKeyFile(keyPath string) (crypto.PrivKey, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(raw, nodeKeyEncMagic) {
		body := raw[len(nodeKeyEncMagic):]
		password, perr := n.resolveKeyPassword()
		if perr != nil {
			// The CURRENT derivation refused (e.g. a source is unreadable to
			// this process). Opening may still succeed under an older
			// generation via the ladder — but only on the machine-derived
			// path; a configured-but-unreadable explicit password must never
			// be bypassed. Re-sealing is impossible until the operator fixes
			// the refusal, so say so instead of failing silently later.
			if n.usingDerivedKeyPassword() {
				if recovered, scheme, rerr := keys.DecryptSecretAnyScheme(body); rerr == nil {
					log.Warnf("node identity key at %s opened under the %s-derived key, but the current derivation refuses (%v); it can NOT be re-sealed until this is fixed", keyPath, scheme, perr)
					return crypto.UnmarshalPrivateKey(recovered)
				}
			}
			return nil, fmt.Errorf("%w at %s: %v\n%s",
				errNodeKeyUndecryptable, keyPath, perr, keys.DerivationFailureHint(filepath.Dir(keyPath)))
		}
		keyData, derr := keys.DecryptSecret(body, password)
		if derr != nil {
			// Try older machine-derivation generations before giving up, and
			// re-seal under the current one on success, so a node whose
			// machine-id/RAM/CPU changed (rebuild or resize) is not orphaned
			// from its own identity.
			//
			// Skipped when a password is pinned: an explicit password must not
			// be silently bypassed by a machine-derived one. Moving a node to a
			// different BOX is a different problem with a different answer —
			// `key reseal`, an explicit operator action, not a silent one.
			if n.usingDerivedKeyPassword() {
				if recovered, scheme, rerr := keys.DecryptSecretAnyScheme(body); rerr == nil {
					log.Warnf("migrating node identity key at %s from %s-derived key to the current stable derivation", keyPath, scheme)
					if werr := n.writeEncryptedNodeKey(keyPath, recovered); werr != nil {
						log.Warnf("node identity key re-seal failed (continuing with decrypted key): %v", werr)
					}
					return crypto.UnmarshalPrivateKey(recovered)
				}
			}
			return nil, fmt.Errorf("%w at %s (check SDN_KEY_PASSWORD): %v\n%s",
				errNodeKeyUndecryptable, keyPath, derr, keys.DerivationFailureHint(filepath.Dir(keyPath)))
		}
		return crypto.UnmarshalPrivateKey(keyData)
	}
	// Legacy plaintext file: unmarshal, then re-encrypt in place (one-way
	// upgrade). The PeerID is unchanged because the same key bytes are kept.
	privKey, uerr := crypto.UnmarshalPrivateKey(raw)
	if uerr != nil {
		return nil, uerr
	}
	if werr := n.writeEncryptedNodeKey(keyPath, raw); werr != nil {
		log.Warnf("node identity key loaded but at-rest encryption upgrade failed for %s: %v", keyPath, werr)
	} else {
		log.Infof("migrated node identity key at %s to encrypted-at-rest", keyPath)
	}
	return privKey, nil
}

// resolveKeyPassword returns the password for mnemonic encryption/decryption.
// Priority: SDN_KEY_PASSWORD env var > config security.key_password > machine-derived default.
//
// It FAILS instead of degrading (task sdn-mnemonic-at-rest-key-break):
//
//   - A configured-but-unreadable password file is an ERROR, never a fallback
//     to the machine default. The old fallback sealed material under a key the
//     operator never chose — a silent key-space fork whose symptom (a "corrupt"
//     mnemonic) surfaces only when the node moves to the box the file was
//     supposed to make portable.
//   - The machine-derived default itself can now refuse (unknown user, a
//     source that exists but cannot be read); that refusal propagates. Sealing
//     under a privilege-degraded substitute is the exact defect v4 kills.
func (n *Node) resolveKeyPassword() (string, error) {
	// Routed through config.KeyPassword so SDN_KEY_PASSWORD_FILE — a mounted
	// secret file — is honoured by the DAEMON and not only by the CLI.
	password, err := config.KeyPassword(n.config)
	if err != nil {
		return "", fmt.Errorf("key password file is configured but unreadable (%w); refusing the machine-derived fallback — fix the mount or unset the file", err)
	}
	if password != "" {
		return password, nil
	}
	return keys.DeriveDefaultPassword()
}

// recordKeyDerivation writes the diagnostic record naming which machine
// sources fed the at-rest key, so a future decrypt failure can be explained.
// Best-effort and never fatal: the record is not an input to any key.
//
// Nothing is recorded when an explicit password is configured — the key then
// does not depend on machine sources at all.
func (n *Node) recordKeyDerivation(keyDir string) {
	if !n.usingDerivedKeyPassword() {
		return
	}
	_, inputs, err := keys.DeriveDefaultPasswordWithSources()
	if err != nil {
		log.Warnf("unable to record key-derivation sources in %s (derivation refused: %v)", keyDir, err)
		return
	}
	if err := keys.WriteDerivationRecord(keyDir, inputs); err != nil {
		log.Warnf("unable to record key-derivation sources in %s: %v", keyDir, err)
	}
}

// usingDerivedKeyPassword reports whether the key password comes from the
// machine-derived default — no inline SDN_KEY_PASSWORD, no mounted
// SDN_KEY_PASSWORD_FILE, no config password.
//
// It no longer gates recovery (see recoverSecretUnderAnyPassword): a node with
// an explicit password may still be holding material sealed under an older
// derived one, which is precisely what a node MOVED to a new box looks like.
func (n *Node) usingDerivedKeyPassword() bool {
	password, err := config.KeyPassword(n.config)
	return err == nil && password == ""
}

func (n *Node) generateRandomKey(keyDir, keyPath string) (crypto.PrivKey, error) {
	privKey, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate key: %w", err)
	}

	if err := os.MkdirAll(keyDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create key directory: %w", err)
	}

	keyData, err := crypto.MarshalPrivateKey(privKey)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal private key: %w", err)
	}

	if err := n.writeEncryptedNodeKey(keyPath, keyData); err != nil {
		return nil, fmt.Errorf("failed to write key file: %w", err)
	}

	log.Infof("Generated and saved new node identity to %s", keyPath)
	return privKey, nil
}

// loadHDWallet loads the HD-wallet module that derives the node's identity
// and sealed-transport key: an on-disk copy if there is one, else the copy
// built into the binary. A node that already holds a mnemonic refuses to start
// without it: falling back to the legacy keys/node.key keeps the peer ID but
// drops the sealed-transport key, and every sealed release is then refused.
func (n *Node) loadHDWallet() error {
	source, wasmBytes := "built-in "+wasm.HDWalletWasiPackage, wasm.EmbeddedHDWalletWasm()
	if hdPath := n.findHDWalletWasmPath(); hdPath != "" {
		data, err := os.ReadFile(hdPath)
		if err != nil {
			return n.hdWalletUnavailable(fmt.Errorf("read %s: %w", hdPath, err))
		}
		source, wasmBytes = hdPath, data
	}
	if wasmBytes == nil {
		return n.hdWalletUnavailable(errors.New("the built-in module does not match its pinned sha256"))
	}
	// H11: log the module's hash for integrity verification.
	wasmHash := sha256.Sum256(wasmBytes)
	log.Infof("WASM module loaded: %s (sha256: %s)", source, hex.EncodeToString(wasmHash[:]))

	hw, err := wasm.NewHDWalletModuleFromBytes(n.ctx, wasmBytes)
	if err != nil {
		return n.hdWalletUnavailable(fmt.Errorf("%s: %w", source, err))
	}
	n.hdwallet = hw
	// M10: Make entropy injection failure fatal - log critical warning.
	entropy := make([]byte, 64)
	if _, err := rand.Read(entropy); err != nil {
		return fmt.Errorf("CRITICAL: failed to read random entropy: %w", err)
	}
	if err := hw.InjectEntropy(n.ctx, entropy); err != nil {
		log.Errorf("CRITICAL: Failed to inject entropy into WASM module: %v", err)
	}
	log.Infof("HD wallet WASM loaded - deterministic identity derivation available")
	return nil
}

// hdWalletUnavailable refuses start for a node whose identity is HD-derived
// and lets a node without a mnemonic continue on its on-disk key.
func (n *Node) hdWalletUnavailable(cause error) error {
	mnemonicPath := filepath.Join(filepath.Dir(n.config.Storage.Path), "keys", "mnemonic")
	if _, err := os.Stat(mnemonicPath); err == nil {
		return fmt.Errorf("HD wallet module unavailable for the HD identity at %s; refusing to start without its sealed-transport key: %w", mnemonicPath, cause)
	}
	log.Warnf("HD wallet WASM not loaded (will use random key): %v", cause)
	return nil
}

func (n *Node) findHDWalletWasmPath() string {
	// Check environment variable first
	if envPath := os.Getenv("HD_WALLET_WASM_PATH"); envPath != "" {
		if _, err := os.Stat(envPath); err == nil {
			return envPath
		}
	}
	if layout := bundle.ResolveCurrent(); layout.HDWalletWASM != "" {
		if _, err := os.Stat(layout.HDWalletWASM); err == nil {
			return layout.HDWalletWASM
		}
	}
	// Look for the pure WASI wallet artifact. The browser hd-wallet.wasm package
	// artifact imports Emscripten JS glue and cannot be used by Go/WASI hosts.
	//
	// EXECUTABLE-RELATIVE FIRST (2026-07-28). This module is what turns the
	// node's mnemonic into its PEER IDENTITY: without it the daemon silently
	// falls back to a random key and comes up as a DIFFERENT NODE. The list
	// below used to start at hard-coded absolute paths belonging to other
	// installs — on host-02 the retriever was resolving it out of a RETIRED
	// node's directory, so purging that directory would have silently changed
	// the producer's peer id and broken every trust grant naming it. A daemon
	// must find its own install's copy first.
	paths := executableRelativeWalletWasmPaths()
	paths = append(paths, userLocalWalletWasmPaths()...)
	paths = append(paths,
		"sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
		"node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
		"../../hd-wallet-wasm/build-wasi/wasm/hd-wallet-wasi.wasm",
		"../hd-wallet-wasm/build-wasi/wasm/hd-wallet-wasi.wasm",
		"/opt/spacedatanetwork/wasm/hd-wallet-wasi.wasm",
		"/usr/local/lib/hd-wallet-wasi.wasm",
	)
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// userLocalWalletWasmPaths covers an unprivileged ~/.local install, the only
// layout available on a host without passwordless sudo.
func userLocalWalletWasmPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".local", "lib", "spacedatanetwork", "hd-wallet-wasi.wasm"),
		filepath.Join(home, ".local", "lib", "hd-wallet-wasi.wasm"),
	}
}

// executableRelativeWalletWasmPaths lists the HD-wallet wasm locations inside
// this binary's OWN install directory, in preference order. Kept beside the
// resolver it feeds so the two never drift.
func executableRelativeWalletWasmPaths() []string {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	return []string{
		filepath.Join(dir, "wasm", "hd-wallet-wasi.wasm"),
		filepath.Join(dir, "hd-wallet-wasi.wasm"),
		filepath.Join(filepath.Dir(dir), "wasm", "hd-wallet-wasi.wasm"),
	}
}

func (n *Node) findKeyBrokerWasmPath() string {
	if envPath := os.Getenv("ORBPRO_LICENSING_WASM_PATH"); envPath != "" {
		if _, err := os.Stat(envPath); err == nil {
			return envPath
		}
	}
	if envPath := os.Getenv("ORBPRO_KEY_BROKER_WASM_PATH"); envPath != "" {
		if _, err := os.Stat(envPath); err == nil {
			return envPath
		}
	}
	paths := []string{
		// Canonical, actively-maintained licensing/core (carries the PKI xpub gate:
		// ALLOWED_XPUBS enforcement + EPM verification). Prefer it over the legacy
		// space-data-network-plugins copy, which is deprecated and ungated.
		"../space-data-network-modules/licensing/core/dist/isomorphic/module.wasm",
		"../../space-data-network-modules/licensing/core/dist/isomorphic/module.wasm",
		"../../packages/space-data-network-modules/licensing/core/dist/isomorphic/module.wasm",
		// Deprecated fallback (stale repo; ungated) — kept only for older local layouts.
		"../space-data-network-plugins/licensing/core/dist/isomorphic/module.wasm",
		"../../space-data-network-plugins/licensing/core/dist/isomorphic/module.wasm",
		"../../packages/sdn-license-plugin/build-wasi/sdn-license-plugin.wasm",
		"../packages/sdn-license-plugin/build-wasi/sdn-license-plugin.wasm",
		"/usr/local/lib/sdn-license-plugin.wasm",
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Start begins the node's network operations.
func (n *Node) Start(ctx context.Context) error {
	// Before anything can fetch a shard: clear what earlier processes left
	// in the shard work roots.
	n.pruneStaleDatasetPublicationWork(time.Now())
	if n.follows != nil {
		if err := n.follows.load(); err != nil {
			log.Errorf("Followed lanes not loaded: %v", err)
		} else {
			n.convertRemovedTrustedImport()
		}
	}

	// Bootstrap DHT — unless the operator turned it off. Bootstrapping is what
	// makes a node join the public Amino DHT at all; skipping it is how
	// `peers.enable_dht: false` becomes true in fact and not just in the file.
	switch p := n.dhtParticipation(); p {
	case dhtParticipationOff:
		log.Infof("DHT disabled (peers.enable_dht: false): not bootstrapping, not joining the public DHT")
	default:
		if p == dhtParticipationServer {
			log.Warnf(
				"DHT SERVER mode (network.dht_server: true): this node will answer routing queries for the whole " +
					"public IPFS network. That is an unbounded public workload — size the box for it.",
			)
		}
		if err := n.dht.Bootstrap(ctx); err != nil {
			return fmt.Errorf("failed to bootstrap DHT: %w", err)
		}
	}

	// Validate bootstrap configuration and warn about missing peer IDs
	if warnings := bootstrap.ValidateBootstrapConfig(n.config.Network.Bootstrap); len(warnings) > 0 {
		for _, w := range warnings {
			log.Warnf("Bootstrap configuration: %s", w)
		}
	}

	// Parse and validate bootstrap addresses with peer ID pinning. If the
	// configured set is empty or invalid, a node on the DHT falls back to the
	// built-in default peers so DHT discovery still comes up; a node with the
	// DHT off dials no bootstrap peer.
	pinnedPeers, usedFallback, err := bootstrap.ResolveBootstrapPeers(n.config.Network.Bootstrap, n.config.Peers.EnableDHT)
	if err != nil {
		log.Warnf("Error resolving bootstrap addresses: %v", err)
	}
	if usedFallback {
		log.Warn("Configured bootstrap peers were empty or invalid; falling back to built-in defaults")
	}
	if len(pinnedPeers) == 0 {
		log.Infof("No bootstrap peers (network.bootstrap names none and peers.enable_dht is false)")
	}

	// A CONFIGURED BOOTSTRAP LIST REPLACES THE DEFAULTS, IT DOES NOT EXTEND
	// THEM, and the defaults are the only thing contributing a public Amino DHT
	// bootstrapper. Naming just the SDN peers therefore reads as obviously
	// right and leaves the node with no route into the public DHT: its routing
	// table stays near empty, the rendezvous announce has nowhere to walk to,
	// and no other node can ever find it — while the node itself looks
	// completely healthy, has peers, and serves its API.
	//
	// This is the config that our own dev files shipped, and it was misread as
	// a broken discovery implementation three separate times before anyone
	// looked at the bootstrap list. Say it once, at startup, where it is cheap.
	if !usedFallback && len(pinnedPeers) > 0 && !bootstrap.HasPublicDHTBootstrap(pinnedPeers) {
		log.Warnf("None of the %d configured bootstrap peers is a public DHT bootstrapper. A configured "+
			"bootstrap list REPLACES the built-in defaults, so unless these peers bridge to the public DHT "+
			"themselves this node will not join it: it will not be findable through the SDN rendezvous and "+
			"will not discover peers it was not explicitly told about. Remove network.bootstrap to use the "+
			"defaults, which already include the SDN production peers.", len(pinnedPeers))
	}

	// Bootstrap says WHO WE DIAL; trusted_peers says WHOSE DATA WE ACCEPT.
	// They are independent settings, and when they disagree the node behaves
	// perfectly while doing nothing: it connects to the producer, subscribes
	// to every schema topic, receives its dataset PNMs — and silently drops
	// each one, because materializeDatasetPublicationPNM refuses a
	// non-trusted sender (see below in this file) and says so only at DEBUG.
	//
	// That combination cost a day of live debugging on 2026-07-28: host-01's
	// bootstrap entry named the CelesTrak retriever's real peer id while its
	// trusted_peers entry named a stale one, so a correctly-linked pair of
	// nodes transferred nothing and neither log said why. A peer we
	// deliberately dial and then refuse is never intentional configuration.
	n.warnOnUntrustedBootstrapPeers(pinnedPeers)

	// Connect to bootstrap peers asynchronously with peer ID verification
	for _, p := range pinnedPeers {
		n.wg.Add(1)
		go func(peerInfo bootstrap.PeerInfo) {
			defer n.wg.Done()
			if err := n.host.Connect(ctx, peerInfo.AddrInfo); err != nil {
				log.Warnf("Failed to connect to bootstrap peer %s: %v", peerInfo.AddrInfo.ID, err)
			} else {
				n.enqueueAutoRelayCandidate(peerInfo.AddrInfo)
				n.requestConnectedPeerEPM(peerInfo.AddrInfo.ID, "bootstrap")
				log.Infof("Connected to bootstrap peer %s (peer ID verified)", peerInfo.AddrInfo.ID)
			}
		}(p)
	}

	// Keep bootstrap connectivity alive: the startup dials above run once, so
	// a healed network partition would otherwise leave the node isolated
	// until restart (catch-up loops only consult currently connected peers).
	n.wg.Add(1)
	go n.maintainBootstrapConnections(pinnedPeers)

	// Pin or unpin what the node ledgered under an earlier pin policy (an
	// older default, or a rule changed while it was down). n.ctx: Stop
	// cancels n.ctx, which is what lets n.wg drain.
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.pins.Reconcile(n.ctx)
	}()

	// Every node pins the SDN README, whatever its rules say, and pins it
	// again if anything removes it (internal/nodereadme).
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.pins.KeepDocuments(n.ctx, []pinpolicy.Document{{Name: nodereadme.Name, Bytes: nodereadme.Bytes()}})
	}()

	// Per-schema PubSub topic setup can be expensive on full SDS catalogs and
	// should not block the admin/data HTTP listener from coming up.
	n.wg.Add(1)
	go n.setupSchemaPubSubTopics(ctx)

	// Start mDNS discovery
	n.wg.Add(1)
	go n.runMDNS()

	// Announce on DHT with custom discovery namespace
	n.wg.Add(1)
	go n.runDHTDiscovery()

	// Replay recently stored dataset PNMs so subscribers recover when they
	// receive the general PNM announcement but miss a schema-topic burst.
	if n.store != nil {
		n.wg.Add(1)
		go n.runDatasetPublicationPNMCatchup()
		n.wg.Add(1)
		go n.runDatasetPublicationAvailability()
	}

	// TipQueue TTL enforcement (Task D1): Kubo/IPFS pins have no native
	// TTL, so this periodic sweep is what actually retires auto-pinned
	// content once ResolvedConfig.TTL elapses.
	if n.tipQueue != nil {
		n.tipQueue.StartTTLSweeper(tipQueueTTLSweepInterval)
	}

	// Storage quota GC loop (Task D3): periodically evicts the oldest
	// records once the live dataset exceeds storage.max_size (default 90%
	// of the filesystem holding storage.path). Interval from
	// storage.gc_interval (default 1h).
	if n.store != nil {
		n.wg.Add(1)
		go n.runStorageQuotaGC()
	}

	// Bandwidth sparkline sampler (M1 node-status capability, caps/
	// nodestatus.go): periodically snapshots n.bandwidthCounter into
	// n.bandwidthHistory so node_status_read.status can serve a short
	// history for the SpaceAware NODE dashboard.
	if n.bandwidthCounter != nil {
		n.wg.Add(1)
		go n.runBandwidthHistorySampler()
	}

	if n.store != nil && n.store.PublicationRetentionEnabled() && !n.config.Publishing.Enabled {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-n.ctx.Done():
					return
				case <-ticker.C:
					if n.store.PublicationRetentionEnabled() {
						log.Warn("publishing is disabled while retained publication data remains active; drain pending batches and stop retention explicitly")
					}
				}
			}
		}()
	}
	// Start EPM auto-publish via PubSub (every 30 minutes)
	if n.epmService != nil && n.epmService.GetNodeEPM() != nil {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.epmService.StartAutoPublish(n.ctx, n, 30*time.Minute)
		}()
	}

	// In-daemon ingest workers (config ingest.enabled): the single-writer
	// replacement for the separate spacedatanetwork-ingest.service process
	// (loop C.6b, node/ingest.go).
	if err := n.startInDaemonIngest(); err != nil {
		return err
	}

	// The push half of the update lane (owner ruling 2026-08-09): listen for a
	// signed update signal on this channel's topic and upgrade this install in
	// place. Deliberately non-fatal — a box that cannot run the lane must still
	// boot and serve — and deliberately loud about why, either way. See
	// update_signal.go.
	n.startUpdateSignalSubscriber()

	n.wg.Add(1)
	go n.refreshLastSeen()

	return nil
}

// StartConfiguredFlowServices starts timer-served flow services in the
// background after the daemon has started its core network/admin surfaces.
// Service flow artifacts are existing release/delivery outputs; this path must
// not build, rebuild, or AOT-compile wasm modules.
func (n *Node) StartConfiguredFlowServices(ctx context.Context) {
	if n == nil || len(n.config.Flows.Services) == 0 {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		select {
		case <-ctx.Done():
			return
		case <-n.ctx.Done():
			return
		default:
		}
		if err := n.startFlowServices(); err != nil {
			log.Errorf("Configured flow service startup failed: %v", err)
		}
	}()
}

// StartBackgroundEngineHydration brings the FlatSQL engine hot window current
// after the daemon has bound its admin/network surfaces. It runs entirely in
// a background goroutine so daemon boot time is unaffected: the record store
// itself is complete the moment it opens, and the engine's sandboxed query
// surface answers per standard as each window is reconciled (warm open) or
// filled from the tables (cold engine).
func (n *Node) StartBackgroundEngineHydration(ctx context.Context) {
	if n == nil || n.store == nil {
		return
	}
	n.recordCatalogHydrationOnce.Do(func() {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Errorf("FlatSQL background engine hydration panicked: %v", r)
				}
			}()
			select {
			case <-ctx.Done():
				return
			case <-n.ctx.Done():
				return
			default:
			}

			// The store can answer "do I hold this source's records?" from
			// the moment it opens, so the retrieval ledger is reconciled
			// first. Flow services may already have registered against the
			// unreconciled ledger and skipped their first fire on a claim
			// that has just been withdrawn — hence refire.
			n.reconcileRetrievalLedger(true)

			// n.ctx, NOT ctx: this goroutine is tracked by n.wg, and Stop()
			// signals shutdown with n.cancel(), which cancels n.ctx only.
			// Watching the parent made n.wg.Wait() in Stop() unsatisfiable
			// (measured on host-01: 15 of 22 stops ran the full 90 s
			// TimeoutStopSec and died on SIGKILL).
			start := time.Now()
			count, err := n.store.HydrateEngineHotWindowContext(n.ctx)
			if err != nil {
				if n.ctx.Err() == nil {
					log.Errorf("FlatSQL engine hot-window hydration failed: %v", err)
				}
				// A hydration that TRAPPED leaves the engine poisoned, and a
				// poisoned engine fails every later query for the life of the
				// process. Rebuild it here: recovery reopens the same database
				// and brings the window current itself.
				//
				// Both alerts go up for the duration: engine_poisoned is
				// the fault, engine_rebuilding is the window in which the
				// read gate answers ErrEngineRebuilding
				// (storage.engineRebuilding is set for exactly this call).
				n.alerts.Raise(ops.KindEnginePoisoned, "", ops.SeverityError, err.Error())
				n.alerts.Raise(ops.KindEngineRebuilding, "", ops.SeverityWarning, "hot-window hydration trapped")
				epoch, rerr := n.store.RecoverPoisonedEngine()
				n.alerts.Clear(ops.KindEngineRebuilding, "")
				if rerr != nil {
					log.Errorf("FlatSQL engine recovery after failed hydration also failed: %v", rerr)
					n.alerts.Raise(ops.KindEnginePoisoned, "", ops.SeverityError, rerr.Error())
				} else {
					log.Warnf("FlatSQL engine recovered after failed hot-window hydration (epoch %d)", epoch)
					n.alerts.Clear(ops.KindEnginePoisoned, "")
				}
				return
			}
			log.Infof("FlatSQL engine hot-window hydration complete: %d records ingested in %s", count, time.Since(start).Round(time.Millisecond))
		}()
	})
}

func (n *Node) setupSchemaPubSubTopics(ctx context.Context) {
	defer n.wg.Done()

	schemas := n.validator.Schemas()
	log.Infof("Schema PubSub setup starting for %d schema(s)", len(schemas))
	joined := 0
	for _, schema := range schemas {
		select {
		case <-ctx.Done():
			return
		case <-n.ctx.Done():
			return
		default:
		}

		if n.config != nil && n.config.Storage.IsPrivateSchema(schema) {
			continue
		}
		topicName := fmt.Sprintf("/spacedatanetwork/sds/%s", schema)
		topic, err := n.joinAndStoreTopic(schema, topicName)
		if err != nil {
			log.Warnf("Failed to join topic %s: %v", topicName, err)
			continue
		}
		joined++

		sub, err := topic.Subscribe()
		if err != nil {
			log.Warnf("Failed to subscribe to %s: %v", topicName, err)
			continue
		}
		n.wg.Add(1)
		go n.handleSubscription(sub, schema)
	}
	log.Infof("Schema PubSub setup complete: schema_topics=%d", joined)
}

// flowServiceFirstFireDelay lets the node finish coming up before a due
// retrieval starts pulling. Long enough that a boot is not also a fetch, short
// enough that "install the bundle, get data" stays true.
const (
	flowServiceFirstFireDelay          = 20 * time.Second
	defaultFlowServiceExecutionTimeout = 2 * time.Hour
)

// startFlowServices loads the config-declared timer-served flows (loop C.8a
// ingest-as-flow) and registers them with the plugin manager so the cron
// scheduler drives their timer triggers. The host contributes timers +
// capability hostcalls only; every ingest decision lives in the wasm flow.
func (n *Node) startFlowServices() error {
	if n.plugins != nil {
		n.plugins.SetRuntimeConfigPersister(n.persistFlowServiceConfig)
	}
	services := n.config.Flows.Services
	if len(services) == 0 {
		return nil
	}
	// Before ANY first-fire decision: make sure the ledger those decisions read
	// still describes records this node actually holds. A ledger that outlived
	// its record store would otherwise gate every lane shut on the strength of
	// a pull whose data is gone.
	n.reconcileRetrievalLedger(false)

	nodeCtx, err := n.buildModuleNodeContextWithPolicy()
	if err != nil {
		return fmt.Errorf("build module node context: %w", err)
	}
	execTimeout := n.config.Modules.ScheduledInvokeTimeout
	if execTimeout <= 0 {
		execTimeout = defaultFlowServiceExecutionTimeout
	}
	deps := flowrt.FlowMountDeps{
		CapRegistry:      n.buildCapRegistry(),
		NodeCtx:          nodeCtx,
		MaxMemoryPages:   n.config.Flows.MaxMemoryPages,
		ExecutionTimeout: execTimeout,
		// Startup loads precompiled AOT artifacts when present but never
		// compiles wasm modules; cache population is a release/prewarm step.
		AOTCacheDir: flatsqldrv.DefaultAOTCacheDir(),
		SourceFlows: flowrt.SourceRouteFlows(n.config.Flows.Mounts),
	}
	if sourceStore := n.Sources(); sourceStore != nil {
		deps.SourceRecordSink = sourceStore.KeepProbeRecord
	}
	if n.flowManager != nil {
		deps.Store = n.flowManager.Store()
	}
	loaded, err := flowrt.LoadFlowServices(services, deps)
	if err != nil {
		return fmt.Errorf("load flow services: %w", err)
	}
	for _, sf := range loaded {
		if err := n.plugins.Register(sf); err != nil {
			return fmt.Errorf("register flow service %q: %w", sf.ID(), err)
		}
		// Registration alone does NOT schedule anything: the plugin manager
		// wires cron tickers inside StartAll, which has already run by the time
		// flow services are loaded from config. Without this, an ingest flow
		// sits at "registered"/"never-run" forever — its timer is never
		// attached to a ticker, so it does not fire late, it never fires at
		// all. Observed live on host-01: three CelesTrak flows registered,
		// run_count 0, while modules present at StartAll showed "running".
		serviceID := sf.ID()
		// The flow's own timer, anchored to the ledger: installed BEFORE the
		// flow is scheduled, so a weekly lane pulled two days before this boot
		// next runs five days from now, not seven (firstFireFlowServiceIfDue
		// covers the lane that is already due).
		sf.SetSchedulePhase(func(_ string, interval time.Duration) time.Duration {
			return n.flowServiceSchedulePhase(serviceID, interval)
		})
		started, err := n.plugins.StartLateRegistered(sf)
		if err != nil {
			log.Warnf("Flow service %q failed to start: %v", sf.ID(), err)
			continue
		}
		// Publisher fetch policy, ENFORCED. Every automatic pull passes this
		// gate, so the debounce window the node advertises on /api/apps is the
		// window it actually honours; a manual run passes the gate below.
		// Each admitted attempt gets its own outcome closure stamped with its
		// start (stack issue 1018), so a sibling timer finishing cleanly does
		// not erase a newer failure.
		sf.SetRetrievalGate(func() (bool, string, time.Time, flowrt.RetrievalOutcome) {
			allowed, reason, allowedAt := n.flowServiceRetrievalDue(serviceID)
			if !allowed || n.sourceMetrics == nil {
				return allowed, reason, allowedAt, nil
			}
			// Stamp the ATTEMPT, not just the success. A flow whose pulls
			// keep failing writes no source row, so without this it stays
			// permanently "due" and retries on every restart.
			stamp := n.sourceMetrics.RecordAttempt(serviceID)
			return true, reason, time.Time{}, func(runErr error) {
				switch {
				case errors.Is(runErr, flowrt.ErrRetrievalUnchanged):
					n.sourceMetrics.RecordAttemptUnchangedAt(serviceID, stamp)
				case errors.Is(runErr, flowrt.ErrNothingToStore):
					n.sourceMetrics.RecordAttemptSucceededAt(serviceID, stamp)
				case errors.Is(runErr, flowrt.ErrLocalRunSucceeded):
					n.sourceMetrics.RecordAttemptLocalSucceededAt(serviceID, stamp)
				default:
					n.sourceMetrics.RecordAttemptOutcome(serviceID, runErr)
				}
			}
		})
		// The gate's base window, failure backoff excluded: with the
		// scheduler's interval it is the cadence each TimerTick states
		// (INTERVAL_MS, stack #2426).
		sf.SetRetrievalWindow(func() time.Duration {
			return n.flowServiceRetrievalWindow(serviceID)
		})
		// An operator's manual run is held only to the provider's minimum
		// interval, not the failure backoff, and books its own outcome.
		sf.SetManualRunGate(func() (func(error), time.Time) {
			baseHours, _ := n.flowServiceRetrievalBaseHours(serviceID)
			return n.sourceMetrics.AdmitManualRun(serviceID, baseHours)
		})

		if !started {
			// Manager not started yet; StartAll will pick it up normally.
			continue
		}
		log.Infof("Flow service %q started and scheduled (%d timers)", sf.ID(), len(sf.Triggers()))
		n.firstFireFlowServiceIfDue(sf)
	}
	return nil
}

// firstFireFlowServiceIfDue runs a newly started ingest flow's timers NOW when
// the operational ledger says the node owes its sources a pull.
//
// A cron ticker fires one interval AFTER it starts, so a node that boots with a
// 3 h GP timer serves nothing for three hours, and a node restarted every hour
// would serve nothing ever. Firing unconditionally on boot is the opposite
// failure: a crash-looping node would hammer the publisher on every restart.
//
// So the gate is twofold, and both halves are durable (the retrieval ledger):
//
//   - the debounce window this node publishes (flowServiceRetrievalDue): a
//     node that pulled five minutes before a restart will NOT pull again;
//   - the flow's OWN timer (flowServiceScheduleDue): a trigger fires at boot
//     only when its interval has passed since the flow's last successful
//     retrieval. The debounce alone let every restart re-pull a weekly source
//     once three hours had passed (host-02: IQEngine's 31 MB index "last
//     retrieved 5h14m0s ago (debounce 3h0m0s)"). A trigger that is not yet due
//     is not lost: its ticker is phased to lastSuccess+interval
//     (flowServiceSchedulePhase).
func (n *Node) firstFireFlowServiceIfDue(sf *flowrt.ServiceFlow) {
	if sf == nil {
		return
	}
	if !n.config.Flows.FirstFireWhenDue {
		return
	}
	var (
		due     []string
		reasons = map[string]string{}
	)
	for _, trigger := range sf.Triggers() {
		ok, reason := n.flowServiceFirstFireDue(sf.ID(), sf.ScheduledInterval(trigger.TriggerID))
		if !ok {
			log.Infof("Flow service %q first fire of %q skipped: %s", sf.ID(), trigger.TriggerID, reason)
			continue
		}
		due = append(due, trigger.TriggerID)
		reasons[trigger.TriggerID] = reason
	}
	if len(due) == 0 {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		// A short settle delay keeps boot cheap on a small host and keeps a
		// restart storm from turning into a fetch storm.
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(flowServiceFirstFireDelay):
		}
		for _, triggerID := range due {
			if n.ctx.Err() != nil {
				return
			}
			log.Infof("Flow service %q: first-fire trigger %q (%s)", sf.ID(), triggerID, reasons[triggerID])
			if _, err := sf.InvokeCron(n.ctx, triggerID, nil); err != nil {
				log.Warnf("Flow service %q first-fire trigger %q failed: %v", sf.ID(), triggerID, err)
			} else {
				log.Infof("Flow service %q first-fire trigger %q completed", sf.ID(), triggerID)
			}
		}
	}()
}

// flowServiceFirstFireDue answers the first-fire question for one timer of a
// flow: past the retrieval debounce (flowServiceRetrievalDue) AND past the
// timer's own interval since the flow's last successful retrieval.
func (n *Node) flowServiceFirstFireDue(appID string, interval time.Duration) (bool, string) {
	due, reason, _ := n.flowServiceRetrievalDue(appID)
	if !due {
		return false, reason
	}
	scheduleDue, remaining, scheduleReason := n.flowServiceScheduleDue(appID, interval)
	if !scheduleDue {
		return false, fmt.Sprintf("%s; its timer next runs in %s", scheduleReason, remaining.Round(time.Minute))
	}
	return true, reason
}

// flowServiceScheduleDue reports whether a flow's own timer interval has passed
// since its last successful retrieval, and otherwise how long remains. A flow
// the ledger cannot vouch for (no source row, or any source never retrieved or
// withdrawn by reconciliation) is due: it is owed a pull, not a schedule.
func (n *Node) flowServiceScheduleDue(appID string, interval time.Duration) (bool, time.Duration, string) {
	if interval <= 0 {
		return true, 0, "the flow declares no timer interval"
	}
	last, ok := n.flowServiceLastSuccess(appID)
	if !ok {
		return true, 0, "the ledger holds no successful retrieval for every source"
	}
	age := time.Since(last)
	if age >= interval {
		return true, 0, fmt.Sprintf("last successful retrieval %s ago is past the flow's own %s timer",
			age.Round(time.Minute), interval)
	}
	return false, interval - age, fmt.Sprintf("last successful retrieval %s ago is inside the flow's own %s timer",
		age.Round(time.Minute), interval)
}

// flowServiceSchedulePhase is the first-run delay of a flow's timer (see
// plugins.CronFirstRunDelayer): the time left until lastSuccess+interval, so a
// restart neither re-pulls early nor restarts the cadence from zero. 0 keeps
// the plain ticker (first run one interval out) — for a lane that is already
// due, which firstFireFlowServiceIfDue fires now, and for a node that has
// first-fire turned off.
func (n *Node) flowServiceSchedulePhase(appID string, interval time.Duration) time.Duration {
	if n == nil || n.config == nil || !n.config.Flows.FirstFireWhenDue {
		return 0
	}
	due, remaining, _ := n.flowServiceScheduleDue(appID, interval)
	if due || remaining >= interval {
		return 0
	}
	// Never let a boot also be a fetch.
	if remaining < flowServiceFirstFireDelay {
		remaining = flowServiceFirstFireDelay
	}
	return remaining
}

// flowServiceLastSuccess is when the flow last retrieved successfully, from
// the durable retrieval ledger: the newest landed batch across its sources, or
// a later attempt that closed clean (a conditional fetch answered 304 — the
// node already held the current set). ok is false when the ledger cannot
// vouch for every source of the flow.
func (n *Node) flowServiceLastSuccess(appID string) (time.Time, bool) {
	if n == nil || n.sourceMetrics == nil {
		return time.Time{}, false
	}
	sources, err := n.sourceMetrics.Sources()
	if err != nil {
		return time.Time{}, false
	}
	var newest time.Time
	seen := 0
	for _, src := range sources {
		if src.AppID != appID {
			continue
		}
		seen++
		if src.LastRetrievedAt == nil {
			return time.Time{}, false
		}
		if src.LastRetrievedAt.After(newest) {
			newest = *src.LastRetrievedAt
		}
	}
	if seen == 0 {
		return time.Time{}, false
	}
	// A clean attempt: RecordAttempt counts every started attempt as a
	// failure until a landed batch or a 304 clears it, so zero failures means
	// the last attempt succeeded.
	if last, failures := n.sourceMetrics.AttemptState(appID); last != nil && failures == 0 && last.After(newest) {
		newest = *last
	}
	return newest, true
}

// reconcileRetrievalLedger withdraws every retrieval-ledger success claim this
// node's record store cannot corroborate, and — when refire is set — lets the
// lanes it freed re-evaluate their first fire.
//
// The two databases are deliberately separate (a record-store rebuild must not
// take the operator's retrieval history with it), which also means they can be
// migrated, restored, or lost independently. A ledger that arrives on a box its
// records did not is not a reporting glitch: the ledger is what GATES
// re-fetch, so every stale row shuts a lane that has no data to serve.
//
// The store's provenance tables are complete the moment it opens (the record
// store is one disk-backed database), so the evidence is real from boot.
func (n *Node) reconcileRetrievalLedger(refire bool) {
	if n == nil || n.sourceMetrics == nil || n.store == nil {
		return
	}
	held, err := n.store.SourceRecordCounts()
	if err != nil {
		log.Warnf("Retrieval ledger reconciliation skipped: could not count stored records per source: %v", err)
		return
	}
	invalidated, err := n.sourceMetrics.ReconcileAgainstStore(held)
	if err != nil {
		log.Warnf("Retrieval ledger reconciliation failed: %v", err)
		return
	}
	if len(invalidated) == 0 {
		return
	}
	apps := make(map[string]bool, len(invalidated))
	for _, inv := range invalidated {
		if inv.AppID != "" {
			apps[inv.AppID] = true
		}
	}
	log.Warnf("Retrieval ledger reconciliation withdrew %d unsupported claim(s) across %d flow(s); those sources now read as never successfully ingested",
		len(invalidated), len(apps))
	if !refire {
		return
	}
	// The ledger is honest again, so re-run the ordinary first-fire question
	// for the lanes it unblocked. This is NOT a forced fire: it goes through
	// flowServiceRetrievalDue like every other pull, and the attempt stamps
	// this reconciliation deliberately preserved still hold the line.
	for appID := range apps {
		plugin := n.plugins.Get(appID)
		sf, ok := plugin.(*flowrt.ServiceFlow)
		if !ok || sf == nil {
			continue
		}
		n.firstFireFlowServiceIfDue(sf)
	}
}

// flowServiceRetrievalWindow is the base window of a flow's retrieval gate,
// failure backoff excluded: flows.services[].retrieval_interval, else the
// node default. A flow that fetches from no publisher is held to no window
// (sourcemetrics.LocalRunDue), so its window is 0.
func (n *Node) flowServiceRetrievalWindow(appID string) time.Duration {
	if n.sourceMetrics == nil || n.flowServiceFetchesNothing(appID) {
		return 0
	}
	baseHours, _ := n.flowServiceRetrievalBaseHours(appID) // 0: node default
	return time.Duration(sourcemetrics.EffectiveDebounceHoursFrom(baseHours, 0) * float64(time.Hour))
}

// flowServiceRetrievalDue reports whether a flow's sources are past their
// retrieval window, failure backoff included (sourcemetrics.RetrievalDue). A
// flow with no ledger rows has never retrieved anything and is due by
// definition. A loaded flow that fetches from no publisher (a catalog builder
// over this node's store) is held back only by its own failure backoff
// (sourcemetrics.LocalRunDue). When it is not due, allowedAt is when it will
// be, zero when the ledger cannot say.
func (n *Node) flowServiceRetrievalDue(appID string) (due bool, reason string, allowedAt time.Time) {
	baseHours, _ := n.flowServiceRetrievalBaseHours(appID) // 0: node default
	if n.flowServiceFetchesNothing(appID) {
		return n.sourceMetrics.LocalRunDue(appID, baseHours)
	}
	return n.sourceMetrics.RetrievalDue(appID, baseHours, true)
}

// flowServiceFetchesNothing reports whether appID is a loaded flow service
// whose manifest declares only local capabilities (flowrt.ServiceFlow.Retrieves).
// Anything else, a flow not loaded included, keeps the retrieval gate.
func (n *Node) flowServiceFetchesNothing(appID string) bool {
	if n == nil || n.plugins == nil {
		return false
	}
	sf, ok := n.plugins.Get(appID).(*flowrt.ServiceFlow)
	return ok && sf != nil && !sf.Retrieves()
}

// flowServiceRetrievalBaseHours reports the operator-configured base debounce
// window for a flow service, in hours.
//
// It matches on the config's flow reference, which is what the node also uses
// as the plugin/app id for a service loaded from flows.services. A service
// referenced by filesystem path therefore gets no override — deliberately, so
// this never guesses which config entry a path-loaded flow came from.
//
// An unparseable value is REFUSED, not silently dropped: the lane keeps the
// node default and the reason is logged once per evaluation, because a typo
// that quietly restores a 3 h window on a lane the operator meant to page is
// exactly the failure this knob exists to end.
func (n *Node) flowServiceRetrievalBaseHours(appID string) (float64, bool) {
	if n == nil || n.config == nil {
		return 0, false
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return 0, false
	}
	for _, service := range n.config.Flows.Services {
		if strings.TrimSpace(service.Flow) != appID {
			continue
		}
		interval, ok, err := service.EffectiveRetrievalInterval()
		if err != nil {
			log.Warnf("Flow service %q: %v; keeping the node default retrieval debounce", appID, err)
			return 0, false
		}
		if !ok {
			return 0, false
		}
		return interval.Hours(), true
	}
	return 0, false
}

func (n *Node) runDatasetPublicationPNMCatchup() {
	defer n.wg.Done()

	timer := time.NewTimer(datasetPublicationCatchupInitialDelay)
	defer timer.Stop()
	// A subscribed lane whose publications waited for its followed stream
	// asks for a run as soon as the stream settles (followManager.settledLocked).
	var nudge <-chan struct{}
	if n.follows != nil {
		nudge = n.follows.catchupNudge
	}
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-nudge:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(0)
		case <-timer.C:
			runPeerIngress("dataset-pnm-catchup", "", func() {
				if materialized, err := n.materializeStoredDatasetPublicationPNMs(n.ctx, datasetPublicationCatchupLimit); err != nil {
					// No alert here: this is the SUMMARY of the per-record
					// failures inside, each of which already raised
					// publication_rejected against the producer that published
					// it. An alert keyed on this line would have no subject.
					log.Warnf("Dataset publication PNM catch-up completed with errors after materializing %d update(s): %v", materialized, err)
				} else if materialized > 0 {
					log.Infof("Dataset publication PNM catch-up materialized %d update(s)", materialized)
				}
			})
			// A subscribed lane's rows that still lack the producer's
			// completion (after a restart, or while the producer was not
			// connected) ask for it again here, beside the catch-up: a
			// producer slow to answer does not hold the next run back.
			n.askFollowedCompletionsInBackground()
			timer.Reset(datasetPublicationCatchupInterval)
		}
	}
}

// maintainBootstrapConnections periodically re-dials pinned bootstrap peers
// that are not currently connected, so connectivity recovers automatically
// after a network partition heals instead of waiting for a restart.
func (n *Node) maintainBootstrapConnections(pinnedPeers []bootstrap.PeerInfo) {
	defer n.wg.Done()

	ticker := time.NewTicker(bootstrapReconnectInterval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			for _, peerInfo := range pinnedPeers {
				if peerInfo.AddrInfo.ID == n.host.ID() {
					continue
				}
				if n.host.Network().Connectedness(peerInfo.AddrInfo.ID) == network.Connected {
					continue
				}
				dialCtx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
				err := n.host.Connect(dialCtx, peerInfo.AddrInfo)
				cancel()
				if err != nil {
					log.Debugf("Bootstrap reconnect to %s failed: %v", peerInfo.AddrInfo.ID, err)
					continue
				}
				n.enqueueAutoRelayCandidate(peerInfo.AddrInfo)
				n.requestConnectedPeerEPM(peerInfo.AddrInfo.ID, "bootstrap-reconnect")
				log.Infof("Reconnected to bootstrap peer %s (peer ID verified)", peerInfo.AddrInfo.ID)
			}
		}
	}
}

// datasetShardPublicationListPage is one decoded list-published reply.
type datasetShardPublicationListPage struct {
	Total        int
	Rows         int
	NextCursor   string
	Publications []storage.DatasetShardPublication
}

func (n *Node) materializeStoredDatasetPublicationPNMs(ctx context.Context, limit int) (int, error) {
	if n == nil || n.store == nil || n.peerRegistry == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = datasetPublicationCatchupLimit
	}
	records, err := n.store.QueryRecentDatasetPublicationPNMs(limit)
	if err != nil {
		return 0, fmt.Errorf("query stored PNM records: %w", err)
	}
	n.cacheStoredDatasetCatalogs(ctx, records)
	records = n.catchupCandidateDatasetPublicationPNMs(records)
	materialized := 0
	var firstErr error
	for _, record := range records {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				break
			}
		}
		_, schema, _ := datasetPublicationRecordParts(record)
		if schema == "" {
			continue
		}
		if _, quarantined := n.quarantinedStoredPNMs.Load(record.CID); quarantined {
			continue
		}
		didMaterialize, err := n.materializeStoredDatasetPublicationPNM(ctx, schema, record)
		if err != nil {
			if isDatasetPublicationSignerMismatch(err) {
				// A stored frame no known key verifies is not a producer
				// refusing us now; it is a record this node holds and cannot
				// use. Say so once, with the CID an operator needs to purge
				// it, and leave the publication_rejected alert to LIVE
				// refusals (the pubsub path) and to the failures below.
				n.quarantinedStoredPNMs.Store(record.CID, struct{}{})
				log.Warnf("Stored dataset PNM catch-up quarantined %s on %s (stored from %s): %v", record.CID, schema, shortPeerID(record.PeerID), err)
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			log.Warnf("Stored dataset PNM catch-up failed on %s: %v", schema, err)
			n.raisePublicationRejected(record.PeerID, err)
			continue
		}
		if didMaterialize {
			materialized++
			// Pinned-dataset supersede (gateway loop G.4): catch-up
			// materialization is a publish-import event like the live
			// gossip/feed-head paths — a node that was offline during a
			// publish must still evict the superseded pin when it catches
			// up, not wait for the NEXT publication cycle.
			n.scheduleDatasetSupersede(schema)
		}
	}
	return materialized, firstErr
}

func (n *Node) catchupCandidateDatasetPublicationPNMs(records []*storage.Record) []*storage.Record {
	if len(records) == 0 {
		return records
	}
	type lanePair struct{ providerID, sourceName string }
	laneCache := map[string]lanePair{}
	resolveLane := func(record *storage.Record) (string, string) {
		if n == nil || n.store == nil || record == nil || sds.VerifySizePrefixedStructure("PNM.fbs", record.Data) != nil {
			return "", ""
		}
		manifestCID := strings.TrimSpace(string(PNM.GetSizePrefixedRootAsPNM(record.Data, 0).CID()))
		if manifestCID == "" {
			return "", ""
		}
		if cached, ok := laneCache[manifestCID]; ok {
			return cached.providerID, cached.sourceName
		}
		p, s := storage.DatasetManifestLaneFromLocalContent(n.store, manifestCID)
		laneCache[manifestCID] = lanePair{providerID: p, sourceName: s}
		return p, s
	}
	type cutoffKey struct{ peerID, schema string }
	type cutoffInfo struct {
		ok             bool
		minPublishedAt time.Time
		currentBatches map[string]bool
	}
	cutoffs := map[cutoffKey]cutoffInfo{}
	cutoffFor := func(peerID, schema string) cutoffInfo {
		key := cutoffKey{peerID: peerID, schema: schema}
		if info, ok := cutoffs[key]; ok {
			return info
		}
		minAt, currentBatches, ok := n.replaceCurrentSchemaCatchupCutoff(peerID, schema)
		info := cutoffInfo{ok: ok, minPublishedAt: minAt, currentBatches: currentBatches}
		cutoffs[key] = info
		return info
	}
	candidates := make([]*storage.Record, 0, len(records))
	for _, record := range records {
		if n.storedDatasetPublicationPNMIsSelfOwned(record) {
			continue
		}
		providerID, sourceName := resolveLane(record)
		if providerID == "" && sourceName == "" {
			if _, schema, batchID := datasetPublicationRecordParts(record); schema != "" && batchID != "" {
				if _, _, whole := wholeLanePublicationWindow(record, batchID); !whole {
					if info := cutoffFor(strings.TrimSpace(record.PeerID), schema); info.ok && !info.currentBatches[batchID] {
						if publishedAt := datasetPublicationPNMPublishedAt(record); !publishedAt.IsZero() && publishedAt.Before(info.minPublishedAt) {
							// Unresolved historical batch $PNM strictly older than
							// every subscribed replace-current lane's current batch
							// from this peer on this schema: drop before
							// latestDatasetPublicationPNMBatchesByLane so catch-up
							// never walks backwards through un-held history (#1240).
							continue
						}
					}
				}
			}
		}
		candidates = append(candidates, record)
	}
	return latestDatasetPublicationPNMBatchesByLane(candidates, resolveLane)
}

func datasetPublicationPNMPublishedAt(record *storage.Record) time.Time {
	if record == nil {
		return time.Time{}
	}
	if sds.VerifySizePrefixedStructure("PNM.fbs", record.Data) == nil {
		raw := strings.TrimSpace(string(PNM.GetSizePrefixedRootAsPNM(record.Data, 0).PUBLISH_TIMESTAMP()))
		if raw != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				return parsed.UTC()
			}
		}
	}
	if !record.Timestamp.IsZero() {
		return record.Timestamp.UTC()
	}
	return time.Time{}
}

// replaceCurrentSchemaCatchupCutoff reports the oldest current publication
// timestamp across all active subscriptions from peerID for schema when every
// such subscription uses RetentionReplaceCurrent and already holds a current
// publication batch. Unresolved historical batch $PNMs strictly older than
// this cutoff cannot belong to any newer batch of any subscribed lane (stack
// #1240).
func (n *Node) replaceCurrentSchemaCatchupCutoff(peerID, schema string) (time.Time, map[string]bool, bool) {
	if n == nil || n.follows == nil || n.store == nil {
		return time.Time{}, nil, false
	}
	peerID = strings.TrimSpace(peerID)
	schema = strings.TrimSpace(schema)
	if peerID == "" || schema == "" {
		return time.Time{}, nil, false
	}
	n.follows.mu.Lock()
	var lanes []FollowKey
	for k, e := range n.follows.subs {
		if e.status.Refused != "" || k.Producer != peerID || k.Schema != schema {
			continue
		}
		lanes = append(lanes, k)
	}
	n.follows.mu.Unlock()
	if len(lanes) == 0 {
		return time.Time{}, nil, false
	}
	var minAt time.Time
	currentBatches := make(map[string]bool, len(lanes))
	for _, lane := range lanes {
		if n.laneRetentionRule(lane.Schema, lane.ProviderID, lane.SourceName) != channels.RetentionReplaceCurrent {
			return time.Time{}, nil, false
		}
		batchID, publishedAt, ok, err := n.store.LaneCurrentPublicationTime(lane.Schema, lane.ProviderID, lane.SourceName)
		if err != nil || !ok || publishedAt.IsZero() {
			return time.Time{}, nil, false
		}
		if batchID != "" {
			currentBatches[batchID] = true
		}
		if minAt.IsZero() || publishedAt.Before(minAt) {
			minAt = publishedAt
		}
	}
	return minAt, currentBatches, !minAt.IsZero()
}

// followedBatchSuperseded reports ErrDatasetPublicationSuperseded when the
// lane's connected followed stream already holds a different current batch
// matching the producer's current statement and pub was published before that
// current batch became held (stack #1240). This closes the window where a
// newly subscribed follower streams the producer's current batch before its
// $PNM arrives while older $PNMs still sit in PNM.fbs.
func (n *Node) followedBatchSuperseded(from peer.ID, pub storage.DatasetShardPublication) error {
	if n == nil || n.follows == nil || from == "" || strings.TrimSpace(pub.BatchID) == "" || pub.PublishedAt.IsZero() {
		return nil
	}
	key := normalizeFollowKey(FollowKey{
		Schema:     pub.SchemaName,
		ProviderID: pub.ProviderID,
		SourceName: pub.SourceName,
		Producer:   from.String(),
	})
	n.follows.mu.Lock()
	e, ok := n.follows.subs[key]
	if !ok || e.status.Refused != "" || e.status.PublicationsOnly {
		n.follows.mu.Unlock()
		return nil
	}
	connected := e.status.Connected
	startMode := e.status.Start
	batchHeld := e.batchHeld
	currentBatch := strings.TrimSpace(e.current.BatchID)
	statedBatch := strings.TrimSpace(e.stated.BatchID)
	waitingBatch := strings.TrimSpace(e.waiting.BatchID)
	currentAt := e.currentAt
	statedAt := e.statedAt
	n.follows.mu.Unlock()
	batchID := strings.TrimSpace(pub.BatchID)
	if batchID == currentBatch || batchID == statedBatch || batchID == waitingBatch {
		return nil
	}
	if connected && batchHeld && currentBatch != "" && currentBatch == statedBatch && !currentAt.IsZero() && pub.PublishedAt.Before(currentAt) {
		return fmt.Errorf("%w: manifest %s of %s %s/%s batch %q published %s is older than followed current batch %q held since %s",
			storage.ErrDatasetPublicationSuperseded, pub.ManifestCID, pub.SchemaName, pub.ProviderID, pub.SourceName,
			batchID, pub.PublishedAt.UTC().Format(time.RFC3339), currentBatch, currentAt.UTC().Format(time.RFC3339))
	}
	if startMode == FollowStartCurrent && statedBatch != "" && !statedAt.IsZero() && pub.PublishedAt.Before(statedAt) {
		return fmt.Errorf("%w: manifest %s of %s %s/%s batch %q published %s is older than producer's stated current batch %q observed at %s",
			storage.ErrDatasetPublicationSuperseded, pub.ManifestCID, pub.SchemaName, pub.ProviderID, pub.SourceName,
			batchID, pub.PublishedAt.UTC().Format(time.RFC3339), statedBatch, statedAt.UTC().Format(time.RFC3339))
	}
	return nil
}

func (n *Node) storedDatasetPublicationPNMIsSelfOwned(record *storage.Record) bool {
	if n == nil || n.host == nil || record == nil {
		return false
	}
	return strings.TrimSpace(record.PeerID) == n.host.ID().String()
}

func (n *Node) materializeStoredDatasetPublicationPNM(ctx context.Context, schema string, record *storage.Record) (materialized bool, err error) {
	from, _ := peer.Decode(record.PeerID)
	defer recoverPeerIngress("dataset-pnm-catchup", from, false, &err)
	var lastSignerMismatch error
	for _, from := range n.datasetPublicationSignerCandidates(strings.TrimSpace(record.PeerID)) {
		if !n.peerRegistry.IsTrusted(from) {
			continue
		}
		didMaterialize, err := n.materializeDatasetPublicationPNM(ctx, schema, record.Data, from)
		if err == nil {
			return didMaterialize, nil
		}
		if isDatasetPublicationSignerMismatch(err) {
			lastSignerMismatch = err
			continue
		}
		return false, fmt.Errorf("from %s: %w", from.ShortString(), err)
	}
	if lastSignerMismatch != nil {
		return false, lastSignerMismatch
	}
	return false, nil
}

func (n *Node) datasetPublicationSignerCandidates(storedPeerID string) []peer.ID {
	seen := make(map[peer.ID]bool)
	candidates := make([]peer.ID, 0, 4)
	if storedPeerID != "" {
		if id, err := peer.Decode(storedPeerID); err == nil {
			candidates = append(candidates, id)
			seen[id] = true
		}
	}
	if n == nil || n.peerRegistry == nil {
		return candidates
	}
	for _, trustedPeer := range n.peerRegistry.ListPeers() {
		if trustedPeer == nil || !n.peerRegistry.IsTrusted(trustedPeer.ID) || seen[trustedPeer.ID] {
			continue
		}
		candidates = append(candidates, trustedPeer.ID)
		seen[trustedPeer.ID] = true
	}
	return candidates
}

func isDatasetPublicationSignerMismatch(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "invalid PNM signature") ||
		strings.Contains(msg, "invalid Ed25519 signature") ||
		strings.Contains(msg, "invalid Secp256k1 signature") ||
		strings.Contains(msg, "no Ed25519 signing key found") ||
		strings.Contains(msg, "no signing key known") ||
		strings.Contains(msg, "does not match the provider's")
}

func isPermanentDatasetPublicationMaterializationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrDatasetPublicationMisstated) {
		return true
	}
	msg := err.Error()
	for _, marker := range []string{
		"buffer missing identifier",
		"does not match DPM FILE_ID",
		"DPM missing",
		"dataset export index",
		"offset/length outside shard",
		"frame length",
		"record CID mismatch",
		"SHA-256 does not match",
		"replayed result bytes do not match",
		"replayed result hash",
		"invalid PNM signature",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (n *Node) handleSubscription(sub *pubsub.Subscription, schema string) {
	defer n.wg.Done()

	for {
		msg, err := sub.Next(n.ctx)
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			log.Warnf("Error reading from subscription %s: %v", schema, err)
			continue
		}

		n.handleSchemaMessage(msg, schema)
	}
}

func (n *Node) handleSchemaMessage(msg *pubsub.Message, schema string) {
	defer recoverPeerIngress("schema-gossip/"+schema, msg.GetFrom(), true, nil)
	// StrictSign authenticates the original publisher. ReceivedFrom is
	// only the immediate relay and must not select the signing key.
	from := msg.GetFrom()
	if from == "" || from == n.host.ID() {
		return
	}

	// A trusted peer's PNM on the aggregate topic goes to the TipQueue
	// first (see below): when the trusted-import lane scope refuses its
	// lane, nothing of it is kept, not even the PNM row.
	trustedTip := schema == "PNM.fbs" && n.tipQueue != nil && n.peerRegistry != nil && n.peerRegistry.IsTrusted(from)
	if trustedTip {
		publication := *msg
		publication.ReceivedFrom = from
		if n.tipQueue.HandleMessageDeclined(&publication) {
			return
		}
	}

	// Process the message
	stored, err := n.protocol.HandlePubSubMessageStored(schema, msg.Data, from)
	if err != nil {
		log.Warnf("Failed to handle message on %s: %v", schema, err)
		n.raisePubSubPublicationRejected(from.String(), err)
	} else if stored {
		n.activityRing.Append("record_stored", from.String(), schema)
	}

	if schema == "PNM.fbs" && n.epmService != nil {
		go n.epmService.HandlePNMEPM(append([]byte(nil), msg.Data...), from.String())
	}
	n.emitSchemaBroadcast(schema, msg.Data)

	// The aggregate "PNM.fbs" topic is deliberately skipped by
	// materializeDatasetPublicationPNM (schema == "PNM.fbs" is a no-op
	// there; only the per-schema dataset topics materialize directly).
	// The TipQueue (Task D1) is that topic's consumer: forward only
	// messages from already-trusted peers, mirroring every other
	// trust gate in this file (e.g. materializeDatasetPublicationPNM,
	// catchUpDatasetShardPublicationsFromPeer) so an untrusted peer's
	// PNM never reaches the queue's fetch/pin/materialize path.
	// (Forwarded above, before the row is stored.)
}

func (n *Node) handleDatasetPublicationPNM(ctx context.Context, schema string, pnmBytes []byte, from peer.ID) error {
	if err := n.cacheDatasetPublicationMetadata(ctx, schema, pnmBytes, from); err != nil {
		log.Debugf("Dataset catalog from %s unavailable: %v", from.ShortString(), err)
	}
	materialized, err := n.materializeDatasetPublicationPNM(ctx, schema, pnmBytes, from)
	if materialized {
		// Activity-ring tap (M2 activity capability, caps/nodeactivity.go):
		// materialized==true means validity is already established (signed,
		// parsed, imported) — reject paths must never reach here.
		n.activityRing.Append("pnm_publication", from.String(), schema)
		// Pinned-dataset supersede (gateway loop G.4): the PNM pointer may
		// arrive after its feed-head import — re-evaluate on either event.
		n.scheduleDatasetSupersede(schema)
	}
	return err
}

// cacheStoredDatasetCatalogs retries announcements already received by the
// protocol. GossipSub does not periodically republish unchanged catalogs, so
// a skipped live fetch must not rely on another announcement. This also
// recovers received announcements after restart without requiring peer trust.
//
// It draws from two places, because since 74c82735c they hold different peers'
// announcements: the stored PNM records (which only a TRUSTED peer can write)
// and the pending lane (channels.RememberPendingDatasetAnnouncement), which is
// where a verified announcement from any peer goes when the single metadata
// fetch slot was busy.
func (n *Node) cacheStoredDatasetCatalogs(ctx context.Context, records []*storage.Record) {
	if n == nil || !n.datasetCatalogReplayMu.TryLock() {
		return
	}
	defer n.datasetCatalogReplayMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Rotate across the bounded existing PNM snapshot so one busy source
	// cannot permanently starve older announcements. Never queue more work
	// than one pass can handle; the next existing catch-up tick resumes it.
	for i := 0; i < min(len(records), 128) && ctx.Err() == nil; i++ {
		n.datasetCatalogReplayAt %= len(records)
		record := records[n.datasetCatalogReplayAt]
		n.datasetCatalogReplayAt++
		if record == nil || len(record.Data) < 12 || len(record.Data) > 65536 {
			continue
		}
		from, err := peer.Decode(strings.TrimSpace(record.PeerID))
		if err != nil {
			continue
		}
		if _, err := n.admitDatasetPublicationMetadata(ctx, "PNM.fbs", record.Data, from); err != nil {
			log.Debugf("Stored dataset catalog from %s unavailable: %v", from.ShortString(), err)
		}
	}
	n.replayPendingDatasetCatalogs(ctx)
}

// replayPendingDatasetCatalogs retries the announcements parked by
// admitDatasetPublicationMetadata when the metadata fetch slot was busy.
//
// Before 74c82735c the record store WAS this retry queue: the protocol stored
// every PNM announcement, so a skipped one came back on the next catch-up pass
// and, because the row was durable, after a restart too. That store write is
// now correctly restricted to trusted peers, which left announcements from
// everyone else with nowhere to wait. The pending lane is that queue, minus
// the public data plane the store write exposes.
//
// Settled announcements are deleted; retryable ones are left for the next pass
// and reaped by the lane's own TTL if no pass ever settles them.
func (n *Node) replayPendingDatasetCatalogs(ctx context.Context) {
	if n == nil || n.store == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	pending, err := channels.ReadPendingDatasetAnnouncements(n.store, time.Now())
	if err != nil {
		log.Debugf("Could not read parked dataset catalog announcements: %v", err)
		return
	}
	if len(pending) == 0 {
		return
	}
	// Same rotation discipline as the stored snapshot above: bounded work per
	// pass, resuming where the last pass stopped.
	for i := 0; i < min(len(pending), 128) && ctx.Err() == nil; i++ {
		n.pendingDatasetCatalogAt %= len(pending)
		entry := pending[n.pendingDatasetCatalogAt]
		n.pendingDatasetCatalogAt++
		from, decodeErr := peer.Decode(strings.TrimSpace(entry.PeerID))
		if decodeErr != nil {
			n.forgetPendingDatasetCatalog(entry)
			continue
		}
		admission, err := n.admitDatasetPublicationMetadata(ctx, "PNM.fbs", entry.PNM, from)
		if err != nil {
			log.Debugf("Parked dataset catalog from %s unavailable: %v", from.ShortString(), err)
		}
		if admission == datasetCatalogSettled {
			n.forgetPendingDatasetCatalog(entry)
		}
	}
}

func (n *Node) forgetPendingDatasetCatalog(entry channels.PendingDatasetAnnouncement) {
	if err := channels.ForgetPendingDatasetAnnouncement(n.store, entry.PeerID, entry.PNM); err != nil {
		log.Debugf("Could not drop parked dataset catalog from %s: %v", shortPeerID(entry.PeerID), err)
	}
}

// datasetCatalogAdmission says what is still owed to an announcement that has
// been offered to admitDatasetPublicationMetadata.
type datasetCatalogAdmission int

const (
	// datasetCatalogRetryLater: nothing durable happened and the reason can
	// change — the fetch slot was busy, a hard-distrust veto that an operator
	// may lift, a manifest fetch that failed. The announcement must be kept.
	datasetCatalogRetryLater datasetCatalogAdmission = iota
	// datasetCatalogSettled: the announcement is cached, was already cached,
	// is superseded, or can never be used (bad signature, wrong schema,
	// undecodable CID). Nothing is owed to it.
	datasetCatalogSettled
)

// cacheDatasetPublicationMetadata discovers signed public source catalogs.
// Admission to this small metadata cache grants no trust, subscription or pin.
func (n *Node) cacheDatasetPublicationMetadata(ctx context.Context, schema string, raw []byte, from peer.ID) error {
	_, err := n.admitDatasetPublicationMetadata(ctx, schema, raw, from)
	return err
}

// admitDatasetPublicationMetadata is cacheDatasetPublicationMetadata plus the
// answer the retry queue needs: whether this announcement still has a future.
// An error is not that answer — most of the nil-error returns below are
// "cannot act on this yet", not "done with it".
func (n *Node) admitDatasetPublicationMetadata(ctx context.Context, schema string, raw []byte, from peer.ID) (admission datasetCatalogAdmission, err error) {
	defer func() {
		if recover() != nil {
			// Bytes that panic a parse will panic it again. Nothing to retry.
			admission, err = datasetCatalogSettled, errors.New("malformed dataset catalog announcement")
		}
	}()
	if n == nil || n.store == nil || n.config == nil || from == "" || (n.host != nil && from == n.host.ID()) {
		return datasetCatalogSettled, nil
	}
	if strings.TrimSpace(n.config.Admin.IPFSAPIURL) == "" {
		// No fetcher configured yet. An operator can add one; the lane's TTL
		// bounds how long announcements wait for that to happen.
		return datasetCatalogRetryLater, nil
	}
	if n.peerRegistry != nil && n.peerRegistry.GetTrustLevel(from) == peers.Never {
		// A veto an operator can lift. Keep the announcement, fetch nothing.
		return datasetCatalogRetryLater, nil
	}
	if len(raw) < 12 || len(raw) > 65536 {
		return datasetCatalogSettled, errors.New("dataset announcement exceeds catalog bounds")
	}
	// EPM discovery already verifies the peer-bound profile. Do not open an
	// extra discovery fetch for an unknown announcement signer here.
	key, proof, err := verifyDatasetPublicationPNM(raw, n.datasetPublicationKeyCandidates(ctx, from, false))
	if err != nil {
		// The first candidate is always the key inside the announcer's own
		// peer ID, which does not change. Bytes that fail here fail forever.
		return datasetCatalogSettled, err
	}
	publicationSchema := datasetPublicationFileIDSchema(proof.FileID)
	if publicationSchema == "" || (schema != "PNM.fbs" && schema != publicationSchema) {
		return datasetCatalogSettled, nil
	}
	if _, err := cid.Decode(proof.CID); err != nil {
		return datasetCatalogSettled, err
	}
	// At most one metadata fetch at a time.
	if !n.datasetCatalogMu.TryLock() {
		// GossipSub does not republish an unchanged catalog, so a dropped
		// announcement is a catalog lost until the peer publishes a new one.
		// Park the VERIFIED bytes where a later pass — in this process or the
		// next — can retry them. This is not the record store and never
		// reaches the public data plane; see channels/dataset_catalog_pending.
		if err := channels.RememberPendingDatasetAnnouncement(n.store, from.String(), raw, time.Now()); err != nil {
			log.Debugf("Could not park dataset catalog announcement from %s: %v", from.ShortString(), err)
		}
		return datasetCatalogRetryLater, nil
	}
	defer n.datasetCatalogMu.Unlock()
	entries, err := channels.ReadDatasetCatalog(n.store, time.Now())
	if err != nil {
		return datasetCatalogRetryLater, err
	}
	for _, entry := range entries {
		if entry.PeerID == from.String() && entry.ManifestCID == proof.CID {
			return datasetCatalogSettled, nil
		}
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	manifest, err := newIPFSTipFetcher(n.config.Admin.IPFSAPIURL, channels.MaxDatasetCatalogManifestBytes).Fetch(fetchCtx, proof.CID)
	if err != nil {
		// A CID that is not resolvable right now may be later.
		return datasetCatalogRetryLater, err
	}
	if err := channels.RememberDatasetCatalog(n.store, from.String(), key, raw, manifest, time.Now()); err != nil {
		// Capacity or a manifest/announcement mismatch. Neither is worth
		// re-fetching on the next tick, but the lane's TTL reaps it either way.
		return datasetCatalogRetryLater, err
	}
	return datasetCatalogSettled, nil
}

// newTipQueueConfig returns the TipQueueConfig buildTipQueue constructs the
// live TipQueue from. internal/config has no dedicated tip-queue section
// yet (see the coordinator config.go snippet in the D1 task report), so
// this starts from pubsub.NewTipQueueConfig()'s built-in defaults
// (TTL/MaxQueueSize/FetchTimeout) and only overrides AutoFetch/AutoPin.
//
// Overriding them to true is safe specifically because forwarding into the
// TipQueue already only happens for messages from trusted peers
// (handleSubscription checks n.peerRegistry.IsTrusted before ever calling
// n.tipQueue.HandleMessage) — unlike a bare TipQueueConfig zero value,
// which is meant for a caller that has not yet applied any peer-trust
// gate. This mirrors materializeDatasetPublicationPNM's own behavior of
// unconditionally fetching from every trusted peer's dataset-publication
// PNM. Per-schema/per-source overrides (e.g. to turn auto-pin off for a
// noisy schema) remain available at runtime through the admin pinning API
// (internal/api/pinning.go, not yet mounted — see the D1 task report).
func (n *Node) newTipQueueConfig() *sdnpubsub.TipQueueConfig {
	cfg := sdnpubsub.NewTipQueueConfig()
	cfg.DefaultAutoFetch = true
	cfg.DefaultAutoPin = true

	// Task D3 coordinator handoff: fold the D4 resource caps into
	// config.yaml (config.TipQueueConfig) so operators can tune them
	// without a code change. Zero/unset keeps pubsub.NewTipQueueConfig's
	// built-in defaults — only override when explicitly configured > 0.
	if n.config != nil {
		if n.config.TipQueue.MaxFetchBytes > 0 {
			cfg.MaxFetchBytes = n.config.TipQueue.MaxFetchBytes
		}
		if n.config.TipQueue.MaxConcurrentFetches > 0 {
			cfg.MaxConcurrentFetches = n.config.TipQueue.MaxConcurrentFetches
		}
		if n.config.TipQueue.MinFetchInterval > 0 {
			cfg.MinFetchInterval = n.config.TipQueue.MinFetchInterval
		}
	}
	return cfg
}

// buildTipQueue constructs the PNM auto-fetch/auto-pin/TTL engine (Task
// D1). The TipQueue is the consumer for the aggregate "PNM.fbs" topic:
// materializeDatasetPublicationPNM explicitly ignores messages that arrive
// on that topic (schema == "PNM.fbs" short-circuits there) because
// per-schema dataset topics (e.g. "OMM.fbs") already materialize directly
// through the existing protocol pubsub handler. Content fetch/pin is only
// wired when admin.ipfs_api_url is configured, matching every other
// pinning-gated code path in this package
// (materializeDatasetPublicationPNM, PublishDatasetExportToIPFS, ...); with
// no IPFS API configured the queue still tracks/dedupes tips, it just
// cannot fetch or pin content.
func (n *Node) buildTipQueue() *sdnpubsub.TipQueue {
	tq := sdnpubsub.NewTipQueue(n.newTipQueueConfig())
	ipfsAPIURL := strings.TrimSpace(n.config.Admin.IPFSAPIURL)
	if ipfsAPIURL != "" {
		tq.SetFetcher(newIPFSTipFetcher(ipfsAPIURL, tq.Config().MaxFetchBytes))
		tq.SetPinner(tipPinner{pins: n.pins.Scope(pinpolicy.Tip, tq.Topic())})
	}
	if store := n.store; store != nil {
		// Archive-plane protection (graph task pin-archive-plane): the TTL
		// sweep consults the durable pin ledger and never unpins a CID held
		// by a role='archive' (TTL=0, permanent) entry.
		tq.SetPinRoleResolver(func(cidValue string) string {
			if store.IsArchivePinnedCID(cidValue) {
				return sdnpubsub.PinRoleArchive
			}
			return ""
		})
	}
	tq.OnTip(n.handleTipQueueTip)
	return tq
}

// enforceStorageQuota (Task D3) resolves the configured storage.max_size
// cap against the filesystem holding storage.path and, if the store is
// over cap, evicts the oldest records via
// storage.FlatSQLStore.GarbageCollectToQuota. Safe to call frequently: it
// is a cheap no-op once the store is back under the low-water mark (see
// quotaLowWaterMarkFraction in internal/storage/flatsql.go).
//
// Two callers wire this live: runStorageQuotaGC (a periodic sweep on
// storage.gc_interval, mirroring the TTL-sweeper/catch-up-loop precedent
// elsewhere in this file) and materializeDatasetPublicationPNM (right
// after a trusted peer's publication is accepted, so a trusted peer's
// flood evicts the store's own oldest records rather than filling the
// disk — the config context this task was handed off with).
func (n *Node) enforceStorageQuota() {
	if n == nil || n.store == nil || n.config == nil {
		return
	}
	maxBytes, err := n.StorageLimitBytes()
	if err != nil {
		log.Warnf("Storage quota: resolve storage.max_size: %v", err)
		return
	}
	if maxBytes <= 0 {
		return
	}
	// DiskUsageBytes is an additional trigger signal alongside
	// LiveRecordBytes (which GarbageCollectToQuota itself measures and
	// enforces against) — see DiskUsageBytes's doc on why raw on-disk
	// bytes can exceed the live dataset for an append-only stream store.
	// Either signal being over cap is reason enough to run a pass.
	overCap := false
	if live, err := n.store.LiveRecordBytes(); err == nil && live > maxBytes {
		overCap = true
	}
	if diskUsage, err := n.store.DiskUsageBytes(); err == nil && diskUsage > maxBytes {
		overCap = true
	}
	if !overCap {
		return
	}
	deleted, err := n.store.GarbageCollectToQuota(maxBytes)
	if err != nil {
		log.Warnf("Storage quota enforcement failed: %v", err)
		return
	}
	if deleted > 0 {
		log.Infof("Storage quota enforcement evicted %d oldest record(s) (cap %d bytes)", deleted, maxBytes)
	}
}

// runStorageQuotaGC is the periodic storage-quota sweep (Task D3),
// started from Start() when a store is present. Interval is
// storage.gc_interval (default 1h via config.ResolveGCInterval). Follows
// the same ticker/n.ctx-shutdown shape as maintainBootstrapConnections and
// the dataset-publication catch-up loops elsewhere in this file.
func (n *Node) runStorageQuotaGC() {
	interval, err := n.config.Storage.ResolveGCInterval()
	if err != nil {
		log.Warnf("Storage quota GC: invalid storage.gc_interval, using default: %v", err)
		interval = config.DefaultStorageGCInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	n.runStorageQuotaGCWithTicks(ticker.C)
}

func (n *Node) runStorageQuotaGCWithTicks(ticks <-chan time.Time) {
	defer n.wg.Done()

	if n.ctx.Err() != nil {
		return
	}
	for {
		select {
		case <-n.ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			if n.ctx.Err() != nil {
				return
			}
			n.enforceStorageQuota()
		}
	}
}

// runBandwidthHistorySampler periodically snapshots n.bandwidthCounter's
// cumulative totals/rates into n.bandwidthHistory (M1 node-status
// capability, caps/nodestatus.go), so node_status_read.status can serve a
// ~2-minute sparkline (nodeStatusBandwidthHistoryCapacity samples at
// nodeStatusBandwidthSampleInterval). Started from Start() only when a
// bandwidth counter is wired; stopped via n.ctx.Done()/n.wg.Wait() in
// Stop(), the same shape as runStorageQuotaGC above.
func (n *Node) runBandwidthHistorySampler() {
	defer n.wg.Done()

	ticker := time.NewTicker(nodeStatusBandwidthSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			stats := n.bandwidthCounter.GetBandwidthTotals()
			n.bandwidthHistory.Add(caps.BandwidthHistorySample{
				At:       time.Now().UTC(),
				TotalIn:  stats.TotalIn,
				TotalOut: stats.TotalOut,
				RateIn:   stats.RateIn,
				RateOut:  stats.RateOut,
			})
		}
	}
}

// ipfsTipFetcher adapts Kubo's /api/v0/cat RPC to pubsub.ContentFetcher,
// enforcing the TipQueue per-fetch size ceiling (Task D4) directly here
// rather than through storage.FetchIPFSBlockByCID: that helper has no
// built-in limit (it reads the whole response body via io.ReadAll), and
// internal/storage is out of scope for this change, so a fully-trusted
// but compromised/misbehaving peer could otherwise drive an unbounded
// download merely by announcing a huge CID on the aggregate PNM.fbs topic.
// maxBytes <= 0 disables the cap; buildTipQueue always supplies
// tq.Config().MaxFetchBytes, which pubsub.NewTipQueue normalizes to
// sdnpubsub.DefaultMaxFetchBytes when unset, so that should not happen on
// the live startup path.
type ipfsTipFetcher struct {
	apiURL   string
	maxBytes int64
	client   *http.Client
	// providerAddrs, when set, name the publisher's Kubo multiaddrs. The
	// fetch registers the first dialable one with the peering service for
	// its duration (storage.PeerIPFSProvider): Bitswap broadcast control
	// never asks a merely connected provider for a block.
	providerAddrs []string
}

// withProviderAddrs returns a copy that peers with one of addrs for each fetch.
func (f *ipfsTipFetcher) withProviderAddrs(addrs ...string) *ipfsTipFetcher {
	copied := *f
	copied.providerAddrs = append([]string(nil), addrs...)
	return &copied
}

func newIPFSTipFetcher(apiURL string, maxBytes int64) *ipfsTipFetcher {
	return &ipfsTipFetcher{apiURL: apiURL, maxBytes: maxBytes, client: http.DefaultClient}
}

// Fetch fetches cidValue's content, rejecting it (without downloading the
// full body, when Kubo's block/stat pre-check reports the size) if it
// exceeds f.maxBytes. When a pre-check isn't available or doesn't apply
// (block/stat reports the size of a single block, not a chunked UnixFS
// file's cumulative size, so it can only prove "too large," never prove
// "small enough"), the read itself is hard-limited via io.LimitReader so
// this function never buffers more than maxBytes+1 bytes regardless of
// how much content Kubo is willing to serve.
func (f *ipfsTipFetcher) Fetch(ctx context.Context, cidValue string) ([]byte, error) {
	cidValue = strings.TrimSpace(cidValue)
	if cidValue == "" {
		return nil, fmt.Errorf("cid is required")
	}
	if strings.TrimSpace(f.apiURL) == "" {
		return nil, fmt.Errorf("ipfs api url is required")
	}
	client := f.client
	if client == nil {
		client = http.DefaultClient
	}

	if f.maxBytes > 0 {
		if size, ok := f.statSize(ctx, client, cidValue); ok && size > f.maxBytes {
			return nil, fmt.Errorf("%w: cid %s reports size %d bytes (cap %d)", sdnpubsub.ErrFetchTooLarge, cidValue, size, f.maxBytes)
		}
	}

	for _, addr := range f.providerAddrs {
		release, err := storage.PeerIPFSProvider(ctx, f.apiURL, addr)
		if err != nil {
			log.Debugf("tip fetch %s: provider %s not peered: %v", cidValue, addr, err)
			continue
		}
		defer release()
		break
	}

	endpoint, err := url.JoinPath(strings.TrimRight(f.apiURL, "/"), "/api/v0/cat")
	if err != nil {
		return nil, fmt.Errorf("build IPFS URL: %w", err)
	}
	reqURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse IPFS URL: %w", err)
	}
	query := reqURL.Query()
	query.Set("arg", cidValue)
	reqURL.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create IPFS request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post IPFS cat: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("IPFS cat failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	maxBytes := f.maxBytes
	if maxBytes <= 0 {
		maxBytes = sdnpubsub.DefaultMaxFetchBytes
	}

	// Read at most maxBytes+1 so a body that is exactly at the cap can be
	// distinguished from one that exceeds it, without ever buffering more
	// than a single byte past the limit.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read IPFS CID bytes: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: cid %s exceeded %d bytes", sdnpubsub.ErrFetchTooLarge, cidValue, maxBytes)
	}
	return data, nil
}

// statSize best-effort queries Kubo's /api/v0/block/stat for cidValue's
// size. It returns ok=false on any error, unsupported endpoint (e.g. a
// test double that only implements /api/v0/cat), or non-positive size --
// callers must treat ok=false as "unknown," not "small," and fall back to
// the hard read limit in Fetch.
func (f *ipfsTipFetcher) statSize(ctx context.Context, client *http.Client, cidValue string) (int64, bool) {
	endpoint, err := url.JoinPath(strings.TrimRight(f.apiURL, "/"), "/api/v0/block/stat")
	if err != nil {
		return 0, false
	}
	reqURL, err := url.Parse(endpoint)
	if err != nil {
		return 0, false
	}
	query := reqURL.Query()
	query.Set("arg", cidValue)
	reqURL.RawQuery = query.Encode()

	statCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(statCtx, http.MethodPost, reqURL.String(), nil)
	if err != nil {
		return 0, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, false
	}
	var stat struct {
		Size int64
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&stat); err != nil {
		return 0, false
	}
	if stat.Size <= 0 {
		return 0, false
	}
	return stat.Size, true
}

// tipPinner adapts the node pin policy (TIP, feed = the tip topic) to
// pubsub.ContentPinner. TTL is not sent to Kubo (pins have no TTL);
// TipQueue.sweepExpiredPins enforces it by calling Unpin.
type tipPinner struct {
	pins pinpolicy.Scope
}

func (p tipPinner) Pin(ctx context.Context, cidValue string, _ time.Duration) error {
	_, err := p.pins.PinCID(ctx, cidValue, 0)
	return err
}

func (p tipPinner) Unpin(ctx context.Context, cidValue string) error {
	return p.pins.Unpin(ctx, cidValue)
}

// handleTipQueueTip is the TipQueue OnTip handler: it drives the SAME
// materialization function the direct per-schema-topic pubsub path uses
// (materializeDatasetPublicationPNM), reusing its trust check, replay-state
// dedupe, and fetch/import logic rather than duplicating any of it. This is
// what turns a queued "PNM.fbs" tip into rows landing in the
// per-(producer,standard) FlatSQL tables; TipQueue's own processTip
// (AutoFetch/AutoPin) independently pins the manifest CID itself for
// durability, in parallel.
func (n *Node) handleTipQueueTip(tip *sdnpubsub.Tip, _ sdnpubsub.ResolvedConfig) {
	if n == nil || tip == nil || len(tip.RawPNM) == 0 || n.store == nil || n.peerRegistry == nil {
		return
	}
	schema := datasetPublicationFileIDSchema(tip.SchemaType)
	if schema == "" {
		log.Debugf("TipQueue: PNM FILE_ID %q does not resolve to a dataset schema; skipping materialization", tip.SchemaType)
		return
	}
	from, err := peer.Decode(tip.PeerID)
	if err != nil {
		log.Debugf("TipQueue: cannot decode tip peer ID %q: %v", tip.PeerID, err)
		return
	}
	defer recoverPeerIngress("tipqueue-tip", from, true, nil)
	materialized, laneRefused, err := n.materializeDatasetPublicationPNMLane(n.ctx, schema, tip.RawPNM, from)
	if laneRefused {
		// The trusted-import lane scope refused the lane: the queue keeps
		// nothing of the tip (no fetch, no pin, no stored PNM row).
		tip.Decline()
		return
	}
	if err != nil {
		log.Warnf("TipQueue: dataset PNM materialization failed for %s on %s from %s: %v", tip.CID, schema, from.ShortString(), err)
		n.raisePublicationRejected(from.String(), err)
		return
	}
	if materialized {
		n.scheduleDatasetSupersede(schema)
		log.Infof("TipQueue: materialized dataset publication from %s on %s (cid=%s)", from.ShortString(), schema, tip.CID)
	}
}

// mayAcceptPush decides whether a peer may write records into this node's
// store, for protocol.PushAuthorizer.
//
// The default is trust, using the SAME predicate the dataset-PNM path has
// always used (IsTrusted, i.e. >= Trusted). Deliberately not >= Standard:
// cacheFetchedDiscoveredNodeEPM assigns Standard to every peer discovered
// through the SDN rendezvous tag, so a Standard gate would be satisfied by
// discovery and would gate nothing at all.
//
// No registry means no way to establish trust, so nothing is trusted.
func (n *Node) mayAcceptPush(id peer.ID) bool {
	if n == nil {
		return false
	}
	if n.config != nil && strings.EqualFold(strings.TrimSpace(n.config.Network.AcceptPushFrom), config.AcceptPushFromAny) {
		return true
	}
	if n.peerRegistry == nil {
		return false
	}
	return n.peerRegistry.IsTrusted(id)
}

// Trusting a peer's publications does not authorize reading private tables.
func (n *Node) mayReadPrivate(id peer.ID) bool {
	return n != nil && n.peerRegistry != nil && id != "" && n.peerRegistry.EffectiveTrustLevel(id) >= peers.Admin
}

// handleTrustLevelChange is the Task D2 trust-change hook: it auto-
// subscribes (and backfills) a peer promoted to Full trust or above, and
// auto-unsubscribes a peer demoted below Full. Registered on
// n.peerRegistry in init() via OnTrustChange, which dispatches
// asynchronously, so this never runs on the goroutine that mutated trust.
func (n *Node) handleTrustLevelChange(id peer.ID, old, newLevel peers.TrustLevel) {
	if n == nil {
		return
	}
	wasFull := old >= peers.Full
	isFull := newLevel >= peers.Full
	switch {
	case isFull && !wasFull:
		n.subscribeFullyTrustedPeer(id)
	case wasFull && !isFull:
		n.unsubscribeFullyTrustedPeer(id)
	}
}

// subscribeFullyTrustedPeer reacts to a peer's promotion to Full trust (or
// above). Gossipsub topics in this codebase are not peer-scoped (every
// schema topic, including the aggregate "PNM.fbs" topic, is already joined
// for every peer regardless of trust — see setupSchemaPubSubTopics), so
// there is no separate per-peer topic to join here. What promotion to Full
// actually changes is (1) the TipQueue's own trusted-source bookkeeping,
// which the admin pinning API surfaces, and (2) whether this peer's
// already-stored/available publications get materialized. Since 1.2.0 a
// lane is imported only by subscription, so promotion starts no import of
// its own: the subscriptions naming this peer, and the $PNM catch-up, which
// admits only subscribed lanes, carry on as they are.
func (n *Node) subscribeFullyTrustedPeer(id peer.ID) {
	if n.tipQueue != nil {
		n.tipQueue.Config().TrustSource(id.String())
	}
}

// unsubscribeFullyTrustedPeer reacts to a peer's demotion below Full trust,
// undoing subscribeFullyTrustedPeer's TipQueue bookkeeping. There is no
// live materialization to undo: every consumer of this peer's data
// (materializeDatasetPublicationPNM, catch-up loops, handleTipQueueTip) is
// already gated on live IsTrusted()/EffectiveTrustLevel() checks, so a
// demoted peer simply stops being materialized going forward without any
// further action here.
func (n *Node) unsubscribeFullyTrustedPeer(id peer.ID) {
	if n.tipQueue != nil {
		n.tipQueue.Config().UntrustSource(id.String())
	}
}

// scheduleDatasetSupersede runs the pinned-dataset supersede evaluation for
// one schema in the background (gateway loop G.4). Evaluations are
// serialized (datasetSupersedeMu) and idempotent, so overlapping triggers
// (feed-head import + PNM arrival) converge.
func (n *Node) scheduleDatasetSupersede(schema string) {
	if n == nil || n.store == nil || n.config == nil {
		return
	}
	peers := n.config.Gateway.PinnedPeers(schema)
	if len(peers) == 0 {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.datasetSupersedeMu.Lock()
		defer n.datasetSupersedeMu.Unlock()
		n.supersedePinnedDatasetBatches(schema, peers)
	}()
}

// supersedePinnedDatasetBatches keeps exactly ONE materialized publication
// batch per pinned (peer, schema): the newest batch (by signed-PNM publish
// order — the same selection rule the /latest serving path uses) that is
// fully materialized locally. Every other batch of the same
// (provider, source, schema) group is evicted (storage.SupersedeSourceBatches:
// chunked control-row eviction + cached shard/index file removal;
// publication metadata rows are kept as the catch-up dedup record). The
// node's own provider identity is never superseded — a provider manages its
// own publication history.
func (n *Node) supersedePinnedDatasetBatches(schema string, peers []string) {
	opts := n.buildP2PCapOptions()
	self := ""
	if n.host != nil {
		self = n.host.ID().String()
	}
	for _, peerID := range peers {
		if peerID == "" || peerID == self {
			continue
		}
		candidates := caps.LatestBatchCandidates(opts, peerID, schema, 0)
		for _, candidate := range candidates {
			content, ok, err := n.store.MaterializedDatasetBatch(schema, candidate.BatchID, storage.DatasetBatchOptions{})
			if err != nil {
				log.Warnf("gateway.pin supersede %s %s: probe batch %s: %v", peerID, schema, candidate.BatchID, err)
				break
			}
			if !ok {
				continue // newest not fully materialized yet — keep waiting
			}
			// Only replace-current evicts. Keep-all keeps the records and drops
			// the older pulls' files and pins; archive-all keeps everything.
			rule := n.laneRetentionRule(schema, content.ProviderID, content.SourceName)
			switch rule {
			case channels.RetentionArchiveAll:
				log.Debugf("gateway.pin supersede %s %s: %s/%s keeps every version, batch %s left in place", peerID, schema, content.ProviderID, content.SourceName, content.BatchID)
			case channels.RetentionKeepAll:
				n.keepLaneHistory(schema, content.ProviderID, content.SourceName)
			}
			if rule != channels.RetentionReplaceCurrent {
				break
			}
			result, err := n.store.SupersedeSourceBatches(schema, content.ProviderID, content.SourceName, content.BatchID)
			if err != nil {
				log.Warnf("gateway.pin supersede %s %s: evict batches superseded by %s: %v", peerID, schema, content.BatchID, err)
				break
			}
			if result.TagsDeleted > 0 || result.RecordsDeleted > 0 || result.FilesDeleted > 0 {
				log.Infof("gateway.pin supersede %s %s: keeping batch %s (%s/%s, %d records) — evicted %d source-tag rows, %d records, %d cached publication files",
					peerID, schema, content.BatchID, content.ProviderID, content.SourceName, content.RecordCount,
					result.TagsDeleted, result.RecordsDeleted, result.FilesDeleted)
			}
			break // newest servable batch found and kept; older candidates are the evictees
		}
	}
}

func (n *Node) materializeDatasetPublicationPNM(ctx context.Context, schema string, pnmBytes []byte, from peer.ID) (bool, error) {
	materialized, _, err := n.materializeDatasetPublicationPNMLane(ctx, schema, pnmBytes, from)
	return materialized, err
}

// datasetPNMLaneRefused remembers the PNMs whose lane the trusted-import
// scope refused (pnmKey -> true), so a re-announcement inside the 24-hour
// in-memory mark is declined too, not fetched and pinned by the TipQueue.
var datasetPNMLaneRefused sync.Map

// forgetDeclinedDatasetPNMs drops the marks of the PNMs whose lane was not
// imported (refused or streamed), so the next stored-$PNM catch-up reads
// them again: a lane that starts keeping its publications gets its current
// one now, not after the 24-hour mark.
func (n *Node) forgetDeclinedDatasetPNMs() {
	datasetPNMLaneRefused.Range(func(k, _ any) bool {
		datasetPNMLaneRefused.Delete(k)
		if key, ok := k.(string); ok {
			n.clearDatasetPNMMaterialized(key)
		}
		return true
	})
}

// materializeDatasetPublicationPNMLane is materializeDatasetPublicationPNM
// that also reports whether the lane scope refused the publication's lane.
func (n *Node) materializeDatasetPublicationPNMLane(ctx context.Context, schema string, pnmBytes []byte, from peer.ID) (materialized bool, refused bool, err error) {
	defer recoverPeerIngress("dataset-pnm-import", from, false, &err)
	if err := sds.VerifySizePrefixedStructure("PNM.fbs", pnmBytes); err != nil {
		return false, false, err
	}
	materialized, err = n.materializeDatasetPublicationPNMInner(ctx, schema, pnmBytes, from)
	if errors.Is(err, storage.ErrDatasetPublicationLaneNotImported) {
		return false, true, nil
	}
	if err == nil && !materialized && len(pnmBytes) > 0 && PNM.SizePrefixedPNMBufferHasIdentifier(pnmBytes) {
		pnm := PNM.GetSizePrefixedRootAsPNM(pnmBytes, 0)
		key := strings.TrimSpace(string(pnm.CID())) + "\x00" + strings.TrimSpace(string(pnm.FILE_ID()))
		if _, refused := datasetPNMLaneRefused.Load(key); refused {
			return false, true, nil
		}
	}
	return materialized, false, err
}

func (n *Node) materializeDatasetPublicationPNMInner(ctx context.Context, schema string, pnmBytes []byte, from peer.ID) (bool, error) {
	if err := sds.VerifySizePrefixedStructure("PNM.fbs", pnmBytes); err != nil {
		return false, err
	}
	if schema == "PNM.fbs" {
		return false, nil
	}
	if n == nil || n.store == nil || n.peerRegistry == nil {
		return false, nil
	}
	if !n.peerRegistry.IsTrusted(from) {
		log.Debugf("Skipping dataset PNM materialization from non-trusted peer %s on %s", from.ShortString(), schema)
		return false, nil
	}
	ipfsAPIURL := strings.TrimSpace(n.config.Admin.IPFSAPIURL)
	if ipfsAPIURL == "" {
		return false, fmt.Errorf("trusted dataset PNM received from %s but admin.ipfs_api_url is not configured", from.ShortString())
	}
	pnm := PNM.GetSizePrefixedRootAsPNM(pnmBytes, 0)
	if publicationSchema := datasetPublicationFileIDSchema(string(pnm.FILE_ID())); publicationSchema != "" && publicationSchema != schema {
		log.Debugf("Skipping dataset PNM materialization from %s on %s: FILE_ID schema is %s", from.ShortString(), schema, publicationSchema)
		return false, nil
	}
	pnmCID := strings.TrimSpace(string(pnm.CID()))
	fileID := strings.TrimSpace(string(pnm.FILE_ID()))
	pnmKey := pnmCID + "\x00" + fileID
	if pnmKey == "\x00" {
		return false, nil
	}
	replayState, found, err := n.store.DatasetPublicationReplayState(pnmKey)
	if err != nil {
		return false, fmt.Errorf("read dataset publication replay state: %w", err)
	}
	if found {
		switch replayState.State {
		case storage.DatasetPublicationReplayStatePermanentError:
			return false, nil
		case storage.DatasetPublicationReplayStateMaterialized:
			return n.backfillMaterializedDatasetPublication(ctx, schema, pnmBytes, pnmCID, pnmKey, from)
		}
	}
	if n.datasetPNMAlreadyMaterialized(pnmKey) {
		return false, nil
	}

	providerPublicKey, _, err := verifyDatasetPublicationPNM(pnmBytes, n.datasetPublicationKeyCandidates(ctx, from, true))
	if err != nil {
		return false, fmt.Errorf("dataset publication PNM from %s: %w", from.ShortString(), err)
	}
	// lane is the subscribed lane the publication carries; deferred is set
	// when it waits for the lane's stream (LaneAllowed).
	var lane FollowKey
	deferred := false
	workDir := filepath.Join(n.config.Storage.Path, datasetPublicationReplayWorkRoot)
	// The blocks this import fetches land in the local Kubo unpinned. Kubo's
	// garbage collection does not start until the store has taken the
	// publication (kubo.Node.HoldGC), and an import waits for a running one.
	// It waits under the node context, as the import runs: the gossip
	// handler's ctx ends after 5 seconds, a collection of a large repository
	// takes longer, and an import that went on without the hold would fetch
	// blocks under the sweep. Without the hold (the node is stopping) nothing
	// is fetched; the stored-$PNM catch-up takes the publication up again.
	holdCtx := n.ctx
	if holdCtx == nil {
		holdCtx = context.Background()
	}
	releaseGC, held := n.kubo.HoldGC(holdCtx)
	if !held {
		n.clearDatasetPNMMaterialized(pnmKey)
		return false, fmt.Errorf("dataset publication PNM from %s not imported: the node is stopping", from.ShortString())
	}
	defer releaseGC()
	// The announcing peer holds the publication: Kubo asks it for the blocks
	// while they are fetched, also when this node follows no lane from it
	// (stack #2585: every such fetch ended at the budget).
	defer n.follows.peerForFetch(from)()
	// The 2-minute budget bounds the FETCH only. The import runs under the
	// node context, like the feed-head path's: a 42K-record shard takes
	// minutes on host-01, and while the budget also bounded the import every
	// attempt stopped at the deadline and the next began again at record 0,
	// so the shard never landed (2026-09-28). The import still takes the
	// store lock one chunk at a time, and cancelling the node context (the
	// shutdown drain) still stops it before the next chunk.
	result, err := storage.MaterializeDatasetPublication(n.ctx, n.store, storage.DatasetPublicationReplayOptions{
		PNM:               pnmBytes,
		ProviderPublicKey: providerPublicKey,
		FetchByCID: func(ctx context.Context, cid string, maxBytes int64) ([]byte, error) {
			return storage.FetchIPFSBlockByCIDUpTo(ctx, ipfsAPIURL, cid, maxBytes)
		},
		FetchByCIDToFile: func(ctx context.Context, cid, path string, maxBytes int64) error {
			return storage.FetchIPFSBlockByCIDToFileUpTo(ctx, ipfsAPIURL, cid, path, maxBytes)
		},
		FetchRetryDelays: []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second},
		FetchBudget:      datasetPublicationFetchBudget,
		WorkDir:          workDir,
		// The gossiped PNM, the TipQueue tip and the stored-PNM catch-up all
		// land in this function: a lane is imported only when this node
		// subscribes to it from the peer that sent it, asked once the signed
		// DPM names the lane, before the shard or index is fetched.
		LaneAllowed: func(laneSchema, providerID, sourceName string) bool {
			if n.subscribedFrom(from, laneSchema, providerID, sourceName) {
				lane = FollowKey{Schema: laneSchema, ProviderID: providerID, SourceName: sourceName, Producer: from.String()}
				// A lane whose followed stream is connected and holds its
				// current batch receives the publication's records on the
				// stream, in sequence: its shard is not fetched and imported
				// a second time. A lane whose stream has not settled since
				// the lane started leaves the publication to the stored-$PNM
				// catch-up (Node.followPublication). A lane whose stream the
				// producer refuses, or whose current batch is not held,
				// imports here, and so does an archive-all lane, whose rule
				// keeps each publication's DAG (its records are stored once
				// by content address), and a lane whose subscription keeps
				// its publications (a gateway host: its readers fetch the
				// producer's manifests and shards from it).
				if n.laneRetentionRule(laneSchema, providerID, sourceName) == channels.RetentionArchiveAll ||
					n.followKeepsPublications(from, laneSchema, providerID, sourceName) {
					return true
				}
				switch n.followPublication(from, laneSchema, providerID, sourceName) {
				case followPublicationStreamed:
					key := "streamed|" + from.String() + "|" + laneSchema + "|" + providerID + "|" + sourceName
					if _, seen := unsubscribedLaneLog.LoadOrStore(key, true); !seen {
						log.Infof("Not fetching the publications of %s %s/%s from %s: their records arrive on the followed stream", laneSchema, providerID, sourceName, from.ShortString())
					}
					return false
				case followPublicationDeferred:
					deferred = true
					log.Infof("Publication %s of %s %s/%s from %s waits for the lane's followed stream, which has not held the producer's current batch since the lane started; the stored-$PNM catch-up takes it up again",
						fileID, laneSchema, providerID, sourceName, from.ShortString())
					return false
				}
				return true
			}
			key := from.String() + "|" + laneSchema + "|" + providerID + "|" + sourceName
			if _, seen := unsubscribedLaneLog.LoadOrStore(key, true); !seen {
				log.Infof("Not importing %s %s/%s from %s: this node does not subscribe to that lane from that peer", laneSchema, providerID, sourceName, from.ShortString())
			}
			return false
		},
		BatchSuperseded: func(pub storage.DatasetShardPublication) error {
			if n.laneRetentionRule(pub.SchemaName, pub.ProviderID, pub.SourceName) != channels.RetentionReplaceCurrent {
				return nil
			}
			if err := n.store.DatasetPublicationOlderThanCurrentBatch(pub); err != nil {
				return err
			}
			return n.followedBatchSuperseded(from, pub)
		},
		// The import is under the running guard of the followed lanes: one
		// reservation, the same free disk reserve and record ceiling.
		Reserve: func(records int, bytes int64) (func(), error) {
			if n.follows == nil {
				return func() {}, nil
			}
			return n.follows.reserve(records, bytes)
		},
	})
	if errors.Is(err, storage.ErrDatasetPublicationSuperseded) {
		// Not a fault: the producer published the window again since, and
		// this store holds that publication (stack #3101). The in-memory
		// mark stays, so it is not read again for 24 hours.
		log.Infof("Not importing publication %s of %s from %s: %v", fileID, schema, from.ShortString(), err)
		return false, nil
	}
	if errors.Is(err, storage.ErrDatasetPublicationLaneNotImported) && deferred {
		// Left for the stored-$PNM catch-up: no mark, no replay state.
		n.clearDatasetPNMMaterialized(pnmKey)
		return false, err
	}
	if errors.Is(err, errFollowStopped) {
		// The running guard stopped it: tried again by the stored-$PNM
		// catch-up (every datasetPublicationCatchupInterval), as a stopped
		// stream is checked again; no mark, no replay state.
		n.clearDatasetPNMMaterialized(pnmKey)
		n.follows.publicationStopped(lane, fileID, err)
		return false, fmt.Errorf("%w: %w", storage.ErrDatasetPublicationLaneNotImported, err)
	}
	if errors.Is(err, storage.ErrDatasetPublicationMisstated) {
		// The signed DPM states sizes the publication does not keep: alert
		// publication_misstated on the lane with both figures; recorded as a
		// permanent error below, so it is not fetched again.
		n.follows.publicationMisstated(lane, from, fileID, err)
	}
	if errors.Is(err, storage.ErrDatasetPublicationLaneNotImported) {
		// Skipped, not failed: the in-memory mark stays, so the same PNM is
		// not fetched again for 24 hours, and no replay state is written, so
		// a later subscription imports it. The caller learns the lane was
		// refused (the TipQueue then neither queues nor pins the tip).
		datasetPNMLaneRefused.Store(pnmKey, true)
		return false, err
	}
	if err != nil {
		if isPermanentDatasetPublicationMaterializationError(err) {
			if stateErr := n.store.UpsertDatasetPublicationReplayState(storage.DatasetPublicationReplayState{
				PNMKey:     pnmKey,
				SchemaName: schema,
				PNMCID:     pnmCID,
				FileID:     fileID,
				State:      storage.DatasetPublicationReplayStatePermanentError,
				Error:      err.Error(),
			}); stateErr != nil {
				return false, fmt.Errorf("%w; record dataset publication replay state: %v", err, stateErr)
			}
		} else {
			n.clearDatasetPNMMaterialized(pnmKey)
		}
		return false, err
	}
	if err := n.store.UpsertDatasetPublicationReplayState(storage.DatasetPublicationReplayState{
		PNMKey:     pnmKey,
		SchemaName: result.SchemaName,
		PNMCID:     pnmCID,
		FileID:     fileID,
		State:      storage.DatasetPublicationReplayStateMaterialized,
	}); err != nil {
		log.Warnf("Failed to record dataset publication replay state for %s on %s: %v", from.ShortString(), schema, err)
	}
	if result.AlreadyImported {
		log.Infof("Materialized trusted dataset update from %s on %s: schema=%s records=%d manifest=%s shard=%s already imported by the feed-head path (not fetched again)",
			from.ShortString(), schema, result.SchemaName, result.RecordCount, result.ManifestCID, result.ShardCID)
	} else {
		log.Infof("Materialized trusted dataset update from %s on %s: schema=%s imported=%d manifest=%s shard=%s",
			from.ShortString(), schema, result.SchemaName, result.Imported, result.ManifestCID, result.ShardCID)
	}
	// A publication from this producer landed: whatever it was being rejected
	// for, it is not being rejected now.
	n.clearPublicationRejected(from.String())
	n.follows.publicationImported(lane, result.Imported)
	// The rows this node lists of the publication take the completion the
	// producer states for it (follow_completion.go).
	n.followedPublicationHeld(from, result.SchemaName, result.ProviderID, result.SourceName)

	// Materialization fetched these blocks through the local Kubo API, so
	// they are already in the blockstore but unpinned. The lane's retention
	// rule decides what the store keeps: ArchiveAll keeps the whole
	// referenced DAG (manifest, shard, index, PNM) in the pin ledger (Kubo
	// pins follow the node pin policy); ReplaceCurrent keeps this batch as the lane's one current set and
	// evicts the previous one.
	if n.host == nil || from != n.host.ID() {
		n.applyLaneRetention(result.SchemaName, result.ProviderID, result.SourceName,
			storage.RetainCandidate{BatchID: result.BatchID, PublishedAt: result.PublishedAt},
			datasetPublicationPins(result.ShardCID, result.IndexCID, result.ManifestCID, pnmCID))
	}

	// Storage quota enforcement (Task D3): a trusted peer materializing a
	// large/frequent publication flood should evict this store's own
	// oldest records rather than filling the disk. Dispatched in the
	// background (n.wg-tracked, same ad-hoc pattern as
	// subscribeFullyTrustedPeer's catch-up dispatch above) so quota
	// bookkeeping never adds latency to the materialization path itself.
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.enforceStorageQuota()
	}()
	return true, nil
}

// backfillMaterializedDatasetPublication registers the sdn_dataset_shard_publications
// listing row for a publication whose records were already materialized without
// recording that listing row (for example across an upgrade from builds prior to
// follower listing registration). It reads only locally held IPFS content and
// returns quickly once the manifest is already listed.
func (n *Node) backfillMaterializedDatasetPublication(ctx context.Context, schema string, pnmBytes []byte, manifestCID, pnmKey string, from peer.ID) (bool, error) {
	has, err := n.store.HasDatasetShardPublicationByManifestCID(schema, manifestCID)
	if err != nil {
		return false, fmt.Errorf("check dataset shard publication for %s: %w", manifestCID, err)
	}
	if has {
		return false, nil
	}
	if n.datasetPNMAlreadyMaterialized(pnmKey) {
		return false, nil
	}
	providerPublicKey, _, err := verifyDatasetPublicationPNM(pnmBytes, n.datasetPublicationKeyCandidates(ctx, from, true))
	if err != nil {
		n.clearDatasetPNMMaterialized(pnmKey)
		return false, fmt.Errorf("dataset publication PNM from %s: %w", from.ShortString(), err)
	}
	result, err := storage.RegisterMaterializedDatasetPublication(n.ctx, n.store, storage.DatasetPublicationReplayOptions{
		PNM:               pnmBytes,
		ProviderPublicKey: providerPublicKey,
		LaneAllowed: func(laneSchema, providerID, sourceName string) bool {
			if !n.subscribedFrom(from, laneSchema, providerID, sourceName) {
				return false
			}
			return n.laneRetentionRule(laneSchema, providerID, sourceName) == channels.RetentionArchiveAll ||
				n.followKeepsPublications(from, laneSchema, providerID, sourceName)
		},
	})
	if errors.Is(err, storage.ErrDatasetPublicationLaneNotImported) {
		datasetPNMLaneRefused.Store(pnmKey, true)
		return false, err
	}
	if errors.Is(err, storage.ErrDatasetPublicationSuperseded) {
		// No row names this publication because a newer publication of its
		// window replaced it: it is not registered over that one (stack
		// #3101). The in-memory mark stays.
		log.Infof("Not registering publication %s of %s from %s: %v", manifestCID, schema, from.ShortString(), err)
		return false, nil
	}
	if err != nil {
		n.clearDatasetPNMMaterialized(pnmKey)
		return false, err
	}
	if result == nil {
		return false, nil
	}
	log.Infof("Registered materialized dataset publication from %s on %s: schema=%s records=%d manifest=%s shard=%s",
		from.ShortString(), schema, result.SchemaName, result.RecordCount, result.ManifestCID, result.ShardCID)
	n.followedPublicationHeld(from, result.SchemaName, result.ProviderID, result.SourceName)
	if n.host == nil || from != n.host.ID() {
		n.applyLaneRetention(result.SchemaName, result.ProviderID, result.SourceName,
			storage.RetainCandidate{BatchID: result.BatchID, PublishedAt: result.PublishedAt},
			datasetPublicationPins(result.ShardCID, result.IndexCID, result.ManifestCID, manifestCID))
	}
	return true, nil
}

// pruneStaleDatasetPublicationWork removes the entries of the replay and
// feed-head work roots last modified before cutoff. Both paths remove their
// work when an attempt returns, so what is older than this process was left
// by an earlier one: the replay's shards from before it cleaned up after
// itself (host-01: 12 GB by 2026-09-28) and the directories of attempts a
// restart cut short (host-01: 424 MB of feed-head-* directories). Only a
// configured storage path is swept; the feed-head path's fallback root in
// the shared temp dir is left alone.
func (n *Node) pruneStaleDatasetPublicationWork(cutoff time.Time) {
	if n == nil || n.config == nil {
		return
	}
	base := strings.TrimSpace(n.config.Storage.Path)
	if base == "" {
		return
	}
	for _, name := range []string{datasetPublicationReplayWorkRoot, datasetFeedHeadSyncWorkRoot} {
		root := filepath.Join(base, name)
		removed, removedBytes, err := storage.PruneStaleDatasetPublicationWork(root, cutoff)
		if err != nil {
			log.Warnf("Pruning stale dataset publication work in %s: %v", root, err)
		}
		if removed > 0 {
			log.Infof("Removed %d stale entries (%.1f MiB) an earlier process left in %s", removed, float64(removedBytes)/(1<<20), root)
		}
	}
}

func datasetPublicationFileIDSchema(fileID string) string {
	for _, part := range strings.Split(fileID, ":") {
		part = strings.TrimSpace(part)
		if strings.HasSuffix(part, ".fbs") {
			return part
		}
	}
	return ""
}

func latestDatasetPublicationPNMBatches(records []*storage.Record) []*storage.Record {
	return latestDatasetPublicationPNMBatchesByLane(records, nil)
}

// latestDatasetPublicationPNMBatchesByLane keeps, of the stored $PNMs, each
// lane's newest publications: the catch-up replays what a lane holds now,
// not its history.
//
// A lane carries two kinds of publication, and each kind keeps its newest:
//
//   - a publication of a BATCH. Its FILE_ID carries the batch id
//     ("<dataset>:<schema>:<batch>[:part-N]"), every window of it the same
//     one: the newest batch is kept, with every window.
//   - a publication of the WHOLE LANE, with no batch (a snapshot: the SDN-AP
//     catalog index and its products). Its FILE_ID carries, where a batch id
//     would be, the time each window was published
//     (api.datasetUpdateID), so no two of its windows share it: the newest
//     window is kept with the windows before it down to part 1.
//
// Before, the two kinds shared one "newest batch id" of the lane. Whichever
// was announced last hid the other (a lane subscribed after its snapshot
// and its daily batch were announced imported one of the two and never the
// other), and of a snapshot in several windows only the last one survived.
func latestDatasetPublicationPNMBatchesByLane(records []*storage.Record, laneOf func(*storage.Record) (string, string)) []*storage.Record {
	type batchKey struct {
		dataset    string
		schema     string
		providerID string
		sourceName string
		wholeLane  bool
	}
	type batchChoice struct {
		batchID string
		seenAt  time.Time
	}
	type window struct {
		record *storage.Record
		at     time.Time
		part   int
	}
	latest := map[batchKey]batchChoice{}
	wholeLane := map[batchKey][]window{}
	recordMeta := make(map[*storage.Record]struct {
		key     batchKey
		batchID string
	})
	for _, record := range records {
		dataset, schema, batchID := datasetPublicationRecordParts(record)
		if dataset == "" || schema == "" || batchID == "" {
			continue
		}
		providerID, sourceName := "", ""
		if laneOf != nil {
			providerID, sourceName = laneOf(record)
		}
		key := batchKey{dataset: dataset, schema: schema, providerID: providerID, sourceName: sourceName}
		if at, part, ok := wholeLanePublicationWindow(record, batchID); ok {
			key.wholeLane = true
			wholeLane[key] = append(wholeLane[key], window{record: record, at: at, part: part})
		}
		recordMeta[record] = struct {
			key     batchKey
			batchID string
		}{key: key, batchID: batchID}
		if existing, ok := latest[key]; !ok || record.Timestamp.After(existing.seenAt) {
			latest[key] = batchChoice{batchID: batchID, seenAt: record.Timestamp}
		}
	}
	if len(latest) == 0 {
		return records
	}
	// The newest whole-lane publication of each lane: its newest window,
	// then, going back in time, the newest window of each part before it.
	// (An unchanged window is announced again with its first $PNM, so a
	// publication's windows need not be next to each other in time.)
	keptWholeLane := map[*storage.Record]bool{}
	for _, windows := range wholeLane {
		sort.SliceStable(windows, func(i, j int) bool { return windows[i].at.After(windows[j].at) })
		want := windows[0].part
		for _, w := range windows {
			if w.part != want {
				continue
			}
			keptWholeLane[w.record] = true
			if want <= 1 {
				break
			}
			want--
		}
	}
	filtered := make([]*storage.Record, 0, len(records))
	for _, record := range records {
		meta, ok := recordMeta[record]
		if !ok {
			filtered = append(filtered, record)
			continue
		}
		// The API names a full export by appending "-full" to the base
		// dataset. It can supersede only that dataset in the same lane
		// and publication kind. Other publishers can share the schema.
		full := meta.key
		full.dataset += "-full"
		// When replay uses a manifest lookup, an unresolved identity
		// is not evidence that two datasets belong to the same source.
		identified := laneOf == nil || (full.providerID != "" && full.sourceName != "")
		if _, ok := latest[full]; ok && identified {
			continue
		}
		if meta.key.wholeLane {
			if keptWholeLane[record] {
				filtered = append(filtered, record)
			}
			continue
		}
		if latest[meta.key].batchID == meta.batchID {
			filtered = append(filtered, record)
		}
	}
	return filtered
}

// datasetUpdateIDTimeLayout is the layout api.datasetUpdateID writes where a
// publication has no batch id.
const datasetUpdateIDTimeLayout = "20060102T150405.000000000Z"

// wholeLanePublicationWindow reads a stored $PNM whose FILE_ID carries a
// publication time where a batch id would be: a window of a publication of
// the whole lane. at is that time and part the window's number (1 for the
// first; 0 for a publication of one window that numbers none).
func wholeLanePublicationWindow(record *storage.Record, batchID string) (at time.Time, part int, ok bool) {
	at, err := time.Parse(datasetUpdateIDTimeLayout, batchID)
	if err != nil || record == nil || !PNM.SizePrefixedPNMBufferHasIdentifier(record.Data) {
		return time.Time{}, 0, false
	}
	fileID := strings.TrimSpace(string(PNM.GetSizePrefixedRootAsPNM(record.Data, 0).FILE_ID()))
	if i := strings.LastIndex(fileID, ":part-"); i >= 0 {
		if n, err := strconv.Atoi(fileID[i+len(":part-"):]); err == nil && n > 0 {
			part = n
		}
	}
	return at, part, true
}

func datasetPublicationFileIDParts(fileID string) (dataset string, schema string, batchID string) {
	parts := strings.Split(fileID, ":")
	if len(parts) < 3 {
		return "", datasetPublicationFileIDSchema(fileID), ""
	}
	dataset = strings.TrimSpace(parts[0])
	schema = datasetPublicationFileIDSchema(fileID)
	for i, part := range parts {
		if strings.TrimSpace(part) == schema && i+1 < len(parts) {
			batchID = strings.TrimSpace(parts[i+1])
			break
		}
	}
	return dataset, schema, batchID
}

func datasetPublicationRecordParts(record *storage.Record) (dataset, schema, batchID string) {
	if record == nil {
		return "", "", ""
	}
	from, _ := peer.Decode(record.PeerID)
	defer recoverPeerIngress("dataset-pnm-catchup", from, false, nil)
	if err := sds.VerifySizePrefixedStructure("PNM.fbs", record.Data); err != nil {
		log.Debugf("dataset-pnm-catchup: stored record from %s rejected: %v", from, err)
		return "", "", ""
	}
	pnm := PNM.GetSizePrefixedRootAsPNM(record.Data, 0)
	return datasetPublicationFileIDParts(string(pnm.FILE_ID()))
}

func (n *Node) datasetPNMAlreadyMaterialized(key string) bool {
	n.datasetMaterializeMu.Lock()
	defer n.datasetMaterializeMu.Unlock()
	if n.datasetMaterializedPNMs == nil {
		n.datasetMaterializedPNMs = make(map[string]time.Time)
	}
	now := time.Now()
	for existing, seenAt := range n.datasetMaterializedPNMs {
		if now.Sub(seenAt) > 24*time.Hour {
			delete(n.datasetMaterializedPNMs, existing)
		}
	}
	if _, ok := n.datasetMaterializedPNMs[key]; ok {
		return true
	}
	n.datasetMaterializedPNMs[key] = now
	return false
}

func (n *Node) clearDatasetPNMMaterialized(key string) {
	n.datasetMaterializeMu.Lock()
	defer n.datasetMaterializeMu.Unlock()
	delete(n.datasetMaterializedPNMs, key)
}

// publicKeyFromPeerID returns the peer's OWN key, whatever its algorithm. An HD
// node's peer identity is secp256k1, and rejecting it here is what stopped
// dataset publications from ever verifying.
func publicKeyFromPeerID(id peer.ID) (crypto.PubKey, error) {
	pubKey, err := id.ExtractPublicKey()
	if err != nil {
		return nil, err
	}
	if _, err := sds.SignatureTypeForPubKey(pubKey); err != nil {
		return nil, err
	}
	return pubKey, nil
}

// THE PROVIDER OF A DATASET PUBLICATION IS KNOWN BY SEVERAL KEYS. An HD node
// has a secp256k1 peer identity, and its EPM advertises more signing keys:
// a secp256k1 one (the EPM's top-level signing_pubkey_hex names it), the
// Ed25519 signing key every publisher actually signs PNM and DPM with
// (storage.BuildDatasetPublicationPNM, api/dataset_publication.go — labelled
// Ed25519), and the Ed25519 licensing-grant verifier key. Resolving ONE key
// for the provider therefore cannot work: the peer identity (c25e0fa1) and
// the EPM's top-level key are both secp256k1, so every HD publication failed
// `SIGNATURE_TYPE "Ed25519" does not match the provider's Secp256k1 key`
// (host-01: 2,122 rejections, one shard materialized, 2026-09-13..15), and
// the keys[] list holds two different Ed25519 keys with no purpose to tell
// them apart.
//
// So the verifier is given every key the provider is known by and the
// publication picks its own: the keys of the declared SIGNATURE_TYPE are
// tried first (internal/sds/signature_type.go — verifiers dispatch on the
// label), and the first one whose signature verifies is the provider key for
// that publication.

// datasetPublicationKeyCandidates lists every public key the provider is known
// by: its peer identity, then the signing keys its EPM advertises. With
// allowFetch, a provider with no EPM in the directory is discovered first.
func (n *Node) datasetPublicationKeyCandidates(ctx context.Context, id peer.ID, allowFetch bool) []crypto.PubKey {
	var keys []crypto.PubKey
	if key, err := publicKeyFromPeerID(id); err == nil {
		keys = append(keys, key)
	}
	dirKeys, err := n.datasetPublicationPublicKeysFromDirectory(id)
	if (err != nil || len(dirKeys) == 0) && allowFetch && n != nil && n.host != nil {
		epmBytes, fetchErr := n.fetchDiscoveredNodeEPM(id)
		if fetchErr == nil && len(epmBytes) > 0 {
			if err := epm.VerifyEPMBuffer(epmBytes); err != nil {
				log.Warnf("dataset-publication-key: EPM from %s rejected: %v", id, err)
				return dedupPublicKeys(keys)
			}
			n.indexFetchedDiscoveredNodeEPM(id, "dataset-publication", epmBytes)
			dirKeys, _ = n.datasetPublicationPublicKeysFromDirectory(id)
		} else if fetchErr != nil && ctx != nil && ctx.Err() == nil {
			log.Debugf("Could not fetch provider EPM for dataset publication key from %s: %v", id.ShortString(), fetchErr)
		}
	}
	return dedupPublicKeys(append(keys, dirKeys...))
}

// verifyDatasetPublicationPNM verifies a PNM envelope against the keys its
// provider is known by and returns the key that signed it. Keys of the
// declared SIGNATURE_TYPE are tried first. The failure returned is the most
// specific one: the first key of the declared type that did not verify, or,
// when the provider has no key of that type, the type mismatch.
func verifyDatasetPublicationPNM(pnmBytes []byte, candidates []crypto.PubKey) (crypto.PubKey, channels.PNMTrustEvidence, error) {
	envelope, err := channels.VerifySignedPNMEnvelope(pnmBytes)
	if err != nil {
		return nil, channels.PNMTrustEvidence{}, err
	}
	ordered := orderDatasetPublicationKeys(envelope.SignatureType, candidates)
	if len(ordered) == 0 {
		return nil, channels.PNMTrustEvidence{}, fmt.Errorf("no signing key known for the publication's provider")
	}
	var firstErr error
	for _, key := range ordered {
		proof, err := channels.VerifySignedPNMEnvelopeWithProviderKey(pnmBytes, key)
		if err == nil {
			return key, proof, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, channels.PNMTrustEvidence{}, firstErr
}

// orderDatasetPublicationKeys puts the keys whose algorithm is the declared
// SIGNATURE_TYPE first, keeping the given order otherwise.
func orderDatasetPublicationKeys(signatureType string, candidates []crypto.PubKey) []crypto.PubKey {
	want := strings.TrimSpace(signatureType)
	ordered := make([]crypto.PubKey, 0, len(candidates))
	var rest []crypto.PubKey
	for _, key := range dedupPublicKeys(candidates) {
		if got, err := sds.SignatureTypeForPubKey(key); err == nil && (want == "" || got == want) {
			ordered = append(ordered, key)
			continue
		}
		rest = append(rest, key)
	}
	return append(ordered, rest...)
}

func dedupPublicKeys(keys []crypto.PubKey) []crypto.PubKey {
	out := make([]crypto.PubKey, 0, len(keys))
	for _, key := range keys {
		if key == nil {
			continue
		}
		seen := false
		for _, have := range out {
			if have.Equals(key) {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, key)
		}
	}
	return out
}

// datasetPublicationPublicKeysFromDirectory returns every signing key the
// provider's EPM directory record advertises.
func (n *Node) datasetPublicationPublicKeysFromDirectory(id peer.ID) ([]crypto.PubKey, error) {
	if n == nil || n.store == nil {
		return nil, fmt.Errorf("directory store is unavailable")
	}
	records, err := n.store.QueryDirectory(storage.DirectoryQuery{
		Kind:   directory.KindNode,
		PeerID: id.String(),
		Limit:  1,
	})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no EPM directory record found for %s", id.ShortString())
	}
	return publicKeysFromDirectoryJSON(records[0].EPMJSON)
}

// publicKeysFromDirectoryJSON collects every signing key an EPM directory
// record advertises — the top-level signing_pubkey_hex and each keys[] entry
// of key_type signing, Ed25519 or secp256k1 — for a verifier that lets the
// signature pick the key. publicKeyFromDirectoryJSON below still answers the
// single-key question for callers that need one.
func publicKeysFromDirectoryJSON(epmJSON string) ([]crypto.PubKey, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(epmJSON), &payload); err != nil {
		return nil, fmt.Errorf("parse EPM directory JSON: %w", err)
	}
	var keys []crypto.PubKey
	if key, err := decodeSigningPublicKeyHex(firstDirectoryString(payload, "signing_pubkey_hex", "SIGNING_PUBKEY_HEX")); err == nil {
		keys = append(keys, key)
	}
	if entries, ok := firstDirectoryAny(payload, "keys", "KEYS").([]any); ok {
		for _, entry := range entries {
			key, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			keyType := strings.ToLower(strings.TrimSpace(firstDirectoryString(key, "key_type", "KEY_TYPE")))
			addressType := strings.ToLower(strings.TrimSpace(firstDirectoryString(key, "address_type", "ADDRESS_TYPE")))
			if keyType != "signing" || (addressType != "" && addressType != "ed25519" && addressType != "secp256k1") {
				continue
			}
			pub, err := decodeSigningPublicKeyHex(firstDirectoryString(key, "public_key", "PUBLIC_KEY"))
			if err != nil {
				continue
			}
			keys = append(keys, pub)
		}
	}
	keys = dedupPublicKeys(keys)
	if len(keys) == 0 {
		return nil, fmt.Errorf("no signing public key in EPM directory record")
	}
	return keys, nil
}

func (n *Node) datasetPublicationPublicKeyFromDirectory(id peer.ID) (crypto.PubKey, error) {
	if n == nil || n.store == nil {
		return nil, fmt.Errorf("directory store is unavailable")
	}
	records, err := n.store.QueryDirectory(storage.DirectoryQuery{
		Kind:   directory.KindNode,
		PeerID: id.String(),
		Limit:  1,
	})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no EPM directory record found for %s", id.ShortString())
	}
	return publicKeyFromDirectoryJSON(records[0].EPMJSON)
}

func publicKeyFromDirectoryJSON(epmJSON string) (crypto.PubKey, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(epmJSON), &payload); err != nil {
		return nil, fmt.Errorf("parse EPM directory JSON: %w", err)
	}
	if key, err := decodeSigningPublicKeyHex(firstDirectoryString(payload, "signing_pubkey_hex", "SIGNING_PUBKEY_HEX")); err == nil {
		return key, nil
	}
	keysAny := firstDirectoryAny(payload, "keys", "KEYS")
	keys, ok := keysAny.([]any)
	if !ok {
		return nil, fmt.Errorf("no signing public key in EPM directory record")
	}

	// PURPOSE-AWARE, ORDER-INDEPENDENT. This function picks the key that verifies
	// DATASET PUBLICATIONS, and it used to return the FIRST ed25519 signing entry
	// in the record. That was safe only while a node advertised exactly one such
	// key. Since the licensing grant verifier key (m/44'/0'/N'/2'/0') is now also
	// advertised as an ed25519 Signing key — it must be, or clients cannot verify
	// grants — "first" would be decided by FlatBuffers vector order, and picking
	// the grant key here would make peers reject this node's OMM/OCM fleet-wide.
	//
	// So: filter out keys whose advertised derivation path is a NON-publication
	// purpose, then require the remainder to be unambiguous. Ambiguity is an
	// error, never a coin flip — a wrong key here fails closed at every peer and
	// looks exactly like a corrupt signature.
	var candidates []crypto.PubKey
	for _, entry := range keys {
		key, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		keyType := strings.ToLower(strings.TrimSpace(firstDirectoryString(key, "key_type", "KEY_TYPE")))
		addressType := strings.ToLower(strings.TrimSpace(firstDirectoryString(key, "address_type", "ADDRESS_TYPE")))
		// An HD node advertises its signing key as secp256k1; refusing anything
		// but ed25519 here is what hid that key from the publication verifier.
		if keyType != "signing" || (addressType != "" && addressType != "ed25519" && addressType != "secp256k1") {
			continue
		}
		keyPath := firstDirectoryString(key, "key_address", "KEY_ADDRESS")
		if directoryKeyPathIsNonPublicationPurpose(keyPath) {
			continue
		}
		pub, err := decodeSigningPublicKeyHex(firstDirectoryString(key, "public_key", "PUBLIC_KEY"))
		if err != nil {
			continue
		}
		candidates = append(candidates, pub)
	}

	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("no signing public key in EPM directory record")
	case 1:
		return candidates[0], nil
	default:
		// All identical is not ambiguity — a record may legitimately repeat a key.
		for _, c := range candidates[1:] {
			if !c.Equals(candidates[0]) {
				return nil, fmt.Errorf(
					"EPM directory record advertises %d DIFFERENT signing public keys with no publication purpose to tell them apart; refusing to guess which one signs dataset publications",
					len(candidates),
				)
			}
		}
		return candidates[0], nil
	}
}

// licensingGrantPurposeIndex is the change-level index of
// wasm.LicensingGrantKeyPath — m/44'/0'/<account>'/2'/0'. A key advertised at
// this purpose signs licensing grants and NEVER dataset publications.
const licensingGrantPurposeIndex = 2

// directoryKeyPathIsNonPublicationPurpose reports whether an advertised
// derivation path belongs to a purpose that is definitionally not the dataset
// publication key.
//
// It is deliberately a DENY list rather than an allow list: an unrecognised or
// unparseable path must stay a candidate, so this cannot silently discard the
// publication key of a node running an older or hand-built identity scheme.
func directoryKeyPathIsNonPublicationPurpose(keyPath string) bool {
	components, err := epm.ParseKeyPath(keyPath)
	if err != nil || len(components) != 5 {
		return false
	}
	// m / 44' / coin' / account' / purpose' / index'
	purpose := components[3]
	return purpose.Hardened && purpose.Index == licensingGrantPurposeIndex
}

func firstDirectoryAny(values map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			return value
		}
	}
	return nil
}

func firstDirectoryString(values map[string]any, keys ...string) string {
	value := firstDirectoryAny(values, keys...)
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

// decodeSigningPublicKeyHex accepts either a 32-byte Ed25519 key or a 33-byte
// compressed secp256k1 key, because an HD node's signing key is the latter and
// an EPM may legitimately carry either.
func decodeSigningPublicKeyHex(value string) (crypto.PubKey, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, fmt.Errorf("empty signing public key")
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return nil, err
	}
	switch len(raw) {
	case ed25519.PublicKeySize:
		return crypto.UnmarshalEd25519PublicKey(raw)
	case 33:
		return crypto.UnmarshalSecp256k1PublicKey(raw)
	default:
		return nil, fmt.Errorf("public key length = %d, want 32 (Ed25519) or 33 (secp256k1)", len(raw))
	}
}

// mdnsNotifee handles mDNS peer discovery events.
type mdnsNotifee struct {
	node *Node
}

// HandlePeerFound is called when a peer is discovered via mDNS.
func (m *mdnsNotifee) HandlePeerFound(pi peer.AddrInfo) {
	if m == nil || m.node == nil || m.node.host == nil {
		return
	}

	// Don't connect to ourselves
	if pi.ID == m.node.host.ID() {
		return
	}

	log.Debugf("mDNS discovered peer: %s", pi.ID)

	// Connect to the discovered peer
	if err := m.node.host.Connect(m.node.ctx, pi); err != nil {
		log.Debugf("Failed to connect to mDNS peer %s: %v", pi.ID, err)
	} else {
		m.node.enqueueAutoRelayCandidate(pi)
		m.node.requestConnectedPeerEPM(pi.ID, "mdns")
		log.Infof("Connected to mDNS peer: %s", pi.ID)
	}
}

func (n *Node) runMDNS() {
	defer n.wg.Done()

	// `peers.enable_mdns: false` means this node neither announces itself
	// on the local network nor dials what it hears there.
	if n.config != nil && !n.config.Peers.EnableMDNS {
		log.Infof("mDNS discovery is off (peers.enable_mdns: false)")
		return
	}

	notifee := &mdnsNotifee{
		node: n,
	}

	// Create mDNS service with our custom service name
	mdnsService := mdns.NewMdnsService(n.host, MDNSServiceName, notifee)
	if err := mdnsService.Start(); err != nil {
		log.Warnf("Failed to start mDNS service: %v", err)
		return
	}
	defer mdnsService.Close()

	log.Infof("mDNS discovery started with service name: %s", MDNSServiceName)

	// Wait for context cancellation
	<-n.ctx.Done()
	log.Debug("mDNS discovery stopped")
}

func (n *Node) runDHTDiscovery() {
	defer n.wg.Done()

	// `peers.enable_dht: false` means this node does not use the DHT. Without
	// this gate the loop would still wake every 30s to Provide and every 60s to
	// FindProviders against a routing table that was never bootstrapped —
	// futile work whose failures log at Debug, i.e. invisible churn that reads
	// as "DHT discovery is running" in every future investigation.
	if n.dhtParticipation() == dhtParticipationOff {
		log.Infof("DHT discovery loop not started (peers.enable_dht: false)")
		return
	}

	moduleTargets := moduleDeliveryDiscoveryTargets(n.moduleDeliveryDiscovery)
	if len(moduleTargets) == 0 && len(n.sdnDiscoveryTargets) == 0 {
		log.Warn("No DHT discovery targets available")
		return
	}
	if len(moduleTargets) > 0 {
		log.Infof("Module delivery discovery namespace: %s", moduleDeliveryDiscoveryNamespace)
		log.Infof("Module delivery discovery CID: %s", moduleTargets[0].String())
	}
	if strings.TrimSpace(n.sdnAdvertisementTarget.Namespace) != "" {
		log.Infof("SDN advertisement namespace: %s", sdnAdvertisementDiscoveryNamespace)
		log.Infof("SDN advertisement flag: %s", n.sdnAdvertisementTarget.Flag)
		log.Infof("SDN advertisement rendezvous: %s", n.sdnAdvertisementTarget.Namespace)
	}

	// Announcement interval (every 30 seconds as per Agents.md spec)
	announceTicker := time.NewTicker(30 * time.Second)
	defer announceTicker.Stop()

	// Discovery ticker (find other peers every 60 seconds)
	discoveryTicker := time.NewTicker(60 * time.Second)
	defer discoveryTicker.Stop()

	// Initial announcement
	for _, target := range moduleTargets {
		n.announceOnDHT(target)
	}
	if strings.TrimSpace(n.sdnAdvertisementTarget.Namespace) != "" {
		n.announceSDNAdvertisement(n.sdnAdvertisementTarget)
	}

	for {
		select {
		case <-n.ctx.Done():
			log.Debug("DHT discovery stopped")
			return

		case <-announceTicker.C:
			for _, target := range moduleTargets {
				n.announceOnDHT(target)
			}
			if strings.TrimSpace(n.sdnAdvertisementTarget.Namespace) != "" {
				n.announceSDNAdvertisement(n.sdnAdvertisementTarget)
			}

		case <-discoveryTicker.C:
			for _, target := range moduleTargets {
				n.discoverPeers(target)
			}
			for _, target := range n.sdnDiscoveryTargets {
				n.discoverSDNAdvertisementPeers(target)
			}
		}
	}
}

func moduleDeliveryDiscoveryTargets(discoveryCID cid.Cid) []cid.Cid {
	if !discoveryCID.Defined() {
		return nil
	}
	return []cid.Cid{discoveryCID}
}

// announceSDNAdvertisement publishes one provider record for the SDN
// membership flag rendezvous namespace on the public DHT. This calls
// RoutingDiscovery.Advertise directly (a single synchronous Provide, mirroring
// announceOnDHT below) rather than dutil.Advertise: dutil.Advertise only
// spawns a background goroutine and returns immediately, so wrapping it in a
// context that this function then cancels via `defer cancel()` on return
// would cancel the DHT Provide before the spawned goroutine's network I/O
// has any real chance to complete — on a real public DHT with real latency
// that race is lost essentially every time, silently breaking the "canonical
// SDN discovery flag" this function exists to publish. runDHTDiscovery
// already re-invokes this every 30 seconds, so a bounded synchronous call
// here (like its announceOnDHT sibling) is the correct shape.
func (n *Node) announceSDNAdvertisement(target sdnAdvertisementDiscoveryTarget) {
	if strings.TrimSpace(target.Namespace) == "" {
		return
	}

	// TEN SECONDS WAS NOT ENOUGH, and it is why nodes were never findable. A
	// Provide on the public Amino DHT walks to the ~20 peers closest to the
	// rendezvous key and stores the record on each; that is tens of seconds on
	// a real network, not ten. Measured on a publicly reachable node with a
	// populated routing table: four attempts, four "context deadline
	// exceeded", findable=false throughout.
	//
	// Single-flight rather than a slower tick: the announce ticker stays at 30s
	// for the rest of the loop, and a Provide still running when the next tick
	// arrives is skipped rather than stacked.
	if !n.sdnAdvertiseInFlight.CompareAndSwap(false, true) {
		log.Debugf("SDN advertisement announce still in flight for %s; skipping this tick", target.Flag)
		return
	}
	defer n.sdnAdvertiseInFlight.Store(false)

	ctx, cancel := context.WithTimeout(n.ctx, sdnAdvertiseTimeout)
	defer cancel()

	routingDiscovery := drouting.NewRoutingDiscovery(n.dht)
	ttl, err := routingDiscovery.Advertise(ctx, target.Namespace)
	n.sdnAdvertisementHealth.record(ttl, err)

	// THIS IS HOW A NODE BECOMES FINDABLE, and both outcomes used to be
	// Debugf — so at normal log level an operator could not tell whether SDN
	// discovery was working, failing, or running at all. It was failing:
	// measured on a fresh node, "failed to find any peer in table", because
	// the announce fires before the DHT routing table has anybody in it.
	//
	// Silence is the wrong default for the mechanism the whole network hangs
	// on. Report the FIRST success and the transition into and out of failure,
	// not every tick: a line every 30 seconds is its own kind of invisible.
	switch {
	case err != nil && n.sdnAdvertisementHealth.justStartedFailing():
		log.Warnf("SDN discovery advertisement is FAILING for %s: %v. Until this succeeds other nodes "+
			"cannot find this one through the DHT rendezvous (%s).", target.Flag, err, target.Namespace)
	case err == nil && n.sdnAdvertisementHealth.justRecovered():
		log.Infof("SDN discovery advertisement OK for %s after %d failed attempt(s): this node is now "+
			"findable through the DHT rendezvous %s", target.Flag, n.sdnAdvertisementHealth.priorFailures(), target.Namespace)
	case err == nil && n.sdnAdvertisementHealth.isFirstSuccess():
		log.Infof("SDN discovery advertisement OK for %s: this node is findable through the DHT "+
			"rendezvous %s", target.Flag, target.Namespace)
	case err != nil:
		log.Debugf("SDN advertisement announce still failing for %s: %v", target.Flag, err)
	default:
		log.Debugf("SDN advertisement announce completed for %s", target.Flag)
	}
}

// announceOnDHT announces our presence in the DHT discovery namespace.
//
// The timeout is sdnAdvertiseTimeout for the same reason its SDN-rendezvous
// sibling above uses it: this is a Provide walking to the ~20 peers closest to
// the key, which is tens of seconds on a real network. Ten seconds here meant
// module-delivery availability was, in practice, never published. There is one
// module target and both announces run sequentially on the discovery loop's
// own goroutine, so a slow Provide coalesces ticks rather than stacking them.
func (n *Node) announceOnDHT(discoveryCID cid.Cid) {
	ctx, cancel := context.WithTimeout(n.ctx, sdnAdvertiseTimeout)
	defer cancel()

	err := n.dht.Provide(ctx, discoveryCID, true)
	if err != nil {
		log.Debugf("DHT announce failed: %v", err)
	} else {
		log.Debug("DHT announcement successful")
	}
}

// discoverPeers finds other SDN peers in the DHT discovery namespace.
func (n *Node) discoverPeers(discoveryCID cid.Cid) {
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()

	// Find providers (other SDN nodes) in the discovery namespace
	peerChan := n.dht.FindProvidersAsync(ctx, discoveryCID, 20)

	for peerInfo := range peerChan {
		// Skip ourselves
		if peerInfo.ID == n.host.ID() {
			continue
		}

		// Skip if already connected
		if n.host.Network().Connectedness(peerInfo.ID) == 2 { // Connected
			n.requestConnectedPeerEPM(peerInfo.ID, "dht-discovery")
			continue
		}

		// Try to connect
		go func(pi peer.AddrInfo) {
			connectCtx, connectCancel := context.WithTimeout(n.ctx, 10*time.Second)
			defer connectCancel()

			if err := n.host.Connect(connectCtx, pi); err != nil {
				log.Debugf("Failed to connect to discovered peer %s: %v", pi.ID, err)
			} else {
				n.enqueueAutoRelayCandidate(pi)
				n.requestConnectedPeerEPM(pi.ID, "dht-discovery")
				log.Infof("Connected to discovered SDN peer: %s", pi.ID)
			}
		}(peerInfo)
	}
}

func (n *Node) discoverSDNAdvertisementPeers(target sdnAdvertisementDiscoveryTarget) {
	if strings.TrimSpace(target.Namespace) == "" {
		return
	}

	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()

	routingDiscovery := drouting.NewRoutingDiscovery(n.dht)
	peerChan, err := routingDiscovery.FindPeers(ctx, target.Namespace)
	if err != nil {
		log.Debugf("Failed to query SDN advertisement peers for %s: %v", target.Flag, err)
		return
	}

	for peerInfo := range peerChan {
		if peerInfo.ID == n.host.ID() {
			continue
		}

		n.recordSDNAdvertisementPeerInfo(peerInfo, target.Flag)

		if n.host.Network().Connectedness(peerInfo.ID) == 2 {
			n.requestConnectedPeerEPM(peerInfo.ID, "sdn-advertisement-discovery")
			continue
		}

		go func(pi peer.AddrInfo, flag string) {
			connectCtx, connectCancel := context.WithTimeout(n.ctx, 10*time.Second)
			defer connectCancel()

			if err := n.host.Connect(connectCtx, pi); err != nil {
				log.Debugf("Failed to connect to discovered SDN advertisement peer %s (%s): %v", pi.ID, flag, err)
			} else {
				n.enqueueAutoRelayCandidate(pi)
				n.requestConnectedPeerEPM(pi.ID, "sdn-advertisement-discovery")
				log.Infof("Connected to discovered SDN advertisement peer: %s (%s)", pi.ID, flag)
			}
		}(peerInfo, target.Flag)
	}
}

// Stop gracefully shuts down the node, waiting indefinitely for background
// tasks to drain. Prefer StopContext: an unbounded drain is how a stop turns
// into a SIGKILL.
func (n *Node) Stop() error {
	return n.StopContext(context.Background())
}

// StopContext gracefully shuts down the node, giving background tasks until
// ctx expires to drain.
//
// If the drain does NOT complete in time this returns an error WITHOUT tearing
// down the store, and that asymmetry is deliberate. FlatSQLStore.Close() nils
// the db, record catalog, engine db and engine handles under the store lock,
// and not every writer re-checks for nil after re-acquiring it. Closing the
// store while abandoned goroutines are still writing converts a hang into a
// SIGSEGV. The state-safe response to a drain timeout is to report it and let
// the caller's watchdog kill the process: every durable write is already
// committed through fsync-per-append, CRC-framed journals that replay a
// validated prefix on boot, so an abrupt exit costs a slower next boot and
// nothing else. A crash-safe kill beats an unsafe teardown.
func (n *Node) StopContext(ctx context.Context) error {
	n.cancel()

	drained := make(chan struct{})
	var pluginCloseErr error
	go func() {
		n.wg.Wait()
		// The plugin manager owns cron workers outside n.wg. Join them while
		// storage and the source ledger are still open: a canceled invocation
		// must persist its outcome before the ledger can be closed. Keep this
		// join inside the same bounded shutdown drain.
		if n.plugins != nil {
			pluginCloseErr = n.plugins.Close()
		}
		close(drained)
	}()
	select {
	case <-drained:
	case <-ctx.Done():
		return fmt.Errorf("node shutdown: background tasks did not drain before the deadline (store left OPEN deliberately; see StopContext): %w", ctx.Err())
	}
	if pluginCloseErr != nil {
		log.Warnf("Error closing plugins: %v", pluginCloseErr)
	}

	// TipQueue owns its own internal context/wait group (it is usable
	// standalone, outside a Node), so n.cancel()/n.wg.Wait() above do not
	// stop its TTL sweeper goroutine; it must be closed explicitly.
	if n.tipQueue != nil {
		if err := n.tipQueue.Close(); err != nil {
			log.Warnf("Error closing tip queue: %v", err)
		}
	}
	if n.epmTTLStore != nil {
		if err := n.epmTTLStore.Close(); err != nil {
			log.Warnf("Error closing peer EPM TTL store: %v", err)
		}
	}

	if n.store != nil {
		if err := n.store.Close(); err != nil {
			log.Warnf("Error closing storage: %v", err)
		}
	}
	if n.sourceMetrics != nil {
		// Detach the connector hooks before closing the ledger so a fetch
		// still in flight during shutdown cannot write to a closed handle.
		caps.SetFetchObserver(nil)
		caps.SetIngestObserver(nil)
		caps.SetFetchValidatorSource(nil)
		caps.SetFetchValidatorObserver(nil)
		if err := n.sourceMetrics.Close(); err != nil {
			log.Warnf("Error closing source metrics ledger: %v", err)
		}
		n.sourceMetrics = nil
	}
	for _, mf := range n.mountedFlows {
		mf.Close()
	}
	n.mountedFlows = nil
	if n.flowManager != nil {
		n.flowManager.CloseAll()
	}
	if n.autoTLSCertMgr != nil {
		n.autoTLSCertMgr.Stop()
		n.autoTLSCertMgr = nil
	}

	// Kubo owns the host, its DHT and the repository; closing it closes all
	// three. The store stops reading publication content from it first.
	if n.store != nil {
		n.store.SetPublicationContent(nil)
	}
	if err := n.kubo.Stop(); err != nil {
		return fmt.Errorf("failed to close the node's Kubo: %w", err)
	}

	return nil
}

// installSourceMetricsObservers attaches the operational ledger to the host's
// own connectors. Both hooks are pure observers: they see what the connector
// did (a URL fetched, a provenance-tagged batch stored) and never influence it.
// No application meaning is derived here — the wasm flow supplies the
// provenance, the host merely books it.
func (n *Node) installSourceMetricsObservers() {
	metricsStore := n.sourceMetrics
	if metricsStore == nil {
		return
	}
	caps.SetFetchObserver(func(url string, status int, bytes, durationMs int64, errMsg string) {
		metricsStore.RecordFetch(sourcemetrics.Fetch{
			URL:        url,
			Status:     status,
			Bytes:      bytes,
			DurationMs: durationMs,
			Err:        errMsg,
		})
	})
	caps.SetIngestObserver(func(obs caps.IngestObservation) {
		metricsStore.RecordIngest(sourcemetrics.Ingest{
			AppID:      obs.ProducerID,
			ProviderID: obs.ProviderID,
			SourceName: obs.SourceName,
			SourceURL:  obs.SourceURL,
			Schema:     obs.Schema,
			BatchID:    obs.BatchID,
			PullBytes:  obs.PullBytes,
			Records:    obs.Records,
			Inserted:   obs.Inserted,
			OriginID:   obs.OriginID,
			OriginName: obs.OriginName,
			DatasetID:  obs.DatasetID,
		})
	})
	// Response validators (ETag / Last-Modified) live in the same ledger: the
	// egress connector presents them on the next GET for a URL and books what
	// a 2xx carried, so an unchanged CelesTrak payload costs a 304, not a body.
	caps.SetFetchValidatorSource(metricsStore.Validators)
	caps.SetFetchValidatorObserver(metricsStore.RecordValidators)
}

// PinPolicy is the node pin policy.
func (n *Node) PinPolicy() *pinpolicy.Policy {
	if n == nil {
		return nil
	}
	return n.pins
}

// Alerts returns the node's operational alert registry — what is currently
// wrong with this node. The health, status and metrics surfaces read it.
func (n *Node) Alerts() *ops.Registry {
	if n == nil {
		return nil
	}
	return n.alerts
}

// SourceMetrics returns the operational retrieval ledger, or nil when it is
// unavailable. The $APPS feed reads it.
func (n *Node) SourceMetrics() *sourcemetrics.Store {
	return n.sourceMetrics
}

// FlowManager returns the flow runtime manager, or nil if flows are disabled.
func (n *Node) FlowManager() *flowrt.FlowManager {
	return n.flowManager
}

// MountedFlows returns the flow modules currently mounted on HTTP listener
// paths (loop G.1: the OpenAPI generator reads their flow.json api
// extensions, so the published spec is derived from what is ACTUALLY
// mounted).
func (n *Node) MountedFlows() []*flowrt.MountedFlow {
	return n.mountedFlows
}

// ActivityRing returns the node's bounded activity-event ring (loop U4.2 /
// M2) so out-of-package emitters (the channels API's grant tap) can share
// the same ring the node_activity_read hostcall reads. May be nil on
// struct-literal test Nodes — consumers must stay nil-safe.
func (n *Node) ActivityRing() *caps.ActivityRing {
	return n.activityRing
}

// MountFlows registers the config-declared flow HTTP mounts
// (config flows.mounts) on the mux without instantiating WASM at daemon
// startup. Each handler lazily loads the existing compiled artifact on first
// request; startup never builds, rebuilds, or AOT-compiles module artifacts.
// The HTTP handler is pure socket plumbing ($HTQ in, $HTR out). Lazy loading
// rejects any flow whose declared capability set the node cannot satisfy.
func (n *Node) MountFlows(mux *http.ServeMux) error {
	mounts := n.config.Flows.Mounts
	if len(mounts) == 0 {
		return nil
	}
	nodeCtx, err := n.buildModuleNodeContextWithPolicy()
	if err != nil {
		return fmt.Errorf("build module node context: %w", err)
	}
	deps := flowrt.FlowMountDeps{
		CapRegistry:    n.buildCapRegistry(),
		NodeCtx:        nodeCtx,
		MaxMemoryPages: n.config.Flows.MaxMemoryPages,
		// Flow mounts load precompiled AOT artifacts through the same
		// sha256-keyed cache as the store engine when present. The lazy
		// request path never compiles wasm modules. The C.4 "out of bounds memory
		// access" trap on linked-direct dispatch was NOT an artifact bug:
		// libwasmedge 0.14 corrupts per-thread executor state when the
		// storage hostcall executes the (AOT) engine nested inside the
		// (AOT) flow's frame. Fixed by pinning engine execution to its own
		// locked OS thread (wasmrt.WithDedicatedThread; see
		// docs/wasmedge-aot-nested-execution.md, flowrt TestAOTMountRepro).
		AOTCacheDir: flatsqldrv.DefaultAOTCacheDir(),
		// Direct engine linkage (loop C.7): config-declared mounts are the
		// node admin's first-party flows, so engine-linked artifacts get the
		// store's LIVE engine instance. Untrusted/delivered third-party
		// modules never reach this path — they stay on the
		// storage.flatsql_* hostcall bridge permanently.
		EngineLink: n.store,
		ReadinessCheck: func() error {
			if n.store == nil {
				return nil
			}
			if n.store.EngineHotWindowHydrating() {
				return fmt.Errorf("engine hot window hydration in progress")
			}
			if !n.store.EngineHotWindowHydrated() {
				return fmt.Errorf("engine hot window not ready")
			}
			return nil
		},
	}
	// A data_proxy mount's answers carry the node's signature (stack #2414).
	deps.AnswerSigner = n.answerSigner()
	if n.flowManager != nil {
		deps.Store = n.flowManager.Store()
	}
	mounted, err := flowrt.RegisterLazyFlowMounts(mux, mounts, deps)
	if err != nil {
		return err
	}
	n.mountedFlows = append(n.mountedFlows, mounted...)
	return nil
}

// PeerID returns the node's peer ID.
func (n *Node) PeerID() peer.ID {
	return n.host.ID()
}

// ListenAddrs returns the node's listen addresses.
func (n *Node) ListenAddrs() []multiaddr.Multiaddr {
	return n.host.Addrs()
}

// Publish publishes data to a schema topic.
func (n *Node) Publish(schema string, data []byte) error {
	if !n.validator.HasSchema(schema) {
		return fmt.Errorf("unknown schema: %s", schema)
	}
	if n.config != nil && n.config.Storage.IsPrivateSchema(schema) {
		return fmt.Errorf("schema %s is private and cannot be published to pubsub", schema)
	}
	// Encrypted records travel on their standard's topic; receivers route on
	// the record's own identifier.
	channel := schema
	if standard, sealed := sds.SealedBase(schema); sealed {
		channel = standard
	}
	topicName := fmt.Sprintf("/spacedatanetwork/sds/%s", channel)
	topic, err := n.joinAndStoreTopic(channel, topicName)
	if err != nil {
		return fmt.Errorf("join topic %s: %w", topicName, err)
	}

	if err := topic.Publish(n.ctx, data); err != nil {
		return err
	}
	metrics.PubsubPublished(schema)
	return nil
}

// PublishToTopic publishes data to an explicit pub/sub topic, joining it first
// if this node has not used the topic yet.
func (n *Node) PublishToTopic(ctx context.Context, topicName string, data []byte) error {
	if n.pubsub == nil {
		return errors.New("pubsub is not running")
	}
	if ctx == nil {
		ctx = n.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}

	topic, err := n.joinAndStoreTopic(topicName, topicName)
	if err != nil {
		return fmt.Errorf("join topic %s: %w", topicName, err)
	}
	if err := topic.Publish(ctx, data); err != nil {
		return err
	}
	// An update signal this node published is sent again to peers that join
	// its update topic for a bounded time (update_fleet.go).
	if n.updateFleet != nil && topicName == n.updateFleetTopic() {
		n.updateFleet.noteAnnounced(data, time.Now())
	}
	return nil
}

// sdnTopicMembers is the peer set currently subscribed to one of THIS node's
// joined SDN pubsub topics — the browser population, among others.
//
// Every topic in n.topics is an SDN topic: they are all joined through
// joinAndStoreTopic from this node's own schema/feed names. A peer in this set
// is consuming the SDN data path and must not be the first thing a connection
// trim reaches for (peer_admission_policy.go, admissionTagSDNTopic).
func (n *Node) sdnTopicMembers() []peer.ID {
	if n == nil {
		return nil
	}
	n.topicsMu.RLock()
	topics := make([]*pubsub.Topic, 0, len(n.topics))
	for _, topic := range n.topics {
		if topic != nil {
			topics = append(topics, topic)
		}
	}
	n.topicsMu.RUnlock()

	seen := make(map[peer.ID]struct{})
	members := make([]peer.ID, 0, len(topics))
	for _, topic := range topics {
		for _, id := range topic.ListPeers() {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			members = append(members, id)
		}
	}
	return members
}

func (n *Node) joinAndStoreTopic(key, topicName string) (*pubsub.Topic, error) {
	n.topicsMu.Lock()
	defer n.topicsMu.Unlock()
	if topic, ok := n.topics[key]; ok {
		return topic, nil
	}
	if err := n.registerUpdateTopicValidator(topicName); err != nil {
		return nil, err
	}
	if err := sdnpubsub.RegisterTopicStructureValidator(n.pubsub, topicName); err != nil {
		return nil, err
	}
	joined, err := n.pubsub.Join(topicName)
	if err != nil {
		return nil, err
	}

	n.topics[key] = joined
	return joined, nil
}

// PublishDatasetUpdatePNM announces one signed dataset-publication PNM on the
// PNM topic and every affected dataset schema topic.
func (n *Node) PublishDatasetUpdatePNM(ctx context.Context, ann sdnpubsub.DatasetUpdateAnnouncement) error {
	return sdnpubsub.PublishDatasetUpdatePNM(ctx, n, ann)
}

// PeerRegistry returns the trusted peer registry.
func (n *Node) PeerRegistry() *peers.Registry {
	return n.peerRegistry
}

// PeerGater returns the connection gater for trust-based filtering.
func (n *Node) PeerGater() *peers.TrustedConnectionGater {
	return n.peerGater
}

// PeerAdmission returns the active peer admission policy and its live
// counters. Zero value on a node that has not built its host yet.
//
// Exposed for the same reason InboundAdmission is: "is this node keeping the
// right peers under flood?" has to be answerable from the node itself. The
// last time it was not, the answer had to be inferred from `ss` on the host
// across three separate investigations.
func (n *Node) PeerAdmission() PeerAdmissionStats {
	if n == nil {
		return PeerAdmissionStats{}
	}
	return n.peerAdmission.Stats()
}

// ProtectAuthenticatedPeer protects an authenticated org/account peer from
// ConnMgr eviction during public DHT churn floods (#3357, T-11).
func (n *Node) ProtectAuthenticatedPeer(id peer.ID) {
	if n == nil || n.peerAdmission == nil {
		return
	}
	n.peerAdmission.ProtectAuthenticatedPeer(id)
}

// UnprotectAuthenticatedPeer removes authenticated-org protection from id.
func (n *Node) UnprotectAuthenticatedPeer(id peer.ID) {
	if n == nil || n.peerAdmission == nil {
		return
	}
	n.peerAdmission.UnprotectAuthenticatedPeer(id)
}

// EPMTTLStore returns the dedicated 30-day TTL peer $EPM CID store.
func (n *Node) EPMTTLStore() *epm.TTLStore {
	if n == nil {
		return nil
	}
	return n.epmTTLStore
}

// AccountRouter returns the lease-authenticated $QRP account routing backbone.
func (n *Node) AccountRouter() *routing.BackboneRouter {
	if n == nil {
		return nil
	}
	return n.accountRouter
}

// kuboGCKeepCIDs computes the union of every CID root Kubo GC must keep inside
// the GC lock: active publications, sdn_kubo_pins, sdn_pin_ledger, and pinned
// peer/node $EPMs (#3357, T-04).
func (n *Node) kuboGCKeepCIDs() ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	add := func(cids []string) {
		for _, c := range cids {
			if c = strings.TrimSpace(c); c != "" {
				if _, ok := seen[c]; !ok {
					seen[c] = struct{}{}
					out = append(out, c)
				}
			}
		}
	}
	if n.store != nil {
		pubCIDs, err := n.store.PublicationContentInUse()
		if err != nil {
			return nil, err
		}
		add(pubCIDs)
		if kuboPins, err := n.store.ActiveKuboPinCIDs(); err == nil {
			add(kuboPins)
		}
		if ledgerPins, err := n.store.ActivePinLedgerCIDs(); err == nil {
			add(ledgerPins)
		}
	}
	if n.epmTTLStore != nil {
		if epmPins, err := n.epmTTLStore.PinnedCIDs(); err == nil {
			add(epmPins)
		}
	}
	return out, nil
}

func (n *Node) initAccountRouter() {
	if n == nil || n.host == nil {
		return
	}
	var signer routing.Signer
	if id, err := n.PQIdentity(); err == nil && len(id.AuthSeed) == pqcrypto.MLDSASeedSize {
		signer = routing.Signer{Algorithm: "ml-dsa-65", MLDSA65Seed: append([]byte(nil), id.AuthSeed...)}
		id.Zero()
	} else if n.identity != nil && n.identity.SigningPrivKey != nil {
		if raw, rErr := n.identity.SigningPrivKey.Raw(); rErr == nil && len(raw) == ed25519.PrivateKeySize {
			signer = routing.Signer{Algorithm: "ed25519", Ed25519Priv: ed25519.PrivateKey(raw)}
		}
	}
	resolver := func(ctx context.Context, epmCID string) ([]byte, error) {
		if n.epmTTLStore != nil {
			if row, ok, err := n.epmTTLStore.GetByCID(epmCID); err == nil && ok && len(row.EPMBytes) > 0 {
				return row.EPMBytes, nil
			}
		}
		if n.store != nil {
			if recs, err := n.store.QueryRawRecordMetadata(ctx, storage.RawRecordQuery{SchemaName: "EPM.fbs", CID: epmCID, Limit: 1}); err == nil && len(recs) > 0 {
				if data, gErr := n.store.Get("EPM.fbs", epmCID); gErr == nil && len(data) > 0 {
					return data, nil
				}
			}
		}
		if apiURL := strings.TrimSpace(n.config.Admin.IPFSAPIURL); apiURL != "" {
			return FetchBlock(ctx, apiURL, epmCID, epm.MaxEPMSize)
		}
		return nil, errors.New("epm CID not found")
	}
	n.accountRouter = routing.NewBackboneRouter(routing.BackboneConfig{
		PeerID:      n.host.ID(),
		Signer:      signer,
		EPMResolver: resolver,
	})
	n.accountRouter.RegisterProtocol(n.host)
}

// TipQueue returns the PNM auto-fetch/auto-pin/TTL engine (Task D1), or nil
// if node startup has not wired it (e.g. edge mode with no storage). Used
// by cmd/spacedatanetwork/main.go to mount the admin pinning-policy API
// (internal/api/pinning.go) — see the D1 task report for the exact
// registration snippet.
func (n *Node) TipQueue() *sdnpubsub.TipQueue {
	return n.tipQueue
}

// CapabilityPolicy returns the operator-controlled module capability
// allowlist (loop B1 — defensive hardening). May be nil if the node has not
// finished init() yet; nil is treated as an empty (default-deny) policy by
// modulert.checkCapabilityPolicy. Callers wiring the admin HTTP surface use
// this to construct modulert.NewCapabilityPolicyAPI.
func (n *Node) CapabilityPolicy() *modulert.CapabilityPolicyStore {
	return n.capabilityPolicy
}

// Config returns the node configuration.
func (n *Node) Config() *config.Config {
	return n.config
}

// Store returns the local storage backend (nil for edge mode).
func (n *Node) Store() *storage.FlatSQLStore {
	return n.store
}

// Sources returns the node's source metadata store (stack #2365, #2426): the
// $DSR of each source a data_proxy flow serves. Nil without a record store or
// a host.
func (n *Node) Sources() *sources.Store {
	n.sourcesOnce.Do(func() {
		if n.store != nil && n.host != nil {
			n.sources = sources.New(n.store, n.host.ID().String())
		}
	})
	return n.sources
}

// answerSigner is the signer of data_proxy answers (stack #2414): the node's
// ML-DSA-65 publication key, the publisher_key GET /api/v1/id reports. It is
// built once per node. Nil when the node has no publication key, and then a
// data_proxy answers unsigned, which a verifying client refuses.
func (n *Node) answerSigner() *streamseal.Signer {
	n.answerSignerOnce.Do(func() {
		seed := n.PublicationSeed()
		defer clear(seed)
		if len(seed) == 0 {
			log.Warnf("No publication key: data_proxy answers go unsigned (stack #2414)")
			return
		}
		signer, err := streamseal.NewSigner(seed)
		if err != nil {
			log.Warnf("data_proxy answer signer: %v", err)
			return
		}
		n.answerSigners = signer
	})
	return n.answerSigners
}

// LogService returns the publication log service.
func (n *Node) LogService() *logservice.Service {
	return n.logService
}

// Validator returns the SDS schema validator.
func (n *Node) Validator() *sds.Validator {
	return n.validator
}

// PluginManager returns the node plugin manager.
func (n *Node) PluginManager() *plugins.Manager {
	return n.plugins
}

// Identity returns the node's HD wallet identity, or nil if using a random key.
func (n *Node) Identity() *wasm.DerivedIdentity {
	return n.identity
}

// ModuleDeliveryDiscoveryCID returns the provider-identity discovery CID.
func (n *Node) ModuleDeliveryDiscoveryCID() cid.Cid {
	return n.moduleDeliveryDiscovery
}

// PluginRegistry returns the loaded plugin registry metadata, if available.
func (n *Node) PluginRegistry() *license.PluginRegistry {
	return n.pluginRegistry
}

// DHT returns the Kademlia DHT instance for content routing.
func (n *Node) DHT() *dht.IpfsDHT {
	return n.dht
}

// Host returns the libp2p host.
func (n *Node) Host() host.Host {
	return n.host
}

// PubSub returns the GossipSub PubSub instance.
func (n *Node) PubSub() *pubsub.PubSub {
	return n.pubsub
}

// ReaderKey is the public key another peer reads records with, from the EPM
// this node holds of it.
func (n *Node) ReaderKey(peerID string) ([]byte, error) {
	id, err := peer.Decode(peerID)
	if err != nil {
		return nil, err
	}
	record := n.epmService.PeerEPMBytes(id)
	if len(record) == 0 {
		return nil, errors.New("this node holds no EPM of that peer")
	}
	return epm.EncryptionKey(record)
}

// EPMService returns the node's EPM service for identity card management.
func (n *Node) EPMService() *epm.Service {
	return n.epmService
}

// SetOnSchemaBroadcast registers a generic schema-frame listener (e.g. the /ws
// bridge) invoked whenever a validated SDS frame arrives over GossipSub (#3320).
func (n *Node) SetOnSchemaBroadcast(fn func(schema string, data []byte)) {
	if n == nil {
		return
	}
	n.onSchemaBroadcastMu.Lock()
	n.onSchemaBroadcast = fn
	n.onSchemaBroadcastMu.Unlock()
}

func (n *Node) emitSchemaBroadcast(schema string, data []byte) {
	if n == nil || len(data) == 0 {
		return
	}
	n.onSchemaBroadcastMu.RLock()
	fn := n.onSchemaBroadcast
	n.onSchemaBroadcastMu.RUnlock()
	if fn != nil {
		fn(schema, data)
	}
}

// BroadcastPublishedRecord fans out an HTTP-published canonical SDS frame to
// local /ws listeners (via SetOnSchemaBroadcast) and the schema GossipSub topic (#3320).
func (n *Node) BroadcastPublishedRecord(schema string, data []byte) {
	if n == nil || len(data) == 0 {
		return
	}
	n.emitSchemaBroadcast(schema, data)
	_ = n.Publish(schema, data)
}

// DirectoryService returns the node's directory index service.
func (n *Node) DirectoryService() *directory.Service {
	return n.directorySvc
}

// IndexLocalNodeEPM writes the current node EPM profile into the local directory.
func (n *Node) IndexLocalNodeEPM() error {
	return n.indexLocalNodeEPM()
}

func (n *Node) indexLocalNodeEPM() error {
	if n == nil || n.epmService == nil || n.directorySvc == nil {
		return nil
	}
	epmCID := ""
	if cid, err := n.epmService.GetNodeEPMCID(); err == nil {
		epmCID = cid
	} else {
		log.Debugf("Failed to compute local node EPM CID: %v", err)
	}
	// An epmcid is a promise that the bytes are fetchable. Computing it is not
	// the same as storing it: until this call landed, every $PNM and vCard this
	// node emitted advertised an EPM CID that resolved in NO blockstore
	// (ops-browser-content-source-gap). Best effort — identity indexing must
	// never fail because the local blockstore is unavailable.
	n.publishLocalNodeEPMToBlockstore()
	info := n.epmService.DirectoryRecordJSON()
	if info == nil {
		return nil
	}
	if data := n.epmService.GetNodeEPM(); len(data) > 0 {
		// The resolver verifies a publisher from the bytes in its row; the
		// local row carried none, so this node's own lanes resolved to their
		// source tag (2026-09-04).
		info["epm_base64"] = base64.StdEncoding.EncodeToString(data)
	}
	return n.directorySvc.UpsertNodeEPMJSON(info, epmCID, "local-node")
}

// GrantSigningKey returns the 32-byte Ed25519 seed that signs LICENSING/ACCESS
// GRANTS, or nil if unavailable. It is a derived CHILD of the node identity and is
// never the key SigningKey returns.
//
// OWNER RULING 2026-08-07, verbatim: "derive a grant-signing child from the node
// identity, keep the update root isolated"
// (graph/tasks/sdn-grant-verifier-key-domain-separation.md).
//
// It resolves through moduleRuntimeKeySlots, the same path that fills the
// licensing runtime's "provider-signing" slot, so every grant lane on this node —
// the licensing WASM key server and the legacy storefront — advertises ONE grant
// verifier public key. Two grant lanes with two verifier keys would be a client-
// side mystery, not a security property.
//
// nil is returned when the two lanes would collide. Callers must treat that as
// "cannot sign grants", never as "fall back to SigningKey".
func (n *Node) GrantSigningKey() []byte {
	if n == nil {
		return nil
	}
	grantSeed, _, err := n.moduleRuntimeKeySlots()
	if err != nil || len(grantSeed) != pqcrypto.MLDSASeedSize {
		return nil
	}
	if reason := grantSigningKeyDomainConflict(grantSeed, n.updateRootSigningSeed()); reason != "" {
		log.Errorf("REFUSING to hand out a grant signing key: %s (graph/tasks/sdn-grant-verifier-key-domain-separation.md)", reason)
		return nil
	}
	return grantSeed
}

// GrantVerifierPublicKeyHex returns the lowercase hex of the 1,952-byte ML-DSA-65
// PUBLIC key that clients must verify licensing grants against, or "" when this
// node cannot sign grants (including when the domain separation guard has refused).
//
// This is the value advertised at /api/module-delivery/provider so a client can
// cross-check LGR.GRANT_VERIFIER_PUBKEY against the provider it thinks it is
// talking to. Publishing it is safe and is the point of the hardened derivation:
// it is the public half of an all-hardened SLIP-0010 child, and it is NOT the
// fleet update/publisher root. Advertising the root here was refused by the Seal
// Council (HEPHAESTUS, 2026-08-07) and that refusal was lifted only once this
// became a dedicated key.
func (n *Node) GrantVerifierPublicKeyHex() string {
	seed := n.GrantSigningKey()
	if len(seed) != pqcrypto.MLDSASeedSize {
		return ""
	}
	pub, err := grantVerifierFromSeed(seed)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(pub)
}

// SigningKey returns the node's Ed25519 signing private key bytes, or nil if unavailable.
//
// THIS IS THE FLEET UPDATE / PUBLISHER ROOT — it signs SDN-UPDATE-MANIFEST-V1 and
// SDN-MODULE-PUBLICATION-V1 statements, i.e. what every box in the fleet will
// install and run. It must NOT be used to sign grants; use GrantSigningKey.
func (n *Node) SigningKey() []byte {
	if n.identity != nil && n.identity.SigningPrivKey != nil {
		raw, err := n.identity.SigningPrivKey.Raw()
		if err == nil {
			return raw
		}
	}
	return nil
}

// IdentityKeyMaterial returns the raw private key bytes used for this node's
// libp2p identity. This is used for deterministic derivations (for example, TOR
// hidden-service key material).
func (n *Node) IdentityKeyMaterial() []byte {
	if n.host == nil {
		return nil
	}
	priv := n.host.Peerstore().PrivKey(n.host.ID())
	if priv == nil {
		return nil
	}
	raw, err := priv.Raw()
	if err != nil {
		return nil
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out
}

const moduleDeliveryDiscoveryNamespace = "space-data-network/module-delivery/provider-pubkey"

func computeModuleDeliveryDiscoveryCID(providerPublicKey []byte) (cid.Cid, error) {
	if err := validateModuleDeliveryProviderPublicKey(providerPublicKey); err != nil {
		return cid.Undef, err
	}
	input := make([]byte, 0, len(moduleDeliveryDiscoveryNamespace)+len(providerPublicKey))
	input = append(input, []byte(moduleDeliveryDiscoveryNamespace)...)
	input = append(input, providerPublicKey...)

	sum := sha256.Sum256(input)
	multihash, err := mh.Encode(sum[:], mh.SHA2_256)
	if err != nil {
		return cid.Undef, fmt.Errorf("encode discovery multihash: %w", err)
	}
	return cid.NewCidV1(cid.Raw, multihash), nil
}

func computeRawCIDV1FromDigest(digest []byte) cid.Cid {
	if len(digest) != sha256.Size {
		return cid.Undef
	}
	multihash, err := mh.Encode(digest, mh.SHA2_256)
	if err != nil {
		return cid.Undef
	}
	return cid.NewCidV1(cid.Raw, multihash)
}

func compressedSecp256k1PublicKey(privKey crypto.PrivKey) ([]byte, error) {
	if privKey == nil {
		return nil, errors.New("missing private key")
	}
	pubKey := privKey.GetPublic()
	if pubKey == nil {
		return nil, errors.New("missing public key")
	}
	raw, err := pubKey.Raw()
	if err != nil {
		return nil, err
	}
	compressed, err := normalizeCompressedSecp256k1PublicKey(raw)
	if err != nil {
		return nil, err
	}
	return compressed, nil
}

func normalizeCompressedSecp256k1PublicKey(raw []byte) ([]byte, error) {
	if len(raw) != 33 {
		return nil, fmt.Errorf("expected 33-byte compressed secp256k1 public key, got %d bytes", len(raw))
	}
	pubKey, err := secp256k1.ParsePubKey(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid compressed secp256k1 pubkey: %w", err)
	}
	compressed := pubKey.SerializeCompressed()
	if len(compressed) != 33 {
		return nil, fmt.Errorf("unexpected compressed secp256k1 public key length: %d", len(compressed))
	}
	return compressed, nil
}

func validateModuleDeliveryProviderPublicKey(providerPublicKey []byte) error {
	if len(providerPublicKey) != 33 {
		return fmt.Errorf("provider public key must be 33-byte compressed secp256k1, got %d bytes", len(providerPublicKey))
	}
	if providerPublicKey[0] != 0x02 && providerPublicKey[0] != 0x03 {
		return fmt.Errorf("provider public key must use compressed secp256k1 prefix 0x02/0x03")
	}
	return nil
}

// nodePeerIDOrEmpty reads this node's libp2p identity without assuming the
// host is already up. Capability registries are built on several paths, not
// all of which run after libp2p construction; an empty answer costs record
// attribution on that path, a nil dereference would cost the daemon.
func nodePeerIDOrEmpty(n *Node) string {
	if n == nil || n.host == nil {
		return ""
	}
	return n.host.ID().String()
}

// warnOnUntrustedBootstrapPeers reports every bootstrap peer this node dials
// but does not trust.
//
// This is pure observability over an existing policy — it changes no trust
// decision and grants nothing. It exists because the failure it names is
// SILENT: an untrusted sender's dataset PNMs are dropped at DEBUG level, so a
// node with a stale trusted_peers entry looks healthy, stays connected, and
// receives nothing forever. Boot is the right moment to say so, because that
// is when the operator can still act on it.
func (n *Node) warnOnUntrustedBootstrapPeers(pinned []bootstrap.PeerInfo) {
	for _, id := range n.untrustedBootstrapPeers(pinned) {
		log.Warnf("Bootstrap peer %s is NOT in peers.trusted_peers: this node will dial it and "+
			"then DISCARD its dataset publications (trust gates record acceptance, bootstrap does not). "+
			"If this peer is a data producer for this node, add its full multiaddr to peers.trusted_peers.", id)
	}
}

// untrustedBootstrapPeers is the decision behind that warning, separated so it
// can be asserted on directly.
func (n *Node) untrustedBootstrapPeers(pinned []bootstrap.PeerInfo) []peer.ID {
	if n == nil || n.peerRegistry == nil {
		return nil
	}
	// One peer reached at several multiaddrs is ONE peer. Without this the
	// warning repeats per address and buries itself in its own noise.
	seen := make(map[peer.ID]struct{}, len(pinned))
	var out []peer.ID
	for _, p := range pinned {
		id := p.AddrInfo.ID
		if id == "" || n.peerRegistry.IsTrusted(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// --- subscription retention ---------------------------------------------
//
// Owner ruling 2026-09-04: a lane subscription replaces the current set with
// each update by default; keeping every version is the option. The rule is
// per lane ($DSS RETENTION, persisted with the subscription list) and the
// node applies it here, after each successful import:
//
//   replace-current  keep the newest fully materialized batch of the lane,
//                    evict every other batch (storage.RetainNewestSourceBatch
//                    over SupersedeSourceBatches) and release the pins of the
//                    superseded publications;
//   archive-all      pin the publication's CIDs, record them in the pin
//                    ledger, never evict.
//
// Evaluations serialize on datasetSupersedeMu with the gateway.pin supersede
// and are idempotent, so overlapping triggers (feed-head windows, PNM
// arrival, the boot sweep) converge.

// SetLaneRetentionResolver installs the per-lane rule lookup (the sync
// lane's subscription registry) and schedules one sweep over every lane held
// from a remote peer, so batches that accumulated before the rule existed
// converge on it.
func (n *Node) SetLaneRetentionResolver(fn func(schema, providerID, sourceName string) string) {
	if n == nil {
		return
	}
	n.laneRetentionMu.Lock()
	n.laneRetention = fn
	n.laneRetentionMu.Unlock()
	if fn == nil || n.store == nil {
		return
	}
	n.SweepLaneRetention()
}

// SweepLaneRetention schedules one serialized retentionSweep over every lane
// held from a remote peer (non-streamed lanes via the publication ledger and
// followed stream lanes via follows.applyRules), used at startup and whenever
// a retention rule changes.
func (n *Node) SweepLaneRetention() {
	if n == nil || n.store == nil || n.laneRetentionResolver() == nil {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.datasetSupersedeMu.Lock()
		defer n.datasetSupersedeMu.Unlock()
		n.retentionSweep()
	}()
}

func (n *Node) laneRetentionResolver() func(schema, providerID, sourceName string) string {
	if n == nil {
		return nil
	}
	n.laneRetentionMu.RLock()
	defer n.laneRetentionMu.RUnlock()
	return n.laneRetention
}

// laneRetentionRule answers the lane's rule, or its standard's built-in
// default when no resolver is installed.
func (n *Node) laneRetentionRule(schema, providerID, sourceName string) string {
	resolver := n.laneRetentionResolver()
	if resolver == nil {
		return channels.BuiltinRetentionFor(schema)
	}
	if word, ok := channels.NormalizeRetention(resolver(schema, providerID, sourceName)); ok {
		return word
	}
	return channels.BuiltinRetentionFor(schema)
}

// laneProducedHere reports whether this node produced the lane's records
// itself (the store's per-producer summary names this peer). Subscriber
// rules never apply to such a lane: a producer manages its own history.
func (n *Node) laneProducedHere(schema, providerID, sourceName string) bool {
	if n == nil || n.store == nil || n.host == nil {
		return false
	}
	code := channels.RetentionStandardCode(schema)
	providerID, sourceName = strings.TrimSpace(providerID), strings.TrimSpace(sourceName)
	if code == "" || providerID == "" || sourceName == "" {
		return false
	}
	progress, err := n.store.ProducerSourceProgress()
	if err != nil {
		log.Debugf("Producer of %s %s/%s unknown: %v", schema, providerID, sourceName, err)
		return false
	}
	self := n.host.ID().String()
	for _, row := range progress {
		if row.ProducerPeerID == self && row.ProviderID == providerID && row.SourceName == sourceName && channels.RetentionStandardCode(row.SchemaName) == code {
			return true
		}
	}
	return false
}

// datasetPublicationPins names the CIDs of one publication by role.
func datasetPublicationPins(shardCID, indexCID, manifestCID, pnmCID string) map[string]string {
	pins := map[string]string{}
	for role, cid := range map[string]string{"shard": shardCID, "index": indexCID, "manifest": manifestCID, "pnm": pnmCID} {
		if cid = strings.TrimSpace(cid); cid != "" {
			pins[role] = cid
		}
	}
	return pins
}

// applyLaneRetention applies the lane's rule in the background after an
// import landed the candidate batch. pins names the publication's CIDs by
// role (shard, index, manifest, pnm). A no-op until a resolver is installed.
func (n *Node) applyLaneRetention(schema, providerID, sourceName string, imported storage.RetainCandidate, pins map[string]string) {
	if n == nil || n.store == nil {
		return
	}
	schema, providerID, sourceName = strings.TrimSpace(schema), strings.TrimSpace(providerID), strings.TrimSpace(sourceName)
	if schema == "" || providerID == "" || sourceName == "" {
		return
	}
	resolver := n.laneRetentionResolver()
	if resolver == nil {
		log.Debugf("Retention for %s %s/%s not applied: no rule resolver installed yet", schema, providerID, sourceName)
		return
	}
	if n.laneProducedHere(schema, providerID, sourceName) {
		log.Debugf("Retention for %s %s/%s not applied: this node produces the lane", schema, providerID, sourceName)
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.datasetSupersedeMu.Lock()
		defer n.datasetSupersedeMu.Unlock()
		n.applyLaneRetentionNow(resolver, schema, providerID, sourceName, imported, pins)
	}()
}

// applyLaneRetentionNow runs one evaluation; the caller holds
// datasetSupersedeMu.
func (n *Node) applyLaneRetentionNow(resolver func(schema, providerID, sourceName string) string, schema, providerID, sourceName string, imported storage.RetainCandidate, pins map[string]string) {
	rule := channels.BuiltinRetentionFor(schema)
	if word, ok := channels.NormalizeRetention(resolver(schema, providerID, sourceName)); ok {
		rule = word
	}
	switch rule {
	case channels.RetentionArchiveAll:
		n.archiveLanePublication(schema, providerID, sourceName, imported, pins)
	case channels.RetentionKeepAll:
		n.keepLaneHistory(schema, providerID, sourceName)
	default:
		if _, streamed := n.laneSubscription(schema, providerID, sourceName); streamed {
			// The followed stream holds the lane's current batch (the one its
			// producer states) and applies replace-current to it (holdBatch,
			// applyRules). This node's publication ledger never holds the
			// stream's batches (see retentionSweep): judged from it, a
			// publication imported here could evict the batch the stream holds.
			log.Debugf("Retention for %s %s/%s left to the followed stream", schema, providerID, sourceName)
			return
		}
		n.replaceLaneCurrent(schema, providerID, sourceName, imported)
	}
}

// retentionContext bounds one Kubo pin/unpin pass.
func (n *Node) retentionContext() (context.Context, context.CancelFunc) {
	base := n.ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, datasetDAGPinTimeout)
}

// archiveLanePublication (archive-all): keep every CID of the publication,
// recorded as verified permanent rows in the pin ledger. Nothing is ever
// evicted. Kubo pins follow the node pin policy (PUBLICATION).
func (n *Node) archiveLanePublication(schema, providerID, sourceName string, imported storage.RetainCandidate, pins map[string]string) {
	if len(pins) == 0 {
		return
	}
	ctx, cancel := n.retentionContext()
	defer cancel()
	// The batch's newest publication row, when the ledger holds one, carries
	// the hashes and sizes the ledger row should repeat.
	var pub *storage.DatasetShardPublication
	if batchID := strings.TrimSpace(imported.BatchID); batchID != "" {
		if rows, err := n.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
			SchemaName: schema, ProviderID: providerID, SourceName: sourceName, BatchID: batchID, QueryProfile: storage.DatasetPublicationQueryProfile,
		}); err == nil && len(rows) > 0 {
			pub = &rows[len(rows)-1]
		}
	}
	self := ""
	if n.host != nil {
		self = n.host.ID().String()
	}
	now := time.Now().UTC()
	kubo := n.pins.Scope(pinpolicy.Publication, pinpolicy.PublicationFeed(schema, providerID, sourceName))
	pinned := 0
	for _, role := range []string{"shard", "index", "manifest", "pnm"} {
		cid := pins[role]
		if cid == "" {
			continue
		}
		entry := storage.PinLedgerEntry{
			CID:               cid,
			SchemaName:        schema,
			ProviderPeerID:    self,
			ProviderID:        providerID,
			SourceName:        sourceName,
			BatchID:           strings.TrimSpace(imported.BatchID),
			QueryProfile:      storage.DatasetPublicationQueryProfile,
			SnapshotID:        pins["manifest"],
			Role:              role,
			TTL:               0,
			VerificationState: "verified",
			VerifiedAt:        now,
			UpdatedAt:         now,
		}
		if pub != nil {
			if pub.FeedHead != "" {
				entry.SnapshotID, entry.Head = pub.FeedHead, pub.FeedHead
			}
			switch role {
			case "shard":
				entry.ByteHash, entry.RowCount, entry.ByteCount = pub.ShardSHA256, int64(pub.RecordCount), pub.ByteCount
			case "index":
				entry.ByteHash = pub.IndexSHA256
			}
		}
		if err := n.store.UpsertPinLedgerEntry(entry); err != nil {
			log.Warnf("Retention for %s %s/%s: could not record %s %s: %v", schema, providerID, sourceName, role, cid, err)
			continue
		}
		if kubo.Configured() {
			if ok, err := kubo.PinCID(ctx, cid, entry.ByteCount); err != nil {
				log.Warnf("Retention for %s %s/%s: could not pin %s %s: %v", schema, providerID, sourceName, role, cid, err)
			} else if ok {
				pinned++
			}
		}
	}
	if pinned > 0 {
		log.Infof("Retention for %s %s/%s: keeping every version — pinned %d CIDs of batch %s", schema, providerID, sourceName, pinned, strings.TrimSpace(imported.BatchID))
	}
}

// keepLaneHistory (keep-all): every pull's records stay. Only the copies of
// the pulls older than the lane's current one go: their cached shard/index
// files and their pins, so a history kept in the store costs no second copy
// on disk (an OMM pull's files are about 18 MB). A pull newer than the
// current one is never touched: it may still be landing.
func (n *Node) keepLaneHistory(schema, providerID, sourceName string) {
	current, older, ok, err := n.store.OlderLaneBatches(schema, providerID, sourceName)
	if err != nil {
		log.Warnf("Retention for %s %s/%s: current batch unknown: %v", schema, providerID, sourceName, err)
		return
	}
	if !ok || len(older) == 0 {
		return
	}
	files, err := n.store.RemovePublicationFiles(schema, providerID, sourceName, current, older)
	if err != nil {
		log.Warnf("Retention for %s %s/%s: could not drop older publication files: %v", schema, providerID, sourceName, err)
	}
	only := make(map[string]bool, len(older))
	for _, id := range older {
		only[id] = true
	}
	released := n.releaseLanePins(schema, providerID, sourceName, current, only)
	if files > 0 || released > 0 {
		log.Infof("Retention for %s %s/%s: keeping every pull; batch %s is current — removed %d cached publication files of older pulls, released %d pins",
			schema, providerID, sourceName, current, files, released)
	}
}

// replaceLaneCurrent (replace-current): keep the newest fully materialized
// batch, evict the rest, and release the superseded publications' pins.
func (n *Node) replaceLaneCurrent(schema, providerID, sourceName string, imported storage.RetainCandidate) {
	result, keep, err := n.store.RetainNewestSourceBatch(schema, providerID, sourceName, imported)
	if err != nil {
		log.Warnf("Retention for %s %s/%s: could not replace the current set: %v", schema, providerID, sourceName, err)
		return
	}
	if keep == "" {
		log.Debugf("Retention for %s %s/%s: no complete batch to keep yet", schema, providerID, sourceName)
		return
	}
	released := n.releaseSupersededLanePins(schema, providerID, sourceName, keep)
	if result.TagsDeleted > 0 || result.RecordsDeleted > 0 || result.FilesDeleted > 0 || released > 0 {
		log.Infof("Retention for %s %s/%s: keeping batch %s as the current set — evicted %d source-tag rows, %d records, %d cached publication files; released %d pins",
			schema, providerID, sourceName, keep, result.TagsDeleted, result.RecordsDeleted, result.FilesDeleted, released)
	}
}

// releaseSupersededLanePins unpins every CID of the lane's other
// publications (unless the kept batch shares it) and records them as
// unpinned in the pin ledger. Rows already marked unpinned are skipped, so a
// repeat pass costs nothing.
func (n *Node) releaseSupersededLanePins(schema, providerID, sourceName, keep string) int {
	return n.releaseLanePins(schema, providerID, sourceName, keep, nil)
}

// releaseLanePins is releaseSupersededLanePins limited, when only is
// non-nil, to the batches it names.
func (n *Node) releaseLanePins(schema, providerID, sourceName, keep string, only map[string]bool) int {
	if !n.pins.Scope(pinpolicy.Publication, "").Configured() {
		return 0
	}
	pubs, err := n.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName: schema, ProviderID: providerID, SourceName: sourceName, QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		log.Debugf("Retention for %s %s/%s: publications unavailable for pin release: %v", schema, providerID, sourceName, err)
		return 0
	}
	kept := map[string]bool{}
	for i := range pubs {
		if pubs[i].BatchID != keep {
			continue
		}
		for _, cid := range datasetPublicationPins(pubs[i].ShardCID, pubs[i].IndexCID, pubs[i].ManifestCID, pubs[i].PNMCID) {
			kept[cid] = true
		}
	}
	ledgerState := map[string]string{}
	if entries, err := n.store.ListPinLedgerEntries(storage.PinLedgerQuery{SchemaName: schema, ProviderID: providerID, SourceName: sourceName}); err == nil {
		for _, entry := range entries {
			ledgerState[entry.CID] = entry.VerificationState
		}
	}
	ctx, cancel := n.retentionContext()
	defer cancel()
	self := ""
	if n.host != nil {
		self = n.host.ID().String()
	}
	now := time.Now().UTC()
	released := 0
	seen := map[string]bool{}
	for i := range pubs {
		pub := &pubs[i]
		if pub.BatchID == keep || (only != nil && !only[pub.BatchID]) {
			continue
		}
		snapshotID := pub.FeedHead
		if snapshotID == "" {
			snapshotID = pub.ManifestCID
		}
		for _, role := range []string{"shard", "index", "manifest", "pnm"} {
			cid := datasetPublicationPins(pub.ShardCID, pub.IndexCID, pub.ManifestCID, pub.PNMCID)[role]
			if cid == "" || kept[cid] || seen[cid] || ledgerState[cid] == "unpinned" {
				continue
			}
			seen[cid] = true
			if err := n.pins.Scope(pinpolicy.Publication, pinpolicy.PublicationFeed(schema, pub.ProviderID, pub.SourceName)).Unpin(ctx, cid); err != nil {
				log.Debugf("Retention for %s %s/%s: could not unpin %s %s: %v", schema, providerID, sourceName, role, cid, err)
				continue
			}
			entry := storage.PinLedgerEntry{
				CID:               cid,
				SchemaName:        schema,
				ProviderPeerID:    self,
				ProviderID:        pub.ProviderID,
				SourceName:        pub.SourceName,
				BatchID:           pub.BatchID,
				QueryProfile:      pub.QueryProfile,
				SnapshotID:        snapshotID,
				Head:              pub.FeedHead,
				Role:              role,
				TTL:               0,
				VerificationState: "unpinned",
				VerifiedAt:        now,
				UpdatedAt:         now,
			}
			switch role {
			case "shard":
				entry.ByteHash, entry.RowCount, entry.ByteCount = pub.ShardSHA256, int64(pub.RecordCount), pub.ByteCount
			case "index":
				entry.ByteHash = pub.IndexSHA256
			}
			if err := n.store.UpsertPinLedgerEntry(entry); err != nil {
				log.Debugf("Retention for %s %s/%s: unpinned %s %s but could not record it: %v", schema, providerID, sourceName, role, cid, err)
				continue
			}
			released++
		}
	}
	return released
}

// retentionSweep re-evaluates every lane this node holds from a remote peer
// against its rule. Lanes the node produces itself (the producer is this
// peer, or not a libp2p peer at all — an xpub-keyed publisher identity) are
// left alone: a producer manages its own publication history. Lanes this
// node subscribes to are left to their subscription (the followed stream's
// rules below, or the $PNM import's pass as each publication lands).
// Idempotent; the caller holds datasetSupersedeMu.
func (n *Node) retentionSweep() {
	resolver := n.laneRetentionResolver()
	if resolver == nil || n.store == nil || n.validator == nil || n.host == nil {
		return
	}
	self := n.host.ID()
	summary, err := n.store.DataSummary()
	if err != nil {
		log.Warnf("Retention sweep skipped: source summaries unavailable: %v", err)
		return
	}
	type laneID struct{ schema, providerID, sourceName string }
	producers := map[laneID]string{}
	for _, src := range summary.Sources {
		key := laneID{strings.TrimSpace(src.SchemaName), strings.TrimSpace(src.ProviderID), strings.TrimSpace(src.SourceName)}
		if producers[key] == "" && strings.TrimSpace(src.ProducerPeerID) != "" {
			producers[key] = strings.TrimSpace(src.ProducerPeerID)
		}
	}
	pubs, err := n.store.ListDatasetShardPublicationsForProfile(storage.DatasetPublicationQueryProfile, "")
	if err != nil {
		log.Warnf("Retention sweep skipped: publication ledger unavailable: %v", err)
		return
	}
	seen := map[laneID]bool{}
	lanes := make([]laneID, 0)
	for i := range pubs {
		key := laneID{strings.TrimSpace(pubs[i].SchemaName), strings.TrimSpace(pubs[i].ProviderID), strings.TrimSpace(pubs[i].SourceName)}
		if key.schema == "" || key.providerID == "" || key.sourceName == "" || !n.validator.HasSchema(key.schema) || seen[key] {
			continue
		}
		seen[key] = true
		lanes = append(lanes, key)
	}
	checked := 0
	for _, lane := range lanes {
		subscribed, streamed := n.laneSubscription(lane.schema, lane.providerID, lane.sourceName)
		if streamed {
			// A followed stream holds its own current batch (the one its
			// producer states) and applies its rule via n.follows.applyRules
			// below.
			continue
		}
		if subscribed {
			// A publications-only lane (--publications only) has no stream and
			// records every $PNM import in the publication ledger. Its source
			// summary may carry a non-peer producer tag from the upstream
			// ingest, so gate only on whether this node itself produces it;
			// RetainNewestSourceBatch refuses to keep any 0-record ghost row.
			if n.laneProducedHere(lane.schema, lane.providerID, lane.sourceName) {
				continue
			}
		} else {
			producer, err := peer.Decode(producers[lane])
			if err != nil || producer == self {
				continue
			}
		}
		n.applyLaneRetentionNow(resolver, lane.schema, lane.providerID, lane.sourceName, storage.RetainCandidate{}, nil)
		checked++
	}
	// Followed lanes: the rule applies to the batch held as the producer's
	// current one (a lane whose current batch is not known yet gets it when
	// the batch is held).
	followed := 0
	if n.follows != nil {
		followed = n.follows.applyRules(true)
	}
	log.Infof("Retention sweep: %d lanes held from remote peers checked against their rule, %d followed lanes", checked, followed)
}
