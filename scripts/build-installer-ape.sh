#!/usr/bin/env bash
set -euo pipefail

: "${WAGO_VERSION:?WAGO_VERSION is required}"

out_dir="${OUT_DIR:-.}"
input_dir="${INPUT_DIR:-}"
compression="${APE_COMPRESSION:-zstd}"
gape_pkg="${GAPE_INSTALL_PKG:-github.com/JairusSW/gape/cmd/gape@latest}"

mkdir -p "$out_dir"

resolve_gape() {
  if [[ -n "${GAPE_BIN:-}" ]]; then
    printf '%s\n' "$GAPE_BIN"
    return 0
  fi
  if command -v gape >/dev/null 2>&1; then
    command -v gape
    return 0
  fi
  local gobin gopath exe="gape"
  if [[ "$(go env GOOS)" == "windows" ]]; then
    exe="gape.exe"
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
  go install "$gape_pkg" >&2
  if [[ -n "$gobin" && -x "$gobin/$exe" ]]; then
    printf '%s\n' "$gobin/$exe"
    return 0
  fi
  if [[ -n "$gopath" && -x "$gopath/bin/$exe" ]]; then
    printf '%s\n' "$gopath/bin/$exe"
    return 0
  fi
  command -v gape
}

gape_bin="$(resolve_gape)"
output="${out_dir}/wago-installer.com"

# Windows/amd64 PE32+ at offset 0 runs natively on Windows x64 and via Prism
# emulation on Windows ARM64, while all Unix platforms execute their native
# Mach-O/ELF64 payloads from the PKZIP overlay.
ape_targets=(
  windows-amd64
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

"$gape_bin" "${pack_args[@]}"
chmod +x "$output"
"$gape_bin" verify "$output" >/dev/null

asset_dir="$(dirname "$output")"
asset_name="$(basename "$output")"
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$asset_dir" && sha256sum "$asset_name" > "${asset_name}.sha256")
else
  (cd "$asset_dir" && shasum -a 256 "$asset_name" > "${asset_name}.sha256")
fi
