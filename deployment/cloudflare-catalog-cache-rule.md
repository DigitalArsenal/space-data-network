# Cloudflare Edge Caching on `*.spacedatanetwork.org`

Owner-run (Cloudflare and DNS are the owner's).

Every SDN node has a canonical peer-ID subdomain under `spacedatanetwork.org`:
`https://<base36-cidv1-libp2p-key>.spacedatanetwork.org` (see `docs/peer-id-cdn.md`).

## 1. Zero-rule default caching (works out of the box)

Cloudflare caches `.bin` responses by default on every proxied `*.spacedatanetwork.org`
hostname with no Cache Rule required:

- `GET /artifacts/open-grant/<moduleId>/<version>.bin` — ML-DSA-65-signed `SDN-OPEN-GRANT-V1`
  records for modules whose effective policy is `open` (paid/allowlist modules return `403 no-store`).
- `GET /artifacts/<cid>.bin` — held immutable IPFS blocks (`only-if-cached`).

Both routes emit `Cache-Control: public, max-age=31536000, immutable, no-transform`,
`Access-Control-Allow-Origin: *`, `Cross-Origin-Resource-Policy: cross-origin`, a strong `ETag`,
no `Set-Cookie`, and no `Vary: Origin`. Warm edge hits survive origin reloads (`521`).

## 2. Owner Cache Rule for extensionless public routes

Cloudflare does not cache extensionless paths by default. One Cache Rule on the
`spacedatanetwork.org` zone makes all public metadata, manifest, catalog, and `/ipfs/` routes
cacheable and stale-resilient across node reloads:

Rules > Cache Rules > Create rule

- Name: `sdn peer public read cache`
- When incoming requests match, Custom filter expression:

  ```
  (http.host wildcard "*.spacedatanetwork.org" and (
    http.request.uri.path eq "/api/v1/data/catalog/current" or
    http.request.uri.path eq "/.well-known/sdn/modules.pmm" or
    http.request.uri.path eq "/api/module-delivery/provider" or
    http.request.uri.path eq "/api/module-delivery/listings" or
    http.request.uri.path eq "/api/node/epm/vcard" or
    http.request.uri.path eq "/api/v1/homepage" or
    http.request.uri.path eq "/api/v1/address-book" or
    starts_with(http.request.uri.path, "/ipfs/") or
    starts_with(http.request.uri.path, "/artifacts/") or
    starts_with(http.request.uri.path, "/api/v1/terrain/")
  ))
  ```

- Cache eligibility: Eligible for cache
- Edge TTL: Use cache-control header if present, bypass cache if not
- Browser TTL: Respect origin TTL
- Cache key: default (query string stays in the key)
- Respect strong ETags: on
- Serve stale content while revalidating: on
- Serve stale content on origin error (5xx / 521): on

The same node also answers as `sdn.spaceaware.io`, which is in the **`spaceaware.io` zone**. The
expression above does not match it. Create the same rule in that zone, with these settings and
this expression (stack #3022):

```
(http.host eq "sdn.spaceaware.io" and (
  http.request.uri.path eq "/api/v1/data/catalog/current" or
  http.request.uri.path eq "/.well-known/sdn/modules.pmm" or
  http.request.uri.path eq "/api/module-delivery/provider" or
  http.request.uri.path eq "/api/module-delivery/listings" or
  http.request.uri.path eq "/api/node/epm/vcard" or
  http.request.uri.path eq "/api/v1/homepage" or
  http.request.uri.path eq "/api/v1/address-book" or
  starts_with(http.request.uri.path, "/ipfs/") or
  starts_with(http.request.uri.path, "/artifacts/") or
  starts_with(http.request.uri.path, "/api/v1/terrain/")
))
```

On 2026-12-19, `/ipfs/<cid>` answered `cf-cache-status: DYNAMIC` on both `sdn.spaceaware.io` and
host-01's peer-ID hostname, while `/artifacts/<cid>.bin` went `MISS` then `HIT`. So the rule was
not in effect in either zone, and every `/ipfs/` request streamed from host-01.

Public routes carry strong `ETag`, `Cache-Control: public, ..., stale-while-revalidate=..., stale-if-error=86400`
(or `immutable` for `/artifacts/*` and `/ipfs/*`), `Access-Control-Allow-Origin: *`,
`Cross-Origin-Resource-Policy: cross-origin`, no `Set-Cookie`, and no `Vary: Origin`.

## Reach

- Host-01 (`sdn.spaceaware.io`, peer `16Uiu2HAmNpWvv4aG4U67cex3LfUJpdrXKXbvcxn6Gm33RPM3MTCf`):
  `https://kzwfwjn5ji4puttf36jxp1wmfb2ykb2eoz7a7wsloaue7tle1vd2gy971fdaky4.spacedatanetwork.org`
- Host-02 (`celestrak.eth`, peer `16Uiu2HAmGjaPxkWFSXBbmhs9K5x1Zo6euJw95VjS6Jj2bcPpYr2U`):
  `https://kzwfwjn5ji4purkaknrwvpronfvibl14m4uj4zvolmjz02gajewxm0fo7nsyagx.spacedatanetwork.org`

## Check

```sh
curl -sI 'https://sdn.spaceaware.io/ipfs/<cid>' | grep -i -E 'cf-cache-status|cache-control'   # MISS, then HIT
curl -sI 'https://kzwfwjn5ji4puttf36jxp1wmfb2ykb2eoz7a7wsloaue7tle1vd2gy971fdaky4.spacedatanetwork.org/artifacts/open-grant/com.orbpro.wasm-engine/<version>.bin' \
  | grep -i -E 'cf-cache-status|etag|cache-control|cross-origin|vary'
curl -sI 'https://<label>.spacedatanetwork.org/api/v1/data/catalog/current' \
  | grep -i -E 'cf-cache-status|etag|cache-control|cross-origin|vary'
```
