import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

const { createBrowserModuleHarness } = vi.hoisted(() => ({
  createBrowserModuleHarness: vi.fn(async () => ({
    invoke: vi.fn(async () => ({
      statusCode: 0,
      outputs: [],
    })),
  })),
}));

const { decryptPublicAesGcm } = vi.hoisted(() => ({
  decryptPublicAesGcm: vi.fn(async () => new TextEncoder().encode('live bundle')),
}));

vi.mock('space-data-module-sdk/testing/browser', () => ({
  createBrowserModuleHarness,
}));

vi.mock('../../crypto/public-runtime', () => {
  return {
    decryptPublicAesGcm,
  };
});

import { wrapLicensingContentKey } from 'space-data-module-sdk/licensing';
import { encryptBytesForRecipient } from 'space-data-module-sdk/transport';

import { generateHybrid, hybridPublicKey, initHDWallet } from '../../crypto/hd-wallet';
import {
  decryptGrantProtectedModuleBundle,
  decryptEncryptedModuleBundle,
  invokeLoadedModule,
  loadDecryptedModule,
  unwrapGrantContentKey,
} from './live-delivery';

async function wrappedGrantKey(contentKey: Uint8Array, recipientPublicKey: Uint8Array) {
  const wrapped = await wrapLicensingContentKey({
    contentKey,
    contentKeyId: 'com.example.module:1.0.0',
    recipientPublicKey,
    context: 'space-data-network/module-delivery/grant/v1',
  });
  const header = wrapped.header as Record<string, unknown> & { ephemeralPublicKey: Uint8Array };
  return {
    keyBytes: new Uint8Array(),
    encryptedPayload: wrapped.encryptedPayload,
    providerEphemeralPublicKey: header.ephemeralPublicKey,
    header,
    keyMaterialRootType: '$KMF',
  };
}

describe('live-delivery', () => {
  beforeAll(async () => {
    await initHDWallet();
  });

  beforeEach(() => {
    createBrowserModuleHarness.mockClear();
    decryptPublicAesGcm.mockClear();
  });

  it('unwraps hybrid-wrapped grant content keys and emits decrypt/load/invoke lifecycle events', async () => {
    const requester = await generateHybrid();
    const grantContentKey = new Uint8Array(96).map((_, i) => (i * 5 + 2) & 0xff);
    // The marketplace lane's 32-byte AES-256-GCM key (decryptPublicAesGcm is mocked).
    const contentKey = new Uint8Array(32).fill(4);
    const deliveryEvents: string[] = [];

    const unwrapped = await unwrapGrantContentKey(
      await wrappedGrantKey(grantContentKey, requester.publicKey),
      requester.seed,
      {
        onEvent(event) {
          deliveryEvents.push(event.stage);
        },
      },
    );

    expect(unwrapped).toEqual(grantContentKey);

    const encryptedBundleBytes = new Uint8Array(12 + 4 + 16);
    encryptedBundleBytes.set(new Uint8Array(12).fill(1), 0);
    encryptedBundleBytes.set(new Uint8Array(20).fill(2), 12);
    const decryptedBundle = await decryptEncryptedModuleBundle(
      encryptedBundleBytes,
      contentKey,
      new TextEncoder().encode('listing=protected-od;grant=g1;epoch=e1'),
      {
        onEvent(event) {
          deliveryEvents.push(event.stage);
        },
      },
    );

    expect(new TextDecoder().decode(decryptedBundle)).toBe('live bundle');
    expect(decryptPublicAesGcm).toHaveBeenCalledWith(
      contentKey,
      new Uint8Array(20).fill(2),
      new Uint8Array(12).fill(1),
      new TextEncoder().encode('listing=protected-od;grant=g1;epoch=e1'),
    );

    const harness = await loadDecryptedModule(new Uint8Array([0, 97, 115, 109]), {
      onEvent(event) {
        deliveryEvents.push(event.stage);
      },
    });
    const response = await invokeLoadedModule(
      harness,
      { methodId: 'echo', inputs: [] },
      {
        onEvent(event) {
          deliveryEvents.push(event.stage);
        },
      },
    );

    expect(response.statusCode).toBe(0);
    expect(createBrowserModuleHarness).toHaveBeenCalledTimes(1);
    expect(deliveryEvents).toEqual([
      'unwrap-start',
      'unwrap-complete',
      'decrypt-start',
      'decrypt-complete',
      'sdk-load-start',
      'sdk-load-complete',
      'invoke-start',
      'invoke-result',
    ]);
  });

  it('uses direct external arena invocation for shared direct-surface SDK harnesses', async () => {
    const invoke = vi.fn(async () => ({ statusCode: 1, outputs: [] }));
    const invokeDirect = vi.fn(async () => ({ statusCode: 0, outputs: [] }));
    const memory = new WebAssembly.Memory({ initial: 1, maximum: 1, shared: true });
    const response = await invokeLoadedModule(
      {
        runtime: { surface: 'direct' },
        memory,
        invoke,
        invokeDirect,
      },
      { methodId: 'echo', inputs: [] },
    );

    expect(response.statusCode).toBe(0);
    expect(invoke).not.toHaveBeenCalled();
    expect(invokeDirect).toHaveBeenCalledTimes(1);
    expect(invokeDirect.mock.calls[0]?.[0]).toMatchObject({
      methodId: 'echo',
      inputs: [],
      externalArena: expect.any(Uint8Array),
    });
    expect((invokeDirect.mock.calls[0]?.[0] as { externalArena: Uint8Array }).externalArena.buffer).toBe(memory.buffer);
  });

  it('uses serialized direct invocation for portable single-thread module memory', async () => {
    const invoke = vi.fn(async () => ({ statusCode: 0, outputs: [] }));
    const invokeDirect = vi.fn(async () => ({ statusCode: 1, outputs: [] }));
    const request = { methodId: 'echo', inputs: [] };
    const response = await invokeLoadedModule(
      {
        runtime: { surface: 'direct' },
        memory: new WebAssembly.Memory({ initial: 1 }),
        invoke,
        invokeDirect,
      },
      request,
    );

    expect(response.statusCode).toBe(0);
    expect(invoke).toHaveBeenCalledWith(request);
    expect(invokeDirect).not.toHaveBeenCalled();
  });

  it('fails closed for non-$KMF wraps, classical seeds, plaintext keys and the wrong seed', async () => {
    const requester = await generateHybrid();
    await expect(
      unwrapGrantContentKey(
        {
          keyBytes: new Uint8Array(),
          encryptedPayload: new Uint8Array([1, 2, 3]),
          providerEphemeralPublicKey: new Uint8Array(32).fill(3),
          keyMaterialRootType: 'REC',
          header: {
            context: 'space-data-network/module-delivery/grant/v1',
            rootType: 'REC',
          },
        },
        requester.seed,
      ),
    ).rejects.toThrow(/\$KMF frame/);

    const wrapped = await wrappedGrantKey(new Uint8Array(96).fill(9), requester.publicKey);
    // A classical 32-byte X25519 requester key is refused.
    await expect(unwrapGrantContentKey(wrapped, new Uint8Array(32).fill(7))).rejects.toThrow(/96-byte/);
    // A plaintext key in the grant is never taken at face value.
    await expect(
      unwrapGrantContentKey({ ...wrapped, keyBytes: new Uint8Array(96).fill(1) }, (await generateHybrid()).seed),
    ).rejects.toThrow();
    // Another requester's seed cannot open the wrap.
    await expect(unwrapGrantContentKey(wrapped, (await generateHybrid()).seed)).rejects.toThrow();
  });

  it('decrypts a bundle sealed to the 96-byte hybrid content key and refuses untrailed bytes', async () => {
    const contentKey = new Uint8Array(96).map((_, i) => (i * 11 + 4) & 0xff);
    const plaintext = new TextEncoder().encode('protected wasm bundle');
    const envelope = await encryptBytesForRecipient({
      plaintext,
      recipientPublicKey: await hybridPublicKey(contentKey),
    }) as { protectedBlobBase64: string };
    const bundle = new Uint8Array(Buffer.from(envelope.protectedBlobBase64, 'base64'));

    expect(await decryptEncryptedModuleBundle(bundle, contentKey)).toEqual(plaintext);
    expect(decryptPublicAesGcm).not.toHaveBeenCalled();
    await expect(
      decryptEncryptedModuleBundle(bundle, new Uint8Array(96).fill(1)),
    ).rejects.toThrow();
    await expect(
      decryptEncryptedModuleBundle(new Uint8Array(64).fill(2), contentKey),
    ).rejects.toThrow(/no X25519_MLKEM768 \$ENC record/);
    await expect(
      decryptEncryptedModuleBundle(bundle, contentKey, new Uint8Array([1])),
    ).rejects.toThrow(/no caller AAD/);
    await expect(
      decryptEncryptedModuleBundle(bundle, new Uint8Array(64).fill(1)),
    ).rejects.toThrow(/content key/);
  });

  it('routes encrypted REC/KMF grants through client-decrypt for browser artifact decryption', async () => {
    const decryptArtifact = vi.fn(async () => new TextEncoder().encode('protected wasm'));
    const grantResponseBytes = new Uint8Array([1, 2, 3, 4]);
    const encryptedBundleBytes = new Uint8Array([5, 6, 7, 8]);
    const recipientPrivateKey = new Uint8Array(96).fill(7);
    const events: string[] = [];

    const decrypted = await decryptGrantProtectedModuleBundle(
      {
        grantResponseBytes,
        encryptedBundleBytes,
      },
      recipientPrivateKey,
      { decryptArtifact },
      {
        onEvent(event) {
          events.push(event.stage);
        },
      },
    );

    expect(new TextDecoder().decode(decrypted)).toBe('protected wasm');
    expect(decryptArtifact).toHaveBeenCalledWith(
      {
        grantResponseBytes,
        encryptedBundleBytes,
      },
      recipientPrivateKey,
    );
    expect(events).toEqual(['unwrap-start', 'decrypt-start', 'decrypt-complete']);
  });

  it('fails closed when client-decrypt rejects a tampered grant envelope', async () => {
    const decryptArtifact = vi.fn(async () => {
      throw new Error('invalid grant envelope authentication tag');
    });
    const events: string[] = [];

    await expect(
      decryptGrantProtectedModuleBundle(
        {
          grantResponseBytes: new Uint8Array([1, 2, 3, 4]),
          encryptedBundleBytes: new Uint8Array([5, 6, 7, 8]),
        },
        new Uint8Array(96).fill(7),
        { decryptArtifact },
        {
          onEvent(event) {
            events.push(event.stage);
          },
        },
      ),
    ).rejects.toThrow(/invalid grant envelope authentication tag/);

    expect(decryptArtifact).toHaveBeenCalledTimes(1);
    expect(events).toEqual(['unwrap-start', 'decrypt-start']);
  });

  it('rejects undersized encrypted bundle payloads before decrypting', async () => {
    await expect(
      decryptEncryptedModuleBundle(
        new Uint8Array(28),
        new Uint8Array(32).fill(4),
        undefined,
      ),
    ).rejects.toThrow(/iv and authentication tag/);
    expect(decryptPublicAesGcm).not.toHaveBeenCalled();
  });

  it('passes canonical grant AAD into AES-GCM so tampered delivery metadata fails closed', async () => {
    const encryptedBundleBytes = new Uint8Array(12 + 4 + 16);
    const aad = new TextEncoder().encode('listing=protected-od;grant=g1;epoch=e1');
    decryptPublicAesGcm.mockRejectedValueOnce(new Error('authentication failed'));

    await expect(
      decryptEncryptedModuleBundle(
        encryptedBundleBytes,
        new Uint8Array(32).fill(4),
        aad,
      ),
    ).rejects.toThrow(/authentication failed/);
    expect(decryptPublicAesGcm).toHaveBeenCalledWith(
      new Uint8Array(32).fill(4),
      new Uint8Array(20),
      new Uint8Array(12),
      aad,
    );
  });
});
