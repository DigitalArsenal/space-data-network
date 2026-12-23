# @spacedatanetwork/sdn-js

Browser and Node.js client for the [Space Data Network](https://github.com/DigitalArsenal/space-data-network). SDN adds standardized FlatBuffer records, identity, trust and signed WASM modules to IPFS and libp2p. The Go node wraps Kubo; this client integrates Helia.

## Install

```bash
npm install @spacedatanetwork/sdn-js
```

The HTTP-only `@spacedatanetwork/sdn-js/http` entry uses fetch and FlatBuffer
framing without loading a wallet, peer node, compiler or storage engine.
The package root exports the core SDN SDK. Browser UI/runtime helpers are
published at `@spacedatanetwork/sdn-js/ui`, and marketplace purchase helpers are
published at `@spacedatanetwork/sdn-js/storefront`.

## Quick Start

Start with a read from a running SDN node that serves OMM records. Use its HTTP
address below; `http://127.0.0.1:5001` is the local example. The node's homepage
lets you inspect its datasets and providers before writing client code.

```typescript
import { HttpTransport } from '@spacedatanetwork/sdn-js/http';

const transport = new HttpTransport('http://127.0.0.1:5001');
const result = await transport.queryData({ schema: 'OMM', profile: 'nearest', limit: 10 });
for (const record of result.frames()) {
  // Each record is a canonical FlatBuffer, ready for its SDS decoder.
  console.log('Record bytes:', record.byteLength);
}
```

A node with no matching records returns an empty stream. A not-ready or denied
request rejects with an HTTP error; it is not an empty dataset. Reading via HTTP
does not require starting a browser peer or generating an identity.

For named publication streams, discover channels by `standardCode` and inspect
their synchronization state. Handle a node with no advertised channel explicitly:

```typescript
import { SDNClient } from '@spacedatanetwork/sdn-js';

const client = SDNClient.fromUrl('http://127.0.0.1:5001');
const [channel] = await client.channels.list({ standardCode: 'OMM' });
if (channel) console.log(await client.channels.monitor(channel.channelId));
else console.log('This node has not advertised an OMM channel.');
```

Publishing requires an authorized provider session and actual encoded records.
This example function targets the `spaceaware-OMM` channel; choose a channel your
provider controls before calling it:

```typescript
async function publishRecords(flatbufferStreamBytes: Uint8Array) {
  if (flatbufferStreamBytes.byteLength === 0) throw new Error('No records to publish');
  await client.channels.publish('spaceaware-OMM', flatbufferStreamBytes);
}
```

To participate directly as a peer:

```typescript
import { SDNNode, initHDWallet, identityFromMnemonic, generateMnemonic } from '@spacedatanetwork/sdn-js';

await initHDWallet();
const mnemonic = await generateMnemonic();
const identity = await identityFromMnemonic(mnemonic);

// create() starts the node. Keep the mnemonic private and back it up securely.
const node = await SDNNode.create({
  identity,
  enableRelayProbing: true,
});
console.log('Peer ID:', node.peerId);
console.log('Connected peers:', node.peers);
await node.stop();
```

### Bulk records and conditional requests

`RemoteEpochStreamClient` feeds original response bytes into a FlatSQL engine
store. Supply an already opened `FlatSQLEngineRecordStore` with the required SDS
schemas. Its optional third constructor argument sets `maxEntries` (default 16)
and `maxBytes` (default 32 MiB of retained payloads); either zero disables caching.

Every request still contacts the server. A 304 returns the exact retained
representation, even when local records or source partitions have changed.
Eviction removes the validator with the bytes, and `no-store` is respected.
`fromCache` reports this replay; `fromLocalStore` is its deprecated compatibility
alias. Call `clearCache()` when changing sessions or releasing the client.

ETags are HTTP validators. They do not replace CID, signature or scientific
validation. CDN delivery must preserve those checks and must not share private
or authenticated responses between users.

### Stream large IPFS objects

```typescript
import { createHeliaSDNNode, streamCIDFromHelia } from '@spacedatanetwork/sdn-js';

const node = await createHeliaSDNNode();
const controller = new AbortController();
try {
  for await (const chunk of streamCIDFromHelia(node.helia, cid, { signal: controller.signal })) {
    await consumeChunk(chunk); // your storage or record-stream consumer
  }
} finally {
  await node.stop();
}
```

The iterator retrieves data on demand and closes its provider session on early
return, cancellation or failure. Copy a chunk if retaining it beyond the next
iteration. An optional `maxBytes` sets a total transfer limit.
`fetchCIDBytesFromHelia` buffers a whole object with a default 128 MiB payload
limit; concatenation also needs memory for the final result. Use the iterator
for datasets, or pass an explicit larger limit for a known artifact.

Helia's legacy write adapter asks producers to await `onDrain()` when `send()`
returns false. It refuses further writes at its 8 MiB/1,024-chunk hard limit,
propagates sink errors, and releases accepted queued bytes on abort.

## Features

- **Peer-to-peer networking** -- libp2p with WebSocket, WebTransport, and circuit relay transports
- **HD wallet identity** -- BIP-39 mnemonic, SLIP-10 key derivation (Ed25519 signing + X25519 encryption)
- **Edge relay load balancing** -- automatic relay probing with weighted scoring (load, latency, reliability)
- **Space data standards** -- FlatBuffer-native CCSDS and SDS message types
- **End-to-end encryption** -- X25519 ECDH key agreement + ChaCha20-Poly1305
- **Module delivery** -- provider-identity grant exchange over `/space-data-network/module-delivery/1.0.0`
- **Local storage** -- FlatSQL WASM over canonical FlatBuffer records, with browser persistence adapters
- **Data marketplace** -- storefront client for listing, purchasing, and reviewing space data
- **EPM resolution** -- Entity Profile Manifest discovery and key exchange

## Browser UI Runtime

### Develop the node dashboard

With the local SDN backend running on `http://127.0.0.1:7173`, install the
dependencies for this package and the `spaceaware-ui` checkout, then run from
`sdn-js`:

```bash
npm run dev:dashboard
```

Open `http://127.0.0.1:5181`. This serves the standalone node dashboard and
proxies its API, WebSocket and runtime-asset requests to the backend. Its peer
globe uses Three.js; page and worker imports reject Orbital Console, OrbPro and
terrain engines. The port is strict, so an occupied port produces an error
instead of silently starting another server.

To use another local backend, set `SDN_DASHBOARD_NODE_URL` to its loopback
HTTP(S) origin. HTTPS backends must have a trusted certificate. The backend
must serve the FlatSQL WASM and wallet assets used by the dashboard.

### Embed the runtime

Use the explicit UI subpath when embedding the SDN browser UI/runtime helpers in
your own app.

```typescript
import {
  loadMarketplaceListingsFromServer,
  unwrapGrantContentKey,
  decryptEncryptedModuleBundle,
  loadDecryptedModule,
  invokeLoadedModule,
  ObservedPeerIndex,
  SDNUIEventBus,
  mountWalletUI,
} from '@spacedatanetwork/sdn-js/ui';
```

## Configuration

```typescript
interface SDNConfig {
  edgeRelays?: string[];          // Custom relay multiaddrs
  bootstrapPeers?: string[];      // Additional bootstrap peers
  includeIPFSBootstrap?: boolean; // Include public IPFS bootstrap nodes
  identity?: DerivedIdentity;     // HD wallet identity (secp256k1 PeerID + Ed25519 signing)
  privateKey?: Uint8Array;        // Ed25519 signing key (32-byte seed)
  enableStorage?: boolean;        // Enable local IndexedDB storage (default: true)
  storeName?: string;             // IndexedDB store name (default: 'sdn-store')
  enableRelayProbing?: boolean;   // Enable relay load probing (default: true)
  relayProbeIntervalMs?: number;  // Probe interval in ms (default: 30000)
  skipSignatureVerification?: boolean; // Skip signature checks (not recommended)
}
```

## API

### SDNNode

The main P2P node class. Create with `SDNNode.create()`.

```typescript
const node = await SDNNode.create(config?, events?);

// Properties
node.peerId         // Peer ID string
node.peers          // Connected peer IDs
node.canSign        // Whether signing is available

// Pub/Sub
await node.publish(schema, data)        // Publish to a schema topic
await node.subscribe(schema, handler?)  // Subscribe to a schema topic
await node.unsubscribe(schema)          // Unsubscribe

// Storage
await node.query(schema, filter?)       // Query local records

// Dialing
await node.dial(multiaddr)             // Dial a peer directly
await node.dialProtocolThroughRelay(relayAddr, peerId, protocol, payload)

// Relay discovery
node.getDiscovery()                    // Get EdgeDiscovery instance

// Lifecycle
await node.stop()                      // Stop the node
```

### HD Wallet & Crypto

BIP-39 mnemonic generation, SLIP-10 key derivation, Ed25519 signing, and X25519 encryption powered by [hd-wallet-wasm](https://www.npmjs.com/package/hd-wallet-wasm).

sdn-js never bundles the wallet. Every build imports the bare specifier `hd-wallet-wasm`, a `peerDependency`, so
the host owns the one instance: `npm install hd-wallet-wasm` in Node or a bundler, an import map entry
(`"hd-wallet-wasm": "/wallet-wasm/runtime/index.mjs"`) in a page. A build that finds wallet code or its wasm in
`dist/` fails.

Loading sdn-js never needs the wallet: there is no static wallet import, so a module worker (which has no import map) loads
it fine. The wallet loads lazily, on the first wallet call, by one rule: `configureHDWalletRuntime({ url })` if set (workers: the served runtime URL, i.e. the page's
`import.meta.resolve('hd-wallet-wasm')`; the network worker takes it as `walletRuntimeUrl` in its `init` config); else the
bare specifier (pages: the import map, so the page's own module record; Node and bundlers: their copy). There is no API to
hand sdn-js a wallet module or instance: a host that has the wallet has it from the same specifier. The EPM attestation
functions (`buildEPMSigningContent`, ...) stay synchronous but need the runtime loaded first: `await initHDWallet()` (or
`loadHDWalletRuntime()`), which always ends with it loaded or returns false with the logged reason.

```typescript
import {
  initHDWallet,
  generateMnemonic,
  validateMnemonic,
  identityFromMnemonic,
  deriveIdentity,
  sign,
  verify,
  encrypt,
  decrypt,
  x25519ECDH,
} from '@spacedatanetwork/sdn-js';

// Initialize the WASM module (required before any crypto ops)
await initHDWallet();

// Generate and validate mnemonics
const mnemonic = await generateMnemonic();       // 24-word BIP-39
const valid = await validateMnemonic(mnemonic);

// Derive a full SDN identity (signing + encryption + PeerID keys)
const identity = await identityFromMnemonic(mnemonic);
// identity.signingKey     — Ed25519 (m/44'/0'/0'/0'/0')
// identity.encryptionKey  — X25519 (m/44'/0'/0'/1'/0')
// identity.identityKey    — secp256k1 for PeerID

// Sign and verify messages
const message = new TextEncoder().encode('hello');
const sig = await sign(identity.signingKey.privateKey, message);
const ok = await verify(identity.signingKey.publicKey, message, sig);

// Encrypt and decrypt
const ciphertext = await encrypt(recipientPubKey, message);
const plaintext = await decrypt(myPrivateKey, ciphertext);
```

### Edge Discovery & Load Balancing

Automatic relay discovery with load-aware selection. Clients probe relay `/api/relay/status` endpoints and score by connection load (50%), latency (30%), and failure history (20%).

```typescript
import { EdgeDiscovery, multiaddrToStatusURL } from '@spacedatanetwork/sdn-js';

// Create discovery instance
const discovery = new EdgeDiscovery([
  '/dns4/relay1.example.com/tcp/443/wss/p2p/12D3KooW...',
  '/dns4/relay2.example.com/tcp/443/wss/p2p/12D3KooW...',
]);

// Probe all relays
const results = await discovery.probeAllRelays();
for (const [addr, result] of results) {
  console.log(addr, result.status?.load, result.latencyMs);
}

// Get best relays (sorted by composite score)
const best = discovery.getBestRelays(3);

// Start background probing (every 30s)
discovery.startProbing(30_000);

// Get circuit relay address for a target peer
const circuitAddr = discovery.getCircuitAddress('target-peer-id');

// Convert multiaddr to HTTP URL
multiaddrToStatusURL('/dns4/example.com/tcp/443/wss/p2p/...');
// → 'https://example.com/api/relay/status'
```

### EPM Resolution

Resolve Entity Profile Manifests for key exchange and identity verification.

```typescript
import { createEPMResolver, KeyType } from '@spacedatanetwork/sdn-js';

const resolver = createEPMResolver({ gateway: 'https://ipfs.io' });
const epm = await resolver.resolve(xpub);

// Extract keys
const signingKey = epm.getKey(KeyType.SIGNING);
const encryptionKey = epm.getKey(KeyType.ENCRYPTION);
```

### Module Delivery

Requester-side module delivery stays on libp2p plus Helia. The public path
does not bootstrap through legacy discovery or browser broker endpoints.

```typescript
import {
  MODULE_DELIVERY_PROTOCOL_ID,
  SDNNode,
  fetchEncryptedModuleBundle,
  requestEncryptedModuleBundle,
  requestModuleGrant,
} from '@spacedatanetwork/sdn-js';

const result = await node.requestEncryptedModuleBundle({
  serverDescriptor: {
    publicKey: '02...provider-compressed-secp256k1-key...',
    cid: 'bafy...provider-epm',
  },
  moduleId: 'com.example.analytics',
  moduleVersion: '1.2.3',
  requesterDomain: globalThis.location.origin,
  requestedTimeoutMs: 300_000,
});

console.log(result.grant.bundleDescriptor.cid);
console.log(result.encryptedBundleBytes.length);
```

`SDNNode.requestEncryptedModuleBundle(...)` is the high-level requester path.
The lower-level `requestModuleGrant(...)`, `fetchEncryptedModuleBundle(...)`,
`requestEncryptedModuleBundle(...)`, and `MODULE_DELIVERY_PROTOCOL_ID` exports
are also public for apps that provide their own transport implementation.

### Storefront

Client for the SDN data marketplace.

```typescript
import {
  AccessType,
  GrantStatus,
  PaymentMethod,
  PurchaseStatus,
  createStorefrontClient,
} from '@spacedatanetwork/sdn-js/storefront';

const client = createStorefrontClient({
  apiBaseUrl: 'https://spaceaware.io',
  peerId: '12D3KooWRequester...',
});

// Browse listings
const results = await client.searchListings({
  searchText: 'conjunction',
  dataTypes: ['CDM'],
  accessTypes: [AccessType.Subscription],
});

// Purchase data access
const purchase = await client.createPurchase({
  listingId: results.listings[0].listingId,
  tierName: 'Pro',
  paymentMethod: PaymentMethod.SDNCredits,
});
```

### Purchase, Deliver, Decrypt, Run

The browser end-to-end path uses only public package exports:

```typescript
import { SDNNode, identityFromMnemonic, initHDWallet } from '@spacedatanetwork/sdn-js';
import {
  decryptEncryptedModuleBundle,
  invokeLoadedModule,
  loadDecryptedModule,
  loadMarketplaceListingsFromServer,
  unwrapGrantContentKey,
} from '@spacedatanetwork/sdn-js/ui';
import { PaymentMethod, createStorefrontClient } from '@spacedatanetwork/sdn-js/storefront';

await initHDWallet();
const identity = await identityFromMnemonic(mnemonic);
const node = await SDNNode.create({ identity, enableRelayProbing: true });

const [listing] = await loadMarketplaceListingsFromServer('https://spaceaware.io');
const storefront = createStorefrontClient({
  apiBaseUrl: 'https://spaceaware.io',
  peerId: identity.peerId,
  encryptionPubkey: identity.encryptionKey.publicKey,
  keyAlgorithm: 'x25519',
});

const purchase = await storefront.createPurchase({
  listingId: listing.pluginId,
  tierName: 'default',
  paymentMethod: PaymentMethod.SDNCredits,
  encryptionPubkey: identity.encryptionKey.publicKey,
  keyAlgorithm: 'x25519',
  preferredDeliveryMethod: 'IPFSPin',
});
await storefront.payWithCredits(purchase.requestId);

const delivery = await node.requestEncryptedModuleBundle({
  serverDescriptor: {
    publicKey: providerPublicKey,
    relayAddresses: providerRelayAddresses,
  },
  moduleId: listing.pluginId,
  moduleVersion: listing.version,
  requesterDomain: globalThis.location.origin,
  requestedTimeoutMs: 300_000,
});

const contentKey = await unwrapGrantContentKey(
  delivery.grant.wrappedContentKey,
  identity.encryptionKey.privateKey,
);
const wasmBytes = await decryptEncryptedModuleBundle(
  delivery.encryptedBundleBytes,
  contentKey,
);
const harness = await loadDecryptedModule(wasmBytes);
const result = await invokeLoadedModule(harness, {
  methodId: 'invoke',
  inputs: [],
});
```

A fuller documented example lives at
[`examples/purchase-encrypted-wasm-delivery.ts`](./examples/purchase-encrypted-wasm-delivery.ts).

### SDN-AP Propagator Bundle (`@spacedatanetwork/sdn-js/sdn-ap`)

`@spacedatanetwork/sdn-js` bundles `@spacedatanetwork/sdn-ap` (SGP4, SGP4XP, Full Force Model `ffm.wasm`, and `sdn-element-sync.wasm`) under `dist/sdn-ap/` via explicit subpath exports:

```typescript
import { createSdnAp } from '@spacedatanetwork/sdn-js/sdn-ap';

const sdnAp = await createSdnAp({ cache: 'memory' });
try {
  const result = await sdnAp.sync();
  if (result.source !== 'peer' || result.partial) throw new Error(result.offline ?? 'Incomplete catalog');
  const { ephemerides, refusals } = await sdnAp.propagateCatalog();
  for (const { norad, comment } of refusals) console.warn(norad, comment);
  console.log(ephemerides.length, 'series with output');
} finally {
  await sdnAp.close();
}
```

Use `propagateCatalog()` for a catalog. A failed orbit can then be reported
without discarding successful ones. Check each returned $OEM for the requested
epochs, since a series can end early. Shared resource and frame failures
still reject the call. Use `propagate()` when every requested series must succeed.

For a display, `positions()` gives the state of every loaded object at one instant, fast enough for every frame:

```typescript
await sdnAp.prepare({ time: Date.now(), aheadSeconds: 600 });
const { count, states, status } = sdnAp.positions({ time: Date.now(), frame: 'ECEF' });
// object i: x = states[i], y = states[count + i], z = states[2 * count + i], in meters
```

Call `prepare()` again as time moves on. Records that carry their polynomials need no preparation. The bundled
guide, `getDocumentation()`, describes both calls.

The SDK requests the publisher's `sdn-ap` provider and source on the assigned
Host-01 relay over authenticated libp2p WebSockets. Browser clients need
permission to connect to `wss://sdn.spaceaware.io`. When bundling browser
code, resolve `hd-wallet-wasm` to the host's single wallet runtime (the SDK ships no wallet wasm) and serve
the reader's existing WASM assets beside the network entry. The relay must follow both
signed lanes and hold complete publication revisions, their original notices
and the referenced shards. A notice by itself cannot supply an orbit.
Public delivery of the combined catalog remains unverified. Until those two
lanes are available, a cold cache can report `source: 'none'`, `partial: true`
and an error in `offline`. The transport opens only on sync and closes with
the reader. An offline restore does not open a network session.

The reader requests GP as `OMM.fbs` and combined XP and AP as `OCM.fbs`.
It checks the exact publisher and signature on each original notice, verifies
window coverage and the signed digest of each ordered stream, and requires one
issue time across the two lanes. Another dataset from the same publisher
cannot replace these streams. A rejected update keeps the verified cache
under the reader's usual expiry rules. `restore()` reads that cache offline.

It reads the newest issue that is complete in both lanes. While a newer one is
landing, or after its announcement broke off, `newer` in the results of
`sync()`, `start()` and `status()` describes it, and is null otherwise:
`issued`, `state` (`arriving`, or `stopped` when no window came for 30
minutes), `lastWindowAt`, and for each of `lanes.omm` and `lanes.ocm` the
listed `windows` and whether they are `complete`. When the relay no longer
holds an issue that is complete in both lanes, the update is rejected and the
cache stays.

Set `catalogRelay` to an authorized relay's libp2p multiaddr ending in its
`/p2p/<peer-id>`. Set `catalogClient` to reuse a FlatSQL client and stop
that client yourself. The issuer remains pinned independently. An explicit
`publisher` for another source needs `peerId`, the raw 32-byte public Ed25519
key in lowercase hex as `signingKeyHex` and its `signingKeySHA256` fingerprint.
Explicit `gateways` select the signed HTTP gateway transport and an explicit
`transport` supplies the entire transport. The SDK never switches between
these transports on failure.

For an engine that already propagates orbits, use one verified publication.
This preserves exactly one signed edition and retires members missing from
its replacement. Keep its cache separate from the rolling propagation window.

```js
import { createSdnApSnapshotSource, indexedDbCache } from '@spacedatanetwork/sdn-js/sdn-ap/browser';

const source = createSdnApSnapshotSource({
  cache: indexedDbCache({ name: 'current-signed-orbits' }),
});
try {
  const saved = await source.restore(); // null when empty, no network
  const current = await source.sync();
  console.log(current.peerId, current.issued, current.validUntil, current.objects);
} finally {
  await source.close();
}
```

The returned `omm` and `ocm` are original size-prefixed SDS streams. Each
member has a GP, XP and AP product. `issued` and `validUntil` are Unix
milliseconds. Stop using the edition when the oldest element expires.
Restore verifies publisher signatures, stream digests, common issue, member
identities and ages. `sync()` also returns `newer`, as above. A sync failure rejects and leaves the previous cache
intact. Reuse the source for successive updates and close it on disposal.
The Node entry accepts a dedicated `fileCache` or `memoryCache` in the same
interface.

Available subpaths:
- `@spacedatanetwork/sdn-js/sdn-ap` (`browser` / `node` / `default`)
- `@spacedatanetwork/sdn-js/sdn-ap/node`, `@spacedatanetwork/sdn-js/sdn-ap/browser`, `@spacedatanetwork/sdn-js/sdn-ap/core`
- `@spacedatanetwork/sdn-js/sdn-ap/ffm`, `@spacedatanetwork/sdn-js/sdn-ap/history`, `@spacedatanetwork/sdn-js/sdn-ap/study`, `@spacedatanetwork/sdn-js/sdn-ap/seed-server`
- `@spacedatanetwork/sdn-js/sdn-ap/wasm/sdn-ap.wasm`, `@spacedatanetwork/sdn-js/sdn-ap/wasm/sdn-element-sync.wasm`, `@spacedatanetwork/sdn-js/sdn-ap/wasm/ffm.wasm`
- `@spacedatanetwork/sdn-js/sdn-ap/LICENSE`, `@spacedatanetwork/sdn-js/sdn-ap/NOTICE`

See [`dist/sdn-ap/README.md`](./dist/sdn-ap/README.md) and [`dist/sdn-ap/wasm/SHA256SUMS`](./dist/sdn-ap/wasm/SHA256SUMS) for full module documentation and SHA-256 digests.

### Subscriptions

Advanced subscription management with filtering and routing.

```typescript
import { SubscriptionManager, StreamingMode } from '@spacedatanetwork/sdn-js';

const manager = new SubscriptionManager();

manager.subscribe({
  schema: 'CDM.fbs',
  mode: StreamingMode.REALTIME,
  filters: [{ field: 'MISS_DISTANCE', op: 'lt', value: 1000 }],
}, (event) => {
  console.log('Close approach:', event.data);
});
```

### Schemas

40+ FlatBuffer-based space data schemas following CCSDS standards.

```typescript
import { SUPPORTED_SCHEMAS, SDS_SCHEMAS } from '@spacedatanetwork/sdn-js';

// All supported schema names
console.log(SUPPORTED_SCHEMAS);
// ['ACL.fbs', 'ATM.fbs', 'BOV.fbs', 'CAT.fbs', 'CDM.fbs', ...]
```

Key schemas include:
- **OMM** -- Orbit Mean-Elements Message (TLE-equivalent)
- **OEM** -- Orbit Ephemeris Message (time-series position/velocity)
- **CDM** -- Conjunction Data Message (collision warnings)
- **EPM** -- Entity Profile Manifest (identity/contact)
- **STF** -- Storefront Listing (marketplace)

## Browser vs Node.js

The SDK is designed for browsers but works in Node.js 18+ with the following considerations:

| Feature | Browser | Node.js |
|---------|---------|---------|
| WebSocket transport | Yes | Yes |
| WebTransport | Yes | No |
| Circuit relay | Yes | Yes |
| IndexedDB storage | Yes | Requires polyfill |
| HD wallet WASM | Yes (auto-loaded) | Yes (auto-loaded) |
| Relay probing (fetch) | Yes | Yes (Node 18+) |

## Environment Variables

```bash
# Override default edge relays (comma-separated multiaddrs)
SDN_EDGE_RELAYS=/dns4/relay1.example.com/tcp/443/wss/p2p/...,/dns4/relay2.example.com/tcp/443/wss/p2p/...
```

In the browser, set `window.__SDN_EDGE_RELAYS__` as a string array before importing.

## Testing

### Stress tests

Stress tests live in `src/stress/*.stress.test.ts` and are excluded from the normal `npm test` run. They are fully offline and deterministic: streaming and backpressure are exercised against the real FlatSQL sync chunk codec and `SubscriptionManager` over an in-memory loopback transport.

```bash
# Build first (the throughput harness tests import dist/ui/index.mjs)
npm run build

npx vitest run --config vitest.stress.config.mts

# Optionally scale the in-memory streaming volume (default: 64 MB)
STRESS_TARGET_MB=256 npx vitest run --config vitest.stress.config.mts
```

For live-network throughput measurement against a running SDN node, use `npm run measure:flatsql-sync` or `npm run chaos:local` instead.

### Live relay integration test

`src/spaceaware-relay.integration.test.ts` dials a real relay and is skipped unless `SDN_RUN_RELAY_TEST=1` **and** both fixture variables are set:

```bash
SDN_RUN_RELAY_TEST=1 \
SDN_SPACEAWARE_PROVIDER_PUBLIC_KEY=<hex-encoded provider public key> \
SDN_SPACEAWARE_RELAY_CANDIDATES=/dns4/relay.example.com/tcp/443/wss,/dns4/relay2.example.com/tcp/443/wss \
npm run test:relay
```

- `SDN_SPACEAWARE_PROVIDER_PUBLIC_KEY`: hex-encoded provider public key used to derive the relay's PeerID.
- `SDN_SPACEAWARE_RELAY_CANDIDATES`: comma-separated relay multiaddrs (a `/p2p/<peerId>` suffix is appended automatically when missing).

If either fixture is missing the suite stays skipped even with `SDN_RUN_RELAY_TEST=1`, so it never runs accidentally in offline CI.

## License

`@spacedatanetwork/sdn-js` is licensed under **MIT**.

The bundled `./sdn-ap` subpath (`dist/sdn-ap/`, imported from `@spacedatanetwork/sdn-ap`) is licensed separately under **PolyForm-Noncommercial-1.0.0** (free for non-commercial use; commercial use requires a license from Edgesource Corporation). Its license, notices, third-party WASM component licenses, and WASM SHA-256 checksums are included at:
- `dist/sdn-ap/LICENSE`
- `dist/sdn-ap/NOTICE`
- `dist/sdn-ap/wasm/LICENSES/*`
- `dist/sdn-ap/wasm/SHA256SUMS`
