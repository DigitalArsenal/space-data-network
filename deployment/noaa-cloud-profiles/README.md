# NOAA cloud profiles on SDN

This service delivers a regional model forecast to a signed-out reader.
The signed WASM programs parse GRIB2, select the fields and place each
column on a common ellipsoidal height grid. SDN keeps the source revision
and publishes its changes. The upstream weather fields pass through the
node on demand.

## Build the service

Use the modules checkout containing the built `data-proxy/noaa-cloud-profiles`
package and both `flows/noaa-cloud-profiles-*.flow.json` programs. Attach
dependencies to the modules repository and the NOAA package using the stack
dependency bundle. Use the module build environment for signing. The current
development signer is the SDK public test signer, which provides no assurance
of publisher identity.

```sh
node deployment/noaa-cloud-profiles/stage.mjs "$SDN_MODULES_DIR" "$STAGING_DIRECTORY"
```

The staging directory must be new. The command writes the two compiled,
signed flow bundles under `flows/`, the mount and timer entries in
`config.json`, and HTTP approvals for the exact portable program hashes in
`capability-policy.json`. These files are installation inputs. Merge the
entries with the provider's existing configuration and capability approvals
through its normal deployment process. Preserve the provider's other mounts,
timer services and grants. The node's AOT preparation reads timer flows
from its configuration. Include the request flow explicitly when preparing
the host cache with the same identity and configuration as the daemon.

```sh
spacedatanetwork prewarm-aot --config "$NODE_CONFIG" --flow com.digitalarsenal.flows.noaa-cloud-profiles-proxy
```

The decoder and both programs are allowlisted
for binary delivery. Readers get public data through the source routes.

The proxy mounts at `/api/v1/source/noaa-cloud-profiles/records`. Both
GET and POST accept the SDN source query grammar. Request schema `WXF`,
one valid UTC hour, a `GRID` equality filter containing latitude and
longitude, and the `INIT_TIME_MS` cutoff with operator `Lte`. The model
filter is optional. The module owns the source selection rules. For the
returned page, verify the strong ETag against the SHA-256 of the concatenated
size-prefixed records. Use HTTPS. The page digest checks integrity only.

The timer flow fetches a NOAA GFS inventory every 15 minutes. The node binds
its output to source `noaa-cloud-profiles`, serves the current `$DSR` at
`/api/v1/source/noaa-cloud-profiles` and announces changes through `$PNM`.

## Check a scratch node

The E2E uses a node built from this checkout with WasmEdge on the runtime
pin. It creates an isolated store, uses loopback ports and contacts the
public NOAA services. It terminates only its own child process.

```sh
SDN_NODE_BINARY="$LOCAL_NODE" node deployment/noaa-cloud-profiles/node.e2e.mjs "$SDN_MODULES_DIR"
```

The default request uses the current cutoff and next full UTC hour. To
check a specific available forecast, set both `NOAA_TEST_ASOF` and
`NOAA_TEST_VALID` to ISO UTC timestamps. NOMADS retains a limited number
of runs. Space automated GFS subset requests at least ten seconds apart
per [NOAA guidance](https://nomads.ncep.noaa.gov/info.php?page=gribfilter).
