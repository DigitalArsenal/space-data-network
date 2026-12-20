/**
 * EPM attestation (content signing + chain-binding proofs), served by the
 * host's hd-wallet-wasm runtime. sdn-js bundles none of it (stack #3255): each
 * function is a thin SYNCHRONOUS forward to the loaded runtime, so callers that
 * used the old re-export keep their signatures. The runtime must be loaded
 * first (`await initHDWallet()`, `await loadHDWalletRuntime()` or
 * `useHDWalletRuntime(ns)`); until then each call throws a clear error.
 */
import { requireHDWalletRuntime, type HDWalletRuntime } from './hd-wallet';

type Fn<K extends keyof HDWalletRuntime> = HDWalletRuntime[K] extends (...a: infer A) => infer R
  ? (...a: A) => R
  : never;
const forward = <K extends keyof HDWalletRuntime>(name: K): Fn<K> =>
  ((...args: unknown[]) =>
    (requireHDWalletRuntime()[name] as unknown as (...a: unknown[]) => unknown)(...args)) as Fn<K>;

export const buildCanonicalPayload = forward('buildCanonicalPayload');
export const buildEPMSigningContent = forward('buildEPMSigningContent');
export const signEPMContent = forward('signEPMContent');
export const verifyEPMSignature = forward('verifyEPMSignature');
export const buildBitcoinChainProof = forward('buildBitcoinChainProof');
export const buildEthereumChainProof = forward('buildEthereumChainProof');
export const buildSolanaChainProof = forward('buildSolanaChainProof');
export const buildAllChainProofs = forward('buildAllChainProofs');
export const verifyChainProof = forward('verifyChainProof');
export const verifyAllChainProofs = forward('verifyAllChainProofs');
