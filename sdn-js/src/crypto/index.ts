/**
 * SDN Crypto Module
 *
 * Unified cryptographic operations using hd-wallet-wasm.
 * Provides HD wallet functionality plus backward-compatible crypto APIs.
 */

// Re-export types
export type {
  HDWalletOptions,
  MnemonicOptions,
  DerivedKey,
  KeyPair,
  IdentityKeyPair,
  EncryptionKeyPair,
  DerivedIdentity,
} from './types';

export type { XpubDerivedPublicIdentityKeys } from './hd-wallet';

export {
  LanguageCode,
  SDNDerivation,
  buildIdentityPath,
  buildSigningPath,
  buildEncryptionPath,
} from './types';

// Re-export HD wallet functions
export {
  // Initialization
  initHDWallet,
  configureHDWalletRuntime,
  getHDWalletRuntimeUrl,
  useHDWalletRuntime,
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
} from './hd-wallet';

// Default export for convenience
import * as hdWallet from './hd-wallet';
export default hdWallet;
