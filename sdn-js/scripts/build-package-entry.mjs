import path from 'node:path';
import fs from 'node:fs/promises';
import { createHash } from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { existsSync } from 'node:fs';
import { build, transform } from 'esbuild';

/**
 * Assert that an in-place patch of a dependency's shipped source actually
 * landed.
 *
 * esbuild's onLoad hooks below rewrite upstream files by exact string match, and
 * String.replace on a string that is not there is a silent no-op. That is how a
 * dependency bump quietly removes a workaround: the build stays green, the
 * bundle loses the fix, and the failure shows up in a browser. Every patch below
 * names a marker it must have produced, and the build fails here instead.
 */
function assertPatched(contents, markers, where) {
  const missing = markers.filter((marker) => !contents.includes(marker));
  if (missing.length > 0) {
    throw new Error(
      `[sdn-js] source patch no longer applies to ${where}: expected ${missing
        .map((marker) => JSON.stringify(marker))
        .join(', ')} after patching. The upstream file changed shape - re-derive ` +
        'the patch against the new source or delete it deliberately; do not ship ' +
        'the bundle without it.',
    );
  }
  return contents;
}

import { assertNoBundledWallet, WALLET_EXTERNALS } from './wallet/assert-no-bundled-wallet.mjs';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const packageRoot = path.resolve(__dirname, '..');

// Work that libp2p does again for every stream, block and network frame, though the answer cannot have changed (stack
// #4605). In a first visit's 230 reads (106 MB) it was two thirds of all the objects the content worker made, and V8 kept
// the room for them: 85 MB. What is computed is the same, byte for byte.
// Every stream, session and read gets a logger of its own, three `debug` functions with their settings, and logging is
// off unless somebody turns it on (`enable`): a sixth of the objects that outlived their first collection. So a `debug`
// function is made with the first message that is logged. Only noise reads a setting of a logger: see below.
const LOGGER = {
  from: ['export function logger(name, options) {', 'return Object.assign(debug(name, options), {\n        error: debug(`${name}:error`, options),', 'let trace = createDisabledLogger(`${name}:trace`);'],
  to: [
    `const onceOn = (name, options) => {
    let log;
    return (...args) => { if (debug.names.length) (log ??= debug(name, options))(...args); };
};
const noTrace = createDisabledLogger('trace');
export function logger(name, options) {`,
    'return Object.assign(onceOn(name, options), {\n        error: onceOn(`${name}:error`, options),',
    'let trace = noTrace;',
  ],
};
const REPEATED_WORK = [
  { file: '@libp2p/logger/dist/src/index.js', ...LOGGER },
  { file: 'birnam/dist/src/index.js', ...LOGGER },
  {
    // With DUMP_SESSION_KEYS set, in Node, noise logs its keys if the logger is `enabled`: the logger asks that itself.
    file: '@libp2p/noise/dist/src/logger.js',
    from: Array(5).fill('!keyLogger.enabled || '),
    to: Array(5).fill(''),
  },
  {
    // A peer id holds its public key, so each reading of an id (a dial, a provider, each block asked of a peer) checked
    // the same secp256k1 key again: square roots in BigInt numbers, about 0.2 MB of garbage. The last keys that passed
    // the check are kept by their bytes; any other bytes are checked as before, and what is not 33 bytes goes there at once.
    file: '@libp2p/crypto/dist/src/keys/secp256k1/utils.js',
    from: ['export function unmarshalSecp256k1PublicKey(bytes) {\n    return new Secp256k1PublicKeyClass(bytes);\n}'],
    to: [`const checkedKeys = new Map();
export function unmarshalSecp256k1PublicKey(bytes) {
    if (!(bytes instanceof Uint8Array) || bytes.length !== 33) return new Secp256k1PublicKeyClass(bytes);
    const id = String.fromCharCode.apply(null, bytes);
    let key = checkedKeys.get(id);
    if (key === undefined) {
        key = new Secp256k1PublicKeyClass(Uint8Array.from(bytes));
        if (checkedKeys.size === 256) checkedKeys.delete(checkedKeys.keys().next().value);
        checkedKeys.set(id, key);
    }
    return key;
}`],
  },
  {
    // Bitswap opens a stream for each message, and every stream read, decoded, merged and wrote the peer's whole entry in
    // the peer store to say once more that the peer speaks this protocol. A connection says it once a minute.
    file: 'libp2p/dist/src/connection.js',
    from: [
      'await this.components.peerStore.merge(this.remotePeer, {\n                protocols: [muxedStream.protocol]\n            });',
      'await this.components.peerStore.merge(this.remotePeer, {\n                protocols: [muxedStream.protocol]\n            }, {\n                signal\n            });',
      '    async onIncomingStream(evt) {',
    ],
    to: [
      'await this.peerSpeaks(muxedStream.protocol);',
      'await this.peerSpeaks(muxedStream.protocol, { signal });',
      `    #saidAt = new Map();
    async peerSpeaks(protocol, options) {
        if (Date.now() - this.#saidAt.get(protocol) < 60_000) return;
        await this.components.peerStore.merge(this.remotePeer, { protocols: [protocol] }, options);
        this.#saidAt.set(protocol, Date.now());
    }
    async onIncomingStream(evt) {`,
    ],
  },
  {
    // The length before each encrypted packet, asked again with every network frame: without a view made for two bytes, and
    // without a new error (with its stack) each time the next packet has not begun, which its reader takes for "wait".
    file: '@libp2p/noise/dist/src/encoder.js',
    from: ['export const uint16BEDecode', "throw RangeError('Could not decode int16BE');", 'return data.getUint16(0);'],
    to: ["const TOO_SHORT = RangeError('Could not decode int16BE');\nexport const uint16BEDecode", 'throw TOO_SHORT;', 'return data.get(0) << 8 | data.get(1);'],
  },
  {
    // The 32-bit FNV-1a hash in plain integers, not in BigInt.
    file: '@libp2p/utils/dist/src/filters/hashes.js',
    from: ["import fnv1aHash from '@sindresorhus/fnv1a';\n", 'return Number(fnv1aHash(input, {\n            size: 32\n        }));'],
    to: ['', 'let hash = 0x811c9dc5;\n        for (let i = 0; i < input.length; i++) hash = Math.imul(hash ^ input[i], 0x01000193);\n        return hash >>> 0;'],
  },
];

// The wallet runtime is NEVER bundled (owner ruling 2026-12-20, stack #3255):
// the stack has one hd-wallet-wasm instance and the host supplies it. Every
// emitted entry keeps the bare `hd-wallet-wasm` specifier, which the host
// resolves (import map in a page, node_modules in Node). assertNoBundledWallet()
// fails the build if wallet runtime code or its wasm ever lands in dist/.
const sharedBuildOptions = {
  absWorkingDir: packageRoot,
  bundle: true,
  format: 'esm',
  platform: 'browser',
  target: 'es2022',
  charset: 'ascii',
  minify: true,
  legalComments: 'none',
  banner: {
    js: 'var WebSocket = globalThis.WebSocket;',
  },
  sourcemap: false,
  logLevel: 'info',
  mainFields: ['browser', 'module', 'main'],
  conditions: ['browser', 'import', 'module'],
  external: [...WALLET_EXTERNALS],
  // REPLACED with the libp2p 3 upgrade: the '@libp2p/crypto', '@libp2p/crypto/keys',
  // '@libp2p/crypto/ciphers', '@libp2p/crypto/webcrypto' and '@libp2p/keychain'
  // aliases, which substituted a 418-line hand-written reimplementation of the
  // whole libp2p key API for upstream's, for EVERY module in the bundle. esbuild
  // does not type-check an alias and vitest resolves the real package, so any
  // drift between that reimplementation and the real key API landed as a runtime
  // failure in the PUBLISHED bundle that no gate in the repo could see - on the
  // noise handshake path, where it looks like a network fault.
  //
  // @libp2p/crypto 5 is noble + a `browser` field mapping every node:crypto path
  // to a browser build, with no node-forge anywhere, so almost all of that
  // substitution bought nothing. What still has to go is WebCrypto: this package
  // routes every digest, signature and derivation through the hd-wallet-wasm
  // native boundary (src/no-webcrypto-runtime.test.ts fails on any WebCrypto SubtleCrypto reference
  // in dist/). Exactly four leaf modules reach for it, and only those are
  // replaced now - see each shim's header for what it changes (nothing, versus
  // the 3.0.0 bundle) and why.
  //
  // The multiformats aliases stay for the same reason: product behavior, not a
  // version bridge. SHA-1 stays disabled, SHA-2 keeps routing through the native
  // boundary rather than shipping a second JS implementation.
  alias: {
    '@sds': path.join(packageRoot, 'node_modules/spacedatastandards.org'),
    '@ipshipyard/crypto': path.join(packageRoot, 'src/shims/helia-crypto-disabled.ts'),
    '@ipshipyard/keychain': path.join(packageRoot, 'src/shims/helia-keychain-disabled.ts'),
    'multiformats/basics': path.join(packageRoot, 'src/shims/multiformats-basics-native.ts'),
    'multiformats/hashes/sha1': path.join(packageRoot, 'src/shims/multiformats-sha1-disabled.ts'),
    'multiformats/hashes/sha2': path.join(packageRoot, 'src/shims/multiformats-sha2-native.ts'),
  },
  plugins: [
    {
      // THREE leaves of @libp2p/crypto reach for the WebCrypto SubtleCrypto
      // interface, not one. An earlier revision of this plugin substituted only
      // ECDSA and asserted in its own comment that ECDSA was "the one leaf" —
      // rsa/index.browser.js (7 subtle calls) and ecdh/index.browser.js (5)
      // went straight into dist/, which is the 12 that shipped. They are
      // reached through RELATIVE imports, so a package alias cannot see them;
      // each resolved file is matched instead.
      //
      // Everything else in @libp2p/crypto stays upstream's own code: protobuf
      // encoding, the key classes, Ed25519 and secp256k1.
      name: 'libp2p-crypto-webcrypto-leaves-disabled',
      setup(pluginBuild) {
        // MATCH THE IMPORT PATH, NOT THE FILE THAT ENDS UP LOADED. keys/index.js
        // imports './rsa/index.js'; package.json's "browser" field is what
        // swaps in index.browser.js, and that happens AFTER this hook. Matching
        // the .browser name therefore never fires. `guard` is the file that
        // actually carries the WebCrypto, and existing-checks it so a
        // reorganization upstream fails the build instead of shipping quietly.
        const leaves = [
          ['keys/ecdsa/index.js', 'keys/ecdsa/index.js', 'src/shims/libp2p-crypto-ecdsa-disabled.ts'],
          ['keys/rsa/index.js', 'keys/rsa/index.browser.js', 'src/shims/libp2p-crypto-rsa-disabled.ts'],
          ['keys/ecdh/index.js', 'keys/ecdh/index.browser.js', 'src/shims/libp2p-crypto-ecdh-disabled.ts'],
          // NOT disabled — re-implemented. go-libp2p peers are Ed25519, so this
          // is on the live wire path; upstream's browser leaf only reaches for
          // WebCrypto opportunistically and falls back to @noble/curves, so the
          // shim makes that fallback unconditional.
          ['keys/ed25519/index.js', 'keys/ed25519/index.browser.js', 'src/shims/libp2p-crypto-ed25519-noble.ts'],
        ].map(([leaf, guard, shim]) => {
          const resolved = path.join(packageRoot, 'node_modules/@libp2p/crypto/dist/src', leaf);
          const guardPath = path.join(packageRoot, 'node_modules/@libp2p/crypto/dist/src', guard);
          if (!existsSync(resolved) || !existsSync(guardPath)) {
            throw new Error(
              `[sdn-js] expected ${path.relative(packageRoot, guardPath)} to exist. ` +
                '@libp2p/crypto moved a WebCrypto-bearing module, so the WebCrypto it ' +
                'contains would now be bundled unchecked. Re-point this plugin at the ' +
                'new path before building.',
            );
          }
          return { resolved, replacement: path.join(packageRoot, shim) };
        });
        pluginBuild.onResolve({ filter: /index(\.browser)?\.js$/ }, (args) => {
          if (!args.importer.includes(`@libp2p${path.sep}crypto${path.sep}`)) {
            return null;
          }
          const resolved = path.resolve(path.dirname(args.importer), args.path);
          const hit = leaves.find((l) => l.resolved === resolved);
          return hit ? { path: hit.replacement } : null;
        });
      },
    },
    // REMOVED in 3.0.0: the `satellite-js-wasm-disabled` plugin, which resolved
    // satellite.js's optional WASM entry to an empty shim so the browser bundle
    // took the pure-JS SGP4 path. Under owner law 2026-08-09 ("There is no JS
    // physics at all. Everything we are doing is through WASM space data module
    // SDK no exceptions") that plugin was the violation stated out loud. The
    // dependency, the shim and the `./astro` entry below all went with it.
    {
      // Preserve the generic hosts as standalone modules: their workers and
      // artifact URLs resolve relative to the same published runtime directory.
      name: 'binary-runtime-assets',
      setup(pluginBuild) {
        pluginBuild.onResolve({ filter: /^\.\/runtime\/(node|browser)-host\.mjs$/ }, args =>
          args.importer.includes(`${path.sep}flatsql${path.sep}`) ? { path: args.path, external: true } : null);
        pluginBuild.onResolve({ filter: /^(node:.*|module|fs|path|url)$/ }, args =>
          /[\\/]node_modules[\\/](flatsql|flatc-wasm)[\\/]/.test(args.importer)
            ? { path: args.path, external: true } : null);
        // Keep the Node host out of every BROWSER bundler's graph. flatsql picks
        // its host at run time (`process.versions.node`), but a string-literal
        // `import('./runtime/node-host.mjs')` makes a consumer's bundler (OrbPro's
        // esbuild IIFE engine build, Vite, webpack) resolve and parse the
        // Node-only file anyway. A computed specifier is not followed; Node
        // still resolves it against this module's URL at run time.
        pluginBuild.onLoad({ filter: /[\\/]flatsql[\\/]wasm[\\/]index\.js$/ }, async args => {
          const source = await fs.readFile(args.path, 'utf8');
          const literal = "import('./runtime/node-host.mjs')";
          const computed =
            "import(/* webpackIgnore: true */ /* @vite-ignore */ ['./runtime', 'node-host.mjs'].join('/'))";
          return { contents: assertPatched(source.replace(literal, computed), [computed], args.path), loader: 'js' };
        });
      },
    },
    {
      // Externalize the two multi-MB Emscripten SINGLE_FILE base64 WASM payloads
      // (flatc.wasm ~6.2 MiB binary / 8.25 MiB base64) into sibling .wasm binaries fetched on demand. Cuts
      // dist/index.mjs from ~15.5 MB (~31 MiB UTF-16 in V8/JSC) to ~1.8 MB ASCII
      // and avoids parsing or downloading flatc.wasm unless FlatcRunner.init() runs.
      name: 'externalize-embedded-wasm',
      setup(pluginBuild) {
        pluginBuild.onLoad(
          { filter: /node_modules[\\/]flatc-wasm[\\/]dist[\\/]flatc-wasm\.js$/ },
          async (args) => {
            let contents = await fs.readFile(args.path, 'utf8');
            const m = contents.match(/function findWasmBinary\(\)\{var f="data:application\/octet-stream;base64,([A-Za-z0-9+/=]+)";return f\}/);
            if (!m) {
              throw new Error('[sdn-js] expected inline base64 wasm in flatc-wasm.js');
            }
            extractedWasmBinaries.set('flatc.wasm', Buffer.from(m[1], 'base64'));
            contents = contents.replace(
              m[0],
              'function findWasmBinary(){return new URL("./flatc.wasm",import.meta.url).href}',
            );
            contents = contents.replace(
              'async function getWasmBinary(binaryFile){return getBinarySync(binaryFile)}',
              'async function getWasmBinary(binaryFile){if(!isDataURI(binaryFile)){if(typeof binaryFile==="string"&&binaryFile.startsWith("file://")){const url=new URL(binaryFile);if (url.protocol === "file:") {const{readFile}=await import("node:fs/promises");return new Uint8Array(await readFile(url));}}if(typeof fetch==="function"){const r=await fetch(binaryFile,{credentials:"same-origin"});if(!r.ok)throw new Error("Failed to load flatc.wasm: HTTP "+r.status);return new Uint8Array(await r.arrayBuffer());}}return getBinarySync(binaryFile)}',
            );
            return {
              contents: assertPatched(
                contents,
                ['new URL("./flatc.wasm",import.meta.url).href', 'Failed to load flatc.wasm'],
                'flatc-wasm/dist/flatc-wasm.js',
              ),
              loader: 'js',
            };
          },
        );
      },
    },
    {
      name: 'libp2p-repeated-work',
      setup(pluginBuild) {
        for (const { file, from, to } of REPEATED_WORK) {
          const filter = new RegExp(`node_modules/${file}$`.replace(/[.]/g, '\\.').replaceAll('/', '[\\\\/]'));
          pluginBuild.onLoad({ filter }, async (args) => {
            let contents = await fs.readFile(args.path, 'utf8');
            from.forEach((text, i) => {
              contents = assertPatched(contents, [text], file).replace(text, () => to[i]);
            });
            return { contents, loader: 'js' };
          });
        }
      },
    },
    {
      name: 'uint8arraylist-cross-realm-views',
      setup(pluginBuild) {
        pluginBuild.onLoad(
          { filter: /node_modules[\\/]uint8arraylist[\\/](?:src[\\/]index\.ts|dist[\\/]src[\\/]index\.js)$/ },
          async (args) => {
            let contents = await fs.readFile(args.path, 'utf8');
            contents = contents.replace(
              "export function isUint8ArrayList (value: any): value is Uint8ArrayList {\n  return Boolean(value?.[symbol])\n}\n\n",
              `export function isUint8ArrayList (value: any): value is Uint8ArrayList {\n  return Boolean(value?.[symbol])\n}\n\nfunction normalizeAppendableByteView (value: any): Uint8Array | null {\n  if (value instanceof Uint8Array) {\n    return value\n  }\n  if (ArrayBuffer.isView(value)) {\n    return new Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice()\n  }\n  if (value instanceof ArrayBuffer || (value?.constructor?.name === 'ArrayBuffer' && typeof value?.byteLength === 'number')) {\n    return new Uint8Array(value).slice()\n  }\n  return null\n}\n\n`,
            );
            contents = contents.replace(
              "export function isUint8ArrayList(value) {\n    return Boolean(value?.[symbol]);\n}\n",
              `export function isUint8ArrayList(value) {\n    return Boolean(value?.[symbol]);\n}\nfunction normalizeAppendableByteView(value) {\n    if (value instanceof Uint8Array) {\n        return value;\n    }\n    if (ArrayBuffer.isView(value)) {\n        return new Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice();\n    }\n    if (value instanceof ArrayBuffer || (value?.constructor?.name === 'ArrayBuffer' && typeof value?.byteLength === 'number')) {\n        return new Uint8Array(value).slice();\n    }\n    return null;\n}\n`,
            );
            contents = contents.replace(
              "      if (buf instanceof Uint8Array) {\n        length += buf.byteLength\n        this.bufs.push(buf)\n      } else if (isUint8ArrayList(buf)) {",
              "      const byteView = normalizeAppendableByteView(buf)\n      if (byteView != null) {\n        length += byteView.byteLength\n        this.bufs.push(byteView)\n      } else if (isUint8ArrayList(buf)) {",
            );
            contents = contents.replace(
              "            if (buf instanceof Uint8Array) {\n                length += buf.byteLength;\n                this.bufs.push(buf);\n            }\n            else if (isUint8ArrayList(buf)) {",
              "            const byteView = normalizeAppendableByteView(buf);\n            if (byteView != null) {\n                length += byteView.byteLength;\n                this.bufs.push(byteView);\n            }\n            else if (isUint8ArrayList(buf)) {",
            );
            return {
              contents: assertPatched(
                contents,
                ['normalizeAppendableByteView(buf)'],
                'uint8arraylist',
              ),
              loader: args.path.endsWith('.ts') ? 'ts' : 'js',
            };
          },
        );
      },
    },
    {
      name: 'libp2p-peer-store-metadata-byte-views',
      setup(pluginBuild) {
        pluginBuild.onLoad(
          { filter: /node_modules[\\/]@libp2p[\\/]peer-store[\\/](?:src[\\/]utils[\\/]to-peer-pb\.ts|dist[\\/]src[\\/]utils[\\/]to-peer-pb\.js)$/ },
          async (args) => {
            let contents = await fs.readFile(args.path, 'utf8');
            const normalizerTs = `function normalizePeerMetadataValue (value: any): Uint8Array | null {
  if (value instanceof Uint8Array) {
    return value
  }
  if (ArrayBuffer.isView(value)) {
    return new Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice()
  }
  if (value instanceof ArrayBuffer || (value?.constructor?.name === 'ArrayBuffer' && typeof value?.byteLength === 'number')) {
    return new Uint8Array(value).slice()
  }
  if (typeof value?.subarray === 'function' && typeof value?.byteLength === 'number') {
    const view = value.subarray()
    if (view instanceof Uint8Array) {
      return view.slice()
    }
    if (ArrayBuffer.isView(view)) {
      return new Uint8Array(view.buffer, view.byteOffset, view.byteLength).slice()
    }
  }
  return null
}

`;
            const normalizerJs = `function normalizePeerMetadataValue(value) {
    if (value instanceof Uint8Array) {
        return value;
    }
    if (ArrayBuffer.isView(value)) {
        return new Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice();
    }
    if (value instanceof ArrayBuffer || (value?.constructor?.name === 'ArrayBuffer' && typeof value?.byteLength === 'number')) {
        return new Uint8Array(value).slice();
    }
    if (typeof value?.subarray === 'function' && typeof value?.byteLength === 'number') {
        const view = value.subarray();
        if (view instanceof Uint8Array) {
            return view.slice();
        }
        if (ArrayBuffer.isView(view)) {
            return new Uint8Array(view.buffer, view.byteOffset, view.byteLength).slice();
        }
    }
    return null;
}
`;
            contents = contents.replace(
              'function validateMetadata (key: string, value: Uint8Array): void {\n',
              `${normalizerTs}function validateMetadata (key: string, value: Uint8Array): void {\n`,
            );
            contents = contents.replace(
              'function validateMetadata(key, value) {\n',
              `${normalizerJs}function validateMetadata(key, value) {\n`,
            );
            contents = contents.replace(
              "  if (!(value instanceof Uint8Array)) {\n    throw new CodeError('Metadata value must be a Uint8Array', codes.ERR_INVALID_PARAMETERS)\n  }\n",
              "  if (normalizePeerMetadataValue(value) == null) {\n    throw new CodeError('Metadata value must be a Uint8Array', codes.ERR_INVALID_PARAMETERS)\n  }\n",
            );
            contents = contents.replace(
              "    if (!(value instanceof Uint8Array)) {\n        throw new CodeError('Metadata value must be a Uint8Array', codes.ERR_INVALID_PARAMETERS);\n    }\n",
              "    if (normalizePeerMetadataValue(value) == null) {\n        throw new CodeError('Metadata value must be a Uint8Array', codes.ERR_INVALID_PARAMETERS);\n    }\n",
            );
            contents = contents.replace(
              "    if (!(value instanceof Uint8Array)) {\n        throw new InvalidParametersError('Metadata value must be a Uint8Array');\n    }\n",
              "    if (normalizePeerMetadataValue(value) == null) {\n        throw new InvalidParametersError('Metadata value must be a Uint8Array');\n    }\n",
            );
            contents = contents.replaceAll(
              "      metadata = createSortedMap(metadataEntries, {\n        validate: validateMetadata\n      })",
              "      metadata = createSortedMap(metadataEntries, {\n        validate: validateMetadata,\n        map: (_key, value) => normalizePeerMetadataValue(value) ?? value\n      })",
            );
            contents = contents.replaceAll(
              "            metadata = createSortedMap(metadataEntries, {\n                validate: validateMetadata\n            });",
              "            metadata = createSortedMap(metadataEntries, {\n                validate: validateMetadata,\n                map: (_key, value) => normalizePeerMetadataValue(value) ?? value\n            });",
            );
            contents = contents.replaceAll(
              "      metadata = createSortedMap([...metadata.entries()], {\n        validate: validateMetadata\n      })",
              "      metadata = createSortedMap([...metadata.entries()], {\n        validate: validateMetadata,\n        map: (_key, value) => normalizePeerMetadataValue(value) ?? value\n      })",
            );
            contents = contents.replaceAll(
              "            metadata = createSortedMap([...metadata.entries()], {\n                validate: validateMetadata\n            });",
              "            metadata = createSortedMap([...metadata.entries()], {\n                validate: validateMetadata,\n                map: (_key, value) => normalizePeerMetadataValue(value) ?? value\n            });",
            );
            return {
              contents: assertPatched(
                contents,
                [
                  'normalizePeerMetadataValue(value) == null',
                  'map: (_key, value) => normalizePeerMetadataValue(value) ?? value',
                ],
                '@libp2p/peer-store to-peer-pb',
              ),
              loader: args.path.endsWith('.ts') ? 'ts' : 'js',
            };
          },
        );
      },
    },
  ],
  loader: {
    '.wasm': 'file',
  },
};

// Copy the identical published engine and its generic hosts beside the entries
// that use import.meta.url. No Emscripten factory or alternate engine artifact.
const flatsqlAssets = path.join(packageRoot, 'node_modules/flatsql/wasm');
const extractedWasmBinaries = new Map();

async function emitReferencedWasmSidecars(targetDir, entryFile) {
  const code = await fs.readFile(entryFile, 'utf8');
  for (const [name, bytes] of extractedWasmBinaries.entries()) {
    if (code.includes(`./${name}`)) {
      await fs.writeFile(path.join(targetDir, name), bytes);
    }
  }
}

// Minification strips comments, but `charset: 'ascii'` still leaves non-ASCII
// characters inside regex literals as written. Escape each remaining UTF-16
// code unit as `\uXXXX` so every module stays 7-bit ASCII (V8/JSC keep
// one-byte source strings). `\uXXXX` means the same character in a string or
// in a regex with or without the `u` flag (an escaped surrogate pair is one
// code point there).
async function escapeNonAsciiCodeUnits(file) {
  const code = await fs.readFile(file, 'utf8');
  const ascii = code.replace(/[^\x00-\x7f]/g, ch => `\\u${ch.charCodeAt(0).toString(16).padStart(4, '0')}`);
  if (ascii !== code) await fs.writeFile(file, ascii);
}

// flatsql's runtime/node-host.mjs doubles as a CLI (`node node-host.mjs
// cmd.wasm`), and its CLI block awaits at module top level. Top-level await
// makes the module unbundlable for any IIFE/CJS consumer and turns every import
// of it into an async module. Run the CLI block inside an async helper instead:
// the exports (createNodeInstance, runCommand) are unchanged, and the CLI still
// runs only when the file is the process entry point.
async function copyNodeHostWithoutTopLevelAwait(runtimeDir) {
  const file = path.join(runtimeDir, 'node-host.mjs');
  const source = await fs.readFile(file, 'utf8');
  const cli = /\bvar (\w+)=process\.argv\[1\]&&[^;]*?import\.meta\.url\);if\(\1\)\{([\s\S]*)\}export\{/.exec(source);
  if (!cli) {
    throw new Error(
      `[sdn-js] ${path.relative(packageRoot, file)}: flatsql's CLI block changed shape; ` +
        're-derive the top-level-await rewrite before shipping (see copyNodeHostWithoutTopLevelAwait).',
    );
  }
  const body = cli[2];
  const start = cli.index + cli[0].length - body.length - '}export{'.length;
  const wrapped =
    '(async()=>{' + body + '})().catch(e=>{process.stderr.write(`node-host: ${e?.stack??e}\\n`);process.exit(1)})';
  const patched = source.slice(0, start) + wrapped + source.slice(start + body.length);
  // Proof, not hope: the CJS transform rejects top-level await the same way the
  // IIFE format does, so this throws if any top-level await remains.
  await transform(patched, { format: 'cjs', loader: 'js', logLevel: 'silent' });
  await fs.writeFile(file, patched);
}

async function buildPackageEntries({ outdir }) {
  await build({
    ...sharedBuildOptions,
    entryPoints: Object.fromEntries(
      [
        ['index', 'src/index.ts'],
        ['transport/http', 'src/transport/http.ts'],
        ['ui/index', 'src/ui/index.ts'],
        ['status/index', 'src/status/index.ts'],
        ['storefront/index', 'src/storefront/index.ts'],
        ['ops/index', 'src/ops/index.ts'],
        // #3335: the self-binding worker entry; the library module has no side effect.
        ['workers/sdn-network.worker', 'src/workers/sdn-network-worker-entry.ts'],
      ].map(([out, src]) => [out, path.join(packageRoot, src)]),
    ),
    outdir: path.join(packageRoot, outdir),
    outbase: path.join(packageRoot, 'src'),
    splitting: false,
    outExtension: {
      '.js': '.mjs',
    },
  });
  for (const [entryDir, fileName] of [
    ['', 'index.mjs'],
    ['transport', 'http.mjs'],
    ['ui', 'index.mjs'],
    ['status', 'index.mjs'],
    ['storefront', 'index.mjs'],
    ['ops', 'index.mjs'],
    ['workers', 'sdn-network.worker.mjs'],
  ]) {
    const target = path.join(packageRoot, outdir, entryDir);
    await escapeNonAsciiCodeUnits(path.join(target, fileName));
    for (const file of ['flatsql.wasm', 'integrity.json']) await fs.copyFile(path.join(flatsqlAssets, file), path.join(target, file));
    await fs.cp(path.join(flatsqlAssets, 'runtime'), path.join(target, 'runtime'), { recursive: true });
    await copyNodeHostWithoutTopLevelAwait(path.join(target, 'runtime'));
    await emitReferencedWasmSidecars(target, path.join(target, fileName));
  }
}

await buildPackageEntries({ outdir: 'dist' });

// The general Node entry remains self-contained. Only the SDK's SDN-AP
// transport uses libp2p's declared native runtime dependencies.
async function buildNodeEntry(input, output, external = []) {
  const outfile = path.join(packageRoot, 'dist', output);
  await build({
    ...sharedBuildOptions,
    platform: 'node',
    mainFields: ['module', 'main'],
    conditions: ['node', 'import', 'module'],
    external: ['node:*', ...WALLET_EXTERNALS, ...external],
    entryPoints: [path.join(packageRoot, 'src/node', input)],
    splitting: false,
    outfile,
  });
  await escapeNonAsciiCodeUnits(outfile);
  await emitReferencedWasmSidecars(path.dirname(outfile), outfile);
}
await buildNodeEntry('index.ts', 'node/index.mjs');

async function collectScriptFiles(rootDir) {
  const files = [];
  for (const entry of await fs.readdir(rootDir, { withFileTypes: true })) {
    const fullPath = path.join(rootDir, entry.name);
    if (entry.isDirectory()) {
      files.push(...(await collectScriptFiles(fullPath)));
    } else if (entry.isFile() && /\.(?:js|mjs|cjs|ts|mts)$/.test(entry.name)) {
      files.push(fullPath);
    }
  }
  return files;
}

async function verifySha256Sums(wasmDir) {
  const sumsPath = path.join(wasmDir, 'SHA256SUMS');
  const raw = await fs.readFile(sumsPath, 'utf8');
  const lines = raw
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  if (lines.length === 0) {
    throw new Error(`[sdn-js] ${path.relative(packageRoot, sumsPath)} is empty`);
  }
  for (const line of lines) {
    const match = /^([0-9a-fA-F]{64})\s+\*?(.+)$/.exec(line);
    if (!match) {
      throw new Error(`[sdn-js] malformed SHA256SUMS line in ${path.relative(packageRoot, sumsPath)}: ${line}`);
    }
    const [, expectedHex, relFile] = match;
    const targetPath = path.join(wasmDir, relFile);
    const bytes = await fs.readFile(targetPath);
    const actualHex = createHash('sha256').update(bytes).digest('hex');
    if (actualHex !== expectedHex.toLowerCase()) {
      throw new Error(
        `[sdn-js] SHA-256 mismatch for ${path.relative(packageRoot, targetPath)}: expected ${expectedHex.toLowerCase()}, got ${actualHex}`,
      );
    }
  }
  return lines.length;
}

async function stageSdnApBundle() {
  const sdnApSourceRoot = path.join(packageRoot, 'node_modules/@spacedatanetwork/sdn-ap');
  const sdnApDestRoot = path.join(packageRoot, 'dist/sdn-ap');
  if (!existsSync(sdnApSourceRoot)) {
    throw new Error(
      `[sdn-js] missing ${path.relative(packageRoot, sdnApSourceRoot)}; run npm install/ci in sdn-js before building`,
    );
  }

  await fs.rm(sdnApDestRoot, { recursive: true, force: true });
  await fs.mkdir(sdnApDestRoot, { recursive: true });

  for (const entry of ['src', 'bin', 'vendor', 'wasm', 'LICENSE', 'NOTICE', 'README.md']) {
    const srcPath = path.join(sdnApSourceRoot, entry);
    const destPath = path.join(sdnApDestRoot, entry);
    if (!existsSync(srcPath)) {
      throw new Error(`[sdn-js] missing @spacedatanetwork/sdn-ap entry: ${entry}`);
    }
    // The example programs run from the package itself. Nothing the SDK exports imports them.
    const examples = path.join(sdnApSourceRoot, 'src/examples');
    await fs.cp(srcPath, destPath, { recursive: true, filter: (file) => file !== examples });
  }

  // The SDK owns network composition. Keep the upstream package independent
  // of this SDK and scan the configured entry points with the same gate.
  await fs.cp(path.join(packageRoot, 'src/sdn-ap'), sdnApDestRoot, { recursive: true });
  await buildNodeEntry('sdn-ap-relay.ts', 'sdn-ap/relay-node.mjs', [
    'libp2p', '@libp2p/*', '@multiformats/multiaddr',
  ]);
  const verifiedCount = await verifySha256Sums(path.join(sdnApDestRoot, 'wasm'));

  const forbiddenWebCrypto = [/\bcrypto\.subtle\b/, /\bsubtle\.[A-Za-z_$][\w$]*\s*\(/, /\bSubtleCrypto\b/];
  const scriptFiles = await collectScriptFiles(sdnApDestRoot);
  for (const file of scriptFiles) {
    const source = await fs.readFile(file, 'utf8');
    if (forbiddenWebCrypto.some((pattern) => pattern.test(source))) {
      throw new Error(
        `[sdn-js] forbidden WebCrypto reference in ${path.relative(packageRoot, file)}`,
      );
    }
  }

  console.log(
    `[sdn-js] Staged @spacedatanetwork/sdn-ap into dist/sdn-ap/ (${verifiedCount} wasm SHA-256 digests verified, ${scriptFiles.length} scripts WebCrypto-free)`,
  );
}

await stageSdnApBundle();

await assertNoBundledWallet({ distDir: path.join(packageRoot, 'dist') });
