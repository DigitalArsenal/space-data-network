#!/usr/bin/env bash
# The update channel E2E (stack #3078): a throwaway feed, two throwaway nodes,
# the real feed-check lane and the real update helper. Needs WASMEDGE_DIR (the
# patched static prefix on a Mac). Prints UPDATE-CHANNEL-E2E PASS.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
export WASMEDGE_DIR="${WASMEDGE_DIR:?set WASMEDGE_DIR to the WasmEdge prefix the node links against}"
work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT
cd "$ROOT"
echo "building the node (the helper) and the fixture daemon..."
scripts/go-with-wasmedge.sh build -o "$work/sdn" ./cmd/spacedatanetwork
scripts/go-with-wasmedge.sh build -o "$work/fixture" ./cmd/update-channel-e2e-daemon
SDN_E2E_UPDATE_CHANNEL=1 SDN_E2E_HELPER_BIN="$work/sdn" SDN_E2E_FIXTURE_BIN="$work/fixture" \
  scripts/go-with-wasmedge.sh test ./internal/node -run "${SDN_E2E_RUN:-^TestUpdateChannelE2E$}" -count=1 -v -timeout 280s
