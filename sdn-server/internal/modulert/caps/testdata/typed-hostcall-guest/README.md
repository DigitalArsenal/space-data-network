# typed-hostcall-guest

`guest.wasm` and `guest-no-query.wasm` are modules built by the space-data-module-sdk compiler from `guest.cpp`. They
call the node through `typedHostcall.hpp`: SDS `$PIV` hostcalls carrying HostOps aligned records plus raw and list
frames (typed contracts 1.0). They read their config through `sdm_piv::get_config()`, which reads the ModuleConfig
FlatBuffer on raw `config`. `../../typed_hostcall_e2e_test.go` runs them under the node's WasmEdge runtime.
`guest-no-query.wasm` is the same code without the `storage_query` capability, so `t_denied` is refused.

Rebuild after changing `guest.cpp` or the SDK's `HostOps.fbs` or `typedHostcall.hpp`.
This build uses module-sdk 0.15.1 at `2fea8f3`. The guest supplies ordered attributes,
an exact 64-bit retrieval time and opaque source bytes. The storage service returns
the path of an SDK IngestRequest (`INGQ`) carrying the metadata received through
HostOps. The original producer's INGQ remains authoritative for any additional
schema counts or warnings that HostOps cannot express.

```sh
node build.mjs <space-data-module-sdk checkout>
```

The SDK's `node_modules` must be installed, because the compiler runs emception from there.
