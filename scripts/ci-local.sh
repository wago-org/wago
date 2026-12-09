#!/usr/bin/env bash
# Run Wago's GitHub Actions workflows locally with `act` (https://github.com/nektos/act).
#
# Usage:
#   scripts/ci-local.sh              # run all Linux CI jobs for pull_request
#   scripts/ci-local.sh --draft      # run minimal draft-PR CI locally
#   scripts/ci-local.sh lint         # run only the lint job
#   scripts/ci-local.sh build        # run only the Linux build & test job
#   scripts/ci-local.sh spec-v3      # run only the Linux Wasm 3.0 spec job
#   scripts/ci-local.sh corpus       # run only the Linux corpus job
#   scripts/ci-local.sh pr-metadata  # run PR title & description check
set -euo pipefail

git rev-parse --git-dir >/dev/null 2>&1 || {
	printf '%s\n' "wago: not inside a git repository" >&2
	exit 1
}

command -v act >/dev/null 2>&1 || {
	printf '%s\n' "wago: 'act' not found (install: https://github.com/nektos/act)" >&2
	exit 1
}

docker info >/dev/null 2>&1 || {
	printf '%s\n' "wago: docker is not running; act needs a working Docker daemon" >&2
	exit 1
}

root=$(git rev-parse --show-toplevel)
cd "$root"

draft=false
if [ "${1:-}" = "--draft" ]; then
	draft=true
	shift
fi

job=""
if [ "$#" -gt 0 ] && [ "${1#-}" = "$1" ]; then
	job="$1"
	shift
fi

event_file=$(mktemp)
trap 'rm -f "$event_file"' EXIT
cat >"$event_file" <<EOF
{
  "pull_request": {
    "number": 1,
    "draft": $draft,
    "title": "chore(ci): local act verification",
    "body": "Local CI verification run executed via scripts/ci-local.sh and act."
  }
}
EOF

workflow=".github/workflows/ci.yml"
args=(pull_request -W "$workflow" -e "$event_file")
if [ "$job" = "pr-metadata" ]; then
	args=(pull_request -W .github/workflows/pr-check.yml -e "$event_file")
else
	args+=(--matrix runner:ubuntu-26.04)
fi
if [ -n "$job" ]; then
	args+=(-j "$job")
fi
args+=("$@")

printf '%s\n' "wago: act ${args[*]}"
act "${args[@]}"
