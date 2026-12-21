#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CORE_DIR="$(cd "$SCRIPT_DIR/../core" && pwd)"
OUT_ROOT="$SCRIPT_DIR/build"
XCFRAMEWORK_OUT="$OUT_ROOT/SDNCore.xcframework"

# Ensure canonical SDS v1.363.0 C++ headers and FlatBuffers runtime includes exist
if [[ ! -f "$CORE_DIR/build/generated/sds_mobile_generated.h" ]] || [[ ! -f "$CORE_DIR/build/include/flatbuffers/flatbuffers.h" ]]; then
  node "$CORE_DIR/generate-sds-headers.mjs"
fi

SOURCES=(
  "$CORE_DIR/src/sdn_crypto.cpp"
  "$CORE_DIR/src/sdn_dva.cpp"
  "$CORE_DIR/src/sdn_epm_cache.cpp"
  "$CORE_DIR/src/sdn_identity.cpp"
  "$CORE_DIR/src/sdn_overflight.cpp"
  "$CORE_DIR/src/sdn_opsec_gnss.cpp"
  "$CORE_DIR/src/sdn_push.cpp"
)

HEADERS_STAGE="$OUT_ROOT/headers"
rm -rf "$HEADERS_STAGE" "$XCFRAMEWORK_OUT"
mkdir -p "$HEADERS_STAGE"
cp "$CORE_DIR/include/sdn_core.h" "$HEADERS_STAGE/sdn_core.h"
cat > "$HEADERS_STAGE/module.modulemap" <<'EOF'
module CSDNCore {
  header "sdn_core.h"
  export *
}
EOF

build_slice() {
  local slice_name="$1"
  local sdk_name="$2"
  local target_triple="$3"
  local min_flag="$4"

  local sdk_path
  sdk_path="$(xcrun --sdk "$sdk_name" --show-sdk-path)"
  local cxx
  cxx="$(xcrun --sdk "$sdk_name" --find clang++)"
  local libtool_bin
  libtool_bin="$(xcrun --sdk "$sdk_name" --find libtool)"

  local obj_dir="$OUT_ROOT/obj-$slice_name"
  local lib_path="$OUT_ROOT/lib-$slice_name/libsdncore.a"
  rm -rf "$obj_dir" "$(dirname "$lib_path")"
  mkdir -p "$obj_dir" "$(dirname "$lib_path")"

  local objs=()
  local pids=()
  for src in "${SOURCES[@]}"; do
    local base
    base="$(basename "$src" .cpp)"
    local obj="$obj_dir/$base.o"
    "$cxx" -std=c++17 -O2 -fPIC -fvisibility=hidden -fvisibility-inlines-hidden \
      -target "$target_triple" "$min_flag" \
      -isysroot "$sdk_path" \
      -I"$CORE_DIR/include" \
      -I"$CORE_DIR/build/generated" \
      -I"$CORE_DIR/build/include" \
      -Wall -Wextra -Wno-unused-parameter \
      -c "$src" -o "$obj" &
    pids+=($!)
    objs+=("$obj")
  done
  for pid in "${pids[@]}"; do
    wait "$pid"
  done

  "$libtool_bin" -static -o "$lib_path" "${objs[@]}"
  echo "[xcframework] built $slice_name ($sdk_name / $target_triple) -> $lib_path"
}

build_slice "ios-arm64" "iphoneos" "arm64-apple-ios17.0" "-miphoneos-version-min=17.0"
build_slice "ios-sim-arm64" "iphonesimulator" "arm64-apple-ios17.0-simulator" "-mios-simulator-version-min=17.0"
build_slice "macos-arm64" "macosx" "arm64-apple-macos14.0" "-mmacosx-version-min=14.0"

xcodebuild -create-xcframework \
  -library "$OUT_ROOT/lib-ios-arm64/libsdncore.a" -headers "$HEADERS_STAGE" \
  -library "$OUT_ROOT/lib-ios-sim-arm64/libsdncore.a" -headers "$HEADERS_STAGE" \
  -library "$OUT_ROOT/lib-macos-arm64/libsdncore.a" -headers "$HEADERS_STAGE" \
  -output "$XCFRAMEWORK_OUT"

echo "[xcframework] SUCCESS -> $XCFRAMEWORK_OUT"
