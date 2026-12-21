# Module-delivery grant policy

`grant-policy.json` deploys to a provider's **plugin root**, beside `catalog.json`:

```
/opt/data/license/plugins/grant-policy.json      # host-01
```

It is read once at boot by `license.LoadPluginRegistry` and enforced at the admit
point in `node.planCatalogPublication`. Changing it needs an edit and a restart —
never a rebuild.

## Why it exists

The only entitlement control on the wire is `PLG.ALLOWED_XPUBS`, and the licensing
key server reads an **empty** allowlist as *unrestricted*. That is a reasonable
rule and it is also unfalsifiable: an empty allowlist cannot tell "this module is
genuinely open" apart from "nobody set one". On 2026-08-07 a throwaway anonymous
identity holding no entitlement was issued a grant for `com.orbpro.ffm`, and an
audit of the live catalog found **all 43 published modules with an empty
allowlist**. See `graph/tasks/sdn-allowed-xpubs-not-enforced.md`.

The policy names the difference. It does not move any grant decision into the Go
host — grants stay in the licensing WASM key server, which is application logic.
The host decides only whether it provisions a module's **content key** at all.
A module the host refuses has no key inside the guest, so no grant for it is
reachable by any path, and the key server answers `module_not_found` — a refusal
distinguishable from a transport failure.

## Where paid modules live (owner 2026-10-02)

A paid module (`ENTITLED` in the provider's `modules.pmm`) lives in exactly one
of two places:

- **The Sandcastle gallery**, for gallery use. The gallery host
  (orbpro.edgesource.dev, behind Cloudflare Access) ships the module files and
  the gallery loads them from there. It never asks SDN.
- **This node, protected by key.** The module's rule is `allowlist` and its
  catalog entry lists the entitled wallets in `allowed_xpubs`. A grant also
  needs the wallet's proof that it holds that account key (the requester `$EPM`
  ChainProof, verified by the licensing key server).

A paid module is never `open` on SDN. Free modules and the test fixtures the SDN
test page loads are `open`.

## Policies

| policy | meaning |
| --- | --- |
| `allowlist` | **Default, fail-closed.** Only `ALLOWED_XPUBS` members. An allowlist policy with an *empty* list publishes nothing. |
| `open` | Any identity that passes the licensing challenge. Explicit, never inferred. |
| `link-key` | Legacy label for `open` (the private-gallery capability URL). Unused since 2026-10-02: the gallery no longer asks SDN. |

Precedence, highest first:

1. `enforce_allowlist_only` — the operator lockdown switch.
2. the first matching rule in `modules`, when it is `"pinned": true`.
3. the module's own `catalog.json` `grant_policy` (the publisher's declaration).
4. the first matching rule in `modules` (`match` supports one trailing `*`).
5. `default_policy`.
6. the built-in default, `allowlist`.

A module declared `open`/`link-key` that *also* carries a non-empty allowlist is
**narrowed** to `allowlist`: a declared list is a restriction, and the
restriction wins.

## Pinned rules

A rule with `"pinned": true` (allowlist rules only) is a floor the publisher
cannot lower. For a module it matches (for example
`com.digitalarsenal.closed.rpo-engagement-guidance`):

- a `plugins publish-orbpro` that declares another policy (`--grant-policy open`),
  lists `"*"` (any account) or lists nobody is refused, and so is a
  `plugins entitle` that adds `"*"`;
- a `catalog.json` row that declares `open`, lists `"*"` or lists nobody is not
  provisioned at boot, so no grant can be issued for it.

## Console AI assistant (`com.spaceaware.ai-assistant*`)

`com.spaceaware.ai-assistant*` (the console assistant's harness and calling
code; stack `#1663`/`#1665`/`#2283`, owner 2026-12-14) uses
`policy: "allowlist"` with `open_grant_artifact: false` (static
`/artifacts/open-grant/` disabled) and catalog `allowed_xpubs: ["*"]`: it is
encrypted and delivered only through the interactive `$LCH`/`$LPF`/`$LGR`
grants system. For now any authenticated account proving its account key can
request; anonymous/unauthenticated requests are refused. Its E2E is
`scripts/ai-assistant-entitlement.e2e.mjs`.

## Lockdown

```json
{ "enforce_allowlist_only": true }
```

Every module snaps back to `allowlist`; anything unentitled stops being served.
To close a single module instead, delete its rule or set its policy to
`allowlist`.

## Entitling a module

Edit `allowed_xpubs` on the module's `catalog.json` entry and restart (both
files are read only at boot), or publish it with the list:

```
spacedatanetwork plugins publish-orbpro --allowed-xpub <xpub> --grant-policy allowlist ...
```

The xpub is the wallet's account xpub (`m/44'/0'/0'`): the 111-character
`xpub…` string the console's **Copy account key** gives, and the `xpub` a node's
`/api/accounts` lists beside each account's `signing_pubkey_hex`. The key server
matches it byte for byte against the xpub the requester's wallet proves, so a
publish or entitlement refuses any entry that is not `"*"` or a checksum-valid
`xpub…`. A 64-hex-character key is a sign-in key (Ed25519), not an account
xpub, and is refused with that reason. The wallet must also sign the session
key's proof for the requesting origin, so a copied xpub is not enough.

## FFM is free (owner 2026-10-24)

`com.orbpro.ffm` is `open`: any identity that passes the licensing challenge is
granted, with no account. Its rule here says `open`, and its `catalog.json` row
declares `open` with no `allowed_xpubs` (a listed xpub narrows `open` back to
`allowlist`). FFM has one name: no row or rule exists for any other, and a
request for an unknown module is refused.
`com.spacedatanetwork.sdn-ap-propagator` (SDN-AP is open source and free) has
the same `open` rule, so its publication is granted to any identity unless its
own row declares otherwise.

The signed `modules.pmm` row for `com.orbpro.ffm` is `ANONYMOUS`: it publishes
the module's portable bytes at `/modules/com.orbpro.ffm/<version>/module.wasm`,
and a client verifies the trailer-stripped SHA-256 against the row's
`CONTENT_HASH`. `modules.pmm` and the licensing `catalog.json` are separate
declarations; changing one never changes the other. The node re-signs
`modules.pmm` every 6 hours and at boot.

FFM is published once: its license row and its `modules.pmm` row carry the same
version, and the bytes a grant delivers hash to the row's `CONTENT_HASH`. The
probe below fails a module that breaks either when given `--same-version`.

A new publication of a module retires its earlier versions after
`retire_superseded_after_seconds` (default 10 minutes, maximum 7200, two hours;
7201 or more refuses the policy file at boot), so a grant request must name the
version the catalog row currently holds. To keep a page loaded from the previous
release working for as long as that release's files stay served, set it to
`7200` in the node's `grant-policy.json` and restart the node.

A per-module rule may also set `retain_previous_versions` (`0`..`16`, default
`0`; stack `#2678`) to persist the last *N* superseded encrypted versions of
that module under `<plugin-root>/<id>/retained/` and keep them grantable across
both engine ships and daemon restarts. Every retained version inherits the
module's current grant policy and allowlist (so lockdown or revocation applies
immediately to all versions), and versions pushed past the *N*-version window
retire and unpin normally after `retire_superseded_after_seconds`.

Check the live state with the stack probe. It proves a fresh anonymous identity
for the origin, requests each module over the grant lane, checks the delivered
bytes against the signed catalog, and exits 0 only when every probed module is
granted:

```
node deployment/module-grant-probe.mjs https://spaceaware.io --anon --only com.orbpro.ffm      # GRANTED, exit 0
node deployment/module-grant-probe.mjs https://spaceaware.io --anon --only com.orbpro.rf-fspl   # REFUSED (paid), exit 1
```

## Audit

Every boot writes one `grant-audit dir=publish` line per module (module, policy,
source, allowlist size, outcome) plus a summary naming the full open set and the
full refused set. Every licensing frame that crosses the libp2p boundary writes a
`grant-audit dir=request|response` line (module, requester **fingerprint**,
policy in force, outcome, provider reason). Raw xpubs never appear in a log:
they are wallet-linkable across every module a party ever requests, so only
`xpub:<first 8 bytes of sha256, hex>` is printed.

```
journalctl -u <unit> | grep grant-audit
```
