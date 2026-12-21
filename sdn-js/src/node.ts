/**
 * SDN Node - Main P2P node implementation for browsers
 */

import { createLibp2p, Libp2p } from "libp2p";
import { serviceCapabilities, type Stream } from "@libp2p/interface";
import { webSockets } from "@libp2p/websockets";
import { webTransport } from "@libp2p/webtransport";
import { webRTC, webRTCDirect } from "@libp2p/webrtc";
import { circuitRelayTransport } from "@libp2p/circuit-relay-v2";
import { bootstrap } from "@libp2p/bootstrap";
import { identify } from "@libp2p/identify";
import { ping } from "@libp2p/ping";
import { gossipsub, GossipSub } from "@libp2p/gossipsub";
import { noise } from "@libp2p/noise";
import { yamux } from "@libp2p/yamux";
import { kadDHT } from "@libp2p/kad-dht";
import { multiaddr } from "@multiformats/multiaddr";
import { CID } from "multiformats/cid";
import { peerIdFromString } from "@libp2p/peer-id";
import { isUint8ArrayList, Uint8ArrayList } from "uint8arraylist";

import { privateKeyFromProtobuf } from "@libp2p/crypto/keys";

import type { StoredRecord, QueryFilter } from "./storage";
import {
  FlatSQLEngineRecordStore,
  type EnginePublishedShardIngestOptions,
  type EngineSyncChunkIngestOptions,
  type EngineSyncIngestResult,
} from "./engine-record-store";
import {
  syncFlatSqlSchemaIntoStore,
  type FlatSqlSchemaSyncOptions,
  type FlatSqlSchemaSyncSummary,
} from "./datasync-session";
import type {
  EngineEpochQueryProfilesConfig,
  EngineEpochQueryRequest,
} from "./epoch-query-sql";
import type { LocalFlatSqlSchema } from "./local-flatsql";
import { getBootstrapRelays, EdgeDiscovery } from "./edge-discovery";
import {
  resolveConnectionMonitorInit,
  type SdnConnectionMonitorConfig,
} from "./connection-monitor-policy";
import {
  findSDNAdvertisementPeers,
  provideSDNAdvertisementFlag,
  type DiscoveredSDNAdvertisementPeer,
  type FindSDNAdvertisementPeersOptions,
  type ProvideSDNAdvertisementFlagOptions,
} from "./sdn-advertisement-discovery";
import { SchemaName, SUPPORTED_SCHEMAS } from "./schemas";
import { initHDWallet } from "./crypto/hd-wallet";
import type { DerivedIdentity } from "./crypto/types";
import {
  requestEncryptedModuleBundle,
  requestModuleGrant,
  type DiscoveredProvider,
  type ModuleDeliveryEvent,
  type ModuleDeliveryObserver,
  type ModuleGrantRequestOptions,
  type ModuleGrantResult,
  type ModuleDeliveryTransport,
  type EncryptedModuleBundleResult,
  MODULE_DELIVERY_PROTOCOL_ID,
} from "./module-delivery";
import {
  requestFlatSqlSyncChunk,
  requestFlatSqlRecordsByCid,
  requestFlatSqlSyncManifest,
  requestFlatSqlPublishedShard,
  type FlatSqlPublishedShard,
  type FlatSqlSyncChunk,
  type FlatSqlSyncManifest,
  type FlatSqlSyncQuery,
} from "./flatsql-sync";

const TOPIC_PREFIX = "/spacedatanetwork/sds/";
/**
 * Key namespace for raw (binary) subscriptions inside the shared subscription
 * map, so subscribe() and subscribeRaw() on the same schema never evict each
 * other while stop() still cancels both.
 */
const RAW_SUBSCRIPTION_PREFIX = "raw:";

/** A size-prefixed FlatBuffer frame: u32 little-endian length + a root with a file identifier. */
function assertSizePrefixedFrame(frame: Uint8Array): void {
  if (!(frame instanceof Uint8Array) || frame.byteLength < 12) {
    throw new Error("publish takes one size-prefixed SDS FlatBuffer frame");
  }
  const length = new DataView(frame.buffer, frame.byteOffset, 4).getUint32(0, true);
  if (length + 4 !== frame.byteLength) {
    throw new Error(`publish frame declares ${length} bytes, carries ${frame.byteLength - 4}`);
  }
}
type Libp2pCreateOptions = NonNullable<Parameters<typeof createLibp2p>[0]>;
export const LEGACY_ID_EXCHANGE_PROTOCOL =
  "/space-data-network/id-exchange/1.0.0";
// Public IPFS bootstrap peers + SDN relay can be combined for browser interop.
export const IPFS_BOOTSTRAP_PEERS = [
  "/dnsaddr/bootstrap.libp2p.io/p2p/QmNnooDu7bfjPFoTZYxMNLWUQJyrVwtbZg5gBMjTezGAJN",
  "/dnsaddr/bootstrap.libp2p.io/p2p/QmbLHAnMoJPWSCR5Zhtx6BHJX9KiKNN6tpvbUcqanj75Nb",
  "/dnsaddr/bootstrap.libp2p.io/p2p/QmZa1sAxajnQjVM8WjWXoMbmPd7NsWhfKsPkErzpm9wGkp",
  "/dnsaddr/bootstrap.libp2p.io/p2p/QmQCU2EcMqAqQPR2i9bChDtGNJchTbq5TbXJJ16u19uLTa",
  "/dnsaddr/bootstrap.libp2p.io/p2p/QmcZf59bWwK5XFi76CZX8cbJ4BhTzzA3gU1ZjYZcYW3dwt",
] as const;

function identifyCapabilityOnly() {
  return () => ({
    [serviceCapabilities]: ["@libp2p/identify"],
    [Symbol.toStringTag]: "sdn-js-identify-capability",
  });
}

/**
 * The Kad-DHT is OPT-IN, and it is opt-in because leaving it on WEDGES a
 * browser renderer permanently.
 *
 * MEASURED 2026-08-07 (trace, not inference — `disabled-by-default-v8.cpu_profiler`
 * over a wedged renderer, which keeps sampling because the browser process
 * records it):
 *
 *   - `rf-emitter-coverage-sdn` under a `/private/<uuid>/` link-key page and
 *     the LIVE `spaceaware.io/beta` both stop answering ~11.5-12.4 s after
 *     load, permanently: `evaluate(() => Date.now())` times out in the shell
 *     AND the bucket frame, screenshots time out, tile fetches stop mid-stream.
 *   - the renderer main thread's samples at that point are ~1/3 each in
 *     `QueryManager.run` (`@libp2p/kad-dht`), `mergeSources` (`it-merge`) and
 *     `EventTarget.dispatchEvent`, with idle collapsing from ~93% to ~3%.
 *   - removing ONLY `services.dht` from this config (byte-level A/B on one box,
 *     same build, same page) leaves both surfaces interactive for the full
 *     60 s / 50 s window.
 *
 * WHY it never recovers: a browser DHT client walks the query frontier without
 * ever awaiting real I/O — every candidate peer returned by a server's routing
 * table is rejected by `connectionManager.isDialable()` (a browser cannot dial
 * tcp/quic), so the expansion runs entirely in MICROTASKS. A microtask loop
 * starves the task queue, which means timers never fire, which means the DHT's
 * own `DEFAULT_QUERY_TIMEOUT` / `AbortSignal.timeout` NEVER fires either. The
 * stall is unbounded by construction: no timeout inside a starved event loop
 * can bound it. The only bound is not starting the service.
 *
 * The DHT is needed by exactly two APIs — `discoverProviders()` and
 * `discoverSDNAdvertisementPeers()` — both of which are fallbacks. Module
 * delivery dials descriptor relays directly, `fetchCIDBytes()` goes over the
 * IPFS HTTP API/gateway, and pubsub rides the configured relays: none of them
 * touch content routing. So the default costs nothing and the failure mode it
 * removes is total.
 *
 * The default is the SAME in every runtime (browser, Node, WasmEdge). This is
 * deliberate: a runtime-sniffing default would fork behaviour across the
 * isomorphism boundary, and a caller that wants content routing should say so
 * once, everywhere.
 */
export function dhtEnabled(config: Pick<SDNConfig, "enableDHT">): boolean {
  return config.enableDHT === true;
}

/**
 * The one message every DHT-dependent API raises when the service is off, so a
 * missing capability is a bounded, legible failure instead of an empty result
 * that reads like "no providers exist".
 */
export function dhtRequiredError(api: string): Error {
  return new Error(
    `${api} requires libp2p content routing, which is OFF by default: ` +
      "pass enableDHT: true to SDNNode.create()/createHeliaSDNNode(). " +
      "Do NOT enable it on a renderer main thread — a browser Kad-DHT client " +
      "starves the event loop (measured 2026-08-07: permanent renderer wedge " +
      "~12 s after load on RF sandcastles and spaceaware.io/beta). Run it in a " +
      "worker, or address the provider directly with descriptor relays.",
  );
}

type StreamChunk = Uint8Array | Uint8ArrayList | ArrayBufferView | ArrayBuffer;

export interface SDNConfig {
  edgeRelays?: string[];
  bootstrapPeers?: string[];
  includeIPFSBootstrap?: boolean;
  /**
   * Zero-internet / air-gapped LAN bootstrap mode (#2806 / #3321).
   * When true, suppresses all public internet SDN/IPFS bootstrapper lists,
   * skips external relay probing unless explicitly enabled, and permits
   * private/loopback multiaddr dials so isolated LAN relays connect cleanly.
   */
  offlineMode?: boolean;
  /** Enable libp2p Identify service. Disabled by default for lean browser module delivery. */
  enableIdentify?: boolean;
  /**
   * Enable the libp2p Kad-DHT (content routing). OFF unless explicitly `true`
   * — see {@link dhtEnabled} for the trace that made it opt-in. Only
   * `discoverProviders()` and `discoverSDNAdvertisementPeers()` need it; every
   * other lane (module delivery over descriptor relays, CID fetch over the
   * IPFS HTTP API/gateway, pubsub over configured relays) works without it.
   * NEVER enable it on a renderer main thread.
   */
  enableDHT?: boolean;
  /**
   * Historically: let libp2p auto-dial discovered peers to satisfy
   * `minConnections`.
   *
   * libp2p 2 removed the autodialer and libp2p 3 has no `minConnections`, so
   * a libp2p node now only dials when something asks it to — which is what
   * `false` used to request. The option is kept because it is published API;
   * it no longer changes the libp2p config.
   */
  enableAutoDial?: boolean;
  ipfsApiBaseUrl?: string;
  ipfsGatewayBaseUrl?: string;
  /**
   * Explicit HTTPS gateway origins for Helia's verified raw-block retrieval.
   * Every block is checked against its CID before UnixFS reconstruction.
   * Omitted or empty keeps bitswap-only retrieval; no public gateway defaults.
   * Unlike ipfsGatewayBaseUrl, this applies to createHeliaSDNNode().
   */
  ipfsTrustlessGateways?: string[];
  ipfsFetchTimeoutMs?: number;
  idExchangeProtocol?: string;
  enableStorage?: boolean;
  storeName?: string;
  /**
   * Record store backend. 'flatsql' (default) is THE node store: the
   * FlatSQL-WASM engine record store (loop D.1 — same engine, SQL, and
   * source-partition layout as sdn-server), persisted in OPFS (browser) or the filesystem (Node) under storeName;
   * or pass a ready store instance. The legacy 'indexeddb' SDNStorage
   * backend was REMOVED in loop D.5 — passing it now throws.
   */
  storageBackend?: 'flatsql' | NodeRecordStorage;
  /**
   * SDS standards mirrored into per-standard engine databases
   * (per-provider `registerSource` shadow tables + unified views, mirroring
   * the server layout). Required before records of a standard can be stored.
   */
  storageSchemas?: LocalFlatSqlSchema[];
  /**
   * Per-standard default query profiles for the engine store (loop D.2) —
   * the retrieval-module config shape, keyed by schema name (`OMM.fbs`):
   * e.g. `{ "OMM.fbs": { profile: "nearest", limit: 50000 } }`. Request
   * fields override; unset fields fall back to `nearest` / epoch=now /
   * limit 50000.
   */
  storageQueryProfiles?: EngineEpochQueryProfilesConfig;
  /** Private key for auth challenge signing (32 bytes Ed25519 seed) */
  privateKey?: Uint8Array;
  /** Optional raw 32-byte secp256k1 identity private key for deterministic PeerID */
  identityPrivateKey?: Uint8Array;
  /** Full HD wallet-derived identity (secp256k1 for PeerID + Ed25519 for auth) */
  identity?: DerivedIdentity;
  /** Enable relay load probing for load balancing (default: true) */
  enableRelayProbing?: boolean;
  /** Interval between relay probes in ms (default: 30000) */
  relayProbeIntervalMs?: number;
  /**
   * libp2p connection-monitor policy. Omit for the sdn-js default (heartbeat
   * on, 30 s cadence, 30 s deadline), `false` to switch the heartbeat off, or
   * an object to override single fields.
   *
   * NOT a cosmetic knob: libp2p's own default aborts a connection — and every
   * stream on it — when one heartbeat misses a deadline whose floor libp2p sets
   * at 5000 ms, which a browser main thread routinely misses while a globe
   * starts. See `connection-monitor-policy.ts` for the measurement.
   */
  connectionMonitor?: SdnConnectionMonitorConfig;

  /**
   * Permit dialling private and loopback addresses (127.0.0.1, 10/8, ::1, …).
   *
   * libp2p's BROWSER connection gater denies every private-IP multiaddr by
   * default, and the denial happens before any transport is consulted: the dial
   * rejects in a few milliseconds with ERR_NO_VALID_ADDRESSES, which reads
   * downstream as "no providers" or "failed to load block" rather than as a
   * policy decision. That default is right on the open web and wrong on a
   * developer's machine, where the publisher IS on loopback.
   *
   * Off by default. Turn it on only for local publishers.
   */
  allowPrivateAddressDial?: boolean;
}

export interface SDNNodeEvents {
  onMessage?: (schema: SchemaName, frame: Uint8Array, from: string) => void;
  onPeerConnected?: (peerId: string) => void;
  onPeerDisconnected?: (peerId: string) => void;
  onModuleDeliveryEvent?: (event: ModuleDeliveryEvent) => void;
}

/** The record-store surface SDNNode drives (the FlatSQL-WASM engine record store). */
export interface NodeRecordStorage {
  store(
    schema: SchemaName | string,
    data: Uint8Array,
    peerId: string,
    signature: Uint8Array,
  ): Promise<string>;
  get(schema: SchemaName | string, cid: string): Promise<StoredRecord | null>;
  query(schema: SchemaName | string, filter?: QueryFilter): Promise<StoredRecord[]>;
  close(): Promise<void>;
}

export class SDNNode {
  private libp2p: Libp2p | null = null;
  private storage: NodeRecordStorage | null = null;
  private config: SDNConfig;
  private events: SDNNodeEvents;
  private subscriptions: Map<string, AbortController> = new Map();
  private privateKey: Uint8Array | null = null;
  private cryptoReady = false;
  private discovery: EdgeDiscovery | null = null;

  private constructor(config: SDNConfig, events: SDNNodeEvents = {}) {
    this.config = config;
    this.events = events;
    this.privateKey = config.privateKey ?? null;
  }

  /**
   * Create and start a new SDN node
   */
  static async create(
    config: SDNConfig = {},
    events: SDNNodeEvents = {},
  ): Promise<SDNNode> {
    const node = new SDNNode(config, events);

    // Try to load HD wallet module for signing
    node.cryptoReady = await initHDWallet();
    if (!node.cryptoReady) {
      console.warn(
        "HD Wallet WASM not loaded - auth challenge signing unavailable",
      );
    }

    await node.init();
    return node;
  }

  private async init(): Promise<void> {
    const explicitRelays = normalizeConfiguredRelays(this.config.edgeRelays);
    const hasExplicitRelays = explicitRelays.length > 0;
    const offlineMode = this.config.offlineMode === true;

    // Build bootstrap list from SDN relays and IPFS public bootstrappers
    // (suppressed in offlineMode for zero-internet / air-gapped deployments #2806).
    const rawRelays = hasExplicitRelays || offlineMode
      ? explicitRelays
      : await getBootstrapRelays();

    // Create discovery instance for load-balanced relay selection
    this.discovery = new EdgeDiscovery(rawRelays);
    const probeRelays = offlineMode
      ? this.config.enableRelayProbing === true && rawRelays.length > 0
      : shouldProbeRelays(this.config, hasExplicitRelays);
    if (probeRelays) {
      try {
        await this.discovery.probeAllRelays();
      } catch {
        // Non-fatal: fall back to unprobed scoring
      }
      this.discovery.startProbing(this.config.relayProbeIntervalMs ?? 30_000);
    }

    const relays = probeRelays
      ? this.discovery.getBestRelays(rawRelays.length)
      : rawRelays;
    const effectiveConfig = offlineMode
      ? { ...this.config, includeIPFSBootstrap: false }
      : this.config;
    const bootstrapList = resolveBootstrapList(
      relays,
      effectiveConfig,
      hasExplicitRelays || offlineMode,
    );

    // Build libp2p options
    const services: Record<string, unknown> = {
      pubsub: gossipsub({
        allowPublishToZeroTopicPeers: true,
        emitSelf: false,
      }),
    };
    if (dhtEnabled(this.config)) {
      // kad-dht 16 declares `['@libp2p/identify', '@libp2p/ping']` as service
      // dependencies AND calls ping.ping() when evicting a routing-table
      // bucket, so a capability-only stub would fail there rather than at
      // construction. Registered only with the DHT, so the default browser
      // node still advertises nothing about itself.
      services.ping = ping();
      services.dht = kadDHT({
        clientMode: true,
      });
    }
    services.identify =
      this.config.enableIdentify === true
        ? identify()
        : identifyCapabilityOnly();

    const libp2pOpts: Libp2pCreateOptions = {
      // circuit-relay-v2 4.x removed `discoverRelays`; a `/p2p-circuit` listen
      // address is how a node asks for relay reservations now.
      //
      // MEASURED, NOT ASSUMED, and it does NOT by itself make a NAT-ed browser
      // dialable in this node's DEFAULT configuration. Against a real Go relay:
      // with enableIdentify:true the reservation is taken correctly, but with
      // the default identifyCapabilityOnly stub there were ZERO reservations
      // and ZERO listen addresses — v4 learns relays from a registrar topology
      // on the HOP codec, which the stub never announces. gossipsub is inert
      // under the same stub for the same reason.
      //
      // That trade predates this upgrade and is deliberate: running real
      // identify() makes a browser advertise its whole protocol list to the Go
      // node, which is the 2026-08-06 outage documented in
      // sdn-server/internal/node/peer_admission_policy.go. Relay-reachability
      // for browsers is therefore an OPEN question, not a solved one.
      addresses: {
        listen: ["/p2p-circuit"],
      },
      transports: [
        // @libp2p/websockets 10 removed the `filter` OPTION. The ./filters
        // subpath itself still ships — an earlier draft of this comment said it
        // did not — but nothing consumes it now: dialFilter accepts /ws and
        // /wss unconditionally, which is exactly what `filters.all` supplied.
        webSockets(),
        webTransport(),
        // Dedicated Web Workers lack `RTCPeerConnection` in Chromium/WebKit/Firefox
        // (#3360, T-01). Only register @libp2p/webrtc transports on threads that
        // expose RTCPeerConnection; workers pair with WindowWebRTCProxy instead.
        ...(typeof globalThis.RTCPeerConnection === "function"
          ? [webRTCDirect(), webRTC()]
          : []),
        circuitRelayTransport(),
      ],
      connectionEncrypters: [noise()],
      streamMuxers: [yamux()],
      peerDiscovery: bootstrapList.length > 0 ? [bootstrap({ list: bootstrapList })] : [],
      // A heartbeat that misses its deadline tears down the connection AND
      // every stream on it. libp2p's stock floor is 5000 ms (2000 ms on the
      // 1.x this package used to build on); a browser that is compiling wasm
      // blows through either while the peer is perfectly healthy, which is how
      // a granted module delivery still failed with `Read aborted`. See
      // connection-monitor-policy.ts.
      connectionMonitor: resolveConnectionMonitorInit(
        this.config.connectionMonitor,
      ),
      services: services as Libp2pCreateOptions["services"],
    };
    // See `allowPrivateAddressDial` in SDNConfig. This option was declared and
    // documented here but only ever read by createHeliaSDNNode, so an SDNNode
    // created with it still refused every loopback dial with
    // "connection gater denied all addresses". Only `denyDialMultiaddr` is
    // replaced — every other gate keeps libp2p's default.
    if (this.config.allowPrivateAddressDial === true || offlineMode) {
      libp2pOpts.connectionGater = {
        ...(libp2pOpts.connectionGater ?? {}),
        denyDialMultiaddr: async () => false,
      };
    }

    // If an HD wallet identity is provided, use its secp256k1 key for deterministic PeerID.
    //
    // libp2p 2 removed `Libp2pInit.peerId` and @libp2p/peer-id 5 removed
    // peerIdFromKeys(): the private key alone now determines the PeerID.
    // Verified to derive the SAME PeerID as the old two-step form — see
    // peer-id-derivation.test.ts, which pins a fixed identity key to its
    // expected PeerID so a regression here cannot land silently.
    if (this.config.identity?.identityKey) {
      const rawKey = this.config.identity.identityKey.privateKey;
      const privateKeyBytes = marshalSecp256k1PrivateKey(rawKey);
      libp2pOpts.privateKey = privateKeyFromProtobuf(privateKeyBytes);
      // Also set the Ed25519 signing key for message auth
      if (!this.privateKey) {
        this.privateKey = this.config.identity.signingKey.privateKey;
      }
    } else if (this.config.identityPrivateKey && this.config.identityPrivateKey.length === 32) {
      const privateKeyBytes = marshalSecp256k1PrivateKey(this.config.identityPrivateKey);
      libp2pOpts.privateKey = privateKeyFromProtobuf(privateKeyBytes);
    }

    // Initialize libp2p
    this.libp2p = await createLibp2p(libp2pOpts);

    // Initialize storage if enabled. The FlatSQL-WASM engine record store is
    // THE node store (loop D.1, sole store since D.5) — no opt-in flag; pass
    // storageBackend: a ready NodeRecordStorage instance to override.
    if (this.config.enableStorage !== false) {
      const backend = this.config.storageBackend ?? "flatsql";
      if ((backend as string) === "indexeddb") {
        // No silent fallback: the legacy backend had a different layout and
        // query surface, so switching callers over must be explicit.
        throw new Error(
          "The legacy IndexedDB 'SDNStorage' backend was removed (loop D.5). " +
            "Use the default 'flatsql' engine record store — it already " +
            "persists via IndexedDB source-stream snapshots — or pass a " +
            "NodeRecordStorage instance.",
        );
      }
      if (backend === "flatsql") {
        this.storage = await FlatSQLEngineRecordStore.open({
          persistenceKey: this.config.storeName || "sdn-store",
          schemas: this.config.storageSchemas,
          queryProfiles: this.config.storageQueryProfiles,
        });
      } else {
        this.storage = backend;
      }
    }

    // Setup event handlers
    this.libp2p.addEventListener("peer:connect", (evt) => {
      const peerId = evt.detail.toString();
      this.events.onPeerConnected?.(peerId);
    });

    this.libp2p.addEventListener("peer:disconnect", (evt) => {
      const peerId = evt.detail.toString();
      this.events.onPeerDisconnected?.(peerId);
    });

    // Start the node
    await this.libp2p.start();
  }

  /**
   * Get the node's peer ID
   */
  get peerId(): string {
    return this.libp2p?.peerId.toString() ?? "";
  }

  /**
   * Get list of connected peers
   */
  get peers(): string[] {
    return this.libp2p?.getPeers().map((p) => p.toString()) ?? [];
  }

  /**
   * Publish raw binary bytes directly to an exact full SDN GossipSub topic
   * (e.g. `/spacedatanetwork/channels/<id>/chat` or `/spacedatanetwork/ops/<id>/orders`).
   */
  async publishTopic(topic: string, data: Uint8Array): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    assertAllowedFullTopic(topic);
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    await pubsub.publish(topic, data);
  }

  /**
   * Subscribe to an exact full SDN GossipSub topic (e.g. channel or ops session
   * topics) and deliver raw binary frames losslessly (#3321).
   */
  async subscribeTopic(
    topic: string,
    handler: (bytes: Uint8Array, from: string) => void,
  ): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    assertAllowedFullTopic(topic);
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    pubsub.subscribe(topic);

    const key = `topic:${topic}`;
    const prior = this.subscriptions.get(key);
    if (prior) prior.abort();
    const controller = new AbortController();
    this.subscriptions.set(key, controller);

    pubsub.addEventListener(
      "message",
      (evt: CustomEvent) => {
        if (evt.detail.topic !== topic) return;
        const msgData = evt.detail.data as Uint8Array;
        if (!msgData || msgData.length === 0) return;
        handler(msgData, evt.detail.from.toString());
      },
      { signal: controller.signal },
    );
  }

  /** Unsubscribe from an exact full SDN GossipSub topic. */
  async unsubscribeTopic(topic: string): Promise<void> {
    if (!this.libp2p) return;
    const key = `topic:${topic}`;
    const controller = this.subscriptions.get(key);
    if (controller) {
      controller.abort();
      this.subscriptions.delete(key);
    }
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    pubsub.unsubscribe(topic);
  }

  /** Return all currently subscribed GossipSub topics. */
  listSubscribedTopics(): string[] {
    if (!this.libp2p) return [];
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    return pubsub.getTopics();
  }

  /**
   * Publish a payload to a schema topic verbatim, with no local store (e.g.
   * signed PNM envelopes); publish() is the stored, frame-checked form.
   */
  async publishRaw(schema: SchemaName | string, data: Uint8Array): Promise<string> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    const topicName = TOPIC_PREFIX + schema;
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    await pubsub.publish(topicName, data);
    return topicName;
  }

  /**
   * Publish one size-prefixed SDS FlatBuffer record frame (u32 little-endian
   * length + root) to a schema topic verbatim, and store it locally. Returns
   * the stored record's CID ("" without storage).
   */
  async publish(schema: SchemaName, frame: Uint8Array): Promise<string> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    assertSizePrefixedFrame(frame);

    const topicName = TOPIC_PREFIX + schema;
    const pubsub = this.libp2p.services.pubsub as GossipSub;
    await pubsub.publish(topicName, frame);

    // Store locally
    let cid = "";
    if (this.storage) {
      cid = await this.storage.store(
        schema,
        frame,
        this.peerId,
        new Uint8Array(0),
      );
    }

    return cid;
  }

  /**
   * Set the private key for auth challenge signing
   */
  setPrivateKey(key: Uint8Array): void {
    if (key.length !== 32 && key.length !== 64) {
      throw new Error(
        "Invalid private key length - expected 32 (seed) or 64 bytes",
      );
    }
    this.privateKey = key.length === 64 ? key.slice(0, 32) : key;
  }

  /**
   * Check if auth challenge signing is available
   */
  get canSign(): boolean {
    return this.cryptoReady && this.privateKey !== null;
  }

  /**
   * Subscribe to a schema topic. Every message (one size-prefixed SDS
   * FlatBuffer frame) is stored locally and handed to the handler verbatim.
   */
  async subscribe(
    schema: SchemaName,
    handler?: (frame: Uint8Array, from: string) => void,
  ): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }

    const topicName = TOPIC_PREFIX + schema;
    const pubsub = this.libp2p.services.pubsub as GossipSub;

    // Subscribe to the topic
    pubsub.subscribe(topicName);

    // Create abort controller for this subscription
    const controller = new AbortController();
    this.subscriptions.set(schema, controller);

    // Listen for messages
    pubsub.addEventListener(
      "message",
      (evt: CustomEvent) => {
        if (evt.detail.topic !== topicName) return;

        const msgData = evt.detail.data as Uint8Array;
        if (!msgData || msgData.length === 0) return;

        const from = evt.detail.from.toString();

        // Store locally. Generic SDS messages carry no detached payload
        // signature today; GossipSub StrictSign covers the message with the
        // publisher's libp2p identity key, so that transport signature is
        // recorded instead of an empty placeholder. Payload-level Ed25519
        // envelopes (as used by PNM and module delivery) are the upgrade
        // path for end-to-end provenance independent of the transport.
        if (this.storage) {
          const transportSignature =
            evt.detail.signature instanceof Uint8Array
              ? evt.detail.signature
              : new Uint8Array(0);
          this.storage
            .store(schema, msgData, from, transportSignature)
            .catch(console.error);
        }

        // Call handlers
        handler?.(msgData, from);
        this.events.onMessage?.(schema, msgData, from);
      },
      { signal: controller.signal },
    );
  }

  /**
   * Subscribe to the raw bytes of a schema topic.
   *
   * The counterpart to publishRaw(). This is a connector, not a codec: the payload is handed to the caller
   * VERBATIM — no decode, no schema validation, and no implicit local storage
   * (exactly as publishRaw performs no implicit store). Decoding is the
   * caller's job, which keeps FlatBuffer/IDL knowledge out of the host lib.
   *
   * Raw and stored subscriptions are tracked independently, so a topic may carry
   * both at once without either cancelling the other.
   */
  async subscribeRaw(
    schema: SchemaName | string,
    handler: (bytes: Uint8Array, from: string) => void,
  ): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }

    const topicName = TOPIC_PREFIX + schema;
    const pubsub = this.libp2p.services.pubsub as GossipSub;

    pubsub.subscribe(topicName);

    const controller = new AbortController();
    this.subscriptions.set(RAW_SUBSCRIPTION_PREFIX + schema, controller);

    pubsub.addEventListener(
      "message",
      (evt: CustomEvent) => {
        if (evt.detail.topic !== topicName) return;

        const msgData = evt.detail.data as Uint8Array;
        if (!msgData || msgData.length === 0) return;

        handler(msgData, evt.detail.from.toString());
      },
      { signal: controller.signal },
    );
  }

  /**
   * Cancel a raw subscription without disturbing a stored subscribe() on the
   * same topic (and vice versa): the gossipsub topic is only left once no
   * subscription of either kind remains.
   */
  async unsubscribeRaw(schema: SchemaName | string): Promise<void> {
    if (!this.libp2p) return;

    const key = RAW_SUBSCRIPTION_PREFIX + schema;
    const controller = this.subscriptions.get(key);
    if (controller) {
      controller.abort();
      this.subscriptions.delete(key);
    }

    if (this.subscriptions.has(String(schema))) return;

    const pubsub = this.libp2p.services.pubsub as GossipSub;
    pubsub.unsubscribe(TOPIC_PREFIX + schema);
  }

  /**
   * Unsubscribe from a schema topic
   */
  async unsubscribe(schema: SchemaName): Promise<void> {
    if (!this.libp2p) return;

    const controller = this.subscriptions.get(schema);
    if (controller) {
      controller.abort();
      this.subscriptions.delete(schema);
    }

    // A raw subscription on the same topic must survive this call.
    if (this.subscriptions.has(RAW_SUBSCRIPTION_PREFIX + schema)) return;

    const pubsub = this.libp2p.services.pubsub as GossipSub;
    pubsub.unsubscribe(TOPIC_PREFIX + schema);
  }

  /**
   * Query local storage for records
   */
  async query(
    schema: SchemaName,
    filter?: { peerId?: string; since?: Date },
  ): Promise<StoredRecord[]> {
    if (!this.storage) {
      throw new Error("Storage not enabled");
    }

    return this.storage.query(schema, filter);
  }

  /**
   * Get a specific record by CID
   */
  async get(schema: SchemaName, cid: string): Promise<StoredRecord | null> {
    if (!this.storage) {
      throw new Error("Storage not enabled");
    }

    return this.storage.get(schema, cid);
  }

  /**
   * PRIMARY data query path (loop D.2): engine-native epoch profile
   * (`nearest` default / `as_of` / `forward`) over the node store's unified
   * per-standard view — the server's retrieval profiles with byte-identical
   * SQL/params — returning the ALIGNED size-prefixed FlatBuffer stream.
   * Requires the default `flatsql` storage backend with `storageSchemas`.
   */
  async queryEpochRawStream(standardId: string, request?: EngineEpochQueryRequest): Promise<Uint8Array> {
    if (!this.storage) {
      throw new Error("Storage not enabled");
    }
    if (!(this.storage instanceof FlatSQLEngineRecordStore)) {
      throw new Error(
        "Epoch raw-stream queries require the FlatSQL engine record store backend",
      );
    }
    return this.storage.queryEpochRawStream(standardId, request ?? null);
  }

  /**
   * Connect to a specific peer
   */
  async dial(addr: string): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }

    const ma = multiaddr(addr);
    await this.libp2p.dial(ma);
  }

  /**
   * Dial through a relay to reach a peer behind a firewall
   */
  async dialThroughRelay(
    relayAddr: string,
    targetPeerId: string,
  ): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }

    const relayMa = multiaddr(relayAddr);
    const circuitAddr = relayMa.encapsulate(`/p2p-circuit/p2p/${targetPeerId}`);
    await this.libp2p.dial(circuitAddr);
  }

  /**
   * Dial a specific protocol through a relay circuit and return the first reply chunk.
   */
  async dialProtocol(
    targetPeerId: string,
    protocolId: string,
    payload: Uint8Array,
    candidateAddrs: string[] = [],
  ): Promise<Uint8Array> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }

    const payloadBytes = payload.slice();
    const dialTargets = candidateAddrs.map((addr) =>
      normalizeDialTarget(addr, targetPeerId),
    );
    let lastError: unknown = null;

    if (dialTargets.length === 0) {
      const stream = await this.libp2p.dialProtocol(
        peerIdFromString(targetPeerId) as unknown as Parameters<
          Libp2p["dialProtocol"]
        >[0],
        protocolId,
      );
      return exchangeStream(stream, payloadBytes);
    }

    for (const dialTarget of dialTargets) {
      try {
        const stream = await this.libp2p.dialProtocol(
          multiaddr(dialTarget),
          protocolId,
        );
        return await exchangeStream(stream, payloadBytes);
      } catch (error) {
        lastError = error;
      }
    }

    throw new Error(
      `failed to dial ${protocolId} for ${targetPeerId}: ${formatError(lastError)}`,
    );
  }

  async readFlatSqlSyncChunk(query: FlatSqlSyncQuery): Promise<FlatSqlSyncChunk> {
    return requestFlatSqlSyncChunk(this, query);
  }

  /** Records of query.schema by CID, whatever lane holds them (e.g. a stored $PNM by a list-published row's PNM_CID). */
  async readFlatSqlRecordsByCid(
    query: Pick<FlatSqlSyncQuery, 'targetPeerId' | 'candidateAddrs' | 'schema' | 'providerId' | 'sourceName' | 'batchId' | 'datastoreKey'> & { cids: string[] },
  ): Promise<FlatSqlSyncChunk> {
    return requestFlatSqlRecordsByCid(this, query);
  }

  async openFlatSqlSyncManifest(query: FlatSqlSyncQuery): Promise<FlatSqlSyncManifest> {
    return requestFlatSqlSyncManifest(this, query);
  }

  async readFlatSqlPublishedShard(
    query: FlatSqlSyncQuery & { cid: string },
  ): Promise<FlatSqlPublishedShard> {
    return requestFlatSqlPublishedShard(this, query);
  }

  /**
   * Datasync-fed store (loop D.4): materialize a flatsql-sync chunk into
   * THE engine record store with its true provider/source/batch provenance
   * (per-provider engine source partitions + envelope index rows).
   */
  async ingestFlatSqlSyncChunk(
    chunk: FlatSqlSyncChunk,
    options?: EngineSyncChunkIngestOptions,
  ): Promise<EngineSyncIngestResult> {
    return this.requireEngineStore().ingestSyncChunk(chunk, options);
  }

  /** Datasync-fed store (loop D.4): materialize a published shard with pin-ledger provenance. */
  async ingestFlatSqlPublishedShard(
    shard: FlatSqlPublishedShard,
    options?: EnginePublishedShardIngestOptions,
  ): Promise<EngineSyncIngestResult> {
    return this.requireEngineStore().ingestPublishedShard(shard, options);
  }

  /**
   * Bounded datasync session (loop D.4): walk a peer's flatsql-sync cursor
   * chain (`read-chunk` over the server's rowid-snapshot cursor — the
   * sdn_record_index rowid space) and materialize every chunk into the
   * engine store with true provenance. Stops when the peer reports no next
   * cursor, a chunk comes back empty, or `maxChunks` is reached.
   */
  async syncFlatSqlSchema(
    query: FlatSqlSyncQuery,
    options: FlatSqlSchemaSyncOptions = {},
  ): Promise<FlatSqlSchemaSyncSummary> {
    return syncFlatSqlSchemaIntoStore(this, this.requireEngineStore(), query, options);
  }

  private requireEngineStore(): FlatSQLEngineRecordStore {
    if (!this.storage) {
      throw new Error("Storage not enabled");
    }
    if (!(this.storage instanceof FlatSQLEngineRecordStore)) {
      throw new Error(
        "Datasync ingest requires the FlatSQL engine record store backend",
      );
    }
    return this.storage;
  }

  async dialProtocolThroughRelay(
    relayAddr: string,
    targetPeerId: string,
    protocolId: string,
    payload: Uint8Array | string,
  ): Promise<Uint8Array> {
    const payloadBytes =
      typeof payload === "string" ? new TextEncoder().encode(payload) : payload;
    return this.dialProtocol(targetPeerId, protocolId, payloadBytes, [
      relayAddr,
    ]);
  }

  /**
   * Compatibility helper for the historical id-exchange relay probe script.
   */
  async idExchangeThroughRelay(
    relayAddr: string,
    targetPeerId: string,
    message = "ping",
  ): Promise<string> {
    const response = await this.dialProtocolThroughRelay(
      relayAddr,
      targetPeerId,
      this.config.idExchangeProtocol ?? LEGACY_ID_EXCHANGE_PROTOCOL,
      message,
    );
    return new TextDecoder().decode(response);
  }

  async discoverProviders(discoveryCID: string): Promise<DiscoveredProvider[]> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    if (!dhtEnabled(this.config)) {
      throw dhtRequiredError("SDNNode.discoverProviders()");
    }

    const providers: DiscoveredProvider[] = [];
    const seen = new Set<string>();
    const timeout = AbortSignal.timeout(10_000);

    for await (const provider of this.libp2p.contentRouting.findProviders(
      CID.parse(discoveryCID),
      { signal: timeout },
    )) {
      const peerId = provider.id.toString();
      const multiaddrs = provider.multiaddrs.map((addr) => addr.toString());
      const key = `${peerId}:${multiaddrs.join(",")}`;
      if (seen.has(key)) {
        continue;
      }
      seen.add(key);
      providers.push({ peerId, multiaddrs });
    }

    return providers;
  }

  /**
   * Discover Go sdn-server peers (and other SDN-flagged browser nodes) on
   * the public IPFS/Amino DHT by the shared SDN membership rendezvous flag
   * (loop A3 — see sdn-advertisement-discovery.ts for the exact CID
   * derivation matched against sdn-server/internal/node/
   * advertisement_discovery.go and go-libp2p's routing-discovery). By
   * default this dials any newly discovered peer through the same libp2p
   * connection path used by `dial()`.
   */
  async discoverSDNAdvertisementPeers(
    options: Omit<FindSDNAdvertisementPeersOptions, "libp2p"> = {},
  ): Promise<DiscoveredSDNAdvertisementPeer[]> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    if (!dhtEnabled(this.config)) {
      throw dhtRequiredError("SDNNode.discoverSDNAdvertisementPeers()");
    }
    return findSDNAdvertisementPeers({ ...options, libp2p: this.libp2p });
  }

  /**
   * Announce this browser node as an SDN member on the public DHT under the
   * shared rendezvous flag, so Go sdn-server peers (and other browser
   * nodes) can discover it via `discoverSDNAdvertisementPeers`. Optional:
   * most browser nodes are content consumers and should not call this. See
   * sdn-advertisement-discovery.ts for re-announcement/TTL guidance.
   */
  async provideSDNAdvertisementFlag(
    options: Omit<ProvideSDNAdvertisementFlagOptions, "libp2p"> = {},
  ): Promise<void> {
    if (!this.libp2p) {
      throw new Error("Node not initialized");
    }
    if (!dhtEnabled(this.config)) {
      throw dhtRequiredError("SDNNode.provideSDNAdvertisementFlag()");
    }
    await provideSDNAdvertisementFlag({ ...options, libp2p: this.libp2p });
  }

  async fetchCIDBytes(cid: string): Promise<Uint8Array> {
    const ipfsApiBaseUrl = normalizeOptionalString(this.config.ipfsApiBaseUrl);
    const ipfsGatewayBaseUrl = normalizeOptionalString(
      this.config.ipfsGatewayBaseUrl,
    );
    let fetchPromise: Promise<Uint8Array>;
    if (ipfsApiBaseUrl) {
      fetchPromise = fetchCIDBytesFromIPFSApi(ipfsApiBaseUrl, cid);
    } else if (ipfsGatewayBaseUrl) {
      fetchPromise = fetchCIDBytesFromIPFSGateway(ipfsGatewayBaseUrl, cid);
    } else {
      throw new Error(
        "CID fetch requires ipfsApiBaseUrl or ipfsGatewayBaseUrl in the browser bundle",
      );
    }

    return withOptionalTimeout(
      fetchPromise,
      resolveHeliaFetchTimeoutMs(this.config),
    );
  }

  async requestModuleGrant(
    options: Omit<ModuleGrantRequestOptions, "requesterIdentity"> & {
      requesterIdentity?: ModuleGrantRequestOptions["requesterIdentity"];
    },
  ): Promise<ModuleGrantResult> {
    const requesterIdentity = options.requesterIdentity ?? this.config.identity;
    if (!requesterIdentity) {
      throw new Error("requester identity is required");
    }
    const observer = resolveModuleDeliveryObserver(
      options.observer,
      this.events,
    );
    return requestModuleGrant(this as ModuleDeliveryTransport, {
      ...options,
      requesterIdentity,
      observer,
    });
  }

  async requestEncryptedModuleBundle(
    options: Omit<ModuleGrantRequestOptions, "requesterIdentity"> & {
      requesterIdentity?: ModuleGrantRequestOptions["requesterIdentity"];
    },
  ): Promise<EncryptedModuleBundleResult> {
    const requesterIdentity = options.requesterIdentity ?? this.config.identity;
    if (!requesterIdentity) {
      throw new Error("requester identity is required");
    }
    const observer = resolveModuleDeliveryObserver(
      options.observer,
      this.events,
    );
    return requestEncryptedModuleBundle(this as ModuleDeliveryTransport, {
      ...options,
      requesterIdentity,
      observer,
    });
  }

  /**
   * Stop the node
   */
  async stop(): Promise<void> {
    // Stop relay probing
    this.discovery?.stopProbing();

    // Cancel all subscriptions
    for (const controller of this.subscriptions.values()) {
      controller.abort();
    }
    this.subscriptions.clear();

    // Close storage
    if (this.storage) {
      await this.storage.close();
    }

    // Stop libp2p
    if (this.libp2p) {
      await this.libp2p.stop();
    }
  }

  /**
   * Get the underlying libp2p host (used by dedicated worker Helia/Bitswap attachment).
   */
  getLibp2p(): Libp2p | null {
    return this.libp2p;
  }

  /**
   * Get the EdgeDiscovery instance for advanced relay management.
   */
  getDiscovery(): EdgeDiscovery | null {
    return this.discovery;
  }

  /**
   * Get supported schemas
   */
  static get schemas(): readonly SchemaName[] {
    return SUPPORTED_SCHEMAS;
  }

  static get ipfsBootstrapPeers(): readonly string[] {
    return IPFS_BOOTSTRAP_PEERS;
  }

  static get moduleDeliveryProtocolId(): string {
    return MODULE_DELIVERY_PROTOCOL_ID;
  }
}

function resolveBootstrapList(
  relays: string[],
  config: SDNConfig,
  hasExplicitRelays: boolean,
): string[] {
  const includeIPFS = hasExplicitRelays
    ? config.includeIPFSBootstrap === true
    : config.includeIPFSBootstrap !== false;
  const configured = config.bootstrapPeers ?? [];
  const combined = [
    ...(includeIPFS ? IPFS_BOOTSTRAP_PEERS : []),
    ...relays,
    ...configured,
  ];

  return Array.from(new Set(combined.filter((addr) => addr.trim().length > 0)));
}

function normalizeConfiguredRelays(relays?: string[]): string[] {
  if (!Array.isArray(relays)) {
    return [];
  }
  return relays
    .map((relay) => String(relay || "").trim())
    .filter((relay) => relay.length > 0);
}

function shouldProbeRelays(
  config: SDNConfig,
  hasExplicitRelays: boolean,
): boolean {
  if (hasExplicitRelays) {
    return config.enableRelayProbing === true;
  }
  return config.enableRelayProbing !== false;
}

function resolveHeliaFetchTimeoutMs(config: SDNConfig): number {
  const configuredTimeout = Number(config.ipfsFetchTimeoutMs);
  if (Number.isFinite(configuredTimeout) && configuredTimeout > 0) {
    return configuredTimeout;
  }
  return 0;
}

function normalizeOptionalString(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

async function fetchCIDBytesFromIPFSApi(
  baseUrl: string,
  cid: string,
): Promise<Uint8Array> {
  if (typeof fetch !== "function") {
    throw new Error("IPFS API CID fetch requires fetch().");
  }
  const endpoint = new URL(
    `${baseUrl.replace(/\/+$/g, "")}/cat`,
    typeof location !== "undefined" ? location.href : "http://localhost",
  );
  endpoint.searchParams.set("arg", cid);
  const response = await fetch(endpoint, {
    method: "POST",
    headers: { accept: "application/octet-stream" },
  });
  if (!response.ok) {
    throw new Error(
      `IPFS API CID fetch failed: ${response.status} ${response.statusText}`,
    );
  }
  return new Uint8Array(await response.arrayBuffer());
}

async function fetchCIDBytesFromIPFSGateway(
  baseUrl: string,
  cid: string,
): Promise<Uint8Array> {
  if (typeof fetch !== "function") {
    throw new Error("IPFS gateway CID fetch requires fetch().");
  }
  const endpoint = new URL(
    `${baseUrl.replace(/\/+$/g, "")}/${encodeURIComponent(cid)}`,
    typeof location !== "undefined" ? location.href : "http://localhost",
  );
  const response = await fetch(endpoint, {
    method: "GET",
    headers: { accept: "application/octet-stream" },
  });
  if (!response.ok) {
    throw new Error(
      `IPFS gateway CID fetch failed: ${response.status} ${response.statusText}`,
    );
  }
  return new Uint8Array(await response.arrayBuffer());
}

async function withOptionalTimeout<T>(
  promise: Promise<T>,
  timeoutMs: number,
): Promise<T> {
  if (!(timeoutMs > 0)) {
    return promise;
  }

  let timeoutId: ReturnType<typeof setTimeout> | null = null;
  try {
    return await Promise.race([
      promise,
      new Promise<T>((_, reject) => {
        timeoutId = setTimeout(() => {
          reject(new Error(`helia fetch timed out after ${timeoutMs}ms`));
        }, timeoutMs);
      }),
    ]);
  } finally {
    if (timeoutId !== null) {
      clearTimeout(timeoutId);
    }
  }
}

function cloneToLocalUint8Array(chunk: StreamChunk): Uint8Array {
  if (chunk instanceof Uint8Array) {
    return new Uint8Array(chunk);
  }
  if (isUint8ArrayList(chunk)) {
    return new Uint8Array(chunk.subarray());
  }
  if (chunk instanceof ArrayBuffer) {
    return new Uint8Array(chunk.slice(0));
  }
  if (ArrayBuffer.isView(chunk)) {
    return new Uint8Array(
      chunk.buffer.slice(chunk.byteOffset, chunk.byteOffset + chunk.byteLength),
    );
  }
  throw new Error("stream chunk must be Uint8Array-compatible bytes");
}

/**
 * One SDN request/response exchange: write the whole payload, half-close the
 * write side, read the reply to EOF.
 *
 * libp2p 3 replaced the duplex `sink`/`source` pair with an event-driven
 * MessageStream: `send()` returns false when the transport's write buffer is
 * full and the caller must await `onDrain()`, and `close()` closes only the
 * WRITE side, leaving the stream readable until the remote closes theirs.
 *
 * The read loop is started BEFORE the write so no reply can arrive while
 * nothing is listening: a MessageStream with no 'message' consumer buffers
 * until `maxReadBufferLength` and then resets the stream.
 *
 * Every chunk is cloned on the way out — libp2p reuses its receive buffers.
 */
async function exchangeStream(
  stream: Stream,
  payloadBytes: Uint8Array,
): Promise<Uint8Array> {
  const chunks: Uint8Array[] = [];
  const draining = (async () => {
    for await (const chunk of stream) {
      chunks.push(cloneToLocalUint8Array(chunk as StreamChunk));
    }
  })();

  try {
    if (payloadBytes.byteLength > 0) {
      if (!stream.send(cloneToLocalUint8Array(payloadBytes))) {
        await stream.onDrain();
      }
    }
    // Half-close: the peer reads to EOF, then answers.
    await stream.close();
    await draining;
    return concatBytes(chunks);
  } catch (error) {
    stream.abort(error instanceof Error ? error : new Error(String(error)));
    throw error;
  } finally {
    await draining.catch(() => undefined);
  }
}

function normalizeDialTarget(addr: string, targetPeerId: string): string {
  const trimmed = addr.trim();
  if (!trimmed) {
    return trimmed;
  }
  if (trimmed.includes("/p2p-circuit")) {
    return trimmed.includes(`/p2p/${targetPeerId}`)
      ? trimmed
      : `${trimmed}/p2p/${targetPeerId}`;
  }
  if (trimmed.includes(`/p2p/${targetPeerId}`)) {
    return trimmed;
  }
  if (trimmed.includes("/p2p/")) {
    return `${trimmed}/p2p-circuit/p2p/${targetPeerId}`;
  }
  return `${trimmed}/p2p/${targetPeerId}`;
}

function resolveModuleDeliveryObserver(
  observer: ModuleDeliveryObserver | undefined,
  events: SDNNodeEvents,
): ModuleDeliveryObserver | undefined {
  if (observer) {
    return observer;
  }
  if (!events.onModuleDeliveryEvent) {
    return undefined;
  }
  return {
    onEvent(event) {
      events.onModuleDeliveryEvent?.(event);
    },
  };
}

function formatError(error: unknown): string {
  if (error instanceof Error) {
    return error.message;
  }
  return String(error);
}

/**
 * Marshal a 32-byte secp256k1 private key into the libp2p protobuf format.
 * KeyType=2 (Secp256k1), Data=32-byte raw key.
 */
export function marshalSecp256k1PrivateKey(rawKey: Uint8Array): Uint8Array {
  const buf = new Uint8Array(36);
  buf[0] = 0x08; // field 1 tag
  buf[1] = 0x02; // KeyType.Secp256k1
  buf[2] = 0x12; // field 2 tag
  buf[3] = 0x20; // length = 32
  buf.set(rawKey, 4);
  return buf;
}

/**
 * Marshal a 33-byte compressed secp256k1 public key into the libp2p protobuf format.
 * KeyType=2 (Secp256k1), Data=33-byte compressed public key.
 *
 * No longer used to build the node - @libp2p/peer-id 5 removed peerIdFromKeys()
 * and the private key alone determines the PeerID. Exported so
 * peer-id-derivation.test.ts can prove the public-key route still yields the
 * SAME PeerID as the private-key route the node now takes.
 */
export function marshalSecp256k1PublicKey(rawKey: Uint8Array): Uint8Array {
  const buf = new Uint8Array(37);
  buf[0] = 0x08; // field 1 tag
  buf[1] = 0x02; // KeyType.Secp256k1
  buf[2] = 0x12; // field 2 tag
  buf[3] = 0x21; // length = 33
  buf.set(rawKey, 4);
  return buf;
}

function assertAllowedFullTopic(topic: string): void {
  if (
    !topic ||
    !topic.startsWith('/spacedatanetwork/') ||
    topic.includes('..') ||
    topic.includes('\0') ||
    /\s/.test(topic)
  ) {
    throw new Error(`Invalid SDN GossipSub topic: ${topic}`);
  }
}

function concatBytes(chunks: Uint8Array[]): Uint8Array {
  if (chunks.length === 0) {
    return new Uint8Array(0);
  }
  if (chunks.length === 1) {
    return chunks[0];
  }

  let totalLength = 0;
  for (const chunk of chunks) {
    totalLength += chunk.length;
  }

  const out = new Uint8Array(totalLength);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.length;
  }
  return out;
}
