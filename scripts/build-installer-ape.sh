#!/usr/bin/env bash
set -euo pipefail

: "${WAGO_VERSION:?WAGO_VERSION is required}"

out_dir="${OUT_DIR:-.}"
input_dir="${INPUT_DIR:-}"
compression="${APE_COMPRESSION:-cape}"
go_ape_pkg="${GO_APE_INSTALL_PKG:-github.com/JairusSW/go-ape/cmd/go-ape@latest}"

mkdir -p "$out_dir"

resolve_go_ape() {
  if [[ -n "${GO_APE_BIN:-}" ]]; then
    printf '%s\n' "$GO_APE_BIN"
    return 0
  fi
  if command -v go-ape >/dev/null 2>&1; then
    command -v go-ape
    return 0
  fi
  local gobin gopath exe="go-ape"
  if [[ "$(go env GOOS)" == "windows" ]]; then
    exe="go-ape.exe"
  fi
  if [[ -n "${HOME:-}" && -x "$HOME/.go-ape/bin/$exe" ]]; then
    printf '%s\n' "$HOME/.go-ape/bin/$exe"
    return 0
  fi
  gobin="$(go env GOBIN)"
  if [[ -n "$gobin" && -x "$gobin/$exe" ]]; then
    printf '%s\n' "$gobin/$exe"
    return 0
  fi
  gopath="$(go env GOPATH)"
  if [[ -n "$gopath" && -x "$gopath/bin/$exe" ]]; then
    printf '%s\n' "$gopath/bin/$exe"
    return 0
  fi
  go install "$go_ape_pkg" >&2
  if [[ -n "$gobin" && -x "$gobin/$exe" ]]; then
    printf '%s\n' "$gobin/$exe"
    return 0
  fi
  if [[ -n "$gopath" && -x "$gopath/bin/$exe" ]]; then
    printf '%s\n' "$gopath/bin/$exe"
    return 0
  fi
  command -v go-ape
}

go_ape_bin="$(resolve_go_ape)"
output="${out_dir}/wago-installer.com"

# Universal APE installer covering Windows (amd64 & arm64), Linux (amd64, arm64,
# riscv64), and macOS (amd64 & arm64) with CAPE compression.
ape_targets=(
  windows-amd64
  windows-arm64
  linux-amd64
  linux-arm64
  linux-riscv64
  darwin-amd64
  darwin-arm64
)

stage_dir=""
cleanup() {
  if [[ -n "$stage_dir" ]]; then
    rm -rf "$stage_dir"
  fi
}
trap cleanup EXIT

pack_args=(
  pack
  -o "$output"
  --compress "$compression"
  --metadata "component=wago-installer"
  --metadata "version=${WAGO_VERSION}"
)

if [[ -n "$input_dir" ]]; then
  for target in "${ape_targets[@]}"; do
    bin="${input_dir}/wago-installer-${target}"
    if [[ ! -s "$bin" ]]; then
      echo "missing prebuilt installer binary for APE packing: $bin" >&2
      exit 1
    fi
    pack_args+=("--${target}" "$bin")
  done
else
  stage_dir="$(mktemp -d)"
  for target in "${ape_targets[@]}"; do
    goos="${target%-*}"
    goarch="${target#*-}"
    bin="${stage_dir}/wago-installer-${target}"
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
      -trimpath \
      -ldflags="-s -w -X main.version=${WAGO_VERSION}" \
      -o "$bin" \
      ./cli/wago-installer
    pack_args+=("--${target}" "$bin")
  done
fi

"$go_ape_bin" "${pack_args[@]}"
chmod +x "$output"
"$go_ape_bin" verify "$output" >/dev/null

asset_dir="$(dirname "$output")"
asset_name="$(basename "$output")"
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$asset_dir" && sha256sum "$asset_name" > "${asset_name}.sha256")
else
  (cd "$asset_dir" && shasum -a 256 "$asset_name" > "${asset_name}.sha256")
fi
