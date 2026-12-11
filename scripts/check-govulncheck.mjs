#!/usr/bin/env node
/**
 * check-govulncheck.mjs
 *
 * A gate over govulncheck for sdn-server, built the same way as
 * check-npm-audit.mjs and for the same reason: security.yml ran govulncheck,
 * captured the exit code, and then did `exit 0` with the comment
 * "Don't fail the build, just report". It could not go red.
 *
 * THE SPLIT THAT MAKES THIS GATEABLE
 *
 * govulncheck's "affecting your code" findings come in two kinds:
 *
 *   - MODULE findings (a `Module:` line) are decided by sdn-server/go.mod.
 *     They are identical on every machine and every runner, so they can be
 *     baselined and gated.
 *
 *   - STDLIB findings (no `Module:` line) are decided by the Go TOOLCHAIN that
 *     happens to run the scan. A developer on go1.26.1 and a runner on a
 *     different patch produce different sets, so gating them would be flaky —
 *     and the fix is never a dependency edit, it is moving the toolchain.
 *
 * So: module findings are gated against BASELINE below. Stdlib findings are
 * reported with the toolchain that produced them, and are the Go version's
 * problem, not go.mod's.
 *
 * The gate fails on a NEW module vulnerability, and equally on a baselined one
 * that has disappeared — a baseline that is allowed to rot is the same blindness
 * as `exit 0`, just slower.
 *
 * Usage:
 *   node scripts/check-govulncheck.mjs --report govulncheck-report.txt
 *
 * See docs/sdn-js-helia-libp2p-layering.md ("Go side") for the audit.
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const SCRIPTS_DIR = dirname(fileURLToPath(import.meta.url));

/**
 * Module-level vulnerabilities govulncheck reports as reaching sdn-server code,
 * captured 2026-09-18 against go.mod's pins and last re-checked 2026-12-11. Each
 * needs a disposition. Linking Kubo 0.43.1 (2026-10-05) moved pion/dtls,
 * quic-go, webtransport-go, x/net and x/text to fixed releases and cleared nine
 * entries; linking Kubo 0.43.2 (2026-12-11) cleared the four GO-2026-66xx x/net
 * entries. Findings with fixes that change Kubo's compiled dependency versions
 * retain explicit dispositions. Building with Go 1.26.12 clears every standard
 * library finding.
 *
 * Do not add an entry to silence a new finding without reading it.
 */
export const BASELINE = [
  {
    id: 'GO-2024-3218',
    module: 'github.com/libp2p/go-libp2p-kad-dht',
    found: 'v0.42.2',
    fixed: null,
    note: 'CVE-2023-26248. The advisory has introduced:0 and NO fixed event — unfixed in every version, a known property of the Amino DHT rather than an upgrade lever. Not actionable by bumping.',
  },
  {
    id: 'GO-2026-6974',
    module: 'go.opentelemetry.io/otel/sdk',
    found: 'v1.46.0',
    fixed: 'v1.47.0',
    reviewed: '2026-12-11',
    note: "AttributeValueLengthLimit bypass via U+FFFD runes (CVE-2026-128085 / GHSA-q7gw-24fr-5p69). Truncation is applied to span attributes, so the effect is an attribute value kept longer than its limit in a trace this node builds; there is no crash, panic or CPU path. govulncheck reports CHA interface reachability through caps.httpCapBodyReader.Read (otelhttp.wrappedBody.Read -> attrnorm.Truncate) and peers.AdminUI.ServeHTTP (http.ServeMux.ServeHTTP -> trace.autoSpan). Kubo v0.43.2 compiles go.opentelemetry.io/otel/sdk v1.46.0 and go.opentelemetry.io/otel/trace v1.46.0; selecting v1.47.0 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). This baseline records exposure constrained by Kubo dependency lockstep. Re-checked 2026-12-11 against Kubo v0.43.2: still v1.46.0.",
  },
  {
    id: 'GO-2026-6865',
    module: 'github.com/klauspost/compress',
    found: 'v1.20.1',
    fixed: 'v1.20.2',
    reviewed: '2026-12-11',
    note: "Panic on two-block frames. govulncheck reports symbol reachability from update.archiveTree (internal/update/home.go) through zstd.NewReader to fse.Decompress and huff0.ReadTable. The zstd input is an update bundle archive, which the node reads only after the signed update feed has admitted the bundle, so a hostile frame needs a validly signed bundle; a panic there fails the update, not the node's swarm service. Kubo v0.43.2 compiles github.com/klauspost/compress v1.20.1; selecting v1.20.2 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Kubo v0.43.2 moved this module 1.19.1 -> 1.20.1 but the fix is 1.20.2. This baseline records reachable exposure constrained by Kubo dependency lockstep.",
  },
  {
    id: 'GO-2026-7052',
    module: 'golang.org/x/net',
    found: 'v0.63.0',
    fixed: 'v0.64.0',
    reviewed: '2026-12-11',
    note: "Excessive CPU in the golang.org/x/net/http2 server when a ReverseProxy forwards many trailers (the same advisory is fixed in the standard library by Go 1.26.12, which this node builds with). govulncheck's trace (format4proof.WriteFrames -> bufio.Writer.Write -> http2.responseWriterState.writeChunk) is CHA interface reachability from a storage proof package (internal/storage/format4proof), not a server path. No sdn-server code imports golang.org/x/net/http2 or h2c, no x/net http2 server is configured, and the node's HTTP listeners use the standard library's HTTP/2; the package is linked only through google.golang.org/grpc's transport. Kubo v0.43.2 compiles golang.org/x/net v0.63.0 and golang.org/x/crypto v0.59.0; selecting v0.64.0 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Exposure is the gRPC-linked http2 server code, constrained by Kubo dependency lockstep.",
  },
  {
    id: 'GO-2026-7051',
    module: 'golang.org/x/net',
    found: 'v0.63.0',
    fixed: 'v0.64.0',
    reviewed: '2026-12-11',
    note: "Excessive CPU in golang.org/x/net/idna ToASCII for a long invalid hostname (the standard library part is fixed by Go 1.26.12). Reached with a remote-chosen name in two places: tlsmgr.Manager.GetCertificate -> autocert.Manager.GetCertificate -> idna.Profile.ToASCII on a client's TLS SNI, and node.newAutoTLSCertManager -> p2p-forge client -> idna.ToASCII. The cost is CPU proportional to the label length of one name per handshake, with no memory growth or crash. Kubo v0.43.2 compiles golang.org/x/net v0.63.0 and golang.org/x/crypto v0.59.0; selecting v0.64.0 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Constrained by Kubo dependency lockstep.",
  },
  {
    id: 'GO-2026-6813',
    module: 'github.com/go-jose/go-jose/v4',
    found: 'v4.1.4',
    fixed: 'v4.1.5',
    reviewed: '2026-12-11',
    note: "Panics in JSON parsing and CBC-HMAC processing: deeply nested JSON exhausts the Go stack (fatal, not recoverable) and A*CBC-HS* decryption can panic. Only the JSON-parsing half is reachable here; this node never decrypts JWE (go-oidc verifies signed tokens only). govulncheck traces it to assetpin.Verifier.VerifyAndConsume (internal/assetpin/oidc.go:138) -> go-oidc IDTokenVerifier.Verify -> go-jose. That is the GitHub Actions OIDC check for POST /api/v1/assets/pin, mounted only when asset_pins.enabled is set; the token must first pass isCanonicalCompactJWT (three canonical base64url segments), and the token comes from the Authorization header, bounded by the HTTP server's header limit. Measured 2026-12-11 on go-jose v4.1.4: a token header nested 3,000,000 deep (8 MB token) parses and 6,000,000 deep (16 MB) overflows the stack, while the admin server keeps net/http's default 1 MB header limit, so a token the endpoint can receive does not reach the crash. asset_pins is off by default. Raising that header limit needs this entry re-read. Kubo v0.43.2 compiles github.com/go-jose/go-jose/v4 v4.1.4 (the go.mod of Kubo v0.43.2 lists it too); selecting v4.1.5 or v4.1.6 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Constrained by Kubo dependency lockstep: raising only go-jose to v4.1.6 was tried on 2026-12-11 and fails the build-list check with 'go-jose/v4: Kubo v4.1.4, SDN v4.1.6'.",
  },
  {
    id: 'GO-2026-6812',
    module: 'github.com/go-jose/go-jose/v4',
    found: 'v4.1.4',
    fixed: 'v4.1.5',
    reviewed: '2026-12-11',
    note: "Stack exhaustion when parsing deeply nested JSON (fatal, not recoverable). govulncheck traces it to assetpin.Verifier.VerifyAndConsume (internal/assetpin/oidc.go:138) -> go-oidc IDTokenVerifier.Verify -> go-jose. That is the GitHub Actions OIDC check for POST /api/v1/assets/pin, mounted only when asset_pins.enabled is set; the token must first pass isCanonicalCompactJWT (three canonical base64url segments), and the token comes from the Authorization header, bounded by the HTTP server's header limit. Practical risk: as GO-2026-6813, not reachable within the 1 MB header limit. Kubo v0.43.2 compiles github.com/go-jose/go-jose/v4 v4.1.4 (the go.mod of Kubo v0.43.2 lists it too); selecting v4.1.5 or v4.1.6 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Constrained by Kubo dependency lockstep: raising only go-jose to v4.1.6 was tried on 2026-12-11 and fails the build-list check with 'go-jose/v4: Kubo v4.1.4, SDN v4.1.6'.",
  },
  {
    id: 'GO-2026-6810',
    module: 'github.com/go-jose/go-jose/v4',
    found: 'v4.1.4',
    fixed: 'v4.1.6',
    reviewed: '2026-12-11',
    note: "Denial of service when parsing a JWK with a crafted RSA key (excessive CPU in crypto/rsa Validate). go-oidc reads JWKS from the configured GitHub issuer, not from the token, and the token header is parsed by ParseSigned without any key in it, so a hostile JWK would have to come from the issuer itself. govulncheck traces it to assetpin.Verifier.VerifyAndConsume (internal/assetpin/oidc.go:138) -> go-oidc IDTokenVerifier.Verify -> go-jose. That is the GitHub Actions OIDC check for POST /api/v1/assets/pin, mounted only when asset_pins.enabled is set; the token must first pass isCanonicalCompactJWT (three canonical base64url segments), and the token comes from the Authorization header, bounded by the HTTP server's header limit. Practical risk: low. Kubo v0.43.2 compiles github.com/go-jose/go-jose/v4 v4.1.4 (the go.mod of Kubo v0.43.2 lists it too); selecting v4.1.5 or v4.1.6 fails check-kubo-pin.js --build-list (owner rule 2026-09-28: do not change what Kubo depends on). Constrained by Kubo dependency lockstep: raising only go-jose to v4.1.6 was tried on 2026-12-11 and fails the build-list check with 'go-jose/v4: Kubo v4.1.4, SDN v4.1.6'.",
  },
];

/**
 * Parse govulncheck's default text report into its two kinds of finding.
 * Only the "affecting your code" section carries `Vulnerability #N:` headers.
 */
export function parseGovulncheck(text) {
  const blocks = text.split(/Vulnerability #\d+: /).slice(1);
  const modules = [];
  const stdlib = [];
  for (const block of blocks) {
    const id = block.split('\n')[0].trim();
    if (!/^GO-\d{4}-\d+$/.test(id)) continue;
    const moduleMatch = /^\s*Module:\s*(\S+)/m.exec(block);
    const found = /Found in:\s*(\S+)/.exec(block);
    const fixed = /Fixed in:\s*(\S+)/.exec(block);
    const entry = {
      id,
      found: found?.[1] ?? null,
      fixed: fixed?.[1] === 'N/A' ? null : (fixed?.[1] ?? null),
    };
    if (moduleMatch == null) stdlib.push(entry);
    else modules.push({ ...entry, module: moduleMatch[1] });
  }
  return { modules, stdlib };
}

export function evaluate(text) {
  const { modules, stdlib } = parseGovulncheck(text);
  const baseline = new Map(BASELINE.map((e) => [e.id, e]));
  const seen = new Set();
  const failures = [];

  for (const finding of modules) {
    if (!baseline.has(finding.id)) {
      failures.push(
        `NEW module vulnerability ${finding.id} in ${finding.module} ` +
          `(found ${finding.found}${finding.fixed ? `, fixed in ${finding.fixed}` : ', NO FIX UPSTREAM'}).\n` +
          `      Bump it, or add a BASELINE entry in scripts/check-govulncheck.mjs saying why not.`,
      );
      continue;
    }
    seen.add(finding.id);
  }

  for (const entry of BASELINE) {
    if (!seen.has(entry.id)) {
      failures.push(
        `${entry.id} (${entry.module}) is baselined but no longer reported. Remove the entry.`,
      );
    }
  }

  return { failures, modules, stdlib };
}

const invokedDirectly =
  process.argv[1] != null && resolve(process.argv[1]) === resolve(fileURLToPath(import.meta.url));

if (invokedDirectly) {
  const reportFlag = process.argv.indexOf('--report');
  if (reportFlag === -1) {
    console.error('usage: check-govulncheck.mjs --report <govulncheck-report.txt>');
    process.exit(2);
  }
  const text = readFileSync(resolve(process.argv[reportFlag + 1]), 'utf8');
  const { failures, modules, stdlib } = evaluate(text);

  console.log(
    `[govulncheck-gate] affecting sdn-server code: ${modules.length} module, ${stdlib.length} stdlib`,
  );
  if (stdlib.length > 0) {
    console.log(
      `[govulncheck-gate] the ${stdlib.length} stdlib findings are a TOOLCHAIN lever, not a go.mod one:`,
    );
    console.log(
      `    ${stdlib.map((s) => s.id).join(', ')}`.slice(0, 400),
    );
    console.log('    they clear by building on a Go release that carries their fixes.');
  }

  if (failures.length > 0) {
    console.error('\n[govulncheck-gate] FAIL:\n');
    for (const f of failures) console.error(`  - ${f}`);
    process.exit(1);
  }
  console.log(
    `[govulncheck-gate] PASS: no new module vulnerabilities (${BASELINE.length} baselined)`,
  );
}

export { SCRIPTS_DIR };
