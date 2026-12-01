#!/bin/sh

set -eu

repository="kevin-guzman/schemy"
github_url="https://github.com"
requested_version="${SCHEMY_VERSION:-latest}"

say() {
	printf '%s\n' "$*"
}

fail() {
	printf 'schemy installer: %s\n' "$*" >&2
	exit 1
}

require_command() {
	command -v "$1" >/dev/null 2>&1 || fail "required command not found: $1"
}

require_command curl
require_command tar
require_command awk
require_command uname
require_command mktemp

case "$(uname -s)" in
	Linux) os="linux" ;;
	Darwin) os="darwin" ;;
	*) fail "unsupported operating system: $(uname -s)" ;;
esac

case "$(uname -m)" in
	x86_64 | amd64) arch="amd64" ;;
	aarch64 | arm64) arch="arm64" ;;
	*) fail "unsupported architecture: $(uname -m)" ;;
esac

if [ "$requested_version" = "latest" ]; then
	latest_url=$(curl -fsSL --retry 3 -o /dev/null -w '%{url_effective}' \
		"$github_url/$repository/releases/latest") || fail "could not resolve the latest release"
	tag=${latest_url##*/}
	case "$tag" in
		v*) ;;
		*) fail "GitHub returned an invalid latest release URL: $latest_url" ;;
	esac
else
	case "$requested_version" in
		v*) tag="$requested_version" ;;
		*) tag="v$requested_version" ;;
	esac
fi

version=${tag#v}
case "$version" in
	"" | *[!0-9A-Za-z._-]*) fail "invalid version: $requested_version" ;;
esac

if [ -n "${SCHEMY_INSTALL_DIR:-}" ]; then
	install_dir=$SCHEMY_INSTALL_DIR
elif [ "$(id -u 2>/dev/null || printf '1')" = "0" ]; then
	install_dir="/usr/local/bin"
else
	: "${HOME:?HOME must be set when SCHEMY_INSTALL_DIR is not provided}"
	install_dir="$HOME/.local/bin"
fi

archive="schemy_${version}_${os}_${arch}.tar.gz"
release_url="$github_url/$repository/releases/download/$tag"
temporary_dir=$(mktemp -d "${TMPDIR:-/tmp}/schemy-install.XXXXXX")
staged_target=""

cleanup() {
	rm -rf "$temporary_dir"
	if [ -n "$staged_target" ]; then
		rm -f "$staged_target"
	fi
}
trap cleanup EXIT HUP INT TERM

say "Downloading schemy $tag for $os/$arch..."
curl -fsSL --retry 3 -o "$temporary_dir/$archive" "$release_url/$archive" || \
	fail "could not download $release_url/$archive"
curl -fsSL --retry 3 -o "$temporary_dir/checksums.txt" "$release_url/checksums.txt" || \
	fail "could not download release checksums"

awk -v archive="$archive" '$2 == archive { print; found = 1 } END { if (!found) exit 1 }' \
	"$temporary_dir/checksums.txt" >"$temporary_dir/checksum" || \
	fail "$archive is missing from checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
	(cd "$temporary_dir" && sha256sum -c checksum >/dev/null) || fail "checksum verification failed"
elif command -v shasum >/dev/null 2>&1; then
	(cd "$temporary_dir" && shasum -a 256 -c checksum >/dev/null) || fail "checksum verification failed"
else
	fail "sha256sum or shasum is required to verify the download"
fi

mkdir -p "$temporary_dir/extract"
tar -xzf "$temporary_dir/$archive" -C "$temporary_dir/extract"
[ -f "$temporary_dir/extract/schemy" ] || fail "release archive does not contain the schemy binary"

mkdir -p "$install_dir" || fail "could not create install directory: $install_dir"
[ -w "$install_dir" ] || fail "install directory is not writable: $install_dir"

target="$install_dir/schemy"
staged_target="$install_dir/.schemy-install.$$"
cp "$temporary_dir/extract/schemy" "$staged_target" || fail "could not stage the schemy binary"
chmod 0755 "$staged_target" || fail "could not make the schemy binary executable"
mv -f "$staged_target" "$target" || fail "could not install schemy at $target"
staged_target=""

say "Installed $($target --version) at $target"

