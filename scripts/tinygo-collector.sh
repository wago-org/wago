#!/usr/bin/env bash
set -euo pipefail

case "$1/$2" in
  linux/amd64) printf '%s\n' precise ;;
  *) printf '%s\n' conservative ;;
esac
