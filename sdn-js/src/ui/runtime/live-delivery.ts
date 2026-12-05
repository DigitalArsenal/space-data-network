import { unwrapLicensingContentKey } from 'space-data-module-sdk/licensing';
import type { LicensingGrantMessage } from 'space-data-module-sdk/licensing';
import { createBrowserModuleHarness } from 'space-data-module-sdk/testing/browser';
import {
  decryptProtectedBytes,
  extractPublicationRecordCollection,
} from 'space-data-module-sdk/transport';

import { decryptPublicAesGcm } from '../../crypto/public-runtime';
import type {
  ModuleDeliveryEvent,
  ModuleDeliveryObserver,
} from '../../module-delivery';

/** The 96-byte HybridX25519MlKem768Seed content key and requester seed size. */
const HYBRID_SEED_BYTES = 96;

/**
 * A grant's wrapped content key as requestModuleGrant returns it: an $ENC
 * header (X25519_MLKEM768 + HKDF_SHA256 + AES_256_GCM, with KEM_CIPHERTEXT and
 * AUTH_TAG) and the GCM-encrypted $KMF payload.
 */
export interface WrappedContentKeyLike {
  keyBytes: Uint8Array;
  encryptedPayload?: Uint8Array;
  providerEphemeralPublicKey: Uint8Array;
  header?: {
    version?: number;
    keyExchange?: string;
    symmetric?: string;
    keyDerivation?: string;
    ephemeralPublicKey?: Uint8Array;
    nonceStart?: Uint8Array;
    recipientKeyId?: Uint8Array;
    context?: string;
    schemaHash?: Uint8Array;
    rootType?: string;
    timestamp?: number;
    kemCiphertext?: Uint8Array;
    authTag?: Uint8Array;
  };
  keyMaterialRootType?: string;
}

export interface LoadedModuleHarnessLike {
  invoke: (request: unknown) => Promise<unknown>;
  invokeDirect?: (request: unknown) => Promise<unknown>;
  runtime?: {
    surface?: 'direct' | 'command' | string;
  };
  memory?: WebAssembly.Memory;
  destroy?: () => void;
}

export interface LoadDecryptedModuleOptions {
  observer?: ModuleDeliveryObserver;
  sharedMemory?: boolean;
  initialMemoryBytes?: number;
  maximumMemoryBytes?: number;
  /**
   * BrowserHost capability adapters (ipfs/storage/pubsub/walletSign, e.g.
   * from createModuleHostCapabilityAdapters) granting the guest module host
   * capabilities. Forwarded as hostOptions.capabilityAdapters.
   */
  capabilityAdapters?: Record<string, unknown>;
  /** Extra BrowserHost options forwarded verbatim to the harness. */
  hostOptions?: Record<string, unknown>;
}

export interface GrantProtectedModuleBundleInput {
  grantResponseBytes: Uint8Array;
  encryptedBundleBytes?: Uint8Array;
}

export interface ClientDecryptLike {
  decryptArtifact(
    firstArg: {
      grantResponseBytes: Uint8Array;
      encryptedBundleBytes?: Uint8Array;
    },
    privateKey: Uint8Array,
  ): Promise<Uint8Array>;
}

function cloneBytes(bytes: Uint8Array): Uint8Array<ArrayBuffer> {
  return new Uint8Array(bytes);
}

/**
 * Open a grant's wrapped content key with the requester's 96-byte
 * X25519+ML-KEM-768 seed (SDK unwrapLicensingContentKey: hybrid decapsulate,
 * HKDF-SHA256, AES-256-GCM under the $ENC AAD) and return the 96-byte
 * HybridX25519MlKem768Seed content key the bundle is sealed to. Classical
 * (X25519 / AES-256-CTR) wraps and plaintext keys are refused.
 */
export async function unwrapGrantContentKey(
  wrappedContentKey: WrappedContentKeyLike,
  recipientPrivateKey: Uint8Array,
  observer?: ModuleDeliveryObserver,
): Promise<Uint8Array> {
  emit(observer, {
    stage: 'unwrap-start',
    timestamp: Date.now(),
  });

  if (recipientPrivateKey.length !== HYBRID_SEED_BYTES) {
    throw new Error(
      `grant content key unwrap requires the ${HYBRID_SEED_BYTES}-byte X25519+ML-KEM-768 requester seed, got ${recipientPrivateKey.length} bytes`,
    );
  }
  const rootType = normalizeRootType(
    wrappedContentKey.header?.rootType ?? wrappedContentKey.keyMaterialRootType,
  );
  if (rootType !== 'KMF') {
    throw new Error(`wrapped content key must carry a $KMF frame, got ${rootType || 'none'}`);
  }
  const encryptedPayload = wrappedContentKey.encryptedPayload?.slice();
  if (!encryptedPayload || encryptedPayload.length === 0) {
    throw new Error('wrapped content key payload missing');
  }
  const keyMaterial = await unwrapLicensingContentKey(
    { wrappedContentKey: { ...wrappedContentKey, encryptedPayload } } as unknown as LicensingGrantMessage,
    { recipientPrivateKey: cloneBytes(recipientPrivateKey) },
  );
  const keyBytes = keyMaterial.keyBytes.slice();
  emit(observer, {
    stage: 'unwrap-complete',
    timestamp: Date.now(),
    bytes: keyBytes.length,
  });
  return keyBytes;
}

/**
 * Decrypt a fetched module bundle with the content key it was sealed under.
 *
 * - A 96-byte HybridX25519MlKem768Seed content key (the licensing grant lane,
 *   stack #1652): the bundle is the SDK encryptBytesForRecipient protected blob
 *   (AES-256-GCM payload followed by its $REC trailer carrying the
 *   X25519_MLKEM768 $ENC record), opened with SDK decryptProtectedBytes. The
 *   AAD is the $ENC record's own, so no caller AAD is accepted.
 * - A 32-byte AES-256-GCM content key (the marketplace lane, whose key is
 *   itself delivered under a hybrid X25519+ML-KEM-768 wrap): the bundle is
 *   iv (12) || ciphertext || tag (16) under the caller's canonical AAD.
 *   Symmetric AES-256 is not a classical public-key fallback.
 */
export async function decryptEncryptedModuleBundle(
  encryptedBundleBytes: Uint8Array,
  contentKey: Uint8Array,
  aadOrObserver?: Uint8Array | ModuleDeliveryObserver,
  observer?: ModuleDeliveryObserver,
): Promise<Uint8Array> {
  const aadBytes = aadOrObserver instanceof Uint8Array ? aadOrObserver : undefined;
  const deliveryObserver = aadOrObserver instanceof Uint8Array ? observer : aadOrObserver;
  emit(deliveryObserver, {
    stage: 'decrypt-start',
    timestamp: Date.now(),
    bytes: encryptedBundleBytes.length,
  });

  let decryptedBundle: Uint8Array;
  if (contentKey.length === HYBRID_SEED_BYTES) {
    if (aadBytes) {
      throw new Error('a hybrid-sealed bundle is bound by its $ENC record AAD; no caller AAD is accepted');
    }
    // decryptProtectedBytes returns its input unchanged when there is no
    // $REC/$ENC trailer; an unprotected bundle is not a grant-protected module.
    if (!extractPublicationRecordCollection(encryptedBundleBytes)?.enc) {
      throw new Error('encrypted bundle carries no X25519_MLKEM768 $ENC record');
    }
    decryptedBundle = new Uint8Array(await decryptProtectedBytes({
      protectedBytes: cloneBytes(encryptedBundleBytes),
      recipientPrivateKey: cloneBytes(contentKey),
    }));
  } else if (contentKey.length === 32) {
    if (encryptedBundleBytes.length <= 28) {
      throw new Error('encrypted bundle must contain iv and authentication tag');
    }
    const iv = encryptedBundleBytes.subarray(0, 12);
    const ciphertext = encryptedBundleBytes.subarray(12);
    decryptedBundle = await decryptPublicAesGcm(
      cloneBytes(contentKey),
      cloneBytes(ciphertext),
      cloneBytes(iv),
      aadBytes ? cloneBytes(aadBytes) : undefined,
    );
  } else {
    throw new Error(
      `expected a ${HYBRID_SEED_BYTES}-byte X25519+ML-KEM-768 or 32-byte AES-256-GCM content key, got ${contentKey.length}`,
    );
  }
  emit(deliveryObserver, {
    stage: 'decrypt-complete',
    timestamp: Date.now(),
    bytes: decryptedBundle.length,
  });
  return decryptedBundle;
}

export async function decryptGrantProtectedModuleBundle(
  input: GrantProtectedModuleBundleInput,
  recipientPrivateKey: Uint8Array,
  clientDecrypt: ClientDecryptLike,
  observer?: ModuleDeliveryObserver,
): Promise<Uint8Array> {
  emit(observer, {
    stage: 'unwrap-start',
    timestamp: Date.now(),
  });
  if (input.grantResponseBytes.length === 0) {
    throw new Error('grant response bytes are required for client-decrypt');
  }
  if (recipientPrivateKey.length !== HYBRID_SEED_BYTES) {
    throw new Error(
      `client-decrypt requires the ${HYBRID_SEED_BYTES}-byte X25519+ML-KEM-768 requester seed, got ${recipientPrivateKey.length} bytes`,
    );
  }

  emit(observer, {
    stage: 'decrypt-start',
    timestamp: Date.now(),
    bytes: input.encryptedBundleBytes?.length ?? input.grantResponseBytes.length,
  });
  const decryptedBundle = await clientDecrypt.decryptArtifact(
    {
      grantResponseBytes: cloneBytes(input.grantResponseBytes),
      encryptedBundleBytes: input.encryptedBundleBytes
        ? cloneBytes(input.encryptedBundleBytes)
        : undefined,
    },
    cloneBytes(recipientPrivateKey),
  );
  emit(observer, {
    stage: 'decrypt-complete',
    timestamp: Date.now(),
    bytes: decryptedBundle.length,
  });
  return decryptedBundle;
}

export async function loadDecryptedModule(
  wasmBytes: Uint8Array,
  observerOrOptions?: ModuleDeliveryObserver | LoadDecryptedModuleOptions,
): Promise<LoadedModuleHarnessLike> {
  const options = normalizeLoadOptions(observerOrOptions);
  emit(options.observer, {
    stage: 'sdk-load-start',
    timestamp: Date.now(),
    bytes: wasmBytes.length,
  });
  const hostOptions =
    options.capabilityAdapters || options.hostOptions
      ? {
          ...options.hostOptions,
          ...(options.capabilityAdapters
            ? { capabilityAdapters: options.capabilityAdapters }
            : {}),
        }
      : undefined;
  const harness = await createBrowserModuleHarness({
    wasmSource: wasmBytes,
    sharedMemory: options.sharedMemory,
    initialMemoryBytes: options.initialMemoryBytes,
    maximumMemoryBytes: options.maximumMemoryBytes,
    ...(hostOptions ? { hostOptions } : {}),
  });
  emit(options.observer, {
    stage: 'sdk-load-complete',
    timestamp: Date.now(),
    bytes: wasmBytes.length,
  });
  return harness as LoadedModuleHarnessLike;
}

function normalizeLoadOptions(
  observerOrOptions?: ModuleDeliveryObserver | LoadDecryptedModuleOptions,
): LoadDecryptedModuleOptions {
  if (!observerOrOptions) {
    return {};
  }
  const options = observerOrOptions as LoadDecryptedModuleOptions;
  if (
    'sharedMemory' in options ||
    'initialMemoryBytes' in options ||
    'maximumMemoryBytes' in options ||
    'capabilityAdapters' in options ||
    'hostOptions' in options ||
    'observer' in options
  ) {
    return options;
  }
  return {
    observer: observerOrOptions as ModuleDeliveryObserver,
  };
}

export async function invokeLoadedModule<TResult = unknown>(
  harness: LoadedModuleHarnessLike,
  request: unknown,
  observer?: ModuleDeliveryObserver,
): Promise<TResult> {
  emit(observer, {
    stage: 'invoke-start',
    timestamp: Date.now(),
  });

  try {
    const invokeRequest = prepareInvokeRequest(harness, request);
    const invoke = shouldUseDirectExternalArena(harness, request) && harness.invokeDirect
      ? harness.invokeDirect
      : harness.invoke;
    const result = await invoke(invokeRequest);
    emit(observer, {
      stage: 'invoke-result',
      timestamp: Date.now(),
      detail: summarizeInvokeResult(result),
    });
    return result as TResult;
  } catch (error) {
    emit(observer, {
      stage: 'invoke-error',
      timestamp: Date.now(),
      error: formatUnknownError(error),
    });
    throw error;
  }
}

function shouldUseDirectExternalArena(harness: LoadedModuleHarnessLike, request: unknown): boolean {
  if (
    harness.runtime?.surface !== 'direct' ||
    !isSharedArrayBufferLike(harness.memory?.buffer)
  ) {
    return false;
  }
  return request !== null &&
    typeof request === 'object' &&
    !Array.isArray(request) &&
    !(request instanceof Uint8Array) &&
    !('externalArena' in request);
}

function isSharedArrayBufferLike(value: ArrayBufferLike | undefined): boolean {
  return value !== undefined &&
    typeof SharedArrayBuffer === 'function' &&
    (value instanceof SharedArrayBuffer ||
      Object.prototype.toString.call(value) === '[object SharedArrayBuffer]');
}

function prepareInvokeRequest(harness: LoadedModuleHarnessLike, request: unknown): unknown {
  if (!shouldUseDirectExternalArena(harness, request)) {
    return request;
  }
  return {
    ...(request as Record<string, unknown>),
    externalArena: harness.memory ? new Uint8Array(harness.memory.buffer) : new Uint8Array(0),
  };
}

function normalizeRootType(value: string | undefined): string {
  return String(value || '').trim().replace(/^\$/, '').toUpperCase();
}

function summarizeInvokeResult(result: unknown): string {
  if (!result || typeof result !== 'object') {
    return String(result);
  }

  const statusCode = Number((result as { statusCode?: unknown }).statusCode);
  if (Number.isFinite(statusCode)) {
    return `statusCode=${statusCode}`;
  }

  return 'invoke completed';
}

function emit(
  observer: ModuleDeliveryObserver | undefined,
  event: ModuleDeliveryEvent,
): void {
  observer?.onEvent?.(event);
}

function formatUnknownError(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
