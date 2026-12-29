#!/usr/bin/env bash
set -euo pipefail

repository_root=$(git rev-parse --show-toplevel)
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

mkdir -p "$test_root/bin" "$test_root/staged" "$test_root/out"

cat >"$test_root/bin/go-ape" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'go-ape %s\n' "$*" >>"$CAPTURE_GO_APE"
if [[ "$1" == "pack" ]]; then
  output=""
  shift
  while (($# > 0)); do
    if [[ "$1" == "-o" ]]; then
      output="$2"
      shift 2
      continue
    fi
    shift
  done
  [[ -n "$output" ]]
  printf '#!/bin/sh\necho v0.0.0-test\n' >"$output"
  exit 0
fi
if [[ "$1" == "verify" ]]; then
  [[ -s "$2" ]]
  exit 0
fi
exit 1
EOF
chmod +x "$test_root/bin/go-ape"

for target in windows-amd64 windows-arm64 linux-amd64 linux-arm64 linux-riscv64 darwin-amd64 darwin-arm64; do
  printf 'installer-%s\n' "$target" >"$test_root/staged/wago-installer-$target"
done

CAPTURE_GO_APE="$test_root/go-ape.log" \
  GO_APE_BIN="$test_root/bin/go-ape" \
  WAGO_VERSION="v0.0.0-test" \
  INPUT_DIR="$test_root/staged" \
  OUT_DIR="$test_root/out" \
  "$repository_root/scripts/build-installer-ape.sh"

[[ -x "$test_root/out/wago-installer.com" ]]
[[ -s "$test_root/out/wago-installer.com.sha256" ]]
grep -F -- "pack -o $test_root/out/wago-installer.com --compress cape --metadata component=wago-installer --metadata version=v0.0.0-test" "$test_root/go-ape.log" >/dev/null
for target in windows-amd64 windows-arm64 linux-amd64 linux-arm64 linux-riscv64 darwin-amd64 darwin-arm64; do
  grep -F -- "--${target} $test_root/staged/wago-installer-${target}" "$test_root/go-ape.log" >/dev/null
done
grep -F -- "verify $test_root/out/wago-installer.com" "$test_root/go-ape.log" >/dev/null

# Verify channel asset checker accepts wago-installer.com and enforces REQUIRE_INSTALLER_APE=1.
mkdir -p "$test_root/release"
for name in \
  wago-linux-amd64 \
  wago-installer-linux-amd64 \
  wago-runtime-standard-normal-linux-amd64 \
  wago-runtime-minimal-normal-linux-amd64 \
  wago-runtime-standard-tiny-linux-amd64 \
  wago-runtime-minimal-tiny-linux-amd64; do
  printf '%s\n' "$name" >"$test_root/release/$name"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$test_root/release" && sha256sum "$name" >"${name}.sha256")
  else
    (cd "$test_root/release" && shasum -a 256 "$name" >"${name}.sha256")
  fi
done

if REQUIRE_INSTALLER_APE=1 "$repository_root/scripts/verify-channel-assets.sh" "$test_root/release" >/dev/null 2>&1; then
  echo "missing wago-installer.com was unexpectedly accepted when REQUIRE_INSTALLER_APE=1" >&2
  exit 1
fi

cp "$test_root/out/wago-installer.com" "$test_root/out/wago-installer.com.sha256" "$test_root/release/"
REQUIRE_INSTALLER_APE=1 "$repository_root/scripts/verify-channel-assets.sh" "$test_root/release" >/dev/null

sh -n "$repository_root/install.sh"
echo "build-installer-ape tests passed"
