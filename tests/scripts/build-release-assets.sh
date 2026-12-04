#!/usr/bin/env bash
set -euo pipefail

repository_root=$(git rev-parse --show-toplevel)
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

mkdir -p "$test_root/bin"

cat >"$test_root/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == env ]]; then
  case "$2" in
    GOOS) printf '%s\n' "$GOOS" ;;
    GOARCH) printf '%s\n' "$GOARCH" ;;
    GOHOSTOS) printf '%s\n' linux ;;
    GOHOSTARCH) printf '%s\n' amd64 ;;
    *) exit 1 ;;
  esac
  exit
fi
if [[ "${1:-}" == -C && "${3:-}" == run && "${4:-}" == ./tests/tools/tinygo-build ]]; then
  shift 8
  exec "$@"
fi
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
darwin_capture="$test_root/strip-darwin-arm64"
darwin_builds="$test_root/builds-darwin-arm64"
stock_tags=wago_runtime,wago_runtime_no_plugins
grep -F -- "-tags $stock_tags -o $test_root/out-darwin-arm64/wago-runtime-standard-normal-darwin-arm64" "$darwin_builds" >/dev/null
grep -F -- "-tags $stock_tags,wago_minimal -o $test_root/out-darwin-arm64/wago-runtime-minimal-normal-darwin-arm64" "$darwin_builds" >/dev/null
grep -F -- "-tags $stock_tags -llvm-features=+lse -o $test_root/out-darwin-arm64/wago-runtime-standard-tiny-darwin-arm64" "$darwin_builds" >/dev/null
grep -F -- "-tags $stock_tags,wago_lean,wago_minimal -llvm-features=+lse -o $test_root/out-darwin-arm64/wago-runtime-minimal-tiny-darwin-arm64" "$darwin_builds" >/dev/null
[[ $(grep -Fc -- "-tags $stock_tags" "$darwin_builds") -eq 4 ]]
grep -Fx -- "-x $test_root/out-darwin-arm64/wago-runtime-standard-tiny-darwin-arm64" "$darwin_capture" >/dev/null
grep -Fx -- "-x $test_root/out-darwin-arm64/wago-runtime-minimal-tiny-darwin-arm64" "$darwin_capture" >/dev/null
[[ $(wc -l <"$darwin_capture") -eq 2 ]]

run_case linux
linux_capture="$test_root/strip-linux-arm64"
grep -Fx -- "-s --strip-section-headers --remove-section=.eh_frame --remove-section=.eh_frame_hdr --remove-section=.comment $test_root/out-linux-arm64/wago-runtime-standard-tiny-linux-arm64" "$linux_capture" >/dev/null
grep -Fx -- "-s --strip-section-headers --remove-section=.eh_frame --remove-section=.eh_frame_hdr --remove-section=.comment $test_root/out-linux-arm64/wago-runtime-minimal-tiny-linux-arm64" "$linux_capture" >/dev/null
[[ $(wc -l <"$linux_capture") -eq 2 ]]

[[ $(grep -c -- '-gc=conservative' "$test_root/tinygo-linux-arm64") -eq 2 ]]
[[ $(grep -c -- '-stack-size=128KB' "$test_root/tinygo-linux-arm64") -eq 2 ]]
[[ $(grep -c -- '-stack-size=128KB' "$test_root/tinygo-darwin-arm64") -eq 2 ]]
run_case linux amd64
[[ $(grep -c -- '-gc=precise' "$test_root/tinygo-linux-amd64") -eq 2 ]]

run_case linux riscv64
[[ ! -e "$test_root/tinygo-linux-riscv64" ]]
[[ ! -s "$test_root/strip-linux-riscv64" ]]
"$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-riscv64" linux-riscv64
# Normal-only riscv64 assets are complete, but Linux ARM64 still requires Tiny.
rm "$test_root/out-linux-arm64/wago-runtime-standard-tiny-linux-arm64"
if "$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-arm64" linux-arm64; then
  echo "missing supported TinyGo asset was accepted" >&2
  exit 1
fi
# Unsupported binaries must never slip into the release's wildcard upload.
printf 'bad\n' > "$test_root/out-linux-riscv64/wago-runtime-standard-tiny-linux-riscv64"
if "$repository_root/scripts/verify-channel-assets.sh" "$test_root/out-linux-riscv64" linux-riscv64; then
  echo "unsupported riscv64 TinyGo asset was accepted" >&2
  exit 1
fi
echo "build-release-assets tests passed"
