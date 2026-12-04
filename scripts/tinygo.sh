#!/usr/bin/env bash
set -euo pipefail

compiler=$1
shift
target_os=$(go env GOOS)
target_arch=$(go env GOARCH)
if [[ "$target_os/$target_arch" != darwin/arm64 && "$target_os/$target_arch" != linux/arm64 ]]; then
  exec "$compiler" "$@"
fi

# Compile the SDK launcher for the host when TinyGo is cross-compiling.
if [[ "$compiler" == */* && "$compiler" != /* ]]; then
  compiler="$PWD/$compiler"
fi
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
exec env GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" GOWORK=off \
  go -C "$root" run ./tests/tools/tinygo-build "$target_os" "$target_arch" "$PWD" "${GOWORK:-}" "$compiler" "$@"
