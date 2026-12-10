# Cloudflare Scrape Protection on `spaceaware.io` and `*.spacedatanetwork.org`

Owner-run (Cloudflare and DNS are the owner's).

Origin-side hardening (`deployment/license/grant-policy.json` + `artifacts_cache.go`)
disables static `/artifacts/open-grant/` key export for interactive-only open core
modules (`com.orbpro.weather-core`, `open_grant_artifact: false` -> `403 no-store`),
moves the six server-side ORION-WX ingest/tiler/flood modules to `allowlist`, and
enforces a per-IP token bucket (`600 req/min`, burst `200`) on `/artifacts/`.

These Cloudflare rules add edge scrape resistance across both zones without breaking
signed-out SpaceAware console visitors or automated `ship-bot` deployments.

## Protected surfaces

- `spaceaware.io` (and `/beta/*` staging prefix):
  - `/engine/*` and `/beta/engine/*`
  - `/runtime/*` and `/beta/runtime/*`
  - `/assets/worldCloudsWorker*` and `/beta/assets/worldCloudsWorker*`
  - `/runtime-manifest.json` and `/beta/runtime-manifest.json`
  - `/source-lineage.json` and `/beta/source-lineage.json`
- `*.spacedatanetwork.org`:
  - `/artifacts/*`
  - `/api/module-delivery/*`
  - `/api/v1/data/query`

## 1. First rule on both zones: `ship-bot` allowlist / skip

`deployment/ship-bot/ship.mjs` must bypass WAF custom blocks, challenges, bot fight,
and rate limits during every release:

- `waitForPages` polls `GET /source-lineage.json?x=<ts>` every 5 s with Node `fetch`.
- `warmEdge` fetches `/runtime-manifest.json`, `/beta/runtime-manifest.json`, and in
  parallel fetches `/engine/*`, `/runtime/*`, `/sdn-js/*` (plus `/beta/*`).
- `verifyLive` drives headless Chromium (`pageCheck`) against `/` and `/beta/` (which
  also talks to `*.spacedatanetwork.org/artifacts/*`, `/api/module-delivery/*`, and
  `/api/v1/data/*`) and then runs Node `fetch` (`verifyBytes`) with `?x=<ts>` on
  `/source-lineage.json`, `/runtime-manifest.json`, `/engine/*`, `/runtime/*`,
  `/index.html`, and `/sdn-js/index.mjs`.

Node `fetch` sends a non-browser `User-Agent` and no `Sec-Fetch-*` headers, and
`pageCheck` runs headless Chromium. Put the `ship-bot` host allowlist **above** every
scrape-protection rule on **both** `spaceaware.io` and `spacedatanetwork.org`.

### 1a. Account IP List for `ship-bot`

Manage Account > Configurations > Lists > Create new list:

- List name: `ship_bot_egress`
- Content type: `IP`
- Entries: static IPv4/IPv6 egress address(es) of the `ship-bot` runner host.

### 1b. IP Access Rule (required if the zone uses Free-tier Bot Fight Mode)

Security > WAF > Tools > IP Access Rules (repeat on both zones):

- Value: each `ship-bot` egress IP (or CIDR)
- Action: `Allow`
- Zone: `This website` (or `All websites in account`)
- Note: `ship-bot waitForPages / warmEdge / verifyLive`

### 1c. WAF Custom Skip Rule (Position 1 on both zones)

Security > WAF > Custom rules > Create rule:

- Rule name: `allow ship-bot deploy and verify`
- Expression:

  ```
  (ip.src in $ship_bot_egress)
  ```

- Action: `Skip`
- WAF components to skip:
  - `All remaining custom rules`
  - `All rate limiting rules`
  - `All Super Bot Fight Mode rules` (Pro/Business) / `Bot Management` (Enterprise)
  - `Browser Integrity Check`
  - `Security Level`

If `ship-bot` ever moves off a fixed egress IP, add a second Skip condition matching
an operator-managed custom header (stored only in the runner host's local env/keychain,
never in git) rather than weakening the scraper rules below.

## 2. WAF Custom Rules — `spaceaware.io`

Real browsers loading `spaceaware.io` fetch `/engine/*`, `/runtime/*`,
`/assets/worldCloudsWorker*`, `/runtime-manifest.json`, and `/source-lineage.json`
as same-origin subresources (`Sec-Fetch-Site: same-origin` and `Referer` under
`https://spaceaware.io/`). Do **not** trigger a Managed Challenge unconditionally on
subresource fetches from normal browsers: `fetch()` and `new Worker()` cannot solve
an interactive challenge interstitial mid-boot. Challenge or block only direct
off-site hotlinks and automated/scripted clients.

### 2a. Block obvious scripted scrapers on engine, runtime, worker, and manifest paths

Security > WAF > Custom rules > Create rule (Position 2):

- Rule name: `spaceaware block scripted engine and runtime scrapers`
- Expression:

  ```
  (http.host eq "spaceaware.io" and (
    starts_with(http.request.uri.path, "/engine/") or
    starts_with(http.request.uri.path, "/beta/engine/") or
    starts_with(http.request.uri.path, "/runtime/") or
    starts_with(http.request.uri.path, "/beta/runtime/") or
    starts_with(http.request.uri.path, "/assets/worldCloudsWorker") or
    starts_with(http.request.uri.path, "/beta/assets/worldCloudsWorker") or
    http.request.uri.path eq "/runtime-manifest.json" or
    http.request.uri.path eq "/beta/runtime-manifest.json" or
    http.request.uri.path eq "/source-lineage.json" or
    http.request.uri.path eq "/beta/source-lineage.json"
  ) and (
    lower(http.user_agent) contains "curl" or
    lower(http.user_agent) contains "wget" or
    lower(http.user_agent) contains "python" or
    lower(http.user_agent) contains "scrapy" or
    lower(http.user_agent) contains "httpclient" or
    lower(http.user_agent) contains "go-http-client" or
    lower(http.user_agent) contains "axios" or
    lower(http.user_agent) contains "node-fetch" or
    lower(http.user_agent) eq "node" or
    lower(http.user_agent) contains "undici" or
    lower(http.user_agent) contains "libwww" or
    lower(http.user_agent) contains "headlesschrome" or
    http.user_agent eq ""
  ))
  ```

- Action: `Block` (returns `403` without breaking real browser fetches).

### 2b. Challenge direct non-same-origin downloads of engine, runtime, and cloud workers

Security > WAF > Custom rules > Create rule (Position 3):

- Rule name: `spaceaware challenge direct engine runtime worker downloads`
- Expression:

  ```
  (http.host eq "spaceaware.io" and (
    starts_with(http.request.uri.path, "/engine/") or
    starts_with(http.request.uri.path, "/beta/engine/") or
    starts_with(http.request.uri.path, "/runtime/") or
    starts_with(http.request.uri.path, "/beta/runtime/") or
    starts_with(http.request.uri.path, "/assets/worldCloudsWorker") or
    starts_with(http.request.uri.path, "/beta/assets/worldCloudsWorker")
  ) and not (
    any(http.request.headers["sec-fetch-site"][*] eq "same-origin") or
    starts_with(http.referer, "https://spaceaware.io/")
  ))
  ```

- Action: `Managed Challenge` (browser subresources from `spaceaware.io` carry
  `Sec-Fetch-Site: same-origin` / `Referer` and bypass; direct URL harvesting hits
  Managed Challenge).

## 3. WAF Custom Rules — `*.spacedatanetwork.org`

Browser visits to `spaceaware.io` call `*.spacedatanetwork.org` cross-origin
(`Origin: https://spaceaware.io`, `Sec-Fetch-Site: cross-site`, `Sec-Fetch-Mode: cors`).
Keep CORS preflights (`OPTIONS`) and legitimate `spaceaware.io` / `spacedatanetwork.org`
browser sessions uninterrupted, while blocking scripted scrapers and unauthorized
cross-origin harvesters.

### 3a. Block scripted bulk scrapers on artifacts, module-delivery, and data query

Security > WAF > Custom rules > Create rule (Position 2):

- Rule name: `sdn block scripted scrapers on artifacts and delivery`
- Expression:

  ```
  (http.host wildcard "*.spacedatanetwork.org" and (
    starts_with(http.request.uri.path, "/artifacts/") or
    starts_with(http.request.uri.path, "/api/module-delivery/") or
    http.request.uri.path eq "/api/v1/data/query"
  ) and http.request.method ne "OPTIONS" and (
    lower(http.user_agent) contains "scrapy" or
    lower(http.user_agent) contains "python" or
    lower(http.user_agent) contains "wget" or
    lower(http.user_agent) contains "headlesschrome" or
    lower(http.user_agent) contains "phantomjs" or
    lower(http.user_agent) contains "selenium" or
    lower(http.user_agent) contains "playwright" or
    http.user_agent eq ""
  ))
  ```

- Action: `Block`

Note: if operator monitoring or SDN peer probes call `/api/module-delivery/provider`
with `curl` or `go-http-client`, add their egress IPs to `$ship_bot_egress` (or a
separate `$sdn_operator_ips` IP list in the Position 1 Skip rule) before adding `curl`
or `go-http-client` to this rule.

### 3b. Block hotlinking `/artifacts/` from untrusted browser origins

Security > WAF > Custom rules > Create rule (Position 3):

- Rule name: `sdn restrict cross-origin browser artifacts`
- Expression:

  ```
  (http.host wildcard "*.spacedatanetwork.org" and
    starts_with(http.request.uri.path, "/artifacts/") and
    http.request.method ne "OPTIONS" and
    len(http.request.headers["origin"]) > 0 and
    not (
      any(http.request.headers["origin"][*] eq "https://spaceaware.io") or
      any(http.request.headers["origin"][*] eq "https://spacedatanetwork.org") or
      any(http.request.headers["origin"][*] eq "https://orbpro.edgesource.dev")
    )
  )
  ```

- Action: `Block`

Static `/artifacts/open-grant/com.orbpro.weather-core/*` is already disabled at the
origin (`open_grant_artifact: false` -> `403 no-store`), and the six server-side
ORION-WX modules are `allowlist` (`403 no-store` on `/artifacts/open-grant/` and
refused for anonymous wallets on `$LCH/$LPF/$LGR`).

## 4. Bot Fight / Super Bot Fight / Managed Challenge

Security > Bots (configure on both zones):

- **Plan caveat (Free vs Pro/Business):** Free-tier **Bot Fight Mode** cannot be
  skipped by WAF Custom Rules and may challenge `ship-bot`'s Node `fetch` and headless
  Chromium unless the `ship-bot` egress IP is explicitly allowed in **IP Access Rules**
  (Section 1b). Prefer **Pro / Business Super Bot Fight Mode** (or Enterprise Bot
  Management) where Position 1 WAF Skip rules reliably exclude `$ship_bot_egress`.
- Recommended Super Bot Fight Mode settings on `spaceaware.io`:
  - Definitely automated: `Managed Challenge` (or `Block` once `$ship_bot_egress` is verified)
  - Likely automated (Business/Enterprise): `Managed Challenge`
  - Verified bots: `Allow`
  - Static resource protection: `On` (covers `/engine/*`, `/runtime/*`, `/assets/worldCloudsWorker*`)
  - JavaScript Detections: `On`
- Recommended Super Bot Fight Mode settings on `spacedatanetwork.org`:
  - Definitely automated: `Block` (with `$ship_bot_egress` and `$sdn_operator_ips` skipped in Section 1)
  - Static resource protection: `On` (covers `/artifacts/*`)
  - Do **not** set `Managed Challenge` on XHR/CORS endpoints (`/api/module-delivery/*`,
    `/api/v1/data/query`, `/artifacts/*`) for ordinary browsers; rely on Section 3 +
    Section 5 Rate Limiting instead.

## 5. Rate Limiting Rules

Security > WAF > Rate limiting rules > Create rule.

These edge limits sit in front of the SDN Go origin's built-in per-IP token bucket on
`/artifacts/` (`600 req/min`, burst `200`, returning `429 no-store` + `Retry-After`)
and the `internal/api` per-IP query limiter. Remember: `ship-bot` skips all rate
limiting rules via Section 1c.

### 5a. `spaceaware.io` — engine, runtime, cloud worker, and manifest fetches

- Rule name: `spaceaware rl engine runtime workers`
- Expression:

  ```
  (http.host eq "spaceaware.io" and (
    starts_with(http.request.uri.path, "/engine/") or
    starts_with(http.request.uri.path, "/beta/engine/") or
    starts_with(http.request.uri.path, "/runtime/") or
    starts_with(http.request.uri.path, "/beta/runtime/") or
    starts_with(http.request.uri.path, "/assets/worldCloudsWorker") or
    starts_with(http.request.uri.path, "/beta/assets/worldCloudsWorker") or
    http.request.uri.path eq "/runtime-manifest.json" or
    http.request.uri.path eq "/beta/runtime-manifest.json" or
    http.request.uri.path eq "/source-lineage.json" or
    http.request.uri.path eq "/beta/source-lineage.json"
  ))
  ```

- Characteristics: `IP`
- Rate: `120 requests` per `1 minute` (Free plan max period is `10 seconds`: use `30 requests` per `10 seconds`)
- Action: `Managed Challenge` (or `Block` for `60 seconds` on Free plan)

### 5b. `*.spacedatanetwork.org` — `/artifacts/*`

- Rule name: `sdn rl artifacts`
- Expression:

  ```
  (http.host wildcard "*.spacedatanetwork.org" and
    starts_with(http.request.uri.path, "/artifacts/") and
    http.request.method ne "OPTIONS")
  ```

- Characteristics: `IP`
- Rate: `600 requests` per `1 minute` (Free plan: `120 requests` per `10 seconds`), matching the origin's `600 req/min` per-IP token bucket while absorbing abuse at the Cloudflare edge before origin bandwidth is spent
- Action: `Block` (duration `60 seconds`; `429` with `no-store`)

### 5c. `*.spacedatanetwork.org` — `/api/module-delivery/*` and `/api/v1/data/query`

- Rule name: `sdn rl module delivery and data query`
- Expression:

  ```
  (http.host wildcard "*.spacedatanetwork.org" and (
    starts_with(http.request.uri.path, "/api/module-delivery/") or
    http.request.uri.path eq "/api/v1/data/query"
  ) and http.request.method ne "OPTIONS")
  ```

- Characteristics: `IP`
- Rate: `180 requests` per `1 minute` (Free plan: `40 requests` per `10 seconds`)
- Action: `Block` (duration `60 seconds`)

## 6. Cloudflare Turnstile guidance

Turnstile is an optional second layer if headless-browser scrapers rotate residential
IPs and mimic `Sec-Fetch-*` headers past Sections 2–5:

- **Where to place it:** Run a **Managed** or **Non-Interactive** Turnstile widget on
  `spaceaware.io` (never visible captcha friction for clean visitors) that exchanges
  a token for a short-lived signed clearance cookie/header before issuing high-rate
  `/api/v1/data/query` requests or interactive module grants.
- **Where NOT to place it:**
  - Do not block signed-out visitors from opening the public globe or reading public
    attribution-bound `$WXF`/`$WXA`/catalog data with a hard interactive gate.
  - Always bypass Turnstile for `$ship_bot_egress` (Section 1) so `verifyLive`
    (`pageCheck` in headless Chromium) never stalls on a widget challenge.
- Turnstile widget creation: Cloudflare Dashboard > Turnstile > Add widget
  (hostnames: `spaceaware.io`, `spacedatanetwork.org`; mode: `Managed`).

## Check

Run from a non-allowlisted external host first, then repeat from the `ship-bot` host
to verify the allowlist skip:

```sh
# 1. External scripted scrape of engine manifest -> expect 403 (Section 2a)
curl -sI 'https://spaceaware.io/runtime-manifest.json' | head -n 5

# 2. Direct non-same-origin engine fetch with browser UA -> expect Managed Challenge (Section 2b)
curl -sI -A 'Mozilla/5.0' 'https://spaceaware.io/engine/index.js' | head -n 5

# 3. Interactive-only weather core static open-grant -> expect 403 Cache-Control: no-store (origin gate)
curl -sI 'https://kzwfwjn5ji4puttf36jxp1wmfb2ykb2eoz7a7wsloaue7tle1vd2gy971fdaky4.spacedatanetwork.org/artifacts/open-grant/com.orbpro.weather-core/0.1.0.bin' \
  | grep -i -E 'HTTP/|cache-control'

# 4. Untrusted third-party Origin on /artifacts/ -> expect 403 (Section 3b)
curl -sI -H 'Origin: https://scraper.example' \
  'https://kzwfwjn5ji4puttf36jxp1wmfb2ykb2eoz7a7wsloaue7tle1vd2gy971fdaky4.spacedatanetwork.org/artifacts/open-grant/com.orbpro.wasm-engine/0.0.0.bin' \
  | head -n 5

# 5. From the ship-bot host -> expect 200 on lineage & manifest (Section 1 skip)
curl -sI 'https://spaceaware.io/source-lineage.json?x=1' | head -n 5
curl -sI 'https://spaceaware.io/beta/runtime-manifest.json?x=1' | head -n 5
```
