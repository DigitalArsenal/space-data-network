# http.request_batch test flow (stack #2391)

`http-batch/runtime.wasm` is the flow `com.digitalarsenal.tests.flows.http-batch`. Its one node, `http-batch:serve`,
answers a request to its HTTP mount like this:

- It fetches N URLs of the configured `upstream_url` through `sdm_http::fetch`. That makes one `http.request_batch`
  hostcall when the node serves the operation.
- It answers one text line per request, in request order:
  `<index> <STATUS> <RETRIEVED_MS> <URL> <BODY or -> <ERROR or ->`.

Query parameters:

| Parameter | Meaning |
| --- | --- |
| `n` | number of requests, 1-64 |
| `step` | ms. Request i GETs `<upstream_url>/item/<i>?delay=<(n-1-i)*step>`. |
| `hang` | index of a request that GETs `<upstream_url>/hang/<i>` instead |
| `timeout` | TIMEOUT_MS of the `hang` request |

`scripts/http-request-batch.e2e.mjs` mounts it twice, as an ordinary mount and as a data_proxy mount.

To rebuild (unsigned; the E2E keeps the module signature policy report-only):

```
node build.mjs <space-data-module-sdk checkout>
```

| Artifact | Bytes | sha256 | Built with |
| --- | --- | --- | --- |
| http-batch/runtime.wasm | 119260 | 4b79364ab5f49e6000d0a7ecba88716f82f190c185ad45248306ee5521ab066c | SDK 0.21.0 (41319f8) |
