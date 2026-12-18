#!/usr/bin/env bash
# The CI lanes a change needs (stack #2795): a lane runs when a file it tests
# changed. Prints lane=true|false lines for $GITHUB_OUTPUT.
#
#   git diff --name-only --no-renames <base> <head> | scripts/ci-changes.sh
#   scripts/ci-changes.sh all <reason>       every lane (manual and nightly runs)
#
# A change to CI itself runs every lane. The patterns are folders and file
# names, nothing cleverer: what they miss, the nightly full run finds.
set -euo pipefail

EVERYTHING='^(\.github/|\.gitmodules$|scripts/(ci-local\.sh|ci-changes\.sh|go-with-wasmedge\.sh|build-static-wasmedge\.sh|wasmedge-static-env\.sh)$|sdn-server/go\.(mod|sum)$)'

# lane, then the changed paths it runs for (an extended regular expression).
LANES='
go          ^sdn-server/
store       ^sdn-server/internal/(storage|flatsqlrt|flatsqldrv|wasmrt)/
migrations  ^sdn-server/(internal/storage/|cmd/spacedatanetwork/(store_|format2_|legacy_))
runtime     ^sdn-server/(internal/(wasmrt|flatsqlrt)/|cmd/spacedatanetwork/(substrate_|prewarm_))
update      ^(sdn-server/(internal/(update|updatesign)/|cmd/sdn-update-signal-signer/|cmd/spacedatanetwork/update_|internal/(node|api)/update_)|packages/sdn-updater-module/)
publication ^sdn-server/(internal/(datasync|syncwire|publicationstate|pubsub|kubo|pinpolicy|logservice)/|cmd/spacedatanetwork/(publication_|sync_|lane_)|internal/node/(dataset_|follow|subscription|advertisement|kubo|blockstore)|internal/api/(dataset|publication|publish|sync|pubsub|pinning))
dashboard   ^(sdn-server/|sdn-js/ui/|sdn-js/scripts/dashboard-engine)
demo        ^(plugin-demo/|sdn-server/internal/api/)
js          ^(sdn-js/|sdn-server/cmd/js-interop-host/|suite\.versions\.json$)
delivery    ^(sdn-js/|packages/|tests/isomorphic/|package(-lock)?\.json$|scripts/module-placement)
installer   ^(scripts|docs)/install\.ps1$
'
# The lanes that build against the shared patched WasmEdge prefix.
PREFIX_LANES=' go store migrations runtime update publication dashboard demo js '

if [[ "${1:-}" == all ]]; then
  changed=''
  everything="${2:-every lane}"
else
  # SpaceAware-UI is its own repository: a pin bump for it tests nothing here.
  changed="$(grep -Ev '^sdn-js/spaceaware-ui(/|$)' || true)"
  everything=''
  if grep -qE "$EVERYTHING" <<< "$changed"; then
    everything="$(grep -E "$EVERYTHING" <<< "$changed" | head -n 1) changed"
  fi
fi

prefix=false
running=()
while read -r lane pattern; do
  [[ -n "$lane" ]] || continue
  run=false
  if [[ -n "$everything" ]] || grep -qE "$pattern" <<< "$changed"; then run=true; fi
  echo "$lane=$run"
  if [[ "$run" == true ]]; then
    running+=("$lane")
    [[ "$PREFIX_LANES" != *" $lane "* ]] || prefix=true
  fi
done <<< "$LANES"
echo "prefix=$prefix"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    if [[ -n "$everything" ]]; then echo "Every lane runs: $everything."
    else echo "$(grep -c . <<< "$changed" || true) changed path(s). Lanes that run: ${running[*]:-none} (preflight always runs)."
    fi
  } >> "$GITHUB_STEP_SUMMARY"
fi
