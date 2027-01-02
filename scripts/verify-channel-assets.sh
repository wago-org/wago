#!/usr/bin/env bash
set -euo pipefail

release_dir="${1:-.}"
expected_target="${2:-}"
cd "$release_dir"

if [[ -n "$expected_target" ]]; then
  managers=("wago-${expected_target}")
else
  managers=()
  while IFS= read -r manager; do
    managers[${#managers[@]}]="$manager"
  done < <(
      find . -maxdepth 1 -type f -name 'wago-*' \
        ! -name 'wago-runtime-*' ! -name 'wago-installer-*' ! -name 'wago-installer.*' ! -name '*.sha256' \
        -print | sed 's|^\./||' | sort
    )
fi

if [[ "${#managers[@]}" -eq 0 ]]; then
  echo "no Wago CLI assets found" >&2
  exit 1
fi

for manager in "${managers[@]}"; do
  target="${manager#wago-}"
  assets=(
    "$manager"
    "wago-installer-${target}"
    "wago-runtime-${target}"
  )
  for asset in "${assets[@]}"; do
    if [[ ! -s "$asset" ]]; then
      echo "missing release asset: $asset" >&2
      exit 1
    fi
    if [[ ! -s "${asset}.sha256" ]]; then
      echo "missing release checksum: ${asset}.sha256" >&2
      exit 1
    fi
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum --check "${asset}.sha256"
    else
      shasum -a 256 --check "${asset}.sha256"
    fi
  done
done

if [[ "${REQUIRE_INSTALLER_APE:-0}" == "1" || -e "wago-installer.com" || -e "wago-installer.com.sha256" ]]; then
  if [[ ! -s "wago-installer.com" ]]; then
    echo "missing release asset: wago-installer.com" >&2
    exit 1
  fi
  if [[ ! -s "wago-installer.com.sha256" ]]; then
    echo "missing release checksum: wago-installer.com.sha256" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum --check "wago-installer.com.sha256"
  else
    shasum -a 256 --check "wago-installer.com.sha256"
  fi
fi

printf 'verified %d platform set(s): installer + CLI + full runtime\n' "${#managers[@]}"
