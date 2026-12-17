import fs from 'node:fs/promises';
import ts from 'typescript';
import { execFile } from 'node:child_process';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { promisify } from 'node:util';
import { describe, expect, it } from 'vitest';

const DIST_INDEX_PATH = path.resolve(__dirname, '../dist/index.mjs');
const DIST_HTTP_PATH = path.resolve(__dirname, '../dist/transport/http.mjs');
const DIST_UI_INDEX_PATH = path.resolve(__dirname, '../dist/ui/index.mjs');
const DIST_STOREFRONT_INDEX_PATH = path.resolve(__dirname, '../dist/storefront/index.mjs');
const DIST_PATH = path.resolve(__dirname, '../dist');
const PACKAGE_JSON_PATH = path.resolve(__dirname, '../package.json');
const execFileAsync = promisify(execFile);

function collectBareSpecifiers(source: string): string[] {
  const withoutComments = source
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '');
  const specifiers = new Set<string>();
  const patterns = [
    /^\s*import\s+(?:[^("'`].*?\s+from\s+)?['"]([^'"]+)['"]/gm,
    /\bimport\(\s*['"]([^'"]+)['"]\s*\)/g,
  ];

  for (const pattern of patterns) {
    for (const match of withoutComments.matchAll(pattern)) {
      const specifier = match[1];
      if (
        !specifier.startsWith('.') &&
        !specifier.startsWith('/') &&
        !specifier.startsWith('data:') &&
        !specifier.startsWith('file:') &&
        !specifier.startsWith('http:') &&
        !specifier.startsWith('https:')
      ) {
        specifiers.add(specifier);
      }
    }
  }

  return [...specifiers].sort();
}

// The binary SDK has optional Node branches. Exclude only dynamic imports
// under the corresponding environment guard; static and unguarded imports
// remain browser failures. A local Chromium control also exercises the built
// entries and real schema compilation/engine queries (see CI repair report).
//
// The full TypeScript parse is the whole cost of this check (the four large
// bundles are 12 to 25 MB, about two million syntax nodes each). The parse
// skips JSDoc (no JSDoc node holds a call expression) and parent links (the
// walk keeps its own ancestor list), and each distinct module text is parsed
// once per file run: the entry tests and the every-module test share results,
// and the ten byte-identical runtime copies cost one parse.
const browserBareSpecifierResults = new Map<string, string[]>();
function collectBrowserBareSpecifiers(source: string): string[] {
  let result = browserBareSpecifierResults.get(source);
  if (!result) {
    result = scanBrowserBareSpecifiers(source);
    browserBareSpecifierResults.set(source, result);
  }
  return [...result];
}

const BROWSER_IMPORT_GUARDS = ['url.protocol === "file:"', 'globalThis.process?.versions?.node', 'ENVIRONMENT_IS_NODE'];

function scanBrowserBareSpecifiers(source: string): string[] {
  // A guard is a slice of the source, so a module holding none of the guard
  // texts has nothing to exclude and needs no parse.
  if (!BROWSER_IMPORT_GUARDS.some(guard => source.includes(guard))) return collectBareSpecifiers(source);
  const ast = ts.createSourceFile('bundle.mjs', source, {
    languageVersion: ts.ScriptTarget.Latest,
    jsDocParsingMode: ts.JSDocParsingMode.ParseNone,
  }, false, ts.ScriptKind.JS);
  const removed: Array<[number, number]> = [];
  const nodeEnvironment = /var ENVIRONMENT_IS_NODE = typeof process == "object" && typeof process\.versions == "object" && typeof process\.versions\.node == "string" && process\.type != "renderer";/.test(source);
  const ancestors: ts.Node[] = [];
  function visit(node: ts.Node): void {
    if (ts.isCallExpression(node) && node.expression.kind === ts.SyntaxKind.ImportKeyword &&
        node.arguments.length === 1 && ts.isStringLiteral(node.arguments[0])) {
      const specifier = node.arguments[0].text;
      let child: ts.Node = node;
      for (let index = ancestors.length - 1; index >= 0; child = ancestors[index], index--) {
        const parent = ancestors[index];
        if (!ts.isIfStatement(parent) || child !== parent.thenStatement) continue;
        const guard = parent.expression.getText(ast);
        const allowed = (specifier === 'node:fs/promises' && guard === 'url.protocol === "file:"') ||
          (specifier === 'node:crypto' && guard === 'globalThis.process?.versions?.node') ||
          (specifier === 'module' && nodeEnvironment && guard === 'ENVIRONMENT_IS_NODE');
        if (allowed) { removed.push([node.getStart(ast), node.end]); break; }
      }
    }
    ancestors.push(node);
    ts.forEachChild(node, visit);
    ancestors.pop();
  }
  visit(ast);
  for (const [start, end] of removed.sort((a, b) => b[0] - a[0])) source = source.slice(0, start) + 'undefined' + source.slice(end);
  return collectBareSpecifiers(source);
}

function collectRelativeModuleSpecifiers(source: string): string[] {
  const withoutComments = source
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '');
  const specifiers = new Set<string>();
  const patterns = [
    /^\s*(?:import|export)\s+(?:[^("'`].*?\s+from\s+)?['"]([^'"]+)['"]/gm,
    /\bimport\(\s*['"]([^'"]+)['"]\s*\)/g,
  ];

  for (const pattern of patterns) {
    for (const match of withoutComments.matchAll(pattern)) {
      const specifier = match[1];
      if (specifier.startsWith('./') || specifier.startsWith('../')) {
        specifiers.add(specifier);
      }
    }
  }

  return [...specifiers].sort();
}

async function collectDistModulePaths(
  dir = DIST_PATH,
  { includeSdnAp = true }: { includeSdnAp?: boolean } = {},
): Promise<string[]> {
  const entries = await fs.readdir(dir, { withFileTypes: true });
  const paths = await Promise.all(
    entries.map(async (entry) => {
      const entryPath = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        if (!includeSdnAp && dir === DIST_PATH && entry.name === 'sdn-ap') {
          return [];
        }
        return collectDistModulePaths(entryPath, { includeSdnAp });
      }
      return entry.name.endsWith('.mjs') ? [entryPath] : [];
    }),
  );
  return paths.flat().sort();
}

describe('sdn-js package build', () => {
  it('imports a self-contained HTTP reader within a 64 KiB JavaScript budget', async () => {
    const source = await fs.readFile(DIST_HTTP_PATH, 'utf8');
    expect(Buffer.byteLength(source)).toBeLessThanOrEqual(64 * 1024);
    expect(collectBareSpecifiers(source)).toEqual([]);
    expect(collectRelativeModuleSpecifiers(source)).toEqual([]);
    const { stdout, stderr } = await execFileAsync(process.execPath, [
      '--input-type=module', '--eval',
      `const { HttpTransport, iterateSizePrefixedFrameStream } = await import('@spacedatanetwork/sdn-js/http');
       console.log(typeof HttpTransport, typeof iterateSizePrefixedFrameStream);`,
    ], { cwd: path.resolve(__dirname, '..'), timeout: 10_000 });
    expect(stdout.trim()).toBe('function function');
    expect(stderr).toBe('');
    await fs.access(path.resolve(DIST_PATH, 'transport/http.d.ts'));
  });

  it('rejects unguarded and static Node imports in browser modules', () => {
    expect(collectBrowserBareSpecifiers('import x from "node:crypto";')).toEqual(['node:crypto']);
    expect(collectBrowserBareSpecifiers('await import("node:crypto");')).toEqual(['node:crypto']);
    expect(collectBrowserBareSpecifiers('if (globalThis.process?.versions?.node) {} else { await import("node:crypto"); }')).toEqual(['node:crypto']);
    expect(collectBrowserBareSpecifiers('if (globalThis.process?.versions?.node) { await import("node:crypto"); }')).toEqual([]);
  });

  it('ships a canonical root entry without unresolved package imports', async () => {
    const source = await fs.readFile(DIST_INDEX_PATH, 'utf8');
    expect(source.length).toBeGreaterThan(0);
    expect(collectBrowserBareSpecifiers(source)).toEqual([]);
  });

  it('ships a canonical UI subpath entry without unresolved package imports', async () => {
    const source = await fs.readFile(DIST_UI_INDEX_PATH, 'utf8');
    expect(source.length).toBeGreaterThan(0);
    expect(collectBrowserBareSpecifiers(source)).toEqual([]);
  });

  it('ships a canonical storefront subpath entry without unresolved package imports', async () => {
    const source = await fs.readFile(DIST_STOREFRONT_INDEX_PATH, 'utf8');
    expect(source.length).toBeGreaterThan(0);
    expect(collectBrowserBareSpecifiers(source)).toEqual([]);
  });

  it('inlines package imports across every published browser module', async () => {
    const packageJson = JSON.parse(await fs.readFile(PACKAGE_JSON_PATH, 'utf8'));
    const declaredRuntimeDeps = new Set(Object.keys(packageJson.dependencies ?? {}));
    const sdnApNodeEntries = new Set([
      'sdn-ap/bin/sdn-ap-history.mjs',
      'sdn-ap/bin/sdn-ap-study.mjs',
      'sdn-ap/src/node.mjs',
      'sdn-ap/src/history.mjs',
      'sdn-ap/src/records.mjs',
      'sdn-ap/src/study.mjs',
      'sdn-ap/src/seed-server.mjs',
    ]);
    const modules = await collectDistModulePaths();
    const offenders: Record<string, string[]> = {};

    for (const modulePath of modules) {
      const rel = path.relative(DIST_PATH, modulePath);
      const source = await fs.readFile(modulePath, 'utf8');
      if (rel === 'node/index.mjs') {
        const nonBuiltin = collectBareSpecifiers(source).filter((spec) => !spec.startsWith('node:'));
        if (nonBuiltin.length > 0) {
          offenders[rel] = nonBuiltin;
        }
        continue;
      }
      // The reader's guide as one string. Its code samples import things; the module itself imports nothing.
      if (rel === 'sdn-ap/src/documentation.mjs') {
        expect(source.replace(/`(?:[^`\\]|\\.)*`|"(?:[^"\\]|\\.)*"/gs, '')).not.toMatch(/\bimport\b/);
        continue;
      }
      if (rel.startsWith('sdn-ap/')) {
        const invalid = collectBareSpecifiers(source).filter((spec) => {
          if (spec.startsWith('node:')) {
            return !sdnApNodeEntries.has(rel);
          }
          const pkgName = spec.startsWith('@')
            ? spec.split('/').slice(0, 2).join('/')
            : spec.split('/')[0];
          return !declaredRuntimeDeps.has(pkgName);
        });
        if (invalid.length > 0) {
          offenders[rel] = invalid;
        }
        continue;
      }
      const bareSpecifiers = collectBrowserBareSpecifiers(source);
      if (bareSpecifiers.length > 0) {
        offenders[rel] = bareSpecifiers;
      }
    }

    expect(modules.length).toBeGreaterThan(0);
    expect(offenders).toEqual({});
  });

  it('ships browser entries with their explicit binary runtime assets and no shared JS chunks', async () => {
    const modules = await collectDistModulePaths(DIST_PATH, { includeSdnAp: false });
    const relativeImports: Record<string, string[]> = {};

    for (const modulePath of modules) {
      const source = await fs.readFile(modulePath, 'utf8');
      const specifiers = collectRelativeModuleSpecifiers(source);
      if (specifiers.length > 0) {
        relativeImports[path.relative(DIST_PATH, modulePath)] = specifiers;
      }
    }

    await expect(fs.access(path.resolve(DIST_PATH, 'chunks'))).rejects.toThrow();
    const entries = [
      'external-wallet/index.mjs',
      'external-wallet/status/index.mjs',
      'external-wallet/storefront/index.mjs',
      'external-wallet/transport/http.mjs',
      'external-wallet/ui/index.mjs',
      'index.mjs',
      'status/index.mjs',
      'storefront/index.mjs',
      'transport/http.mjs',
      'ui/index.mjs',
    ];
    const nodeEntries = ['node/index.mjs'];
    const runtimeNames = ['browser-guest.mjs', 'browser-host.mjs', 'node-guest.mjs', 'node-host.mjs', 'opfsIoWorker.mjs', 'wasiThreadBrowserWorker.mjs'];
    const runtimeModules = entries.flatMap(entry => runtimeNames.map(name => path.posix.join(path.posix.dirname(entry), 'runtime', name)));
    expect(modules.map(modulePath => path.relative(DIST_PATH, modulePath))).toEqual([...entries, ...nodeEntries, ...runtimeModules].sort());
    for (const entry of entries) {
      for (const asset of ['flatsql.wasm', 'integrity.json']) await fs.access(path.resolve(DIST_PATH, path.dirname(entry), asset));
    }
    // Only the browser host is a literal specifier. The Node host is imported
    // through a computed specifier so browser bundlers (OrbPro's esbuild IIFE
    // engine build) never pull the Node-only file into their graph.
    const hosts = ['./runtime/browser-host.mjs'];
    expect(relativeImports).toEqual({
      'index.mjs': hosts, 'ui/index.mjs': hosts,
      'external-wallet/index.mjs': hosts, 'external-wallet/ui/index.mjs': hosts,
    });
    for (const entry of Object.keys(relativeImports)) {
      const source = await fs.readFile(path.resolve(DIST_PATH, entry), 'utf8');
      expect(source).toContain('["./runtime", "node-host.mjs"].join("/")');
    }
  });

  it('bundles every browser entry as an IIFE with no top-level await anywhere (OrbPro engine build)', async () => {
    const { build } = await import('esbuild');
    const { builtinModules } = await import('node:module');
    // Same externals as OrbPro's nodeExternalPlugin (scripts/orbpro-build.js):
    // guarded Node built-in imports stay external; everything else is bundled.
    const external = [...builtinModules, ...builtinModules.map(name => `node:${name}`)];
    for (const entry of ['index.mjs', 'ui/index.mjs', 'external-wallet/index.mjs', 'external-wallet/ui/index.mjs']) {
      const result = await build({
        entryPoints: [path.resolve(DIST_PATH, entry)],
        bundle: true, format: 'iife', platform: 'browser', external, write: false, logLevel: 'silent',
      });
      expect(result.errors).toEqual([]);
      // node-host.mjs's own CLI text must not be in the browser bundle.
      expect(result.outputFiles[0].text).not.toContain('usage: node wasm/node-host.mjs');
    }
    const { transform } = await import('esbuild');
    const nodeHosts = (await collectDistModulePaths()).filter(p => p.endsWith(`${path.sep}node-host.mjs`));
    expect(nodeHosts.length).toBe(10);
    for (const hostPath of nodeHosts) {
      await expect(transform(await fs.readFile(hostPath, 'utf8'), { format: 'cjs', loader: 'js', logLevel: 'silent' }))
        .resolves.toBeTruthy();
    }
  });

  it('exports the canonical root, UI, and storefront subpath surfaces from package.json', async () => {
    const packageJson = JSON.parse(await fs.readFile(PACKAGE_JSON_PATH, 'utf8'));

    expect(packageJson.exports?.['.']?.import).toBe('./dist/index.mjs');
    expect(packageJson.exports?.['./http']?.import).toBe('./dist/transport/http.mjs');
    expect(packageJson.exports?.['./http']?.types).toBe('./dist/transport/http.d.ts');
    expect(packageJson.exports?.['./ui']?.import).toBe('./dist/ui/index.mjs');
    expect(packageJson.exports?.['./ui']?.types).toBe('./dist/ui/index.d.ts');
    expect(packageJson.exports?.['./status']?.import).toBe('./dist/status/index.mjs');
    expect(packageJson.exports?.['./status']?.types).toBe('./dist/status/index.d.ts');
    expect(packageJson.exports?.['./storefront']?.import).toBe('./dist/storefront/index.mjs');
    expect(packageJson.exports?.['./storefront']?.types).toBe('./dist/storefront/index.d.ts');
    expect(packageJson.exports?.['./node']?.import).toBe('./dist/node/index.mjs');
    expect(packageJson.exports?.['./node']?.types).toBe('./dist/node/index.d.ts');
    // The externalized-wallet build of the three wallet-bearing entries: the
    // same API (same declarations), runtime obtained from the host.
    expect(packageJson.exports?.['./external-wallet']).toEqual({
      types: './dist/index.d.ts',
      import: './dist/external-wallet/index.mjs',
    });
    expect(packageJson.exports?.['./external-wallet/ui']).toEqual({
      types: './dist/ui/index.d.ts',
      import: './dist/external-wallet/ui/index.mjs',
    });
    expect(packageJson.exports?.['./external-wallet/status']).toEqual({
      types: './dist/status/index.d.ts',
      import: './dist/external-wallet/status/index.mjs',
    });
    expect(
      Object.keys(packageJson.scripts ?? {}).some((name) =>
        name.includes('runtime-browser'),
      ),
    ).toBe(false);
    expect(packageJson.scripts?.prepublishOnly).not.toContain('--prefix');
  });

  /**
   * THE ASTRO FLOOR, INVERTED (3.0.0, graph task
   * `sdn-js-astro-ships-a-js-propagator`).
   *
   * Until 2.0.19 this file asserted that `./astro` EXISTED. It shipped a
   * JavaScript SGP4/SDP4 propagator (satellite.js), GMST and ECI->ECEF
   * rotations, golden-section TCA refinement and a Foster probability-of-
   * collision integral — as published SDK API, with satellite.js's own WASM
   * runtime deliberately shimmed out so the browser bundle took the pure-JS
   * path. OWNER LAW 2026-08-09, verbatim: "There is no JS physics at all.
   * Everything we are doing is through WASM space data module SDK no
   * exceptions."
   *
   * Deleting the export is only half the job; the other half is making the
   * deletion load-bearing, so the same contract line that used to demand the
   * propagator now forbids it. Propagation is `propagator/sgp4`, frames/time
   * are `foundation/frames` + `foundation/time`, and screening/Pc is
   * `analysis/conjunction-assessment` — all reached through the
   * space-data-module-sdk browser harness, never re-implemented here.
   */
  it('publishes NO astro subpath and depends on no JS propagator', async () => {
    const packageJson = JSON.parse(await fs.readFile(PACKAGE_JSON_PATH, 'utf8'));

    expect(packageJson.exports?.['./astro']).toBeUndefined();
    expect(Object.keys(packageJson.exports ?? {})).toEqual([
      '.',
      './http',
      './ui',
      './status',
      './storefront',
      './node',
      './external-wallet',
      './external-wallet/ui',
      './external-wallet/status',
      './sdn-ap',
      './sdn-ap/node',
      './sdn-ap/browser',
      './sdn-ap/core',
      './sdn-ap/ffm',
      './sdn-ap/history',
      './sdn-ap/seed-server',
      './sdn-ap/study',
      './sdn-ap/wasm/sdn-ap.wasm',
      './sdn-ap/wasm/sdn-element-sync.wasm',
      './sdn-ap/wasm/ffm.wasm',
      './sdn-ap/LICENSE',
      './sdn-ap/NOTICE',
    ]);
    expect(packageJson.dependencies?.['satellite.js']).toBeUndefined();
    expect(packageJson.devDependencies?.['satellite.js']).toBeUndefined();

    // Removing a published export is a MAJOR break, and 2.0.19 is on npm with
    // `dist/astro/index.mjs` inside its tarball.
    expect(Number.parseInt(String(packageJson.version).split('.')[0], 10)).toBeGreaterThanOrEqual(3);

    // No published byte may carry the JS propagator, under any name.
    const modules = await collectDistModulePaths();
    const offenders: string[] = [];
    for (const modulePath of modules) {
      const source = await fs.readFile(modulePath, 'utf8');
      if (/twoline2satrec|json2satrec|\bsatrec\b|gstime\s*\(/.test(source)) {
        offenders.push(path.relative(DIST_PATH, modulePath));
      }
    }
    expect(offenders).toEqual([]);

    // And no source file may re-import it.
    await expect(fs.access(path.resolve(__dirname, 'astro'))).rejects.toThrow();
    await expect(
      fs.access(path.resolve(__dirname, 'shims/satellite-wasm-disabled.ts')),
    ).rejects.toThrow();
  });

  it('builds only the package core (UI apps removed — owner clean slate 2026-07-24)', async () => {
    const packageJson = JSON.parse(await fs.readFile(PACKAGE_JSON_PATH, 'utf8'));

    expect(packageJson.scripts?.build).toContain('build:core');
    expect(packageJson.scripts?.build).not.toContain('build:ui');
    expect(packageJson.scripts?.buildPackage ?? packageJson.scripts?.['build:package']).toContain('build:core');
    expect(packageJson.scripts?.prepublishOnly).toBe(
      'npm run check:versions && npm run build:package',
    );
  });

  it(
    'imports the built root entry under Node when global WebSocket is absent',
    { timeout: 60_000 },
    async () => {
      const script = `
        const previousWebSocket = globalThis.WebSocket;
        delete globalThis.WebSocket;
        try {
          await import(${JSON.stringify(pathToFileURL(DIST_INDEX_PATH).href)} + '?no-global-websocket=' + Date.now());
        } finally {
          if (previousWebSocket !== undefined) {
            globalThis.WebSocket = previousWebSocket;
          }
        }
      `;

      const { stderr } = await execFileAsync(process.execPath, ['--input-type=module', '--eval', script], {
        cwd: path.resolve(__dirname, '..'),
        timeout: 60_000,
      });

      expect(stderr).not.toContain('ReferenceError: WebSocket is not defined');
    },
  );

  it('keeps FlatSQL WASI URL resolution lazy for downstream browser bundles', async () => {
    const source = await fs.readFile(path.resolve(__dirname, 'flatsql.ts'), 'utf8');
    const dist = await fs.readFile(DIST_INDEX_PATH, 'utf8');

    expect(source).toContain("const DEFAULT_WASI_RELATIVE_PATH = '../wasm/flatsql-wasi.wasm'");
    expect(source).toContain('function getDefaultWASIURL()');
    expect(source).not.toContain("const DEFAULT_WASI_URL = new URL('../wasm/flatsql-wasi.wasm', import.meta.url)");
    expect(dist).not.toMatch(/DEFAULT_WASI_URL\s*=\s*new URL\([^)]*import_meta/u);
  });

  it('normalizes persisted libp2p peer metadata byte views before validation', async () => {
    const dist = await fs.readFile(DIST_INDEX_PATH, 'utf8');
    const normalizerReferences = dist.match(/normalizePeerMetadataValue/g) ?? [];

    expect(dist.includes('function normalizePeerMetadataValue')).toBe(true);
    expect(normalizerReferences.length).toBeGreaterThanOrEqual(4);
    expect(dist).not.toMatch(
      /if \(!\(value\d* instanceof Uint8Array\)\) \{\n\s+throw new InvalidParametersError\d*\("Metadata value must be a Uint8Array"\)/u,
    );
  });

  it(
    'imports the built canonical root entry successfully',
    { timeout: 60_000 },
    async () => {
    const runtime = await import(pathToFileURL(DIST_INDEX_PATH).href);

    expect(typeof runtime.SDNNode?.create).toBe('function');
    expect(typeof runtime.createHeliaSDNNode).toBe('function');
    expect(typeof runtime.fetchCIDBytesFromHelia).toBe('function');
    expect(typeof runtime.getFlatSQLWASIPath).toBe('function');
    expect(runtime.mountWalletUI).toBeUndefined();
    },
  );

  it(
    'imports the built canonical UI subpath entry successfully',
    { timeout: 60_000 },
    async () => {
    const runtime = await import(pathToFileURL(DIST_UI_INDEX_PATH).href);

    expect(runtime.mountWalletUI).toBeUndefined();
    expect(runtime.createAccountMenuController).toBeUndefined();
    expect(runtime.installWalletStorageDiskMirror).toBeUndefined();
    expect(typeof runtime.ObservedPeerIndex).toBe('function');
    },
  );

  it(
    'imports the built canonical storefront subpath entry successfully',
    { timeout: 60_000 },
    async () => {
    const runtime = await import(pathToFileURL(DIST_STOREFRONT_INDEX_PATH).href);

    expect(typeof runtime.createStorefrontClient).toBe('function');
    expect(runtime.PaymentMethod.SDNCredits).toBe(3);
    expect(runtime.PaymentMethod.FiatStripe).toBe(4);
    expect(runtime.PaymentMethod.Free).toBe(5);
    expect('CryptoUSDC' in runtime.PaymentMethod).toBe(false);
    expect(runtime.GrantStatus.Active).toBe(0);
    },
  );
});
