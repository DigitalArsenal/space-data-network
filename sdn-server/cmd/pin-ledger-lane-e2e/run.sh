#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
unset CGO_CFLAGS CGO_LDFLAGS CGO_CXXFLAGS
export WASMEDGE_DIR="${WASMEDGE_DIR:-$HOME/.sdn-wasmedge-static-macos-patched/prefix}"
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local
e2e_toolchain="$(awk '$1 == "toolchain" { print $2; exit }' sdn-server/go.mod)"
e2e_go_bin="$(go env GOPATH)/pkg/mod/golang.org/toolchain@v0.0.1-${e2e_toolchain}.$(go env GOHOSTOS)-$(go env GOHOSTARCH)/bin"
if [[ -x "$e2e_go_bin/go" ]]; then
  export PATH="$e2e_go_bin:$PATH"
fi
e2e_dir="$(mktemp -d "${TMPDIR:-/tmp}/pin-ledger-lane-e2e.XXXXXX")"
trap 'rm -rf "$e2e_dir"' EXIT
export SDN_PIN_LEDGER_E2E_ROOT="$e2e_dir"
./scripts/go-with-wasmedge.sh build -o "$e2e_dir/pin-ledger-lane-e2e" ./cmd/pin-ledger-lane-e2e
"$e2e_dir/pin-ledger-lane-e2e" "$@"
