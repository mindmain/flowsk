#!/bin/sh
# ==============================================================================
# Flowsk Single-Command Binary Installer (`scripts/install.sh`)
# ==============================================================================
# Downloads a prebuilt Flowsk release archive from GitHub Releases, verifies its
# SHA-256 digest against the release `checksums.txt` BEFORE extraction, and
# atomically installs the static `flowsk` binary into `$FLOWSK_INSTALL_DIR`.
#
# Environment Variables & CLI Flags:
#   FLOWSK_REPO            / --repo <owner/name>  GitHub repo (default: mindmain/flowsk)
#   FLOWSK_VERSION         / --version <tag>      Release tag (default: latest release)
#   FLOWSK_INSTALL_DIR     / --dir <path>         Target dir (default: /usr/local/bin for root, else ~/.local/bin)
#   FLOWSK_GITHUB_API_BASE                        Override GitHub REST API base URL
#   FLOWSK_DOWNLOAD_BASE                          Override GitHub Releases download base URL
# ==============================================================================

set -eu

REPO="${FLOWSK_REPO:-mindmain/flowsk}"
VERSION="${FLOWSK_VERSION:-}"
INSTALL_DIR="${FLOWSK_INSTALL_DIR:-}"
GITHUB_API_BASE="${FLOWSK_GITHUB_API_BASE:-https://api.github.com}"
DOWNLOAD_BASE="${FLOWSK_DOWNLOAD_BASE:-https://github.com}"
TMP_DIR=""
STAGE_BIN=""

usage() {
	cat <<'EOF'
Flowsk Binary Installer

Usage:
  install.sh [--version <tag>] [--dir <install-dir>] [--repo <owner/name>] [--help]

Options:
  --version <tag>       Release tag to install (e.g., v1.0.0). Defaults to latest GitHub release.
  --dir <path>          Installation directory (default: /usr/local/bin as root, else ~/.local/bin).
  --repo <owner/name>   GitHub repository slug (default: mindmain/flowsk).
  -h, --help            Show this help message and exit.

Environment Variables:
  FLOWSK_VERSION          Same as --version
  FLOWSK_INSTALL_DIR      Same as --dir
  FLOWSK_REPO             Same as --repo
  FLOWSK_GITHUB_API_BASE  Override GitHub REST API base URL (default: https://api.github.com)
  FLOWSK_DOWNLOAD_BASE    Override GitHub release download base URL (default: https://github.com)
EOF
}

log_info() {
	printf '%s\n' "$*"
}

log_err() {
	printf 'error: %s\n' "$*" >&2
}

die() {
	log_err "$*"
	exit 1
}

cleanup() {
	if [ -n "$STAGE_BIN" ] && [ -e "$STAGE_BIN" ]; then
		rm -f "$STAGE_BIN" >/dev/null 2>&1 || true
	fi
	if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR" >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT INT TERM

while [ $# -gt 0 ]; do
	case "$1" in
		--version)
			[ $# -ge 2 ] || die "--version requires an argument"
			VERSION="$2"
			shift 2
			;;
		--dir)
			[ $# -ge 2 ] || die "--dir requires an argument"
			INSTALL_DIR="$2"
			shift 2
			;;
		--repo)
			[ $# -ge 2 ] || die "--repo requires an argument"
			REPO="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			die "unknown option: $1 (run with --help for usage)"
			;;
	esac
done

validate_repo() {
	case "$1" in
		""|*..*|*[[:space:]]*|*\\*|*\?*|*\#*|*\&*|*\@*|*\:*)
			die "invalid GitHub repository '$1': expected '<owner>/<name>'"
			;;
	esac
	owner="${1%%/*}"
	name="${1#*/}"
	case "$name" in
		*/*|"")
			die "invalid GitHub repository '$1': expected '<owner>/<name>'"
			;;
	esac
	[ -n "$owner" ] || die "invalid GitHub repository '$1': expected '<owner>/<name>'"
}

validate_version() {
	[ -n "$1" ] || return 0
	case "$1" in
		.|..|*..*|*[[:space:]]*|*/*|*\\*|*\?*|*\#*)
			die "invalid release version tag '$1'"
			;;
	esac
}

normalize_tag() {
	case "$1" in
		v*)
			printf '%s\n' "$1"
			;;
		V*)
			printf 'v%s\n' "${1#V}"
			;;
		*)
			printf 'v%s\n' "$1"
			;;
	esac
}

detect_os() {
	uname_s="$(uname -s 2>/dev/null || true)"
	case "$uname_s" in
		Linux)
			printf 'linux\n'
			;;
		Darwin)
			printf 'darwin\n'
			;;
		MINGW*|MSYS*|CYGWIN*|Windows_NT)
			die "Windows is not supported by install.sh; download the Windows .zip archive from https://github.com/${REPO}/releases or run: go install github.com/${REPO}/cmd/flowsk@latest"
			;;
		*)
			die "unsupported operating system '${uname_s}'; install via: go install github.com/${REPO}/cmd/flowsk@latest"
			;;
	esac
}

detect_arch() {
	uname_m="$(uname -m 2>/dev/null || true)"
	case "$uname_m" in
		x86_64|amd64)
			printf 'amd64\n'
			;;
		arm64|aarch64)
			printf 'arm64\n'
			;;
		*)
			die "unsupported CPU architecture '${uname_m}' (supported: amd64, arm64); install via: go install github.com/${REPO}/cmd/flowsk@latest"
			;;
	esac
}

# Fetch URL to destination file using curl (preferred) or wget fallback.
# Usage: download_file <url> <dest> <is_api_json:0|1>
# Sets LAST_HTTP_STATUS on curl or when HTTP status is detectable on wget.
LAST_HTTP_STATUS=""
download_file() {
	url="$1"
	dest="$2"
	is_api="$3"
	LAST_HTTP_STATUS=""

	if command -v curl >/dev/null 2>&1; then
		if [ "$is_api" = "1" ]; then
			if [ -n "${GITHUB_TOKEN:-}" ]; then
				LAST_HTTP_STATUS="$(curl -sSL -o "$dest" -w '%{http_code}' \
					-H 'Accept: application/vnd.github+json' \
					-H 'User-Agent: flowsk-installer' \
					-H "Authorization: Bearer ${GITHUB_TOKEN}" \
					"$url" || true)"
			else
				LAST_HTTP_STATUS="$(curl -sSL -o "$dest" -w '%{http_code}' \
					-H 'Accept: application/vnd.github+json' \
					-H 'User-Agent: flowsk-installer' \
					"$url" || true)"
			fi
		else
			LAST_HTTP_STATUS="$(curl -sSL -o "$dest" -w '%{http_code}' \
				-H 'User-Agent: flowsk-installer' \
				"$url" || true)"
		fi
		case "$LAST_HTTP_STATUS" in
			200)
				return 0
				;;
			*)
				return 1
				;;
		esac
	fi

	if command -v wget >/dev/null 2>&1; then
		wget_err="${TMP_DIR}/wget_stderr.log"
		if [ "$is_api" = "1" ]; then
			if [ -n "${GITHUB_TOKEN:-}" ]; then
				if wget -S -O "$dest" \
					--header='Accept: application/vnd.github+json' \
					--header='User-Agent: flowsk-installer' \
					--header="Authorization: Bearer ${GITHUB_TOKEN}" \
					"$url" 2>"$wget_err"; then
					LAST_HTTP_STATUS="200"
					return 0
				fi
			else
				if wget -S -O "$dest" \
					--header='Accept: application/vnd.github+json' \
					--header='User-Agent: flowsk-installer' \
					"$url" 2>"$wget_err"; then
					LAST_HTTP_STATUS="200"
					return 0
				fi
			fi
		else
			if wget -S -O "$dest" --header='User-Agent: flowsk-installer' "$url" 2>"$wget_err"; then
				LAST_HTTP_STATUS="200"
				return 0
			fi
		fi
		if grep -q ' 404 ' "$wget_err" 2>/dev/null; then
			LAST_HTTP_STATUS="404"
		fi
		return 1
	fi

	die "neither 'curl' nor 'wget' was found in PATH; install one and retry"
}

compute_sha256() {
	target_file="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		digest="$(sha256sum "$target_file" | awk '{print $1}')"
	elif command -v shasum >/dev/null 2>&1; then
		digest="$(shasum -a 256 "$target_file" | awk '{print $1}')"
	elif command -v openssl >/dev/null 2>&1; then
		digest="$(openssl dgst -sha256 "$target_file" | awk '{print $NF}')"
	else
		die "no SHA-256 verification tool found (tried sha256sum, shasum, openssl); refusing unverified binary installation"
	fi
	printf '%s\n' "$digest" | tr 'A-F' 'a-f'
}

extract_expected_sha256() {
	checksums_file="$1"
	archive_name="$2"
	awk -v target="$archive_name" '
		/^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
		NF == 2 {
			fname = $2
			sub(/^\*/, "", fname)
			sub(/^\.\//, "", fname)
			if (fname == target) {
				print tolower($1)
				exit
			}
		}
	' "$checksums_file"
}

validate_sha256_hex() {
	case "$1" in
		[0-9a-fA-F]*)
			len="$(printf '%s' "$1" | wc -c | tr -d '[:space:]')"
			if [ "$len" = "64" ] && printf '%s' "$1" | grep -Eq '^[0-9a-fA-F]{64}$'; then
				return 0
			fi
			;;
	esac
	return 1
}

resolve_latest_tag() {
	api_url="${GITHUB_API_BASE%/}/repos/${REPO}/releases/latest"
	api_json="${TMP_DIR}/latest_release.json"
	if ! download_file "$api_url" "$api_json" "1"; then
		if [ "$LAST_HTTP_STATUS" = "404" ]; then
			die "no published GitHub release was found for github.com/${REPO} yet; build from source with Go 1.26+: go install github.com/${REPO}/cmd/flowsk@latest"
		fi
		die "failed to query latest release from ${api_url} (HTTP ${LAST_HTTP_STATUS:-unknown}); install via: go install github.com/${REPO}/cmd/flowsk@latest"
	fi

	raw_tag="$(awk '
		BEGIN { RS = "," }
		/"tag_name"[[:space:]]*:/ {
			sub(/^.*"tag_name"[[:space:]]*:[[:space:]]*"/, "")
			sub(/".*$/, "")
			gsub(/^[[:space:]]+|[[:space:]]+$/, "")
			print
			exit
		}
	' "$api_json")"

	[ -n "$raw_tag" ] || die "GitHub API response from ${api_url} did not contain a tag_name; build from source via: go install github.com/${REPO}/cmd/flowsk@latest"
	printf '%s\n' "$raw_tag"
}

validate_repo "$REPO"
validate_version "$VERSION"

OS="$(detect_os)"
ARCH="$(detect_arch)"

if [ -z "$INSTALL_DIR" ]; then
	if [ "$(id -u)" = "0" ]; then
		INSTALL_DIR="/usr/local/bin"
	else
		[ -n "${HOME:-}" ] || die "HOME is unset and --dir / FLOWSK_INSTALL_DIR was not provided"
		INSTALL_DIR="${HOME}/.local/bin"
	fi
fi

command -v tar >/dev/null 2>&1 || die "'tar' is required to extract the Flowsk release archive"

TMP_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t flowsk-install)"

if [ -z "$VERSION" ]; then
	log_info "Resolving latest Flowsk release for github.com/${REPO} (${OS}/${ARCH})..."
	TAG="$(resolve_latest_tag)"
else
	TAG="$VERSION"
fi

validate_version "$TAG"
TAG="$(normalize_tag "$TAG")"
VERSION_NO_V="${TAG#v}"

ARCHIVE_NAME="flowsk_${VERSION_NO_V}_${OS}_${ARCH}.tar.gz"
RELEASE_BASE="${DOWNLOAD_BASE%/}/${REPO}/releases/download/${TAG}"
ARCHIVE_URL="${RELEASE_BASE}/${ARCHIVE_NAME}"
CHECKSUMS_URL="${RELEASE_BASE}/checksums.txt"

ARCHIVE_FILE="${TMP_DIR}/${ARCHIVE_NAME}"
CHECKSUMS_FILE="${TMP_DIR}/checksums.txt"
EXTRACT_DIR="${TMP_DIR}/extract"

log_info "Downloading ${ARCHIVE_NAME} (${TAG})..."
if ! download_file "$ARCHIVE_URL" "$ARCHIVE_FILE" "0"; then
	if [ "$LAST_HTTP_STATUS" = "404" ]; then
		die "release archive ${ARCHIVE_NAME} was not found at ${ARCHIVE_URL}; check https://github.com/${REPO}/releases or run: go install github.com/${REPO}/cmd/flowsk@latest"
	fi
	die "failed to download ${ARCHIVE_URL} (HTTP ${LAST_HTTP_STATUS:-unknown})"
fi

log_info "Downloading checksums.txt..."
if ! download_file "$CHECKSUMS_URL" "$CHECKSUMS_FILE" "0"; then
	die "failed to download ${CHECKSUMS_URL} (HTTP ${LAST_HTTP_STATUS:-unknown}); refusing unverified binary installation"
fi

EXPECTED_SHA="$(extract_expected_sha256 "$CHECKSUMS_FILE" "$ARCHIVE_NAME")"
[ -n "$EXPECTED_SHA" ] || die "checksums.txt for ${TAG} does not include an entry for ${ARCHIVE_NAME}"
validate_sha256_hex "$EXPECTED_SHA" || die "invalid SHA-256 digest in checksums.txt for ${ARCHIVE_NAME}"

ACTUAL_SHA="$(compute_sha256 "$ARCHIVE_FILE")"
validate_sha256_hex "$ACTUAL_SHA" || die "computed SHA-256 digest is invalid"

if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
	die "SHA-256 checksum mismatch for ${ARCHIVE_NAME}: expected ${EXPECTED_SHA}, got ${ACTUAL_SHA}"
fi
log_info "Verified SHA-256 (${ACTUAL_SHA})."

mkdir -p "$EXTRACT_DIR"
tar -xzf "$ARCHIVE_FILE" -C "$EXTRACT_DIR"

BIN_SRC="${EXTRACT_DIR}/flowsk"
[ -f "$BIN_SRC" ] && [ ! -L "$BIN_SRC" ] || die "archive ${ARCHIVE_NAME} did not contain a regular 'flowsk' executable"

mkdir -p "$INSTALL_DIR"
TARGET_BIN="${INSTALL_DIR}/flowsk"
STAGE_BIN="${INSTALL_DIR}/.flowsk.tmp.$$"

cp "$BIN_SRC" "$STAGE_BIN"
chmod 0755 "$STAGE_BIN"
mv -f "$STAGE_BIN" "$TARGET_BIN"
STAGE_BIN=""

log_info ""
log_info "Installed Flowsk to ${TARGET_BIN}"
if VERSION_OUT="$("$TARGET_BIN" --version 2>/dev/null)"; then
	log_info "Version: ${VERSION_OUT}"
fi

case ":${PATH:-}:" in
	*":${INSTALL_DIR}:"*)
		;;
	*)
		log_info ""
		log_info "Note: ${INSTALL_DIR} is not currently in your PATH. Add it with:"
		log_info "  export PATH=\"${INSTALL_DIR}:\$PATH\""
		;;
esac

log_info ""
log_info "Next steps:"
log_info "  flowsk install         # Register embedded AI skills (flowsk-plan/dev/review) & MCP server"
log_info "  flowsk docker install  # Provision an isolated GHCR Docker stack & register 'docker' profile"
log_info "  flowsk ui              # Launch local-first Web UI (http://127.0.0.1:1616)"
