# source-proxy test guest (stack #2365)

This directory holds a minimal data_proxy guest and its two flows. The node E2E
`scripts/source-proxy-node.e2e.mjs` uses them.

- `guest.cpp` is plugin `com.digitalarsenal.tests.source-proxy`. Its method `serve` takes `$HTQ` and returns `$HTR`. It answers `GET ?schema_name=&limit=` and a POSTed size-prefixed `$QRP` Request with one upstream `GET <upstream_url>/records?schema=&limit=`, passed through byte for byte behind a `$QRP` Page. Any other query parameter gets a 400 with one `$QRP` Error `bad-query`. Its method `refresh` runs on a timer. It reads `<upstream_url>/revision` and `storage.write`s the source's one `$DSR`.
- `source-proxy/` holds `flow.json` and `runtime.wasm`, with capabilities `http` and `storage_write`.
- `source-proxy-ingest/` is the same guest, but its manifest also declares `storage_ingest`. Mounted at `/api/v1/source/...`, the node must refuse it at load.

Both `flow.json` files mark their GET and POST routes `anonymous: true`. That opens the records route to the public source route class.

## Rebuild

```sh
git clone https://github.com/DigitalArsenal/space-data-module-sdk sdk && git -C sdk checkout fc56ff6   # 0.17.0
node <stack>/tools/deps-bundle/deps-bundle.mjs attach sdk          # or: (cd sdk && npm ci)
node build.mjs sdk [<spacedatastandards.org package>]
```

The standards package defaults to `sdn-js/node_modules/spacedatastandards.org`, which is SDS 1.339.0, the first release with `$DSR`. A build needs the SDK's emception/Emscripten toolchain and takes about 10 s.

The artifacts are unsigned. The node's module signature policy only reports unless `SDN_MODULE_SIGNATURE_ENFORCE` is set, so the default flow load path admits them.

Built with SDK fc56ff6 (0.17.0) and SDS 1.339.0:

| artifact | bytes | sha256 |
| --- | --- | --- |
| `source-proxy/runtime.wasm` | 149899 | `659a2eb31c80f110def21940225443f96585a53021fb74b88be296ac41d30b48` |
| `source-proxy-ingest/runtime.wasm` | 150547 | `60bbb2a8b3b7fe97da1d78ac5c0d58c953dd4ae6af0b80001dbe346e39a1ba18` |

## Run the E2E

```sh
SDN_NODE_BINARY=<spacedatanetwork binary> node scripts/source-proxy-node.e2e.mjs
```

Without `SDN_NODE_BINARY`, the runner builds the node from this checkout first.
