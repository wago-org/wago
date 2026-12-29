#!/bin/sh
# Wago installer bootstrap.
#
#   curl -fsSL https://install.wago.sh | sh
#
# It also starts a refreshed shell when the native installer requests one.
set -eu

release_repo="${WAGO_RELEASE_REPO:-wago-org/wago}"
release_api="${WAGO_RELEASES_API_URL:-https://api.github.com/repos/$release_repo/releases}"
release_download_base="${WAGO_RELEASE_DOWNLOAD_BASE:-https://github.com/$release_repo/releases}"
version="${WAGO_VERSION:-main}"
install_version=$version
tmp=""

die() {
	printf 'wago: %s\n' "$*" >&2
	exit 1
}

cleanup() {
	[ -z "$tmp" ] || rm -rf "$tmp"
}
on_signal() {
	sig=$1
	cleanup
	tmp=""
	trap - "$sig" EXIT
	kill -s "$sig" "$$"
	exit 128
}
trap cleanup EXIT
trap 'on_signal HUP' HUP
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

download() {
	url=$1
	target=$2
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 2 --connect-timeout 10 "$url" -o "$target" 2>/dev/null
	elif command -v wget >/dev/null 2>&1; then
		wget -q "$url" -O "$target"
	else
		return 1
	fi
}

release_tag_from_json() {
	channel=$1
	awk -v channel="$channel" '
		/"tag_name"[[:space:]]*:/ {
			line = $0
			sub(/^.*"tag_name"[[:space:]]*:[[:space:]]*"/, "", line)
			sub(/".*$/, "", line)
			tag = line
		}
		/"draft"[[:space:]]*:[[:space:]]*true/ { tag = "" }
		/"published_at"[[:space:]]*:/ {
			line = $0
			sub(/^.*"published_at"[[:space:]]*:[[:space:]]*"/, "", line)
			sub(/".*$/, "", line)
			matches = (channel == "official" && tag ~ /^v[0-9]+\.[0-9]+\.[0-9]+$/) || \
				(channel == "beta" && tag ~ /^v[0-9]+\.[0-9]+\.[0-9]+-beta\.[0-9]+$/) || \
				(channel == "canary" && tag ~ /^v[0-9]+\.[0-9]+\.[0-9]+-canary\.g[0-9a-f]{7}$/)
			if (matches && (best == "" || line > best)) {
				best = line
				best_tag = tag
			}
			tag = ""
		}
		END { if (best_tag != "") print best_tag }
	' "$2"
}

release_count_from_json() {
	awk '{ count += gsub(/"tag_name"[[:space:]]*:/, "&") } END { print count + 0 }' "$1"
}

release_tag_from_pages() {
	wanted_channel=$1
	page=1
	while [ "$page" -le 10 ]; do
		page_file="$tmp/releases-$page.json"
		download "$release_api?per_page=100&page=$page" "$page_file" || break
		tag=$(release_tag_from_json "$wanted_channel" "$page_file")
		if [ -n "$tag" ]; then
			printf '%s\n' "$tag"
			return 0
		fi
		count=$(release_count_from_json "$page_file")
		[ "$count" -ge 100 ] || break
		page=$((page + 1))
	done
	return 1
}

resolve_release() {
	tag_primary=""
	tag_fallback=""
	case "$version" in
		latest)
			download "$release_api/latest" "$tmp/release.json" || return 1
			tag_primary=$(sed -n 's/^[[:space:]]*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$tmp/release.json" | head -1)
			;;
		v*-canary.g???????)
			install_version="$version"
			tag_primary=$(release_tag_from_pages beta) || return 1
			;;
		v*) tag_primary="$version" ;;
		*)
			case "$version" in
				beta)
					tag_primary=$(release_tag_from_pages beta) || return 1
					;;
				canary|canary@*)
					install_version="$version"
					tag_primary=$(release_tag_from_pages beta) || return 1
					;;
				main)
					if download "$release_api/latest" "$tmp/release.json"; then
						tag_primary=$(release_tag_from_json official "$tmp/release.json")
					fi
					beta_tag=$(release_tag_from_pages beta || true)
					if [ -z "$tag_primary" ]; then
						tag_primary="$beta_tag"
					elif [ -n "$beta_tag" ] && [ "$beta_tag" != "$tag_primary" ]; then
						tag_fallback="$beta_tag"
					fi
					;;
			esac
			;;
	esac
	[ -n "$tag_primary" ] || return 1
}

target_name() {
	case "$(uname -s)" in
		Darwin) os=darwin ;;
		Linux) os=linux ;;
		*) return 1 ;;
	esac
	case "$(uname -m)" in
		x86_64|amd64) arch=amd64 ;;
		arm64|aarch64) arch=arm64 ;;
		riscv64) [ "$os" = linux ] || return 1; arch=riscv64 ;;
		*) return 1 ;;
	esac
	printf 'wago-installer-%s-%s' "$os" "$arch"
}

verify_checksum() {
	payload=$1
	checksum=$2
	expected=$(awk 'NR == 1 { print $1 }' "$checksum" | tr 'A-F' 'a-f')
	case "$expected" in ""|*[!0-9a-f]*) return 1 ;; esac
	[ "${#expected}" -eq 64 ] || return 1
	if command -v sha256sum >/dev/null 2>&1; then
		actual=$(sha256sum "$payload" | awk '{ print $1 }')
	elif command -v shasum >/dev/null 2>&1; then
		actual=$(shasum -a 256 "$payload" | awk '{ print $1 }')
	elif command -v openssl >/dev/null 2>&1; then
		actual=$(openssl dgst -sha256 "$payload" | awk '{ print $NF }')
	else
		return 1
	fi
	[ "$(printf '%s' "$actual" | tr 'A-F' 'a-f')" = "$expected" ]
}

run_installer() {
	installer=$1
	shift
	if WAGO_VERSION="$install_version" WAGO_PATH_REFRESH_FILE="$tmp/path-refresh" "$installer" install "$@"; then
		return 0
	else
		status=$?
	fi
	if [ "$status" -eq 2 ]; then
		die "this installer release predates the native install flow; wait for the channel to update and try again"
	fi
	return "$status"
}

start_refreshed_shell() {
	[ -f "$tmp/path-refresh" ] || return 0
	shell=${SHELL:-/bin/sh}
	[ -x "$shell" ] || die "could not start a refreshed shell: $shell"
	# Piped bootstrap input may still contain unread shell source.
	if ! ( : </dev/tty ) 2>/dev/null; then
		printf 'wago: PATH refresh needs a terminal; open a new terminal to use Wago\n' >&2
		return 0
	fi
	cleanup
	tmp=""
	trap - EXIT HUP INT TERM
	exec "$shell" -i </dev/tty
}

run_go_fallback() {
	[ "$version" = main ] || return 1
	go_command=${WAGO_GO_COMMAND:-go}
	command -v "$go_command" >/dev/null 2>&1 || return 1
	if WAGO_VERSION="$install_version" WAGO_PATH_REFRESH_FILE="$tmp/path-refresh" \
		"$go_command" run github.com/wago-org/wago/cli/wago-installer@main install "$@"; then
		start_refreshed_shell
		exit 0
	else
		status=$?
		exit "$status"
	fi
}

unavailable() {
	if run_go_fallback "$@"; then
		return 0
	fi
	die "no published installer is available; install Go and try again, or wait for the next Wago release"
}

tmp=$(mktemp -d 2>/dev/null || mktemp -d -t wago) || die "could not create a temporary directory"

if [ -n "${WAGO_INSTALLER:-}" ]; then
	[ -x "$WAGO_INSTALLER" ] || die "WAGO_INSTALLER is not executable: $WAGO_INSTALLER"
	run_installer "$WAGO_INSTALLER" "$@"
	start_refreshed_shell
	exit 0
fi

asset=$(target_name) || die "this operating system or architecture is not supported"
if ! resolve_release; then
	unavailable "$@"
fi
downloaded=""
installer_bin=""
for tag in "$tag_primary" "$tag_fallback"; do
	[ -n "$tag" ] || continue
	for candidate in "wago-installer.com" "$asset"; do
		url="$release_download_base/download/$tag/$candidate"
		target_file="$tmp/$candidate"
		rm -f "$target_file" "$target_file.sha256"
		if ! download "$url" "$target_file" || ! download "$url.sha256" "$target_file.sha256"; then
			continue
		fi
		if ! verify_checksum "$target_file" "$target_file.sha256"; then
			die "the downloaded installer could not be verified; try again when the release service is available"
		fi
		installer_bin="$target_file"
		downloaded=1
		break 2
	done
done
if [ -z "$downloaded" ]; then
	unavailable "$@"
fi
chmod +x "$installer_bin"
run_installer "$installer_bin" "$@"
start_refreshed_shell
