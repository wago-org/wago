#!/usr/bin/env bash
set -euo pipefail

case "$1/$2" in
  darwin/arm64|linux/arm64) printf '%s\n' 128KB ;;
  *) printf '%s\n' "${TINYGO_STACK_SIZE:-256KB}" ;;
esac
