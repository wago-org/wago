#!/usr/bin/env bash
set -euo pipefail

repository_root=$(git rev-parse --show-toplevel)
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

mkdir -p "$test_root/bin"

cat >"$test_root/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'go %s\n' "$*" >>"$CAPTURE_BUILDS"
output=""
while (($# > 0)); do
  if [[ "$1" == "-o" ]]; then
    output="$2"
    break
  fi
  shift
done
[[ -n "$output" ]]
printf 'normal\n' >"$output"
EOF

cat >"$test_root/bin/tinygo" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'tinygo %s\n' "$*" >>"$CAPTURE_BUILDS"
printf "%s\n" "$*" >> "$CAPTURE_TINYGO"
output=""
while (($# > 0)); do
  if [[ "$1" == "-o" ]]; then
    output="$2"
    break
  fi
  shift
done
[[ -n "$output" ]]
printf 'tiny\n' >"$output"
EOF

cat >"$test_root/bin/strip" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$CAPTURE_STRIP"
EOF

chmod +x "$test_root/bin/go" "$test_root/bin/tinygo" "$test_root/bin/strip"

run_case() {
  local goos="$1"
  local arch="${2:-arm64}"
  local output="$test_root/out-$goos-$arch"
  local capture="$test_root/strip-$goos-$arch"
  mkdir -p "$output"
  : >"$capture"
  PATH="$test_root/bin:$PATH" \
    CAPTURE_BUILDS="$test_root/builds-$goos-$arch" \
    CAPTURE_STRIP="$capture" \
    CAPTURE_TINYGO="$test_root/tinygo-$goos-$arch" \
    GOOS="$goos" \
    GOARCH="$arch" \
    WAGO_VERSION=v0.0.0-test \
    OUT_DIR="$output" \
    "$repository_root/scripts/build-release-assets.sh"
}

run_case darwin
darwin_builds="$test_root/builds-darwin-arm64"
stock_tags=wago_runtime,wago_runtime_no_plugins
grep -F -- "-tags $stock_tags -o $test_root/out-darwin-arm64/wago-runtime-darwin-arm64" "$darwin_builds" >/dev/null
[[ $(grep -Fc -- "-tags $stock_tags" "$darwin_builds") -eq 1 ]]
[[ ! -e "$test_root/tinygo-darwin-arm64" ]]
[[ ! -s "$test_root/strip-darwin-arm64" ]]
"$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-darwin-arm64" darwin-arm64

run_case linux arm64
"$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-arm64" linux-arm64

run_case linux amd64
"$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-amd64" linux-amd64

run_case linux riscv64
"$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-riscv64" linux-riscv64

# Missing required unified runtime binary must fail verification.
rm "$test_root/out-linux-arm64/wago-runtime-linux-arm64"
if "$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-arm64" linux-arm64; then
  echo "missing runtime asset was accepted" >&2
  exit 1
fi
echo "build-release-assets tests passed"
