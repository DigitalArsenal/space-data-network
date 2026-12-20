/**
 * HD Wallet WASM Wrapper for sdn-js
 *
 * Re-exports from hd-wallet-wasm npm package with SDN-specific helpers.
 * Provides BIP-39 mnemonic generation, SLIP-10 key derivation,
 * pure ML-DSA-65 signing, and hybrid X25519+ML-KEM-768 encryption.
 */

import type { PqcAPI, HDWalletModule, Language } from 'hd-wallet-wasm';

/**
 * The wallet runtime is NEVER bundled into sdn-js (stack #3255): the host owns
 * the one hd-wallet-wasm. This module therefore has no static wallet import, so
 * loading sdn-js can never fail because the wallet cannot be resolved (a module
 * worker has no import map, and the catalog worker never needs a wallet). The
 * runtime is loaded lazily, by ONE rule:
 *
 *   - the host called useHDWalletRuntime(ns)  -> that module namespace;
 *   - else the host configured a URL          -> import(url)  (workers: the
 *     host's served copy, the same URL the page's import map resolves to);
 *   - else                                    -> import('hd-wallet-wasm'), the
 *     bare specifier (pages: the import map, the page's own module record;
 *     Node and bundlers: node_modules / the consumer's copy).
 *
 * Nothing falls back to anything else.
 */
export type HDWalletRuntime = typeof import('hd-wallet-wasm');

let walletRuntime: HDWalletRuntime | null = null;
let walletRuntimePromise: Promise<HDWalletRuntime> | null = null;
let walletRuntimeUrl: string | null = null;

/** Set where THIS realm loads the wallet runtime from (a worker's rule; pages and Node use the bare specifier). */
export function configureHDWalletRuntime(options: { url?: string | null }): void {
  walletRuntimeUrl = options.url ? String(options.url) : null;
  walletRuntimePromise = null;
  // A failed init (no resolvable wallet) must not stay failed once the host says where the wallet is.
  if (!hdWalletModule) moduleReady = null;
}

/** The URL this realm is configured to load the wallet runtime from, or null for the bare specifier. */
export function getHDWalletRuntimeUrl(): string | null {
  return walletRuntimeUrl;
}

/** Adopt the host's already-loaded runtime module namespace (the page's own `import * as wallet from 'hd-wallet-wasm'`). */
export function useHDWalletRuntime(runtime: HDWalletRuntime): void {
  walletRuntime = runtime;
  walletRuntimePromise = Promise.resolve(runtime);
}

/** Load (once) the host's wallet runtime module namespace. */
export function loadHDWalletRuntime(): Promise<HDWalletRuntime> {
  if (walletRuntime) return Promise.resolve(walletRuntime);
  if (!walletRuntimePromise) {
    const url = walletRuntimeUrl;
    walletRuntimePromise = (async () => {
      try {
        const loaded = (url
          ? await import(/* @vite-ignore */ /* webpackIgnore: true */ url)
          : await import('hd-wallet-wasm')) as HDWalletRuntime;
        walletRuntime = loaded;
        return loaded;
      } catch (cause) {
        walletRuntimePromise = null;
        throw new Error(
          url
            ? `sdn-js could not load the wallet runtime from ${url}.`
            : 'sdn-js could not resolve the bare specifier hd-wallet-wasm in this realm. A page resolves it through its import map; ' +
              'a worker has none, so the host must call configureHDWalletRuntime({ url }) with the served runtime URL.',
          { cause },
        );
      }
    })();
  }
  return walletRuntimePromise;
}

/** The loaded wallet runtime, synchronously. Throws until `await initHDWallet()` / loadHDWalletRuntime() / useHDWalletRuntime(). */
export function requireHDWalletRuntime(): HDWalletRuntime {
  if (!walletRuntime) {
    throw new Error('The wallet runtime is not loaded: await initHDWallet() (or loadHDWalletRuntime()) first.');
  }
  return walletRuntime;
}

// Wire enums of the wallet's ABI (hd-wallet-wasm Curve / Language); the e2e
// proves they equal the host runtime's own values.
const Curve = Object.freeze({ SECP256K1: 0, ED25519: 1, P256: 2, P384: 3, X25519: 4 } as const);

import {
  HDWalletOptions,
  MnemonicOptions,
  DerivedKey,
  KeyPair,
  IdentityKeyPair,
  DerivedIdentity,
  LanguageCode,
  SDNDerivation,
  buildIdentityPath,
  buildSigningPath,
  buildEncryptionPath,
} from './types';

export interface XpubDerivedPublicIdentityKeys {
  xpub: string;
  signingPublicKey: string;
  encryptionPublicKey: string;
  signingKeyPath: string;
  encryptionKeyPath: string;
}

interface HDWalletSlip10Module extends HDWalletModule {
  slip10?: {
    deriveEd25519Path(seed: Uint8Array, path: string): DerivedKey;
  };
}

interface HDWalletCurveExtensions extends HDWalletModule {
  curves: HDWalletModule['curves'] & {
    ed25519?: HDWalletModule['curves']['ed25519'] & {
      publicKeyFromSeed?(seed: Uint8Array): Uint8Array;
    };
    x25519?: HDWalletModule['curves']['x25519'] & {
      publicKey?(privateKey: Uint8Array): Uint8Array;
    };
  };
}

interface HDWalletNativeCryptoExtensions extends HDWalletModule {
  aesCtr?: {
    encrypt(key: Uint8Array, plaintext: Uint8Array, iv: Uint8Array): Uint8Array;
    decrypt(key: Uint8Array, ciphertext: Uint8Array, iv: Uint8Array): Uint8Array;
  };
}

// Module state
let hdWalletModule: HDWalletModule | null = null;
let moduleReady: Promise<void> | null = null;

/**
 * Initialize the HD wallet WASM module. `options.module` is the page's own
 * initialized hd-wallet-wasm module: sdn-js adopts it (and keeps it) instead
 * of initializing its bundled copy. Without it, the bundled copy's init()
 * shares the realm's instance of the same hd-wallet-wasm version.
 */
export async function initHDWallet(options: HDWalletOptions = {}): Promise<boolean> {
  if (options.module) {
    hdWalletModule = options.module;
    return true;
  }
  if (hdWalletModule) {
    return true;
  }

  if (moduleReady) {
    await moduleReady;
    return hdWalletModule !== null;
  }

  let resolveReady: () => void;
  moduleReady = new Promise<void>((resolve) => {
    resolveReady = resolve;
  });

  try {
    // The npm package handles WASM loading internally
    hdWalletModule = await (await loadHDWalletRuntime()).default();
    resolveReady!();
    return true;
  } catch (err) {
    console.error('Failed to load HD Wallet WASM:', err);
    resolveReady!();
    return false;
  }
}

/**
 * Check if HD wallet module is loaded
 */
export function isHDWalletAvailable(): boolean {
  return hdWalletModule !== null;
}

/**
 * Get the loaded module (throws if not loaded)
 */
/**
 * Adopt a wallet module the page has already initialized, instead of loading
 * a second copy. The node dashboard loads the wallet from /wallet-wasm/ for
 * sign-in; handing that instance here keeps the bundled module (megabytes of
 * WASM) out of its single-file build.
 */
export function useHDWalletModule(module: HDWalletModule): void {
  hdWalletModule = module;
}

function getModule(): HDWalletModule {
  if (!hdWalletModule) {
    throw new Error('HD Wallet WASM module not loaded - call initHDWallet() first');
  }
  return hdWalletModule;
}

async function getNativeCryptoModule(): Promise<HDWalletNativeCryptoExtensions> {
  const ready = await initHDWallet();
  if (!ready) {
    throw new Error('HD Wallet WASM native crypto module failed to initialize');
  }
  return getModule() as HDWalletNativeCryptoExtensions;
}

function concatBytes(...chunks: Uint8Array[]): Uint8Array {
  const length = chunks.reduce((sum, chunk) => sum + chunk.length, 0);
  const out = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.length;
  }
  return out;
}

function bytesToHex(bytes: Uint8Array): string {
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

function requireNonNegativeInteger(value: number, label: string): void {
  if (!Number.isInteger(value) || value < 0) {
    throw new Error(`${label} must be a non-negative integer`);
  }
}

function splitCiphertextAndTag(ciphertextAndTag: Uint8Array): {
  ciphertext: Uint8Array;
  tag: Uint8Array;
} {
  if (ciphertextAndTag.length < 16) {
    throw new Error('AES-GCM payload must include a 16-byte authentication tag');
  }
  return {
    ciphertext: ciphertextAndTag.slice(0, ciphertextAndTag.length - 16),
    tag: ciphertextAndTag.slice(ciphertextAndTag.length - 16),
  };
}

/**
 * Inject entropy for WASI environments
 */
export function injectEntropy(entropy: Uint8Array): void {
  getModule().injectEntropy(entropy);
}

/**
 * Check if entropy is available
 */
export function hasEntropy(): boolean {
  if (!hdWalletModule) return false;
  return hdWalletModule.getEntropyStatus() >= 2;
}

// =============================================================================
// Mnemonic Functions
// =============================================================================

/**
 * Map language option to Language enum
 */
function mapLanguage(language: MnemonicOptions['language']): Language {
  const langCode = LanguageCode[language ?? 'english'];
  return langCode as Language;
}

/**
 * Generate a new BIP-39 mnemonic phrase
 */
export async function generateMnemonic(options: MnemonicOptions = {}): Promise<string> {
  const module = getModule();
  const wordCount = options.wordCount ?? 24;
  const language = mapLanguage(options.language);
  return module.mnemonic.generate(wordCount, language);
}

/**
 * Validate a BIP-39 mnemonic phrase
 */
export async function validateMnemonic(
  mnemonic: string,
  language: MnemonicOptions['language'] = 'english'
): Promise<boolean> {
  const module = getModule();
  return module.mnemonic.validate(mnemonic, mapLanguage(language));
}

/**
 * Convert a mnemonic to a 64-byte seed using PBKDF2
 */
export async function mnemonicToSeed(
  mnemonic: string,
  passphrase: string = ''
): Promise<Uint8Array> {
  const module = getModule();
  return module.mnemonic.toSeed(mnemonic, passphrase);
}

// =============================================================================
// Key Derivation Functions
// =============================================================================

/**
 * Derive an Ed25519 key at the given path using SLIP-10
 */
export async function deriveEd25519Key(
  seed: Uint8Array,
  path: string
): Promise<DerivedKey> {
  const module = getModule() as HDWalletSlip10Module;

  if (seed.length !== 64) {
    throw new Error('Seed must be 64 bytes');
  }

  if (typeof module.slip10?.deriveEd25519Path === 'function') {
    return module.slip10.deriveEd25519Path(seed, path);
  }

  const masterKey = module.hdkey.fromSeed(seed, Curve.ED25519);
  const derived = masterKey.derivePath(path);

  const result: DerivedKey = {
    privateKey: derived.privateKey(),
    chainCode: derived.chainCode(),
  };

  // Clean up
  derived.wipe();
  masterKey.wipe();

  return result;
}

/**
 * Derive Ed25519 public key from a 32-byte seed
 */
export async function ed25519PublicKey(seed: Uint8Array): Promise<Uint8Array> {
  const module = getModule() as HDWalletCurveExtensions;

  if (seed.length !== 32) {
    throw new Error('Seed must be 32 bytes');
  }

  if (typeof module.curves.ed25519?.publicKeyFromSeed === 'function') {
    return module.curves.ed25519.publicKeyFromSeed(seed);
  }

  return module.curves.publicKeyFromPrivate(seed, Curve.ED25519);
}

/**
 * Derive a full Ed25519 key pair
 */
export async function deriveEd25519KeyPair(
  seed: Uint8Array,
  path: string
): Promise<KeyPair> {
  const derived = await deriveEd25519Key(seed, path);
  const publicKey = await ed25519PublicKey(derived.privateKey);

  return {
    privateKey: derived.privateKey,
    publicKey,
  };
}

/**
 * Derive X25519 public key from private key
 */
export async function x25519PublicKey(privateKey: Uint8Array): Promise<Uint8Array> {
  const module = getModule() as HDWalletCurveExtensions;

  if (privateKey.length !== 32) {
    throw new Error('Private key must be 32 bytes');
  }

  if (typeof module.curves.x25519?.publicKey === 'function') {
    return module.curves.x25519.publicKey(privateKey);
  }

  return module.curves.publicKeyFromPrivate(privateKey, Curve.X25519);
}

// =============================================================================
// Secp256k1 Key Derivation
// =============================================================================

/**
 * Derive a secp256k1 key pair at the given BIP-32 path
 */
export async function deriveSecp256k1Key(
  seed: Uint8Array,
  path: string
): Promise<IdentityKeyPair> {
  const module = getModule();

  if (seed.length !== 64) {
    throw new Error('Seed must be 64 bytes');
  }

  const masterKey = module.hdkey.fromSeed(seed, Curve.SECP256K1);
  const derived = masterKey.derivePath(path);

  try {
    return {
      privateKey: derived.privateKey(),
      publicKey: derived.publicKey(), // 33-byte compressed
    };
  } finally {
    derived.wipe();
    masterKey.wipe();
  }
}

/**
 * Derive a PeerID string from a secp256k1 compressed public key
 */
export function derivePeerIdFromPublicKey(publicKey: Uint8Array): string {
  const module = getModule();
  const peerIdBytes = module.libp2p.peerIdFromPublicKey(publicKey, Curve.SECP256K1);
  return module.libp2p.peerIdToString(peerIdBytes);
}

/**
 * Derive a PeerID string from an xpub
 */
export function derivePeerIdFromXpub(xpub: string): string {
  const module = getModule();
  return module.libp2p.peerIdFromXpub(xpub);
}

/**
 * Derive an IPNS hash from an xpub
 */
export function deriveIpnsHashFromXpub(xpub: string): string {
  const module = getModule();
  return module.libp2p.ipnsHashFromXpub(xpub);
}

/**
 * Derive the public signing and encryption identity keys advertised by an EPM
 * from an account xpub. These are BIP-44 public child derivations:
 * m/44'/0'/account'/0/index and m/44'/0'/account'/1/index.
 */
export async function derivePublicIdentityKeysFromXpub(
  xpub: string,
  account: number = 0,
  index: number = 0,
): Promise<XpubDerivedPublicIdentityKeys> {
  const ready = await initHDWallet();
  if (!ready) {
    throw new Error('HD Wallet WASM module failed to initialize');
  }
  const module = getModule();
  const trimmedXpub = String(xpub || '').trim();
  if (!trimmedXpub) {
    throw new Error('xpub is required');
  }
  requireNonNegativeInteger(account, 'account');
  requireNonNegativeInteger(index, 'index');

  let accountKey: ReturnType<typeof module.hdkey.fromXpub> | null = null;
  let signingChangeKey: ReturnType<typeof module.hdkey.fromXpub> | null = null;
  let signingKey: ReturnType<typeof module.hdkey.fromXpub> | null = null;
  let encryptionChangeKey: ReturnType<typeof module.hdkey.fromXpub> | null = null;
  let encryptionKey: ReturnType<typeof module.hdkey.fromXpub> | null = null;

  try {
    accountKey = module.hdkey.fromXpub(trimmedXpub);
    signingChangeKey = accountKey.deriveChild(SDNDerivation.SIGNING_PURPOSE);
    signingKey = signingChangeKey.deriveChild(index);
    encryptionChangeKey = accountKey.deriveChild(SDNDerivation.ENCRYPTION_PURPOSE);
    encryptionKey = encryptionChangeKey.deriveChild(index);

    return {
      xpub: trimmedXpub,
      signingPublicKey: bytesToHex(signingKey.publicKey()),
      encryptionPublicKey: bytesToHex(encryptionKey.publicKey()),
      signingKeyPath: `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'/${SDNDerivation.SIGNING_PURPOSE}/${index}`,
      encryptionKeyPath: `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'/${SDNDerivation.ENCRYPTION_PURPOSE}/${index}`,
    };
  } finally {
    encryptionKey?.wipe();
    encryptionChangeKey?.wipe();
    signingKey?.wipe();
    signingChangeKey?.wipe();
    accountKey?.wipe();
  }
}

// =============================================================================
// SDN Identity Functions
// =============================================================================

/**
 * Derive a complete SDN identity from a 64-byte BIP-39 seed.
 *
 * Post-quantum only (DigitalArsenal/spacedatanetwork-stack#1652): the signing
 * key is the ML-DSA-65 key of sdn-pq-hd-purpose-v2 purpose 0 (32-byte seed,
 * 1952-byte public key, 3309-byte signatures) and the encryption key is the
 * hybrid X25519+ML-KEM-768 key of purpose 1 (96-byte seed, 1216-byte public
 * key), byte-identical with sdn-server internal/pqcrypto.DeriveIdentity and
 * hd-wallet-wasm 2.3.0 pqc.sdnV2. Only the secp256k1 identity key (PeerID) and
 * the account xpub stay BIP-32.
 */
export async function deriveIdentity(
  seed: Uint8Array,
  account: number = 0
): Promise<DerivedIdentity> {
  const identityPath = buildIdentityPath(account);
  const signingPath = buildSigningPath(account);
  const encryptionPath = buildEncryptionPath(account);

  // Secp256k1 identity key (for PeerID)
  const identityKey = await deriveSecp256k1Key(seed, identityPath);
  const peerId = derivePeerIdFromPublicKey(identityKey.publicKey);
  const xpub = await deriveXPub(seed, account);

  const pq = await derivePqIdentity(seed, account);

  return {
    account,
    identityKey,
    peerId,
    xpub,
    // ML-DSA-65 signing key (auth, challenges, EPM)
    signingKey: {
      privateKey: pq.authSeed,
      publicKey: pq.authPublicKey,
    },
    // X25519+ML-KEM-768 encryption key
    encryptionKey: {
      privateKey: pq.encryptionSeed,
      publicKey: pq.encryptionPublicKey,
    },
    identityKeyPath: identityPath,
    signingKeyPath: signingPath,
    encryptionKeyPath: encryptionPath,
  };
}

/**
 * Derive a deterministic account xpub from the seed.
 *
 * Path: m/44'/0'/{account}'
 */
export async function deriveXPub(
  seed: Uint8Array,
  account: number = 0,
): Promise<string> {
  const module = getModule();

  if (seed.length !== 64) {
    throw new Error('Seed must be 64 bytes');
  }

  const accountPath = `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'`;

  let masterKey: ReturnType<typeof module.hdkey.fromSeed> | null = null;
  let accountKey: ReturnType<typeof module.hdkey.fromSeed> | null = null;
  let neuteredKey: ReturnType<typeof module.hdkey.fromSeed> | null = null;

  try {
    masterKey = module.hdkey.fromSeed(seed, Curve.SECP256K1);
    accountKey = masterKey.derivePath(accountPath);
    neuteredKey = accountKey.neutered();
    return neuteredKey.toXpub();
  } finally {
    neuteredKey?.wipe();
    accountKey?.wipe();
    masterKey?.wipe();
  }
}

/**
 * Create identity from mnemonic (convenience function)
 */
export async function identityFromMnemonic(
  mnemonic: string,
  passphrase: string = '',
  account: number = 0
): Promise<DerivedIdentity> {
  const isValid = await validateMnemonic(mnemonic);
  if (!isValid) {
    throw new Error('Invalid mnemonic phrase');
  }

  const seed = await mnemonicToSeed(mnemonic, passphrase);
  return deriveIdentity(seed, account);
}

// =============================================================================
// Signing Functions: pure ML-DSA-65 only
// =============================================================================

/**
 * Sign a message with pure ML-DSA-65 (FIPS 204, empty context, deterministic;
 * Go pqcrypto.MLDSA65Sign). `privateKey` is the 32-byte ML-DSA-65 seed. There
 * is no Ed25519 path: a 64-byte (Ed25519 seed || public key) key is refused.
 */
export async function sign(
  privateKey: Uint8Array,
  message: Uint8Array
): Promise<Uint8Array> {
  if (privateKey.length !== MLDSA_SEED_SIZE) {
    throw new ClassicalRefusedError(`a ${privateKey.length}-byte signing key (ML-DSA-65 needs a ${MLDSA_SEED_SIZE}-byte seed)`);
  }
  return mlDsa65Sign(privateKey, message);
}

/**
 * Verify a pure ML-DSA-65 signature (1952-byte public key, 3309-byte
 * signature). A 32-byte Ed25519 key or 64-byte signature is refused with
 * ClassicalRefusedError; any other size or a bad signature returns false.
 */
export async function verify(
  publicKey: Uint8Array,
  message: Uint8Array,
  signature: Uint8Array
): Promise<boolean> {
  if (publicKey.length === 32 || signature.length === 64) {
    throw new ClassicalRefusedError('an Ed25519 signature');
  }
  if (publicKey.length !== MLDSA65_PUBLIC_KEY_SIZE || signature.length !== MLDSA65_SIGNATURE_SIZE) {
    return false;
  }
  return (await pqc()).mlDsa.verify(65, publicKey, message, signature);
}

/**
 * Explicit Ed25519 signing, ONLY for wire formats whose Go peer still verifies
 * Ed25519 and that have not moved to ML-DSA-65 yet: channel messages
 * (sdn-server internal/channelkeys, "SDN-CHN-MSG") and PNM announcements
 * (SIGNATURE_TYPE "Ed25519", sdn-server storefront.VerifyListingPNM). Identity,
 * module delivery, EPM and auth use {@link sign}/{@link verify} (ML-DSA-65).
 */
export async function ed25519Sign(
  privateKey: Uint8Array,
  message: Uint8Array
): Promise<Uint8Array> {
  const module = getModule();
  const seed = privateKey.length === 64 ? privateKey.slice(0, 32) : privateKey;
  if (seed.length !== 32) {
    throw new Error('Ed25519 private key must be 32 or 64 bytes');
  }
  return module.curves.ed25519.sign(message, seed);
}

/** Explicit Ed25519 verification for the same wire formats as {@link ed25519Sign}. */
export async function ed25519Verify(
  publicKey: Uint8Array,
  message: Uint8Array,
  signature: Uint8Array
): Promise<boolean> {
  const module = getModule();
  if (publicKey.length !== 32) {
    throw new Error('Ed25519 public key must be 32 bytes');
  }
  if (signature.length !== 64) {
    throw new Error('Ed25519 signature must be 64 bytes');
  }
  return module.curves.ed25519.verify(message, signature, publicKey);
}

// =============================================================================
// ECDH / Encryption Functions (Backward Compatible)
// =============================================================================

/**
 * Perform X25519 key exchange
 */
export async function x25519ECDH(
  privateKey: Uint8Array,
  publicKey: Uint8Array
): Promise<Uint8Array> {
  const module = getModule();

  if (privateKey.length !== 32 || publicKey.length !== 32) {
    throw new Error('Keys must be 32 bytes');
  }

  return module.curves.x25519.ecdh(privateKey, publicKey);
}

/**
 * secp256k1 ECDH — returns the raw X coordinate of the shared point (RFC 5903),
 * matching Go decred GenerateSharedSecret and CryptoPP ECDH<ECP>.Agree (used
 * by the unified ECIES). privateKey 32 bytes; publicKey 33 bytes compressed.
 */
export async function secp256k1ECDH(
  privateKey: Uint8Array,
  publicKey: Uint8Array
): Promise<Uint8Array> {
  const module = getModule();
  if (typeof module.curves.secp256k1?.ecdh !== 'function') {
    throw new Error('HD Wallet WASM secp256k1 ECDH is unavailable');
  }
  const shared = module.curves.secp256k1.ecdh(privateKey, publicKey);
  if (shared.length === 32) return shared;
  const padded = new Uint8Array(32);
  padded.set(shared, 32 - shared.length);
  return padded;
}

/** secp256k1 compressed public key (33 bytes) from a 32-byte private key. */
export async function secp256k1PublicKey(privateKey: Uint8Array): Promise<Uint8Array> {
  const module = getModule();
  return module.curves.publicKeyFromPrivate(privateKey, Curve.SECP256K1);
}

/**
 * Encrypt data using AES-GCM in the HD wallet WASM native crypto backend.
 */
export async function encrypt(key: Uint8Array, plaintext: Uint8Array): Promise<Uint8Array> {
  const iv = randomBytes(12);
  const encrypted = await aesGcmEncryptWithIv(key, plaintext, iv);
  return concatBytes(iv, encrypted);
}

/**
 * Decrypt data using AES-GCM in the HD wallet WASM native crypto backend.
 */
export async function decrypt(key: Uint8Array, ciphertext: Uint8Array): Promise<Uint8Array> {
  const iv = ciphertext.slice(0, 12);
  const encrypted = ciphertext.slice(12);
  return aesGcmDecryptWithIv(key, encrypted, iv);
}

/**
 * Encrypt bytes using ECDH-derived shared secret (backward compatible)
 */
export async function encryptBytes(
  message: Uint8Array,
  recipientPubKey: Uint8Array,
  senderPrivKey: Uint8Array
): Promise<Uint8Array> {
  const sharedSecret = await x25519ECDH(senderPrivKey, recipientPubKey);
  return encrypt(sharedSecret, message);
}

/**
 * Decrypt bytes using ECDH-derived shared secret (backward compatible)
 */
export async function decryptBytes(
  encrypted: Uint8Array,
  senderPubKey: Uint8Array,
  recipientPrivKey: Uint8Array
): Promise<Uint8Array> {
  const sharedSecret = await x25519ECDH(recipientPrivKey, senderPubKey);
  return decrypt(sharedSecret, encrypted);
}

// =============================================================================
// Utility Functions
// =============================================================================

/**
 * Generate random bytes
 */
export function randomBytes(length: number): Uint8Array {
  const bytes = new Uint8Array(length);
  crypto.getRandomValues(bytes);
  return bytes;
}

/**
 * Generate a random 32-byte encryption key
 */
export function generateKey(): Uint8Array {
  return randomBytes(32);
}

/**
 * Compute SHA-256 hash
 */
export async function sha256(data: Uint8Array): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  return module.utils.sha256(data);
}

/**
 * Compute SHA-512 hash.
 */
export async function sha512(data: Uint8Array): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  return module.utils.sha512(data);
}

/**
 * Derive bytes with HKDF-SHA256 in the native WASM backend.
 */
export async function hkdfSha256(
  inputKeyMaterial: Uint8Array,
  salt: Uint8Array,
  info: Uint8Array,
  length: number,
): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  return module.utils.hkdf(inputKeyMaterial, salt, info, length);
}

/**
 * Derive bytes with PBKDF2-SHA256 in the native WASM backend.
 */
export async function pbkdf2Sha256(
  password: Uint8Array,
  salt: Uint8Array,
  iterations: number,
  length: number,
): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  return module.utils.pbkdf2(password, salt, iterations, length);
}

/**
 * Encrypt using AES-GCM with a caller-provided IV in the native WASM backend.
 * The returned bytes are ciphertext || tag.
 */
export async function aesGcmEncryptWithIv(
  key: Uint8Array,
  plaintext: Uint8Array,
  iv: Uint8Array,
  aad = new Uint8Array(0),
): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  const encrypted = module.utils.aesGcm.encrypt(key, plaintext, iv, aad);
  return concatBytes(encrypted.ciphertext, encrypted.tag);
}

/**
 * Decrypt ciphertext || tag with AES-GCM in the native WASM backend.
 */
export async function aesGcmDecryptWithIv(
  key: Uint8Array,
  ciphertextAndTag: Uint8Array,
  iv: Uint8Array,
  aad = new Uint8Array(0),
): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  const { ciphertext, tag } = splitCiphertextAndTag(ciphertextAndTag);
  return module.utils.aesGcm.decrypt(key, ciphertext, tag, iv, aad);
}

/**
 * Decrypt AES-CTR bytes in the native WASM backend.
 */
export async function aesCtrDecryptWithIv(
  key: Uint8Array,
  ciphertext: Uint8Array,
  iv: Uint8Array,
): Promise<Uint8Array> {
  const module = await getNativeCryptoModule();
  if (typeof module.aesCtr?.decrypt !== 'function') {
    throw new Error('HD Wallet WASM AES-CTR decrypt API is unavailable');
  }
  return module.aesCtr.decrypt(key, ciphertext, iv);
}

// ---------------------------------------------------------------------------
// Post-quantum primitives (hd-wallet-wasm 2.3.0; DigitalArsenal/
// spacedatanetwork-stack#1629). Byte-identical to sdn-server
// internal/pqcrypto: hybrid X25519+ML-KEM-768 with the X-Wing combiner of Go
// 1.26 crypto/hpke.MLKEM768X25519() in SDS key order (X25519 first), and pure
// ML-DSA (empty context). Signatures here are deterministic, like Go's.
// ---------------------------------------------------------------------------


export const X25519_SIZE = 32;
export const MLKEM768_CIPHERTEXT_SIZE = 1088;
export const HYBRID_PUBLIC_KEY_SIZE = 1216;
export const HYBRID_SEED_SIZE = 96;
export const HYBRID_CIPHERTEXT_SIZE = 1120;
export const MLDSA_SEED_SIZE = 32;
export const MLDSA65_PUBLIC_KEY_SIZE = 1952;
export const MLDSA65_SIGNATURE_SIZE = 3309;
export const MLDSA87_PUBLIC_KEY_SIZE = 2592;
export const MLDSA87_SIGNATURE_SIZE = 4627;
export const PQ_IDENTITY_SCHEME = 'sdn-pq-hd-purpose-v2';

/** Raised for every classical-only key, signature or envelope: there is no fallback. */
export class ClassicalRefusedError extends Error {
  readonly code = 'classical_refused';
  constructor(what: string) {
    super(`${what}: classical-only cryptography refused; SDN requires X25519_MLKEM768 and ML-DSA-65`);
    this.name = 'ClassicalRefusedError';
  }
}

async function pqc(): Promise<PqcAPI> {
  const module = (await getNativeCryptoModule()) as unknown as { pqc?: PqcAPI };
  if (!module.pqc) throw new Error('HD Wallet WASM post-quantum API is unavailable (hd-wallet-wasm >= 2.3.0 required)');
  return module.pqc;
}

/** The 1216-byte hybrid public key for a 96-byte seed. */
export async function hybridPublicKey(seed: Uint8Array): Promise<Uint8Array> {
  if (seed.length !== HYBRID_SEED_SIZE) throw new ClassicalRefusedError(`a ${seed.length}-byte encryption seed`);
  return (await pqc()).hybrid.keygen(seed);
}

/** A new 96-byte hybrid seed and its public key. */
export async function generateHybrid(): Promise<{ seed: Uint8Array; publicKey: Uint8Array }> {
  const seed = randomBytes(HYBRID_SEED_SIZE);
  return { seed, publicKey: await hybridPublicKey(seed) };
}

export async function hybridEncapsulate(
  publicKey: Uint8Array,
  eseed?: Uint8Array,
): Promise<{ ciphertext: Uint8Array; sharedSecret: Uint8Array }> {
  if (publicKey.length !== HYBRID_PUBLIC_KEY_SIZE) throw new ClassicalRefusedError(`a ${publicKey.length}-byte recipient key`);
  return (await pqc()).hybrid.encapsulate(publicKey, eseed ?? null);
}

export async function hybridDecapsulate(seed: Uint8Array, ciphertext: Uint8Array): Promise<Uint8Array> {
  if (seed.length !== HYBRID_SEED_SIZE) throw new ClassicalRefusedError(`a ${seed.length}-byte recipient seed`);
  if (ciphertext.length !== HYBRID_CIPHERTEXT_SIZE) throw new Error(`hybrid ciphertext must be ${HYBRID_CIPHERTEXT_SIZE} bytes`);
  return (await pqc()).hybrid.decapsulate(seed, ciphertext);
}

export async function mlDsa65PublicKey(seed: Uint8Array): Promise<Uint8Array> {
  if (seed.length !== MLDSA_SEED_SIZE) throw new Error('ML-DSA seed must be 32 bytes');
  return (await pqc()).mlDsa.keygen(65, seed);
}

/** Pure ML-DSA-65, deterministic, empty context (Go pqcrypto.MLDSA65Sign). */
export async function mlDsa65Sign(seed: Uint8Array, message: Uint8Array): Promise<Uint8Array> {
  if (seed.length !== MLDSA_SEED_SIZE) throw new Error('ML-DSA seed must be 32 bytes');
  return (await pqc()).mlDsa.sign(65, seed, message, { deterministic: true });
}

/**
 * Verify pure ML-DSA, the level chosen by the key size. A 32/33/65-byte key or
 * a 64-byte signature is classical and refused.
 */
export async function mlDsaVerify(publicKey: Uint8Array, message: Uint8Array, signature: Uint8Array): Promise<'ML-DSA-65' | 'ML-DSA-87'> {
  if (publicKey.length === 32 || publicKey.length === 33 || publicKey.length === 65 || signature.length === 64) {
    throw new ClassicalRefusedError('an Ed25519/secp256k1 signature');
  }
  const api = await pqc();
  if (publicKey.length === MLDSA65_PUBLIC_KEY_SIZE && signature.length === MLDSA65_SIGNATURE_SIZE) {
    if (api.mlDsa.verify(65, publicKey, message, signature)) return 'ML-DSA-65';
  } else if (publicKey.length === MLDSA87_PUBLIC_KEY_SIZE && signature.length === MLDSA87_SIGNATURE_SIZE) {
    if (api.mlDsa.verify(87, publicKey, message, signature)) return 'ML-DSA-87';
  }
  throw new Error('ML-DSA signature does not verify');
}

export interface PqIdentity {
  account: number;
  authSeed: Uint8Array;
  encryptionSeed: Uint8Array;
  publicationSeed: Uint8Array;
  authPublicKey: Uint8Array;
  encryptionPublicKey: Uint8Array;
  publicationPublicKey: Uint8Array;
}

/** sdn-pq-hd-purpose-v2 from a 64-byte BIP-39 master seed (Go pqcrypto.DeriveIdentity). */
export async function derivePqIdentity(masterSeed: Uint8Array, account = 0): Promise<PqIdentity> {
  const api = await pqc();
  const pub = api.sdnV2.publicIdentity(masterSeed, account);
  return {
    account,
    authSeed: api.sdnV2.deriveSeed(masterSeed, account, 0),
    encryptionSeed: api.sdnV2.deriveSeed(masterSeed, account, 1),
    publicationSeed: api.sdnV2.deriveSeed(masterSeed, account, 2),
    authPublicKey: pub.authentication.publicKey,
    encryptionPublicKey: pub.encryption.publicKey,
    publicationPublicKey: pub.publication.publicKey,
  };
}
