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
standard_normal="${release_out}/wago-runtime-standard-normal-${release_target}"
minimal_normal="${release_out}/wago-runtime-minimal-normal-${release_target}"
standard_tiny="${release_out}/wago-runtime-standard-tiny-${release_target}"
minimal_tiny="${release_out}/wago-runtime-minimal-tiny-${release_target}"

go_build "" "$manager" ./cli/wago
go_build "" "$installer" ./cli/wago-installer
# The manager builds a separate runtime when plugin providers are selected.
stock_runtime_tags=wago_runtime,wago_runtime_no_plugins
go_build "$stock_runtime_tags" "$standard_normal" ./cli/wago
go_build "$stock_runtime_tags,wago_minimal" "$minimal_normal" ./cli/wago

tinygo_build() {
  local tags="$1"
  local output="$2"
  local package="$3"
  local collector stack_size
  collector=$(bash "$(dirname "${BASH_SOURCE[0]}")/tinygo-collector.sh" "$GOOS" "$GOARCH")
  stack_size=$(scripts/tinygo-stack-size.sh "$GOOS" "$GOARCH")
  local -a args=(
    build -scheduler="${TINYGO_SCHEDULER:-tasks}" -stack-size="$stack_size"
    -no-debug -opt=z "-gc=$collector"
    -ldflags "-X main.version=${WAGO_VERSION}"
  )
  if [[ -n "$tags" ]]; then
    args+=(-tags "$tags")
  fi
  if [[ "$GOOS/$GOARCH" == darwin/arm64 ]]; then
    args+=(-llvm-features=+lse)
  fi
  GOOS="$GOOS" GOARCH="$GOARCH" scripts/tinygo.sh tinygo "${args[@]}" -o "$output" "$package"
}

try_tinygo_build() {
  local tags="$1"
  local output="$2"
  local package="$3"
  if [[ "$GOOS/$GOARCH" == darwin/arm64 || "$GOOS/$GOARCH" == linux/arm64 ]]; then
    tinygo_build "$tags" "$output" "$package"
    return
  fi
  if tinygo_build "$tags" "$output" "$package"; then
    return 0
  fi
  rm -f "$output"
  printf 'warning: TinyGo could not build %s/%s; omitting unsupported asset\n' \
    "$GOOS" "$(basename "$output")" >&2
  return 0
}

if [[ "$release_target" == linux-riscv64 ]]; then
  # Wago's riscv64 backend requires standard Go; do not publish TinyGo stubs.
  rm -f "$standard_tiny" "$minimal_tiny" "$standard_tiny.sha256" "$minimal_tiny.sha256"
else
  try_tinygo_build "$stock_runtime_tags" "$standard_tiny" ./cli/wago
  try_tinygo_build "$stock_runtime_tags,wago_lean,wago_minimal" "$minimal_tiny" ./cli/wago
fi

# TinyGo's no-debug Linux binaries do not use DWARF unwind tables for panic
# reporting or Wago's native trap path. Darwin's linker still retains a large
# local symbol/string table after -no-debug; Apple strip -x removes it while
# preserving the external symbols and valid ad-hoc signature needed to run.
for asset in "$standard_tiny" "$minimal_tiny"; do
  if [[ -s "$asset" ]]; then
    case "$GOOS" in
      darwin)
        strip -x "$asset"
        ;;
      linux)
        strip -s --strip-section-headers \
          --remove-section=.eh_frame --remove-section=.eh_frame_hdr \
          --remove-section=.comment "$asset"
        ;;
    esac
  fi
done

for asset in \
  "$manager" "$installer" \
  "$standard_normal" "$minimal_normal" \
  "$standard_tiny" "$minimal_tiny"; do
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
