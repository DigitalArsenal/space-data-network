/**
 * Type definitions for HD wallet cryptographic operations
 */

import type { HDWalletModule } from 'hd-wallet-wasm';

/**
 * Derived key result from HD derivation
 */
export interface DerivedKey {
  /** 32-byte private key (seed for Ed25519) */
  privateKey: Uint8Array;
  /** 32-byte chain code for further derivation */
  chainCode: Uint8Array;
}

/**
 * Full key pair with public key. For an SDN identity's signing key this is
 * ML-DSA-65: a 32-byte seed and a 1952-byte public key.
 */
export interface KeyPair {
  /** Private key (32-byte ML-DSA-65 seed for SDN signing keys) */
  privateKey: Uint8Array;
  /** Public key (1952-byte ML-DSA-65 key for SDN signing keys) */
  publicKey: Uint8Array;
}

/**
 * Encryption key pair (hybrid X25519+ML-KEM-768, SDS KeyExchange X25519_MLKEM768)
 */
export interface EncryptionKeyPair {
  /** 96-byte hybrid seed: X25519 scalar (32) || ML-KEM-768 seed (64) */
  privateKey: Uint8Array;
  /** 1216-byte hybrid public key: X25519 (32) || ML-KEM-768 (1184) */
  publicKey: Uint8Array;
}

/**
 * Secp256k1 identity key pair (for libp2p PeerID)
 */
export interface IdentityKeyPair {
  /** 32-byte secp256k1 private key */
  privateKey: Uint8Array;
  /** 33-byte compressed secp256k1 public key */
  publicKey: Uint8Array;
}

/**
 * Derived SDN identity
 */
export interface DerivedIdentity {
  /** BIP-44 account index */
  account: number;
  /** Secp256k1 identity key at m/44'/0'/account' (for libp2p PeerID) */
  identityKey: IdentityKeyPair;
  /** PeerID string derived from secp256k1 identity public key */
  peerId: string;
  /** BIP-32 xpub at m/44'/0'/account' */
  xpub: string;
  /** ML-DSA-65 signing key pair (sdn-pq-hd-purpose-v2 purpose 0; auth) */
  signingKey: KeyPair;
  /** X25519+ML-KEM-768 encryption key pair (sdn-pq-hd-purpose-v2 purpose 1) */
  encryptionKey: EncryptionKeyPair;
  /** Derivation path for identity key */
  identityKeyPath: string;
  /** Derivation path for signing key */
  signingKeyPath: string;
  /** Derivation path for encryption key */
  encryptionKeyPath: string;
}

/**
 * HD wallet initialization options
 */
export interface HDWalletOptions {
  /** Path to WASM file (optional, uses default paths if not provided) */
  wasmPath?: string;
  /**
   * The page's initialized hd-wallet-wasm module. sdn-js adopts it instead of
   * initializing its own, so the page holds one wallet instance.
   */
  module?: HDWalletModule;
}

/**
 * Mnemonic generation options
 */
export interface MnemonicOptions {
  /** Number of words (12, 15, 18, 21, or 24). Default: 24 */
  wordCount?: 12 | 15 | 18 | 21 | 24;
  /** Language for wordlist. Default: 'english' */
  language?: 'english' | 'japanese' | 'korean' | 'spanish' | 'chinese_simplified' | 'chinese_traditional' | 'french' | 'italian' | 'czech' | 'portuguese';
}

/**
 * Language codes for BIP-39 wordlists
 */
export const LanguageCode = {
  english: 0,
  japanese: 1,
  korean: 2,
  spanish: 3,
  chinese_simplified: 4,
  chinese_traditional: 5,
  french: 6,
  italian: 7,
  czech: 8,
  portuguese: 9,
} as const;

/**
 * SDN derivation constants
 */
export const SDNDerivation = {
  /** BIP-44 coin type (0 = Bitcoin, standard default) */
  COIN_TYPE: 0,
  /** Signing key purpose (change index 0) */
  SIGNING_PURPOSE: 0,
  /** Encryption key purpose (change index 1) */
  ENCRYPTION_PURPOSE: 1,
  /** Default BIP-44 purpose */
  BIP44_PURPOSE: 44,
} as const;

/**
 * Build SDN derivation path for identity key (secp256k1): m/44'/0'/account'
 */
export function buildIdentityPath(account: number): string {
  return `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'`;
}

/**
 * Build SDN derivation path for signing key
 */
export function buildSigningPath(account: number): string {
  return `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'/${SDNDerivation.SIGNING_PURPOSE}'/0'`;
}

/**
 * Build SDN derivation path for encryption key
 */
export function buildEncryptionPath(account: number): string {
  return `m/${SDNDerivation.BIP44_PURPOSE}'/${SDNDerivation.COIN_TYPE}'/${account}'/${SDNDerivation.ENCRYPTION_PURPOSE}'/0'`;
}
