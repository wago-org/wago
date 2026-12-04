#!/usr/bin/env bash
# Build the supported release profiles, enforce target-specific byte budgets,
# and emit both the CI-card fragment and machine-readable symbol attribution.
set -euo pipefail

report="${SIZE_REPORT:-ci-card/size.md}"
baseline_ref="${CARD_BASELINE_REF:-}"
target_os="${SIZE_GOOS:-linux}"
target_arch="${SIZE_GOARCH:-amd64}"

root=$(git rev-parse --show-toplevel) || {
  printf 'wago: not inside a git repository\n' >&2
  exit 1
}
cd "$root"
mkdir -p "$(dirname "$report")"

profile_tsv="${SIZE_PROFILE_REPORT:-$(dirname "$report")/size-profiles.tsv}"
symbol_tsv="${SIZE_SYMBOL_REPORT:-$(dirname "$report")/size-symbols.tsv}"
budgets="$root/scripts/release-size-budgets.tsv"
baseline_cache="${SIZE_BASELINE_CACHE_DIR:-}"
build_tmp=$(mktemp -d)
baseline_tmp=""
cleanup() {
  if [[ -n "$baseline_tmp" ]]; then
    git worktree remove --force "$baseline_tmp" >/dev/null 2>&1 || true
  fi
  rm -rf -- "$build_tmp"
}
trap cleanup EXIT

human() {
  awk -v b="$1" 'BEGIN { if (b>=1048576) printf "%.2f MiB", b/1048576; else printf "%.0f KiB", b/1024 }'
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  else
    shasum -a 256 "$1" | awk '{ print $1 }'
  fi
}

budget_for() {
  awk -F '\t' -v name="$1" '$1 == name { print $2; exit }' "$budgets"
}

# profile_spec prints: name, tags, package, toolchain.
profile_specs() {
  printf '%s|%s|%s|%s\n' \
    manager '' ./cli/wago go \
    runtime-standard wago_runtime,wago_runtime_no_plugins ./cli/wago go \
    runtime-minimal wago_runtime,wago_runtime_no_plugins,wago_minimal ./cli/wago go \
    runtime-minimal-tiny wago_runtime,wago_runtime_no_plugins,wago_lean,wago_minimal ./cli/wago tinygo
}

build_profile() {
  local dir="$1" name="$2" tags="$3" package="$4" toolchain="$5" output="$6" symbols="${7:-false}"
  local -a args
  if [[ "$toolchain" == go ]]; then
    local ldflags='-s -w -X main.version=0.0.0'
    if [[ "$symbols" == true ]]; then
      ldflags='-w -X main.version=0.0.0'
    fi
    args=(build -buildvcs=false -trimpath -ldflags="$ldflags")
    if [[ -n "$tags" ]]; then
      args+=(-tags "$tags")
    fi
    (cd "$dir" && CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" go "${args[@]}" -o "$output" "$package")
    return
  fi
  command -v tinygo >/dev/null 2>&1 || return 2
  local collector stack_size=256KB
  local -a tinygo_command=(tinygo)
  collector=$(bash "$(dirname "${BASH_SOURCE[0]}")/tinygo-collector.sh" "$target_os" "$target_arch")
  # Each checked-out revision owns its TinyGo build configuration.
  if [[ -x "$dir/scripts/tinygo.sh" ]]; then
    tinygo_command=(scripts/tinygo.sh tinygo)
    stack_size=$("$dir/scripts/tinygo-stack-size.sh" "$target_os" "$target_arch")
  fi
  args=(build -scheduler=tasks "-stack-size=$stack_size" -no-debug -opt=z "-gc=$collector" -ldflags '-X main.version=0.0.0')
  if [[ -n "$tags" ]]; then
    args+=(-tags "$tags")
  fi
  (cd "$dir" && GOOS="$target_os" GOARCH="$target_arch" "${tinygo_command[@]}" "${args[@]}" -o "$output" "$package")
  if [[ "$target_os" == linux ]]; then
    # A GNU-compatible override supports reproducible cross-host qualification.
    # LLVM's fallback preserves ELF segment gaps even after removing .eh_frame,
    # so its file size is not equivalent to the GNU-stripped CI release artifact.
    if [[ -n "${SIZE_STRIP_TOOL:-}" ]]; then
      "$SIZE_STRIP_TOOL" -s --strip-section-headers --remove-section=.eh_frame --remove-section=.eh_frame_hdr --remove-section=.comment "$output"
    elif command -v strip >/dev/null 2>&1 && strip --help 2>&1 | grep -q -- '--strip-section-headers'; then
      strip -s --strip-section-headers --remove-section=.eh_frame --remove-section=.eh_frame_hdr --remove-section=.comment "$output"
    elif command -v llvm-strip >/dev/null 2>&1; then
      llvm-strip --strip-sections "$output"
    elif [[ -x /opt/homebrew/opt/llvm/bin/llvm-strip ]]; then
      /opt/homebrew/opt/llvm/bin/llvm-strip --strip-sections "$output"
    fi
  fi
}

printf 'profile\ttarget\tbytes\tbudget_bytes\tdelta_bytes\n' >"$profile_tsv"
printf 'profile\trank\tbytes\ttype\tsymbol\n' >"$symbol_tsv"

have_baseline=false
baseline_sha=""
baseline_identity=""
baseline_cache_valid=false
if [[ -n "$baseline_ref" ]] && git rev-parse --verify -q "$baseline_ref^{commit}" >/dev/null; then
  baseline_sha=$(git rev-parse "$baseline_ref^{commit}")
  go_toolchain=$(go version)
  tinygo_toolchain=$(tinygo version 2>/dev/null || printf 'unavailable')
  if [[ -n "${SIZE_STRIP_TOOL:-}" ]]; then
    strip_toolchain=$("$SIZE_STRIP_TOOL" --version | sed -n '1p')
  else
    strip_toolchain=$(strip --version 2>/dev/null | sed -n '1p' || llvm-strip --version 2>/dev/null | sed -n '1p' || printf 'unavailable')
  fi
  baseline_identity=$(printf '%s\n' \
    "source=$baseline_sha" \
    "target=$target_os/$target_arch" \
    "go=$go_toolchain" \
    "tinygo=$tinygo_toolchain" \
    "strip=$strip_toolchain" \
    "build_script=$(sha256_file "$0")" \
    "budgets=$(sha256_file "$budgets")")
  if [[ -n "$baseline_cache" ]]; then
    mkdir -p "$baseline_cache"
    if [[ -f "$baseline_cache/identity" ]] && cmp -s "$baseline_cache/identity" <(printf '%s\n' "$baseline_identity"); then
      baseline_cache_valid=true
    else
      printf '%s\n' "$baseline_identity" >"$baseline_cache/.identity.tmp"
      mv "$baseline_cache/.identity.tmp" "$baseline_cache/identity"
    fi
  fi
  baseline_tmp=$(mktemp -d)
  if git worktree add --detach -q "$baseline_tmp" "$baseline_ref"; then
    have_baseline=true
  fi
fi

rows=""
failures=0
profiles=0
symbol_profiles=()
while IFS='|' read -r name tags package toolchain; do
  current="$build_tmp/$name"
  if ! build_profile "$root" "$name" "$tags" "$package" "$toolchain" "$current"; then
    if [[ "$toolchain" == tinygo && ! -x "$(command -v tinygo 2>/dev/null || true)" ]]; then
      rows+="| $name | unavailable | — | — |\n"
      continue
    fi
    printf 'wago: failed to build release size profile %s\n' "$name" >&2
    exit 1
  fi
  bytes=$(wc -c <"$current" | tr -d ' ')
  budget=$(budget_for "$name")
  [[ -n "$budget" ]] || { printf 'wago: missing size budget for %s\n' "$name" >&2; exit 1; }
  delta=""
  if [[ "$have_baseline" == true ]]; then
    baseline="$build_tmp/base-$name"
    cached_baseline=""
    if [[ -n "$baseline_cache" && "$baseline_cache_valid" == true ]]; then
      cached_baseline="$baseline_cache/$name"
      if [[ -s "$cached_baseline" && -s "$cached_baseline.sha256" ]] && \
        [[ "$(sha256_file "$cached_baseline")" == "$(cat "$cached_baseline.sha256")" ]]; then
        cp "$cached_baseline" "$baseline"
      else
        cached_baseline=""
      fi
    fi
    if [[ -z "$cached_baseline" ]] && build_profile "$baseline_tmp" "$name" "$tags" "$package" "$toolchain" "$baseline"; then
      if [[ -n "$baseline_cache" ]]; then
        cp "$baseline" "$baseline_cache/$name"
        sha256_file "$baseline_cache/$name" >"$baseline_cache/$name.sha256.tmp"
        mv "$baseline_cache/$name.sha256.tmp" "$baseline_cache/$name.sha256"
      fi
    fi
    if [[ -s "$baseline" ]]; then
      base_bytes=$(wc -c <"$baseline" | tr -d ' ')
      delta=$((bytes - base_bytes))
    fi
  fi
  printf '%s\t%s/%s\t%s\t%s\t%s\n' "$name" "$target_os" "$target_arch" "$bytes" "$budget" "$delta" >>"$profile_tsv"
  budget_text="$(human "$budget")"
  headroom=$((budget - bytes))
  delta_text="—"
  if [[ -n "$delta" ]]; then
    delta_text=$(awk -v d="$delta" 'BEGIN { printf (d==0 ? "—" : "%+.1f KiB"), d/1024 }')
  fi
  rows+="| $name | $(human "$bytes") | $delta_text | $budget_text ($(human "$headroom") free) |\n"
  profiles=$((profiles + 1))
  if (( bytes > budget )); then
    failures=$((failures + 1))
    overage=$((bytes - budget))
    printf 'wago: release size profile %s (%s/%s): actual size %s bytes (%s), budget %s bytes (%s), exceeded by %s bytes (%s)\n' \
      "$name" "$target_os" "$target_arch" "$bytes" "$(human "$bytes")" \
      "$budget" "$budget_text" "$overage" "$(human "$overage")" >&2
    if [[ "$toolchain" == go ]]; then
      symbol_profiles+=("$name")
    fi
  fi

  if [[ "$toolchain" == go && "${SIZE_SYMBOLS:-}" == "1" ]] && (( bytes <= budget )); then
    symbol_profiles+=("$name")
  fi
done < <(profile_specs)

# Bash 3.2 treats expansion of an empty array as unbound under set -u.
# All Go profiles may pass while the TinyGo profile alone exceeds its budget.
if (( ${#symbol_profiles[@]} > 0 )); then
  for name in "${symbol_profiles[@]}"; do
    while IFS='|' read -r profile tags package toolchain; do
      [[ "$profile" == "$name" ]] || continue
      attributed="$build_tmp/$name-symbols"
      build_profile "$root" "$name" "$tags" "$package" "$toolchain" "$attributed" true
      rank=0
      while read -r _address symbol_bytes symbol_type symbol_name; do
        rank=$((rank + 1))
        printf '%s\t%s\t%s\t%s\t%s\n' "$name" "$rank" "$symbol_bytes" "$symbol_type" "$symbol_name" >>"$symbol_tsv"
      done < <(go tool nm -size -sort size "$attributed" | awk 'NR <= 25')
    done < <(profile_specs)
  done
fi

summary="Build sizes: $profiles profiles within budget"
if (( failures != 0 )); then
  summary="Build sizes: $failures of $profiles profiles exceed budget"
fi
{
  printf '%s\n\n' "$summary"
  printf '| Profile | Size | Delta vs baseline | Budget |\n'
  printf '|---|---:|---:|---:|\n'
  printf '%b' "$rows"
  # Backticks are Markdown literals; target substitution is through printf's %s.
  # shellcheck disable=SC2016
  printf '\nTarget: `%s/%s`; stripped, `-trimpath`, `-buildvcs=false`. Detailed symbol attribution is generated for over-budget profiles or when `SIZE_SYMBOLS=1`.\n' "$target_os" "$target_arch"
} >"$report"
printf '%s\n' "$summary"

if (( failures != 0 )); then
  exit 1
fi
