// Package config provides configuration management for the SDN server.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/bootstrap"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"gopkg.in/yaml.v3"
)

// Config represents the SDN server configuration.
type Config struct {
	// SourcePath is the config file this Config was loaded from, recorded so
	// surfaces that tell an operator "change it in the config" can name the
	// REAL file. Never serialized: it is where the config came from, not part
	// of it. Empty when the defaults were used (no file on disk).
	SourcePath string `yaml:"-"`

	Mode       string           `yaml:"mode"` // "full" or "edge"
	Network    NetworkConfig    `yaml:"network"`
	Storage    StorageConfig    `yaml:"storage"`
	Schemas    SchemaConfig     `yaml:"schemas"`
	Security   SecurityConfig   `yaml:"security"`
	Tor        TorConfig        `yaml:"tor"`
	Peers      PeersConfig      `yaml:"peers"`
	Admin      AdminConfig      `yaml:"admin"`
	Setup      SetupConfig      `yaml:"setup"`
	Users      []UserEntry      `yaml:"users"`
	Blockchain BlockchainConfig `yaml:"blockchain"`
	Publishing PublishingConfig `yaml:"publishing"`
	Flows      FlowsConfig      `yaml:"flows"`
	Policies   PoliciesConfig   `yaml:"policies"`
	Ingest     IngestConfig     `yaml:"ingest"`
	Gateway    GatewayConfig    `yaml:"gateway"`
	TipQueue   TipQueueConfig   `yaml:"tip_queue"`
	AssetPins  AssetPinConfig   `yaml:"asset_pins"`
	Modules    ModulesConfig    `yaml:"modules"`
	GeoIP      GeoIPConfig      `yaml:"geoip"`
	Embedding  EmbeddingConfig  `yaml:"embedding"`
	WalletWasm WalletWasmConfig `yaml:"wallet_wasm"`
	Status     StatusConfig     `yaml:"status"`
	Apps       AppsConfig       `yaml:"apps"`
	Update     UpdateConfig     `yaml:"update"`
	Connectors ConnectorsConfig `yaml:"connectors"`
	// Subscriptions carries the node-wide defaults for lane subscriptions
	// (subscriptions.default_retention).
	Subscriptions SubscriptionsConfig `yaml:"subscriptions"`
	// Lanes scopes how whole lanes appear on this node's unfiltered lists
	// (lanes.named_only).
	Lanes LanesConfig `yaml:"lanes"`
}

// LaneSelector names lanes by peer, schema, provider and source. An empty
// field, or "*", matches anything.
type LaneSelector struct {
	// Peer is a peer ID (only meaningful for trusted-peer import).
	Peer       string `yaml:"peer,omitempty"`
	Schema     string `yaml:"schema,omitempty"`
	ProviderID string `yaml:"provider_id,omitempty"`
	SourceName string `yaml:"source_name,omitempty"`
}

func laneFieldMatches(want, have string) bool {
	want = strings.TrimSpace(want)
	return want == "" || want == "*" || strings.EqualFold(want, strings.TrimSpace(have))
}

// Matches reports whether the selector names the lane (peer may be empty when
// no peer is involved; a selector naming a peer then does not match).
func (s LaneSelector) Matches(peer, schema, providerID, sourceName string) bool {
	if p := strings.TrimSpace(s.Peer); p != "" && p != "*" && p != strings.TrimSpace(peer) {
		return false
	}
	return laneFieldMatches(s.Schema, schema) && laneFieldMatches(s.ProviderID, providerID) && laneFieldMatches(s.SourceName, sourceName)
}

// AnyLaneMatches reports whether any selector names the lane.
func AnyLaneMatches(selectors []LaneSelector, peer, schema, providerID, sourceName string) bool {
	for _, s := range selectors {
		if s.Matches(peer, schema, providerID, sourceName) {
			return true
		}
	}
	return false
}

// LanesConfig scopes whole lanes on this node's unfiltered lists.
type LanesConfig struct {
	// NamedOnly lanes are left out of the unfiltered bulk lists
	// (/api/v1/data/omm/bulk with no provider_id, source or batch): a request
	// that names the lane still reads it. Default: the beyond-Earth lanes
	// ($SBD asteroid elements, solar-system kernels and body imagery), so the
	// satellite catalog's unfiltered list stays the satellite catalog
	// (multi-body round 2, coordinator D2). An explicit empty list in the
	// config file turns the scope off.
	NamedOnly []LaneSelector `yaml:"named_only"`
}

// DefaultNamedOnlyLanes are the lanes the unfiltered bulk lists leave out by
// default: the beyond-Earth retrieval lanes (deployment/solar-system-provider-node).
func DefaultNamedOnlyLanes() []LaneSelector {
	return []LaneSelector{
		{Schema: "SBD.fbs", ProviderID: "lowell-astorb"},
		{Schema: "PNM.fbs", ProviderID: "naif", SourceName: "ssb-kernels"},
		{Schema: "PNM.fbs", ProviderID: "usgs-astrogeology", SourceName: "body-imagery"},
	}
}

// RemovedTrustedImport is peers.trusted_import, removed in 1.2.0: a node
// imports only the lanes it subscribes to (spacedatanetwork sync
// subscribe). It is read only so a node updated from 1.1.9 converts its
// allow list into subscriptions once (node.convertRemovedTrustedImport); a later
// start reports it as ignored, and a new node refuses to start with it.
type RemovedTrustedImport struct {
	NewLanes string         `yaml:"new_lanes,omitempty"`
	Allow    []LaneSelector `yaml:"allow,omitempty"`
	Deny     []LaneSelector `yaml:"deny,omitempty"`
}

// Subscription retention words. These mirror
// channels.RetentionReplaceCurrent / channels.RetentionArchiveAll; they are
// duplicated here because config is a leaf package and must not import
// channels.
const (
	SubscriptionRetentionReplaceCurrent = "replace-current"
	SubscriptionRetentionKeepAll        = "keep-all"
	SubscriptionRetentionArchiveAll     = "archive-all"
)

// SubscriptionsConfig carries the node-wide defaults for channel
// subscriptions (the $DSS sync lane).
type SubscriptionsConfig struct {
	// DefaultRetention is the rule of every standard without a default of
	// its own — subscriptions.default_retention in config.yaml:
	//   keep-all         every publication stays in the store; nothing is
	//                    superseded or pinned (default);
	//   replace-current  each publication replaces the lane's previous
	//                    batch, so the node holds one current set;
	//   archive-all      every publication stays (pins follow the pin policy).
	// CAT has its own built-in default, replace-current (owner 2026-10-06:
	// "only CAT is replaced"). Standard defaults and per-lane rules are set
	// with `spacedatanetwork channels retention` or the dashboard ($DSS
	// SetRetention on POST /api/v1/sync) and kept in the subscription file.
	DefaultRetention string `yaml:"default_retention"`
	// RecordCeiling is the records this node's store may hold before a new
	// subscription's first read is refused (sync subscribe --force takes it
	// anyway). 0 means DefaultSubscriptionRecordCeiling.
	RecordCeiling int64 `yaml:"record_ceiling,omitempty"`
}

// DefaultSubscriptionRecordCeiling is the computed ceiling of the format-5
// engine's 2 GiB heap across all lanes (about 40 bytes of checkpoint cache a
// record; stack issue 818).
const DefaultSubscriptionRecordCeiling int64 = 32_000_000

// EffectiveRecordCeiling is RecordCeiling, or the default when unset.
func (c SubscriptionsConfig) EffectiveRecordCeiling() int64 {
	if c.RecordCeiling > 0 {
		return c.RecordCeiling
	}
	return DefaultSubscriptionRecordCeiling
}

// EffectiveDefaultRetention returns the configured default rule, or
// keep-all when none is set.
func (c SubscriptionsConfig) EffectiveDefaultRetention() string {
	word := strings.ToLower(strings.TrimSpace(c.DefaultRetention))
	if word == "" {
		return SubscriptionRetentionKeepAll
	}
	return word
}

// ConnectorsConfig carries operator-declared metadata for ingest connectors —
// the $ICN records /api/v1/connectors serves for every (provider_id,
// source_name) lane this node holds or fetches.
type ConnectorsConfig struct {
	// Origins names the upstream ORGANISATION a lane pulls from when the
	// ingest module did not declare it and the compiled registry does not
	// know the lane. Provenance is an organisation, never a tag string.
	Origins []ConnectorOriginConfig `yaml:"origins,omitempty"`
}

// ConnectorOriginConfig is one origin declaration. A lane matches when
// provider_id + source_name equal its provenance pair, or when source_prefix
// is a prefix of its source name. Every value here is DATA the operator
// asserts; the host never invents one.
type ConnectorOriginConfig struct {
	SourcePrefix string `yaml:"source_prefix,omitempty"`
	ProviderID   string `yaml:"provider_id,omitempty"`
	SourceName   string `yaml:"source_name,omitempty"`
	// OriginID is the organisation identifier (a host-like id such as
	// celestrak.org); OriginName its display name.
	OriginID   string `yaml:"origin_id"`
	OriginName string `yaml:"origin_name,omitempty"`
	DatasetID  string `yaml:"dataset_id,omitempty"`
	License    string `yaml:"license,omitempty"`
	LicenseURL string `yaml:"license_url,omitempty"`
	Citation   string `yaml:"citation,omitempty"`
}

// UpdateConfig governs whether this install acts on pushed update signals.
//
// OWNER RULING 2026-08-09: "We should be building locally and then pushing an
// update signal to all installs to upgrade in place". Enabled is therefore
// DEFAULT TRUE — the ruling is about all installs, and a default of false would
// mean every box needed a config edit before the mechanism the ruling describes
// did anything, which is the manual step it exists to remove.
//
// That default is safe because it is not the only gate. A signal is acted on
// only if it is signed by a key in this bundle's trust roots, targets this
// platform/arch/kind and channel, carries a sequence above the installed one,
// does not declare a source-lineage rollback, and names an update this box has
// not already tried and reversed. Everything it points at is then re-fetched
// over HTTPS and verified against the signed manifest before a byte moves.
//
// A box opts out with `update: {enabled: false}`. That is the recorded way to
// hold a box back — not silence on the publisher side, which would hold back
// the whole fleet.
type UpdateConfig struct {
	// CheckIntervalSeconds is the feed-check period; zero uses six hours.
	CheckIntervalSeconds int `yaml:"check_interval_seconds,omitempty"`
	// CheckDelaySeconds overrides the randomized one-to-five-minute initial delay.
	CheckDelaySeconds int `yaml:"check_delay_seconds,omitempty"`

	// Enabled acts on update signals. Default true.
	Enabled bool `yaml:"enabled"`

	// Topic overrides the signal topic. Default: the pubsubTopic declared by
	// this bundle's own manifest.json, so the bundle stays the source of truth
	// for where its channel talks.
	Topic string `yaml:"topic,omitempty"`

	// Channel overrides the channel this box accepts signals for. Default: the
	// channel in this bundle's manifest.json.
	Channel string `yaml:"channel,omitempty"`

	// HealthTimeoutSeconds bounds the helper's post-restart health wait.
	// Default 600. The helper's own default is 60 s, which is correct for an
	// 18-second-boot VM and WRONG for a store-heavy node whose boot replays the
	// record catalog for minutes — a 60 s gate already rolled back a healthy
	// update on host-02 once (graph: ops-update-lane-restart-policy-preflight).
	// "Takes as long as it takes" is an owner rule; the gate must be able to
	// say it too.
	HealthTimeoutSeconds int `yaml:"health_timeout_seconds,omitempty"`

	// MinIntervalSeconds is the floor between two self-upgrades on this box.
	// Default 300. It bounds the blast radius of a publisher that signals in a
	// loop: a box will decline to swap itself more often than this regardless
	// of how many valid signals arrive.
	MinIntervalSeconds int `yaml:"min_interval_seconds,omitempty"`

	// RolloutWindowSeconds spreads a fleet-wide roll: this node acts on an
	// accepted update (a signal or a feed-check find) at its own delay within
	// this many seconds, fixed by its peer id and the update id, so nodes do
	// not restart together and a restart during the wait keeps the due time.
	// Default 1800 (Default()); 0 acts at once; at most 86400. A signal that
	// carries a signed rollout_window_seconds replaces it for that update. A
	// typed `update install` never waits.
	RolloutWindowSeconds int `yaml:"rollout_window_seconds"`

	// PublishStatus publishes this node's update status (its version, update
	// state, a pending update's due time, a failed update's reason code) on
	// its update topic, where every peer on the topic reads it; the due time
	// says when this node will restart. Default true. False publishes
	// nothing, and other nodes' fleet views show this node "not reporting".
	PublishStatus bool `yaml:"publish_status"`
}

// RolloutWindow is the resolved rollout window (0 to 24 hours).
func (u UpdateConfig) RolloutWindow() time.Duration {
	seconds := u.RolloutWindowSeconds
	if seconds < 0 {
		seconds = 0
	}
	if seconds > 24*60*60 {
		seconds = 24 * 60 * 60
	}
	return time.Duration(seconds) * time.Second
}

// HealthTimeout is the resolved post-restart health budget.
func (u UpdateConfig) HealthTimeout() time.Duration {
	if u.HealthTimeoutSeconds > 0 {
		return time.Duration(u.HealthTimeoutSeconds) * time.Second
	}
	return 600 * time.Second
}

// MinInterval is the resolved floor between self-upgrades.
func (u UpdateConfig) MinInterval() time.Duration {
	if u.MinIntervalSeconds > 0 {
		return time.Duration(u.MinIntervalSeconds) * time.Second
	}
	return 300 * time.Second
}

// AppsConfig declares the node's DEFAULT $APP per runtime class (owner ruling
// 2026-08-04: "there needs to be a default $APP for the SDN node software
// (server or browser), it's the Dashboard for the server and the
// orbital-console for the browser").
//
// This is DEPLOYED DATA, not code — exactly like the $PMM catalog. WHICH app a
// given node opens is an operator ruling that varies by node, so it arrives in
// config and never as a table compiled into the daemon. Leaving the whole
// section out is the shipped default: the node registers its own embedded
// dashboard as the server-class default and advertises no browser app.
type AppsConfig struct {
	// DefaultServerApp / DefaultBrowserApp name the $APP ID each runtime class
	// opens. Empty means "resolve automatically": if exactly one app of that
	// class is registered it is the default, otherwise the node reports no
	// default rather than guessing between candidates.
	// YAML: apps.default_server_app / apps.default_browser_app.
	DefaultServerApp  string `yaml:"default_server_app,omitempty"`
	DefaultBrowserApp string `yaml:"default_browser_app,omitempty"`

	// Declared lists apps this node ADVERTISES but holds no $APP record for —
	// the browser console published elsewhere is the motivating case. A
	// declared entry is a pointer (id + where to open it), never a claim about
	// content the node cannot show: the defaults surface marks it
	// state=declared and serves no record for it.
	// YAML: apps.declared.
	Declared []DeclaredAppConfig `yaml:"declared,omitempty"`

	// Installed lists $APP records this node LOADS FROM DISK and serves at
	// /api/v1/apps/records/<ID> — the operator-deployed-record tier between
	// the Go-minted dashboard and the future pulled-record install lane. The
	// record file is operator-deployed data with the same trust posture as
	// this config file itself. YAML: apps.installed.
	Installed []InstalledAppConfig `yaml:"installed,omitempty"`
}

// InstalledAppConfig is one entry of apps.installed.
type InstalledAppConfig struct {
	// ID must equal the record's own $APP ID — a cross-check that the file
	// on disk is the record the operator meant (mistakes must be seen).
	ID string `yaml:"id"`
	// RuntimeClass is "server" or "browser" (NODE/PAGE accepted as synonyms).
	RuntimeClass string `yaml:"runtime_class"`
	// URL is where the runtime opens the app.
	URL string `yaml:"url"`
	// RecordPath is the on-disk size-prefixed $APP FlatBuffer.
	RecordPath string `yaml:"record_path"`
}

// DeclaredAppConfig is one entry of apps.declared.
type DeclaredAppConfig struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name,omitempty"`
	Version     string `yaml:"version,omitempty"`
	Description string `yaml:"description,omitempty"`
	// RuntimeClass is "server" or "browser" (the $APP schema's NODE / PAGE
	// appRuntimeTarget names are accepted as synonyms).
	RuntimeClass string `yaml:"runtime_class"`
	// URL is where the runtime opens the app.
	URL string `yaml:"url"`
}

// ModulesConfig tunes the module-sdk WASM runtime (internal/modulert).
type ModulesConfig struct {
	// ScheduledInvokeTimeout is the per-call wall-clock budget for a SCHEDULED
	// module method run — a cron ticker fire or the run-now admin action.
	// INTERACTIVE (protocol/HTTP) invokes are unaffected and keep the runtime's
	// tight built-in default. Raise this on slow hosts (e.g. a single-vCPU
	// node) where a data-source pull — fetch → parse ephemeris → per-record
	// CID + sign → publish — legitimately needs minutes; production evidence
	// showed every catalog cron pull tripping the 30s interactive cap. When
	// unset (0) the module runtime applies its built-in default (10m). The fuel
	// budget scales proportionally with this value. YAML:
	// modules.scheduled_invoke_timeout, e.g. "10m", "20m".
	ScheduledInvokeTimeout time.Duration `yaml:"scheduled_invoke_timeout"`

	// EgressMinInterval is the minimum spacing between OUTBOUND module HTTP
	// requests to a destination host (hostname → Go duration string, e.g.
	// "celestrak.org": "5s"). This is host egress policy, not application
	// configuration: the host owns the network hook, so the host decides how
	// hard that hook may hit a third party, and a wasm module can neither see
	// nor bypass it.
	//
	// Compiled-in floors always apply on top, so this setting can only make a
	// node POLITER, never ruder — in particular the binding CelesTrak fetch
	// policy (2.5 s serial) is enforced whether or not it is configured here.
	// YAML: modules.egress_min_interval.
	EgressMinInterval map[string]string `yaml:"egress_min_interval,omitempty"`

	// HTTPBatchConcurrency bounds one http.request_batch hostcall: at most
	// this many of its requests in flight, started in request order (stack
	// #2391). 0 (default) is 8, the SDK hosts' default. Egress pacing still
	// applies per destination host, so a host owed spacing (CelesTrak, or
	// egress_min_interval) is still asked one request at a time. YAML:
	// modules.http_batch_concurrency.
	HTTPBatchConcurrency int `yaml:"http_batch_concurrency,omitempty"`
}

// EffectiveEgressMinIntervals parses the configured per-host egress spacing,
// skipping entries that do not parse (they are logged by the caller). Compiled
// -in floors are applied by the pacer itself, not here.
func (c ModulesConfig) EffectiveEgressMinIntervals() (map[string]time.Duration, []string) {
	if len(c.EgressMinInterval) == 0 {
		return nil, nil
	}
	out := make(map[string]time.Duration, len(c.EgressMinInterval))
	var invalid []string
	for host, raw := range c.EgressMinInterval {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" {
			continue
		}
		d, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || d <= 0 {
			invalid = append(invalid, host)
			continue
		}
		out[host] = d
	}
	return out, invalid
}

// AssetPinConfig controls the opt-in GitHub Actions asset pin capability.
type AssetPinConfig struct {
	Enabled           bool          `yaml:"enabled"`
	Issuer            string        `yaml:"issuer"`
	Audience          string        `yaml:"audience"`
	Repository        string        `yaml:"repository"`
	Ref               string        `yaml:"ref"`
	PinWorkflow       string        `yaml:"pin_workflow"`
	DecisionWorkflow  string        `yaml:"decision_workflow"`
	GatewayURL        string        `yaml:"gateway_url"`
	KuboRepoPath      string        `yaml:"kubo_repo_path"`
	MaxUploadBytes    int64         `yaml:"max_upload_bytes"`
	MinFreeBytes      int64         `yaml:"min_free_bytes"`
	RetentionInterval time.Duration `yaml:"retention_interval"`
}

// Built-in defaults for AssetPinConfig's bounded resource controls.
const (
	DefaultAssetPinMaxUploadBytes    int64         = 10_000_000
	DefaultAssetPinMinFreeBytes      int64         = 10 << 30
	DefaultAssetPinRetentionInterval time.Duration = time.Hour
)

// EffectiveMaxUploadBytes returns the configured upload limit or the safe
// default when the configured value is not positive.
func (c AssetPinConfig) EffectiveMaxUploadBytes() int64 {
	if c.MaxUploadBytes > 0 {
		return c.MaxUploadBytes
	}
	return DefaultAssetPinMaxUploadBytes
}

// EffectiveMinFreeBytes returns the configured free-space floor or the safe
// default when the configured value is not positive.
func (c AssetPinConfig) EffectiveMinFreeBytes() int64 {
	if c.MinFreeBytes > 0 {
		return c.MinFreeBytes
	}
	return DefaultAssetPinMinFreeBytes
}

// EffectiveRetentionInterval returns the configured retention cadence or the
// safe default when the configured value is not positive.
func (c AssetPinConfig) EffectiveRetentionInterval() time.Duration {
	if c.RetentionInterval > 0 {
		return c.RetentionInterval
	}
	return DefaultAssetPinRetentionInterval
}

// TipQueueConfig makes the pubsub.TipQueue resource caps (Task D4:
// per-item auto-fetch size, in-flight fetch concurrency, and minimum
// spacing between fetch starts) YAML-tunable. Zero values keep
// pubsub.NewTipQueueConfig()'s built-in defaults (DefaultMaxFetchBytes,
// DefaultMaxConcurrentFetches, DefaultMinFetchInterval) — see node.go's
// newTipQueueConfig, which only overrides a field when it is > 0.
type TipQueueConfig struct {
	// MaxFetchBytes caps a single auto-fetched PNM content item. 0 keeps
	// pubsub.DefaultMaxFetchBytes (64 MiB).
	MaxFetchBytes int64 `yaml:"max_fetch_bytes"`

	// MaxConcurrentFetches bounds in-flight auto-fetches. 0 keeps
	// pubsub.DefaultMaxConcurrentFetches.
	MaxConcurrentFetches int `yaml:"max_concurrent_fetches"`

	// MinFetchInterval is the minimum spacing TipQueue enforces between the
	// start of consecutive fetches. 0 keeps pubsub.DefaultMinFetchInterval.
	MinFetchInterval time.Duration `yaml:"min_fetch_interval"`
}

// GatewayConfig tunes the network-gateway API surface (docs/gateway-api.md).
type GatewayConfig struct {
	// Anonymous adjusts the anonymous-access allowlist fed by mounted
	// flows' api.routes[].anonymous declarations (gateway loop G.2): a
	// mounted route is admitted anonymously iff it declares anonymous:true
	// AND no Deny entry matches; Allow entries extend read (GET/HEAD)
	// access to extra paths. Entries are exact paths, "{param}" templates,
	// or trailing-slash prefixes. Deny wins over everything, including the
	// host's built-in static allowlist.
	Anonymous GatewayAnonymousConfig `yaml:"anonymous"`

	// Pin is the OPT-IN dataset pin list for the provider-scoped gateway
	// surface (gateway loop G.4, docs/gateway-api.md §10). Pinning is NEVER
	// a default: GET /api/v1/peers/{peerId}/{standard}/latest serves a
	// remote provider's newest published dataset ONLY when the
	// (peer, standard) pair is listed here (a node always may serve its own
	// publications). A pinned pair additionally gets SUPERSEDE lifecycle
	// management: when a newer publication batch from the pinned provider
	// finishes materializing, the previously pinned batch's records are
	// evicted from the store so pins do not accumulate history.
	//
	// Pinning does NOT create the materialization path: dataset feed heads
	// are still imported only from TRUSTED peers (trust registry), exactly
	// as before G.4. A pin for a peer that is not trusted never
	// materializes, and /latest answers 503 with the newest PNM pointer.
	Pin []GatewayPinEntry `yaml:"pin,omitempty"`

	// Query tunes the sandboxed public query surface (/api/v1/query,
	// gateway loop G.5). The caps are enforced IN-WASM by the FlatSQL
	// engine per statement; zero values take the built-in defaults below —
	// there is deliberately NO way to configure "unlimited".
	Query GatewayQueryConfig `yaml:"query"`
}

// GatewayQueryConfig caps one sandboxed public query execution.
type GatewayQueryConfig struct {
	// TimeoutMs bounds statement execution (progress-handler deadline).
	// Default 5000.
	TimeoutMs int `yaml:"timeout_ms,omitempty"`
	// MaxRows rejects (never truncates) results beyond this row count.
	// Default 200000 — comfortably above a full-catalog per-object query.
	MaxRows int64 `yaml:"max_rows,omitempty"`
	// MaxBytes rejects results whose payload exceeds this byte budget.
	// Default 134217728 (128 MiB).
	MaxBytes int64 `yaml:"max_bytes,omitempty"`
}

// Built-in defaults for GatewayQueryConfig (also the floor semantics: a
// zero/negative knob means "use the default", never "unlimited").
const (
	DefaultGatewayQueryTimeoutMs = 5000
	DefaultGatewayQueryMaxRows   = 200000
	DefaultGatewayQueryMaxBytes  = 128 << 20
)

// EffectiveTimeoutMs returns the configured statement timeout or the default.
func (q GatewayQueryConfig) EffectiveTimeoutMs() int {
	if q.TimeoutMs > 0 {
		return q.TimeoutMs
	}
	return DefaultGatewayQueryTimeoutMs
}

// EffectiveMaxRows returns the configured row cap or the default.
func (q GatewayQueryConfig) EffectiveMaxRows() int64 {
	if q.MaxRows > 0 {
		return q.MaxRows
	}
	return DefaultGatewayQueryMaxRows
}

// EffectiveMaxBytes returns the configured byte cap or the default.
func (q GatewayQueryConfig) EffectiveMaxBytes() int64 {
	if q.MaxBytes > 0 {
		return q.MaxBytes
	}
	return DefaultGatewayQueryMaxBytes
}

// GatewayAnonymousConfig is the operator veto/extension for the anonymous
// allowlist.
type GatewayAnonymousConfig struct {
	Allow []string `yaml:"allow,omitempty"`
	Deny  []string `yaml:"deny,omitempty"`
}

// GatewayPinEntry pins one provider's published standard(s) for gateway
// serving. Standard is an SDS standard name ("OMM", "omm", or "OMM.fbs");
// empty, "*", or "all" pins every standard the peer publishes.
type GatewayPinEntry struct {
	Peer     string `yaml:"peer"`
	Standard string `yaml:"standard,omitempty"`
}

// normalizePinStandard maps a standard spelling to the bare upper-case
// standard name ("omm" / "OMM.fbs" -> "OMM"). ""/"*"/"all" -> "" (the
// config-side wildcard).
func normalizePinStandard(standard string) string {
	standard = strings.TrimSpace(standard)
	if fbs := strings.LastIndexByte(standard, '.'); fbs > 0 && strings.EqualFold(standard[fbs:], ".fbs") {
		standard = standard[:fbs]
	}
	if standard == "" || standard == "*" || strings.EqualFold(standard, "all") {
		return ""
	}
	return strings.ToUpper(standard)
}

// PinnedStandard reports whether gateway.pin opts the (peer, standard) pair
// into pinned gateway serving. schemaName accepts "OMM.fbs" / "OMM" / "omm";
// wildcards are config-side only, so a concrete standard is required here.
func (g GatewayConfig) PinnedStandard(peerID, schemaName string) bool {
	peerID = strings.TrimSpace(peerID)
	want := normalizePinStandard(schemaName)
	if peerID == "" || want == "" {
		return false
	}
	for _, entry := range g.Pin {
		if strings.TrimSpace(entry.Peer) != peerID {
			continue
		}
		pinned := normalizePinStandard(entry.Standard)
		if pinned == "" || pinned == want {
			return true
		}
	}
	return false
}

// PinnedPeers lists the distinct peer ids whose gateway.pin entries cover
// schemaName (used by the supersede evaluation hooks).
func (g GatewayConfig) PinnedPeers(schemaName string) []string {
	want := normalizePinStandard(schemaName)
	if want == "" {
		return nil
	}
	seen := make(map[string]bool, len(g.Pin))
	peers := make([]string, 0, len(g.Pin))
	for _, entry := range g.Pin {
		peer := strings.TrimSpace(entry.Peer)
		if peer == "" || seen[peer] {
			continue
		}
		pinned := normalizePinStandard(entry.Standard)
		if pinned == "" || pinned == want {
			seen[peer] = true
			peers = append(peers, peer)
		}
	}
	return peers
}

// IngestConfig runs credentialed Space-Track and UDL source-sync workers
// inside the daemon process, against the daemon's own store handle.
//
// This is the single-writer topology (loop C.6b): the FlatSQL v2 store
// (in-process engine + compact record metadata + stream appenders) admits
// exactly one writer process, so a separate `spacedatanetwork ingest` service
// can no longer share a running daemon's storage path — it now fails with a
// store-lock error instead of corrupting the store. Enable this section on
// provider nodes instead of the standalone ingest unit. The standalone
// `ingest` verb remains supported for offline/standalone stores only.
//
// Credentials are intentionally NOT configurable here: Space-Track and UDL
// logins come from the SPACETRACK_IDENTITY/SPACETRACK_PASSWORD and
// UDL_USERNAME/UDL_PASSWORD environment variables (set them in the daemon
// service unit), so secrets never land in config files.
type IngestConfig struct {
	// Enabled starts the in-daemon ingest workers (full nodes only).
	Enabled bool `yaml:"enabled"`

	// RawPath is the raw source-snapshot archive directory.
	// Default: <storage-parent>/raw.
	RawPath string `yaml:"raw_path,omitempty"`

	// Space-Track gap-fill worker (credentials via env, see above).
	SpaceTrackEnabled      bool   `yaml:"spacetrack_enabled"`
	SpaceTrackStartDay     string `yaml:"spacetrack_start_day,omitempty"`
	SpaceTrackBatchDays    int    `yaml:"spacetrack_batch_days,omitempty"`
	SpaceTrackBatchSleep   string `yaml:"spacetrack_batch_sleep,omitempty"`
	SpaceTrackPollInterval string `yaml:"spacetrack_poll_interval,omitempty"`
	SpaceTrackLoginURL     string `yaml:"spacetrack_login_url,omitempty"`
	SpaceTrackQueryTmpl    string `yaml:"spacetrack_query_template,omitempty"`

	// Unified Data Library sync worker (credentials via env, see above).
	UDLEnabled      bool   `yaml:"udl_enabled"`
	UDLBaseURL      string `yaml:"udl_base_url,omitempty"`
	UDLStartDay     string `yaml:"udl_start_day,omitempty"`
	UDLBatchDays    int    `yaml:"udl_batch_days,omitempty"`
	UDLBatchSleep   string `yaml:"udl_batch_sleep,omitempty"`
	UDLPollInterval string `yaml:"udl_poll_interval,omitempty"`
	UDLMaxResults   int    `yaml:"udl_max_results,omitempty"`

	// HTTPTimeout bounds each credentialed source request (default 90s).
	HTTPTimeout string `yaml:"http_timeout,omitempty"`

	// MinFreeDiskGB refuses to start a sync cycle below this free-disk
	// floor (0 = built-in 5 GiB default).
	MinFreeDiskGB float64 `yaml:"min_free_disk_gb,omitempty"`
}

// PoliciesConfig configures the ABAC policy engine.
type PoliciesConfig struct {
	// Enabled activates the ABAC policy engine.  When false (the default) the
	// existing trust-level checks are the sole gate and all policy evaluation is
	// skipped — behaviour is identical to a pre-ABAC deployment.
	Enabled bool `yaml:"enabled"`

	// DefaultEffect is "allow" or "deny".  Applied when no rule matches a
	// request.  Defaults to "deny" when empty.
	DefaultEffect string `yaml:"default_effect,omitempty"`

	// Path is the filesystem path to a YAML policy file.  When set, rules are
	// loaded from the file at startup.  InlineRules (below) are appended after
	// the file rules.
	Path string `yaml:"path,omitempty"`

	// InlineRules are policy rules specified directly in the config file.
	// Useful for simple deployments that do not need a separate policy file.
	// Each entry is stored as a raw YAML node so it can be decoded by the abac
	// package without introducing an import cycle in config.
	InlineRules []map[string]interface{} `yaml:"inline_rules,omitempty"`
}

// FlowsConfig controls the flow orchestration runtime.
type FlowsConfig struct {
	// Enabled enables flow loading and execution.
	Enabled bool `yaml:"enabled"`

	// StoragePath is the directory for installed flow artifacts.
	// Default: {storage.path}/flows
	StoragePath string `yaml:"storage_path"`

	// MaxFlows is the maximum number of concurrently running flows.
	MaxFlows int `yaml:"max_flows"`

	// MaxMemoryPages is the WasmEdge memory limit per flow (in 64KB pages).
	MaxMemoryPages uint32 `yaml:"max_memory_pages"`

	// EditorEnabled serves the SDN runtime editor on the admin interface.
	EditorEnabled bool `yaml:"editor_enabled"`

	// EditorPath is the URL base path for the editor (default: /flow-editor).
	EditorPath string `yaml:"editor_path"`

	// Mounts maps HTTP listener paths to flow modules. Daemon startup only
	// registers lazy handlers; each handler loads the existing compiled WASM
	// artifact on first request. The HTTP handler is pure socket plumbing
	// ($HTQ request frames in, $HTR response frames out) with zero
	// request-level decisions in the host.
	// Preserve an explicitly empty list when saving: omission restores the
	// default mounts on the next Load.
	Mounts []FlowMount `yaml:"mounts"`

	// FirstFireWhenDue runs a timer-served flow's triggers once shortly after
	// it starts, but ONLY when the node's retrieval ledger says its sources are
	// past their debounce window (or have never been retrieved).
	//
	// A cron ticker fires one interval AFTER it starts, so without this a node
	// that boots with a 3 h GP timer publishes nothing for three hours — and a
	// node restarted more often than its interval publishes nothing ever.
	// Firing unconditionally would be the opposite failure (a crash loop
	// becomes a fetch storm), which is why the debounce ledger is the gate.
	// YAML: flows.first_fire_when_due. Default true.
	FirstFireWhenDue bool `yaml:"first_fire_when_due"`

	// Services are timer-served flows (loop C.8a ingest-as-flow): each entry
	// loads a compiled flow bundle whose triggers are cron timers and
	// registers it with the plugin manager's cron scheduler. Which flow runs
	// on which schedule with which node CONFIG is configuration, never Go
	// code.
	// As with Mounts, an empty assignment must survive init/save/reload.
	Services []FlowService `yaml:"services"`
}

// FlowService declares one timer-served flow.
type FlowService struct {
	// ExecutionTimeout bounds one timer run. Empty preserves the runtime defaults.
	ExecutionTimeout string `yaml:"execution_timeout,omitempty"`

	// Source names the proxied source (its SOURCE_ID, served at
	// /api/v1/source/<source>) whose $DSR this timer flow keeps: the flow is
	// provisioned as a data_proxy (stack #2365), refused storage_ingest,
	// allowed storage.write of DSR.fbs only, and its upstream requests carry
	// exactly the module's headers. A service whose flow is also mounted in
	// the source route class is one without saying so.
	Source string `yaml:"source,omitempty"`

	// Flow references the flow module: an installed flow program ID, or a
	// filesystem path to a compiled flow bundle directory (containing
	// runtime.wasm + flow.json) or directly to a .wasm artifact.
	Flow string `yaml:"flow"`

	// MemoryPages caps the instance's linear memory (64KB pages).
	// Default (0): the flows.max_memory_pages global.
	MemoryPages uint32 `yaml:"memory_pages,omitempty"`

	// Config is the node-config block served to the flow's nodes through the
	// builtin plugin.getConfig hostcall (for example fixture URL overrides).
	Config map[string]interface{} `yaml:"config,omitempty"`

	// Intervals overrides trigger intervals by trigger id (Go duration
	// strings, e.g. timer-gp: "6h"). Default: the flow.json trigger
	// defaults.
	//
	// An interval declared here is OPERATOR-PINNED: it outranks a schedule
	// persisted from the dashboard (data/modules/runtime-inputs.json), which
	// otherwise silently outlives every later edit of this file.
	Intervals map[string]string `yaml:"intervals,omitempty"`

	// RetrievalInterval overrides the node's retrieval debounce window for
	// THIS flow service (a Go duration string, e.g. "45s"). Empty (default)
	// keeps sourcemetrics.DefaultDebounceHours.
	//
	// The debounce is host egress policy — the same family as
	// modules.egress_min_interval — and its 3 h default encodes a promise to
	// a publisher: do not ask for the same bytes again inside the window. It
	// keys on the flow's last ATTEMPT, which is exactly right for a lane that
	// pulls one whole published payload per fire.
	//
	// It is exactly WRONG for a PAGED source. A lane that resumes through a
	// large archive by durable mark fetches a DIFFERENT byte range every fire
	// (HTTP 206, offset advancing), so it never re-asks for the same bytes;
	// gating it at 3 h prices one page per three hours. Measured live on
	// host-02 2026-08-26: a 1,565,271,921 B cell-tower export paged at one
	// chunk per 3 h needs ~2 years.
	//
	// Failure backoff is UNCHANGED in kind: consecutive failures still double
	// the window from this base and are still capped at
	// sourcemetrics.MaxDebounceHours, so a lane whose publisher starts
	// refusing still backs off rather than hammering it.
	RetrievalInterval string `yaml:"retrieval_interval,omitempty"`

	// ExclusiveGroup names a group of flow services that never run at the
	// same time: a run (timer, first fire or run-now) waits for the one
	// ahead of it. Empty (default): no group. A small host that boots with
	// several heavy retrievals due runs them one after another instead of
	// all at once (host-01, 7 GB: the three solar-system first pulls together
	// peaked at 2.97 GB, owner A1 2026-10-13).
	ExclusiveGroup string `yaml:"exclusive_group,omitempty"`

	// ReleaseAfterRun tears the flow's WASM instance down after every run and
	// builds a fresh one for the next. Linear memory never shrinks, so a
	// retrieval that once held a large download keeps that high-water mark
	// for the life of the node unless its instance goes. Default false.
	ReleaseAfterRun bool `yaml:"release_after_run,omitempty"`

	// Private marks this timer-served flow as internal/unadvertised: it is
	// omitted from public /api/apps and /api/v1/modules inventories while
	// remaining visible to authenticated admins on /api/v1/modules/runtime.
	Private bool `yaml:"private,omitempty"`
}

// EffectiveRetrievalInterval parses RetrievalInterval. It returns ok=false
// when nothing is configured (the caller keeps the node default), and an
// error when a value is present but unusable — a typo must be visible, never
// silently read as "no override" and never as "no debounce at all".
func (f FlowService) EffectiveRetrievalInterval() (time.Duration, bool, error) {
	raw := strings.TrimSpace(f.RetrievalInterval)
	if raw == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false, fmt.Errorf("flows.services[%q].retrieval_interval %q is not a duration: %w", f.Flow, raw, err)
	}
	if d <= 0 {
		return 0, false, fmt.Errorf("flows.services[%q].retrieval_interval %q must be positive", f.Flow, raw)
	}
	return d, true, nil
}

// FlowMount binds one HTTP listener path to one flow module. Route → module
// mapping is configuration, never Go code.
type FlowMount struct {
	// Path is the HTTP mux pattern the flow owns (e.g. "/api/v1/data/").
	Path string `yaml:"path"`

	// Flow references the flow module: an installed flow program ID, or a
	// filesystem path to a compiled flow bundle directory (containing
	// runtime.wasm) or directly to a .wasm artifact.
	Flow string `yaml:"flow"`

	// Pool is the number of flow instances serving this mount. Requests are
	// serialized per instance (one linear memory each), so the pool size
	// bounds concurrently served requests. Default (<= 0): 4.
	Pool int `yaml:"pool,omitempty"`

	// MemoryPages caps each pooled instance's linear memory (64KB pages).
	// Default (0): the flows.max_memory_pages global.
	MemoryPages uint32 `yaml:"memory_pages,omitempty"`

	// Config is the node-config block served to this mount's flow nodes
	// through the builtin plugin.getConfig hostcall — the SAME generic
	// hostcall flows.services[].config already uses. Configuration, never
	// host code.
	//
	// Without it a MOUNTED flow could not be told anything by the operator,
	// only a timer-served one. That is not a stylistic gap: the cellular
	// aggregate/tile lane reads its store through a node-configured
	// statement (cell_cache_sql), whose compiled-in fallback names the
	// PRE-MIGRATION per-standard blob layout ("SELECT data FROM sds_tbs ...")
	// that a migrated store does not have. Mounted with no way to receive the
	// modern statement, that lane answers empty on a node whose store is
	// full — the exact instant-but-permanently-empty failure the cache hold
	// existed to prevent.
	Config map[string]interface{} `yaml:"config,omitempty"`

	// Private marks this HTTP-mounted flow as internal/unadvertised: it is
	// omitted from /api/v1/openapi.json and /api/v1/docs, and its bundle
	// api.routes[].anonymous flags are ignored (only explicit operator
	// admin.public_paths rules can open a route without admin auth).
	Private bool `yaml:"private,omitempty"`
}

// PublishingConfig controls remote data publishing via the API.
type PublishingConfig struct {
	// Enabled enables the data publish endpoint.
	Enabled bool `yaml:"enabled"`

	// AllowedSchemas restricts which schemas can be published. Empty = all.
	AllowedSchemas []string `yaml:"allowed_schemas"`

	// MaxRecordBytes is the maximum size of a single record (default: 10MB).
	MaxRecordBytes int `yaml:"max_record_bytes"`

	// DefaultQuotaBytes is the per-peer storage quota (default: 100MB).
	DefaultQuotaBytes int64 `yaml:"default_quota_bytes"`

	// MinFreeDiskBytes refuses new HTTP publishes and dataset publications
	// when free disk on the node's storage or Kubo volume falls below this
	// floor (reads stay unaffected; stack #3252). 0 falls back to
	// ingest.min_free_disk_gb if set, else the built-in 5 GiB default.
	MinFreeDiskBytes int64 `yaml:"min_free_disk_bytes,omitempty"`

	// MinTrustLevel is the minimum peer trust level for publishing (default: "standard").
	MinTrustLevel string `yaml:"min_trust_level"`

	// LocalPublishAddr optionally starts a SEPARATE, loopback-only HTTP listener
	// carrying only the publish routes, with no HTTP authentication, for a data
	// pipeline running ON this host (e.g. the constellation OD pipeline writing
	// its fitted OMM/OCM records into this node's own store).
	//
	// This exists because the daemon's single admin/API listener is reverse-proxied
	// to the public internet by nginx, so every public request already arrives at
	// the daemon from 127.0.0.1. Authenticating by client IP on THAT listener would
	// therefore expose writes to the whole internet. A second socket, bound to a
	// loopback address the proxy does not forward to, is the only safe local lane.
	//
	// Hard requirements, enforced at startup by ValidateLoopbackListenAddr:
	//   - must be a literal loopback IP (127.0.0.0/8 or ::1) with a port;
	//     0.0.0.0, ::, a hostname, or a routable IP is a fatal config error;
	//   - the reverse proxy must NEVER be configured to forward to this port.
	//
	// Empty (the default) disables the lane entirely.
	LocalPublishAddr string `yaml:"local_publish_addr"`

	// OpenSchemas are the standards anyone may publish through the single
	// record route, and read by CID, WITHOUT an account on this node: a record
	// that carries its own author signature (a shared scenario) needs a node to
	// hold it, not a node account to vouch for it. Every sessionless open
	// publish shares one node-wide budget: OpenMaxRecordBytes per record,
	// OpenPublishesPerMinute, and the DefaultQuotaBytes quota of the one
	// OpenPublisher identity. Each listed standard's publish and record-read
	// routes are opened in the access gate. Empty (the default) opens nothing.
	OpenSchemas []string `yaml:"open_schemas,omitempty"`
	// RequireValidSignatureSchemas are open-publish standards whose anonymous
	// writes MUST carry a valid cryptographic self-signature (Authorization:
	// SDN-Signed-Self pubkey="<hex>", algorithm="<ml-dsa-65|ml-dsa-87|ed25519>",
	// signature="<hex>") over the canonical request + body digest, or an
	// authenticated node session. Unsigned or invalidly signed anonymous
	// publishes are refused with 401 (#3320).
	RequireValidSignatureSchemas []string `yaml:"require_valid_signature_schemas,omitempty"`
	// OpenMaxRecordBytes caps one open record (default 1 MiB, Kubo's block limit).
	OpenMaxRecordBytes int `yaml:"open_max_record_bytes,omitempty"`
	// OpenPublishesPerMinute is the node-wide rate of open publishes (default 30).
	OpenPublishesPerMinute int `yaml:"open_publishes_per_minute,omitempty"`
	// OpenPublishesPerMinutePerKey caps open publishes per verified signing key
	// (default 15) so one noisy key cannot exhaust the node-wide open budget (#3320).
	OpenPublishesPerMinutePerKey int `yaml:"open_publishes_per_minute_per_key,omitempty"`

	// IPFSSchemas are the standards whose published records this node also
	// puts in its blockstore as CIDv1 raw blocks (the record CID is the block
	// CID; pinned when the node pin policy pins SHARE) and announces to the routing system once, so any IPFS peer
	// or gateway fetches them by CID. Needs admin.ipfs_api_url (the node's own
	// Kubo). Empty (the default) keeps published records in the record store.
	IPFSSchemas []string `yaml:"ipfs_schemas,omitempty"`

	// AutoPublish declares which INGESTED source lanes are republished to the
	// network as dataset publications, without an operator typing a curl.
	//
	// WHY THIS EXISTS (2026-08-04, sdn-rfb-publish-to-consumer-node). A
	// producer node can ingest a batch perfectly and still be invisible: the
	// $RFB SatNOGS batch (5,289 records) landed on host-02 and never reached
	// host-01, because nothing ever fired the publication. The CelesTrak
	// lanes fire it from INSIDE the flow (a publish_request node POSTing the
	// loopback admin route, gated on flow config), which is why they publish
	// and every other ingest lane does not — and that in-flow trigger is the
	// same shape that deadlocked the GP flow for 100 minutes with zero store
	// writes. A lane declared here fires OFF the flow's thread instead: the
	// wasm ingest call returns immediately and the export/pin/announce runs
	// on the host's own queue.
	//
	// This is connector wiring, not application logic. The decision of WHAT
	// is republished is configuration (this list); the mechanism is the same
	// dataset publication the admin route already performs.
	//
	// FAIL-CLOSED: an empty list publishes nothing. Absence of configuration
	// is never permission to republish somebody else's data — which matters
	// most for share-alike sources (SatNOGS DB is CC-BY-SA-4.0).
	AutoPublish []AutoPublishLane `yaml:"auto_publish,omitempty"`

	// Retention bounds what this node keeps of its OWN dataset publications
	// (graph: sdn-publication-hygiene-20260928). A series is one complete
	// publication of a lane (schema, provider, source): the shard, index and
	// DPM of every window plus the shard-group CAR bundles over them. The
	// newest keep_series series of each lane stay pinned and advertised. An
	// older series is SUPERSEDED — unpinned from kubo (its GC then reclaims it
	// under Datastore.StorageMax), no longer advertised, its shard/index/DPM
	// files removed — when a newer series of the same batch scope re-described
	// it, when the store no longer holds its batch, or, for a lane declared
	// snapshot_batches, whenever it is older than the newest keep_series.
	// Pins no advertised series names at all (windows a later publication
	// overwrote) are always released. CAR bundles are kept in kubo only — the
	// staging .car file is removed once kubo has pinned it.
	//
	// Before this existed every publication stayed pinned forever: host-02's
	// kubo held 45 GB against a 10 GB StorageMax.
	//
	// This is the producer side of the subscription retention rule
	// (subscriptions.default_retention, owner 2026-09-04): keep_series 0 is
	// the producer's archive-all and retires nothing. What subscribers keep of
	// what they receive is theirs, and pins of other providers' publications
	// or of the archive plane are never touched.
	Retention PublicationRetentionConfig `yaml:"retention,omitempty"`

	// IPNSPointers publishes, after each successful dataset series of a
	// matching lane, an IPNS record naming the series' current DPM
	// (/ipfs/<manifest CID>) through the Kubo RPC name/publish call. OFF
	// unless configured; each entry names the Kubo key to publish under.
	//
	//   publishing:
	//     ipns_pointers:
	//       - schema: OMM.fbs
	//         source_name: celestrak-gp
	//         key: self
	IPNSPointers []IPNSPointerConfig `yaml:"ipns_pointers,omitempty"`
}

// DefaultPublicationRetentionKeepSeries keeps the current series and the one
// before it, which a consumer still mid-sync may be reading.
const DefaultPublicationRetentionKeepSeries = 2

// PublicationRetentionConfig is publishing.retention.
type PublicationRetentionConfig struct {
	// KeepSeries is how many series per lane stay pinned. 0 keeps every
	// series (archive-all). Default DefaultPublicationRetentionKeepSeries.
	KeepSeries int `yaml:"keep_series"`

	// Lanes override KeepSeries for matching lanes (first match wins).
	Lanes []PublicationRetentionLane `yaml:"lanes,omitempty"`
}

// PublicationRetentionLane overrides retention for one lane. Schema is
// required; ProviderID/SourceName narrow it (empty = any).
type PublicationRetentionLane struct {
	Schema     string `yaml:"schema"`
	ProviderID string `yaml:"provider_id,omitempty"`
	SourceName string `yaml:"source_name,omitempty"`
	KeepSeries int    `yaml:"keep_series"`
	// SnapshotBatches declares each batch of the lane a complete snapshot of
	// it (a CelesTrak GP pull, a daily SatNOGS DB pull, an IQEngine metadata
	// index), so a series older than the newest keep_series is superseded
	// even while the store keeps that batch's records. Never set it on a lane
	// whose batches are PARTS of one dataset (the cellular chunk lane): each
	// part is published once and must stay published.
	SnapshotBatches bool `yaml:"snapshot_batches,omitempty"`
	// MinRecordRatio guards a snapshot lane against a short upstream pull:
	// a batch holding fewer records than this fraction of the newest
	// published series of the lane is refused, nothing is published, and the
	// lane keeps advertising the series it had. 0 (the default) turns the
	// guard off; it applies only with snapshot_batches. Why: on 2026-11-20
	// CelesTrak answered the full-catalog GP pull twice with a body cut at
	// about 3.7 MB (24,973 and 24,929 rows against 32,917 to 32,958 on every
	// run of the two days before), and each short batch replaced the whole
	// catalog the console loads. host-02's GP lanes take 0.95.
	MinRecordRatio float64 `yaml:"min_record_ratio,omitempty"`
	// MinRecords is an absolute floor for a snapshot lane: a batch holding
	// fewer records is refused like a batch under min_record_ratio. The ratio
	// alone measures against the newest published series, so once a short
	// batch WAS published (host-02's 2026-11-20 20:35 UTC batch, 24,929
	// records) it would let the next short one through; the floor does not
	// move. 0 (the default) turns it off; it applies only with
	// snapshot_batches. host-02's GP lanes take 31000 (the full catalog held
	// 32,917 to 32,958 records on 11-18 to 11-20).
	MinRecords int `yaml:"min_records,omitempty"`
	// MaxRecordRatio guards a snapshot lane against a doubled or runaway
	// batch (for example a parser upgrade re-ingesting the same raw payload
	// under new record CIDs into an existing batch_id): a batch holding more
	// records than this multiple of the newest published series of the lane
	// is refused, nothing is published, and the lane keeps advertising the
	// series it had, so min_record_ratio never ratchets up to the doubled
	// count and locks out subsequent healthy batches. Values <= 1 (including
	// 0, the default) turn the ceiling off; it applies only with
	// snapshot_batches. Why: on 2026-12-19 a parser upgrade doubled host-02's
	// GP batch 104a36d4 from 33,058 to 66,114 records, published it, and
	// raised the 0.95 floor to 62,809, refusing healthy 33,071-record batches
	// for over 8 hours (stack #3272). host-02's GP lanes take 1.5.
	MaxRecordRatio float64 `yaml:"max_record_ratio,omitempty"`
}

// SnapshotBoundsFor is the lane's snapshot guard: min_record_ratio when it is
// in (0, 1] (else 0), max_record_ratio when it is > 1 (else 0), and
// min_records when it is positive (else 0), all 0 when the lane is not a
// snapshot lane. First match wins, as in PolicyFor.
func (c PublicationRetentionConfig) SnapshotBoundsFor(schema, providerID, sourceName string) (minRatio, maxRatio float64, minRecords int) {
	for _, lane := range c.Lanes {
		if !PublishingLaneMatches(lane.Schema, lane.ProviderID, lane.SourceName, schema, providerID, sourceName) {
			continue
		}
		if !lane.SnapshotBatches {
			return 0, 0, 0
		}
		if lane.MinRecordRatio > 0 && lane.MinRecordRatio <= 1 {
			minRatio = lane.MinRecordRatio
		}
		if lane.MaxRecordRatio > 1 {
			maxRatio = lane.MaxRecordRatio
		}
		if lane.MinRecords > 0 {
			minRecords = lane.MinRecords
		}
		return minRatio, maxRatio, minRecords
	}
	return 0, 0, 0
}

// PolicyFor resolves one lane's retention: the series count and whether its
// batches are snapshots. Schema matching accepts the standard code ("OMM")
// or the schema file ("OMM.fbs"); provider/source match case-insensitively.
func (c PublicationRetentionConfig) PolicyFor(schema, providerID, sourceName string) (keepSeries int, snapshotBatches bool) {
	for _, lane := range c.Lanes {
		if !PublishingLaneMatches(lane.Schema, lane.ProviderID, lane.SourceName, schema, providerID, sourceName) {
			continue
		}
		return lane.KeepSeries, lane.SnapshotBatches
	}
	return c.KeepSeries, false
}

// IPNSPointerConfig is one publishing.ipns_pointers entry.
type IPNSPointerConfig struct {
	// Schema is required, e.g. "OMM.fbs".
	Schema string `yaml:"schema"`
	// ProviderID / SourceName narrow the lane (empty = any).
	ProviderID string `yaml:"provider_id,omitempty"`
	SourceName string `yaml:"source_name,omitempty"`
	// Key is the Kubo key name to publish under ("self" = the Kubo node's
	// own key). Required.
	Key string `yaml:"key"`
	// Lifetime and TTL are passed to name/publish when set (Kubo's defaults
	// otherwise).
	Lifetime time.Duration `yaml:"lifetime,omitempty"`
	TTL      time.Duration `yaml:"ttl,omitempty"`
	// DelegatedPublishers are Routing V1 HTTP publishers (base URLs such as
	// https://delegated-ipfs.dev). When set, the node reads the record Kubo
	// signed from Kubo's own datastore and PUTs it to each publisher, so the
	// name moves even when Kubo's DHT put outlasts its deadline (host-02,
	// 2026-11-19 to 11-21). The pointer counts as published when one
	// publisher accepts the record. Empty: Kubo's DHT put only.
	DelegatedPublishers []string `yaml:"delegated_publishers,omitempty"`
	// RepublishEvery re-signs and re-sends the current pointer at this
	// interval while no newer series replaces it, so the name stays
	// resolvable through a long upstream outage (DHT nodes drop a record
	// after about 48 hours). 0: only after each series.
	RepublishEvery time.Duration `yaml:"republish_every,omitempty"`
}

// PublishingLaneMatches reports whether a configured (schema, provider,
// source) filter matches a publication lane. The configured schema may be the
// standard code or the schema file; empty provider/source match any.
func PublishingLaneMatches(wantSchema, wantProvider, wantSource, schema, providerID, sourceName string) bool {
	if normalizePublishingSchema(wantSchema) == "" || normalizePublishingSchema(wantSchema) != normalizePublishingSchema(schema) {
		return false
	}
	if want := strings.TrimSpace(wantProvider); want != "" && !strings.EqualFold(want, strings.TrimSpace(providerID)) {
		return false
	}
	if want := strings.TrimSpace(wantSource); want != "" && !strings.EqualFold(want, strings.TrimSpace(sourceName)) {
		return false
	}
	return true
}

func normalizePublishingSchema(schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return ""
	}
	upper := strings.ToUpper(schema)
	return strings.TrimSuffix(upper, ".FBS")
}

// AutoPublishLane is one ingest lane whose batches are republished as dataset
// publications when they land.
//
// Schema is REQUIRED; ProviderID/SourceName are optional narrowing filters
// (empty = any). Batch-scope matching is case-insensitive; source scope
// requires exact provider/source identities. The schema may be written
// either as the standard code ("RFB") or the schema file ("RFB.fbs").
type AutoPublishLane struct {
	// PairedPublication opts this exact source into deferred batches and periodic snapshots.
	PairedPublication bool `yaml:"paired_publication,omitempty"`
	// StopPublicationRetention removes this source only after every retained batch completed.
	RequeuePublicationBatches []string `yaml:"requeue_publication_batches,omitempty"`
	DiscardPublicationBatches []string `yaml:"discard_publication_batches,omitempty"`
	StopPublicationRetention  bool     `yaml:"stop_publication_retention,omitempty"`
	// CatalogExcludeCIDs removes selected CAT records from future snapshots.
	CatalogExcludeCIDs []string `yaml:"catalog_exclude_cids,omitempty"`

	// RetainForPublication durably retains CAT/OCM batches before replacement.
	// It requires exact provider/source identities and store format 4.
	RetainForPublication bool `yaml:"retain_for_publication,omitempty"`
	CatalogObjectLimit   int  `yaml:"catalog_object_limit,omitempty"`
	// CatalogProductSource selects a compact CAT/OCM snapshot for this CAT
	// source. Both sources require retention before their first ingest.
	CatalogProductSource string `yaml:"catalog_product_source,omitempty"`

	// PublishScope selects "batch" (the default) or "source". Source scope
	// requires exact, case-sensitive provider and source names. It publishes
	// all stored batches for that source and catches up once at startup.
	PublishScope string `yaml:"publish_scope,omitempty"`

	// Schema is the SDS schema whose batches publish, e.g. "RFB.fbs".
	Schema string `yaml:"schema"`

	// ProviderID narrows the lane to one provider (the provider_id the
	// ingesting module declared), e.g. "space-data-network-02".
	ProviderID string `yaml:"provider_id,omitempty"`

	// SourceName narrows the lane to one source of that provider, e.g.
	// "satnogs-db".
	SourceName string `yaml:"source_name,omitempty"`

	// MinInterval controls publication frequency. A source rule paired with a
	// batch rule publishes periodic full snapshots (default 24h); batch requests
	// wait through rate limits and recover from committed storage on startup.
	// A single rule retains its original behavior and default interval (5m).
	MinInterval time.Duration `yaml:"min_interval,omitempty"`

	// MaxShardBytes caps ONE published shard in bytes, in addition to the
	// record-count window. Zero uses the node default (64 MiB,
	// api.DefaultDatasetPublicationMaxShardBytes); a negative value publishes
	// unbounded shards, which is only ever right for reproducing a shard that
	// was cut before byte budgets existed.
	//
	// This is the operator surface for the fix in
	// graph/tasks/sdn-sharding-not-length-aware.md: without it a lane of large
	// records produced a "250-record" shard of arbitrary size (250 x 128 MiB =
	// 32 GiB), because buffer length never entered the boundary decision.
	MaxShardBytes int64 `yaml:"max_shard_bytes,omitempty"`

	// Settle waits until a batch has been quiet this long (no further ingest
	// of the same batch) before publishing it. A retrieval flow that streams
	// one large batch into the store in chunks (the asteroid lane: 895,910
	// records in ~16 MiB parts, so the node never holds the whole batch in
	// memory) is published once, complete. Zero publishes on the first ingest
	// of a batch, as before.
	Settle time.Duration `yaml:"settle,omitempty"`
}

// ErrListenAddrNotLoopback marks a listen address that is not loopback-only.
var ErrListenAddrNotLoopback = errors.New("listen address must be a literal loopback IP")

// ValidateLoopbackListenAddr enforces that addr binds to loopback only.
//
// It deliberately requires a LITERAL loopback IP: an empty host ("" / ":5011")
// binds all interfaces, and a hostname such as "localhost" resolves through
// /etc/hosts and DNS, neither of which is a trustworthy security boundary.
func ValidateLoopbackListenAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("%w: address is empty", ErrListenAddrNotLoopback)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: %q is not a host:port address: %v", ErrListenAddrNotLoopback, addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("%w: %q has no port", ErrListenAddrNotLoopback, addr)
	}

	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("%w: %q has no host, which binds every interface", ErrListenAddrNotLoopback, addr)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("%w: %q is a hostname, not a literal IP", ErrListenAddrNotLoopback, host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("%w: %q is not loopback", ErrListenAddrNotLoopback, host)
	}

	return nil
}

// ListenLoopback binds a TCP listener on addr, which MUST be loopback-only.
//
// The address is validated before binding AND the real bound address is asserted
// afterwards, so the socket a caller receives is guaranteed loopback. A listener
// that somehow came up on a routable interface is closed rather than served: for
// an unauthenticated lane the failure mode must be closed, never "listening on
// 0.0.0.0 and hoping the firewall covers it" (ufw is inactive on the prod hosts,
// so the bind IS the boundary).
func ListenLoopback(addr string) (net.Listener, error) {
	if err := ValidateLoopbackListenAddr(addr); err != nil {
		return nil, err
	}

	listener, err := net.Listen("tcp", strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("bind %s: %w", addr, err)
	}

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		listener.Close()
		return nil, fmt.Errorf("%w: bound to %s", ErrListenAddrNotLoopback, listener.Addr())
	}

	return listener, nil
}

// BlockchainConfig holds RPC settings for crypto payment verification.
type BlockchainConfig struct {
	Ethereum ChainRPCConfig `yaml:"ethereum"`
	Solana   ChainRPCConfig `yaml:"solana"`
	Bitcoin  ChainRPCConfig `yaml:"bitcoin"`
}

// ChainRPCConfig holds per-chain RPC endpoint and confirmation threshold.
type ChainRPCConfig struct {
	RPCURL                string `yaml:"rpc_url"`
	RequiredConfirmations uint64 `yaml:"required_confirmations"`
}

// UserEntry maps an HD wallet xpub to a trust level for authentication.
type UserEntry struct {
	// XPub is a standard BIP-32 extended public key (Base58Check, starts with "xpub").
	// Generate with: spacedatanetwork derive-xpub
	XPub string `yaml:"xpub"`

	// SigningPubKeyHex is an optional Ed25519 public key (32 bytes hex).
	// When omitted, the signing key is bound on first wallet login (TOFU).
	SigningPubKeyHex string `yaml:"signing_pubkey_hex,omitempty"`

	// TrustLevel: "untrusted", "limited", "standard", "trusted", "admin".
	TrustLevel string `yaml:"trust_level"`

	// Name is an optional human-readable label.
	Name string `yaml:"name"`

	// EthereumAddress optionally links an external EVM wallet address to this
	// account so surfaces can RECOGNIZE a connected wallet (owner 2026-08-20;
	// intended for local/dev nodes during development). Identification only,
	// never authentication: no session is ever minted from an address claim —
	// signed admission belongs to the external-wallet verification lane.
	EthereumAddress string `yaml:"ethereum_address,omitempty"`
}

// NetworkConfig contains network-related settings.
// Accepted values for NetworkConfig.AcceptPushFrom.
const (
	// AcceptPushFromTrusted stores records only from peers at trust level
	// Trusted or above — the same predicate the dataset-PNM path already
	// uses. NOT Standard: discovery assigns Standard to every peer found
	// through the SDN rendezvous tag, so a Standard gate gates nothing.
	AcceptPushFromTrusted = "trusted"
	// AcceptPushFromAny accepts records from any peer that can open a stream.
	AcceptPushFromAny = "any"
)

type NetworkConfig struct {
	Listen     []string `yaml:"listen"`
	Bootstrap  []string `yaml:"bootstrap"`
	EdgeRelays []string `yaml:"edge_relays"`
	MaxConns   int      `yaml:"max_connections"`

	// AcceptPushFrom controls whose $PNM announcements gossiped on pubsub
	// topics this node stores: "trusted" (default) or "any". A gossiped
	// record that is not a $PNM names no lane and is stored from no one: a
	// node imports only the lanes it subscribes to (internal/node/follow.go,
	// gossipRecordAdmitted).
	//
	// It defaults to trusted because the alternative was the shipped
	// behaviour and it was not safe: the per-record push message (since
	// removed) went from a rate-limit check straight to store.Store, so any peer that could dial this node
	// could inject OMM/CAT/EPM/PNM records, and the node then served them on
	// its ANONYMOUS public data plane unioned across every producer table.
	// The node advertises itself on the public Amino DHT, so reaching it is
	// free. Bootstrap says who we dial; this says whose data we accept.
	//
	// "any" restores open ingest for operators who genuinely want it — a
	// closed lab network, or a node deliberately acting as an open collector.
	AcceptPushFrom string `yaml:"accept_push_from"`

	// EnableRelay controls whether this node RUNS a public circuit-relay v2
	// HOP service — i.e. donates its bandwidth and CPU to relay traffic
	// between arbitrary internet peers.
	//
	// THIS FIELD WAS DECLARED AND NEVER READ until 2026-08-08. host-01's
	// module-delivery sidecar has carried `enable_relay: false` since it was
	// written, and the node ran `libp2p.EnableRelayService()` unconditionally
	// anyway: a live identify against the box returned
	// `/libp2p/circuit/relay/0.2.0/hop`, and it sat at 98.5% CPU of 2 vCPUs
	// with 780 inbound connections from ~700 distinct internet IPs while its
	// actual job — serving encrypted modules to browsers — lost every race for
	// the CPU. An operator-set "false" that the process ignores is worse than
	// no knob at all, because it reads as a decision that was made.
	//
	// This never gates the CLIENT side: a node can always DIAL through someone
	// else's relay (libp2p.EnableRelay) regardless of this setting.
	//
	// DEFAULT IS "auto" (owner rule): a node that AutoNAT reports as publicly
	// reachable relays for others, because those are exactly the nodes able to
	// carry the ones stuck behind corporate firewalls and CGNAT. A node behind
	// NAT never relays. `enable_relay: false` still means never, so the
	// decision host-01 made on 2026-08-08 is preserved verbatim; see RelayMode.
	EnableRelay RelayMode `yaml:"enable_relay"`

	// DHTServer controls whether this node serves the PUBLIC Amino/IPFS
	// Kademlia DHT (dht.ModeAutoServer) instead of using it as a client
	// (dht.ModeClient).
	//
	// Defaults to FALSE. A DHT SERVER answers routing queries for the whole
	// IPFS network, which is an unbounded public workload with no relationship
	// to anything this node is for. It was hardcoded to ModeAutoServer until
	// 2026-08-08 and produced 2105 kad-dht handler warnings in 70 minutes on
	// host-01 alongside the relay load above. Client mode keeps everything the
	// node actually needs — it still QUERIES the DHT and still PROVIDES its own
	// records (module-delivery provider discovery is unaffected) — it simply
	// stops serving strangers' lookups off a 2-vCPU box.
	//
	// "always" is for a node deliberately deployed as public DHT
	// infrastructure and sized for it: it serves even before AutoNAT has
	// reached a verdict.
	// DEFAULT IS "auto" (owner rule: a node must be able to discover AND be
	// discovered through the DHT). Client mode gives only the first half — a
	// client is never added to another peer's routing table and answers
	// nothing, so FindPeer against it fails. Auto serves while AutoNAT reports
	// this node reachable and falls back to client when it does not; an
	// undialable node in a routing table is a dead entry that wastes every
	// query walking through it. `dht_server: false` still means never.
	DHTServer DHTServerMode `yaml:"dht_server"`

	// Announce lists EXTRA multiaddrs this node advertises for itself, on top
	// of what it actually binds. It exists because the browser-reachable
	// address of this node is NOT a libp2p listener: TLS terminates on the
	// node's own :443 HTTPS server, which reverse-proxies /p2p/<peerid>
	// websocket upgrades to the loopback libp2p listener
	// (see newAdminUpgradeRouter). libp2p therefore has no way to discover
	// that `/dns4/<host>/tcp/443/wss` reaches it, and advertised NOTHING a
	// browser on an HTTPS origin could legally dial — only `/ws`, which is
	// mixed content and is dropped client-side before a dial is even attempted.
	//
	// Entries are advertised verbatim (a trailing /p2p/<peerid> is optional and
	// is appended by consumers), so they flow into identify, into delegated
	// routing, and into /api/module-delivery/provider — which is what lets a
	// browser get a dialable address from the CONTRACT instead of from a
	// hardcoded constant in one client library.
	Announce []string `yaml:"announce"`

	MaxMessageSize int `yaml:"max_message_size"` // Maximum message size in bytes (default: 10MB)
	MaxSchemaName  int `yaml:"max_schema_name"`  // Maximum schema name length (default: 256)
	MaxQuerySize   int `yaml:"max_query_size"`   // Maximum query size in bytes (default: 4KB)

	// Rate limiting settings (per peer)
	MaxMessagesPerSecond float64 `yaml:"max_messages_per_second"` // Maximum messages per second per peer (default: 100)
	MaxMessagesPerMinute int     `yaml:"max_messages_per_minute"` // Maximum messages per minute per peer (default: 1000)
	RateLimitBurst       int     `yaml:"rate_limit_burst"`        // Allow burst of messages up to this limit (default: 50)

	// AutoTLS provisions a publicly-trusted certificate for this node's own
	// peer identity so browsers can dial it. See AutoTLSConfig.
	AutoTLS AutoTLSConfig `yaml:"autotls"`

	// Admission governs which connections this node KEEPS when the public
	// swarm floods it. See PeerAdmissionConfig.
	Admission PeerAdmissionConfig `yaml:"admission"`
}

// PeerAdmissionConfig configures the peer admission policy: the trim band the
// libp2p connection manager works in, the headroom reserved below the ceiling
// so pinned and trusted peers can always get in, and the window an inbound
// peer has to prove it speaks an SDN protocol before it becomes a trim
// candidate.
//
// WHY THIS EXISTS (measured on host-01, task sdn-inbound-junk-flood-policy):
// ~1095 distinct IPs refilled inbound connections to the ceiling in ~65
// minutes. That is not abuse — at ~1.11 connections per distinct IP it is
// organic public-IPFS/libp2p DHT churn, which this node inherits because it is
// a kubo fork. Per-IP connection caps free nothing against that shape, and
// raising the ceiling is a treadmill. The fix is to make the connection
// manager keep the RIGHT connections:
//
//	low_water < high_water < max_connections
//
// Before this config existed the node built its connection manager as
// `NewConnManager(1000, network.max_connections)` — a hard-coded low water
// against a configured high water. On a default config that is low == high:
// no band at all, so the node lives permanently AT its watermark. On a node
// configured below 1000 (celestrak.eth runs max_connections: 64) it is
// low > high, and go-libp2p does not validate that — getConnsToClose returns
// early whenever connCount <= lowWater, so the connection manager silently
// never trims anything at all.
type PeerAdmissionConfig struct {
	// Disabled turns the policy off: no reserved headroom, no protection of
	// pinned/trusted peers, no SDN-protocol reputation tagging.
	//
	// Spelled as an opt-OUT on purpose. `Enabled bool` would make the zero
	// value (every programmatically constructed config, every test, every
	// caller that does not go through Default()) silently run with NO
	// admission policy, which is exactly the failure this file is about.
	Disabled bool `yaml:"disabled"`

	// HighWater is the connection count at which the connection manager starts
	// trimming. 0 (default) derives it as max_connections - reserved_headroom.
	// Values above max_connections are clamped: a high water at or above the
	// ceiling is the degenerate configuration described above.
	HighWater int `yaml:"high_water"`

	// LowWater is the count trimming targets. 0 (default) derives it as 75% of
	// the high water, which gives the manager a real band to work in instead of
	// re-trimming on every tick.
	LowWater int `yaml:"low_water"`

	// ReservedHeadroom is how many connection slots are kept free BELOW the
	// ceiling so a pinned peer, a browser /p2p/ upgrade or the module-publish
	// lane can always be admitted while the generic pool is saturated.
	// Default 128, clamped to at most a quarter of max_connections so small
	// nodes stay sane.
	ReservedHeadroom int `yaml:"reserved_headroom"`

	// GracePeriod is how long a newly opened connection is immune from
	// trimming — the window in which an inbound peer may prove it speaks an
	// SDN protocol. Go duration; default 30s.
	GracePeriod string `yaml:"grace_period"`

	// SilencePeriod is how often the connection manager checks whether it is
	// over the high water. Go duration; default 10s.
	SilencePeriod string `yaml:"silence_period"`

	// ProtectTrustLevel is the registry trust level at and above which a peer
	// is PROTECTED from trimming outright. Default "trusted". Config trusted
	// peers, operator pins and configured bootstrap peers are protected
	// regardless of this setting.
	ProtectTrustLevel string `yaml:"protect_trust_level"`
}

// AutoTLSConfig configures libp2p AutoTLS (p2p-forge / libp2p.direct), the
// connector that makes this node BROWSER-DIALABLE without a DNS record, a
// certificate file, or exposing the admin listener.
//
// A browser on an https:// origin cannot open a plain ws:// socket and will not
// accept a pinned self-signed certificate hash, so a node with only
// /tcp + /ws + /quic addresses is unreachable from a web page except through a
// relay. AutoTLS closes that: the forge broker verifies this node is reachable
// at the multiaddrs it claims, solves an ACME DNS-01 challenge on its behalf,
// and Let's Encrypt issues a wildcard certificate for
// `*.<this-node's-peer-id-base36>.libp2p.direct`. The resulting listen address
// shares the existing TCP port, so no new port is opened.
//
// Disabled by default: enabling it publishes this node's IP inside a public DNS
// name and registers with a third-party broker, which is an operator decision.
type AutoTLSConfig struct {
	// Enabled turns the connector on. When true, every plain /ip4|/ip6 + /tcp
	// listen address gains a matching `/tls/sni/*.<domain>/ws` address.
	Enabled bool `yaml:"enabled"`

	// StoragePath is the certmagic storage directory holding the ACME account
	// key and the issued certificate. Defaults to <storage.path>/p2p-forge-certs.
	// It MUST persist across restarts: a wiped directory means a fresh ACME
	// order on every boot, which is how a node ends up rate-limited by the CA.
	StoragePath string `yaml:"storage_path"`

	// DomainSuffix overrides the forge domain (default: libp2p.direct).
	DomainSuffix string `yaml:"domain_suffix"`

	// RegistrationEndpoint overrides the broker (default:
	// https://registration.libp2p.direct).
	RegistrationEndpoint string `yaml:"registration_endpoint"`

	// CAEndpoint overrides the ACME directory (default: Let's Encrypt
	// production). Point it at the staging directory when testing issuance.
	CAEndpoint string `yaml:"ca_endpoint"`

	// RegistrationToken is an optional broker access token (FORGE_ACCESS_TOKEN).
	RegistrationToken string `yaml:"registration_token"`

	// RegistrationDelay delays the first registration attempt (Go duration).
	// Empty means no delay, which is what an operator who explicitly enabled
	// the connector asked for.
	RegistrationDelay string `yaml:"registration_delay"`

	// ShortAddrs controls the SHAPE of the advertised address. Unset means
	// TRUE, and that default is measured, not cosmetic:
	//
	//	short (default): /dns4/<ip-dashed>.<peerid>.libp2p.direct/tcp/<port>/tls/ws
	//	long:            /ip4/<ip>/tcp/<port>/tls/sni/<name>/ws
	//
	// Dialed from the js-libp2p stack sdn-js ships (@libp2p/websockets v8),
	// the LONG form is rejected before a socket is opened — "The dial request
	// has no valid addresses" — while the short form connects (measured
	// 2026-08-06 against a live forge-issued certificate: DIAL_OK in 438 ms,
	// limits null, i.e. direct and non-transient). sdn-js's own
	// isBrowserDialableAddr() also requires a /dns prefix, so the long form
	// would be filtered out of the bootstrap list even if the transport
	// accepted it. A node that advertises only the long form is not
	// browser-dialable, which defeats the entire purpose of the connector.
	//
	// Pointer so "unset" is distinguishable from "explicitly false"; an
	// operator who wants the long form must ask for it.
	ShortAddrs *bool `yaml:"short_addrs"`

	// AllowPrivateAddrs skips the "wait for public reachability" gate and lets
	// private multiaddrs be sent to the broker. TEST ONLY — on a real host it
	// only removes the guard that keeps doomed registrations out of the log.
	AllowPrivateAddrs bool `yaml:"allow_private_addrs"`
}

// GeoIPConfig configures the fail-open GeoLite2-City connector
// (internal/geoip) used to place peers on the status dashboard map.
type GeoIPConfig struct {
	// MMDBPath is the filesystem path to a MaxMind GeoLite2-City .mmdb
	// database. Empty or missing is fine: the connector fail-opens and peers
	// are reported without coordinates. Defaults to <data-dir>/geoip/
	// GeoLite2-City.mmdb.
	MMDBPath string `yaml:"mmdb_path"`
}

// EmbeddingConfig configures the fail-open semantic-search asset surface
// served at /embedding/* for the status dashboard: the quantized sentence-
// embedding model, its tokenizer vocab, and the onnxruntime-web .wasm/.mjs
// runtime artifacts, all same-origin so the dashboard's strict CSP holds.
type EmbeddingConfig struct {
	// AssetsDir is the directory holding the /embedding/* static assets
	// (model.onnx, vocab.txt, ort-wasm-*.wasm/.mjs), staged by
	// deployment/embedding/fetch-model.sh — the same staged-file pattern as
	// the GeoIP mmdb. Empty or missing is fine: the surface 404s and the
	// dashboard fails open to substring search. Defaults to
	// <data-dir>/embedding.
	AssetsDir string `yaml:"assets_dir"`
}

// WalletWasmConfig configures the fail-open same-origin hd-wallet-wasm asset
// surface served at /wallet-wasm/* for the dashboard's wallet sign-in. The
// dashboard's CSP is default-src 'self', so the wallet loader, its runtime ES
// modules and the WASI artifact must all come from this node — never a CDN.
type WalletWasmConfig struct {
	// AssetsDir is the directory holding the /wallet-wasm/* static assets,
	// staged (as a mirror of the hd-wallet-wasm package's dist/ tree) by
	// deployment/wallet-wasm/stage-wallet-wasm.sh — the same staged-file
	// pattern as the GeoIP mmdb and the /embedding/* model. Empty or missing
	// is fine: the surface 404s and the dashboard reports sign-in as
	// unavailable instead of reaching off-origin. Defaults to
	// <data-dir>/wallet-wasm.
	AssetsDir string `yaml:"assets_dir"`

	// UIAssetsDir is the directory holding the /wallet-ui/* static assets: the
	// hd-wallet-ui package's dist tree, which supplies the actual wallet
	// sign-in experience the dashboard mounts IN-PAGE.
	//
	// OWNER LAW 2026-07-27: "we do NOT load anything from a site." The wallet
	// UI must come from this node and nowhere else, so hd-wallet-ui's
	// registered-site client — which opens https://wallet.spacedatanetwork.org
	// — is inadmissible and is not what this serves. Staged alongside
	// AssetsDir by deployment/wallet-wasm/stage-wallet-wasm.sh, at a matching
	// version. Empty or missing is fine: the surface 404s and the dashboard
	// reports sign-in as unavailable. Defaults to <data-dir>/wallet-ui.
	UIAssetsDir string `yaml:"ui_assets_dir"`
}

// StatusConfig configures the public read-only node-status feed
// (internal/status, served at /ws/status).
type StatusConfig struct {
	// AllowedOrigins is the extra cross-origin allowlist for the status
	// WebSocket beyond the always-permitted same-origin and loopback/dev
	// origins. Values are full origins (scheme://host[:port]). The status
	// feed is public read-only telemetry, but a browser handshake still
	// carries the page's Origin, so a central dashboard hosted elsewhere must
	// be listed here to subscribe cross-origin. Operators add their node's
	// public dashboard host(s); the default seeds the primary hosted board.
	AllowedOrigins []string `yaml:"allowed_origins"`
}

// StorageConfig contains storage-related settings.
type StorageConfig struct {
	// RowCacheBytes is the stream engine's shared row-order cache (0: 32 MiB).
	RowCacheBytes uint64 `yaml:"row_cache_bytes,omitempty"`
	Path          string `yaml:"path"`

	// MoveTo is a folder the node moves its data into at the next start,
	// before it opens anything (the dashboard's storage editor; owner
	// 2026-10-07). Path itself does not change: it becomes a link to the new
	// folder, so the keys and everything else kept beside it stay where they
	// are. Empty once the move is done.
	MoveTo string `yaml:"move_to,omitempty"`

	// MaxSize is the disk-quota cap enforced by FlatSQLStore.
	// GarbageCollectToQuota (Task D3). Two forms:
	//   - a percentage of the filesystem holding Path, e.g. "90%" — the
	//     default (DefaultStorageMaxSizePercent) when MaxSize is empty.
	//   - an absolute size, e.g. "10GB", "500MB", "2TB", or a bare integer
	//     byte count. Units are binary (1GB = 1<<30 bytes, matching this
	//     codebase's other byte-size constants, e.g.
	//     DefaultGatewayQueryMaxBytes = 128 << 20); KiB/MiB/GiB/TiB are
	//     accepted as explicit synonyms.
	// Resolve with ResolveMaxSizeBytes (percentages need Statfs against a
	// real path, so resolution is lazy — done at node startup, not here).
	MaxSize string `yaml:"max_size"`

	// GCInterval is a Go duration string (e.g. "1h") controlling how often
	// the periodic storage-quota GC loop runs (node.go's
	// runStorageQuotaGC). Empty resolves to 1h (ResolveGCInterval).
	GCInterval string `yaml:"gc_interval"`

	// KuboGC switches the garbage collection of the node's IPFS repository
	// (stack #1240). Left out or true, the node runs Kubo's periodic
	// collection as `ipfs daemon --enable-gc` does, from the repository's own
	// config: every Datastore.GCPeriod (1h), when the repository is above
	// Datastore.StorageGCWatermark percent (90) of Datastore.StorageMax
	// (10GB), every block that is neither pinned nor part of a publication
	// still in use (a lane's current batch) is removed. false leaves every
	// block in the repository, as the node did through 1.1.21.
	KuboGC *bool `yaml:"kubo_gc,omitempty"`

	// EngineHotWindow bounds the records resident per schema in the in-memory
	// FlatSQL-WASM engine (the query hot window). Older records are evicted
	// from the ENGINE only — stream files, compact metadata, and datasync
	// cursors keep the full history. 0 = built-in default (400K records,
	// sized against the engine's 4 GiB wasm32 ceiling).
	EngineHotWindow int `yaml:"engine_hot_window,omitempty"`

	// EngineGenericHotWindow bounds the records resident per GENERICALLY
	// routed standard — every embedded standard except the two this host
	// decorates and reads at provider scale ($OMM, $TBS). Every standard the
	// node ships is engine-routed (owner directive 2026-08-25), so
	// EngineHotWindow multiplied across 226 standards is not a bound at all
	// against the engine's 4 GiB wasm32 ceiling; a standard that is routed
	// merely because it exists gets this smaller budget until something
	// actually reads it at scale. Eviction is a CACHE bound — stream files,
	// compact metadata and datasync cursors keep the full history either way.
	// 0 = built-in default (10K records). A value larger than EngineHotWindow
	// is HONOURED, not clamped — the store logs a warning at open, because
	// both windows are served from the engine's one 4 GiB ceiling.
	EngineGenericHotWindow int `yaml:"engine_generic_hot_window,omitempty"`

	// AuxiliaryReplayChunkBytes bounds ONE auxiliary-journal replay
	// transaction in BYTES as well as in frames. Without a byte bound a
	// 512-frame chunk is unbounded in size: 512 directory rows and 512
	// multi-megabyte payloads were the same "chunk" (b6c21e87). The bound
	// itself already ships with a built-in default; this is the operator
	// knob for the boxes where the default is the wrong number — a
	// 1-vCPU/2GB ingest box wants it smaller, a fat box replaying a long
	// journal wants it bigger.
	//
	// 0 = built-in default (8 MiB, storage.WithAuxiliaryReplayChunkBytes).
	// A single frame larger than the budget is still applied whole: frames
	// are never split, so no value of this knob can wedge a replay.
	AuxiliaryReplayChunkBytes int64 `yaml:"auxiliary_replay_chunk_bytes,omitempty"`

	// PrivateSchemas names SDS schemas (e.g. "AIS.fbs") stored locally on this
	// node that must never appear on public discovery, catalog, source, index,
	// sandboxed public-query, or libp2p pubsub surfaces. Trusted node flows with
	// explicit storage_query/storage_write grants and authenticated admins can
	// still read and write them.
	PrivateSchemas []string `yaml:"private_schemas,omitempty"`

	// PublicEPMProviders names the providers whose ORGANIZATION $EPM records
	// this node may publish as dataset publications while EPM.fbs is in
	// private_schemas (stack #3271: the organization directory,
	// company-epm-index). Only a dataset publication of such a provider's
	// lane is admitted, and only when every record it selects has
	// ENTITY_TYPE Organization; one User, Node or unknown entity type refuses
	// the whole publication before anything is exported or pinned. Its
	// announcement goes on the PNM topic only: the EPM.fbs pubsub topic, the
	// raw-record, catalog, source, index and query surfaces keep EPM.fbs as
	// private as before. Account, node, peer and signup EPMs are never
	// published by this setting. Empty (the default): no exemption.
	PublicEPMProviders []string `yaml:"public_epm_providers,omitempty"`

	// Remote keeps the chunks of routed record-stream files in an
	// S3-compatible object store (Cloudflare R2) so the local disk holds only
	// a bounded cache of them (stack #3224). Absent: nothing changes.
	Remote *RemoteStorageConfig `yaml:"remote,omitempty"`

	// KuboRemote backs the in-process Kubo blockstore (/blocks/) with an
	// S3-compatible object store (Cloudflare R2) and a bounded local disk
	// cache so Kubo blocks do not exhaust host disk space (stack #3225,
	// #3190). Metadata (/pins, /local, /provider) stays local. Absent:
	// Kubo uses its local flatfs blockstore unchanged.
	KuboRemote *KuboRemoteConfig `yaml:"kubo_remote,omitempty"`
}

// KuboRemoteConfig is storage.kubo_remote (stack #3225, #3190). Credentials
// come only from the node credential store by lane id, never from YAML.
type KuboRemoteConfig struct {
	Endpoint string `yaml:"endpoint"`         // https://<account>.r2.cloudflarestorage.com
	Region   string `yaml:"region,omitempty"` // "auto" (R2) when empty
	Bucket   string `yaml:"bucket"`
	Prefix   string `yaml:"prefix,omitempty"` // key prefix in the bucket (default "kubo")
	// CredentialLane names the node credential store lane holding the access
	// key (username) and secret key (secret).
	CredentialLane string `yaml:"credential_lane"`
	// CacheBytes bounds the local disk block cache under the Kubo repo
	// (default 2 GiB when 0). Evicting from the cache never deletes from R2;
	// only Kubo GC deletes unpinned blocks from R2.
	CacheBytes int64 `yaml:"cache_bytes,omitempty"`
	// Timeout bounds each S3/R2 object request (default 30s).
	Timeout string `yaml:"timeout,omitempty"`
}

func (k *KuboRemoteConfig) validate() error {
	if k == nil {
		return nil
	}
	if strings.TrimSpace(k.Endpoint) == "" || strings.TrimSpace(k.Bucket) == "" {
		return fmt.Errorf("endpoint and bucket are required")
	}
	if u, err := url.Parse(k.Endpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("endpoint must be an http(s) URL")
	}
	if strings.TrimSpace(k.CredentialLane) == "" {
		return fmt.Errorf("credential_lane is required")
	}
	if k.CacheBytes < 0 {
		return fmt.Errorf("cache_bytes must be >= 0")
	}
	if k.Timeout != "" {
		if d, err := time.ParseDuration(k.Timeout); err != nil || d <= 0 {
			return fmt.Errorf("timeout must be a positive duration")
		}
	}
	return nil
}

// RemoteStorageConfig is storage.remote (stack #3224). The local files stay
// authoritative; the object store trails them (write-behind) and gives back
// chunks the local cache dropped. Indexes, WAL and SHM files stay local.
type RemoteStorageConfig struct {
	Endpoint string `yaml:"endpoint"`         // https://<account>.r2.cloudflarestorage.com
	Region   string `yaml:"region,omitempty"` // "auto" (R2) when empty
	Bucket   string `yaml:"bucket"`
	Prefix   string `yaml:"prefix,omitempty"` // this node's key prefix in the bucket
	// CredentialLane names the node credential store lane holding the access
	// key (username) and secret key (secret). Credentials are read from the
	// credential store only, never from a file or this config.
	CredentialLane string `yaml:"credential_lane"`
	// Lanes are store-relative path prefixes (e.g. "fsql5/P/OMM/") whose
	// record-stream files are routed; every other file stays wholly local.
	Lanes                []string `yaml:"lanes"`
	CacheBytes           int64    `yaml:"cache_bytes,omitempty"`            // routed bytes kept local (2 GiB when 0)
	ChunkBytes           uint64   `yaml:"chunk_bytes,omitempty"`            // 8 MiB when 0; a multiple of 64 KiB
	MaxUnreplicatedBytes int64    `yaml:"max_unreplicated_bytes,omitempty"` // health warns past it (1 GiB when 0)
	FetchWait            string   `yaml:"fetch_wait,omitempty"`             // a read waits this long for a chunk (10s)
	UploadEvery          string   `yaml:"upload_every,omitempty"`           // write-behind cadence (2s)
	WriteHold            string   `yaml:"write_hold,omitempty"`             // recently written chunks stay local (10m)
}

func (r *RemoteStorageConfig) validate() error {
	if r == nil {
		return nil
	}
	if strings.TrimSpace(r.Endpoint) == "" || strings.TrimSpace(r.Bucket) == "" {
		return fmt.Errorf("endpoint and bucket are required")
	}
	if u, err := url.Parse(r.Endpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("endpoint must be an http(s) URL")
	}
	if strings.TrimSpace(r.CredentialLane) == "" {
		return fmt.Errorf("credential_lane is required")
	}
	if len(r.Lanes) == 0 {
		return fmt.Errorf("lanes must name at least one store-relative path prefix")
	}
	for _, l := range r.Lanes {
		if l == "" || strings.HasPrefix(l, "/") || strings.Contains(l, "..") {
			return fmt.Errorf("lane %q is not a store-relative path prefix", l)
		}
	}
	if r.ChunkBytes != 0 && r.ChunkBytes%(64<<10) != 0 {
		return fmt.Errorf("chunk_bytes must be a multiple of 64 KiB")
	}
	for name, v := range map[string]string{"fetch_wait": r.FetchWait, "upload_every": r.UploadEvery, "write_hold": r.WriteHold} {
		if v == "" {
			continue
		}
		if d, err := time.ParseDuration(v); err != nil || d <= 0 {
			return fmt.Errorf("%s must be a positive duration", name)
		}
	}
	return nil
}

// publicEPMSchema is the one private schema public_epm_providers can open.
const publicEPMSchema = "EPM.fbs"

// IsPublicEPMProvider reports whether providerID is named in
// storage.public_epm_providers (exact match after trimming).
func (c StorageConfig) IsPublicEPMProvider(providerID string) bool {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return false
	}
	for _, entry := range c.PublicEPMProviders {
		if strings.TrimSpace(entry) == providerID {
			return true
		}
	}
	return false
}

// IsPublicOrganizationEPMLane reports whether a dataset publication of
// schema by providerID is the organization exemption of
// storage.public_epm_providers: EPM.fbs is private on this node and the
// provider is named. The publication must still check that every record is
// an Organization.
func (c StorageConfig) IsPublicOrganizationEPMLane(schema, providerID string) bool {
	return sds.NormalizeSchemaFileName(schema) == publicEPMSchema && c.IsPrivateSchema(publicEPMSchema) && c.IsPublicEPMProvider(providerID)
}

// IsPrivatePublicationLane reports whether dataset publications of schema by
// providerID are private: the schema is in private_schemas and the lane is
// not the organization exemption.
func (c StorageConfig) IsPrivatePublicationLane(schema, providerID string) bool {
	return c.IsPrivateSchema(schema) && !c.IsPublicOrganizationEPMLane(schema, providerID)
}

// IsPrivateSchema reports whether schema (e.g. "AIS" or "AIS.fbs") is marked
// private in storage.private_schemas.
func (c StorageConfig) IsPrivateSchema(schema string) bool {
	target := sds.NormalizeSchemaFileName(schema)
	if target == "" || len(c.PrivateSchemas) == 0 {
		return false
	}
	for _, entry := range c.PrivateSchemas {
		if sds.NormalizeSchemaFileName(entry) == target {
			return true
		}
	}
	return false
}

// DefaultStorageMaxSizePercent is the disk-quota percentage StorageConfig
// resolves to when MaxSize is empty (or explicitly "90%" as Default()
// sets it): 90% of the filesystem holding storage.path.
const DefaultStorageMaxSizePercent = 90

// KuboGCEnabled reports whether the node collects garbage in its IPFS
// repository (storage.kubo_gc): on unless the config says false.
func (c StorageConfig) KuboGCEnabled() bool { return c.KuboGC == nil || *c.KuboGC }

// DefaultStorageGCInterval is the periodic storage-quota GC cadence used
// when storage.gc_interval is empty.
const DefaultStorageGCInterval = time.Hour

// storageMaxSizeSpec is the parsed (but not yet disk-resolved) form of
// StorageConfig.MaxSize.
type storageMaxSizeSpec struct {
	isPercent bool
	percent   float64 // (0, 100]
	bytes     int64   // absolute byte count, only meaningful when !isPercent
}

// resolve turns a parsed spec into an absolute byte cap. A percentage spec
// needs Statfs against a real, ideally-existing path — nearestExistingDir
// walks up to the closest existing ancestor so this still works before
// storage.path itself has been created (e.g. first-run config validation).
func (spec storageMaxSizeSpec) resolve(storagePath string) (int64, error) {
	if !spec.isPercent {
		return spec.bytes, nil
	}
	total, err := diskTotalBytes(nearestExistingDir(storagePath))
	if err != nil {
		return 0, fmt.Errorf("statfs %q: %w", storagePath, err)
	}
	return int64(float64(total) * spec.percent / 100.0), nil
}

// parseStorageMaxSizeSpec validates and parses a storage.max_size string
// WITHOUT touching the filesystem — this is what Config.validate() calls so
// a malformed value (typo'd unit, out-of-range percentage, ...) fails
// config Load() with a clear error instead of surfacing as a confusing
// runtime failure the first time the quota GC loop resolves it.
func parseStorageMaxSizeSpec(spec string) (storageMaxSizeSpec, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		spec = fmt.Sprintf("%d%%", DefaultStorageMaxSizePercent)
	}
	if strings.HasSuffix(spec, "%") {
		pctStr := strings.TrimSpace(strings.TrimSuffix(spec, "%"))
		pct, err := strconv.ParseFloat(pctStr, 64)
		if err != nil {
			return storageMaxSizeSpec{}, fmt.Errorf("invalid percentage %q: %w", spec, err)
		}
		if pct <= 0 || pct > 100 {
			return storageMaxSizeSpec{}, fmt.Errorf("percentage %q out of range (0,100]", spec)
		}
		return storageMaxSizeSpec{isPercent: true, percent: pct}, nil
	}
	b, err := parseByteSize(spec)
	if err != nil {
		return storageMaxSizeSpec{}, err
	}
	if b <= 0 {
		return storageMaxSizeSpec{}, fmt.Errorf("size %q must be positive", spec)
	}
	return storageMaxSizeSpec{bytes: b}, nil
}

// byteSizeUnits maps size-string suffixes to their byte multiplier, binary
// (1024-based) throughout to match this codebase's other byte-size
// constants (e.g. DefaultGatewayQueryMaxBytes = 128 << 20). Longer/more
// specific suffixes are listed first so e.g. "10GB" matches "GB" — not the
// generic trailing "B" — via the first-match-wins scan in parseByteSize.
var byteSizeUnits = []struct {
	suffix string
	mult   int64
}{
	{"TIB", 1 << 40}, {"TB", 1 << 40},
	{"GIB", 1 << 30}, {"GB", 1 << 30},
	{"MIB", 1 << 20}, {"MB", 1 << 20},
	{"KIB", 1 << 10}, {"KB", 1 << 10},
	{"B", 1},
}

// parseByteSize parses an absolute size string ("10GB", "512MiB", "100",
// ...) into a byte count. A bare integer (no unit suffix) is interpreted
// as a byte count directly.
func parseByteSize(spec string) (int64, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, fmt.Errorf("empty size")
	}
	upper := strings.ToUpper(trimmed)
	for _, u := range byteSizeUnits {
		if !strings.HasSuffix(upper, u.suffix) {
			continue
		}
		numPart := strings.TrimSpace(trimmed[:len(trimmed)-len(u.suffix)])
		if numPart == "" {
			continue
		}
		val, err := strconv.ParseFloat(numPart, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid size %q: %w", spec, err)
		}
		if val < 0 {
			return 0, fmt.Errorf("invalid size %q: negative", spec)
		}
		return int64(val * float64(u.mult)), nil
	}
	val, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: no recognized unit suffix (B/KB/MB/GB/TB, optionally KiB/MiB/GiB/TiB) and not a bare byte integer", spec)
	}
	return val, nil
}

// ResolveMaxSizeBytes resolves StorageConfig.MaxSize against the
// filesystem holding storagePath: an absolute size ("10GB") parses
// directly, a percentage ("90%", or the default when MaxSize is empty)
// resolves against Statfs-reported total filesystem capacity. Call at node
// startup (after storage.path exists), not from Config.validate() — that
// only checks syntax (parseStorageMaxSizeSpec), since a percentage cannot
// be resolved without touching the filesystem.
func (c StorageConfig) ResolveMaxSizeBytes(storagePath string) (int64, error) {
	spec, err := parseStorageMaxSizeSpec(c.MaxSize)
	if err != nil {
		return 0, fmt.Errorf("storage.max_size: %w", err)
	}
	bytes, err := spec.resolve(storagePath)
	if err != nil {
		return 0, fmt.Errorf("storage.max_size: %w", err)
	}
	return bytes, nil
}

// resolveGCInterval parses storage.gc_interval as a Go duration string,
// defaulting to DefaultStorageGCInterval when empty.
func resolveGCInterval(spec string) (time.Duration, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return DefaultStorageGCInterval, nil
	}
	d, err := time.ParseDuration(spec)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", spec, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("must be positive, got %q", spec)
	}
	return d, nil
}

// ResolveGCInterval parses StorageConfig.GCInterval, defaulting to
// DefaultStorageGCInterval (1h) when empty.
func (c StorageConfig) ResolveGCInterval() (time.Duration, error) {
	d, err := resolveGCInterval(c.GCInterval)
	if err != nil {
		return 0, fmt.Errorf("storage.gc_interval: %w", err)
	}
	return d, nil
}

// nearestExistingDir walks up from path until it finds a directory that
// exists (bounded to avoid spinning on a pathological input), so Statfs
// can resolve a percentage-of-disk quota even before storage.path itself
// has been created (e.g. first-run config validation).
func nearestExistingDir(path string) string {
	p := path
	for i := 0; i < 64; i++ {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
	return p
}

// SchemaConfig contains schema validation settings.
type SchemaConfig struct {
	Validate bool `yaml:"validate"`
	Strict   bool `yaml:"strict"`
}

// SecurityConfig contains security-related settings.
type SecurityConfig struct {
	// KeyPassword is the password used to encrypt/decrypt the mnemonic at rest.
	// If empty, a machine-derived password is used (hostname + arch + OS via Argon2).
	// Can also be set via SDN_KEY_PASSWORD environment variable.
	KeyPassword string `yaml:"key_password,omitempty"`

	// KeyPasswordFile is SDN_KEY_PASSWORD_FILE recorded in the node's own
	// config: the absolute path of an owner-only file holding the at-rest key
	// password. A process that loads this config behaves exactly as if the
	// variable were exported (an exported SDN_KEY_PASSWORD or
	// SDN_KEY_PASSWORD_FILE still wins), so the daemon, the background
	// service and every CLI command find it with nothing exported.
	//
	// install.sh records here the file it generates for a fresh node whose
	// machine fingerprint is refused (see `spacedatanetwork key
	// fingerprint-check`). That file must be kept for the life of the node and
	// backed up apart from the node's data: the identity cannot be opened
	// without it. Mutually exclusive with key_password.
	KeyPasswordFile string `yaml:"key_password_file,omitempty"`

	// RemovedRequireSignedFeedHeads is security.require_signed_feed_heads,
	// removed in 1.2.0 with the feed heads: read only to name it as
	// ignored when a config still carries it.
	RemovedRequireSignedFeedHeads *bool `yaml:"require_signed_feed_heads,omitempty"`
}

// RemovedKeys names each key of c that 1.2.0 removed and ignores.
func (c *Config) RemovedKeys() []string {
	if c == nil {
		return nil
	}
	var out []string
	if t := c.Peers.RemovedTrustedImport; t != nil {
		out = append(out, "peers.trusted_import")
		if strings.TrimSpace(t.NewLanes) != "" {
			out = append(out, "peers.trusted_import.new_lanes")
		}
		if len(t.Allow) > 0 {
			out = append(out, "peers.trusted_import.allow")
		}
		if len(t.Deny) > 0 {
			out = append(out, "peers.trusted_import.deny")
		}
	}
	if c.Security.RemovedRequireSignedFeedHeads != nil {
		out = append(out, "security.require_signed_feed_heads")
	}
	return out
}

// TorConfig contains local TOR runtime settings.
type TorConfig struct {
	// Enabled starts a local tor daemon and routes outbound HTTP through it.
	Enabled bool `yaml:"enabled"`

	// BinaryPath points to the tor executable (default: "tor" in PATH).
	BinaryPath string `yaml:"binary_path"`

	// DataDir is the base directory for tor state (defaults to <storage-parent>/tor).
	DataDir string `yaml:"data_dir"`

	// SocksAddress is the local SOCKS listener, e.g. "127.0.0.1:9050".
	SocksAddress string `yaml:"socks_address"`

	// StartTimeout controls how long to wait for tor bootstrap/startup.
	StartTimeout string `yaml:"start_timeout"`

	// HiddenServiceEnabled publishes the node website as a v3 onion service.
	HiddenServiceEnabled bool `yaml:"hidden_service_enabled"`

	// HiddenServicePort is the virtual onion service port (80 or 443).
	HiddenServicePort int `yaml:"hidden_service_port"`

	// HiddenServiceTarget overrides local forward target (host:port).
	// If empty, admin.listen_addr is used with loopback host normalization.
	HiddenServiceTarget string `yaml:"hidden_service_target"`

	// BypassLocalAddresses preserves direct localhost access for local-only services.
	BypassLocalAddresses bool `yaml:"bypass_local_addresses"`
}

// PeersConfig contains peer trust registry settings.
type PeersConfig struct {
	// StrictMode only allows connections to/from peers in the trusted registry.
	// When disabled, unknown peers get Standard trust level by default.
	StrictMode bool `yaml:"strict_mode"`

	// RegistryPath is an optional JSON snapshot path for explicit
	// operator-managed peer registry persistence. Production nodes store peer
	// registry state as SDS PRR/PGM records in the node FlatSQL store.
	RegistryPath string `yaml:"registry_path"`

	// TrustedPeers is a list of peer addresses that should be always connected (like IPFS Peering.Peers).
	// These peers will be added to the registry with Trusted level on startup.
	TrustedPeers []string `yaml:"trusted_peers"`

	// EPMDir names a directory of operator-managed signed EPM records
	// (*.epm, size-prefixed FlatBuffers). Each file is signature-verified
	// and its peer id extracted at boot, then loaded into the peer registry
	// — so an enrolled fleet peer's full crypto identity (xpub, key paths,
	// EPM signature) is held from provisioning, even while the peer is
	// offline (owner directive 2026-07-31: "on instantiation, once the keys
	// are generated, you have all the info you need"). Empty disables.
	EPMDir string `yaml:"epm_dir"`

	// EnableDHT enables DHT-based peer discovery.
	EnableDHT bool `yaml:"enable_dht"`

	// EnableMDNS enables mDNS-based local peer discovery.
	EnableMDNS bool `yaml:"enable_mdns"`

	// TrustBasedRateLimiting adjusts rate limits based on peer trust level.
	TrustBasedRateLimiting bool `yaml:"trust_based_rate_limiting"`

	// RemovedTrustedImport is the removed peers.trusted_import, present
	// when a config file still carries it (RemovedTrustedImport).
	RemovedTrustedImport *RemovedTrustedImport `yaml:"trusted_import,omitempty"`
}

// DefaultIPFSAPIURL is the Kubo RPC API endpoint AdminConfig.IPFSAPIURL
// defaults to: the embedded/local Kubo node's RPC address. Pinning-gated
// paths (dataset publication, trusted-PNM materialization, demo payload
// pinning) key off AdminConfig.IPFSAPIURL being non-empty, so defaulting it
// here — rather than to "" — turns pinning on by default. Operators can
// still opt out by setting `ipfs_api_url: ""` explicitly in config.yaml.
const DefaultIPFSAPIURL = "http://127.0.0.1:5001"

// AdminConfig contains admin interface settings.
type AdminConfig struct {
	// Enabled enables the admin web interface.
	Enabled bool `yaml:"enabled"`

	// ListenAddr is the address for the admin interface (default: 127.0.0.1:5001).
	ListenAddr string `yaml:"listen_addr"`

	// HTTPChallengeAddr is the HTTP listener used for ACME HTTP-01 challenges
	// and HTTPS redirects when managed TLS is enabled.
	HTTPChallengeAddr string `yaml:"http_challenge_addr"`

	// RequireAuth requires authentication for the admin interface.
	RequireAuth bool `yaml:"require_auth"`

	// DevAutoAdmin makes every loopback request that carries no session resolve
	// as the node's first Admin user, so a local dev loop needs no wallet
	// ceremony. Honored ONLY when the admin listener is bound to a loopback
	// address; on any other bind the daemon refuses to start rather than ship
	// an open admin surface. Never set this on a deployed node.
	DevAutoAdmin bool `yaml:"dev_auto_admin"`

	// LocalConsole admits a loopback request that carries no session as the
	// node's own root account, so the console the node serves to its own
	// machine needs no sign-in (owner ruling 2026-09-19). Honored ONLY when
	// the admin listener is bound to a loopback address; any proxy header on
	// the request refuses. Leave it off on a node whose console is reached
	// through a reverse proxy on the same box.
	LocalConsole bool `yaml:"local_console"`

	// SessionExpiry is the duration for admin session tokens (default: 24h).
	SessionExpiry string `yaml:"session_expiry"`

	// AuthDBPath is the SQLite file holding operator trust-matrix entries and
	// sessions.
	//
	// OWNER DIRECTIVE 2026-07-27, verbatim: "use the entries in an sqlite
	// database to handle that. Also I think it should probably be in a separate
	// database file that the other standards for safety."
	//
	// This is a real SQLite file (flatsqldrv.OpenStandalone opens
	// sql.Open("sqlite", path)), kept deliberately OUT of the standards /
	// FlatSQL record store. Operator credentials and session state have a
	// different blast radius from network record storage: a rebuilt or corrupt
	// standards store must not be able to lock an operator out of their own
	// node, and a record-store bug must not be able to reach auth rows.
	//
	// Empty means the default, <storage.path>/auth.db — unchanged from before
	// this key existed, so no deployed node's store moves. Set it to relocate
	// the auth database; it must never point inside the standards store.
	AuthDBPath string `yaml:"auth_db_path"`

	// TOTPRequired requires TOTP 2FA for admin login.
	TOTPRequired bool `yaml:"totp_required"`

	// PublicPaths adds to the paths a require_auth node serves without an
	// admin. Everything else is locked (owner order 2026-09-22). The built-in
	// defaults (accessgate.DefaultPublic) cover what SpaceAware, OrbPro, the
	// fleet updater and the dashboard's sign-in use. Entries:
	//   "/ipfs/"                    reads (GET/HEAD) under a prefix
	//   "/api/node/info"            reads of one exact path
	//   "POST /api/auth/challenge"  one method; "GET,POST /x/" several
	PublicPaths []string `yaml:"public_paths"`

	// PublicPathsDeny closes a path the defaults or PublicPaths open, for
	// every method. A denial wins over every other source.
	PublicPathsDeny []string `yaml:"public_paths_deny"`

	// RemoteRequiresSealed refuses admin requests that arrive from another
	// machine by any transport except the signed, encrypted $RPC envelope
	// (POST /api/rpc). Loopback requests (this box's CLI, the desktop app)
	// are unaffected. Nil means true.
	RemoteRequiresSealed *bool `yaml:"remote_requires_sealed"`

	// TLSEnabled enables native HTTPS on the admin/API server.
	TLSEnabled bool `yaml:"tls_enabled"`

	// TLSCertFile is the PEM-encoded certificate chain path.
	TLSCertFile string `yaml:"tls_cert_file"`

	// TLSKeyFile is the PEM-encoded private key path.
	TLSKeyFile string `yaml:"tls_key_file"`

	// TLSMode selects native server TLS behavior: disabled, static, or managed.
	// When empty, the legacy tls_enabled + cert/key fields are backfilled.
	TLSMode string `yaml:"tls_mode"`

	// TLSCacheDir is the writable directory used for bootstrap and ACME TLS state.
	TLSCacheDir string `yaml:"tls_cache_dir"`

	// TLSHosts is the list of explicit hostnames allowed for managed certificate issuance.
	TLSHosts []string `yaml:"tls_hosts"`

	// FrontendPath is the filesystem path to the public-facing frontend directory.
	// This directory is served at "/" as a static file server with SPA fallback.
	// Default: "" (resolved at runtime to a built sdn-js/ui/dist when available,
	// then ~/.spacedatanetwork/frontend/).
	// The fallback directory is created automatically with a default page if it
	// doesn't exist.
	// Override with SDN_FRONTEND_PATH env var or set explicitly in config.
	FrontendPath string `yaml:"frontend_path"`

	// AdminUIPath is the filesystem path to the built isomorphic SDN admin client.
	// When set and valid, it is served at "/admin" instead of the legacy inline admin UI.
	// Override with SDN_ADMIN_UI_PATH env var or set explicitly in config.
	AdminUIPath string `yaml:"admin_ui_path"`

	// HomepageFile is an optional single-file HTML app served at "/" and "/index.html".
	// Deprecated: use frontend_path instead. If frontend_path is set, this is ignored.
	// If empty, the built-in default landing page is served.
	HomepageFile string `yaml:"homepage_file"`

	// WebuiPath is the filesystem path to an IPFS WebUI build directory (webui/build).
	// When set, the IPFS WebUI is served at "/webui".
	// If empty, the admin panel uses the built-in admin UI and /webui is not mounted.
	WebuiPath string `yaml:"webui_path"`

	// IPFSAPIURL is the base URL of an upstream Kubo RPC API endpoint (no path),
	// e.g. "http://127.0.0.1:5001". When set, the admin server reverse-proxies
	// requests to "/api/v0/*" to this endpoint so the React WebUI can talk to IPFS
	// through the authenticated SDN admin server. It also gates record pinning
	// (dataset publication, trusted-PNM materialization, demo payload pinning):
	// those paths are opt-in only when this is non-empty.
	//
	// Defaults to the embedded/local Kubo RPC ("http://127.0.0.1:5001") so
	// pinning is on out of the box — see Default(). Set to an explicit empty
	// string in config.yaml (ipfs_api_url: "") to disable pinning entirely;
	// Load() starts from Default() and overlays the YAML document, so an
	// explicit empty value in the file overrides the default and is
	// preserved, while simply omitting the key keeps the default.
	IPFSAPIURL string `yaml:"ipfs_api_url"`

	// IPFSGatewayURL is the base URL of an upstream Kubo HTTP gateway (no path),
	// e.g. "http://127.0.0.1:8080". When set, the admin server reverse-proxies
	// requests to "/ipfs/*" so the WebUI can fetch IPFS content without needing
	// direct access to the Kubo gateway port.
	IPFSGatewayURL string `yaml:"ipfs_gateway_url"`

	// WalletUIPath is the filesystem path to the hd-wallet-ui dist directory.
	// If empty, the login page loads wallet UI from CDN (unpkg.com/hd-wallet-ui).
	WalletUIPath string `yaml:"wallet_ui_path"`

	// TrustedProxy is the IP address of a trusted reverse proxy. When set,
	// the server will trust X-Forwarded-Proto from this IP for cookie Secure flag.
	// Set to "loopback" to trust any loopback address (127.0.0.0/8, ::1).
	TrustedProxy string `yaml:"trusted_proxy"`
}

// EffectiveTLSMode backfills the new tls_mode setting from legacy config.
func (a AdminConfig) EffectiveTLSMode() string {
	mode := strings.ToLower(strings.TrimSpace(a.TLSMode))
	if mode != "" {
		return mode
	}
	if !a.TLSEnabled {
		return "disabled"
	}
	if strings.TrimSpace(a.TLSCertFile) != "" && strings.TrimSpace(a.TLSKeyFile) != "" {
		return "static"
	}
	return "managed"
}

// SetupConfig contains first-time setup settings.
type SetupConfig struct {
	// TokenExpiry is how long the setup token is valid (default: 10m).
	TokenExpiry string `yaml:"token_expiry"`

	// DataPath is the base path for setup data (default: storage path).
	DataPath string `yaml:"data_path"`
}

// Default returns a default configuration.
func Default() *Config {
	homeDir, _ := os.UserHomeDir()
	dataPath := filepath.Join(homeDir, ".spacedatanetwork", "data")

	return &Config{
		Mode: "full",
		Network: NetworkConfig{
			Listen: []string{
				"/ip4/0.0.0.0/tcp/4001",
				"/ip4/0.0.0.0/tcp/8080/ws",
				"/ip4/0.0.0.0/udp/4001/quic-v1",
				// WEBTRANSPORT SHARES THE QUIC PORT — no second port is
				// opened; go-libp2p's quicreuse multiplexes them on 4001, and
				// a probe against this exact option set announces
				// /udp/4001/quic-v1 and /udp/4001/quic-v1/webtransport
				// together.
				//
				// Without this line the transport was registered and never
				// listened on: hostTransportOptions has included
				// webtransport.New since it was written, no config anywhere
				// declared an address for it, and so no SDN node has ever
				// offered a browser the webtransport path. A browser's only
				// unrelayed routes to a node are this and webrtc-direct
				// below; sdn-js dials both, and
				// sdn-js/e2e/browser-direct-interop.spec.ts proves a real
				// browser completes a request over each.
				"/ip4/0.0.0.0/udp/4001/quic-v1/webtransport",
				"/ip4/0.0.0.0/udp/4003/webrtc-direct",
			},
			Bootstrap:      bootstrap.DefaultBootstrapAddresses(),
			EdgeRelays:     []string{},
			MaxConns:       1000,
			AcceptPushFrom: AcceptPushFromTrusted,
			// RELAY: auto — a node AutoNAT reports as publicly reachable
			// relays for peers that cannot be dialled, which is the owner
			// rule and the only way firewalled nodes get carried. It is
			// conditional and bounded, unlike the 2026-08-08 behaviour that
			// pinned host-01 at 98.5% CPU: see RelayMode and
			// node/relay_service.go.
			//
			// DHT SERVER stays opt-in. Serving the public IPFS DHT is an
			// unbounded workload unrelated to anything this node is for, and
			// it was the other half of that same incident.
			EnableRelay: RelayModeAuto,
			// Auto: serve the DHT while publicly reachable, so this node
			// can be FOUND and not only find others.
			DHTServer:      DHTServerModeAuto,
			Announce:       []string{},
			MaxMessageSize: 10 * 1024 * 1024, // 10MB default
			MaxSchemaName:  256,              // 256 bytes max schema name
			MaxQuerySize:   4 * 1024,         // 4KB max query size

			MaxMessagesPerSecond: 100,  // 100 messages per second per peer
			MaxMessagesPerMinute: 1000, // 1000 messages per minute per peer
			RateLimitBurst:       50,   // Allow burst of 50 messages

			// Admission: the zero value is already the intended policy (see
			// PeerAdmissionConfig — every field derives its default), so this
			// only spells out the two numbers an operator is most likely to
			// want to see written down.
			Admission: PeerAdmissionConfig{
				ReservedHeadroom: 128,
				GracePeriod:      "30s",
			},
		},
		Storage: StorageConfig{
			Path: dataPath,
			// 90% of the filesystem holding Path (DefaultStorageMaxSizePercent) —
			// an explicit "10GB"-style absolute size still works (back-compat).
			MaxSize:    fmt.Sprintf("%d%%", DefaultStorageMaxSizePercent),
			GCInterval: "1h",
		},
		GeoIP: GeoIPConfig{
			MMDBPath: filepath.Join(dataPath, "geoip", "GeoLite2-City.mmdb"),
		},
		Embedding: EmbeddingConfig{
			AssetsDir: filepath.Join(dataPath, "embedding"),
		},
		WalletWasm: WalletWasmConfig{
			AssetsDir:   filepath.Join(dataPath, "wallet-wasm"),
			UIAssetsDir: filepath.Join(dataPath, "wallet-ui"),
		},
		Status: StatusConfig{
			AllowedOrigins: []string{"https://sdn.spaceaware.io"},
		},
		// Default ON: owner ruling 2026-08-09 is that the publisher pushes a
		// signal and ALL installs upgrade in place. See UpdateConfig for the
		// gates that make a default-on push lane safe.
		Update: UpdateConfig{Enabled: true, RolloutWindowSeconds: 1800, PublishStatus: true},
		Schemas: SchemaConfig{
			Validate: true,
			Strict:   true,
		},
		Security: SecurityConfig{},
		Tor: TorConfig{
			Enabled:              false,
			BinaryPath:           "tor",
			DataDir:              "",
			SocksAddress:         "127.0.0.1:9050",
			StartTimeout:         "30s",
			HiddenServiceEnabled: false,
			HiddenServicePort:    0, // auto: 80 (HTTP) or 443 (HTTPS)
			HiddenServiceTarget:  "",
			BypassLocalAddresses: true,
		},
		Peers: PeersConfig{
			StrictMode:             false, // Allow unknown peers by default
			RegistryPath:           "",    // Use default path
			TrustedPeers:           []string{},
			EnableDHT:              true,
			EnableMDNS:             true,
			TrustBasedRateLimiting: true,
		},
		Lanes: LanesConfig{NamedOnly: DefaultNamedOnlyLanes()},
		Admin: AdminConfig{
			Enabled:           true,
			ListenAddr:        "127.0.0.1:5001",
			HTTPChallengeAddr: "127.0.0.1:5080",
			RequireAuth:       true, // Require authentication by default
			SessionExpiry:     "24h",
			TOTPRequired:      false,
			TLSEnabled:        false,
			TLSCertFile:       "",
			TLSKeyFile:        "",
			TLSMode:           "",
			TLSCacheDir:       filepath.Join(dataPath, "tls"),
			TLSHosts:          nil,
			FrontendPath:      "",
			AdminUIPath:       "",
			HomepageFile:      "",
			WebuiPath:         "",
			IPFSAPIURL:        DefaultIPFSAPIURL,
			WalletUIPath:      "",
		},
		Users: []UserEntry{},
		Setup: SetupConfig{
			TokenExpiry: "10m",
			DataPath:    "", // Use storage path by default
		},
		Blockchain: BlockchainConfig{
			Ethereum: ChainRPCConfig{RequiredConfirmations: 12},
			Solana:   ChainRPCConfig{RequiredConfirmations: 1},
			Bitcoin:  ChainRPCConfig{RequiredConfirmations: 6},
		},
		Publishing: PublishingConfig{
			Enabled:           true,
			AllowedSchemas:    []string{},
			MaxRecordBytes:    10 * 1024 * 1024,  // 10MB
			DefaultQuotaBytes: 100 * 1024 * 1024, // 100MB
			MinTrustLevel:     "standard",
			Retention: PublicationRetentionConfig{
				KeepSeries: DefaultPublicationRetentionKeepSeries,
			},
		},
		Subscriptions: SubscriptionsConfig{
			// Owner 2026-10-06: "the OMM is multiple, only CAT is
			// replaced". Every standard keeps every pull unless it has a
			// default of its own (CAT: replace-current, built in).
			DefaultRetention: SubscriptionRetentionKeepAll,
		},
		AssetPins: AssetPinConfig{
			Enabled:          false,
			Issuer:           "https://token.actions.githubusercontent.com",
			Audience:         "sdn-asset-models",
			Repository:       "DigitalArsenal/asset-models",
			Ref:              "refs/heads/main",
			PinWorkflow:      "DigitalArsenal/asset-models/.github/workflows/asset-loop.yml@refs/heads/main",
			DecisionWorkflow: "DigitalArsenal/asset-models/.github/workflows/review-decision.yml@refs/heads/main",
			GatewayURL:       "https://sdn.spaceaware.io/ipfs",
			KuboRepoPath:     "/mnt/volume_nyc3_01/ipfs",
		},
		Flows: FlowsConfig{
			Enabled:        true,
			StoragePath:    filepath.Join(dataPath, "flows"),
			MaxFlows:       50,
			MaxMemoryPages: 1024, // 64MB per flow
			EditorEnabled:  false,
			EditorPath:     "/flow-editor",
			// Ingest flows should serve data on the day they are installed,
			// not one full interval later; the debounce ledger keeps that
			// honest. See FirstFireWhenDue.
			FirstFireWhenDue: true,
			// The public /api/v1/data/* record-retrieval surface is served by
			// the data-retrieval FLOW module (loop C.4 cutover): all routing,
			// param parsing, profile resolution, format selection and
			// ETag/304 logic live inside the wasm flow. Exact-match native
			// routes (health, summary, datasync scan/stream/query, records/)
			// still take mux precedence over this subtree mount. The flow
			// reference is the installed flow program ID (delivered via SDN
			// module delivery); the route is registered at startup and returns
			// 503 until the artifact is installed.
			Mounts: []FlowMount{
				{
					Path:        "/api/v1/data/",
					Flow:        DataRetrievalFlowID,
					Pool:        4,
					MemoryPages: 8192, // 512MB per instance: bulk streams + JSON encode live in flow memory
				},
			},
			// CelesTrak retrieval, as flows. Every decision — which URL, how to
			// parse it, what provenance to stamp, which reconcile mode — lives
			// in the wasm nodes; the host contributes the timer, the HTTP
			// egress hook and guarded persistence. There is deliberately NO Go
			// CelesTrak fetcher: the ingest runner carries credentialed sources
			// (Space-Track, UDL) only, and cmd's
			// TestIngestCommandHasNoDirectCelesTrakSourceFlags keeps it that way.
			//
			// Declaring a service here is not the same as running it:
			// LoadFlowServices SKIPS any flow whose bundle is not installed in
			// flows.storage_path, so a node pulls from CelesTrak only after an
			// operator deliberately installs the bundle. Intervals are the
			// flow.json defaults (GP 3 h, SATCAT 24 h, space weather 3 h) — the
			// 3 h GP cadence IS the CelesTrak fetch-policy debounce window.
			//
			// MEMORY: a retrieval flow holds the whole fetched payload, its
			// base64 hostcall envelope, every normalized record stream and the
			// raw archive copy in ONE linear memory. The real CelesTrak GP full
			// catalog is ~4.75 MB of CSV that normalizes into ~13k OMM plus
			// ~13k MPE records, and the 64 MB global default trapped it on
			// host-01 with "Memory grow page failed -- exceeded limit page
			// size: 1024" AFTER a successful 200/4,750,985-byte fetch: the pull
			// reported a clean run and stored nothing. These ceilings are not
			// reservations — WasmEdge grows on demand — so sizing them for the
			// real catalog costs an idle node nothing.
			Services: []FlowService{
				{Flow: CelesTrakGPIngestFlowID, MemoryPages: 8192},
				{Flow: CelesTrakSatcatIngestFlowID, MemoryPages: 8192},
				{Flow: CelesTrakSpaceWeatherIngestFlowID, MemoryPages: 2048},
			},
		},
	}
}

// Program IDs of the CelesTrak retrieval flow bundles
// (space-data-network-modules flows/celestrak-ingest). GP yields OMM + MPE,
// SATCAT yields CAT (both the legacy fixed-width and the CSV snapshot), and
// SPW yields space weather.
const (
	CelesTrakGPIngestFlowID           = "com.digitalarsenal.flows.celestrak-gp-ingest"
	CelesTrakSatcatIngestFlowID       = "com.digitalarsenal.flows.celestrak-satcat-ingest"
	CelesTrakSpaceWeatherIngestFlowID = "com.digitalarsenal.flows.celestrak-spw-ingest"
)

// DataRetrievalFlowID is the program ID of the flow bundle serving
// /api/v1/data/* (space-data-network-modules flows/data-retrieval).
const DataRetrievalFlowID = "com.digitalarsenal.flows.data-retrieval"

// DefaultPath returns the default configuration file path.
func DefaultPath() string {
	homeDir, _ := os.UserHomeDir()
	return filepath.Join(homeDir, ".spacedatanetwork", "config.yaml")
}

// DefaultFrontendPath returns the standard frontend directory path.
func DefaultFrontendPath() string {
	homeDir, _ := os.UserHomeDir()
	return filepath.Join(homeDir, ".spacedatanetwork", "frontend")
}

// DefaultAdminUIPath returns the standard admin UI directory path.
func DefaultAdminUIPath() string {
	homeDir, _ := os.UserHomeDir()
	return filepath.Join(homeDir, ".spacedatanetwork", "admin-ui")
}

// Load loads the configuration from a file.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath()
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Return default config if file doesn't exist
			cfg := Default()
			if verr := cfg.validate(); verr != nil {
				return nil, verr
			}
			return cfg, nil
		}
		return nil, err
	}

	cfg := Default()
	defaultStoragePath := cfg.Storage.Path
	defaultFlowsPath := cfg.Flows.StoragePath
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	cfg.SourcePath = path
	// flows.storage_path defaults are derived from the HOME data dir at
	// construction time, so a config that moves storage.path without an
	// explicit flows.storage_path silently kept reading/installing flow
	// bundles under ~/.spacedatanetwork/data/flows — a node would then serve
	// a stale artifact forever while operators updated the store-relative
	// dir (this shipped a July flow on a node whose installed bundle was
	// current: dev 2026-08-29; same class as
	// sdn-data-retrieval-flow-not-installed). When the operator moved the
	// store but left flows.storage_path at its default, the flows dir moves
	// with the store.
	if cfg.Flows.StoragePath == defaultFlowsPath && cfg.Storage.Path != defaultStoragePath {
		cfg.Flows.StoragePath = filepath.Join(cfg.Storage.Path, "flows")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// validate performs configuration checks that cannot be expressed as struct
// tags, and that must fail the load rather than silently start the server
// with a security-relevant misconfiguration. It runs unconditionally at the
// end of Load, on both the default config and a config file that was
// successfully parsed.
func (c *Config) validate() error {
	if err := c.Security.validateKeyPasswordSource(); err != nil {
		return err
	}
	switch c.Subscriptions.EffectiveDefaultRetention() {
	case SubscriptionRetentionReplaceCurrent, SubscriptionRetentionKeepAll, SubscriptionRetentionArchiveAll:
	default:
		return fmt.Errorf("subscriptions.default_retention must be keep-all, replace-current or archive-all")
	}
	if c.Publishing.Retention.KeepSeries < 0 {
		return fmt.Errorf("publishing.retention.keep_series must not be negative (0 keeps every series)")
	}
	for i, lane := range c.Publishing.Retention.Lanes {
		if strings.TrimSpace(lane.Schema) == "" {
			return fmt.Errorf("publishing.retention.lanes[%d].schema is required", i)
		}
		if lane.KeepSeries < 0 {
			return fmt.Errorf("publishing.retention.lanes[%d].keep_series must not be negative", i)
		}
	}
	if err := c.validatePublicationSources(); err != nil {
		return err
	}
	for i, pointer := range c.Publishing.IPNSPointers {
		if strings.TrimSpace(pointer.Schema) == "" {
			return fmt.Errorf("publishing.ipns_pointers[%d].schema is required", i)
		}
		if strings.TrimSpace(pointer.Key) == "" {
			return fmt.Errorf("publishing.ipns_pointers[%d].key is required (e.g. self)", i)
		}
		if pointer.Lifetime < 0 || pointer.TTL < 0 {
			return fmt.Errorf("publishing.ipns_pointers[%d] lifetime/ttl must not be negative", i)
		}
		if pointer.RepublishEvery < 0 {
			return fmt.Errorf("publishing.ipns_pointers[%d].republish_every must not be negative", i)
		}
		if pointer.RepublishEvery > 0 && pointer.Lifetime > 0 && pointer.RepublishEvery >= pointer.Lifetime {
			return fmt.Errorf("publishing.ipns_pointers[%d].republish_every (%s) must be shorter than lifetime (%s)", i, pointer.RepublishEvery, pointer.Lifetime)
		}
		for j, publisher := range pointer.DelegatedPublishers {
			u, err := url.Parse(strings.TrimSpace(publisher))
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("publishing.ipns_pointers[%d].delegated_publishers[%d] %q must be an http(s) base URL", i, j, publisher)
			}
		}
	}
	if c.AssetPins.MaxUploadBytes < 0 {
		return fmt.Errorf("asset_pins.max_upload_bytes must not be negative")
	}
	if c.AssetPins.MinFreeBytes < 0 {
		return fmt.Errorf("asset_pins.min_free_bytes must not be negative")
	}
	if c.AssetPins.RetentionInterval < 0 {
		return fmt.Errorf("asset_pins.retention_interval must not be negative")
	}
	if c.AssetPins.Enabled {
		required := []struct {
			path  string
			value string
		}{
			{path: "asset_pins.issuer", value: c.AssetPins.Issuer},
			{path: "asset_pins.audience", value: c.AssetPins.Audience},
			{path: "asset_pins.repository", value: c.AssetPins.Repository},
			{path: "asset_pins.ref", value: c.AssetPins.Ref},
			{path: "asset_pins.pin_workflow", value: c.AssetPins.PinWorkflow},
			{path: "asset_pins.decision_workflow", value: c.AssetPins.DecisionWorkflow},
			{path: "asset_pins.gateway_url", value: c.AssetPins.GatewayURL},
			{path: "asset_pins.kubo_repo_path", value: c.AssetPins.KuboRepoPath},
		}
		for _, field := range required {
			if strings.TrimSpace(field.value) == "" {
				return fmt.Errorf("%s is required when asset_pins.enabled is true", field.path)
			}
		}
	}
	if strings.TrimSpace(c.AssetPins.GatewayURL) != "" {
		gatewayURL, err := url.Parse(c.AssetPins.GatewayURL)
		if err != nil || !strings.EqualFold(gatewayURL.Scheme, "https") || gatewayURL.Hostname() == "" {
			return fmt.Errorf("asset_pins.gateway_url must be an absolute HTTPS URL")
		}
	}
	for _, mount := range c.Flows.Mounts {
		if !strings.HasPrefix(mount.Path, "/api/") {
			return fmt.Errorf(
				"flows.mounts: path %q must begin with \"/api/\" — the admin auth wall (cmd/spacedatanetwork/main.go's isAPIOrPlugin check) only evaluates a mounted flow's declared anonymous route policy for paths under /api/; a mount outside that prefix would be served without the wall ever enforcing auth for it",
				mount.Path,
			)
		}
	}
	// Syntax-only checks (Task D3): percentage resolution needs Statfs
	// against a real path, so full ResolveMaxSizeBytes stays lazy (node
	// startup) — but a malformed spec should fail Load() immediately
	// rather than surface as a confusing runtime error later.
	if _, err := parseStorageMaxSizeSpec(c.Storage.MaxSize); err != nil {
		return fmt.Errorf("storage.max_size: %w", err)
	}
	if _, err := resolveGCInterval(c.Storage.GCInterval); err != nil {
		return fmt.Errorf("storage.gc_interval: %w", err)
	}
	if err := c.Storage.Remote.validate(); err != nil {
		return fmt.Errorf("storage.remote: %w", err)
	}
	if err := c.Storage.KuboRemote.validate(); err != nil {
		return fmt.Errorf("storage.kubo_remote: %w", err)
	}
	return nil
}

// Save saves the configuration to a file.
func Save(path string, cfg *Config) error {
	if path == "" {
		path = DefaultPath()
	}

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0600)
}

// RemoteAdminRequiresSealed reports admin.remote_requires_sealed, default true.
func (a AdminConfig) RemoteAdminRequiresSealed() bool {
	return a.RemoteRequiresSealed == nil || *a.RemoteRequiresSealed
}
