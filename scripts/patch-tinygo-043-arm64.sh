#!/usr/bin/env bash
set -euo pipefail

tinygo_bin=${TINYGO:-tinygo}
case "$("$tinygo_bin" version)" in
  'tinygo version 0.43.0 '*) ;;
  *) echo 'patch-tinygo-043-arm64: expected TinyGo 0.43.0' >&2; exit 1 ;;
esac

sdk=$(cd "$("$tinygo_bin" env TINYGOROOT)" && pwd -P)
patch_file=$(cd "$(dirname "$0")" && pwd -P)/tinygo-043-arm64-task-stacks.patch
test -f "$sdk/src/runtime/gc_blocks.go"
# A local SDK may live inside a Wago checkout. Apply paths relative to the SDK.
export GIT_CEILING_DIRECTORIES="$(dirname "$sdk")"
if git -C "$sdk" apply --reverse --check "$patch_file" 2>/dev/null; then
  echo 'TinyGo ARM64 task stack patch already applied'
  exit 0
fi
git -C "$sdk" apply --check "$patch_file"
git -C "$sdk" apply "$patch_file"
echo 'TinyGo ARM64 task stack patch applied'
