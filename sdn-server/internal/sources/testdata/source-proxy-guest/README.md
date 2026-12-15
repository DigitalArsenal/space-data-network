# source-proxy test guest (stack #2365)

This directory holds a minimal data_proxy guest and its two flows. The node E2E
`scripts/source-proxy-node.e2e.mjs` uses them.

- `guest.cpp` is plugin `com.digitalarsenal.tests.source-proxy`. Its method `serve` takes `$HTQ` and returns `$HTR`. It decodes the request with the SDK's own `sdm::proxy::queryFromHttp` (`space_data_module_proxy.hpp`, the data_proxy request grammar of the SDK's `docs/data-proxy.md`), so it takes exactly the SDK grammar: `GET ?SCHEMA_NAME=OMM&LIMIT=3` or a POSTed size-prefixed `$QRP` Request. This source serves `$OMM` and selects on `SCHEMA_NAME` and `LIMIT` only. A request becomes one upstream `GET <upstream_url>/records?schema=&limit=`, passed through byte for byte behind a `$QRP` Page. A request whose `If-None-Match` names the page's ETag gets a bodiless 304, as `foundation/http-respond` answers. A refusal is one `$QRP` Error in the SDK's codes with its `HTTP_STATUS`: 400 `invalid-query` (any other parameter name, the old lowercase names included, or an epoch or cursor), 400 `unsupported-filter` (any `FILTERS`), 404 `not-found` (another schema), 404 `no-route`, 405 `method-not-allowed`, 502 `upstream-failed`. Its method `refresh` runs on a timer. It reads `<upstream_url>/revision`, whose body is `<revision>[ <record count>]`, and egresses the source's `$DSR` on `egress.source` (the SDK data_proxy probe contract). Like a real probe it stamps `LAST_CHECKED_AT_MS` with the tick's `FIRED_MS`, so every probe's `$DSR` bytes differ, and writes the node's cadence, the tick's `INTERVAL_MS`, as `REFRESH_CADENCE_S` (`sdm::proxy::refreshCadenceS`, stack #2426).
- `source-proxy/` holds `flow.json` and `runtime.wasm`, with capability `http`.
- `source-proxy-ingest/` is the same guest, but its manifest also declares `storage_ingest`. Mounted at `/api/v1/source/...`, the node must refuse it at load.

Both `flow.json` files mark their GET and POST routes `anonymous: true`. That opens the records route to the public source route class.

## Rebuild

```sh
git clone https://github.com/DigitalArsenal/space-data-module-sdk sdk && git -C sdk checkout 41319f8   # 0.21.0 (0.20.0 added TimerTick INTERVAL_MS)
node <stack>/tools/deps-bundle/deps-bundle.mjs attach sdk          # or: (cd sdk && npm ci)
node build.mjs sdk [<spacedatastandards.org package>]
```

The standards package defaults to `sdn-js/node_modules/spacedatastandards.org`, which is SDS 1.341.0 (1.339.0 was the first release with `$DSR`). The SDK stages `space_data_module_proxy.hpp` and the `$HTQ` / `$HTR` headers in every compile; `build.mjs` inlines only the SDS header (QRP, DSR), right before the guest's `#include "space_data_module_proxy.hpp"`. A build needs the SDK's emception/Emscripten toolchain and takes about 10 s.

The artifacts are unsigned. The node's module signature policy only reports unless `SDN_MODULE_SIGNATURE_ENFORCE` is set, so the default flow load path admits them.

Built with SDK 41319f8 (0.21.0) and SDS 1.341.0:

| artifact | bytes | sha256 |
| --- | --- | --- |
| `source-proxy/runtime.wasm` | 175519 | `8932c5a39e1c7d5f334528c4fe246bb47d82fbe2ca717d7aefc55351db2a69ef` |
| `source-proxy-ingest/runtime.wasm` | 176151 | `f65d76d0c8b04308cc8086e95dc93e1f08d54aee7a8daffbcc50851ce4a46d59` |

## Run the E2E

```sh
SDN_NODE_BINARY=<spacedatanetwork binary> node scripts/source-proxy-node.e2e.mjs
SDN_NODE_BINARY=<spacedatanetwork binary> node scripts/source-proxy-real-modules.e2e.mjs   # the real dsn-now and skydex modules
```

Without `SDN_NODE_BINARY`, a runner builds the node from this checkout first. The first runner checks sdn-js `sourceRecordsQuery` byte for byte against the SDK's `encodeProxyQuery`: set `SDM_PROXY_JS` to an SDK 0.18.1 `src/proxy/index.js`, or it runs `npm pack space-data-module-sdk@0.18.1` into its work dir.
