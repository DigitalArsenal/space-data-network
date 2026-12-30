/**
 * Space Data Network JavaScript Library
 *
 * A browser-compatible P2P library for space data standards.
 */

export * from './version-info.generated';
export { SDNNode } from './node';
export { createHeliaSDNNode, fetchCIDBytesFromHelia, streamCIDFromHelia } from './helia';
export type { FetchCIDBytesFromHeliaOptions } from './helia';
export type { HeliaSDNNode } from './helia';
export { startContentWorker } from './workers/content-worker-client';
export { attachContentWorker } from './workers/content-worker';
export type { SDNConfig, SDNNodeEvents } from './node';
export { IPFS_BOOTSTRAP_PEERS, LEGACY_ID_EXCHANGE_PROTOCOL } from './node';
export {
  FLATSQL_SYNC_PROTOCOL_PREFIX,
  FLATSQL_SYNC_PROTOCOL_IDS,
  FLATSQL_SYNC_OPS,
  FLATSQL_SYNC_READ_CHUNK_PROTOCOL_ID,
  FLATSQL_SYNC_OPEN_MANIFEST_PROTOCOL_ID,
  FLATSQL_SYNC_LIST_PUBLISHED_PROTOCOL_ID,
  FLATSQL_SYNC_READ_SHARD_PROTOCOL_ID,
  FLATSQL_SYNC_READ_INDEX_PROTOCOL_ID,
  FLATSQL_SYNC_READ_SHARD_BATCH_PROTOCOL_ID,
  FLATSQL_SYNC_WIRE_SPEED_PROBE_PROTOCOL_ID,
  FLATSQL_SYNC_LIST_DATASTORES_PROTOCOL_ID,
  FLATSQL_SYNC_SEGMENT_COLUMNS,
  FlatSqlSyncError,
  flatSqlSyncProtocolId,
  decodeFlatSqlSegmentRows,
  decodeFlatSqlSyncChunk,
  decodeFlatSqlSyncManifest,
  decodeFlatSqlPublishedList,
  decodeFlatSqlPublishedShard,
  decodeFlatSqlPublishedShardBatch,
  decodeFlatSqlSyncDatastores,
  decodeFlatSqlWireSpeedProbe,
  encodeFlatSqlReadChunkRequest,
  encodeFlatSqlRecordsByCidRequest,
  FLATSQL_SYNC_FILTER_CID,
  encodeFlatSqlManifestRequest,
  encodeFlatSqlPublishedListRequest,
  encodeFlatSqlPublishedShardRequest,
  encodeFlatSqlPublishedShardBatchRequest,
  encodeFlatSqlWireSpeedProbeRequest,
  requestFlatSqlSyncChunk,
  requestFlatSqlRecordsByCid,
  requestFlatSqlSyncManifest,
  requestFlatSqlPublishedList,
  requestFlatSqlPublishedShard,
  requestFlatSqlPublishedShardBatch,
  requestFlatSqlSyncDatastores,
  requestFlatSqlWireSpeedProbe,
} from './flatsql-sync';
export type {
  FlatSqlSegmentRow,
  FlatSqlPublishedList,
  FlatSqlPublishedListOptions,
  FlatSqlPublishedShard,
  FlatSqlPublishedShardHeader,
  FlatSqlPublishedShardBatch,
  FlatSqlSyncOp,
  FlatSqlSyncRun,
  FlatSqlSyncChunk,
  FlatSqlSyncHeader,
  FlatSqlSyncManifest,
  FlatSqlSyncManifestSegment,
  FlatSqlSyncQuery,
  FlatSqlSyncRecordRef,
  FlatSqlSyncTransport,
  FlatSqlWireSpeedProbeQuery,
  FlatSqlWireSpeedProbeResult,
} from './flatsql-sync';
export {
  MODULE_DELIVERY_PROTOCOL_ID,
  ModuleDeliveryProtocolError,
  fetchEncryptedModuleBundle,
  requestEncryptedModuleBundle,
  requestModuleGrant,
} from './module-delivery';
export type {
  DiscoveredProvider,
  EncryptedModuleBundleResult,
  ModuleDeliveryEvent,
  ModuleDeliveryObserver,
  ModuleDeliveryStage,
  ModuleDeliveryTransport,
  ModuleGrantRequestOptions,
  ModuleGrantResult,
  RequesterIdentity,
} from './module-delivery';
export {
  MODULE_DELIVERY_DELEGATION_CHAIN,
  MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER,
  MODULE_DELIVERY_KEY_MAX_VALIDITY_SECONDS,
  MODULE_DELIVERY_KEY_STATEMENT_HEADER,
  MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER,
  MODULE_DELIVERY_SCENARIO_LEASE_MAX_VALIDITY_SECONDS,
  assertModuleDeliveryDelegationProof,
  assertModuleDeliveryKeyProof,
  buildModuleDeliveryKeyStatement,
  buildModuleDeliveryRequesterEpm,
  moduleDeliveryDelegationStatement,
  moduleDeliveryKeyStatementV3,
  signModuleDeliveryDelegationProof,
} from './module-delivery-epm';
export type {
  BuildModuleDeliveryRequesterEpmOptions,
  ModuleDeliveryDelegationProof,
  ModuleDeliveryDelegationStatementOptions,
  ModuleDeliveryKeyProof,
  ModuleDeliveryKeyStatementV3Options,
  SignModuleDeliveryDelegationProofOptions,
} from './module-delivery-epm';
export {
  buildFieldStreamGrantSignaturePayload,
  buildFieldStreamProviderSignaturePayload,
  createFieldStreamReplayGuard,
  decodeFieldStreamMessageSummary,
  decodeFieldStreamPolicySummary,
  resolveFieldStreamMessageView,
  verifyFieldStreamGrantSignature,
  verifyFieldStreamProviderSignature,
} from './field-stream';
export type {
  FieldStreamAccessGrant,
  FieldStreamAudienceSummary,
  FieldStreamDecryptFieldInput,
  FieldStreamFieldSummary,
  FieldStreamFieldVisibility,
  FieldStreamGrantPolicyPayload,
  FieldStreamGrantSignatureInput,
  FieldStreamMessageSummary,
  FieldStreamMessageView,
  FieldStreamPolicySummary,
  FieldStreamProviderSignatureInput,
  FieldStreamReplayGuard,
  FieldStreamResolvedField,
  FieldStreamRuleSummary,
  ResolveFieldStreamMessageViewOptions,
} from './field-stream';
export {
  normalizeEPMDescriptor,
  normalizeServerDescriptor,
} from './server-descriptor';
export type {
  NormalizedServerDescriptor,
  ServerDescriptor,
  ServerDescriptorInput,
  ServerDescriptorResolver,
} from './server-descriptor';
// The legacy IndexedDB `SDNStorage` backend was removed in loop D.5; the
// FlatSQL-WASM engine record store below is THE record store.
export type { StoredRecord, QueryFilter } from './storage';
// THE SDNNode store (loop D.1): the FlatSQL-WASM engine record store.
export {
  FlatSQLEngineRecordStore,
  flatBufferMatchesFileId,
  // Shard classification (2.0.18): a size-prefixed STREAM is not a record.
  flatBufferStreamMatchesFileId,
  countFlatBufferStreamFramesWithFileId,
} from './engine-record-store';
export type {
  FlatSQLEngineRecordStoreOptions,
  EngineQueryParam,
  // Datasync-fed store (loop D.4): sync/published-shard ingest into the engine.
  EngineSyncChunkIngestOptions,
  EnginePublishedShardIngestOptions,
  EngineSyncIngestResult,
  // Stream surface (2.0.18): the shard-shaped admit point + its paired read.
  EngineStreamStoreOptions,
  EngineStreamStoreResult,
  EngineStreamReadOptions,
} from './engine-record-store';
// PRIMARY public query API (loop D.2): engine-native epoch profiles —
// same template SQL/params as sdn-server engine_records.go, aligned raw
// FlatBuffer streams out.
export {
  ENGINE_EPOCH_PROFILES,
  ENGINE_EPOCH_FALLBACK_PROFILE,
  ENGINE_EPOCH_FALLBACK_LIMIT,
  DEFAULT_ENGINE_EPOCH_SPECS,
  normalizeEngineEpochProfile,
  buildEngineEpochProfileSql,
  resolveEngineEpochQuery,
  buildEpochProfileSql,
  EPOCH_SQL_PROFILES,
  EPOCH_SQL_PROFILE_DESCRIPTIONS,
} from './epoch-query-sql';
export type {
  EngineEpochProfile,
  EngineEpochProfileSpec,
  EngineEpochQuery,
  EngineEpochQueryRequest,
  EngineEpochProfileDefaults,
  EngineEpochQueryProfilesConfig,
  EpochSqlProfile,
  EpochProfileSqlOptions,
} from './epoch-query-sql';
// HTTP transport flatbuffers-first (loop D.3): ONE conditional stream
// request; 304 replays the retained response representation.
export { RemoteEpochStreamClient } from './remote-epoch-stream';
export type {
  EpochStreamTransport,
  EpochStreamLocalStore,
  RemoteEpochStreamRequest,
  RemoteEpochStreamResult,
  RemoteEpochStreamCacheOptions,
} from './remote-epoch-stream';
// Per-standard engine store surface (per-source shadow tables + unified views).
export {
  createLocalFlatSqlStore,
  clearLocalFlatSqlStore,
  createDefaultLocalFlatSqlPersistenceStore,
  MemoryFlatSqlPersistenceStore,
  LOCAL_FLATSQL_DEFAULT_SOURCE,
  LOCAL_FLATSQL_MEMORY_BUDGET_BYTES,
  LocalFlatSqlStoreFullError,
  // Disk-backed engine surface: where a standard's index + arena live inside a
  // persistence key's namespace, and the router the seven imports are bound to.
  decodeFlatSqlSizePrefixedStream,
  iterateFlatSqlSizePrefixedStream,
  engineEpochSpecForSchema,
  flatSqlSizePrefixedStreamInfo,
  stripSdnFlatBufferSizePrefix,
  isReadOnlyFlatSqlQuery,
} from './local-flatsql';
export type {
  LocalFlatSqlStore,
  LocalFlatSqlRecordStore,
  LocalFlatSqlStoreOptions,
  LocalFlatSqlSchema,
  LocalFlatSqlRetention,
  LocalFlatSqlIngestRecord,
  LocalFlatSqlIngestOptions,
  LocalFlatSqlStreamIngestOptions,
  LocalFlatSqlQueryOptions,
  LocalFlatSqlQueryResult,
  LocalFlatSqlStandardStats,
  LocalFlatSqlPinLedgerEntry,
  LocalFlatSqlPinLedgerQuery,
  LocalFlatSqlPersistenceStore,
} from './local-flatsql';
// Compatibility alias over the engine record store (published surface).
export type { NodeRecordStorage } from './node';
// Datasync session (loop D.4): bounded cursor walk into the engine store.
export { syncFlatSqlSchemaIntoStore, FLATSQL_SNAPSHOT_CHANGED, FLATSQL_SNAPSHOT_RESTARTS } from './datasync-session';
export type {
  FlatSqlSchemaSyncOptions,
  FlatSqlSchemaSyncSummary,
  FlatSqlSyncChunkTransport,
} from './datasync-session';
export { createModuleHostCapabilityAdapters } from './module-host-adapters';
export {
  eciesWrap,
  eciesUnwrap,
  eciesWrapForRecipients,
  EciesKeyExchange,
  DEFAULT_GRANT_CONTEXT,
} from './ecies';
export type {
  EciesWrapResult,
  EciesRecipient,
  EciesRecipientEnvelope,
} from './ecies';
export {
  ChannelKeys,
  encryptChannelMessage,
  decryptChannelMessage,
  channelChatTopic,
} from './channel-keys';
export type {
  ChannelMember,
  ChannelMemberEnvelope,
  ChannelKeysOptions,
  ChannelMessage,
  EncryptChannelMessageOptions,
} from './channel-keys';
export { secp256k1ECDH, secp256k1PublicKey } from './crypto/hd-wallet';
export {
  buildSignedPnm,
  verifySignedPnm,
  publishSignedPnm,
  signAndPublishPnm,
  pnmSignaturePayload,
  PNM_SCHEMA,
  PNM_TOPIC,
} from './pnm-publisher';
export type {
  BuildSignedPnmOptions,
  SignedPnmEvidence,
  RawTopicPublisher,
} from './pnm-publisher';
export {
  verifySignedDatasetManifest,
  verifySignedDatasetWindowPlan,
  rebuildUnsignedDatasetManifest,
  formatCanonicalDPMQuery,
  extractDPMQuerySelection,
} from './dataset-manifest-verifier';
export type {
  DatasetManifestEvidence,
  DatasetManifestAssetEvidence,
  DatasetRecordWindow,
  DPMQuerySelection,
  VerifyDatasetManifestOptions,
  VerifyDatasetWindowPlanOptions,
  VerifiedDatasetWindowPlan,
} from './dataset-manifest-verifier';
export { readPublishedIndex } from './publication-state/published-index';
export type { PublishedIndex, PublishedIndexRecord } from './publication-state/published-index';
export {
  createModuleRuntimeManager,
  MemoryModuleBytesStore,
  IndexedDbModuleBytesStore,
} from './module-lifecycle';
export type {
  CachedModuleBytes,
  ModuleBytesStore,
  ModuleHarnessLike,
  ModuleLoader,
  ModuleRuntimeManagerOptions,
  RunningModule,
  TimerScheduleOverride,
} from './module-lifecycle';
export type {
  ModuleHostAdapterOptions,
  ModuleHostCapabilityAdapters,
  ModuleHostRecordStore,
  ModuleHostKeySlotResolver,
} from './module-host-adapters';
export { preloadFlatSQLWASI, getFlatSQLWASIPath } from './flatsql';
export { loadEdgeRelays, getBootstrapRelays, DEFAULT_EDGE_RELAYS, EdgeDiscovery, multiaddrToStatusURL } from './edge-discovery';
export type { RelayStatus, RelayProbeResult, DiscoveryMetrics } from './edge-discovery';
export { SDS_SCHEMAS, SUPPORTED_SCHEMAS } from './schemas';
export type { SchemaName } from './schemas';
export {
  CHANNEL_TOPIC_PREFIX,
  assertStandardCode,
  channelDiscoveryTopic,
  formatChannelId,
  parseChannelId,
  schemaNameFromStandardCode,
  standardCodeFromSchemaName,
} from './channels';
export type { ChannelIdInput, ParsedChannelId } from './channels';
export {
  createChannelStreamDispatcher,
  createEncryptedChannelStreamDispatcher,
} from './channel-stream';
export type {
  ChannelStreamDispatcher,
  ChannelStreamDispatcherOptions,
  ChannelStreamPushOptions,
  ChannelStreamStats,
  ChannelStreamType,
  EncryptedChannelStreamDispatcherOptions,
  NativeStreamingDispatcher,
} from './channel-stream';
// Crypto and HD Wallet exports (unified from hd-wallet-wasm)
export {
  // Initialization
  initHDWallet,
  configureHDWalletRuntime,
  getHDWalletRuntimeUrl,
  loadHDWalletRuntime,
  requireHDWalletRuntime,
  isHDWalletAvailable,
  injectEntropy,
  hasEntropy,

  // Mnemonic
  generateMnemonic,
  validateMnemonic,
  mnemonicToSeed,

  // Key derivation
  deriveEd25519Key,
  deriveEd25519KeyPair,
  ed25519PublicKey,
  x25519PublicKey,
  deriveSecp256k1Key,

  // PeerID
  derivePeerIdFromPublicKey,
  derivePeerIdFromXpub,
  deriveIpnsHashFromXpub,

  // SDN identity
  deriveIdentity,
  identityFromMnemonic,
  deriveXPub,
  derivePublicIdentityKeysFromXpub,

  // Signing
  sign,
  verify,

  // Encryption
  encrypt,
  decrypt,
  encryptBytes,
  decryptBytes,

  // ECDH
  x25519ECDH,

  // Utilities
  randomBytes,
  generateKey,
  sha256,

  // Constants
  LanguageCode,
  SDNDerivation,
  buildIdentityPath,
  buildSigningPath,
  buildEncryptionPath,
} from './crypto/index';
export type {
  MnemonicOptions,
  DerivedKey,
  KeyPair,
  IdentityKeyPair,
  EncryptionKeyPair,
  DerivedIdentity,
  XpubDerivedPublicIdentityKeys,
} from './crypto/index';

// Key Storage
export { HDKeyStore } from './crypto/key-store';
export type { WalletMetadata } from './crypto/key-store';

// DHT Discovery + Baked Keys
export {
  MODULE_DELIVERY_DISCOVERY_NAMESPACE,
  computeProviderDiscoveryCID,
  deriveProviderPeerId,
  discoverProvider,
} from './discovery';

// SDN advertisement-flag DHT rendezvous discovery (loop A3): browser<->Go
// daemon peer discovery on the public IPFS/Amino DHT via a shared flag.
export {
  SDN_ADVERTISEMENT_DISCOVERY_NAMESPACE,
  advertisementNamespaceToCid,
  findSDNAdvertisementPeers,
  provideSDNAdvertisementFlag,
  sdnAdvertisementDiscoveryTargets,
  sdnAdvertisementNamespace,
} from './sdn-advertisement-discovery';
export type {
  DiscoveredSDNAdvertisementPeer,
  FindSDNAdvertisementPeersOptions,
  ProvideSDNAdvertisementFlagOptions,
  SDNAdvertisementContentRouting,
  SDNAdvertisementDiscoveryNode,
  SDNAdvertisementDiscoveryTarget,
} from './sdn-advertisement-discovery';

// EPM Resolution
export {
  EPMResolver,
  createEPMResolver,
  KeyType,
} from './epm-resolver';
export type {
  EPMKey,
  ParsedEPM,
  EPMResolverOptions,
  KeyExchangeAlgorithm,
  ChainProof,
} from './epm-resolver';

// EPM Attestation (content signing + chain binding proofs): forwarded to the host's wallet runtime.

export {
  buildCanonicalPayload,
  buildEPMSigningContent,
  signEPMContent,
  verifyEPMSignature,
  buildBitcoinChainProof,
  buildEthereumChainProof,
  buildSolanaChainProof,
  buildAllChainProofs,
  verifyChainProof,
  verifyAllChainProofs,
} from './crypto/epm-attestation';

// Subscription Management
export {
  SubscriptionManager,
  defaultSubscriptionManager,
  evaluateFilter,
  evaluateFilters,
  validateSubscriptionConfig,
  createDefaultConfig,
  generateSubscriptionId,
  serializeRoutingHeader,
  deserializeRoutingHeader,
  getSchemaRoutingTopic,
  getPeerRoutingTopic,
  StreamingMode,
} from './subscription';
export type {
  SubscriptionConfig,
  QueryFilter as SubscriptionQueryFilter,
  RoutingHeader,
  ActiveSubscription,
  SubscriptionEvent,
  SubscriptionEventType,
  SubscriptionEventHandler,
} from './subscription';

// Unified Client
export { SDNClient, SDNTransportError } from './client';
export type {
  NodeCatalog,
  SchemaCatalogEntry,
  DataQueryOptions,
  DataQueryStreamResult,
  DataQueryJsonResult,
  PublishResult,
  BatchPublishResult,
  LogHeadResponse,
  LogHeadsResponse,
  ChannelAccessOptions,
  ChannelActionResponse,
  ChannelGrantRequest,
  ChannelListOptions,
  ChannelMonitor,
  ChannelSummary,
  SDNClientChannels,
  SDNClientOptions,
} from './client';

// Node Resolver
export { resolveNode, detectIdentifierType } from './resolver';
export type { ResolvedNode, ResolveOptions, IdentifierType } from './resolver';

// Module dependency resolver + installer (decentralized package manager;
// browser mirror of the Go internal/deps package).
export {
  resolveClosure,
  installClosure,
  MapModuleCatalog,
  DependencyError,
  compareSemver,
  satisfies,
} from './module-dependency-resolver';
export type {
  ModuleDependency,
  ModuleManifest,
  ModuleCatalog,
  InstalledModules,
  PlanStep,
  InstallFn,
  DependencyErrorCode,
} from './module-dependency-resolver';
export {
  InstalledModuleRegistry,
  MemoryRegistryStore,
  LocalStorageRegistryStore,
  createModuleInstaller,
} from './installed-module-registry';
export type {
  InstalledModuleRecord,
  RegistryStore,
  FetchAndDecrypt,
  RegisterModule,
  ModuleInstallerOptions,
} from './installed-module-registry';

// Transport + Auth
export {
  HttpTransport,
  FLATBUFFER_STREAM_CONTENT_TYPE,
  iterateSizePrefixedFrames,
  iterateSizePrefixedFrameStream,
  encodeSizePrefixedFrames,
  DEFAULT_APPS_PATH,
  APP_RECORD_PATH_PREFIX,
  APP_RECORD_CONTENT_TYPE,
} from './transport/http';
export type {
  LogHeadInfo,
  HttpTransportOptions,
  ByteStreamSource,
  DataQueryFrameStreamResult,
  PublishStreamOptions,
  StreamPublishResult,
} from './transport/http';
// Default-$APP discovery (owner ruling 2026-08-04): every SDN runtime has a
// default app — the Dashboard on a server node, the Orbital Console in this
// browser client — and each links to the other.
export type {
  AppRuntimeClass,
  DefaultAppCrossLink,
  DefaultAppEntry,
  DefaultAppUIPage,
  DefaultAppsDocument,
} from './transport/http';
// Proxied sources (stack #2365): a source's $DSR and its pass-through records.
export {
  SOURCE_ROUTE_PREFIX,
  SourceClient,
  SourceQueryError,
  sourcePath,
  sourceRecordsPath,
  sourceRecordsQuery,
  encodeSourceRecordsRequest,
  decodeSourceRecordsPage,
  decodeSourceMetadata,
  // Libp2p request/response transport for proxied sources (/sdn/source/1, stack #2388).
  SOURCE_PROTOCOL_ID,
  Libp2pSourceTransport,
  encodeSourceProtocolRequest,
  decodeSourceProtocolResponse,
  // The node's signature on a records answer (stack #2414).
  DEFAULT_MAX_SIGNATURE_AGE_MS,
  STREAM_SIGNATURE_DOMAIN,
  StreamSignatureError,
  streamSignatureStatement,
  verifyStreamSignature,
} from './transport/sources';
export type {
  SourceClientOptions,
  VerifiedStream,
  SourceTransport,
  Libp2pSourceDialer,
  Libp2pSourceTransportOptions,
  SourceProtocolHeader,
  SourceProtocolRequest,
  SourceProtocolResponse,
  SourceRecordsRequest,
  SourceRecordsFilter,
  SourceRecordsPage,
  SourceMetadata,
  SourceMetadataResult,
} from './transport/sources';
export { SessionAuth } from './transport/auth';
export type { AuthProvider } from './transport/auth';
// TLE text -> CCSDS OMM record. FORMAT CONVERSION ONLY (owner law 2026-08-09:
// "There is no JS physics at all"). This is what remains of the retired
// `./astro` subpath export, which shipped a JavaScript SGP4/SDP4 propagator,
// GMST/ECI->ECEF rotations and a probability-of-collision integral; all of that
// is gone as of 3.0.0 and belongs to `propagator/sgp4`, `foundation/frames` and
// `analysis/conjunction-assessment` reached through the space-data-module-sdk
// browser harness. Parsing element text is not propagating it, so it stays.
export { tleToOMM } from './format/tle';
export type { OmmRecord, TleLines } from './format/tle';
export * from './peer-directory';
export * from './peer-epm';
export * from './root-epm';
export {
  DEFAULT_THP_LANE_SPECS,
  buildThreatProfileRecord,
  buildDefaultThreatProfileRecords,
  canonicalThreatProfilePayload,
  signThreatProfileRecord,
  verifyThreatProfileSignature,
  decodeThreatProfileRecord,
} from './thp-lanes';
export type {
  ThreatPhenomenologySlug,
  ThreatReferenceInput,
  ThreatParameterInput,
  ThreatLaneSpec,
  ThreatLaneBuildOptions,
  BuiltThreatLane,
  ThreatSignatureVerificationResult,
} from './thp-lanes';
export {
  COMPUTE_INVOKE_PATH,
  COMPUTE_MODULES_PATH,
  COMPUTE_FALLBACK_HEADER,
  COMPUTE_MODULE_ID_HEADER,
  COMPUTE_WASM_SHA256_HEADER,
  COMPUTE_FALLBACK_BROWSER_LOCAL,
  ComputeOffloadError,
  extractFlatBufferFileIdentifier,
  encodeComputePivotRequest,
  areComputeFramesByteEqual,
  decodeQrpErrorFrame,
  decodeComputeOutputFrame,
  decodeTmxFrame,
  decodeCoaFrame,
  decodeDcoFrame,
  listRemoteComputeModules,
  invokeRemoteCompute,
  offloadModuleRun,
} from './compute-offload';
export type {
  ComputeExecutionHost,
  ComputeInputFrame,
  ComputePivotRequestOptions,
  QrpErrorSummary,
  ComputeOutputFrame,
  RemoteComputeModuleCapability,
  ListRemoteComputeModulesOptions,
  RemoteComputeCapabilitiesResult,
  ComputeNodeAttempt,
  OffloadModuleRunOptions,
  OffloadModuleRunResult,
  ComputeInvokeOptions,
  ComputeInvokeResult,
} from './compute-offload';
export {
  PUBLISH_CAPABILITIES_PATH,
  OPEN_PUBLISH_PATH_PREFIX,
  RAW_RECORD_PATH_PREFIX,
  DEFAULT_OPEN_MAX_RECORD_BYTES,
  computeRawRecordCidV1,
  listOpenPublishCapabilities,
  selectOpenPublishNodes,
  publishOpenRecord,
  readOpenRecordByCid,
} from './open-share';
export type {
  OpenPublishSchemaCapability,
  NodeOpenPublishCapabilities,
  ListOpenPublishCapabilitiesOptions,
  OpenShareAttempt,
  SelectedOpenPublishNode,
  PublishOpenRecordOptions,
  PublishOpenRecordResult,
  ReadOpenRecordByCidOptions,
  ReadOpenRecordByCidResult,
} from './open-share';
export {
  IDENTITY_SEED_LENGTH,
  loadOrCreateIdentity,
} from './node-identity';
export type {
  IdentityStore,
  LoadOrCreateIdentityOptions,
} from './node-identity';

// Peer-to-Peer Operations, Network Web Worker & Social SDK (#3321)
export {
  channelPresenceTopic,
  opsTopic,
  deriveInviteKey,
} from './channel-keys';
export * from './ops/index';
