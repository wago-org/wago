#!/usr/bin/env bash
set -euo pipefail

: "${GOOS:?GOOS is required}"
: "${GOARCH:?GOARCH is required}"
: "${WAGO_VERSION:?WAGO_VERSION is required}"

release_out="${OUT_DIR:-.}"
release_target="${GOOS}-${GOARCH}"
mkdir -p "$release_out"

go_build() {
  local tags="$1"
  local output="$2"
  local package="$3"
  local -a args=(build -trimpath -ldflags="-s -w -X main.version=${WAGO_VERSION}")
  if [[ -n "$tags" ]]; then
    args+=(-tags "$tags")
  fi
  CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go "${args[@]}" -o "$output" "$package"
}

manager="${release_out}/wago-${release_target}"
installer="${release_out}/wago-installer-${release_target}"
runtime_bin="${release_out}/wago-runtime-${release_target}"

go_build "" "$manager" ./cli/wago
go_build "" "$installer" ./cli/wago-installer
# Ship a single full-ability runtime binary per platform (no standard/minimal split).
go_build "wago_runtime,wago_runtime_no_plugins" "$runtime_bin" ./cli/wago

for asset in "$manager" "$installer" "$runtime_bin"; do
  if [[ ! -s "$asset" ]]; then
    continue
  fi
  asset_dir="$(dirname "$asset")"
  asset_name="$(basename "$asset")"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$asset_dir" && sha256sum "$asset_name" > "${asset_name}.sha256")
  else
    (cd "$asset_dir" && shasum -a 256 "$asset_name" > "${asset_name}.sha256")
  fi
done
